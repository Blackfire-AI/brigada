package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// insertRole inserts one agent-performed role; project 0 binds it to no
// project.
func insertRole(db *sql.DB, name string, project int64) (sql.Result, error) {
	var p any
	if project != 0 {
		p = project
	}
	return db.Exec(`INSERT INTO roles (name, project_id, definition_path, performer, harness, model, session, created_at, updated_at)
		VALUES (?, ?, '/roles/a.md', 'agent', 'claude', 'sonnet', 'fresh', ?, ?)`, name, p, ts, ts)
}

// roleJobInsert is a role's turn: a job of kind role with no task.
const roleJobInsert = `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
	VALUES (?, NULL, 'role', ?, 'session', '', 'queued', ?, ?)`

// TestRolesMigrationFreshStore pins 0105 on a fresh store: the jobs
// CHECKs admit a task-less role job and keep every older rule, and the
// roles and role_inbox tables hold their rows under their own CHECKs.
func TestRolesMigrationFreshStore(t *testing.T) {
	f := newFixture(t)
	exec(t, f.db, roleJobInsert, f.project, "role:1", ts, ts)
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM jobs WHERE kind = 'role' AND task_id IS NULL"); got != 1 {
		t.Errorf("task-less role jobs = %d, want 1", got)
	}
	if _, err := f.db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, NULL, 'work', 'work-without-task', 'fresh', '', 'queued', ?, ?)`, f.project, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("work job without a task: err = %v; want the pairing CHECK to stand", err)
	}
	if _, err := f.db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, NULL, 'bogus', 'bogus:1', 'fresh', '', 'queued', ?, ?)`, f.project, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("job of an unknown kind: err = %v; want the kind CHECK to stand", err)
	}

	res, err := insertRole(f.db, "engineering", f.project)
	if err != nil {
		t.Fatalf("insert a role: %v", err)
	}
	role, _ := res.LastInsertId()
	if got := queryString(t, f.db, "SELECT abilities FROM roles WHERE id = ?", role); got != "[]" {
		t.Errorf("abilities default = %q, want []", got)
	}
	if got := queryInt(t, f.db, "SELECT session_gen FROM roles WHERE id = ?", role); got != 0 {
		t.Errorf("session_gen default = %d, want 0", got)
	}
	exec(t, f.db, `UPDATE roles SET wakes = '{"schedule":"daily"}', budgets = '{"wakes_per_day":3}', record_repo = 'https://example.invalid/record.git',
		record_dir = 'app/engineering', communication = '{"adapter":"builtin"}' WHERE id = ?`, role)
	if got := queryString(t, f.db, "SELECT wakes || budgets || record_repo || record_dir || communication FROM roles WHERE id = ?", role); got !=
		`{"schedule":"daily"}{"wakes_per_day":3}https://example.invalid/record.gitapp/engineering{"adapter":"builtin"}` {
		t.Errorf("stored settings = %q; want them as given", got)
	}
	if _, err := f.db.Exec(`INSERT INTO roles (name, definition_path, performer, session, created_at, updated_at)
		VALUES ('x', '/roles/x.md', 'robot', 'fresh', ?, ?)`, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("role with an unknown performer: err = %v; want the performer CHECK", err)
	}
	if _, err := f.db.Exec(`INSERT INTO roles (name, definition_path, performer, person_label, session, created_at, updated_at)
		VALUES ('x', '/roles/x.md', 'person', 'owner', 'sometimes', ?, ?)`, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("role with an unknown session: err = %v; want the session CHECK", err)
	}

	// The inbox follows its role: removing the role removes its rows.
	event := insertID(t, f.db, "INSERT INTO events (kind, project_id, created_at) VALUES ('role_added', ?, ?)", f.project, ts)
	exec(t, f.db, "INSERT INTO role_inbox (event_id, role_id, state) VALUES (?, ?, 'pending')", event, role)
	if got := queryInt(t, f.db, "SELECT attempts FROM role_inbox WHERE role_id = ? AND state = 'pending'", role); got != 0 {
		t.Errorf("role_inbox attempts default = %d, want 0", got)
	}
	if _, err := f.db.Exec("INSERT INTO role_inbox (event_id, role_id, state) VALUES (?, ?, 'pending')", event, role); err == nil {
		t.Error("a second inbox row for one event was accepted; want the primary key to refuse it")
	}
	if _, err := f.db.Exec("INSERT INTO role_inbox (event_id, role_id, state) VALUES (?, 9999, 'pending')", event+1000); err == nil {
		t.Error("an inbox row of no role and no event was accepted; want the foreign keys to refuse it")
	}
	exec(t, f.db, "DELETE FROM roles WHERE id = ?", role)
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM role_inbox"); got != 0 {
		t.Errorf("role_inbox rows after the role's removal = %d, want 0", got)
	}
	if got := queryStrings(t, f.db, "SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name IN ('roles', 'role_inbox') AND name NOT LIKE 'sqlite_%' ORDER BY name"); strings.Join(got, ",") != "role_inbox_pending,roles_forge_user,roles_matrix_account,roles_project_name,roles_projectless_name" {
		t.Errorf("indexes = %v", got)
	}
}

