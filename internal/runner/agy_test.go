package runner

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

func TestAgySessionSetModelAndUsage(t *testing.T) {
	s := agentSession(t, "agy", "acp")
	s.a.Model = "gemini-4-neon-high"
	log := runAgent(t, s)
	mustContain(t, log,
		`"backend":"agy"`,
		`"model":"gemini-4-neon-high"`,
		`model=gemini-4-neon-high; done`,
		`rate_limit_event`,
		`"gemini-5h"`,
		`"3p-weekly"`,
	)
	if s.sessionID != "s1" || s.isError {
		t.Fatalf("%q %v", s.sessionID, s.isError)
	}
}

func TestAgyIsolation(t *testing.T) {
	r := &Runner{cfg: Config{WorkDir: t.TempDir()}, tools: newToolbox()}
	base := []string{"PATH=/bin", "HOME=/home/real", "GEMINI_API_KEY=secret", "AGY_ADC_AUTH=true"}
	r.tools.cfg = map[string]proto.BackendConfig{"agy": {Enabled: true}}

	// ACP sessions keep real HOME (for git/cargo/ssh) and strip Google API keys;
	// isolation uses --gemini-dir instead.
	acpEnv := strings.Join(r.toolEnv("agy", base), "\n")
	if strings.Contains(acpEnv, "secret") || strings.Contains(acpEnv, "AGY_ADC_AUTH") {
		t.Fatal("leaked credentials in toolEnv:\n" + acpEnv)
	}
	mustContain(t, acpEnv, "HOME=/home/real", "NO_BROWSER=true", "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	args := backends["agy"].(acpBackend).args(r, "gemini-4-neon-high")
	joined := strings.Join(args, " ")
	mustContain(t, joined, "acp --dangerously-skip-permissions --disable-telemetry --gemini-dir "+filepath.Join(r.toolHome("agy"), ".gemini"))
	if strings.Contains(joined, "--model") {
		t.Fatalf("agy acp must not pass --model flag: %v", args)
	}

	// CLI subcommands (login, usage) isolate HOME to toolHome.
	cliEnv := strings.Join(r.agyCLIEnv(base), "\n")
	if strings.Contains(cliEnv, "HOME=/home/real") || strings.Contains(cliEnv, "secret") {
		t.Fatal("agyCLIEnv did not isolate HOME:\n" + cliEnv)
	}
	mustContain(t, cliEnv, "HOME="+r.toolHome("agy"))

	// With Existing=true, real HOME and env are kept and no --gemini-dir is added.
	r.tools.cfg["agy"] = proto.BackendConfig{Enabled: true, Existing: true}
	mustContain(t, strings.Join(r.agyCLIEnv(base), "\n"), "HOME=/home/real", "GEMINI_API_KEY=secret")
	if strings.Contains(strings.Join(backends["agy"].(acpBackend).args(r, ""), " "), "--gemini-dir") {
		t.Fatal("unexpected --gemini-dir with Existing=true")
	}
}

func TestParseAgyLoginStatus(t *testing.T) {
	auth, acc := parseAgyLoginStatus("Signed in as alice@example.com (Google OAuth).\n")
	if auth != "Google OAuth" || acc != "alice@example.com" {
		t.Fatalf("got auth=%q acc=%q", auth, acc)
	}
	auth, acc = parseAgyLoginStatus("Signed in as bob@example.com.\n")
	if auth != "signed in" || acc != "bob@example.com" {
		t.Fatalf("got auth=%q acc=%q", auth, acc)
	}
}

func TestParseAgyUsage(t *testing.T) {
	raw := []byte(`{"command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","remaining_fraction":0.95,"reset_time":"2026-12-28T00:53:16Z"},
			{"id":"gemini-5h","remaining_fraction":0.75,"reset_time":"2026-12-21T05:53:16Z"}
		]},
		{"name":"Claude and GPT models","buckets":[
			{"id":"3p-weekly","remaining_fraction":1},
			{"id":"3p-5h","remaining_fraction":1}
		]}
	]}}}`)
	got := parseAgyUsage(raw)
	if len(got) != 4 {
		t.Fatalf("got %d windows: %+v", len(got), got)
	}
	if math.Abs(got["gemini-5h"].Used-0.25) > 1e-9 || got["gemini-5h"].ResetsAt == 0 {
		t.Fatalf("gemini-5h: %+v", got["gemini-5h"])
	}
	if math.Abs(got["gemini-weekly"].Used-0.05) > 1e-9 || got["gemini-weekly"].ResetsAt == 0 {
		t.Fatalf("gemini-weekly: %+v", got["gemini-weekly"])
	}
	if got["3p-5h"].Used != 0 || got["3p-5h"].ResetsAt != 0 || got["3p-weekly"].Used != 0 || got["3p-weekly"].ResetsAt != 0 {
		t.Fatalf("3p: %+v %+v", got["3p-5h"], got["3p-weekly"])
	}
}

func TestAgyLogin(t *testing.T) {
	r, updates, dir := loginRunner(t, "#!/bin/sh\n")
	bin := filepath.Join(dir, "agy")
	os.WriteFile(bin, []byte(`#!/bin/sh
if [ "$1" = login ] && [ "$2" = --status ]; then
  [ -f "$HOME/.signed-in" ] && { echo "Signed in as agy@example.com (Google OAuth)."; exit 0; }
  echo "Error: not signed in" >&2; exit 1
fi
[ "$HOME" = "`+r.toolHome("agy")+`" ] || { echo "Error: not isolated" >&2; exit 1; }
printf 'Open this URL in a browser to sign in with Google:\n\n  https://accounts.google.com/o/oauth2/auth?client_id=test\n\nPaste the authorization code (or full callback URL) and press Enter:\n'
read code
if [ "$code" = "good-code" ]; then
  touch "$HOME/.signed-in"
  exit 0
fi
echo "Error: invalid code" >&2
exit 1
`), 0o755)
	t.Setenv("MC_AGY", bin)
	r.tools.cfg = map[string]proto.BackendConfig{"agy": {Enabled: true}}
	r.tools.info["agy"] = proto.BackendInfo{ID: "agy", Path: bin}

	r.startLogin("l1", "agy")
	u := nextUpdate(t, updates, proto.LoginWaiting)
	if u.URL != "https://accounts.google.com/o/oauth2/auth?client_id=test" || u.UserCode != "" {
		t.Fatalf("waiting: %+v", u)
	}
	r.currentLogin("l1").submit("good-code")
	nextUpdate(t, updates, proto.LoginDone)
	for r.currentLogin("l1") != nil {
		time.Sleep(20 * time.Millisecond)
	}
	if in := r.toolInfo("agy"); in.Auth != proto.AuthOK || in.Account != "agy@example.com" || in.AuthText != "Google OAuth" {
		t.Fatalf("after login: %+v", in)
	}
	for len(updates) > 0 {
		<-updates
	}

	r.startLogin("l1", "agy")
	nextUpdate(t, updates, proto.LoginWaiting)
	r.currentLogin("l1").submit("bad-code")
	if u := nextUpdate(t, updates, proto.LoginFailed); u.Error != "invalid code" {
		t.Fatalf("failed: %+v", u)
	}
}
