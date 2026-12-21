package server

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"

	"mgent/internal/proto"
)

// Claude Code reports with every turn how much of each usage window its
// account has used (rate_limit_event, unifiedWindows), long before a limit
// warns. Reports are kept per machine and agent with the login they were seen
// on, so another account's values don't count. The usage belongs to the account,
// not the machine: the Agent accounts page shows each account once, with the
// newest report of any machine on it, the machines it works on, what runs
// with it and the limits they met. The machine card links to its account.

// usageWindows are the windows an agent reports, in the order shown, and
// their lengths. An agent without an entry reports none (yet).
var usageWindows = map[string][]struct {
	kind, label string
	length      time.Duration
}{
	"claude": {{"five_hour", "Session", 5 * time.Hour}, {"seven_day", "Week", 7 * 24 * time.Hour}},
	"agy": {
		{"gemini-5h", "Gemini 5h", 5 * time.Hour},
		{"gemini-weekly", "Gemini Week", 7 * 24 * time.Hour},
		{"3p-5h", "Claude/GPT 5h", 5 * time.Hour},
		{"3p-weekly", "Claude/GPT Week", 7 * 24 * time.Hour},
	},
}

// UsageWindow is one bar on the Agent accounts page.
type UsageWindow struct {
	Label    string  `json:"label"`
	Used     float64 `json:"used"`      // share of the window's limit used (may pass 1)
	Even     float64 `json:"even"`      // share of the window that has passed: where an even use stands now
	ResetsAt int64   `json:"resets_at"` // ms
	At       int64   `json:"at"`        // ms, when it was seen
	Text     string  `json:"text"`
	From     string  `json:"from"` // the machine that reported it
}

// usageReport is what is stored per agent: the last report and whose it was.
type usageReport struct {
	Windows map[string]usageSeen `json:"windows"`
	At      int64                `json:"at"`
	Auth    string               `json:"auth,omitempty"`
	Account string               `json:"account,omitempty"`
}

type usageSeen struct {
	Used     float64 `json:"used"`
	ResetsAt int64   `json:"resets_at"` // ms
}

