package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

// The fake agents are this test binary, talking the CLIs' protocols.
func TestMain(m *testing.M) {
	switch os.Getenv("FAKE_AGENT") {
	case "codex":
		fakeCodex()
		return
	case "acp":
		fakeACP()
		return
	}
	os.Exit(m.Run())
}

type fakeMsg struct {
	ID     any            `json:"id,omitempty"`
	Method string         `json:"method,omitempty"`
	Params map[string]any `json:"params,omitempty"`
	Result any            `json:"result,omitempty"`
	Error  any            `json:"error,omitempty"`
}

func fakeLoop(handle func(m fakeMsg, send func(fakeMsg))) {
	enc, dec := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	for {
		var m fakeMsg
		if dec.Decode(&m) != nil {
			return
		}
		handle(m, func(x fakeMsg) { enc.Encode(x) })
	}
}

func fakeText(m fakeMsg, key string) string {
	l, _ := m.Params[key].([]any)
	if len(l) == 0 {
		return ""
	}
	return l[0].(map[string]any)["text"].(string)
}

// fakeCodex ends its first turn when it is steered; a second steer comes too late.
func fakeCodex() {
	turn := 0
	note := func(send func(fakeMsg), method string, p map[string]any) {
		p["threadId"] = "th1"
		send(fakeMsg{Method: method, Params: p})
	}
	end := func(send func(fakeMsg), id, text string) {
		note(send, "item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "m" + id, "text": text}})
		note(send, "turn/completed", map[string]any{"turn": map[string]any{"id": id, "status": "completed"}})
	}
	fakeLoop(func(m fakeMsg, send func(fakeMsg)) {
		switch m.Method {
		case "initialize":
			send(fakeMsg{ID: m.ID, Result: map[string]any{}})
		case "thread/start", "thread/resume":
			if m.Params["approvalPolicy"] != "never" || !strings.Contains(m.Params["developerInstructions"].(string), "RULES") {
				send(fakeMsg{ID: m.ID, Error: map[string]any{"code": 1, "message": "bad params"}})
				return
			}
			send(fakeMsg{ID: m.ID, Result: map[string]any{"model": "gpt-x", "thread": map[string]any{"id": "th1"}}})
			// Another thread's events must not end ours.
			send(fakeMsg{Method: "turn/completed", Params: map[string]any{"threadId": "sub", "turn": map[string]any{"id": "t1", "status": "completed"}}})
		case "turn/start":
			turn++
			id := []string{"", "t1", "t2", "t3"}[turn]
			send(fakeMsg{ID: m.ID, Result: map[string]any{"turn": map[string]any{"id": id}}})
			if turn == 1 {
				note(send, "item/started", map[string]any{"item": map[string]any{"type": "commandExecution", "id": "c1", "command": "make test", "status": "inProgress"}})
				note(send, "item/completed", map[string]any{"item": map[string]any{"type": "commandExecution", "id": "c1", "command": "make test", "status": "completed", "exitCode": 2, "aggregatedOutput": "boom"}})
				note(send, "item/completed", map[string]any{"item": map[string]any{"type": "fileChange", "id": "f1", "status": "completed", "changes": []any{map[string]any{"path": "a.go", "kind": map[string]any{"type": "update"}, "diff": "@@ -1 +1 @@\n-old\n+new\n"}}}})
				return
			}
			end(send, id, "second: "+fakeText(m, "input"))
		case "turn/steer":
			if turn == 1 && m.Params["expectedTurnId"] == "t1" && fakeText(m, "input") == "hurry" {
				send(fakeMsg{ID: m.ID, Result: map[string]any{"turnId": "t1"}})
				return
			}
			send(fakeMsg{ID: m.ID, Error: map[string]any{"code": -32600, "message": "no active turn to steer"}})
			end(send, "t1", "first")
		}
	})
}

// fakeACP replays history on load and finishes a prompt after a while.
func fakeACP() {
	if len(os.Args) > 1 && os.Args[1] == "usage" {
		os.Stdout.WriteString(`{"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.8,"reset_time":"2099-01-01T05:00:00Z"},{"id":"gemini-weekly","remaining_fraction":0.9,"reset_time":"2099-01-07T00:00:00Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":1},{"id":"3p-weekly","remaining_fraction":1}]}]}}}` + "\n")
		return
	}
	update := func(send func(fakeMsg), u map[string]any) {
		send(fakeMsg{Method: "session/update", Params: map[string]any{"sessionId": "s1", "update": u}})
	}
	chunk := func(t string) map[string]any {
		return map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": t}}
	}
	busy := make(chan bool, 1)
	selectedModel := ""
	fakeLoop(func(m fakeMsg, send func(fakeMsg)) {
		switch m.Method {
		case "initialize":
			send(fakeMsg{ID: m.ID, Result: map[string]any{"agentCapabilities": map[string]any{"loadSession": true}}})
		case "session/new":
			send(fakeMsg{ID: m.ID, Result: map[string]any{"sessionId": "s1", "models": map[string]any{"currentModelId": "m1"}}})
		case "session/load":
			update(send, chunk("OLD HISTORY"))
			send(fakeMsg{ID: m.ID, Result: map[string]any{}})
		case "session/set_model":
			selectedModel, _ = m.Params["modelId"].(string)
			send(fakeMsg{ID: m.ID, Result: map[string]any{}})
		case "session/prompt":
			select {
			case busy <- true:
			default: // like the real ones: a prompt during a turn cancels it
				os.Exit(3)
			}
			text := fakeText(m, "prompt")
			go func() {
				update(send, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "mcp_mgent_ask_human__x", "title": "ask_human(a: b)", "status": "in_progress"})
				update(send, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "mcp_mgent_ask_human__x", "status": "completed", "content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "yes"}}}})
				time.Sleep(700 * time.Millisecond)
				if strings.Contains(text, "RULES") {
					update(send, chunk("got the rules; "))
				}
				if selectedModel != "" {
					update(send, chunk("model="+selectedModel+"; "))
				}
				update(send, chunk("done"))
				<-busy
				send(fakeMsg{ID: m.ID, Result: map[string]any{"stopReason": "end_turn", "usage": map[string]any{"inputTokens": 3}}})
			}()
		}
	})
}

func agentSession(t *testing.T, id, kind string) *session {
	t.Helper()
	t.Setenv("FAKE_AGENT", kind)
	self, _ := os.Executable()
	r := &Runner{cfg: Config{WorkDir: t.TempDir(), Server: "http://127.0.0.1:1"}, self: self, tools: newToolbox()}
	r.tools.cfg = map[string]proto.BackendConfig{id: {Enabled: true}}
	r.tools.info[id] = proto.BackendInfo{ID: id, Path: self}
	s := newSession(r, &proto.Assignment{RunID: "r1", Backend: id, SystemPrompt: "RULES"})
	s.dir = t.TempDir()
	return s
}

var sendDelay = 150 * time.Millisecond

// runAgent runs a session, sending msgs once the first event arrived.
func runAgent(t *testing.T, s *session, msgs ...string) string {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.backend.run(s, []string{"task"}) }()
	go func() {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			s.mu.Lock()
			ready := s.input != nil
			s.mu.Unlock()
			if ready {
				break
			}
		}
		for _, m := range msgs {
			time.Sleep(sendDelay)
			s.sendUser(m)
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%v\n%s", err, s.stderr.String())
		}
	case <-time.After(20 * time.Second):
		s.cancel()
		t.Fatal("session hung")
	}
	var b strings.Builder
	for len(s.events) > 0 {
		e := <-s.events
		b.WriteString(e.Type + " " + string(e.Data) + "\n")
	}
	return b.String()
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Fatalf("missing %q in\n%s", p, s)
		}
	}
}

