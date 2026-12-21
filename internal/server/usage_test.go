package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

// usageRig is a machine with Claude and Codex, and a run of each on it.
type usageRig struct {
	t   *testing.T
	s   *Server
	dir string
}

func newUsageRig(t *testing.T) *usageRig {
	r := &usageRig{t: t, dir: t.TempDir()}
	r.open()
	r.s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES('n1','n1','["worker"]',2,?)`, now())
	r.signIn("subscription", "jane@example.com")
	r.s.insertRun("rc", 1, nil, "n1", "work", &proto.Assignment{Backend: "claude"}, nil)
	r.s.insertRun("rx", 1, nil, "n1", "work", &proto.Assignment{Backend: "codex"}, nil)
	return r
}

func (r *usageRig) open() {
	s, err := New(r.dir, "", "")
	if err != nil {
		r.t.Fatal(err)
	}
	r.s = s
}

func (r *usageRig) signIn(text, account string) { r.signInOn("n1", text, account) }

func (r *usageRig) signInOn(node, text, account string) {
	r.s.storeBackends(node, []proto.BackendInfo{
		{ID: "claude", Path: "/x", Auth: proto.AuthOK, AuthText: text, Account: account},
		{ID: "codex", Path: "/x", Auth: proto.AuthOK}})
}

// machine adds a machine signed in to this account, with a run of each agent ("c"+id, "x"+id).
func (r *usageRig) machine(id, text, account string) {
	r.s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES(?,?,'["worker"]',2,?)`, id, id, now())
	r.signInOn(id, text, account)
	r.s.insertRun("c"+id, 1, nil, id, "work", &proto.Assignment{Backend: "claude"}, nil)
	r.s.insertRun("x"+id, 1, nil, id, "work", &proto.Assignment{Backend: "codex"}, nil)
}

// send relays events of a run as its runner does.
func (r *usageRig) send(runID string, evs ...string) { r.sendOn("n1", runID, evs...) }

func (r *usageRig) sendOn(node, runID string, evs ...string) {
	time.Sleep(2 * time.Millisecond) // the newer report is the later one, never one of the same millisecond
	var in []proto.RunEvent
	for _, e := range evs {
		var m struct{ Type string }
		json.Unmarshal([]byte(e), &m)
		in = append(in, proto.RunEvent{Type: m.Type, Data: json.RawMessage(e)})
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(jsonStr(in)))
	req = req.WithContext(context.WithValue(req.Context(), ctxNode, node))
	req.SetPathValue("id", runID)
	w := httptest.NewRecorder()
	r.s.runnerEvents(w, req)
	if w.Code != 204 {
		r.t.Fatalf("events: %d %s", w.Code, w.Body)
	}
}

type shownWindow struct {
	Label    string  `json:"label"`
	Used     float64 `json:"used"`
	Even     float64 `json:"even"`
	ResetsAt int64   `json:"resets_at"`
	At       int64   `json:"at"`
	Text     string  `json:"text"`
	From     string  `json:"from"`
}

type shownMachine struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
	Paused bool   `json:"paused"`
	Why    string `json:"why"`
}

type shownAccount struct {
	Key      string         `json:"key"`
	Agent    string         `json:"agent"`
	Account  string         `json:"account"`
	Auth     string         `json:"auth"`
	Reports  bool           `json:"reports_usage"`
	Usage    []shownWindow  `json:"usage"`
	Machines []shownMachine `json:"machines"`
	Runs     []struct {
		ID     string `json:"id"`
		NodeID string `json:"node_id"`
	} `json:"runs"`
	Limits []struct {
		Machine string        `json:"machine"`
		Limit   *BackendLimit `json:"limit"`
	} `json:"limits"`
}

type shownOverview struct {
	Nodes []struct {
		ID        string            `json:"id"`
		AccountOf map[string]string `json:"account_of"`
		Backends  []struct {
			ID    string        `json:"id"`
			Limit *BackendLimit `json:"limit"`
		} `json:"backends"`
	} `json:"nodes"`
	Agents []struct {
		Agent    string         `json:"agent"`
		Accounts []shownAccount `json:"accounts"`
		Without  []shownMachine `json:"without"`
	} `json:"agents"`
}

