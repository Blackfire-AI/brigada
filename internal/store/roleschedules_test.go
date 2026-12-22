package store

import "testing"

// TestRoleSchedulesMigration pins 0127 on a store built before it: its
// roles survive with no schedule, a name is unique within a role and may
// repeat across roles, and a role's removal takes its rows.
func TestRoleSchedulesMigration(t *testing.T) {
	path, db := buildBefore(t, "role_schedules", 126)
	project := insertProject(t, db)
	for _, name := range []string{"a", "b"} {
		if _, err := insertRole(db, name, project); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM roles"); got != 2 {
		t.Errorf("roles after the upgrade: %d, want 2", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_schedules"); got != 0 {
		t.Errorf("schedules after the upgrade: %d, want 0", got)
	}
	ins := `INSERT INTO role_schedules (role_id, name, cron, text, next_due) SELECT id, 'nine', '0 9 * * *', 't', '2026-10-13T09:00:00.000000000Z' FROM roles WHERE name = ?`
	exec(t, s.db, ins, "a")
	exec(t, s.db, ins, "b")
	if _, err := s.db.Exec(ins, "a"); err == nil {
		t.Error("a role took the schedule name nine twice")
	}
	exec(t, s.db, "DELETE FROM roles WHERE name = 'a'")
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_schedules"); got != 1 {
		t.Errorf("schedules after a role's removal: %d, want 1", got)
	}
}