func TestCodexSession(t *testing.T) {
	s := agentSession(t, "codex", "codex")
	log := runAgent(t, s, "hurry", "too late")
	mustContain(t, log, `"backend":"codex"`, `"model":"gpt-x"`, `"name":"Bash"`, `"command":"make test"`, `"content":"boom"`, `"is_error":true`,
		`"old_string":"old"`, `"new_string":"new"`, `"result":"first"`, `"result":"second: too late"`)
	if s.sessionID != "th1" || s.result != "second: too late" || s.isError || len(s.leftover) > 0 {
		t.Fatalf("%q %q %v %v", s.sessionID, s.result, s.isError, s.leftover)
	}
}

func TestACPSession(t *testing.T) {
	for _, resume := range []string{"", "s1"} {
		s := agentSession(t, "gemini", "acp")
		s.sessionID = resume
		log := runAgent(t, s, "one more thing") // must wait for the turn's end
		mustContain(t, log, `"name":"mcp__mgent__ask_human"`, `"content":"yes"`, `"result":"got the rules; done"`, `"result":"done"`)
		if strings.Contains(log, "OLD HISTORY") {
			t.Fatal("replayed history was reported as new")
		}
		if s.sessionID != "s1" || s.result != "done" || len(s.leftover) > 0 {
			t.Fatalf("%q %q %v", s.sessionID, s.result, s.leftover)
		}
	}
}

