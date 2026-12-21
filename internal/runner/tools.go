package runner

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"mgent/internal/proto"
)

// toolSpec describes one agent CLI: how to find, install, isolate and
// recognise a login of it.
type toolSpec struct {
	id, label, bin string
	// homeEnv points the CLI at a configuration directory of its own, so that
	// only logins made through the web UI are used; "" = it always uses the
	// machine's (Claude Code).
	homeEnv string
	// strip are variables an isolated CLI must not inherit (they carry logins).
	strip []string
	// set is added to the environment of every process of the CLI.
	set []string
	// isolate is added when it must not use the machine's logins.
	isolate func(home string) []string
}

var tools = map[string]toolSpec{
	"claude": {id: "claude", label: "Claude", bin: "claude"},
	"codex": {id: "codex", label: "Codex", bin: "codex", homeEnv: "CODEX_HOME",
		strip: []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"}},
	"copilot": {id: "copilot", label: "Copilot", bin: "copilot", homeEnv: "COPILOT_HOME",
		// It also looks into the desktop keyring (D-Bus) and asks gh for a token.
		strip: []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "DBUS_SESSION_BUS_ADDRESS"},
		set:   []string{"COPILOT_AUTO_UPDATE=false"},
		isolate: func(home string) []string {
			return []string{"GH_CONFIG_DIR=" + filepath.Join(home, "no-gh")}
		}},
	"gemini": {id: "gemini", label: "Gemini", bin: "gemini", homeEnv: "GEMINI_CLI_HOME",
		strip: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_ACCESS_TOKEN",
			"GOOGLE_GENAI_USE_GCA", "GOOGLE_GENAI_USE_VERTEXAI", "GEMINI_CLI_USE_COMPUTE_ADC"},
		set:     []string{"NO_BROWSER=true", "GEMINI_CLI_NO_RELAUNCH=true"},
		isolate: func(string) []string { return []string{"GEMINI_FORCE_FILE_STORAGE=true"} }},
	"agy": {id: "agy", label: "Antigravity", bin: "agy",
		strip: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_ACCESS_TOKEN", "AGY_ADC_AUTH"},
		set:   []string{"NO_BROWSER=true", "AGY_CLI_DISABLE_AUTO_UPDATE=true"}},
}

// toolbox is the runner's view of the agent CLIs.
type toolbox struct {
	mu            sync.Mutex
	cfg           map[string]proto.BackendConfig // nil until a server sent one
	info          map[string]proto.BackendInfo
	stale         bool // the server does not know info yet
	installing    map[string]bool
	failed        map[string]installFailure // by id@version
	models        map[string]modelList
	listing       map[string]bool
	usage         map[string]usageCache
	fetchingUsage map[string]bool
}

type installFailure struct {
	err string
	at  time.Time
}

func newToolbox() *toolbox {
	return &toolbox{info: map[string]proto.BackendInfo{}, installing: map[string]bool{}, failed: map[string]installFailure{},
		models: map[string]modelList{}, listing: map[string]bool{},
		usage: map[string]usageCache{}, fetchingUsage: map[string]bool{}}
}

func (r *Runner) backendConfig(id string) proto.BackendConfig {
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	if r.tools.cfg == nil {
		return proto.BackendConfig{Enabled: id == "claude", Existing: id == "claude"}
	}
	return r.tools.cfg[id]
}

func (r *Runner) toolInfo(id string) proto.BackendInfo {
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	return r.tools.info[id]
}

// toolHome is the private configuration directory of an isolated CLI.
func (r *Runner) toolHome(id string) string { return filepath.Join(r.cfg.WorkDir, "agents", id) }

// toolEnv is the environment a CLI runs in, based on base.
func (r *Runner) toolEnv(id string, base []string) []string {
	t := tools[id]
	env := append([]string{}, base...)
	if !r.backendConfig(id).Existing && (t.homeEnv != "" || len(t.strip) > 0 || t.isolate != nil) {
		home := r.toolHome(id)
		os.MkdirAll(home, 0o700)
		drop := map[string]bool{}
		if t.homeEnv != "" {
			drop[t.homeEnv] = true
		}
		for _, k := range t.strip {
			drop[k] = true
		}
		env = env[:0]
		for _, kv := range base {
			if k, _, _ := strings.Cut(kv, "="); !drop[k] {
				env = append(env, kv)
			}
		}
		if t.homeEnv != "" {
			env = append(env, t.homeEnv+"="+home)
		}
		if t.isolate != nil {
			env = append(env, t.isolate(home)...)
		}
	}
	return append(env, t.set...)
}

// agyCLIEnv isolates `agy` subcommands that lack --gemini-dir (login, usage)
// by pointing HOME at agy's private directory when Existing is off. ACP
// sessions keep the real HOME so agent shell commands (git, cargo, ssh) work
// and pass --gemini-dir instead.
func (r *Runner) agyCLIEnv(base []string) []string {
	env := r.toolEnv("agy", base)
	if r.backendConfig("agy").Existing {
		return env
	}
	home := r.toolHome("agy")
	os.MkdirAll(home, 0o700)
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != "HOME" {
			out = append(out, kv)
		}
	}
	return append(out, "HOME="+home)
}