// overview is the API's answer to a user with this access (nil: an admin).
func (r *usageRig) overview(a *access) shownOverview {
	if a == nil {
		a = &access{u: grants{base: levelAdmin}}
	}
	req := httptest.NewRequest("GET", "/api/overview", nil)
	req = req.WithContext(withAccess(req.Context(), a))
	w := httptest.NewRecorder()
	r.s.apiOverview(w, req)
	var v shownOverview
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		r.t.Fatalf("overview: %v %s", err, w.Body)
	}
	return v
}

// accounts are an agent's entries on the Agent accounts page.
func (o shownOverview) accounts(agent string) []shownAccount {
	for _, ag := range o.Agents {
		if ag.Agent == agent {
			return ag.Accounts
		}
	}
	return nil
}

// accountOn is the entry a machine's card links to for an agent (nil: none).
func (o shownOverview) accountOn(node, agent string) *shownAccount {
	for _, n := range o.Nodes {
		if n.ID != node {
			continue
		}
		for _, a := range o.accounts(agent) {
			if a.Key != "" && a.Key == n.AccountOf[agent] {
				return &a
			}
		}
	}
	return nil
}

// shown is what the account of n1's agent shows, per agent.
func (r *usageRig) shown() map[string][]shownWindow { return r.shownOn("n1") }

func (r *usageRig) shownOn(node string) map[string][]shownWindow {
	o, out := r.overview(nil), map[string][]shownWindow{}
	for _, id := range proto.BackendIDs {
		if a := o.accountOn(node, id); a != nil && len(a.Usage) > 0 {
			out[id] = a.Usage
		}
	}
	return out
}

func (r *usageRig) labels(agent string) string { return r.labelsOn("n1", agent) }

// labelsOn: "Session 2%, Week 9%" of the machine's account, each with "by n2"
// where another machine reported it.
func (r *usageRig) labelsOn(node, agent string) string {
	var out []string
	for _, w := range r.shownOn(node)[agent] {
		l := fmt.Sprintf("%s %.0f%%", w.Label, w.Used*100)
		if w.From != node {
			l += " by " + w.From
		}
		out = append(out, l)
	}
	return strings.Join(out, ", ")
}

// window is one entry of unifiedWindows, resetting in d.
func window(kind string, used float64, d time.Duration) string {
	return fmt.Sprintf(`%q:{"utilization":%g,"resetsAt":%d,"status":"allowed"}`, kind, used, (now()+d.Milliseconds())/1000)
}

// rateEvent is Claude Code's rate_limit_event with these windows.
func rateEvent(status string, windows ...string) string {
	return fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":%q,"resetsAt":%d,"rateLimitType":"five_hour","utilization":0.91,"unifiedWindows":{%s}}}`,
		status, (now()+time.Hour.Milliseconds())/1000, strings.Join(windows, ","))
}

const week = 7 * 24 * time.Hour

func TestUsageFromEvents(t *testing.T) {
	r := newUsageRig(t)
	if u := r.shown(); len(u) != 0 {
		t.Fatalf("nothing reported yet: %+v", u)
	}

	// An event without a warning gives every window, session first.
	before := now()
	r.send("rc", rateEvent("allowed", window("seven_day", 0.09, 3*24*time.Hour), window("five_hour", 0.02, 4*time.Hour)))
	if got := r.labels("claude"); got != "Session 2%, Week 9%" {
		t.Fatalf("both windows: %q", got)
	}
	w := r.shown()["claude"][1]
	if w.ResetsAt/1000 != (now()+3*24*time.Hour.Milliseconds())/1000 && w.ResetsAt/1000 != (before+3*24*time.Hour.Milliseconds())/1000 {
		t.Errorf("resets at %v", time.UnixMilli(w.ResetsAt))
	}
	if w.At < before || w.At > now() {
		t.Errorf("seen at %v", time.UnixMilli(w.At))
	}

	// A newer event replaces the older one, and an account without a session limit has the week only.
	r.send("rc", rateEvent("allowed", window("seven_day", 0.10, 3*24*time.Hour)))
	if got := r.labels("claude"); got != "Week 10%" {
		t.Fatalf("missing window: %q", got)
	}

	// A window it doesn't know is left out; an event with no window it knows changes nothing.
	r.send("rc", rateEvent("allowed", window("seven_day_opus", 0.5, week), window("seven_day", 0.11, 3*24*time.Hour)))
	if got := r.labels("claude"); got != "Week 11%" {
		t.Fatalf("unknown window: %q", got)
	}
	r.send("rc", rateEvent("allowed", window("seven_day_opus", 0.6, week)), `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`)
	if got := r.labels("claude"); got != "Week 11%" {
		t.Fatalf("an event without a known window: %q", got)
	}

	// Another agent's events change nothing, and it shows no usage of its own.
	r.send("rx", `{"type":"turn.completed","usage":{"input_tokens":10}}`, `{"type":"result","is_error":false,"result":"done"}`)
	if got := r.labels("claude"); got != "Week 11%" || len(r.shown()["codex"]) != 0 {
		t.Fatalf("after Codex: %q, codex %+v", got, r.shown()["codex"])
	}

	// Kept across a restart of the server.
	r.open()
	if got := r.labels("claude"); got != "Week 11%" {
		t.Fatalf("after a restart: %q", got)
	}

	// Once a window's reset has passed, it goes.
	r.send("rc", rateEvent("allowed", window("five_hour", 0.4, 2*time.Second), window("seven_day", 0.12, 3*24*time.Hour)))
	if got := r.labels("claude"); got != "Session 40%, Week 12%" {
		t.Fatalf("before the reset: %q", got)
	}
	time.Sleep(time.Until(time.UnixMilli(r.shown()["claude"][0].ResetsAt)) + 50*time.Millisecond)
	if got := r.labels("claude"); got != "Week 12%" {
		t.Fatalf("after the reset: %q", got)
	}
	r.send("rc", rateEvent("allowed", window("five_hour", 0.9, -time.Minute)))
	if got := r.labels("claude"); got != "Week 12%" {
		t.Fatalf("a window that reset already, reported late: %q", got)
	}
}

