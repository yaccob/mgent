package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

// machinesOf: "n1 n2", the machines an account works on.
func machinesOf(a shownAccount) string {
	var out []string
	for _, m := range a.Machines {
		out = append(out, m.ID)
	}
	return strings.Join(out, " ")
}

// runsOf: "rc cn2", what runs with an account now.
func runsOf(a shownAccount) string {
	var out []string
	for _, r := range a.Runs {
		out = append(out, r.ID)
	}
	return strings.Join(out, " ")
}

// entries: "jane@example.com[n1 n2]; [n3]", an agent's accounts on the page.
func (o shownOverview) entries(agent string) string {
	var out []string
	for _, a := range o.accounts(agent) {
		out = append(out, fmt.Sprintf("%s[%s]", a.Account, machinesOf(a)))
	}
	return strings.Join(out, "; ")
}

func (o shownOverview) agentIDs() string {
	var out []string
	for _, ag := range o.Agents {
		out = append(out, ag.Agent)
	}
	return strings.Join(out, " ")
}

// The Agent accounts page: each account once, with its machines, what runs
// with it, its usage and its limits; the machine card links to it.
func TestAgentAccounts(t *testing.T) {
	const jane, joe, env = "jane@example.com", "joe@example.com", "CLAUDE_CODE_OAUTH_TOKEN env"
	week3 := func(used float64) string { return window("seven_day", used, 3*24*time.Hour) }

	t.Run("two machines, one account", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.send("rc", rateEvent("allowed", window("five_hour", 0.2, 4*time.Hour), week3(0.3)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1 n2]" {
			t.Fatalf("entries: %q", got)
		}
		a := o.accounts("claude")[0]
		if len(a.Usage) != 2 || a.Usage[0].Label != "Session" || a.Usage[1].Label != "Week" || a.Usage[0].From != "n1" || !a.Reports || a.Auth != "subscription" {
			t.Fatalf("one set of bars: %+v", a)
		}
		if runsOf(a) != "rc cn2" {
			t.Errorf("runs: %q", runsOf(a))
		}
		if x, y := o.accountOn("n1", "claude"), o.accountOn("n2", "claude"); x == nil || y == nil || x.Key != a.Key || y.Key != a.Key {
			t.Errorf("the cards link to %v and %v, want %s", x, y, a.Key)
		}
		// The newer report wins, whichever machine sent it; still one entry.
		r.sendOn("n2", "cn2", rateEvent("allowed", week3(0.31)))
		o = r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1 n2]" {
			t.Fatalf("after n2 reported: %q", got)
		}
		if u := o.accounts("claude")[0].Usage; len(u) != 1 || u[0].Used != 0.31 || u[0].From != "n2" {
			t.Fatalf("after n2 reported: %+v", u)
		}
	})

	t.Run("two accounts of one agent", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", joe)
		r.machine("n3", "subscription", jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		r.sendOn("n2", "cn2", rateEvent("allowed", week3(0.7)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1 n3]; "+joe+"[n2]" {
			t.Fatalf("entries: %q", got)
		}
		if a, b := o.accountOn("n1", "claude"), o.accountOn("n2", "claude"); a == nil || b == nil || a.Key == b.Key || a.Usage[0].Used != 0.3 || b.Usage[0].Used != 0.7 {
			t.Fatalf("n1 %+v, n2 %+v", a, b)
		}
		if a, b := o.accountOn("n1", "claude"), o.accountOn("n2", "claude"); runsOf(*a) != "rc cn3" || runsOf(*b) != "cn2" {
			t.Errorf("runs: %q, %q", runsOf(*a), runsOf(*b))
		}
	})

	t.Run("the same name, windows that disagree", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		r.sendOn("n2", "cn2", rateEvent("allowed", window("seven_day", 0.6, 4*24*time.Hour)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1 n2]" {
			t.Fatalf("entries: %q", got)
		}
		a, b := o.accountOn("n1", "claude"), o.accountOn("n2", "claude")
		if a == nil || b == nil || a.Key != b.Key || a.Usage[0].Used != 0.6 || a.Usage[0].From != "n2" {
			t.Fatalf("n1 %+v, n2 %+v", a, b)
		}
	})

	t.Run("no name: an entry of its own each", func(t *testing.T) {
		r := newUsageRig(t)
		r.signIn(env, "")
		r.machine("n2", env, "")
		r.send("rc", rateEvent("allowed", week3(0.3)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != "[n1]; [n2]" {
			t.Fatalf("entries: %q", got)
		}
		a, b := o.accountOn("n1", "claude"), o.accountOn("n2", "claude")
		if a == nil || b == nil || a.Key == b.Key || len(a.Usage) != 1 || len(b.Usage) != 0 || a.Auth != env {
			t.Fatalf("n1 %+v, n2 %+v", a, b)
		}
	})

	t.Run("one machine with two agents", func(t *testing.T) {
		r := newUsageRig(t)
		r.s.db.Exec(`UPDATE nodes SET backend_cfg='{"codex":{"enabled":true}}' WHERE id='n1'`)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		r.send("rx", `{"type":"turn.completed","usage":{"input_tokens":10}}`)
		o := r.overview(nil)
		if got := o.agentIDs(); got != "claude codex" {
			t.Fatalf("agents: %q", got)
		}
		c, x := o.accountOn("n1", "claude"), o.accountOn("n1", "codex")
		if c == nil || x == nil || c.Key == x.Key {
			t.Fatalf("claude %+v, codex %+v", c, x)
		}
		if runsOf(*c) != "rc" || runsOf(*x) != "rx" {
			t.Errorf("runs: claude %q, codex %q", runsOf(*c), runsOf(*x))
		}
		if x.Reports || x.Usage == nil || len(x.Usage) != 0 || machinesOf(*x) != "n1" {
			t.Errorf("Codex reports no usage, and shows no empty bar: %+v", x)
		}
	})

	t.Run("a limit reached on one of two machines", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.send("rc", rateEvent("rejected", window("five_hour", 1, time.Hour), week3(0.4)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1 n2]" {
			t.Fatalf("entries: %q", got)
		}
		l := o.accounts("claude")[0].Limits
		if len(l) != 1 || l[0].Machine != "n1" || l[0].Limit.Warning || l[0].Limit.Message != "5-hour limit reached" || l[0].Limit.ResetsAt == 0 {
			t.Fatalf("limits: %+v", l)
		}
		// The card keeps its own line, and only n1's.
		for _, n := range o.Nodes {
			if got := n.Backends[0].Limit != nil; got != (n.ID == "n1") {
				t.Errorf("%s: limit on its card %v", n.ID, got)
			}
		}
		// A warning on the other machine is there too.
		r.sendOn("n2", "cn2", rateEvent("allowed_warning", window("five_hour", 0.95, time.Hour), week3(0.4)))
		l = r.overview(nil).accounts("claude")[0].Limits
		if len(l) != 2 || l[1].Machine != "n2" || !l[1].Limit.Warning {
			t.Fatalf("with a warning: %+v", l)
		}
	})

	t.Run("an agent switched off isn't there", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.s.db.Exec(`UPDATE nodes SET backend_cfg='{"claude":{"enabled":false}}' WHERE id='n2'`)
		o := r.overview(nil)
		if got := o.agentIDs(); got != "claude" {
			t.Fatalf("agents: %q (Codex is off everywhere)", got)
		}
		if got := o.entries("claude"); got != jane+"[n1]" {
			t.Fatalf("entries: %q", got)
		}
		if o.accountOn("n2", "claude") != nil {
			t.Errorf("n2 links to an account of an agent it has switched off")
		}
		r.s.db.Exec(`UPDATE nodes SET backend_cfg='{"claude":{"enabled":false}}'`)
		if o := r.overview(nil); len(o.Agents) != 0 || o.Agents == nil {
			t.Fatalf("all off: %+v", o.Agents)
		}
	})

	t.Run("on, but not signed in", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.s.storeBackends("n2", []proto.BackendInfo{{ID: "claude", Path: "/x", Auth: proto.AuthNone}})
		o := r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1]" {
			t.Fatalf("entries: %q", got)
		}
		w := o.Agents[0].Without
		if len(w) != 1 || w[0].ID != "n2" || w[0].Why != "not signed in" || o.accountOn("n2", "claude") != nil {
			t.Fatalf("without: %+v", w)
		}
	})

	t.Run("an account before its first report", func(t *testing.T) {
		r := newUsageRig(t)
		a := r.overview(nil).accountOn("n1", "claude")
		if a == nil || !a.Reports || a.Usage == nil || len(a.Usage) != 0 || a.Account != jane {
			t.Fatalf("%+v", a)
		}
	})

	t.Run("a machine offline: its last report still counts", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.sendOn("n2", "cn2", rateEvent("allowed", week3(0.3)))
		r.s.db.Exec(`UPDATE nodes SET last_seen=?, paused=1 WHERE id='n2'`, now()-time.Hour.Milliseconds())
		a := r.overview(nil).accounts("claude")[0]
		if len(a.Usage) != 1 || a.Usage[0].From != "n2" || a.Machines[1].Online || !a.Machines[1].Paused || !a.Machines[0].Online {
			t.Fatalf("%+v", a)
		}
	})

	t.Run("a report already in the database", func(t *testing.T) {
		r := newUsageRig(t)
		r.s.db.Exec(`UPDATE nodes SET backend_usage=? WHERE id='n1'`, fmt.Sprintf(
			`{"claude":{"windows":{"seven_day":{"used":0.4,"resets_at":%d}},"at":%d,"auth":"subscription","account":%q}}`,
			now()+3*24*time.Hour.Milliseconds(), now()-time.Minute.Milliseconds(), jane))
		if got := r.labels("claude"); got != "Week 40%" {
			t.Fatalf("%q", got)
		}
	})

	t.Run("a user who may read only some projects", func(t *testing.T) {
		r := newUsageRig(t)
		for _, slug := range []string{"p", "q"} {
			r.s.db.Exec(`INSERT INTO projects(slug,name,description,default_branch,review_mode,instructions,created_at) VALUES(?,?,'','main','agent','',?)`, slug, slug, now())
		}
		r.machine("n2", "subscription", jane)
		r.s.insertRun("cq", 2, nil, "n2", "work", &proto.Assignment{Backend: "claude"}, nil)
		if got := runsOf(r.overview(nil).accounts("claude")[0]); got != "rc cn2 cq" {
			t.Fatalf("an admin: %q", got)
		}
		o := r.overview(&access{u: grants{base: levelNone, projects: map[int64]int{1: levelRead}}})
		if got := runsOf(o.accounts("claude")[0]); got != "rc cn2" {
			t.Fatalf("a reader of p: %q", got)
		}
		if got := o.entries("claude"); got != jane+"[n1 n2]" {
			t.Errorf("entries: %q", got)
		}
	})

	t.Run("API keys are as many accounts", func(t *testing.T) {
		r := newUsageRig(t)
		const key = "ANTHROPIC_API_KEY env"
		r.signIn(key, "API key") // what the runner says of every key
		r.machine("n2", key, "API key")
		r.send("rc", rateEvent("allowed", week3(0.3)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != "API key[n1]; API key[n2]" {
			t.Fatalf("entries: %q", got)
		}
		a, b := o.accountOn("n1", "claude"), o.accountOn("n2", "claude")
		if a == nil || b == nil || a.Key == b.Key || len(a.Usage) != 1 || len(b.Usage) != 0 {
			t.Fatalf("n1 %+v, n2 %+v", a, b)
		}
	})

	t.Run("one subscription on Linux and macOS, before and after a change of plan", func(t *testing.T) {
		r := newUsageRig(t)
		r.signIn("subscription (credentials file)", "Jane <jane@example.com> · Pro")
		r.machine("n2", "macOS keychain (assumed)", "Jane <jane@example.com> · Pro")
		r.send("rc", rateEvent("allowed", week3(0.3)))
		o := r.overview(nil)
		accs := o.accounts("claude")
		if len(accs) != 1 || machinesOf(accs[0]) != "n1 n2" {
			t.Fatalf("entries: %q", o.entries("claude"))
		}
		key := accs[0].Key
		r.signIn("subscription (credentials file)", "Jane <jane@example.com> · Max")
		o = r.overview(nil)
		accs = o.accounts("claude")
		if len(accs) != 1 || machinesOf(accs[0]) != "n1 n2" || accs[0].Key != key || len(accs[0].Usage) != 1 {
			t.Fatalf("after n1 reports the new plan: %q, key %s (was %s), %+v", o.entries("claude"), accs[0].Key, key, accs[0].Usage)
		}
		// Another kind of login is the same account: an account is its address.
		r.machine("n3", "CLAUDE_CODE_OAUTH_TOKEN env", "Jane <jane@example.com> · Max")
		if accs := r.overview(nil).accounts("claude"); len(accs) != 1 || machinesOf(accs[0]) != "n1 n2 n3" || accs[0].Key != key {
			t.Fatalf("with a token from the environment: %q", r.overview(nil).entries("claude"))
		}
	})

	t.Run("a much older report doesn't split an account", func(t *testing.T) {
		r := newUsageRig(t)
		r.machine("n2", "subscription", jane)
		r.send("rc", rateEvent("allowed", week3(0.3)))
		// n1 has rested since; the provider reset the week early, and n2 sees the new one.
		var raw string
		r.s.db.QueryRow(`SELECT backend_usage FROM nodes WHERE id='n1'`).Scan(&raw)
		r.s.db.Exec(`UPDATE nodes SET backend_usage=? WHERE id='n1'`, strings.Replace(raw,
			fmt.Sprintf(`"at":%d`, storedAt(raw)), fmt.Sprintf(`"at":%d`, now()-(time.Hour+time.Minute).Milliseconds()), 1))
		r.sendOn("n2", "cn2", rateEvent("allowed", window("seven_day", 0.01, week)))
		o := r.overview(nil)
		if got := o.entries("claude"); got != jane+"[n1 n2]" {
			t.Fatalf("entries: %q", got)
		}
		if u := o.accounts("claude")[0].Usage; len(u) != 1 || u[0].Used != 0.01 || u[0].From != "n2" {
			t.Fatalf("the newer report: %+v", u)
		}
	})
}

// storedAt: the "at" of the claude report stored in nodes.backend_usage.
func storedAt(raw string) int64 {
	var m map[string]usageReport
	json.Unmarshal([]byte(raw), &m)
	return m["claude"].At
}
