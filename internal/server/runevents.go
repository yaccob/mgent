package server

import "time"

// runEventsBatch is how many events one statement deletes: the database has a
// single connection, so every write in between waits for one batch at most.
var runEventsBatch = 1000

func (s *Server) runEventsLoop() {
	for {
		s.pruneRunEvents()
		time.Sleep(time.Hour)
	}
}

// pruneRunEvents deletes the events of runs that ended longer than
// KeepRunEvents ago (0 keeps them all). The runs themselves stay: assignment,
// times, result. Running runs keep everything, however old they are.
func (s *Server) pruneRunEvents() (deleted int64) {
	if s.KeepRunEvents <= 0 {
		return 0
	}
	cutoff := now() - s.KeepRunEvents.Milliseconds()
	for {
		var id string
		if s.db.QueryRow(`SELECT id FROM runs WHERE status<>'running' AND ended_at BETWEEN 1 AND ? AND events_pruned=0 LIMIT 1`, cutoff).Scan(&id) != nil {
			break
		}
		for {
			res, err := s.db.Exec(`DELETE FROM run_events WHERE id IN (SELECT id FROM run_events WHERE run_id=? LIMIT ?)`, id, runEventsBatch)
			if err != nil {
				s.logf("pruning the events of run %s: %v", id, err)
				return deleted
			}
			n, _ := res.RowsAffected()
			if deleted += n; n == 0 {
				break
			}
		}
		s.db.Exec(`UPDATE runs SET events_pruned=1 WHERE id=?`, id)
	}
	if deleted == 0 {
		return 0
	}
	s.logf("deleted %d events of runs that ended more than %v ago", deleted, s.KeepRunEvents)
	// A database from before auto_vacuum gets it with one VACUUM, the first
	// time there is space to give back. It locks the database while it
	// rewrites what is left, and needs room for a copy of that meanwhile.
	var mode int
	if s.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); mode == 0 {
		s.logf("rewriting the database once, so that it gives space back from now on (VACUUM)")
		s.db.Exec(`PRAGMA auto_vacuum=INCREMENTAL`)
		if _, err := s.db.Exec(`VACUUM`); err != nil {
			s.logf("VACUUM: %v", err)
		}
	} else {
		s.db.Exec(`PRAGMA incremental_vacuum`)
	}
	s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return deleted
}
