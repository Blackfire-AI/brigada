package store

import "testing"

// A store from before the mark opens with every existing role unmarked, and
// a new role has no mark by default.
func TestRoleDefinitionFailureMigration(t *testing.T) {
	path, db := buildBefore(t, "role_definition_failure", 131)
	project := insertProject(t, db)
	role := insertID(t, db, `INSERT INTO roles (name, project_id, definition_path, performer, harness, model, session, created_at, updated_at)
		VALUES ('engineering', ?, '/roles/engineering.md', 'agent', 'claude', 'sonnet', 'fresh', ?, ?)`, project, ts, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM roles WHERE id = ? AND definition_failed_at IS NULL", role); got != 1 {
		t.Errorf("old roles marked on upgrade = %d, want the role unmarked", got)
	}
	exec(t, s.db, "UPDATE roles SET definition_failed_at = ? WHERE id = ?", ts, role)
	if got := queryString(t, s.db, "SELECT definition_failed_at FROM roles WHERE id = ?", role); got != ts {
		t.Errorf("definition_failed_at = %q, want %q", got, ts)
	}
}