// Another account's values don't stay; the same login keeps them.
func TestUsageBelongsToAccount(t *testing.T) {
	const env = "CLAUDE_CODE_OAUTH_TOKEN env"
	for _, c := range []struct {
		name      string
		seen, now [2]string
		kept      bool
	}{
		{"another account", [2]string{"subscription", "jane@example.com"}, [2]string{"subscription", "joe@example.com"}, false},
		{"a token instead of the sign-in", [2]string{"subscription", "jane@example.com"}, [2]string{env, ""}, false},
		{"the same account", [2]string{"subscription", "jane@example.com"}, [2]string{"subscription", "jane@example.com"}, true},
		{"another token from the environment looks the same", [2]string{env, ""}, [2]string{env, ""}, true},
		{"nothing reported yet", [2]string{"subscription", "jane@example.com"}, [2]string{"", ""}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newUsageRig(t)
			r.signIn(c.seen[0], c.seen[1])
			r.send("rc", rateEvent("allowed", window("seven_day", 0.3, 3*24*time.Hour)))
			if got := r.labels("claude"); got != "Week 30%" {
				t.Fatalf("on its own account: %q", got)
			}
			r.signIn(c.now[0], c.now[1])
			if got := r.labels("claude"); (got == "Week 30%") != c.kept {
				t.Errorf("shown %q, want it kept: %v", got, c.kept)
			}
			r.send("rc", rateEvent("allowed", window("seven_day", 0.05, 2*24*time.Hour)))
			if got := r.labels("claude"); got != "Week 5%" {
				t.Errorf("the account's own report: %q", got)
			}
		})
	}
}

// The warning and limit lines on the card stay as they were, and the account shows the windows beside them.
func TestUsageBesideLimits(t *testing.T) {
	r := newUsageRig(t)
	limit := func() *BackendLimit {
		n, _ := r.s.node("n1")
		return n.Backends[0].Limit
	}
	r.send("rc", rateEvent("allowed_warning", window("five_hour", 0.91, time.Hour), window("seven_day", 0.4, 3*24*time.Hour)))
	if l := limit(); l == nil || !l.Warning || l.Message != "91% of the 5-hour limit used" {
		t.Fatalf("warning: %+v", l)
	}
	if got := r.labels("claude"); got != "Session 91%, Week 40%" {
		t.Fatalf("with the warning: %q", got)
	}
	r.send("rc", rateEvent("rejected", window("five_hour", 1, time.Hour), window("seven_day", 0.41, 3*24*time.Hour)))
	if n, _ := r.s.node("n1"); limit() == nil || limit().Warning || limit().Message != "5-hour limit reached" || n.usable("claude") {
		t.Fatalf("limit: %+v", limit())
	}
	if got := r.labels("claude"); got != "Session 100%, Week 41%" {
		t.Fatalf("with the limit: %q", got)
	}
}

