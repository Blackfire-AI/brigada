package store

import "testing"

// TestTaskGivenNotesMigration opens a store from before
// 0137_task_given_notes with a task carrying a pending note: the new
// table is there and empty — no given note was ever recorded — and the
// pending note is untouched, so an old store comes up correct.
func TestTaskGivenNotesMigration(t *testing.T) {
	path, db := buildBefore(t, "task_given_notes", 136)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	task := insertTask(t, db, plan)
	exec(t, db, "UPDATE tasks SET note = 'use the v2 client' WHERE id = ?", task)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM task_given_notes"); got != 0 {
		t.Errorf("task_given_notes holds %d rows on an old store, want 0", got)
	}
	if got := queryString(t, s.db, "SELECT note FROM tasks WHERE id = ?", task); got != "use the v2 client" {
		t.Errorf("the pending note = %q, want it untouched", got)
	}
	// A given note row takes the source CHECK and orders by id.
	a := insertID(t, s.db, `INSERT INTO task_given_notes (task_id, job_id, text, source, created_at)
		VALUES (?, NULL, 'first', 'note', ?)`, task, ts)
	b := insertID(t, s.db, `INSERT INTO task_given_notes (task_id, job_id, text, source, created_at)
		VALUES (?, NULL, 'second', 'note', ?)`, task, ts)
	if a >= b {
		t.Errorf("ids %d, %d do not order oldest first", a, b)
	}
	if got := queryStrings(t, s.db, "SELECT text FROM task_given_notes WHERE source IN ('note','question') ORDER BY id"); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Errorf("given notes = %v, want [first second]", got)
	}
}
