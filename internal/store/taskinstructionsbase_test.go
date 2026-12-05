package store

import "testing"

// TestTaskInstructionsBaseMigrationKeepsTheRules builds the store of a
// binary that predates 0101_task_instructions_base — a task with its
// worker and reviewer texts recorded — and opens it with this binary
// (design §5.9 'Versioning'): the old task keeps its texts and records
// no base, since it ran on its rules alone, and a base can be recorded
// afterwards.
func TestTaskInstructionsBaseMigrationKeepsTheRules(t *testing.T) {
	path, db := buildBefore(t, "task_instructions_base", 100)
	project := insertProject(t, db)
	task := insertTask(t, db, insertPlan(t, db, project))
	exec(t, db, `UPDATE tasks SET instructions = 'old rules', instructions_meta = '{"source":"local","digest":"d","bytes":9}',
		reviewer_instructions = 'old review' WHERE id = ?`, task)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	got := queryString(t, s.db, `SELECT instructions || '|' || reviewer_instructions || '|' || instructions_base || '|' ||
		instructions_base_meta || '|' || reviewer_instructions_base || '|' || reviewer_instructions_base_meta FROM tasks WHERE id = ?`, task)
	if got != "old rules|old review||||" {
		t.Errorf("old task = %q, want its texts untouched and no base recorded", got)
	}
	exec(t, s.db, `UPDATE tasks SET instructions_base = 'base', instructions_base_meta = '{"version":"1.6.0"}' WHERE id = ?`, task)
}