// Where an even use would stand now, and the words for it, through a window.
// Only the server's clock and the account's reset time count: the browser
// shows what the server says.
func TestUsageEvenLine(t *testing.T) {
	for _, c := range []struct {
		name       string
		kind       string
		used       float64
		left       time.Duration
		even       float64
		text       string
		goneBefore bool
	}{
		{"session, beginning", "five_hour", 0.03, 5 * time.Hour, 0, "3% used, 3 points above even use", false},
		{"session, middle", "five_hour", 0.32, 150 * time.Minute, 0.5, "32% used, 18 points below even use", false},
		{"session, middle, even", "five_hour", 0.5, 150 * time.Minute, 0.5, "50% used, at even use", false},
		{"session, end", "five_hour", 0.98, 30 * time.Second, 1, "98% used, 2 points below even use", false},
		{"week, beginning", "seven_day", 0, week, 0, "0% used, at even use", false},
		{"week, middle", "seven_day", 0.61, week / 2, 0.5, "61% used, 11 points above even use", false},
		{"week, end", "seven_day", 1, time.Minute, 1, "100% used, at even use", false},
		{"week, one point", "seven_day", 0.49, week / 2, 0.5, "49% used, 1 point below even use", false},
		// The reset as the account knows it, a little off the server's clock:
		{"reset a little more than a window ahead", "five_hour", 0.01, 5*time.Hour + 2*time.Minute, 0, "1% used, 1 point above even use", false},
		{"reset a little behind", "seven_day", 0.5, -2 * time.Second, 0, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newUsageRig(t)
			r.send("rc", rateEvent("allowed", window(c.kind, c.used, c.left)))
			u := r.shown()["claude"]
			if c.goneBefore {
				if len(u) != 0 {
					t.Fatalf("shown: %+v", u)
				}
				return
			}
			if len(u) != 1 {
				t.Fatalf("shown: %+v", u)
			}
			if w := u[0]; math.Abs(w.Even-c.even) > 0.005 || w.Text != c.text || w.Used != c.used {
				t.Errorf("even %.4f, used %g, %q; want %.4f, %q", w.Even, w.Used, w.Text, c.even, c.text)
			}
		})
	}
}

