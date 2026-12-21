package server

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"mgent/internal/proto"
)

// Signing a machine's agent CLIs in from the web UI: the runner starts the
// CLI's own sign-in and reports its URL. Claude and Gemini show the human a
// code that goes back to the runner; Codex and Copilot give a code to enter at
// the URL. Kept in memory only; codes are neither stored nor logged, and
// credentials never reach the server.

type nodeLogin struct {
	ID        string `json:"id"`
	Backend   string `json:"backend"`
	UserCode  string `json:"user_code,omitempty"` // to be entered at URL
	Status    string `json:"status"`
	URL       string `json:"url,omitempty"`
	Error     string `json:"error,omitempty"`
	Account   string `json:"account,omitempty"` // when done
	StartedAt int64  `json:"started_at"`
	updatedAt int64
}

func (l *nodeLogin) active() bool {
	return l.Status == proto.LoginStarting || l.Status == proto.LoginWaiting || l.Status == proto.LoginVerifying
}

// How long a machine may stay silent before a sign-in counts as failed
// (longer than the runner's own limits, which normally end it).
var loginSilence = map[string]time.Duration{
	proto.LoginStarting:  60 * time.Second,
	proto.LoginWaiting:   16 * time.Minute,
	proto.LoginVerifying: 2 * time.Minute,
}

// Runners that can do this (older ones would ignore the commands).
var loginCapable = map[string]bool{} // node id (guarded by loadMu)

func setCanClaudeLogin(nodeID string, v bool) {
	loadMu.Lock()
	loginCapable[nodeID] = v
	loadMu.Unlock()
}

func canClaudeLogin(nodeID string) bool {
	loadMu.Lock()
	defer loadMu.Unlock()
	return loginCapable[nodeID]
}

// loginOf returns the latest sign-in of a machine, or nil. Call with loginMu held.
func (s *Server) loginOf(nodeID string) *nodeLogin {
	l := s.logins[nodeID]
	if l != nil && l.active() && now()-l.updatedAt > loginSilence[l.Status].Milliseconds() {
		l.Status, l.URL, l.Error = proto.LoginFailed, "", "The machine did not respond in time — try again."
	}
	return l
}

func (s *Server) loginChanged(nodeID string) {
	s.emit(event{Type: "claude_login", Data: map[string]string{"node_id": nodeID}})
}

// abortLogin fails a running sign-in whose process is gone.
func (s *Server) abortLogin(nodeID, reason string) {
	s.loginMu.Lock()
	l := s.loginOf(nodeID)
	changed := l != nil && l.active()
	if changed {
		l.Status, l.URL, l.Error = proto.LoginFailed, "", reason
	}
	s.loginMu.Unlock()
	if changed {
		s.loginChanged(nodeID)
	}
}

func (s *Server) loginNode(w http.ResponseWriter, r *http.Request) *Node {
	if !isBackend(r.PathValue("backend")) {
		httpErr(w, 404, "unknown agent CLI")
		return nil
	}
	n, err := s.node(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, "machine not found")
		return nil
	}
	return n
}

// writeLogin answers with a snapshot (null if there is no sign-in). Call with loginMu held.
func writeLogin(w http.ResponseWriter, l *nodeLogin) {
	w.Header().Set("Cache-Control", "no-store")
	if l == nil {
		writeJSON(w, nil)
		return
	}
	writeJSON(w, *l)
}

