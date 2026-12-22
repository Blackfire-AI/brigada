package store

import (
	"fmt"
	"testing"
)

// TestJobHardCapPartsMigration pins 0129 on a store built before it: a
// work job leased by the older binary survives with its lease and carries
// no stored parts, which the engine reads as the kind's own cap.
func TestJobHardCapPartsMigration(t *testing.T) {
	path, db := buildBefore(t, "job_hard_cap_parts", 128)
	project := insertProject(t, db)
	task := insertTask(t, db, insertPlan(t, db, project))
	job := insertJob(t, db, project, task, fmt.Sprintf("task:%d", task), "leased")
	const leased = "2026-11-09T10:00:00.000000000Z"
	exec(t, db, "UPDATE jobs SET lease_id = 'lease-1', last_leased = ? WHERE id = ?", leased, job)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT hard_cap_parts IS NULL FROM jobs WHERE id = ?", job); got != 1 {
		t.Error("the job leased before the upgrade has stored parts, want NULL")
	}
	if got := queryString(t, s.db, "SELECT status || ' ' || lease_id || ' ' || last_leased FROM jobs WHERE id = ?", job); got != "leased lease-1 "+leased {
		t.Errorf("the job after the upgrade = %q, want its lease kept", got)
	}
}
