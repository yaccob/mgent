package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// acpBackend drives CLIs that speak the Agent Client Protocol (Copilot,
// Gemini, Antigravity). They cannot take a message into a running turn: a
// second prompt cancels the first one, so messages wait for the turn to end.
type acpBackend struct {
	name string
	args func(r *Runner, model string) []string
	// setModel: select the model through ACP session/set_model instead of a CLI flag.
	setModel bool
	// maxWait is how long one call of our MCP tools may block before the CLI gives up on it.
	maxWait time.Duration
}

func (b acpBackend) id() string { return b.name }

var backends = map[string]backend{
	"claude": claudeBackend{},
	"codex":  codexBackend{},
	"copilot": acpBackend{name: "copilot", maxWait: 90 * time.Second, args: func(_ *Runner, model string) []string {
		// Its built-in GitHub tools would act with the GitHub account that pays for Copilot.
		args := []string{"--acp", "--allow-all", "--no-auto-update", "--disable-builtin-mcps"}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args
	}},
	"gemini": acpBackend{name: "gemini", maxWait: 9 * time.Minute, args: func(_ *Runner, model string) []string {
		args := []string{"--acp", "--skip-trust", "--approval-mode", "yolo"}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args
	}},
	"agy": acpBackend{name: "agy", maxWait: 9 * time.Minute, setModel: true, args: func(r *Runner, _ string) []string {
		args := []string{"acp", "--dangerously-skip-permissions", "--disable-telemetry"}
		if r != nil && !r.backendConfig("agy").Existing {
			dir := filepath.Join(r.toolHome("agy"), ".gemini")
			os.MkdirAll(dir, 0o700)
			args = append(args, "--gemini-dir", dir)
		}
		return args
	}},
}

type acpUpdate struct {
	Kind    string          `json:"sessionUpdate"`
	Content json.RawMessage `json:"content"` // a block or a list of them
	CallID  string          `json:"toolCallId"`
	Title   string          `json:"title"`
	Tool    string          `json:"kind"`
	Status  string          `json:"status"`
	Input   json.RawMessage `json:"rawInput"`
	Places  []struct {
		Path string `json:"path"`
	} `json:"locations"`
}

type acpBlock struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Path    string `json:"path"`
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
	Content struct {
		Text string `json:"text"`
	} `json:"content"`
}

func (b acpBackend) run(s *session, messages []string) error {
	if b.name == "gemini" {
		s.r.geminiSettings()
	}
	p, err := s.startAgent(b.name, b.args(s.r, s.a.Model)...)
	if err != nil {
		return err
	}
	// live: updates belong to our turn (loading a session replays its history).
	live := make(chan bool, 1)
	live <- false
	p.rpc.notify = func(method string, raw json.RawMessage) {
		on := <-live
		live <- on
		if !on || method != "session/update" {
			return
		}
		var n struct {
			SessionID string    `json:"sessionId"`
			Update    acpUpdate `json:"update"`
		}
		if json.Unmarshal(raw, &n) == nil && n.SessionID == s.sessionID {
			p.acpUpdate(n.Update)
		}
	}
	err = func() error {
		var caps struct {
			Agent struct {
				Load bool `json:"loadSession"`
			} `json:"agentCapabilities"`
		}
		if err := p.rpc.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, &caps); err != nil {
			return rpcFailure(b.name, err)
		}
		params := map[string]any{"cwd": s.dir, "mcpServers": []any{map[string]any{
			"name": "mgent", "command": s.r.self, "args": s.mcpArgs(b.maxWait),
			"env": []any{map[string]string{"name": "MC_TOKEN", "value": s.r.tok()}},
		}}}
		var sess struct {
			ID     string `json:"sessionId"`
			Models struct {
				Current string `json:"currentModelId"`
			} `json:"models"`
		}
		method := "session/new"
		if s.sessionID != "" {
			if !caps.Agent.Load {
				return errors.New(b.name + " cannot resume sessions")
			}
			method = "session/load"
			params["sessionId"] = s.sessionID
		}
		if err := p.rpc.call(method, params, &sess); err != nil {
			return rpcFailure(b.name+" "+method, err)
		}
		if sess.ID != "" {
			s.sessionID = sess.ID
		}
		if b.setModel && s.a.Model != "" {
			if err := p.rpc.call("session/set_model", map[string]any{"sessionId": s.sessionID, "modelId": s.a.Model}, nil); err != nil {
				return rpcFailure(b.name+" session/set_model", err)
			}
		}
		model := s.a.Model
		if model == "" {
			model = sess.Models.Current
		}
		p.emitInit(model)
		<-live
		live <- true
		p.begin()

		// There is no system prompt in ACP: the rules lead the first message.
		next := "<session_rules>\n" + s.a.SystemPrompt + s.environmentPrompt() + "</session_rules>\n\n" + strings.Join(messages, "\n\n")
		for {
			turn := p.rpc.start("session/prompt", map[string]any{"sessionId": s.sessionID,
				"prompt": []any{map[string]string{"type": "text", "text": next}}})
			var res struct {
				StopReason string         `json:"stopReason"`
				Usage      map[string]any `json:"usage"`
			}
			m := <-turn
			if err := finishCall(m, &res); err != nil {
				var re *rpcError
				if !errors.As(err, &re) {
					return err
				}
				p.turnEnd(rpcFailure(b.name, err).Error(), nil)
			} else {
				msg := ""
				switch res.StopReason {
				case "end_turn", "max_turn_requests", "max_tokens":
				default:
					msg = "the turn ended: " + res.StopReason
				}
				p.turnEnd(msg, res.Usage)
			}
			if b.name == "agy" && !s.isCancelled() {
				s.r.refreshAgyUsage(s)
			}
			q := p.take(true)
			if len(q) == 0 || s.isCancelled() {
				return nil
			}
			next = strings.Join(q, "\n\n")
		}
	}()
	p.stop()
	if s.isCancelled() {
		return nil
	}
	return err
}

