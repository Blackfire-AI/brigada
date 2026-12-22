package store

import "testing"

// TestPauseAbandonedMigration pins 0128 on a store built before it: a
// live drain pause and a lifted one survive with their intervals, and
// carry no ended job, no event and no entry.
func TestPauseAbandonedMigration(t *testing.T) {
	path, db := buildBefore(t, "pause_abandoned", 127)
	exec(t, db, `INSERT INTO pauses (project_id, origin, started_at, ended_at) VALUES
		(NULL, 'user', '2026-11-08T10:00:00.000000000Z', '2026-11-08T11:00:00.000000000Z'),
		(NULL, 'drain', '2026-11-09T10:00:00.000000000Z', NULL)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, `SELECT COUNT(*) FROM pauses WHERE last_job_ended_at IS NULL
		AND abandoned_at IS NULL AND abandoned_raised_at IS NULL`); got != 2 {
		t.Errorf("pauses with the new columns NULL = %d, want both", got)
	}
	if got := queryString(t, s.db, `SELECT started_at FROM pauses WHERE ended_at IS NULL AND project_id IS NULL AND origin = 'drain'`); got != "2026-11-09T10:00:00.000000000Z" {
		t.Errorf("the live drain pause starts at %q after the upgrade", got)
	}
	// One live pause per scope still holds.
	if _, err := s.db.Exec("INSERT INTO pauses (origin, started_at) VALUES ('user', '2026-11-10T10:00:00.000000000Z')"); err == nil {
		t.Error("a second live pause of the engine was stored")
	}
}
