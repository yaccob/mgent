package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"mgent/internal/proto"
)

// Sessions run on an agent CLI ("backend"): Claude Code, Codex, Copilot or
// Gemini. Which one is decided by agent specs on the issue, the project and
// the machine; see docs/design/backends.md.

// toolVersions are the CLI versions runners install on machines that don't
// have them: a tested set, so that an upstream release can't break all
// machines at once. The setting "tool_versions" (JSON) overrides single ones.
var toolVersions = map[string]string{
	"claude":  "2.1.334",
	"codex":   "0.172.0",
	"copilot": "1.0.118",
	"gemini":  "0.71.1",
}

var backendLabels = map[string]string{"claude": "Claude", "codex": "Codex", "copilot": "Copilot", "gemini": "Gemini", "agy": "Antigravity"}

var toolVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

func isBackend(id string) bool { return backendLabels[id] != "" }

func (s *Server) toolVersion(id string) string {
	var m map[string]string
	json.Unmarshal([]byte(s.setting("tool_versions")), &m)
	if v := m[id]; toolVersionRe.MatchString(v) {
		return v
	}
	return toolVersions[id]
}

// NodeBackend is one agent CLI on a machine: its state and configuration.
type NodeBackend struct {
	proto.BackendInfo
	Enabled  bool `json:"enabled"`
	Existing bool `json:"existing"` // may use a login that already exists on the machine
	Usable   bool `json:"usable"`   // sessions can run on it
	Limit    *BackendLimit `json:"limit,omitempty"` // an upstream usage limit it ran into, while it holds
}

// backendsFor combines what a machine reported with what the humans set.
// Claude is on and uses the machine's login unless switched off; the others
// are off until someone enables them.
func backendsFor(n *Node, reported, cfg string) []NodeBackend {
	var infos []proto.BackendInfo
	known := json.Unmarshal([]byte(reported), &infos) == nil && infos != nil
	var set map[string]struct {
		Enabled  *bool `json:"enabled"`
		Existing *bool `json:"existing"`
	}
	json.Unmarshal([]byte(cfg), &set)
	var out []NodeBackend
	for _, id := range proto.BackendIDs {
		b := NodeBackend{BackendInfo: proto.BackendInfo{ID: id, Auth: proto.AuthNone}, Enabled: id == "claude", Existing: id == "claude"}
		if !known { // a runner that only knows Claude
			if id != "claude" {
				continue
			}
			b.BackendInfo = proto.BackendInfo{ID: id, Path: n.ClaudePath, Version: n.ClaudeVersion, Auth: proto.AuthUnknown, AuthText: n.ClaudeAuth, Account: n.ClaudeAccount}
			b.Usable = true
			out = append(out, b)
			continue
		}
		for _, in := range infos {
			if in.ID == id {
				b.BackendInfo = in
			}
		}
		if c, ok := set[id]; ok {
			if c.Enabled != nil {
				b.Enabled = *c.Enabled
			}
			if c.Existing != nil && id != "claude" {
				b.Existing = *c.Existing
			}
		}
		b.Usable = b.Enabled && b.Path != "" && b.Auth != proto.AuthNone
		out = append(out, b)
	}
	return out
}

func (n *Node) usable(id string) bool {
	for _, b := range n.Backends {
		if b.ID == id {
			return b.Usable
		}
	}
	return false
}

// backendConfig is what the runner is told.
func (s *Server) backendConfig(n *Node) map[string]proto.BackendConfig {
	out := map[string]proto.BackendConfig{}
	for _, b := range n.Backends {
		out[b.ID] = proto.BackendConfig{Enabled: b.Enabled, Existing: b.Existing, Version: s.toolVersion(b.ID)}
	}
	return out
}

