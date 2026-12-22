package store

import "testing"

// TestTaskHeavyRetrySpentMigration pins 0140 on a store built at 0139 that
// holds a task: after the upgrade the old row has heavy_retry_spent at 0,
// and the column takes 0 and 1.
func TestTaskHeavyRetrySpentMigration(t *testing.T) {
	path, db := buildBefore(t, "task_heavy_retry_spent", 139)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	task := insertTask(t, db, plan)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if n := queryInt(t, s.db, "SELECT heavy_retry_spent FROM tasks WHERE id = ?", task); n != 0 {
		t.Errorf("the old task's heavy_retry_spent after the upgrade = %d, want 0", n)
	}
	exec(t, s.db, "UPDATE tasks SET heavy_retry_spent = 1 WHERE id = ?", task)
	if n := queryInt(t, s.db, "SELECT heavy_retry_spent FROM tasks WHERE id = ?", task); n != 1 {
		t.Errorf("heavy_retry_spent after setting 1 = %d, want 1", n)
	}
	exec(t, s.db, "UPDATE tasks SET heavy_retry_spent = 0 WHERE id = ?", task)
	if n := queryInt(t, s.db, "SELECT heavy_retry_spent FROM tasks WHERE id = ?", task); n != 0 {
		t.Errorf("heavy_retry_spent after setting 0 = %d, want 0", n)
	}
}
