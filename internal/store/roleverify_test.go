package store

import (
	"strings"
	"testing"
)

// TestRoleVerifyMigration pins 0113 on a store built at 0112 that holds
// an open request and its reply: the rows survive unchanged, a verify
// is refused before and held after, the CHECKs hold a verify to a
// request's ask, deadline, source and states, and the table's stored
// definition carries the widened CHECKs. 0114 widens the kind CHECK
// again for a post, so the definition carries that wording instead of
// 0113's.
func TestRoleVerifyMigration(t *testing.T) {
	path, db := buildBefore(t, "role_verify", 112)
	project := insertProject(t, db)
	res, err := insertRole(db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := res.LastInsertId()
	if res, err = insertRole(db, "b", project); err != nil {
		t.Fatal(err)
	}
	b, _ := res.LastInsertId()
	exec(t, db, roleMessageInsert, 1, 1, a, b, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "open", roleMessageEvent(t, db), ts)
	exec(t, db, roleMessageInsert, 2, 1, b, a, "reply", 1, "", "", "", "sent", roleMessageEvent(t, db), ts)
	if _, err := db.Exec(roleMessageInsert, 3, 1, a, b, "verify", nil, "a check", "2027-01-01T00:00:00Z", "the plan", "open", roleMessageEvent(t, db), ts); err == nil {
		t.Fatal("a verify was accepted before 0113")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT state FROM role_messages WHERE id = 1 AND kind = 'request' AND ask = 'a spec' AND source = 'the user'"); got != "open" {
		t.Errorf("the request after the upgrade: state %q, want it unchanged", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages WHERE id = 2 AND kind = 'reply' AND reply_to = 1"); got != 1 {
		t.Errorf("the reply after the upgrade: %d rows, want 1", got)
	}
	exec(t, s.db, roleMessageInsert, 3, 1, a, b, "verify", nil, "a check", "2027-01-01T00:00:00Z", "the plan", "open", roleMessageEvent(t, s.db), ts)
	exec(t, s.db, "UPDATE role_messages SET state = 'overdue' WHERE id = 3")
	exec(t, s.db, "UPDATE role_messages SET state = 'answered' WHERE id = 3")
	exec(t, s.db, roleMessageInsert, 4, 1, a, b, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "open", roleMessageEvent(t, s.db), ts)
	exec(t, s.db, roleMessageInsert, 5, 1, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, s.db), ts)

	refused := []struct {
		name string
		args []any
	}{
		{"an unknown kind", []any{"note", nil, "", "", "", "sent"}},
		{"a verify with no ask", []any{"verify", nil, "", "2027-01-01T00:00:00Z", "the plan", "open"}},
		{"a verify with no deadline", []any{"verify", nil, "a check", "", "the plan", "open"}},
		{"a verify with no source", []any{"verify", nil, "a check", "2027-01-01T00:00:00Z", "", "open"}},
		{"a verify in state sent", []any{"verify", nil, "a check", "2027-01-01T00:00:00Z", "the plan", "sent"}},
		{"a verify naming a message it answers", []any{"verify", 1, "a check", "2027-01-01T00:00:00Z", "the plan", "open"}},
		{"a request with no ask", []any{"request", nil, "", "2027-01-01T00:00:00Z", "the user", "open"}},
		{"a request in state sent", []any{"request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "sent"}},
		{"a message carrying an ask", []any{"message", nil, "a spec", "", "", "sent"}},
		{"a message in state open", []any{"message", nil, "", "", "", "open"}},
	}
	for i, c := range refused {
		args := append([]any{10 + i, 1, a, b}, c.args...)
		args = append(args, roleMessageEvent(t, s.db), ts)
		if _, err := s.db.Exec(roleMessageInsert, args...); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("%s: err = %v; want a CHECK to refuse it", c.name, err)
		}
	}
	def := queryString(t, s.db, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'role_messages'")
	for _, want := range []string{roleMessagesKindCheckPost, roleMessagesAskCheckVerify, roleMessagesNoAskCheckVerify, roleMessagesStateCheckVerify} {
		if !strings.Contains(def, want) {
			t.Errorf("role_messages is defined as\n%s\nwant %s", def, want)
		}
	}
	for _, old := range []string{roleMessagesKindCheck, roleMessagesKindCheckVerify, roleMessagesAskCheck, roleMessagesNoAskCheck, roleMessagesStateCheck} {
		if strings.Contains(def, old) {
			t.Errorf("role_messages still carries %s", old)
		}
	}
}
