package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"mgent/internal/proto"
)

func TestParseAgents(t *testing.T) {
	for spec, want := range map[string][]agentChoice{
		"":                                    nil,
		"opus":                                {{"claude", "opus"}}, // as before there were several backends
		"codex":                               {{"codex", ""}},
		"codex:gpt-6.2-sol, claude:opus, *":   {{"codex", "gpt-6.2-sol"}, {"claude", "opus"}, {"*", ""}},
		"anthropic.claude-opus-5-5-v1:0":      {{"claude", "anthropic.claude-opus-5-5-v1:0"}}, // Bedrock ids have colons
		"Gemini : gemini-3.1-pro-preview,any": {{"gemini", "gemini-3.1-pro-preview"}, {"*", ""}},
	} {
		got := parseAgents(spec)
		if jsonStr(got) != jsonStr(want) {
			t.Errorf("%q: %v, want %v", spec, got, want)
		}
	}
}

func backendNode(model, cfg string, infos ...proto.BackendInfo) *Node {
	rep := ""
	if infos != nil {
		rep = jsonStr(infos)
	}
	n := &Node{Model: model}
	n.Backends = backendsFor(n, rep, cfg)
	return n
}

func TestChooseAgent(t *testing.T) {
	ok := func(id string) proto.BackendInfo { return proto.BackendInfo{ID: id, Path: "/x", Auth: proto.AuthOK} }
	none := func(id string) proto.BackendInfo { return proto.BackendInfo{ID: id, Path: "/x", Auth: proto.AuthNone} }
	on := `{"codex":{"enabled":true},"gemini":{"enabled":true}}`
	both := backendNode("opus, codex:gpt-x", on, ok("claude"), ok("codex"))
	for _, c := range []struct {
		name         string
		n            *Node
		spec, prefer string
		want         agentChoice
		can          bool
	}{
		{"old runner", backendNode("", ""), "opus", "", agentChoice{"claude", "opus"}, true},
		{"old runner, codex wanted", backendNode("", ""), "codex", "", agentChoice{}, false},
		{"found but not enabled", backendNode("", "", ok("claude"), ok("codex")), "codex", "", agentChoice{}, false},
		{"enabled", both, "codex", "", agentChoice{"codex", ""}, true}, // (the model is chosen later)
		{"own model", both, "codex:gpt-y", "", agentChoice{"codex", "gpt-y"}, true},
		{"machine order", both, "", "", agentChoice{"claude", ""}, true},
		{"keeps its backend", both, "", "codex", agentChoice{"codex", ""}, true},
		{"not kept against the spec", both, "claude", "codex", agentChoice{"claude", ""}, true},
		{"second choice", backendNode("", on, none("claude"), ok("codex")), "claude:opus, codex", "", agentChoice{"codex", ""}, true},
		{"signed out", backendNode("", on, none("claude"), ok("codex")), "claude", "", agentChoice{}, false},
		{"preferred, else any", backendNode("", on, none("claude"), ok("codex")), "gemini, *", "", agentChoice{"codex", ""}, true},
		{"nothing at all", backendNode("", "", none("claude")), "", "", agentChoice{}, false},
		{"claude off", backendNode("", `{"claude":{"enabled":false}}`, ok("claude")), "", "", agentChoice{}, false},
	} {
		got, can := chooseAgent(c.n, c.spec, c.prefer)
		if got != c.want || can != c.can {
			t.Errorf("%s: %v %v, want %v %v", c.name, got, can, c.want, c.can)
		}
	}
	p := &Project{Model: "claude", ReviewModel: "gemini"}
	i := &Issue{Model: "codex"}
	for kind, want := range map[string]string{"work": "codex", "review": "gemini"} {
		if got := agentSpec(kind, p, i); got != want {
			t.Errorf("%s: %s", kind, got)
		}
	}
}