func (s *Server) setNodeBackend(n *Node, id string, enabled, existing *bool) {
	var raw string
	s.db.QueryRow(`SELECT backend_cfg FROM nodes WHERE id=?`, n.ID).Scan(&raw)
	set := map[string]map[string]bool{}
	json.Unmarshal([]byte(raw), &set)
	if set[id] == nil {
		set[id] = map[string]bool{}
	}
	if enabled != nil {
		set[id]["enabled"] = *enabled
	}
	if existing != nil {
		set[id]["existing"] = *existing
	}
	s.db.Exec(`UPDATE nodes SET backend_cfg=? WHERE id=?`, jsonStr(set), n.ID)
}

// runnerBackends takes a runner's report about its agent CLIs.
func (s *Server) runnerBackends(w http.ResponseWriter, r *http.Request) {
	id := nodeFrom(r)
	if id == "" {
		httpErr(w, 401, "machine token required")
		return
	}
	var in []proto.BackendInfo
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	s.storeBackends(id, in)
	s.emit(event{Type: "nodes"})
	s.workAvailable()
	w.WriteHeader(204)
}

func (s *Server) storeBackends(nodeID string, in []proto.BackendInfo) {
	v := "" // a runner that only knows Claude
	if in != nil {
		v = jsonStr(in)
	}
	s.db.Exec(`UPDATE nodes SET backends=? WHERE id=?`, v, nodeID)
	for _, b := range in {
		if b.ID == "claude" && b.AuthText != "" {
			s.db.Exec(`UPDATE nodes SET claude_path=?, claude_version=?, claude_auth=?, claude_account=? WHERE id=?`, b.Path, b.Version, b.AuthText, b.Account, nodeID)
		}
		if len(b.Usage) > 0 {
			if u := usageFromInfo(b.ID, b.Usage); u != nil {
				s.noteUsage(nodeID, b.ID, u)
			}
		}
	}
}

// ---- agent specs -----------------------------------------------------------------

// agentChoice is one alternative of a spec; Backend "*" is any.
type agentChoice struct{ Backend, Model string }

// parseAgents reads a spec like "claude:opus, codex, *": alternatives in
// order of preference. A bare name is a backend, otherwise a Claude model
// (what the field held before there were several backends).
func parseAgents(spec string) (out []agentChoice) {
	for _, p := range strings.Split(spec, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		b, m, ok := strings.Cut(p, ":")
		lb := strings.ToLower(strings.TrimSpace(b))
		switch {
		case p == "*" || strings.EqualFold(p, "any"):
			out = append(out, agentChoice{Backend: "*"})
		case isBackend(lb):
			if !ok {
				m = ""
			}
			out = append(out, agentChoice{lb, strings.TrimSpace(m)})
		default:
			out = append(out, agentChoice{"claude", p})
		}
	}
	return out
}

// agentSpec is the spec that applies to a session: issue, then project (for
// reviews the project's review agent comes first). The machine's own spec
// only fills in what is left open.
func agentSpec(kind string, p *Project, i *Issue) string {
	spec := p.Model
	if i != nil && i.Model != "" {
		spec = i.Model
	}
	if kind == "review" && p.ReviewModel != "" {
		spec = p.ReviewModel
	}
	return spec
}

// chooseAgent picks the backend and model for a session on a machine, or
// reports that the machine can't run it. prefer is tried first among equals
// (a conversation stays on its backend).
func chooseAgent(n *Node, spec, prefer string) (agentChoice, bool) {
	local := parseAgents(n.Model)
	any := func() (agentChoice, bool) {
		var order []string
		if prefer != "" {
			order = append(order, prefer)
		}
		for _, c := range local {
			if c.Backend != "*" {
				order = append(order, c.Backend)
			}
		}
		for _, id := range append(order, proto.BackendIDs...) {
			if n.usable(id) {
				return agentChoice{id, ""}, true
			}
		}
		return agentChoice{}, false
	}
	choices := parseAgents(spec)
	if len(choices) == 0 {
		return any()
	}
	if prefer != "" && n.usable(prefer) {
		for _, c := range choices {
			if c.Backend == prefer {
				return c, true
			}
		}
	}
	for _, c := range choices {
		if c.Backend == "*" {
			return any()
		}
		if n.usable(c.Backend) {
			return c, true
		}
	}
	return agentChoice{}, false
}

