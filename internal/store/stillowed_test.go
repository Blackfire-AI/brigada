package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// TestOpenAddsRoleMessageStillOwed: a store built from the migrations
// through 0134, holding a delivery request and the foreman's reply to it,
// opens under the new code with role_messages.still_owed NULL on both
// rows: a note was not given before the column existed, and none is
// invented.
func TestOpenAddsRoleMessageStillOwed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatalf("open raw store: %v", err)
	}
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}
	for _, e := range entries {
		var n int
		if _, err := fmt.Sscanf(e.Name(), "%04d_", &n); err != nil || n > 134 {
			continue
		}
		body, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if _, err := db.Exec(string(body)); err != nil {
			t.Fatalf("apply %s by hand: %v", e.Name(), err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version = 134"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	const seed = "'2026-11-20T10:00:00Z'"
	for _, stmt := range []string{
		`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES (1, 'https://example.invalid/x.git', 'main', '{}', 'claude', 'sonnet', ` + seed + `, ` + seed + `)`,
		`INSERT INTO roles (id, name, project_id, definition_path, performer, session, created_at, updated_at)
			VALUES (1, 'ops', 1, '/roles/ops.md', 'agent', 'resume', ` + seed + `, ` + seed + `)`,
		`INSERT INTO events (id, kind, project_id, payload, created_at)
			VALUES (1, 'role_delivery_request', 1, '{}', ` + seed + `)`,
		`INSERT INTO events (id, kind, project_id, payload, created_at)
			VALUES (2, 'role_message', 1, '{}', ` + seed + `)`,
		`INSERT INTO role_messages (id, conversation, from_role_id, from_address, to_role_id, to_address,
			kind, body, ask, deadline, source, state, origin, event_id, created_at)
			VALUES (1, 1, 1, 'x/ops', NULL, 'x/foreman', 'request', 'the export',
			'build it', '2027-01-01T00:00:00Z', 'the user', 'answered', 'engine', 1, ` + seed + `)`,
		`INSERT INTO role_messages (id, conversation, from_role_id, from_address, to_role_id, to_address,
			kind, body, reply_to, state, origin, event_id, created_at)
			VALUES (2, 1, NULL, 'x/foreman', 1, 'x/ops', 'reply', 'planned', 1, 'sent', 'engine', 2, ` + seed + `)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v (%s)", err, stmt)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw store: %v", err)
	}

	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	for _, id := range []int{1, 2} {
		var note sql.NullString
		if err := s.db.QueryRow("SELECT still_owed FROM role_messages WHERE id = ?", id).Scan(&note); err != nil {
			t.Fatalf("read the note of message %d: %v", id, err)
		}
		if note.Valid {
			t.Errorf("message %d gained a note at the upgrade: %q", id, note.String)
		}
	}
}