// One account on several machines: the account each of them links to shows the
// newest report of any of them, and says which machine it came from.
func TestUsageSharedByAccount(t *testing.T) {
	const jane, env = "jane@example.com", "CLAUDE_CODE_OAUTH_TOKEN env"
	week3 := func(used float64) string { return window("seven_day", used, 3*24*time.Hour) }

	t.Run("two machines, one account", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.send("rc", rateEvent("allowed", window("five_hour", 0.2, 4*time.Hour), week3(0.3)))
		if got := r.labelsOn("n2", "claude"); got != "Session 20% by n1, Week 30% by n1" {
			t.Fatalf("the other machine: %q", got)
		}
		if got := r.labels("claude"); got != "Session 20%, Week 30%" {
			t.Fatalf("its own: %q", got)
		}
		if len(r.shownOn("n2")["codex"]) != 0 {
			t.Errorf("Codex: %+v", r.shownOn("n2")["codex"])
		}
		// The newer report wins, whichever machine sent it.
		r.sendOn("n2", "cn2", rateEvent("allowed", window("five_hour", 0.25, 4*time.Hour), week3(0.31)))
		if a, b := r.labels("claude"), r.labelsOn("n2", "claude"); a != "Session 25% by n2, Week 31% by n2" || b != "Session 25%, Week 31%" {
			t.Fatalf("after n2 reported: n1 %q, n2 %q", a, b)
		}
		r.send("rc", rateEvent("allowed", window("five_hour", 0.27, 4*time.Hour), week3(0.32)))
		if a, b := r.labels("claude"), r.labelsOn("n2", "claude"); a != "Session 27%, Week 32%" || b != "Session 27% by n1, Week 32% by n1" {
			t.Fatalf("after n1 reported again: n1 %q, n2 %q", a, b)
		}
		// A paused machine's report counts, and so after a restart.
		r.s.db.Exec(`UPDATE nodes SET paused=1 WHERE id='n1'`)
		r.open()
		if got := r.labelsOn("n2", "claude"); got != "Session 27% by n1, Week 32% by n1" {
			t.Fatalf("n1 paused, after a restart: %q", got)
		}
	})

	for _, c := range []struct {
		name   string
		n1, n2 [2]string
	}{
		{"two accounts", [2]string{"subscription", jane}, [2]string{"subscription", "joe@example.com"}},
		{"the account unknown on one side", [2]string{"subscription", jane}, [2]string{env, ""}},
		{"the account unknown on both sides", [2]string{env, ""}, [2]string{env, ""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newUsageRig(t)
			r.signIn(c.n1[0], c.n1[1])
			r.machine("n2", c.n2[0], c.n2[1])
			r.send("rc", rateEvent("allowed", week3(0.3)))
			r.sendOn("n2", "cn2", rateEvent("allowed", window("seven_day", 0.6, 3*24*time.Hour+time.Hour)))
			r.send("rc", rateEvent("allowed", week3(0.35)))
			if a, b := r.labels("claude"), r.labelsOn("n2", "claude"); a != "Week 35%" || b != "Week 60%" {
				t.Fatalf("each its own: n1 %q, n2 %q", a, b)
			}
			r.machine("n3", c.n2[0], c.n2[1])
			if got := r.labelsOn("n3", "claude"); got != "Week 60% by n2" && !(c.n2[1] == "") {
				t.Fatalf("a third machine like n2: %q", got)
			} else if c.n2[1] == "" && got != "" {
				t.Fatalf("a third machine, account unknown: %q", got)
			}
		})
	}

	// One name is one account, however the machines are signed in to it.
	t.Run("the same name, another kind of login", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "API key", jane)
		r.machine("n3", env, jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		if a, b := r.labelsOn("n2", "claude"), r.labelsOn("n3", "claude"); a != "Week 30% by n1" || b != "Week 30% by n1" {
			t.Fatalf("n2 %q, n3 %q", a, b)
		}
	})

	// Reports that disagree don't make a second account: the machine that names
	// an account it doesn't work with is wrong, and the newest report is shown.
	t.Run("the same name, windows that disagree", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		r.sendOn("n2", "cn2", rateEvent("allowed", window("seven_day", 0.6, 4*24*time.Hour)))
		if a, b := r.labels("claude"), r.labelsOn("n2", "claude"); a != "Week 60% by n2" || b != "Week 60%" {
			t.Fatalf("after n2's newer report: n1 %q, n2 %q", a, b)
		}
		r.send("rc", rateEvent("allowed", week3(0.31)))
		if a, b := r.labels("claude"), r.labelsOn("n2", "claude"); a != "Week 31%" || b != "Week 31% by n1" {
			t.Fatalf("after n1's newer report: n1 %q, n2 %q", a, b)
		}
	})

	t.Run("three machines", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.machine("n3", "subscription", jane)
		r.machine("n4", "subscription", jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		r.sendOn("n2", "cn2", rateEvent("allowed", week3(0.33)))
		if a, b := r.labels("claude"), r.labelsOn("n2", "claude"); a != "Week 33% by n2" || b != "Week 33%" {
			t.Fatalf("n1 %q, n2 %q", a, b)
		}
		r.sendOn("n3", "cn3", rateEvent("allowed", window("seven_day", 0.9, 4*24*time.Hour)))
		if a, b, c := r.labels("claude"), r.labelsOn("n2", "claude"), r.labelsOn("n3", "claude"); a != "Week 90% by n3" || b != "Week 90% by n3" || c != "Week 90%" {
			t.Fatalf("n3 disagrees, still one account: n1 %q, n2 %q, n3 %q", a, b, c)
		}
		if got := r.labelsOn("n4", "claude"); got != "Week 90% by n3" {
			t.Fatalf("n4 without a report of its own: %q", got)
		}
	})

	t.Run("the reporting machine goes or changes its account", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.machine("n3", "subscription", jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		r.sendOn("n2", "cn2", rateEvent("allowed", week3(0.2)))
		r.signInOn("n2", "subscription", "joe@example.com")
		if a, b := r.labelsOn("n3", "claude"), r.labelsOn("n2", "claude"); a != "Week 30% by n1" || b != "" {
			t.Fatalf("n2 on another account: n3 %q, n2 %q", a, b)
		}
		r.s.db.Exec(`DELETE FROM nodes WHERE id='n1'`)
		if got := r.labelsOn("n3", "claude"); got != "" {
			t.Fatalf("n1 removed: %q", got)
		}
	})

	// A report that changes what the Agent accounts page shows tells the
	// browsers, with an event of its own: the machines page, which shows none of
	// it, isn't built anew for it.
	t.Run("the page follows", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		c := make(chan hubMsg, 16)
		r.s.hub.mu.Lock()
		r.s.hub.subs[c] = struct{}{}
		r.s.hub.mu.Unlock()
		news := func() (usage, nodes int) {
			for {
				select {
				case m := <-c:
					if strings.Contains(string(m.b), `"type":"usage"`) {
						usage++
					}
					if strings.Contains(string(m.b), `"type":"nodes"`) {
						nodes++
					}
				default:
					return
				}
			}
		}
		at := (now() + 3*24*time.Hour.Milliseconds()) / 1000 // one window, as the account reports it to each machine
		weekAt := func(used float64) string {
			return fmt.Sprintf(`"seven_day":{"utilization":%g,"resetsAt":%d,"status":"allowed"}`, used, at)
		}
		r.send("rc", rateEvent("allowed", weekAt(0.3)))
		if u, n := news(); u != 1 || n != 0 {
			t.Fatalf("the first report: %d usage, %d nodes", u, n)
		}
		r.sendOn("n2", "cn2", rateEvent("allowed", weekAt(0.3)))
		r.send("rc", rateEvent("allowed", weekAt(0.3)))
		if u, n := news(); u != 0 || n != 0 {
			t.Fatalf("the same values from another machine: %d usage, %d nodes", u, n)
		}
		r.sendOn("n2", "cn2", rateEvent("allowed", weekAt(0.31)))
		if u, n := news(); u != 1 || n != 0 {
			t.Fatalf("a new value: %d usage, %d nodes", u, n)
		}
	})
}

