package store

import (
	"testing"
)

// TestRoleRequestWithdrawnMigration pins 0125 on a store built before
// it: its requests survive in their states, a request and a verify can
// be withdrawn afterwards, the open index stays, and an unknown state is
// still refused.
func TestRoleRequestWithdrawnMigration(t *testing.T) {
	path, db := buildBefore(t, "role_request_withdrawn", 124)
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
	exec(t, db, roleMessageInsert, 1, 1, role, other, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "open", roleMessageEvent(t, db), ts)
	exec(t, db, roleMessageInsert, 2, 1, role, other, "verify", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "dismissed", roleMessageEvent(t, db), ts)
	exec(t, db, roleMessageInsert, 3, 1, role, other, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "overdue", roleMessageEvent(t, db), ts)
	if _, err := db.Exec("UPDATE role_messages SET state = 'withdrawn' WHERE id = 1"); err == nil {
		t.Fatal("a withdrawn state was accepted before the migration")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	for id, state := range map[int]string{1: "open", 2: "dismissed", 3: "overdue"} {
		if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages WHERE id = ? AND state = ?", id, state); got != 1 {
			t.Errorf("message %d after the upgrade: %d rows in state %s, want 1", id, got, state)
		}
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'role_messages_open'"); got != 1 {
		t.Errorf("the role_messages_open index after the upgrade: %d, want 1", got)
	}
	exec(t, s.db, "UPDATE role_messages SET state = 'withdrawn' WHERE id IN (1, 3)")
	exec(t, s.db, roleMessageInsert, 4, 1, role, other, "verify", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "withdrawn", roleMessageEvent(t, s.db), ts)
	if _, err := s.db.Exec("UPDATE role_messages SET state = 'gone' WHERE id = 1"); err == nil {
		t.Error("an unknown state was accepted")
	}
	if _, err := s.db.Exec("UPDATE role_messages SET state = 'sent' WHERE id = 1"); err == nil {
		t.Error("a request in state sent was accepted")
	}
}
