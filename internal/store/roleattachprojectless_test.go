package store

import (
	"strings"
	"testing"
)

// TestRoleAttachProjectlessMigration pins 0112 on a store built at 0111
// that holds a live foreman hold with its token: the hold survives
// unchanged, a role bound to no project can hold an attach with no
// project, the foreign keys still refuse an unknown project, and the
// table's stored definition carries the nullable column.
func TestRoleAttachProjectlessMigration(t *testing.T) {
	path, db := buildBefore(t, "role_attach_projectless", 111)
	project := insertProject(t, db)
	live := insertID(t, db, "INSERT INTO attach_holds (project_id, state, expires_at, created_at) VALUES (?, 'live', ?, ?)", project, "2026-10-12T15:37:51Z", ts)
	exec(t, db, "INSERT INTO hold_tokens (token_hash, project_id, hold_id, expires_at, created_at) VALUES ('h', ?, ?, ?, ?)", project, live, ts, ts)
	if _, err := db.Exec("INSERT INTO attach_holds (project_id, state, expires_at, created_at) VALUES (NULL, 'live', ?, ?)", ts, ts); err == nil {
		t.Fatal("a hold with no project was accepted before 0112")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT state FROM attach_holds WHERE id = ? AND project_id = ? AND role_id IS NULL AND expires_at = ?", live, project, "2026-10-12T15:37:51Z"); got != "live" {
		t.Errorf("the foreman hold after the upgrade: state %q, want it unchanged", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM hold_tokens WHERE hold_id = ?", live); got != 1 {
		t.Errorf("the foreman hold's tokens = %d, want 1", got)
	}
	res, err := insertRole(s.db, "assistant", 0)
	if err != nil {
		t.Fatal(err)
	}
	role, _ := res.LastInsertId()
	hold := insertID(t, s.db, "INSERT INTO attach_holds (project_id, role_id, state, expires_at, created_at) VALUES (NULL, ?, 'live', ?, ?)", role, ts, ts)
	exec(t, s.db, "INSERT INTO role_attach_tokens (token_hash, role_id, project_id, hold_id, expires_at, created_at) VALUES ('r', ?, NULL, ?, ?, ?)", role, hold, ts, ts)
	if _, err := s.db.Exec("INSERT INTO attach_holds (project_id, state, expires_at, created_at) VALUES (999999, 'live', ?, ?)", ts, ts); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Errorf("a hold of an unknown project: err = %v; want the foreign key to stand", err)
	}
	def := queryString(t, s.db, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'attach_holds'")
	if !strings.Contains(def, attachHoldsProjectColumnNullable) || strings.Contains(def, attachHoldsProjectColumn) {
		t.Errorf("attach_holds is defined as\n%s\nwant the nullable project column", def)
	}
	exec(t, s.db, "DELETE FROM roles WHERE id = ?", role)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM attach_holds WHERE id = ?", hold) + queryInt(t, s.db, "SELECT COUNT(*) FROM role_attach_tokens"); got != 0 {
		t.Errorf("the project-less hold and its token outlived the role: %d rows", got)
	}
}
