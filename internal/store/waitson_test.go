package store

import "testing"

// TestTaskWaitsOnMigration pins 0117 on a store built at 0116 that holds
// a parked task (§6.1, §11): after the upgrade the old task has no link,
// a link set on a park stays while the task stays at needs_foreman, and
// it ends on the task's way out of needs_foreman, whatever the next state.
func TestTaskWaitsOnMigration(t *testing.T) {
	path, db := buildBefore(t, "task_waits_on", 116)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	parked := insertTask(t, db, plan)
	exec(t, db, "UPDATE tasks SET state = 'needs_foreman' WHERE id = ?", parked)
	awaited := insertTask(t, db, plan)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM tasks WHERE waits_on IS NULL"); n != 2 {
		t.Errorf("tasks with no link after the upgrade = %d, want 2", n)
	}
	for _, next := range []string{"running", "ready", "cancelled", "retired", "done"} {
		exec(t, s.db, "UPDATE tasks SET state = 'needs_foreman', waits_on = ? WHERE id = ?", awaited, parked)
		exec(t, s.db, "UPDATE tasks SET updated_at = ? WHERE id = ?", ts, parked)
		if n := queryInt(t, s.db, "SELECT COUNT(*) FROM tasks WHERE id = ? AND waits_on = ?", parked, awaited); n != 1 {
			t.Fatalf("the link did not stay with the park")
		}
		exec(t, s.db, "UPDATE tasks SET state = 'needs_foreman' WHERE id = ?", parked)
		if n := queryInt(t, s.db, "SELECT COUNT(*) FROM tasks WHERE id = ? AND waits_on = ?", parked, awaited); n != 1 {
			t.Fatalf("a park kept at needs_foreman lost its link")
		}
		exec(t, s.db, "UPDATE tasks SET state = ? WHERE id = ?", next, parked)
		if n := queryInt(t, s.db, "SELECT COUNT(*) FROM tasks WHERE id = ? AND waits_on IS NULL", parked); n != 1 {
			t.Errorf("leaving needs_foreman for %s kept the link", next)
		}
	}
}