func TestAgentCancel(t *testing.T) {
	s := agentSession(t, "codex", "codex") // never ends its turn by itself
	done := make(chan error, 1)
	go func() { done <- s.backend.run(s, []string{"task"}) }()
	time.Sleep(500 * time.Millisecond)
	s.cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not end the session")
	}
}

func TestToolIsolation(t *testing.T) {
	r := &Runner{cfg: Config{WorkDir: t.TempDir()}, tools: newToolbox()}
	base := []string{"PATH=/bin", "GH_TOKEN=secret", "GITHUB_TOKEN=secret", "DBUS_SESSION_BUS_ADDRESS=x", "COPILOT_HOME=/home/me/.copilot"}
	r.tools.cfg = map[string]proto.BackendConfig{"copilot": {Enabled: true}}
	env := strings.Join(r.toolEnv("copilot", base), "\n")
	if strings.Contains(env, "secret") || strings.Contains(env, "DBUS") || strings.Contains(env, "/home/me") {
		t.Fatal("inherited a login:\n" + env)
	}
	mustContain(t, env, "PATH=/bin", "COPILOT_HOME="+r.toolHome("copilot"), "GH_CONFIG_DIR="+r.toolHome("copilot"))
	r.tools.cfg["copilot"] = proto.BackendConfig{Enabled: true, Existing: true}
	mustContain(t, strings.Join(r.toolEnv("copilot", base), "\n"), "GH_TOKEN=secret", "COPILOT_HOME=/home/me/.copilot")
}

func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for n, c := range files {
		tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(c)), Typeflag: tar.TypeReg})
		tw.Write([]byte(c))
	}
	tw.Close()
	gz.Close()
	return b.Bytes()
}