// acpUpdate translates one update of the running turn. Called in order, on
// the reading goroutine; the turn's response comes after all its updates.
func (p *agentProc) acpUpdate(u acpUpdate) {
	switch u.Kind {
	case "agent_message_chunk", "agent_thought_chunk":
		var b acpBlock
		json.Unmarshal(u.Content, &b)
		if u.Kind == "agent_message_chunk" {
			p.say(b.Text)
		} else {
			p.ponder(b.Text)
		}
	case "tool_call", "tool_call_update":
		var blocks []acpBlock
		json.Unmarshal(u.Content, &blocks)
		if u.Kind == "tool_call" {
			name, in := acpTool(u, blocks)
			p.toolUse(u.CallID, name, in)
		}
		if u.Status == "completed" || u.Status == "failed" {
			var out []string
			for _, b := range blocks {
				if t := b.Content.Text; t != "" {
					out = append(out, t)
				}
			}
			p.toolResult(u.CallID, strings.Join(out, "\n"), u.Status == "failed")
		}
	}
}

// acpTool names a tool call the way Claude's tools are named.
func acpTool(u acpUpdate, blocks []acpBlock) (string, map[string]any) {
	in := jsonObject(u.Input)
	if in == nil {
		in = map[string]any{}
	}
	if t, ok := strings.CutPrefix(u.Title, "mcp__mgent__"); ok {
		return "mcp__mgent__" + t, in
	}
	if t, ok := strings.CutPrefix(u.Title, "mgent-"); ok { // Copilot: server-tool
		return "mcp__mgent__" + t, in
	}
	if t, ok := strings.CutPrefix(u.Title, "mgent/"); ok {
		return "mcp__mgent__" + t, in
	}
	if t, ok := strings.CutPrefix(u.CallID, "mcp_mgent_"); ok { // Gemini: in the call id
		t, _, _ = strings.Cut(t, "__")
		if len(in) == 0 {
			in["description"] = u.Title
		}
		return "mcp__mgent__" + t, in
	}
	path := ""
	if len(u.Places) > 0 {
		path = u.Places[0].Path
	}
	for _, b := range blocks {
		if b.Type == "diff" {
			return "Edit", map[string]any{"file_path": b.Path, "old_string": b.OldText, "new_string": b.NewText}
		}
	}
	def := func(k, v string) {
		if _, ok := in[k]; !ok && v != "" {
			in[k] = v
		}
	}
	switch u.Tool {
	case "execute":
		def("command", u.Title)
		return "Bash", in
	case "read":
		def("file_path", path)
		def("description", u.Title)
		return "Read", in
	case "edit", "delete", "move":
		def("file_path", path)
		def("description", u.Title)
		return "Edit", in
	case "search":
		def("pattern", u.Title)
		return "Grep", in
	case "fetch":
		def("description", u.Title)
		return "WebFetch", in
	}
	name := u.Title
	if name == "" {
		name = "tool"
	}
	if len(in) == 0 {
		in["description"] = u.Title
	}
	return name, in
}

// geminiSettings selects the Google login in a private configuration, so that
// sessions don't ask how to sign in.
func (r *Runner) geminiSettings() {
	if r.backendConfig("gemini").Existing {
		return
	}
	dir := filepath.Join(r.toolHome("gemini"), ".gemini")
	path := filepath.Join(dir, "settings.json")
	if _, err := os.Stat(path); err == nil {
		return // `authenticate` wrote it
	}
	os.MkdirAll(dir, 0o700)
	os.WriteFile(path, []byte(`{"security":{"auth":{"selectedType":"oauth-personal"}},"general":{"enableAutoUpdate":false},"privacy":{"usageStatisticsEnabled":false}}`), 0o600)
}
