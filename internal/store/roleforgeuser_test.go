package store

import (
	"testing"
)

// TestRoleForgeUserMigration pins 0126 on a store built before it: its
// roles survive with no forge user, a login can be set afterwards, and a
// second role naming the same login is refused by the index, across
// projects, while any number of roles hold none.
func TestRoleForgeUserMigration(t *testing.T) {
	path, db := buildBefore(t, "role_forge_user", 125)
	project := insertProject(t, db)
	for _, name := range []string{"a", "b", "c"} {
		if _, err := insertRole(db, name, project); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM roles WHERE forge_user = ''"); got != 3 {
		t.Errorf("roles with no forge user after the upgrade: %d, want 3", got)
	}
	exec(t, s.db, "UPDATE roles SET forge_user = 'alice' WHERE name = 'a'")
	if _, err := s.db.Exec("UPDATE roles SET forge_user = 'alice' WHERE name = 'b'"); err == nil {
		t.Error("a second role took the login alice")
	}
	if _, err := insertRole(s.db, "d", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE roles SET forge_user = 'alice' WHERE name = 'd'"); err == nil {
		t.Error("a role of another project took the login alice")
	}
	exec(t, s.db, "UPDATE roles SET forge_user = 'bob' WHERE name = 'b'")
}