func TestProvision(t *testing.T) {
	pkg := tgz(t, map[string]string{"package/vendor/x/bin/codex": "#!/bin/sh\necho codex-cli 1.2.3\n", "package/package.json": "{}"})
	evil := tgz(t, map[string]string{"package/../../../evil": "x", "package/codex": "x"})
	sri := func(b []byte) string {
		h := sha512.Sum512(b)
		return "sha512-" + base64.StdEncoding.EncodeToString(h[:])
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/pkg.tgz":
			w.Write(pkg)
		case r.URL.Path == "/evil.tgz":
			w.Write(evil)
		default:
			d := map[string]string{"tarball": srv.URL + "/pkg.tgz", "integrity": sri(pkg)}
			switch {
			case strings.Contains(r.URL.Path, "/6.6.6"):
				d["integrity"] = sri([]byte("something else"))
			case strings.Contains(r.URL.Path, "/7.7.7"):
				d["tarball"], d["integrity"] = srv.URL+"/evil.tgz", sri(evil)
			case strings.Contains(r.URL.Path, "/8.8.8"):
				d["tarball"] = "http://elsewhere.example/pkg.tgz"
			}
			json.NewEncoder(w).Encode(map[string]any{"dist": d})
		}
	}))
	defer srv.Close()
	old := npmRegistry
	npmRegistry = srv.URL
	defer func() { npmRegistry = old }()
	r := &Runner{cfg: Config{WorkDir: t.TempDir()}, tools: newToolbox()}
	for v, want := range map[string]string{"6.6.6": "checksum", "7.7.7": "unsafe path", "8.8.8": "unexpected download", "../x": "bad version"} {
		if err := r.provision("codex", v); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", v, err)
		}
		if r.provisionedPath("codex", v) != "" {
			t.Fatalf("%s was installed", v)
		}
	}
	if err := r.provision("codex", "1.2.3"); err != nil {
		t.Fatal(err)
	}
	p := r.provisionedPath("codex", "1.2.3")
	if out := cmdOut(p, "--version"); out != "codex-cli 1.2.3" {
		t.Fatalf("%q: %q", p, out)
	}
	if m, _ := filepath.Glob(filepath.Join(r.cfg.WorkDir, "tools", "codex", ".new-*")); len(m) > 0 {
		t.Fatalf("leftovers: %v", m)
	}
}

func TestDeviceLogin(t *testing.T) {
	r, updates, dir := loginRunner(t, "#!/bin/sh\n")
	bin := filepath.Join(dir, "codex")
	os.WriteFile(bin, []byte(`#!/bin/sh
if [ "$2" = status ]; then echo "Not logged in" >&2; exit 1; fi
[ "$CODEX_HOME" = "`+r.toolHome("codex")+`" ] || { echo "not isolated"; exit 1; }
printf '1. Open this link\n   \033[94mhttps://auth.openai.com/codex/device\033[0m\n\n2. Enter this one-time code\n   \033[94mE2HT-NXMO0\033[0m\n'
sleep 1; [ -f "`+dir+`/deny" ] && { echo "Error: denied" >&2; exit 1; }
exit 0
`), 0o755)
	t.Setenv("MC_CODEX", bin) // never the machine's own
	r.tools.cfg = map[string]proto.BackendConfig{"codex": {Enabled: true}}
	r.tools.info["codex"] = proto.BackendInfo{ID: "codex", Path: bin}
	r.startLogin("l1", "codex")
	u := nextUpdate(t, updates, proto.LoginWaiting)
	if u.URL != "https://auth.openai.com/codex/device" || u.UserCode != "E2HT-NXMO0" {
		t.Fatalf("%+v", u)
	}
	nextUpdate(t, updates, proto.LoginDone)
	for r.currentLogin("l1") != nil { // it reports the refreshed state of the CLIs first
		time.Sleep(20 * time.Millisecond)
	}
	for len(updates) > 0 {
		<-updates
	}
	os.WriteFile(filepath.Join(dir, "deny"), nil, 0o644)
	r.startLogin("l1", "codex")
	nextUpdate(t, updates, proto.LoginWaiting)
	if u := nextUpdate(t, updates, proto.LoginFailed); u.Error != "Error: denied" {
		t.Fatalf("%+v", u)
	}
}

// TestRealAgents runs real CLIs against a fake model. Run it without network
// and without an inherited environment:
//
//	MC_REAL="codex=/path/to/codex copilot=… gemini=…/gemini.js" MC_REAL_SELF=/path/to/mgent-runner
func TestRealAgents(t *testing.T) {
	if os.Getenv("MC_REAL") == "" {
		t.Skip("MC_REAL not set")
	}
	sendDelay = time.Second
	defer func() { sendDelay = 150 * time.Millisecond }()
	for _, kv := range strings.Fields(os.Getenv("MC_REAL")) {
		id, path, _ := strings.Cut(kv, "=")
		t.Run(id, func(t *testing.T) { realAgent(t, id, path) })
	}
}