func (s *Server) apiNodeLogin(w http.ResponseWriter, r *http.Request) {
	n := s.loginNode(w, r)
	if n == nil {
		return
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	l := s.loginOf(n.ID)
	if l != nil && l.Backend != r.PathValue("backend") {
		l = nil
	}
	writeLogin(w, l)
}

// apiStartLogin starts a sign-in, or returns the one already running
// (e.g. the dialog was closed and opened again).
func (s *Server) apiStartLogin(w http.ResponseWriter, r *http.Request) {
	n := s.loginNode(w, r)
	if n == nil {
		return
	}
	if !n.Online {
		httpErr(w, 409, "the machine is offline")
		return
	}
	if !canClaudeLogin(n.ID) {
		httpErr(w, 409, "this machine's runner is too old to sign in from here — update it, or run `claude auth login` on the machine")
		return
	}
	backend := r.PathValue("backend")
	if backend != "claude" {
		var b *NodeBackend
		for k := range n.Backends {
			if n.Backends[k].ID == backend {
				b = &n.Backends[k]
			}
		}
		switch {
		case b == nil:
			httpErr(w, 409, "this machine's runner is too old for "+backendLabels[backend]+" — update it")
			return
		case !b.Enabled || b.Path == "":
			httpErr(w, 409, backendLabels[backend]+" is not enabled or not installed on this machine (yet)")
			return
		case b.Existing:
			httpErr(w, 409, "this machine is set to use its own "+backendLabels[backend]+" login")
			return
		}
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	l := s.loginOf(n.ID)
	if l == nil || !l.active() || l.Backend != backend { // (the runner ends the other one)
		t := now()
		l = &nodeLogin{ID: newID(), Backend: backend, Status: proto.LoginStarting, StartedAt: t, updatedAt: t}
		s.logins[n.ID] = l
		if u, ok := r.Context().Value(ctxUser).(*User); ok && u != nil {
			s.logf("%s sign-in on %s requested by %s", backend, n.Name, u.Username)
		}
		s.enqueue(n.ID, proto.Command{Type: "claude_login", LoginID: l.ID, Backend: backend})
		s.loginChanged(n.ID)
	}
	writeLogin(w, l)
}

func (s *Server) apiCancelLogin(w http.ResponseWriter, r *http.Request) {
	n := s.loginNode(w, r)
	if n == nil {
		return
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	l := s.loginOf(n.ID)
	if l != nil && l.active() && l.Backend == r.PathValue("backend") {
		l.Status, l.URL, l.UserCode, l.Error = proto.LoginCancelled, "", "", ""
		s.enqueue(n.ID, proto.Command{Type: "claude_login_cancel", LoginID: l.ID})
		s.loginChanged(n.ID)
	}
	writeLogin(w, l)
}

func (s *Server) apiLoginCode(w http.ResponseWriter, r *http.Request) {
	n := s.loginNode(w, r)
	if n == nil {
		return
	}
	var in struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	code := strings.Join(strings.Fields(in.Code), "") // copied codes may be wrapped
	if code == "" || len(code) > 4096 {
		httpErr(w, 400, "paste the code shown after signing in")
		return
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	l := s.loginOf(n.ID)
	if l == nil || l.ID != in.ID || l.Status != proto.LoginWaiting || l.UserCode != "" || l.Backend != r.PathValue("backend") {
		httpErr(w, 409, "this sign-in is not waiting for a code (any more) — start again")
		return
	}
	l.Status, l.Error, l.updatedAt = proto.LoginVerifying, "", now()
	s.enqueue(n.ID, proto.Command{Type: "claude_login_code", LoginID: l.ID, Message: code})
	s.loginChanged(n.ID)
	writeLogin(w, l)
}

// runnerLogin takes a runner's progress report.
func (s *Server) runnerLogin(w http.ResponseWriter, r *http.Request) {
	var u proto.LoginUpdate
	if err := readJSON(r, &u); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	id := nodeFrom(r)
	if id == "" {
		httpErr(w, 401, "machine token required")
		return
	}
	if u.Status == proto.LoginDone && u.ClaudeAuth != "" { // true even if the dialog gave up on it meanwhile
		s.db.Exec(`UPDATE nodes SET claude_auth=?, claude_account=? WHERE id=?`, u.ClaudeAuth, u.ClaudeAccount, id)
		s.emit(event{Type: "nodes"})
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	l := s.loginOf(id)
	if l == nil || l.ID != u.ID || !l.active() {
		httpErr(w, 409, "no such sign-in")
		return
	}
	switch u.Status {
	case proto.LoginWaiting:
		if !isLoginURL(l.Backend, u.URL) || !userCodeRe.MatchString(u.UserCode) {
			l.Status, l.Error = proto.LoginFailed, "The machine reported an unexpected sign-in address."
			s.enqueue(id, proto.Command{Type: "claude_login_cancel", LoginID: l.ID})
			break
		}
		l.Status, l.URL, l.UserCode, l.Error = u.Status, u.URL, u.UserCode, u.Error
	case proto.LoginDone:
		l.Status, l.URL, l.UserCode, l.Error, l.Account = u.Status, "", "", "", u.ClaudeAccount
	case proto.LoginFailed, proto.LoginCancelled:
		l.Status, l.URL, l.UserCode, l.Error = u.Status, "", "", u.Error
	default:
		httpErr(w, 400, "unknown status")
		return
	}
	l.updatedAt = now()
	s.loginChanged(id)
	w.WriteHeader(204)
}

var userCodeRe = regexp.MustCompile(`^[A-Z0-9-]{0,16}$`)

// loginHosts: where the human may be sent to sign in (subdomains included for
// entries with a leading dot).
var loginHosts = map[string][]string{
	"claude":  {".claude.ai", ".claude.com", ".anthropic.com"},
	"codex":   {"auth.openai.com"},
	"copilot": {"github.com"},
	"gemini":  {"accounts.google.com"},
	"agy":     {"accounts.google.com"},
}

// isLoginURL: the human is sent to this address to sign in, so a
// misbehaving machine must not be able to choose it freely.
func isLoginURL(backend, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || len(raw) > 4096 {
		return false
	}
	h := strings.ToLower(u.Hostname())
	for _, d := range loginHosts[backend] {
		if h == strings.TrimPrefix(d, ".") || (d[0] == '.' && strings.HasSuffix(h, d)) {
			return true
		}
	}
	return false
}