// toolCommand is a command line of the CLI outside of sessions.
func (r *Runner) toolCommand(ctx context.Context, id, path string, args ...string) *exec.Cmd {
	argv := r.toolArgv(id, path, args)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = r.cfg.WorkDir
	cmd.Env = r.toolEnv(id, os.Environ())
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// toolArgv: JavaScript entry points installed by us run on a Node of our own
// choice, as the machine may not have a (recent enough) one.
func (r *Runner) toolArgv(id, path string, args []string) []string {
	if strings.HasSuffix(path, ".js") {
		return append([]string{r.nodePath(), path}, args...)
	}
	return append([]string{path}, args...)
}

// findTool locates a CLI that is installed on the machine.
func (r *Runner) findTool(id string) string {
	if id == "claude" {
		return FindClaude(r.cfg.ClaudePath)
	}
	if p := os.Getenv("MC_" + strings.ToUpper(id)); p != "" {
		return p
	}
	bin := tools[id].bin
	if p, err := exec.LookPath(bin); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{
		filepath.Join(home, ".local/bin", bin), filepath.Join(home, ".npm-global/bin", bin), filepath.Join(home, "bin", bin),
		filepath.Join("/usr/local/bin", bin), filepath.Join("/opt/homebrew/bin", bin), filepath.Join("/usr/bin", bin),
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

var versionRe = regexp.MustCompile(`\d+\.\d+\.\d+[-.\w]*`)

// inspectTool works out the current state of one CLI.
func (r *Runner) inspectTool(id string) proto.BackendInfo {
	cfg := r.backendConfig(id)
	in := proto.BackendInfo{ID: id, Auth: proto.AuthNone}
	if in.Path = r.findTool(id); in.Path == "" && cfg.Version != "" {
		if in.Path = r.provisionedPath(id, cfg.Version); in.Path != "" {
			in.Provisioned = true
		}
	}
	r.tools.mu.Lock()
	in.Installing = r.tools.installing[id]
	if f, ok := r.tools.failed[id+"@"+cfg.Version]; ok && in.Path == "" {
		in.Error = f.err
	}
	r.tools.mu.Unlock()
	if in.Path == "" || !cfg.Enabled { // a disabled CLI is not even started
		return in
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, _ := r.toolCommand(ctx, id, in.Path, "--version").Output()
	if v := strings.TrimSpace(string(out)); id == "claude" {
		in.Version = v // as it was always shown
	} else {
		in.Version = strings.TrimRight(versionRe.FindString(v), ".")
	}
	in.Auth, in.AuthText, in.Account = r.authState(tools[id], in.Path)
	in.Models = r.knownModels(in)
	if id == "agy" {
		in.Usage = r.knownUsage(in)
	}
	return in
}

// refreshTools updates the state of all CLIs; the server is told if it changed.
func (r *Runner) refreshTools(report bool) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	next := map[string]proto.BackendInfo{}
	for _, id := range proto.BackendIDs {
		next[id] = r.inspectTool(id)
	}
	r.tools.mu.Lock()
	r.tools.stale = r.tools.stale || !reflect.DeepEqual(r.tools.info, next)
	r.tools.info = next
	tell := r.tools.stale && report
	r.tools.mu.Unlock()
	if tell {
		if err := r.post("/api/runner/backends", r.backendInfos(), nil); err != nil {
			log.Printf("could not report the agent CLIs: %v", err)
			return // again next time
		}
		r.tools.mu.Lock()
		r.tools.stale = false
		r.tools.mu.Unlock()
	}
}

func (r *Runner) backendInfos() []proto.BackendInfo {
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	var out []proto.BackendInfo
	for _, id := range proto.BackendIDs {
		if in, ok := r.tools.info[id]; ok {
			out = append(out, in)
		}
	}
	return out
}

// applyBackends takes the server's configuration; changes are acted on in the background.
func (r *Runner) applyBackends(cfg map[string]proto.BackendConfig) {
	if cfg == nil {
		return
	}
	r.tools.mu.Lock()
	same := reflect.DeepEqual(r.tools.cfg, cfg)
	r.tools.cfg = cfg
	r.tools.mu.Unlock()
	if !same {
		go func() {
			r.refreshTools(true)
			r.installMissing()
		}()
	}
}

// toolLoop notices CLIs and logins that appear, change or expire.
func (r *Runner) toolLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Minute):
		}
		r.refreshTools(true)
		r.installMissing()
	}
}