// TestRolesNameUniqueness pins the two partial unique indexes: a name is
// unique within its project and unique among the roles bound to no
// project, and the same name may stand in each of those places.
func TestRolesNameUniqueness(t *testing.T) {
	f := newFixture(t)
	other := insertID(t, f.db, `INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES ('https://example.invalid/other.git', 'main', '{}', '', '', ?, ?)`, ts, ts)
	for _, project := range []int64{f.project, other, 0} {
		if _, err := insertRole(f.db, "product", project); err != nil {
			t.Fatalf("role product in project %d: %v", project, err)
		}
	}
	for _, project := range []int64{f.project, other, 0} {
		if _, err := insertRole(f.db, "product", project); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
			t.Errorf("a second role product in project %d: err = %v; want the UNIQUE index", project, err)
		}
		if _, err := insertRole(f.db, "engineering", project); err != nil {
			t.Errorf("another name in project %d: %v", project, err)
		}
	}
	// A project's roles go with it; the roles bound to none stay.
	exec(t, f.db, "DELETE FROM projects WHERE id = ?", other)
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM roles WHERE project_id = ?", other); got != 0 {
		t.Errorf("roles of a removed project = %d, want 0", got)
	}
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM roles WHERE project_id IS NULL"); got != 2 {
		t.Errorf("roles bound to no project = %d, want 2", got)
	}
}

// buildPreRoles builds a store file at the version just before 0105,
// each migration run with its Go schema edit when withEdits is set and
// by its SQL alone otherwise, and returns the open raw database.
func buildPreRoles(t *testing.T, withEdits bool) (string, *sql.DB) {
	t.Helper()
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	before := 0
	for _, m := range migs {
		if m.name == "roles" {
			before = m.version - 1
			break
		}
	}
	if before == 0 {
		t.Fatal("roles migration not found")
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
		if edit := schemaEdits[m.version]; edit != nil && withEdits {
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

// TestRolesMigrationFromStoreBefore upgrades a store that stands at the
// migration before 0105 and already holds jobs of the older task-less
// kinds: every row survives, the CHECKs are widened for the role kind
// and still refuse what they refused, and the new tables are there.
func TestRolesMigrationFromStoreBefore(t *testing.T) {
	path, db := buildPreRoles(t, true)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	task := insertTask(t, db, plan)
	insertJob(t, db, project, task, "task:1", "done")
	for _, kind := range []string{"foreman", "sweep", "sync", "land", "plan_review", "review"} {
		exec(t, db, `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (?, NULL, ?, ?, 'fresh', '', 'queued', ?, ?)`, project, kind, kind+":old", ts, ts)
	}
	exec(t, db, `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, ?, 'land', 'land:task', 'fresh', '', 'queued', ?, ?)`, project, task, ts, ts)
	if _, err := db.Exec(roleJobInsert, project, "role:1", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("role job before the migration: err = %v; want the old kind CHECK", err)
	}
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
	if got := queryStrings(t, s.db, "SELECT kind FROM jobs ORDER BY id"); strings.Join(got, ",") != "work,foreman,sweep,sync,land,plan_review,review,land" {
		t.Errorf("jobs after the upgrade = %v; want every old row kept", got)
	}
	// The old rows still satisfy the widened CHECKs: an update re-checks
	// each row against them.
	exec(t, s.db, "UPDATE jobs SET updated_at = ?", ts)
	exec(t, s.db, roleJobInsert, project, "role:1", ts, ts)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM jobs WHERE kind = 'role' AND task_id IS NULL"); got != 1 {
		t.Errorf("task-less role jobs after the upgrade = %d, want 1", got)
	}
	if _, err := s.db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, NULL, 'fix', 'fix-without-task', 'fresh', '', 'queued', ?, ?)`, project, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("fix job without a task after the upgrade: err = %v; want the pairing CHECK to stand", err)
	}
	if _, err := s.db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, ?, 'foreman', 'foreman-with-task', 'session', '', 'queued', ?, ?)`, project, task, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("foreman job with a task after the upgrade: err = %v; want the pairing CHECK to stand", err)
	}
	jobsSQL := queryString(t, s.db, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'jobs'")
	for _, want := range []string{jobsKindCheckRelease, jobsPairingCheckRelease} {
		if !strings.Contains(jobsSQL, want) {
			t.Errorf("jobs table after the upgrade lacks %q", want)
		}
	}
	if _, err := insertRole(s.db, "engineering", project); err != nil {
		t.Errorf("insert a role after the upgrade: %v", err)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM role_inbox"); got != 0 {
		t.Errorf("role_inbox rows after the upgrade = %d, want 0: there is nothing to backfill", got)
	}
}

// TestRolesMigrationFromSQLOnlyStore upgrades a store whose earlier
// migrations ran without their Go schema edits. Its jobs table still
// carries 0001's CHECKs, which 0105 must replace as readily as the
// fully edited forms.
func TestRolesMigrationFromSQLOnlyStore(t *testing.T) {
	path, db := buildPreRoles(t, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	project := insertProject(t, s.db)
	exec(t, s.db, roleJobInsert, project, "role:legacy", ts, ts)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM jobs WHERE kind = 'role' AND task_id IS NULL"); got != 1 {
		t.Errorf("task-less role jobs after the legacy upgrade = %d, want 1", got)
	}
	if _, err := insertRole(s.db, "engineering", 0); err != nil {
		t.Errorf("insert a role after the legacy upgrade: %v", err)
	}
}
