package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// roleMessageInsert is one message row; the caller gives the id, the
// conversation, the roles, the kind, reply_to, ask, deadline, source,
// state and event.
const roleMessageInsert = `INSERT INTO role_messages (id, conversation, from_role_id, from_address, to_role_id, to_address,
	kind, body, reply_to, ask, deadline, source, state, origin, event_id, created_at)
	VALUES (?, ?, ?, 'p/a', ?, 'p/b', ?, 'words', ?, ?, ?, ?, ?, 'engine', ?, ?)`

// roleMessageEvent appends a role_message event to point a row at.
func roleMessageEvent(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	return insertID(t, db, "INSERT INTO events (kind, created_at) VALUES ('role_message', ?)", ts)
}

// TestRoleMessagesMigrationFreshStore pins 0108 on a fresh store: a
// message, a request and a reply hold their rows under the table's
// CHECKs, the CHECKs refuse what a kind may not carry, and a removed
// role leaves its messages readable by address.
func TestRoleMessagesMigrationFreshStore(t *testing.T) {
	f := newFixture(t)
	a := insertID(t, f.db, `INSERT INTO roles (name, project_id, definition_path, performer, harness, model, session, created_at, updated_at)
		VALUES ('a', ?, '/roles/a.md', 'agent', 'claude', 'sonnet', 'fresh', ?, ?)`, f.project, ts, ts)
	b := insertID(t, f.db, `INSERT INTO roles (name, project_id, definition_path, performer, harness, model, session, created_at, updated_at)
		VALUES ('b', ?, '/roles/b.md', 'agent', 'claude', 'sonnet', 'fresh', ?, ?)`, f.project, ts, ts)

	// A conversation's first message names itself.
	exec(t, f.db, roleMessageInsert, 1, 1, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, f.db), ts)
	exec(t, f.db, roleMessageInsert, 2, 1, a, b, "request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "open", roleMessageEvent(t, f.db), ts)
	exec(t, f.db, roleMessageInsert, 3, 1, b, a, "reply", 2, "", "", "", "sent", roleMessageEvent(t, f.db), ts)
	exec(t, f.db, "UPDATE role_messages SET state = 'answered' WHERE id = 2")
	exec(t, f.db, "UPDATE role_messages SET state = 'overdue' WHERE id = 2")

	refused := []struct {
		name string
		args []any
	}{
		{"an unknown kind", []any{"note", nil, "", "", "", "sent"}},
		{"a reply naming no message", []any{"reply", nil, "", "", "", "sent"}},
		{"a message naming one it answers", []any{"message", 1, "", "", "", "sent"}},
		{"a request with no ask", []any{"request", nil, "", "2027-01-01T00:00:00Z", "the user", "open"}},
		{"a request with no deadline", []any{"request", nil, "a spec", "", "the user", "open"}},
		{"a request with no source", []any{"request", nil, "a spec", "2027-01-01T00:00:00Z", "", "open"}},
		{"a message carrying an ask", []any{"message", nil, "a spec", "", "", "sent"}},
		{"a request in state sent", []any{"request", nil, "a spec", "2027-01-01T00:00:00Z", "the user", "sent"}},
		{"a message in state open", []any{"message", nil, "", "", "", "open"}},
		{"an unknown state", []any{"message", nil, "", "", "", "lost"}},
	}
	for i, c := range refused {
		args := append([]any{10 + i, 1, a, b}, c.args...)
		args = append(args, roleMessageEvent(t, f.db), ts)
		if _, err := f.db.Exec(roleMessageInsert, args...); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("%s: err = %v; want a CHECK to refuse it", c.name, err)
		}
	}
	if _, err := f.db.Exec(roleMessageInsert, 20, 1, a, b, "message", nil, "", "", "", "sent", 9999, ts); err == nil {
		t.Error("a message of no event was accepted; want the foreign key to refuse it")
	}
	event := roleMessageEvent(t, f.db)
	exec(t, f.db, roleMessageInsert, 21, 1, a, b, "message", nil, "", "", "", "sent", event, ts)
	if _, err := f.db.Exec(roleMessageInsert, 22, 1, a, b, "message", nil, "", "", "", "sent", event, ts); err == nil {
		t.Error("a second message on one event was accepted; want UNIQUE to refuse it")
	}
	if _, err := f.db.Exec(roleMessageInsert, 23, 999, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, f.db), ts); err == nil {
		t.Error("a message in no conversation was accepted; want the foreign key to refuse it")
	}

	// A removed role's messages stay, by address.
	exec(t, f.db, "DELETE FROM roles WHERE id = ?", a)
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM role_messages WHERE from_role_id IS NULL AND from_address = 'p/a'"); got != 3 {
		t.Errorf("messages of the removed sender = %d, want 3 kept with no role id", got)
	}
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM role_messages WHERE to_role_id IS NULL"); got != 1 {
		t.Errorf("messages to the removed role = %d, want the reply alone", got)
	}
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM role_messages WHERE to_role_id = ?", b); got != 3 {
		t.Errorf("messages to the standing role = %d, want 3", got)
	}
	if got := queryStrings(t, f.db, "SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'role_messages' AND name NOT LIKE 'sqlite_%' ORDER BY name"); strings.Join(got, ",") != "role_messages_conversation,role_messages_matrix_event,role_messages_open" {
		t.Errorf("indexes = %v", got)
	}
}