func realAgent(t *testing.T, id, path string) {
	calls, step, mcp := 0, 0, 0
	var seen strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		b.ReadFrom(r.Body)
		if r.URL.Path == "/api/agent/call" {
			mcp++
			json.NewEncoder(w).Encode(proto.AgentResult{Text: "MCP-ANSWER"})
			return
		}
		seen.Write(b.Bytes())
		calls++
		sse := func(ev ...any) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, e := range ev {
				j, _ := json.Marshal(e)
				w.Write([]byte("data: " + string(j) + "\n\n"))
			}
		}
		type M = map[string]any
		sh := "echo hi; touch made; sleep 2"
		switch {
		case strings.HasSuffix(r.URL.Path, "/responses"):
			step++
			item := M{"type": "message", "role": "assistant", "id": "m", "content": []any{M{"type": "output_text", "text": "all done"}}}
			if step == 1 {
				item = M{"type": "custom_tool_call", "id": "f1", "call_id": "c1", "name": "exec", "input": "const r = await tools.exec_command({cmd:'" + sh + "'}); text(r)"}
			} else if step == 2 {
				item = M{"type": "custom_tool_call", "id": "f2", "call_id": "c2", "name": "exec", "input": "await new Promise(r => setTimeout(r, 4000)); text(await tools.mcp__mgent__list_issues({}))"}
			}
			sse(M{"type": "response.created", "response": M{"id": "r"}}, M{"type": "response.output_item.done", "output_index": 0, "item": item},
				M{"type": "response.completed", "response": M{"id": "r", "usage": M{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			step++
			d, fin := M{"role": "assistant", "content": "all done"}, "stop"
			call := func(n, a string) {
				d, fin = M{"role": "assistant", "tool_calls": []any{M{"index": 0, "id": "c" + n, "type": "function", "function": M{"name": n, "arguments": a}}}}, "tool_calls"
			}
			if step == 1 {
				call("bash", `{"command":"`+sh+`","description":"x"}`)
			} else if step == 2 {
				call("mgent-list_issues", `{}`)
			}
			sse(M{"id": "x", "object": "chat.completion.chunk", "choices": []any{M{"index": 0, "delta": d, "finish_reason": nil}}},
				M{"id": "x", "object": "chat.completion.chunk", "choices": []any{M{"index": 0, "delta": M{}, "finish_reason": fin}}})
			w.Write([]byte("data: [DONE]\n\n"))
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			step++
			part := M{"text": "all done"}
			if step == 1 {
				part = M{"functionCall": M{"name": "run_shell_command", "args": M{"command": sh, "description": "x"}}}
			} else if step == 2 {
				part = M{"functionCall": M{"name": "mcp_mgent_list_issues", "args": M{}}}
			}
			sse(M{"candidates": []any{M{"content": M{"role": "model", "parts": []any{part}}, "finishReason": "STOP", "index": 0}}, "usageMetadata": M{"totalTokenCount": 2}})
		default:
			w.Write([]byte(`{"data":[],"models":[],"totalTokens":1}`))
		}
	}))
	defer srv.Close()
	wd := t.TempDir()
	r := &Runner{cfg: Config{WorkDir: wd, Server: srv.URL}, self: os.Getenv("MC_REAL_SELF"), tools: newToolbox()}
	r.tools.cfg = map[string]proto.BackendConfig{id: {Enabled: true}}
	r.tools.info[id] = proto.BackendInfo{ID: id, Path: path}
	model := ""
	switch id {
	case "codex":
		os.MkdirAll(r.toolHome(id), 0o700)
		os.WriteFile(filepath.Join(r.toolHome(id), "config.toml"), []byte("model_provider = \"fake\"\n[model_providers.fake]\nname = \"fake\"\nbase_url = \""+srv.URL+"/v1\"\nwire_api = \"responses\"\n"), 0o600)
	case "copilot":
		model = "gpt-4.1"
		t.Setenv("COPILOT_OFFLINE", "true")
		t.Setenv("COPILOT_PROVIDER_BASE_URL", srv.URL+"/v1")
		t.Setenv("COPILOT_PROVIDER_API_KEY", "fake")
		t.Setenv("COPILOT_CACHE_HOME", filepath.Join(wd, "cache"))
	case "gemini":
		model = "gemini-2.5-pro"
		r.tools.cfg[id] = proto.BackendConfig{Enabled: true, Existing: true}
		t.Setenv("GEMINI_CLI_HOME", filepath.Join(wd, "gm"))
		t.Setenv("GEMINI_API_KEY", "fake")
		t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL)
		os.MkdirAll(filepath.Join(wd, "gm", ".gemini"), 0o700)
		os.WriteFile(filepath.Join(wd, "gm", ".gemini", "settings.json"), []byte(`{"security":{"auth":{"selectedType":"gemini-api-key"}}}`), 0o600)
	}
	ws := t.TempDir()
	exec.Command("git", "init", "-q", ws).Run()
	run := func(resume string, msgs ...string) (*session, string) {
		step = 0
		s := newSession(r, &proto.Assignment{RunID: "r1", Backend: id, SystemPrompt: "RULES-MARK", Model: model})
		s.dir, s.sessionID = ws, resume
		if resume != "" {
			step = 2
		}
		return s, runAgent(t, s, msgs...)
	}
	s, log := run("", "MESSAGE-MARK")
	mustContain(t, log, `"name":"Bash"`, "touch made", `"name":"mcp__mgent__list_issues"`, "MCP-ANSWER", `"result":"all done"`)
	mustContain(t, seen.String(), "RULES-MARK", "MESSAGE-MARK")
	if _, err := os.Stat(filepath.Join(ws, "made")); err != nil || mcp != 1 || s.sessionID == "" {
		t.Fatalf("made: %v, mcp calls %d, session %q\n%s", err, mcp, s.sessionID, log)
	}
	if strings.Count(log, `"is_error":true`) > 0 {
		t.Fatal(log)
	}
	first := s.sessionID
	seen.Reset()
	s, log = run(first)
	mustContain(t, seen.String(), "touch made") // it has the conversation
	if s.sessionID != first || strings.Contains(log, "touch made") {
		t.Fatalf("resumed as %q\n%s", s.sessionID, log)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	<-ctx.Done()
	if out, _ := exec.Command("pgrep", "-f", wd).Output(); len(bytes.TrimSpace(out)) > 0 {
		t.Logf("still running: %s", out)
	}
}