func TestAgyUsageAllFourWindows(t *testing.T) {
	r := newUsageRig(t)
	r.s.db.Exec(`UPDATE nodes SET backend_cfg='{"agy":{"enabled":true}}' WHERE id='n1'`)
	reset5h := now() + int64(3*time.Hour/time.Millisecond)
	resetWk := now() + int64(5*24*time.Hour/time.Millisecond)
	r.s.storeBackends("n1", []proto.BackendInfo{
		{
			ID: "agy", Path: "/usr/local/bin/agy", Auth: proto.AuthOK,
			AuthText: "Google OAuth", Account: "user@example.com",
			Usage: map[string]proto.UsageWindowInfo{
				"gemini-5h":     {Used: 0.12, ResetsAt: reset5h},
				"gemini-weekly": {Used: 0.04, ResetsAt: resetWk},
				"3p-5h":         {Used: 0, ResetsAt: 0},
				"3p-weekly":     {Used: 0, ResetsAt: 0},
			},
		},
	})
	ws := r.shown()["agy"]
	if len(ws) != 4 {
		t.Fatalf("want 4 agy usage windows, got %d: %+v", len(ws), ws)
	}
	wantLabels := []string{"Gemini 5h", "Gemini Week", "Claude/GPT 5h", "Claude/GPT Week"}
	for i, want := range wantLabels {
		if ws[i].Label != want {
			t.Fatalf("window %d: got %q, want %q", i, ws[i].Label, want)
		}
	}
	if ws[2].ResetsAt != 0 || ws[2].Text != "0% used" || ws[3].ResetsAt != 0 || ws[3].Text != "0% used" {
		t.Fatalf("unused 3p windows: %+v %+v", ws[2], ws[3])
	}

	// Updating via a relayed rate_limit_event on an agy run updates the bars too.
	r.s.insertRun("ra", 1, nil, "n1", "work", &proto.Assignment{Backend: "agy"}, nil)
	r.send("ra", fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":{"gemini-5h":{"utilization":0.42,"resetsAt":%d},"gemini-weekly":{"utilization":0.10,"resetsAt":%d},"3p-5h":{"utilization":0.15,"resetsAt":%d},"3p-weekly":{"utilization":0.02,"resetsAt":%d}}}}`, reset5h, resetWk, reset5h, resetWk))
	ws = r.shown()["agy"]
	if len(ws) != 4 || math.Abs(ws[0].Used-0.42) > 1e-6 || math.Abs(ws[2].Used-0.15) > 1e-6 {
		t.Fatalf("after event: %+v", ws)
	}
}
