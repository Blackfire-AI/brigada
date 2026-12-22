package store

import (
	"testing"
)

// TestRoleMessageDismissedMigration pins 0124 on a store built before it:
// its request survives, a request can be dismissed afterwards, and an
// unknown state is still refused.
func TestRoleMessageDismissedMigration(t *testing.T) {
	path, db := buildBefore(t, "role_message_dismissed", 123)
	project := insertProject(t, db)
	res, err := insertRole(db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	role, _ := res.LastInsertId()
	res, err = insertRole(db, "b", project)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := res.LastInsertId()
	event := roleMessageEvent(t, db)
	exec(t, db, roleMessageInsert, 1, 1, role, other, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "open", event, ts)
	if _, err := db.Exec("UPDATE role_messages SET state = 'dismissed' WHERE id = 1"); err == nil {
		t.Fatal("a dismissed state was accepted before the migration")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages WHERE id = 1 AND state = 'open'"); got != 1 {
		t.Errorf("the old request after the upgrade: %d open rows, want 1", got)
	}
	exec(t, s.db, "UPDATE role_messages SET state = 'dismissed' WHERE id = 1")
	exec(t, s.db, roleMessageInsert, 2, 1, role, other, "verify", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "dismissed", roleMessageEvent(t, s.db), ts)
	if _, err := s.db.Exec("UPDATE role_messages SET state = 'gone' WHERE id = 1"); err == nil {
		t.Error("an unknown state was accepted")
	}
}