// TestRealProvision downloads the real packages (MC_REAL_PROVISION="codex@0.172.0 …").
func TestRealProvision(t *testing.T) {
	list := strings.Fields(os.Getenv("MC_REAL_PROVISION"))
	if len(list) == 0 {
		t.Skip("MC_REAL_PROVISION not set")
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", t.TempDir())
	r := &Runner{cfg: Config{WorkDir: t.TempDir()}, tools: newToolbox()}
	if os.Getenv("MC_REAL_NODE") != "" {
		if err := r.provisionNode(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Log(r.nodePath(), cmdOut(r.nodePath(), "--version"))
	}
	r.tools.cfg = map[string]proto.BackendConfig{}
	for _, x := range list {
		id, v, _ := strings.Cut(x, "@")
		if err := r.provision(id, v); err != nil {
			t.Fatal(id, err)
		}
		out, err := r.toolCommand(context.Background(), id, r.provisionedPath(id, v), "--version").Output()
		t.Logf("%s: %s %q %v", id, r.provisionedPath(id, v), strings.TrimSpace(string(out)), err)
		if !strings.Contains(string(out), v) {
			t.Errorf("%s: wrong version", id)
		}
	}
}

// Gemini's sign-in: messages, terminal control and the prompt share one stream,
// a rejected code is followed by a new address.
func TestGeminiLogin(t *testing.T) {
	r, updates, dir := loginRunner(t, "#!/bin/sh\n")
	bin := filepath.Join(dir, "gemini")
	os.WriteFile(bin, []byte(`#!/bin/sh
[ "$GEMINI_CLI_HOME" = "`+r.toolHome("gemini")+`" ] || exit 1
read -r x; echo '{"jsonrpc":"2.0","id":1,"result":{}}'
read -r x; printf '\033[?1049h\033[2JPlease visit the following URL to authorize the application:\n\nhttps://accounts.google.com/o/1\n\nEnter the authorization code: '
read -r c; printf '%s\r\nFailed to authenticate with authorization code:invalid_grant\n' "$c"
printf 'Please visit the following URL to authorize the application:\n\nhttps://accounts.google.com/o/2\n\nEnter the authorization code: '
read -r c; [ "$c" = good ] || exit 1
mkdir -p "$GEMINI_CLI_HOME/.gemini"; echo '{"active":"jane"}' > "$GEMINI_CLI_HOME/.gemini/google_accounts.json"; echo '{}' > "$GEMINI_CLI_HOME/.gemini/oauth_creds.json"
printf 'good\r\n\033[?1049h{"jsonrpc":"2.0","id":2,"result":{}}\n'
sleep 60
`), 0o755)
	t.Setenv("MC_GEMINI", bin)
	r.tools.cfg = map[string]proto.BackendConfig{"gemini": {Enabled: true}}
	r.tools.info["gemini"] = proto.BackendInfo{ID: "gemini", Path: bin}
	r.startLogin("l1", "gemini")
	if u := nextUpdate(t, updates, proto.LoginWaiting); u.URL != "https://accounts.google.com/o/1" || u.UserCode != "" {
		t.Fatalf("%+v", u)
	}
	r.currentLogin("l1").submit("bad")
	if u := nextUpdate(t, updates, proto.LoginWaiting); u.URL != "https://accounts.google.com/o/2" || !strings.Contains(u.Error, "invalid_grant") {
		t.Fatalf("%+v", u)
	}
	r.currentLogin("l1").submit("go od")
	nextUpdate(t, updates, proto.LoginDone)
	if st, _, acc := geminiAuthState(r, tools["gemini"], bin); st != proto.AuthOK || acc != "jane" {
		t.Fatal(st, acc)
	}
}

// TestRealModels lists the models of real CLIs (MC_REAL="claude=… codex=…").
// Run without network: Copilot and Gemini are given a fake provider.
func TestRealModels(t *testing.T) {
	list := strings.Fields(os.Getenv("MC_REAL"))
	if len(list) == 0 {
		t.Skip("MC_REAL not set")
	}
	wd := t.TempDir()
	t.Setenv("COPILOT_OFFLINE", "true")
	t.Setenv("COPILOT_PROVIDER_BASE_URL", "http://127.0.0.1:9/v1")
	t.Setenv("COPILOT_PROVIDER_API_KEY", "fake")
	t.Setenv("COPILOT_MODEL", "fake-model")
	t.Setenv("GEMINI_API_KEY", "fake")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "http://127.0.0.1:9")
	r := &Runner{cfg: Config{WorkDir: wd}, tools: newToolbox()}
	r.tools.cfg = map[string]proto.BackendConfig{}
	for _, x := range list {
		id, path, _ := strings.Cut(x, "=")
		r.tools.cfg[id] = proto.BackendConfig{Enabled: true, Existing: true} // (the fake keys come from the environment)
		start := time.Now()
		models, err := r.listModels(id, path)
		if err != nil || len(models) == 0 {
			t.Errorf("%s: %v", id, err)
			continue
		}
		defs := 0
		for _, m := range models {
			if m.Default {
				defs++
			}
		}
		t.Logf("%s (%v): %d models, %d default: %+v", id, time.Since(start).Round(time.Millisecond), len(models), defs, models[0])
		if defs != 1 {
			t.Errorf("%s: %d defaults", id, defs)
		}
	}
}