// buildBeforeRoleMessages builds a store file at the version just
// before 0108, each migration run with its Go schema edit, and returns
// the open raw database.
func buildBeforeRoleMessages(t *testing.T) (string, *sql.DB) {
	t.Helper()
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	before := 0
	for _, m := range migs {
		if m.name == "role_messages" {
			before = m.version - 1
			break
		}
	}
	if before == 0 {
		t.Fatal("role_messages migration not found")
	}
	path := filepath.Join(t.TempDir(), "store.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	for _, m := range migs[:before] {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("migration %d: %v", m.version, err)
		}
		if edit := schemaEdits[m.version]; edit != nil {
			if err := edit(ctx, tx); err != nil {
				t.Fatalf("migration %d: schema edit: %v", m.version, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("migration %d: commit: %v", m.version, err)
		}
	}
	exec(t, db, "PRAGMA user_version = "+strconv.Itoa(before))
	return path, db
}

// TestRoleMessagesMigrationFromStoreBefore upgrades a store that stands
// at the migration before 0108 and holds roles with inbox rows: every
// row survives, nothing is backfilled, and the new table takes messages.
func TestRoleMessagesMigrationFromStoreBefore(t *testing.T) {
	path, db := buildBeforeRoleMessages(t)
	project := insertProject(t, db)
	res, err := insertRole(db, "a", project)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := res.LastInsertId()
	event := insertID(t, db, "INSERT INTO events (kind, project_id, created_at) VALUES ('role_user_message', ?, ?)", project, ts)
	exec(t, db, "INSERT INTO role_inbox (event_id, role_id, state) VALUES (?, ?, 'pending')", event, a)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.userVersion(context.Background()); err != nil || v != len(migs) {
		t.Errorf("user_version after upgrade = %d, %v; want the newest %d", v, err, len(migs))
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_inbox WHERE role_id = ? AND state = 'pending'", a); got != 1 {
		t.Errorf("pending inbox rows after the upgrade = %d, want 1", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_messages"); got != 0 {
		t.Errorf("role_messages rows after the upgrade = %d, want 0: there is nothing to backfill", got)
	}
	res, err = insertRole(s.db, "b", project)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := res.LastInsertId()
	exec(t, s.db, roleMessageInsert, 1, 1, a, b, "message", nil, "", "", "", "sent", roleMessageEvent(t, s.db), ts)
	if got := queryInt(t, s.db, "SELECT conversation FROM role_messages WHERE id = 1"); got != 1 {
		t.Errorf("conversation after the upgrade = %d, want 1", got)
	}
}