// A machine with Codex gets the Codex issue, one without never does; the
// session is recorded with its backend and only resumed on it.
func TestBackendDispatch(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`INSERT INTO projects(slug,name,default_branch,review_mode,dispatch,created_at) VALUES('p','P','main','agent',1,0)`)
	var pid int64
	s.db.QueryRow(`SELECT id FROM projects WHERE slug='p'`).Scan(&pid)
	for _, id := range []string{"n1", "n2"} {
		s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES(?,?,'["worker","reviewer"]',4,?)`, id, id, now())
		s.db.Exec(`INSERT INTO node_projects(node_id,project_id) VALUES(?,?)`, id, pid)
		s.storeBackends(id, []proto.BackendInfo{{ID: "claude", Path: "/c", Auth: proto.AuthOK}, {ID: "codex", Path: "/x", Auth: proto.AuthOK}})
	}
	s.db.Exec(`INSERT INTO issues(project_id,number,title,body,status,priority,model,created_at,updated_at) VALUES(?,1,'t','','todo',2,'codex',0,0)`, pid)
	node := func(id string) *Node {
		n, err := s.node(id)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if len(s.claimWork(node("n1"), 4)) != 0 {
		t.Fatal("codex ran without being enabled")
	}
	p, _ := s.projectByID(pid)
	iss, _ := s.issueByID(1)
	if w := s.waitReason(p, iss, []*Node{node("n1")}, map[string]int{}, nil); !strings.Contains(w, "Codex") {
		t.Fatalf("reason: %q", w)
	}
	r := httptest.NewRequest("PATCH", "/x", strings.NewReader(`{"backends":{"codex":{"enabled":true}}}`))
	r.SetPathValue("id", "n2")
	s.apiUpdateNode(httptest.NewRecorder(), r)
	if c := s.backendConfig(node("n2"))["codex"]; !c.Enabled || c.Existing || c.Version != toolVersions["codex"] {
		t.Fatalf("config %+v", c)
	}
	if len(s.claimWork(node("n1"), 4)) != 0 {
		t.Fatal("wrong machine")
	}
	cmds := s.claimWork(node("n2"), 4)
	if len(cmds) != 1 || cmds[0].Assignment.Backend != "codex" || cmds[0].Assignment.Model != "" {
		t.Fatalf("%+v", cmds)
	}
	a := cmds[0].Assignment
	if !strings.Contains(a.SystemPrompt, "Codex CLI") || strings.Contains(a.SystemPrompt, "haiku") || strings.Contains(a.SystemPrompt, "%!") {
		t.Fatal(a.SystemPrompt[:400])
	}
	if run, _ := s.runByID(a.RunID); run.Backend != "codex" {
		t.Fatalf("run %+v", run)
	}

	id := s.startChatRun(p, node("n2"), "human", "hi")
	s.db.Exec(`UPDATE runs SET backend='codex', session_id='th1' WHERE id=?`, id)
	s.finishRun(id, proto.RunFinish{Status: "succeeded", SessionID: "th1"})
	s.drain("n2")
	s.startChatRun(p, node("n2"), "human", "more")
	if c := s.drain("n2"); len(c) != 1 || c[0].Assignment.Backend != "codex" || c[0].Assignment.ResumeSession != "th1" {
		t.Fatalf("chat did not stay on its backend: %+v", c[0].Assignment)
	}
	s.db.Exec(`UPDATE projects SET model='claude' WHERE id=?`, pid)
	p, _ = s.projectByID(pid)
	s.startChatRun(p, node("n2"), "human", "more")
	if c := s.drain("n2"); len(c) != 1 || c[0].Assignment.Backend != "claude" || c[0].Assignment.ResumeSession != "" {
		t.Fatal("resumed another backend's session")
	}
}

func TestOtherLogins(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES('n1','n1','["worker"]',1,?)`, now())
	setCanClaudeLogin("n1", true)
	start := func() (int, nodeLogin) {
		r := httptest.NewRequest("POST", "/x", nil)
		r.SetPathValue("id", "n1")
		r.SetPathValue("backend", "codex")
		w := httptest.NewRecorder()
		s.apiStartLogin(w, r)
		var l nodeLogin
		json.Unmarshal(w.Body.Bytes(), &l)
		return w.Code, l
	}
	if c, _ := start(); c != 409 {
		t.Fatalf("old runner: %d", c)
	}
	s.storeBackends("n1", []proto.BackendInfo{{ID: "codex", Path: "/x", Auth: proto.AuthNone}})
	n, _ := s.node("n1")
	yes, no := true, false
	if c, _ := start(); c != 409 {
		t.Fatalf("not enabled: %d", c)
	}
	s.setNodeBackend(n, "codex", &yes, &yes)
	if c, _ := start(); c != 409 {
		t.Fatalf("uses the machine's login: %d", c)
	}
	s.setNodeBackend(n, "codex", nil, &no)
	report := func(u proto.LoginUpdate) {
		r := httptest.NewRequest("POST", "/x", strings.NewReader(jsonStr(u)))
		s.runnerLogin(httptest.NewRecorder(), r.WithContext(context.WithValue(r.Context(), ctxNode, "n1")))
	}
	for _, c := range []struct {
		url, code, want string
	}{
		{"https://auth.openai.com/codex/device", "E2HT-NXMO0", proto.LoginWaiting},
		{"https://claude.ai/x", "E2HT-NXMO0", proto.LoginFailed},               // another vendor's site
		{"https://evil.auth.openai.com/", "E2HT-NXMO0", proto.LoginFailed},     // no subdomains here
		{"https://auth.openai.com/codex", "<b>call us</b>", proto.LoginFailed}, // not a code
	} {
		_, l := start()
		if cmds := s.drain("n1"); len(cmds) == 0 || cmds[len(cmds)-1].Backend != "codex" {
			t.Fatalf("%+v", cmds)
		}
		report(proto.LoginUpdate{ID: l.ID, Status: proto.LoginWaiting, URL: c.url, UserCode: c.code})
		if got := s.logins["n1"]; got.Status != c.want || (c.want == proto.LoginWaiting) != (got.UserCode == c.code) {
			t.Fatalf("%+v: %+v", c, got)
		}
		report(proto.LoginUpdate{ID: l.ID, Status: proto.LoginDone})
	}
}

