package store

import "testing"

// TestAttachSessionGenMigration opens a store from before
// 0133_attach_session_gen with a foreman hold and two role holds, one of
// them bound to no project: each takes the session generation of the
// session it attaches to, never the other's.
func TestAttachSessionGenMigration(t *testing.T) {
	path, db := buildBefore(t, "attach_session_gen", 132)
	project := insertProject(t, db)
	exec(t, db, "UPDATE projects SET foreman_session_gen = 3 WHERE id = ?", project)
	role := func(name string, project, gen int64) int64 {
		res, err := insertRole(db, name, project)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		exec(t, db, "UPDATE roles SET session_gen = ? WHERE id = ?", gen, id)
		return id
	}
	const insert = "INSERT INTO attach_holds (project_id, role_id, state, expires_at, created_at) VALUES (?, ?, ?, ?, ?)"
	want := map[int64]int{
		insertID(t, db, insert, project, nil, "live", ts, ts):                   3,
		insertID(t, db, insert, project, role("a", project, 7), "live", ts, ts): 7,
		insertID(t, db, insert, nil, role("b", 0, 5), "expired", ts, ts):        5,
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	for hold, gen := range want {
		if got := queryInt(t, s.db, "SELECT COALESCE(session_gen, -1) FROM attach_holds WHERE id = ?", hold); got != gen {
			t.Errorf("hold %d has session_gen %d, want %d", hold, got, gen)
		}
	}
}