// usageFromEvent reads the windows a relayed event reports, or nil.
func usageFromEvent(backend, typ string, data []byte) map[string]usageSeen {
	if typ != "rate_limit_event" {
		return nil
	}
	if backend == "" {
		backend = "claude"
	}
	defs := usageWindows[backend]
	if len(defs) == 0 {
		return nil
	}
	var ev struct {
		Info struct {
			Windows map[string]struct {
				Utilization *float64 `json:"utilization"`
				ResetsAt    int64    `json:"resetsAt"`
			} `json:"unifiedWindows"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return nil
	}
	out := map[string]usageSeen{}
	for _, w := range defs {
		in, ok := ev.Info.Windows[w.kind]
		if !ok || in.Utilization == nil {
			continue
		}
		if backend == "claude" && in.ResetsAt <= 0 {
			continue
		}
		var reset int64
		if in.ResetsAt > 0 {
			reset = secsOrMs(in.ResetsAt)
		}
		out[w.kind] = usageSeen{Used: *in.Utilization, ResetsAt: reset}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// usageFromInfo converts quota windows reported in proto.BackendInfo.Usage.
func usageFromInfo(backend string, in map[string]proto.UsageWindowInfo) map[string]usageSeen {
	defs := usageWindows[backend]
	if len(defs) == 0 || len(in) == 0 {
		return nil
	}
	out := map[string]usageSeen{}
	for _, w := range defs {
		v, ok := in[w.kind]
		if !ok {
			continue
		}
		var reset int64
		if v.ResetsAt > 0 {
			reset = secsOrMs(v.ResetsAt)
		}
		out[w.kind] = usageSeen{Used: v.Used, ResetsAt: reset}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// noteUsage keeps the windows a session of an agent on a machine reported.
func (s *Server) noteUsage(nodeID, backend string, windows map[string]usageSeen) {
	if backend == "" {
		backend = "claude"
	}
	rep := usageReport{Windows: windows, At: now()}
	for k, w := range windows {
		if w.ResetsAt > 0 && w.ResetsAt <= rep.At { // reported after its reset: nothing to show
			delete(windows, k)
		}
	}
	if len(windows) == 0 {
		return
	}
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	before := s.usageShown()
	if n, err := s.node(nodeID); err == nil {
		for _, b := range n.Backends {
			if b.ID == backend {
				rep.Auth, rep.Account = b.AuthText, b.Account
			}
		}
	}
	var raw string
	s.db.QueryRow(`SELECT backend_usage FROM nodes WHERE id=?`, nodeID).Scan(&raw)
	m := map[string]usageReport{}
	json.Unmarshal([]byte(raw), &m)
	m[backend] = rep
	s.db.Exec(`UPDATE nodes SET backend_usage=? WHERE id=?`, jsonStr(m), nodeID)
	if s.usageShown() != before {
		// Every turn reports it: only a change on the page is news, and only for
		// that page (the machine cards show none of it).
		s.emit(event{Type: "usage"})
	}
}

// usageShown: what the Agent accounts page shows of usage now, as one
// comparable string: the accounts with their machines and their bars, not
// which machine reported the values nor when.
func (s *Server) usageShown() string {
	rows, err := s.db.Query(`SELECT ` + nodeCols + ` FROM nodes ORDER BY name`)
	if err != nil {
		return ""
	}
	var nodes []*Node
	for rows.Next() {
		if n, err := scanNode(rows); err == nil {
			nodes = append(nodes, n)
		}
	}
	rows.Close()
	var out strings.Builder
	for _, ag := range agentAccounts(nodes, now()) {
		for _, a := range ag.Accounts {
			fmt.Fprintf(&out, "%s", a.Key)
			for _, m := range a.Machines {
				fmt.Fprintf(&out, " %s", m.ID)
			}
			for _, w := range a.Usage {
				fmt.Fprintf(&out, "; %s %g %d", w.Label, w.Used, w.ResetsAt/time.Minute.Milliseconds())
			}
			out.WriteString("\n")
		}
	}
	return out.String()
}

// accountKeys: each agent's account (AgentAccount.Key), by the agent's id.
type accountKeys map[string]string

// AgentAccounts is one agent on the Agent accounts page: the accounts its
// machines work with, and the machines where it is on without one.
type AgentAccounts struct {
	Agent    string           `json:"agent"`
	Accounts []*AgentAccount  `json:"accounts"`
	Without  []AccountMachine `json:"without"` // on, but not signed in or not installed
}

// AgentAccount is one account of an agent, as many machines as work with it.
type AgentAccount struct {
	Key      string           `json:"key"`               // what the machine card links to
	Agent    string           `json:"agent"`             // e.g. claude
	Account  string           `json:"account,omitempty"` // as the runner reports it, e.g. "Jane <jane@example.com> · Max"; "" = unknown
	Auth     string           `json:"auth,omitempty"`    // how it is signed in, as the runner reports it
	Reports  bool             `json:"reports_usage"`     // the agent reports its usage windows
	Usage    []UsageWindow    `json:"usage"`             // the newest report of any of its machines; empty before the first
	Machines []AccountMachine `json:"machines"`
	Runs     []Run            `json:"runs"`   // what runs with it now, on projects the caller may read
	Limits   []AccountLimit   `json:"limits"` // limits and warnings its machines met that still hold
}

// AccountMachine is a machine an account works on.
type AccountMachine struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Online   bool   `json:"online"`
	Paused   bool   `json:"paused"`
	LastSeen int64  `json:"last_seen"`
	Why      string `json:"why,omitempty"` // for Without: "not signed in", "not installed", "installing"
}

// AccountLimit is a limit a machine met with this account.
type AccountLimit struct {
	Machine     string        `json:"machine"`
	MachineName string        `json:"machine_name"`
	Limit       *BackendLimit `json:"limit"`
}

// accountMember is one agent on one machine, as a candidate for an account.
type accountMember struct {
	n   *Node
	b   NodeBackend
	own usageReport
	has bool // it has a report of its own, on the login it has now
}

// sameAccount decides whether two agents on two machines work with the same
// account: the same agent and the same account name (accountName, not empty).
// An account is its address and nothing else: one subscription is one entry,
// however each machine is signed in to it (a subscription, a token from the
// environment) and whatever its machines report. Reports that disagree mean
// that a machine names an account it doesn't work with (a token from the
// environment names the account Claude Code's config file holds, which may be
// an earlier sign-in's); that is the machine's error to mend, not a second
// account, and the newest report is shown meanwhile.
func sameAccount(x, y accountMember) bool {
	name := accountName(x.b.Account)
	return x.b.ID == y.b.ID && name != "" && name == accountName(y.b.Account)
}

// accountName is what tells an account from another in what the runner
// reports as its account ("Jane <jane@example.com> · Max · Org"): the address
// where there is one, else the text before the plan, so a change of plan or of
// the display name is the same account. "API key" is no name: the runner says
// it of every key (several keys are as many accounts), and "" is unknown.
func accountName(account string) string {
	if account == "API key" {
		return ""
	}
	name, _, _ := strings.Cut(account, " · ")
	if i, j := strings.LastIndex(name, "<"), strings.LastIndex(name, ">"); i >= 0 && j > i {
		name = name[i+1 : j]
	}
	return strings.ToLower(strings.TrimSpace(name))
}

// loginKind is the kind of a login as the runner words it, which depends on
// the system: a subscription (a credentials file on Linux, the keychain on
// macOS), a token from the environment, or an API key. Other words (other
// agents, other runners) are kinds of their own.
func loginKind(text string) string {
	switch {
	case strings.Contains(text, "API_KEY") || text == "API key":
		return "api-key"
	case strings.Contains(text, "OAUTH_TOKEN"):
		return "env-token"
	case strings.HasPrefix(text, "subscription") || strings.Contains(text, "keychain"):
		return "subscription"
	}
	return text
}

// agentAccounts gathers the accounts the agents work with at t (ms), each
// once, in the order of proto.BackendIDs and then of the machines' names, and
// tells each machine which account each of its agents is on (Node.AccountOf).
// Only agents switched on on some machine are there.
func agentAccounts(nodes []*Node, t int64) []AgentAccounts {
	nodes = append([]*Node{}, nodes...)
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	out := []AgentAccounts{}
	for _, id := range proto.BackendIDs {
		on := false
		var groups [][]accountMember
		var without []AccountMachine
		for _, n := range nodes {
			for _, b := range n.Backends {
				if b.ID != id || !b.Enabled {
					continue
				}
				on = true
				m := AccountMachine{ID: n.ID, Name: n.Name, Online: n.Online, Paused: n.Paused, LastSeen: n.LastSeen}
				switch {
				case b.Installing:
					m.Why = "installing"
				case b.Path == "" && !(id == "claude" && b.Auth == proto.AuthUnknown): // an old runner reports no path
					m.Why = "not installed"
				case b.Auth == proto.AuthNone:
					m.Why = "not signed in"
				}
				if m.Why != "" {
					without = append(without, m)
					continue
				}
				own, has := ownUsage(n, b)
				x := accountMember{n: n, b: b, own: own, has: has}
				joined := false
				for i, g := range groups {
					agrees := true
					for _, y := range g {
						agrees = agrees && sameAccount(x, y)
					}
					if agrees {
						groups[i], joined = append(g, x), true
						break
					}
				}
				if !joined {
					groups = append(groups, []accountMember{x})
				}
			}
		}
		if !on {
			continue
		}
		ag := AgentAccounts{Agent: id, Accounts: []*AgentAccount{}, Without: without}
		if ag.Without == nil {
			ag.Without = []AccountMachine{}
		}
		keys := map[string]bool{}
		for _, g := range groups {
			a := accountOf(g, t)
			if keys[a.Key] { // the same name, but windows that disagree
				a.Key += "-" + g[0].n.ID
			}
			keys[a.Key] = true
			for _, x := range g {
				if x.n.AccountOf == nil {
					x.n.AccountOf = accountKeys{}
				}
				x.n.AccountOf[id] = a.Key
			}
			ag.Accounts = append(ag.Accounts, a)
		}
		out = append(out, ag)
	}
	return out
}

// accountOf: an account from its members, with the newest report of any of them.
func accountOf(g []accountMember, t int64) *AgentAccount {
	first := g[0]
	a := &AgentAccount{Agent: first.b.ID, Account: first.b.Account, Auth: first.b.AuthText, Reports: len(usageWindows[first.b.ID]) > 0,
		Usage: []UsageWindow{}, Machines: []AccountMachine{}, Runs: []Run{}, Limits: []AccountLimit{}}
	if name := accountName(a.Account); name == "" { // an account of its own
		a.Key = first.b.ID + "-" + first.n.ID
	} else { // stays when the plan or the login changes
		h := fnv.New32a()
		h.Write([]byte(name))
		a.Key = fmt.Sprintf("%s-%08x", first.b.ID, h.Sum32())
	}
	var rep usageReport
	from := ""
	for _, x := range g {
		n := x.n
		a.Machines = append(a.Machines, AccountMachine{ID: n.ID, Name: n.Name, Online: n.Online, Paused: n.Paused, LastSeen: n.LastSeen})
		if x.has && x.own.At > rep.At {
			rep, from = x.own, n.Name
		}
		for _, r := range n.Active {
			if r.Backend == a.Agent || r.Backend == "" && a.Agent == "claude" {
				a.Runs = append(a.Runs, r)
			}
		}
		if x.b.Limit != nil {
			a.Limits = append(a.Limits, AccountLimit{Machine: n.ID, MachineName: n.Name, Limit: x.b.Limit})
		}
	}
	for _, w := range usageWindows[a.Agent] {
		seen, ok := rep.Windows[w.kind]
		if !ok || (seen.ResetsAt > 0 && seen.ResetsAt <= t) {
			continue
		}
		if seen.ResetsAt == 0 {
			a.Usage = append(a.Usage, UsageWindow{Label: w.label, Used: seen.Used, Even: 0,
				ResetsAt: 0, At: rep.At, Text: fmt.Sprintf("%.0f%% used", 100*seen.Used), From: from})
			continue
		}
		even := math.Max(0, math.Min(1, 1-float64(seen.ResetsAt-t)/float64(w.length.Milliseconds())))
		a.Usage = append(a.Usage, UsageWindow{Label: w.label, Used: seen.Used, Even: even,
			ResetsAt: seen.ResetsAt, At: rep.At, Text: usageText(seen.Used, even), From: from})
	}
	return a
}

// ownUsage: an agent's last report on its machine, if seen on the login it has now.
func ownUsage(n *Node, b NodeBackend) (usageReport, bool) {
	m := map[string]usageReport{}
	json.Unmarshal([]byte(n.usage), &m)
	rep, ok := m[b.ID]
	same := func(x, y string) bool { return x == "" || y == "" || x == y }
	if !ok || !same(loginKind(rep.Auth), loginKind(b.AuthText)) || !same(rep.Account, b.Account) && accountName(rep.Account) != accountName(b.Account) {
		return usageReport{}, false
	}
	return rep, true
}

// usageText says it without the bar: "32% used, 10 points below even use".
func usageText(used, even float64) string {
	d := math.Round(100*used - 100*even)
	pts := fmt.Sprintf("%.0f points", math.Abs(d))
	if math.Abs(d) == 1 {
		pts = "1 point"
	}
	switch {
	case d < 0:
		return fmt.Sprintf("%.0f%% used, %s below even use", 100*used, pts)
	case d > 0:
		return fmt.Sprintf("%.0f%% used, %s above even use", 100*used, pts)
	}
	return fmt.Sprintf("%.0f%% used, at even use", 100*used)
}