// The model: the spec's, the project's for the agent, the machine's, the server's.
func TestModelFor(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{Model: "claude:opus, codex:gpt-m"}
	p := &Project{AgentModels: map[string]string{"codex": "gpt-p"}}
	s.setSetting("agent_models", `{"codex":"gpt-s","gemini":"gemini-s"}`)
	for _, c := range []struct {
		choice agentChoice
		want   string
	}{
		{agentChoice{"codex", "gpt-x"}, "gpt-x"},
		{agentChoice{"codex", ""}, "gpt-p"},
		{agentChoice{"claude", ""}, "opus"},
		{agentChoice{"gemini", ""}, "gemini-s"},
		{agentChoice{"copilot", ""}, ""},
	} {
		if got := s.modelFor(n, p, c.choice); got != c.want {
			t.Errorf("%v: %q, want %q", c.choice, got, c.want)
		}
	}
	if _, err := cleanModels(map[string]string{"codex": "gpt; rm -rf"}); err == nil {
		t.Error("accepted a bad model")
	}
	if m, _ := cleanModels(map[string]string{"claude": " sonnet[1m] ", "codex": ""}); jsonStr(m) != `{"claude":"sonnet[1m]"}` {
		t.Error(m)
	}
}

func TestAgyBackend(t *testing.T) {
	got := parseAgents("agy:gemini-4-neon-high, claude:opus")
	if len(got) != 2 || got[0] != (agentChoice{"agy", "gemini-4-neon-high"}) || got[1] != (agentChoice{"claude", "opus"}) {
		t.Fatalf("parseAgents: %+v", got)
	}
	if !isLoginURL("agy", "https://accounts.google.com/o/oauth2/auth?client_id=x") {
		t.Fatal("rejected valid agy Google OAuth URL")
	}
	if isLoginURL("agy", "https://evil.example.com/auth") {
		t.Fatal("accepted invalid agy login host")
	}
	if m, err := cleanModels(map[string]string{"agy": "gemini-4-neon-high"}); err != nil || m["agy"] != "gemini-4-neon-high" {
		t.Fatalf("cleanModels: %v %v", m, err)
	}
}
