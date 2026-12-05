package store

import "testing"

// TestLandingCheckReuseMigrationKeepsTheRows builds the store of a binary
// that predates 0100_landing_check_reuse — a done work job and its
// landing — and opens it with this binary (design §7.1): the old job
// keeps no check record, so its task's next landing runs the check, and
// the old landing reused no job's check.
func TestLandingCheckReuseMigrationKeepsTheRows(t *testing.T) {
	path, db := buildBefore(t, "landing_check_reuse", 99)
	project := insertProject(t, db)
	task := insertTask(t, db, insertPlan(t, db, project))
	job := insertJob(t, db, project, task, "task:1", "done")
	exec(t, db, `INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
		VALUES (?, ?, 'main', 'abc123', 'pushed', ?)`, task, project, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT status || '|' || check_record FROM jobs WHERE id = ?", job); got != "done|" {
		t.Errorf("old job = %q, want it untouched with no check record", got)
	}
	if got := queryString(t, s.db, "SELECT commit_sha || '|' || check_reused_job FROM landings WHERE task_id = ?", task); got != "abc123|0" {
		t.Errorf("old landing = %q, want it untouched, reusing no check", got)
	}
	exec(t, s.db, "UPDATE jobs SET check_record = 'sha256:abc' WHERE id = ?", job)
	exec(t, s.db, "UPDATE landings SET check_reused_job = ? WHERE task_id = ?", job, task)
}
