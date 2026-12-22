package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

const day = 24 * time.Hour

// eventsServer is a server with a project and runs, each ended the given time
// ago (0 = still running) with n events.
func eventsServer(t *testing.T, dir string) *Server {
	t.Helper()
	s, err := New(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	s.db.Exec(`INSERT INTO projects(slug,name,created_at) VALUES('p','P',?)`, now())
	return s
}

func addRun(t *testing.T, s *Server, id string, endedAgo time.Duration, n int) {
	t.Helper()
	var pid int64
	s.db.QueryRow(`SELECT id FROM projects WHERE slug='p'`).Scan(&pid)
	s.insertRun(id, pid, nil, "m", "work", &proto.Assignment{Prompt: "the assignment of " + id}, nil)
	started := now() - (endedAgo + time.Hour).Milliseconds()
	s.db.Exec(`UPDATE runs SET started_at=? WHERE id=?`, started, id)
	if endedAgo > 0 {
		s.db.Exec(`UPDATE runs SET status='done', ended_at=?, result='finished' WHERE id=?`, now()-endedAgo.Milliseconds(), id)
	}
	tx, _ := s.db.Begin()
	for i := 0; i < n; i++ {
		tx.Exec(`INSERT INTO run_events(run_id,ts,type,data) VALUES(?,?,'assistant',?)`, id, started, fmt.Sprintf(`{"n":%d,"text":%q}`, i, strings.Repeat("x", 500)))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func eventCount(s *Server, id string) (n int) {
	s.db.QueryRow(`SELECT COUNT(*) FROM run_events WHERE run_id=?`, id).Scan(&n)
	return
}

func TestPruneRunEventsKeepsRunsAndRecentEvents(t *testing.T) {
	s := eventsServer(t, t.TempDir())
	s.KeepRunEvents = 7 * day
	addRun(t, s, "old", 10*day, 50)
	addRun(t, s, "recent", 2*day, 50)
	addRun(t, s, "running", 0, 50)
	s.db.Exec(`UPDATE runs SET started_at=? WHERE id='running'`, now()-(30*day).Milliseconds()) // old, but not ended

	s.pruneRunEvents()

	if n := eventCount(s, "old"); n != 0 {
		t.Errorf("events of a run that ended before the retention must go, %d left", n)
	}
	if n := eventCount(s, "recent"); n != 50 {
		t.Errorf("events of a run that ended within the retention must stay, %d of 50 left", n)
	}
	if n := eventCount(s, "running"); n != 50 {
		t.Errorf("a running run must keep all its events, %d of 50 left", n)
	}
	run, err := s.runByID("old")
	if err != nil || run.Prompt != "the assignment of old" || run.Result != "finished" || run.Status != "done" || run.EndedAt == 0 {
		t.Errorf("the run itself must stay: %+v, %v", run, err)
	}
}

func TestPruneRunEventsNeverWhenRetentionIsOff(t *testing.T) {
	s := eventsServer(t, t.TempDir())
	s.KeepRunEvents = 0
	addRun(t, s, "ancient", 400*day, 20)
	s.pruneRunEvents()
	if n := eventCount(s, "ancient"); n != 20 {
		t.Errorf("retention 0 keeps everything, %d of 20 left", n)
	}
}

// The single connection serialises every write: a prune in one statement
// would hold up every runner's events and every click until it is done.
func TestPruneRunEventsInBatchesLetsWritesThrough(t *testing.T) {
	s := eventsServer(t, t.TempDir())
	s.KeepRunEvents = 7 * day
	addRun(t, s, "big", 10*day, 30_000)
	addRun(t, s, "live", 0, 0)
	old := runEventsBatch
	runEventsBatch = 500
	defer func() { runEventsBatch = old }()

	done := make(chan int64)
	go func() { done <- s.pruneRunEvents() }()
	during := 0
	var deleted int64
	for running := true; running; {
		if _, err := s.db.Exec(`INSERT INTO run_events(run_id,ts,type,data) VALUES('live',?,'assistant','{}')`, now()); err != nil {
			t.Fatal(err)
		}
		select {
		case deleted = <-done:
			running = false
		default:
			during++
		}
	}
	if deleted != 30_000 || eventCount(s, "big") != 0 {
		t.Fatalf("all 30000 old events must go: deleted %d, left %d", deleted, eventCount(s, "big"))
	}
	if during < 10 {
		t.Errorf("only %d writes got through while 30000 events were deleted: the prune holds the database", during)
	}
}

func TestRunPageWithoutEvents(t *testing.T) {
	s := eventsServer(t, t.TempDir())
	s.KeepRunEvents = 7 * day
	addRun(t, s, "old", 10*day, 5)
	s.pruneRunEvents()

	get := func(path string, h func(w2 *httptest.ResponseRecorder)) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h(w)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w
	}
	r := httptest.NewRequest("GET", "/api/runs/old", nil)
	r.SetPathValue("id", "old")
	w := get("run", func(w *httptest.ResponseRecorder) { s.apiRun(w, r) })
	var run map[string]any
	json.Unmarshal(w.Body.Bytes(), &run)
	if run["prompt"] != "the assignment of old" || run["events_pruned"] != true {
		t.Errorf("the run page needs the assignment and that its events were pruned: prompt %q, events_pruned %v", run["prompt"], run["events_pruned"])
	}
	w = get("events", func(w *httptest.ResponseRecorder) { s.apiRunEvents(w, r) })
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("a pruned run has no events, got %d bytes", w.Body.Len())
	}
}

// A database from before: no auto_vacuum. The migration keeps what is still
// kept byte for byte, and the file shrinks once old events are gone.
func TestPruneRunEventsOnOldDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mgent.db")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(schema); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s := eventsServer(t, dir)
	s.db.Exec(`PRAGMA auto_vacuum=NONE`)
	s.db.Exec(`VACUUM`) // as an old server left it
	addRun(t, s, "old", 30*day, 20_000)
	addRun(t, s, "recent", day, 2_000)
	digest := func() string {
		h := sha256.New()
		rows, _ := s.db.Query(`SELECT id,run_id,ts,type,data FROM run_events WHERE run_id='recent' ORDER BY id`)
		defer rows.Close()
		for rows.Next() {
			var id, ts int64
			var run, typ, data string
			rows.Scan(&id, &run, &ts, &typ, &data)
			fmt.Fprintln(h, id, run, ts, typ, data)
		}
		return fmt.Sprintf("%x", h.Sum(nil))
	}
	before := digest()
	s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	var mode int
	s.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode)
	if mode != 0 {
		t.Fatalf("the old database should have no auto_vacuum, has %d", mode)
	}
	s.db.Close()
	sizeBefore := fileSize(t, path)

	s = eventsServer(t, dir) // the new version starts on it
	if d := digest(); d != before {
		t.Fatal("the migration changed events that are kept")
	}
	s.KeepRunEvents = 7 * day
	s.pruneRunEvents()
	if d := digest(); d != before {
		t.Fatal("the prune changed events that are kept")
	}
	s.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode)
	if mode != 2 {
		t.Errorf("auto_vacuum should be INCREMENTAL (2) after the prune, is %d", mode)
	}
	if after := fileSize(t, path) + fileSize(t, path+"-wal"); after > sizeBefore/3 {
		t.Errorf("the database should shrink: %d bytes before, %d after", sizeBefore, after)
	}
}

func TestNewDatabaseHasIncrementalVacuum(t *testing.T) {
	s := eventsServer(t, t.TempDir())
	var mode int
	s.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode)
	if mode != 2 {
		t.Errorf("a new database should be created with auto_vacuum INCREMENTAL (2), has %d", mode)
	}
}

func fileSize(t *testing.T, path string) int64 {
	st, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}
