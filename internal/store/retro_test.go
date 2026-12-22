package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// buildBefore builds the store a binary that predates the named
// migration leaves behind: every earlier migration's SQL and schema
// edit applied, user_version at the one before.
func buildBefore(t *testing.T, name string, want int) (string, *sql.DB) {
	t.Helper()
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	before := 0
	for _, m := range migs {
		if m.name == name {
			before = m.version - 1
			break
		}
	}
	if before != want {
		t.Fatalf("%s applies after version %d, want %d", name, before, want)
	}
	path := filepath.Join(t.TempDir(), "store.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs[:before] {
		exec(t, db, m.sql)
		if edit, ok := schemaEdits[m.version]; ok {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if err := edit(context.Background(), tx); err != nil {
				t.Fatalf("schema edit %d: %v", m.version, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec(t, db, "PRAGMA user_version = "+strconv.Itoa(before))
	return path, db
}

// TestRetroMigrationsKeepTheRows builds the store of a binary that
// predates 0096_retro_offers — a project with a task, a role text and
// a skill — and opens it with this binary (design §14.1, §14.4): the
// old task is no retro, the role text and the skill keep their text,
// source and digest with no retro commit or replaced digest, the skill
// reads imported, and the new tables and columns take their values.
func TestRetroMigrationsKeepTheRows(t *testing.T) {
	path, db := buildBefore(t, "retro_offers", 95)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	task := insertTask(t, db, plan)
	exec(t, db, `INSERT INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at)
		VALUES (?, 'worker', 'Use tabs.', 'imported', 'h1', 'd1', ?)`, project, ts)
	exec(t, db, `INSERT INTO skills (project_id, name, description, for_role, text, digest, tree_digest)
		VALUES (?, 'bugfix', 'fix a bug', 'both', 'reproduce first', 'd2', 't2')`, project)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryInt(t, s.db, "SELECT retro FROM tasks WHERE id = ?", task); got != 0 {
		t.Errorf("old task retro = %d, want 0: no task before the column is a retro", got)
	}
	if got := queryString(t, s.db, "SELECT state || ' ' || title FROM tasks WHERE id = ?", task); got != "ready a task" {
		t.Errorf("old task = %q, want ready a task untouched", got)
	}
	if got := queryString(t, s.db, `SELECT text || '|' || source || '|' || settings_version || '|' || digest || '|' || retro_commit || '|' || replaced_digest
		FROM role_instructions WHERE project_id = ?`, project); got != "Use tabs.|imported|h1|d1||" {
		t.Errorf("old role row = %q, want it untouched with no retro commit", got)
	}
	if got := queryString(t, s.db, `SELECT text || '|' || digest || '|' || tree_digest || '|' || source || '|' || retro_commit || '|' || replaced_digest
		FROM skills WHERE project_id = ?`, project); got != "reproduce first|d2|t2|imported||" {
		t.Errorf("old skill row = %q, want it untouched and imported", got)
	}

	// The widened source CHECK takes retro; anything else is still refused.
	exec(t, s.db, `UPDATE role_instructions SET source = 'retro', retro_commit = 'abc', replaced_digest = 'd1' WHERE project_id = ?`, project)
	if _, err := s.db.Exec(`UPDATE role_instructions SET source = 'pulled' WHERE project_id = ?`, project); err == nil {
		t.Error("role source pulled was taken, want the CHECK to refuse it")
	}
	exec(t, s.db, `UPDATE skills SET source = 'retro', retro_commit = 'abc' WHERE project_id = ?`, project)
	if _, err := s.db.Exec(`UPDATE skills SET source = 'local' WHERE project_id = ?`, project); err == nil {
		t.Error("skill source local was taken, want the CHECK to refuse it")
	}
	if _, err := s.db.Exec(`UPDATE tasks SET retro = 2 WHERE id = ?`, task); err == nil {
		t.Error("tasks.retro 2 was taken, want the CHECK to refuse it")
	}

	cols := queryStrings(t, s.db, "SELECT name FROM pragma_table_info('retro_offers')")
	for _, c := range []string{"project_id", "tasks", "offered_at", "retro_task_id", "lapsed_at", "applied_commit"} {
		if !slices.Contains(cols, c) {
			t.Errorf("retro_offers has no %s column: %v", c, cols)
		}
	}
	offer := insertID(t, s.db, `INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (?, '[{"task_id":1,"flags":["needs_help"]}]', ?)`, project, ts)
	if _, err := s.db.Exec(`INSERT INTO retro_offers (project_id, offered_at) VALUES (?, ?)`, project, ts); err == nil {
		t.Error("a second open offer was taken, want one open offer per project")
	}
	if _, err := s.db.Exec(`UPDATE retro_offers SET retro_task_id = ?, lapsed_at = ? WHERE id = ?`, task, ts, offer); err == nil {
		t.Error("an offer both bound and lapsed was taken, want the CHECK to refuse it")
	}
	exec(t, s.db, `UPDATE retro_offers SET retro_task_id = ? WHERE id = ?`, task, offer)
	exec(t, s.db, `INSERT INTO retro_cursors (project_id, task_id, settled_at, updated_at) VALUES (?, ?, ?, ?)`, project, task, ts, ts)
	if got := queryInt(t, s.db, "SELECT task_id FROM retro_cursors WHERE project_id = ?", project); got != int(task) {
		t.Errorf("cursor task = %d, want %d", got, task)
	}
	// The next offer opens once the last is bound.
	exec(t, s.db, `INSERT INTO retro_offers (project_id, offered_at) VALUES (?, ?)`, project, ts)
}

// TestRetroRunnerMigrationKeepsTheRows builds the store of a binary that
// predates 0098_retro_runner — a runner and a role text — and opens it
// with this binary (design §14.3): the old runner advertises no
// capability and the old role row names no path until the next register
// and import write them.
func TestRetroRunnerMigrationKeepsTheRows(t *testing.T) {
	path, db := buildBefore(t, "retro_runner", 97)
	project := insertProject(t, db)
	exec(t, db, `INSERT INTO runners (name, created_at, last_seen_at) VALUES ('r1', ?, ?)`, ts, ts)
	exec(t, db, `INSERT INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at)
		VALUES (?, 'reviewer', 'Read the tests.', 'imported', 'h1', 'd1', ?)`, project, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT capabilities FROM runners WHERE name = 'r1'"); got != "[]" {
		t.Errorf("old runner capabilities = %q, want []", got)
	}
	if got := queryString(t, s.db, "SELECT text || '|' || source || '|' || path FROM role_instructions WHERE project_id = ?", project); got != "Read the tests.|imported|" {
		t.Errorf("old role row = %q, want it untouched with no path", got)
	}
	exec(t, s.db, `UPDATE runners SET capabilities = '["retro"]' WHERE name = 'r1'`)
	exec(t, s.db, `UPDATE role_instructions SET path = '.brigada/instructions/reviewer.md' WHERE project_id = ?`, project)
}

// TestRetroLandingTextsMigrationKeepsTheRows builds the store of a binary
// that predates 0099_retro_landing_texts — a landing — and opens it with
// this binary (design §14.4): the old landing keeps no retro texts and
// waits for no application.
func TestRetroLandingTextsMigrationKeepsTheRows(t *testing.T) {
	path, db := buildBefore(t, "retro_landing_texts", 98)
	project := insertProject(t, db)
	task := insertTask(t, db, insertPlan(t, db, project))
	exec(t, db, `INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, created_at)
		VALUES (?, ?, 'main', 'abc123', 'pushed', ?)`, task, project, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := queryString(t, s.db, "SELECT commit_sha || '|' || pushed || '|' || retro_texts || '|' || retro_pending FROM landings WHERE task_id = ?", task); got != "abc123|pushed||0" {
		t.Errorf("old landing = %q, want it untouched with no retro texts", got)
	}
	exec(t, s.db, `UPDATE landings SET retro_texts = '[]', retro_pending = 1 WHERE task_id = ?`, task)
	if _, err := s.db.Exec(`UPDATE landings SET retro_pending = 2 WHERE task_id = ?`, task); err == nil {
		t.Error("retro_pending 2 was taken, want the CHECK to refuse it")
	}
}

// TestRetroDeclineMigrationKeepsTheRows builds the store of a binary that
// predates 0104_retro_decline — a lapsed offer, a bound one with its
// applied commit, and an open one — and opens it with this binary
// (design §14.1, §11): every row keeps every column, none reads
// declined, the open offer is still the project's one open offer, and
// the decline columns take a decline and refuse what the design forbids.
func TestRetroDeclineMigrationKeepsTheRows(t *testing.T) {
	path, db := buildBefore(t, "retro_decline", 103)
	project := insertProject(t, db)
	task := insertTask(t, db, insertPlan(t, db, project))
	lapsed := insertID(t, db, `INSERT INTO retro_offers (project_id, tasks, offered_at, lapsed_at) VALUES (?, '[{"task_id":1,"flags":["needs_help"]}]', ?, ?)`, project, ts, ts)
	bound := insertID(t, db, `INSERT INTO retro_offers (project_id, tasks, offered_at, retro_task_id, applied_commit) VALUES (?, '[{"task_id":2,"flags":["fix_rounds"]}]', ?, ?, 'abc')`, project, ts, task)
	open := insertID(t, db, `INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (?, '[{"task_id":3,"flags":["land_failed"]}]', ?)`, project, ts)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	row := func(id int64) string {
		return queryString(t, s.db, `SELECT project_id || '|' || tasks || '|' || offered_at || '|' || COALESCE(retro_task_id, '') || '|' ||
			COALESCE(lapsed_at, '') || '|' || COALESCE(applied_commit, '') || '|' || COALESCE(declined_at, 'null') || '|' || COALESCE(decline_reason, 'null')
			FROM retro_offers WHERE id = ?`, id)
	}
	p := strconv.FormatInt(project, 10)
	for _, c := range []struct {
		id   int64
		want string
	}{
		{lapsed, p + `|[{"task_id":1,"flags":["needs_help"]}]|` + ts + `||` + ts + `||null|null`},
		{bound, p + `|[{"task_id":2,"flags":["fix_rounds"]}]|` + ts + `|` + strconv.FormatInt(task, 10) + `||abc|null|null`},
		{open, p + `|[{"task_id":3,"flags":["land_failed"]}]|` + ts + `||||null|null`},
	} {
		if got := row(c.id); got != c.want {
			t.Errorf("offer %d = %q, want %q", c.id, got, c.want)
		}
	}
	if got := queryInt(t, s.db, `SELECT id FROM retro_offers WHERE project_id = ? AND retro_task_id IS NULL AND lapsed_at IS NULL AND declined_at IS NULL`, project); got != int(open) {
		t.Errorf("open offer = %d, want %d", got, open)
	}
	if _, err := s.db.Exec(`INSERT INTO retro_offers (project_id, offered_at) VALUES (?, ?)`, project, ts); err == nil {
		t.Error("a second open offer was taken, want one open offer per project")
	}
	for _, bad := range []struct{ name, sql string }{
		{"declined with no reason", `UPDATE retro_offers SET declined_at = '` + ts + `' WHERE id = ?`},
		{"an empty reason", `UPDATE retro_offers SET declined_at = '` + ts + `', decline_reason = '  ' WHERE id = ?`},
		{"a reason with no decline", `UPDATE retro_offers SET decline_reason = 'no' WHERE id = ?`},
		{"declined and lapsed", `UPDATE retro_offers SET declined_at = '` + ts + `', decline_reason = 'no', lapsed_at = '` + ts + `' WHERE id = ?`},
		{"declined and bound", `UPDATE retro_offers SET declined_at = '` + ts + `', decline_reason = 'no', retro_task_id = 99 WHERE id = ?`},
		{"bound and lapsed", `UPDATE retro_offers SET retro_task_id = 99, lapsed_at = '` + ts + `' WHERE id = ?`},
	} {
		if _, err := s.db.Exec(bad.sql, open); err == nil {
			t.Errorf("%s was taken, want the CHECK to refuse it", bad.name)
		}
	}
	exec(t, s.db, `UPDATE retro_offers SET declined_at = ?, decline_reason = 'not now' WHERE id = ?`, ts, open)
	// The next offer opens once the last is declined.
	exec(t, s.db, `INSERT INTO retro_offers (project_id, offered_at) VALUES (?, ?)`, project, ts)
}

// TestTaskCommitMessageMigration pins 0116 on a store built at 0115 that
// holds a task: the task's commit_message is empty after the upgrade.
func TestTaskCommitMessageMigration(t *testing.T) {
	path, db := buildBefore(t, "task_commit_message", 115)
	project := insertProject(t, db)
	insertTask(t, db, insertPlan(t, db, project))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if n := queryInt(t, s.db, "SELECT COUNT(*) FROM tasks WHERE commit_message = ''"); n != 1 {
		t.Errorf("tasks with an empty commit_message after the upgrade = %d, want 1", n)
	}
}
