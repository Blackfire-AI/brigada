package store

import (
	"testing"
)

// TestRoleAttachTokensMigration pins 0111 on a store built at 0110 that
// holds a live and a released foreman hold: both survive unchanged with
// role_id NULL, a role's hold and its token are stored, the token
// cascades with its hold, and the foreign keys refuse an unknown role.
func TestRoleAttachTokensMigration(t *testing.T) {
	path, db := buildBefore(t, "role_attach_tokens", 110)
	project := insertProject(t, db)
	live := insertID(t, db, "INSERT INTO attach_holds (project_id, state, expires_at, created_at) VALUES (?, 'live', ?, ?)", project, "2026-10-12T15:37:51Z", ts)
	released := insertID(t, db, "INSERT INTO attach_holds (project_id, state, expires_at, created_at) VALUES (?, 'released', ?, ?)", project, ts, ts)
	exec(t, db, "INSERT INTO hold_tokens (token_hash, project_id, hold_id, expires_at, created_at) VALUES ('h', ?, ?, ?, ?)", project, live, ts, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	for id, want := range map[int64]string{live: "live", released: "released"} {
		if got := queryString(t, s.db, "SELECT state FROM attach_holds WHERE id = ? AND project_id = ? AND role_id IS NULL AND created_at = ?", id, project, ts); got != want {
			t.Errorf("hold %d after the upgrade: state %q, want %q with role_id NULL", id, got, want)
		}
	}
	if got := queryString(t, s.db, "SELECT expires_at FROM attach_holds WHERE id = ?", live); got != "2026-10-12T15:37:51Z" {
		t.Errorf("the live hold's expiry = %q, want it unchanged", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM hold_tokens"); got != 1 {
		t.Errorf("foreman hold tokens = %d, want 1", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_attach_tokens"); got != 0 {
		t.Errorf("role attach tokens after the upgrade = %d, want 0", got)
	}

	res, err := insertRole(s.db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	role, _ := res.LastInsertId()
	hold := insertID(t, s.db, "INSERT INTO attach_holds (project_id, role_id, state, expires_at, created_at) VALUES (?, ?, 'live', ?, ?)", project, role, ts, ts)
	exec(t, s.db, "INSERT INTO role_attach_tokens (token_hash, role_id, project_id, hold_id, expires_at, created_at) VALUES ('a', ?, ?, ?, ?, ?)", role, project, hold, ts, ts)
	exec(t, s.db, "INSERT INTO role_attach_tokens (token_hash, role_id, project_id, hold_id, expires_at, created_at) VALUES ('b', ?, NULL, ?, ?, ?)", role, hold, ts, ts)
	if _, err := s.db.Exec("INSERT INTO role_attach_tokens (token_hash, role_id, hold_id, expires_at, created_at) VALUES ('a', ?, ?, ?, ?)", role, hold, ts, ts); err == nil {
		t.Error("a duplicate token hash was accepted")
	}
	if _, err := s.db.Exec("INSERT INTO role_attach_tokens (token_hash, role_id, hold_id, expires_at, created_at) VALUES ('c', 999999, ?, ?, ?)", hold, ts, ts); err == nil {
		t.Error("a token of an unknown role was accepted")
	}
	exec(t, s.db, "DELETE FROM attach_holds WHERE id = ?", hold)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_attach_tokens"); got != 0 {
		t.Errorf("role attach tokens after their hold's removal = %d, want 0", got)
	}
	exec(t, s.db, "INSERT INTO attach_holds (project_id, role_id, state, expires_at, created_at) VALUES (?, ?, 'live', ?, ?)", project, role, ts, ts)
	exec(t, s.db, "DELETE FROM roles WHERE id = ?", role)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM attach_holds WHERE role_id IS NOT NULL"); got != 0 {
		t.Errorf("holds of a removed role = %d, want 0", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM attach_holds"); got != 2 {
		t.Errorf("foreman holds after the role's removal = %d, want the 2 that were there", got)
	}
}