// installMissing installs enabled CLIs that are not on the machine.
func (r *Runner) installMissing() {
	for _, id := range proto.BackendIDs {
		cfg, in := r.backendConfig(id), r.toolInfo(id)
		if !cfg.Enabled || cfg.Version == "" || in.Path != "" {
			continue
		}
		key := id + "@" + cfg.Version
		r.tools.mu.Lock()
		f, bad := r.tools.failed[key]
		busy := r.tools.installing[id] || (bad && time.Since(f.at) < 30*time.Minute)
		if !busy {
			r.tools.installing[id] = true
			delete(r.tools.failed, key)
		}
		r.tools.mu.Unlock()
		if busy {
			continue
		}
		r.refreshTools(true)
		log.Printf("installing %s %s", id, cfg.Version)
		err := r.provision(id, cfg.Version)
		r.tools.mu.Lock()
		delete(r.tools.installing, id)
		if err != nil {
			log.Printf("installing %s %s failed: %v", id, cfg.Version, err)
			r.tools.failed[key] = installFailure{err.Error(), time.Now()}
		}
		r.tools.mu.Unlock()
		r.refreshTools(true)
	}
}

// ---- logins ----------------------------------------------------------------------

// authState: is there a login, how is it called, whose is it?
func (r *Runner) authState(t toolSpec, path string) (state, text, account string) {
	switch t.id {
	case "codex":
		return codexAuthState(r, t, path)
	case "copilot":
		return copilotAuthState(r, t, path)
	case "gemini":
		return geminiAuthState(r, t, path)
	case "agy":
		return agyAuthState(r, t, path)
	}
	return claudeAuthState(r, t, path)
}

func claudeAuthState(r *Runner, t toolSpec, path string) (string, string, string) {
	text, account := ClaudeAuth(), ClaudeAccount()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, _ := r.toolCommand(ctx, t.id, path, "auth", "status").Output()
	var st struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal(out, &st) != nil || st.LoggedIn == nil {
		return proto.AuthUnknown, text, account // an older CLI
	}
	if !*st.LoggedIn {
		return proto.AuthNone, "not signed in", ""
	}
	return proto.AuthOK, text, account
}

func codexAuthState(r *Runner, t toolSpec, path string) (string, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := r.toolCommand(ctx, t.id, path, "login", "status").CombinedOutput()
	if ctx.Err() != nil {
		return proto.AuthUnknown, "", ""
	}
	// The wording changes between versions, the exit code doesn't.
	if err != nil || strings.Contains(strings.ToLower(string(out)), "not logged in") {
		return proto.AuthNone, "not signed in", ""
	}
	switch {
	case strings.Contains(string(out), "ChatGPT"):
		return proto.AuthOK, "ChatGPT", ""
	case strings.Contains(string(out), "API key"):
		return proto.AuthOK, "API key", "" // (it prints part of the key)
	}
	return proto.AuthOK, "signed in", ""
}

// Copilot CLI has no command that tells whether it is signed in; a sign-in
// from the web UI leaves a note.
func copilotAuthState(r *Runner, t toolSpec, path string) (string, string, string) {
	if r.backendConfig(t.id).Existing {
		return proto.AuthUnknown, "the machine's own login, if any", ""
	}
	if _, err := os.Stat(filepath.Join(r.toolHome(t.id), signedInNote)); err == nil {
		return proto.AuthOK, "subscription", ""
	}
	return proto.AuthNone, "not signed in", ""
}

const signedInNote = ".signed-in"

func geminiAuthState(r *Runner, t toolSpec, path string) (string, string, string) {
	home := r.toolHome(t.id)
	if r.backendConfig(t.id).Existing {
		if os.Getenv("GEMINI_API_KEY") != "" {
			return proto.AuthOK, "GEMINI_API_KEY env", ""
		}
		if home = os.Getenv("GEMINI_CLI_HOME"); home == "" {
			home, _ = os.UserHomeDir()
		}
	}
	var acc struct {
		Active string `json:"active"`
	}
	if b, err := os.ReadFile(filepath.Join(home, ".gemini", "google_accounts.json")); err == nil {
		json.Unmarshal(b, &acc)
	}
	for _, f := range []string{"oauth_creds.json", "gemini-credentials.json"} {
		if _, err := os.Stat(filepath.Join(home, ".gemini", f)); err == nil {
			return proto.AuthOK, "Google account", acc.Active
		}
	}
	return proto.AuthNone, "not signed in", ""
}

// agyAuthState checks `agy login --status`, which exits 0 when signed in and
// prints e.g. "Signed in as user@example.com (Google OAuth).".
func agyAuthState(r *Runner, t toolSpec, path string) (string, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := r.toolCommand(ctx, t.id, path, "login", "--status")
	cmd.Env = r.agyCLIEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return proto.AuthUnknown, "", ""
	}
	if err != nil {
		return proto.AuthNone, "not signed in", ""
	}
	authText, account := parseAgyLoginStatus(string(out))
	return proto.AuthOK, authText, account
}

func parseAgyLoginStatus(out string) (authText, account string) {
	authText = "signed in"
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "Signed in as ")
		if !ok {
			continue
		}
		rest = strings.TrimSuffix(strings.TrimSpace(rest), ".")
		if i := strings.LastIndex(rest, " ("); i > 0 && strings.HasSuffix(rest, ")") {
			account = strings.TrimSpace(rest[:i])
			if m := strings.TrimSpace(rest[i+2 : len(rest)-1]); m != "" {
				authText = m
			}
		} else {
			account = rest
		}
		return authText, account
	}
	return authText, account
}
