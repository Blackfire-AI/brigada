package store

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
)

// TestTaskCommitLinesMigration pins 0118 on a store built at 0117 that
// holds a task: the old row requires no line, and the column is NOT NULL.
func TestTaskCommitLinesMigration(t *testing.T) {
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	const before = 117
	path := filepath.Join(t.TempDir(), "store.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs[:before] {
		exec(t, db, m.sql)
	}
	exec(t, db, "PRAGMA user_version = "+strconv.Itoa(before))
	task := insertTask(t, db, insertPlan(t, db, insertProject(t, db)))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT commit_lines FROM tasks WHERE id = ?", task); got != "[]" {
		t.Errorf("old task commit_lines = %q, want '[]'", got)
	}
	if _, err := s.db.Exec("UPDATE tasks SET commit_lines = NULL WHERE id = ?", task); err == nil {
		t.Error("commit_lines took NULL, want the NOT NULL refusal")
	}
}