// modelFor is the model a session on the agent gets: the one its spec names,
// else the project's for that agent, the machine's, the server's, or none
// (the CLI's own default).
func (s *Server) modelFor(n *Node, p *Project, c agentChoice) string {
	if c.Model != "" {
		return c.Model
	}
	if m := p.AgentModels[c.Backend]; m != "" {
		return m
	}
	for _, x := range parseAgents(n.Model) {
		if x.Backend == c.Backend && x.Model != "" {
			return x.Model
		}
	}
	return s.agentModels()[c.Backend]
}

func (s *Server) agentModels() map[string]string { return modelMap(s.setting("agent_models")) }

func modelMap(js string) map[string]string {
	m := map[string]string{}
	json.Unmarshal([]byte(js), &m)
	return m
}

var modelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,99}$`)

// cleanModels checks a backend → model map; empty entries are dropped.
func cleanModels(in map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for id, m := range in {
		m = strings.TrimSpace(m)
		if !isBackend(id) || (m != "" && !modelRe.MatchString(m)) {
			return nil, fmt.Errorf("%q is not a model of a known agent", m)
		}
		if m != "" {
			out[id] = m
		}
	}
	return out, nil
}

// apiAgentModels: the server-wide default model of each agent.
func (s *Server) apiAgentModels(w http.ResponseWriter, r *http.Request) {
	var in map[string]string
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	m, err := cleanModels(in)
	if err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	s.setSetting("agent_models", jsonStr(m))
	s.writeToolSettings(w)
}

// specText names a spec's backends for "why doesn't it start".
func specText(spec string) string {
	var out []string
	for _, c := range parseAgents(spec) {
		if l := backendLabels[c.Backend]; l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, " or ")
}

// Session ids belong to a backend: stored ones carry it ("codex:ID", Claude's
// are plain).
func sessionRef(backend, id string) string {
	if id == "" || backend == "" || backend == "claude" {
		return id
	}
	return backend + ":" + id
}

func sessionBackend(ref string) (backend, id string) {
	if b, rest, ok := strings.Cut(ref, ":"); ok && isBackend(b) {
		return b, rest
	}
	if ref == "" {
		return "", ""
	}
	return "claude", ref
}

// resume continues a stored session if the assignment runs on its backend.
func resume(a *proto.Assignment, ref string) bool {
	b, id := sessionBackend(ref)
	if id == "" || b != a.Backend {
		return false
	}
	a.ResumeSession = id
	return true
}

// apiToolVersions shows and overrides the versions runners install.
func (s *Server) apiToolVersions(w http.ResponseWriter, r *http.Request) {
	if r.Method == "PUT" {
		var in map[string]string
		if err := readJSON(r, &in); err != nil {
			httpErr(w, 400, err.Error())
			return
		}
		keep := map[string]string{}
		for id, v := range in {
			v = strings.TrimSpace(v)
			if !isBackend(id) || (v != "" && !toolVersionRe.MatchString(v)) {
				httpErr(w, 400, fmt.Sprintf("%q is not a version of a known agent CLI", v))
				return
			}
			if v != "" && v != toolVersions[id] {
				keep[id] = v
			}
		}
		s.setSetting("tool_versions", jsonStr(keep))
		s.workAvailable() // the polls pass it on
	}
	s.writeToolSettings(w)
}

func (s *Server) writeToolSettings(w http.ResponseWriter) {
	out := map[string]any{}
	for _, id := range proto.BackendIDs {
		out[id] = map[string]string{"label": backendLabels[id], "version": s.toolVersion(id), "default": toolVersions[id], "model": s.agentModels()[id]}
	}
	writeJSON(w, out)
}
