package store

import (
	"fmt"
	"testing"
)

// TestOpencodeSessionDropMigration opens a store from before
// 0133_attach_session_gen, and so from before 0134_opencode_session_drop:
// an opencode session with no named model loses its stored id and gets the
// next generation, so a hold from before both no longer matches; a named
// model, another harness, a fresh role and a person's role keep theirs.
func TestOpencodeSessionDropMigration(t *testing.T) {
	path, db := buildBefore(t, "attach_session_gen", 132)
	type target struct {
		key, gen string
		id, hold int64
		dropped  bool
		stored   bool
	}
	const insert = "INSERT INTO attach_holds (project_id, role_id, state, expires_at, created_at) VALUES (?, ?, ?, ?, ?)"
	var targets []target
	add := func(kind string, id int64, dropped, stored bool, project, role any) {
		x := target{key: fmt.Sprintf("%s:%d", kind, id), id: id, dropped: dropped, stored: stored,
			gen: "SELECT foreman_session_gen FROM projects WHERE id = ?"}
		if kind == "role" {
			x.gen = "SELECT session_gen FROM roles WHERE id = ?"
		}
		if stored {
			exec(t, db, "INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES (?, 'old', 'active', ?)", x.key, ts)
		}
		x.hold = insertID(t, db, insert, project, role, "live", ts, ts)
		targets = append(targets, x)
	}
	for i, f := range []struct {
		harness, model  string
		dropped, stored bool
	}{
		{"opencode", "default", true, true},
		{"opencode", "", true, true},
		{"opencode", "default", true, false},
		{"opencode", "vendor/m", false, true},
		{"claude", "default", false, true},
	} {
		id := insertID(t, db, `INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES (?, 'main', '{}', ?, ?, ?, ?)`, fmt.Sprintf("https://example.invalid/%d.git", i), f.harness, f.model, ts, ts)
		exec(t, db, "UPDATE projects SET foreman_session_gen = 3 WHERE id = ?", id)
		add("foreman", id, f.dropped, f.stored, id, nil)
	}
	for i, r := range []struct {
		performer, harness, model, session string
		dropped, stored                    bool
	}{
		{"agent", "opencode", "default", "resume", true, true},
		{"agent", "opencode", "", "resume", true, true},
		{"agent", "opencode", "", "resume", true, false},
		{"agent", "opencode", "vendor/m", "resume", false, true},
		{"agent", "claude", "default", "resume", false, true},
		{"agent", "opencode", "default", "fresh", false, true},
		{"person", "opencode", "default", "resume", false, true},
	} {
		res, err := insertRole(db, fmt.Sprintf("r%d", i), 0)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		exec(t, db, "UPDATE roles SET performer = ?, harness = ?, model = ?, session = ?, session_gen = 3 WHERE id = ?",
			r.performer, r.harness, r.model, r.session, id)
		add("role", id, r.dropped, r.stored, nil, id)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	for _, x := range targets {
		gen, sessions := 3, 0
		if x.dropped {
			gen = 4
		} else if x.stored {
			sessions = 1
		}
		if got := queryInt(t, s.db, x.gen, x.id); got != gen {
			t.Errorf("%s has generation %d, want %d", x.key, got, gen)
		}
		if got := queryInt(t, s.db, "SELECT COUNT(*) FROM sessions WHERE key = ? AND harness_session_id = 'old'", x.key); got != sessions {
			t.Errorf("%s holds %d stored ids, want %d", x.key, got, sessions)
		}
		if got := queryInt(t, s.db, "SELECT session_gen FROM attach_holds WHERE id = ?", x.hold); got != 3 {
			t.Errorf("the hold of %s has session_gen %d, want 3, the one before the drop", x.key, got)
		}
	}
}
