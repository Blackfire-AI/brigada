package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// projectlessRoleJobInsert is a turn of a role bound to no project: a
// job of kind role with no project and no task.
const projectlessRoleJobInsert = `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
	VALUES (NULL, NULL, 'role', ?, 'session', '', 'queued', ?, ?)`

// assertProjectlessRoleJobs checks the jobs table 0106 leaves: a role
// job may go without a project, and no other kind may.
func assertProjectlessRoleJobs(t *testing.T, db *sql.DB, project, task int64) {
	t.Helper()
	exec(t, db, projectlessRoleJobInsert, "role:41", ts, ts)
	if got := queryInt(t, db, "SELECT COUNT(*) FROM jobs WHERE kind = 'role' AND project_id IS NULL AND task_id IS NULL"); got != 1 {
		t.Errorf("project-less role jobs = %d, want 1", got)
	}
	// A role job of a project stays as it was.
	exec(t, db, roleJobInsert, project, "role:42", ts, ts)
	for _, kind := range []string{"foreman", "sweep", "sync", "land", "plan_review", "review"} {
		if _, err := db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (NULL, NULL, ?, ?, 'fresh', '', 'queued', ?, ?)`, kind, kind+":no-project", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("%s job without a project: err = %v; want the project CHECK", kind, err)
		}
	}
	for _, kind := range []string{"work", "fix"} {
		if _, err := db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (NULL, ?, ?, ?, 'fresh', '', 'queued', ?, ?)`, task, kind, kind+":no-project", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("%s job without a project: err = %v; want the project CHECK", kind, err)
		}
	}
	// The older rules stand: the pairing, the kind, the foreign key.
	if _, err := db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, NULL, 'work', 'work-without-task', 'fresh', '', 'queued', ?, ?)`, project, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("work job without a task: err = %v; want the pairing CHECK to stand", err)
	}
	if _, err := db.Exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (?, NULL, 'bogus', 'bogus:1', 'fresh', '', 'queued', ?, ?)`, project, ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("job of an unknown kind: err = %v; want the kind CHECK to stand", err)
	}
	if _, err := db.Exec(roleJobInsert, 999999, "role:43", ts, ts); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Errorf("role job of an unknown project: err = %v; want the foreign key to stand", err)
	}
	if _, err := db.Exec("UPDATE jobs SET project_id = NULL WHERE kind = 'work'"); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("taking the project off a work job: err = %v; want the project CHECK", err)
	}
	jobsSQL := queryString(t, db, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'jobs'")
	for _, want := range []string{jobsKindCheckRelease, jobsPairingCheckRelease, jobsProjectCheck, jobsProjectColumnNullable} {
		if !strings.Contains(jobsSQL, want) {
			t.Errorf("jobs table lacks %q", want)
		}
	}
	if strings.Contains(jobsSQL, jobsProjectColumn) {
		t.Error("jobs.project_id is still NOT NULL in the stored definition")
	}
	if got := queryInt(t, db, "SELECT \"notnull\" FROM pragma_table_info('jobs') WHERE name = 'project_id'"); got != 0 {
		t.Errorf("jobs.project_id notnull = %d, want 0", got)
	}
	// A project's removal still takes its jobs, and leaves the
	// project-less one.
	exec(t, db, "DELETE FROM projects WHERE id = ?", project)
	if got := queryInt(t, db, "SELECT COUNT(*) FROM jobs"); got != 1 {
		t.Errorf("jobs after the project's removal = %d, want the project-less role job alone", got)
	}
	if got := queryString(t, db, "PRAGMA integrity_check"); got != "ok" {
		t.Errorf("integrity_check = %s", got)
	}
}

// TestRoleJobsNoProjectFreshStore pins 0106 on a fresh store.
func TestRoleJobsNoProjectFreshStore(t *testing.T) {
	f := newFixture(t)
	assertProjectlessRoleJobs(t, f.db, f.project, f.task)
}

// buildBeforeRoleJobsNoProject builds a store file at the version just
// before 0106, each migration run with its Go schema edit when
// withEdits is set and by its SQL alone otherwise.
func buildBeforeRoleJobsNoProject(t *testing.T, withEdits bool) (string, *sql.DB) {
	t.Helper()
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	before := 0
	for _, m := range migs {
		if m.name == "role_jobs_no_project" {
			before = m.version - 1
			break
		}
	}
	if before == 0 {
		t.Fatal("role_jobs_no_project migration not found")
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

// TestRoleJobsNoProjectFromStoreBefore upgrades a store that stands at
// 0105 and already holds jobs of every kind, a project's role job among
// them: every row survives and still satisfies the table's CHECKs, and
// the upgraded table takes a project-less role job and no other.
func TestRoleJobsNoProjectFromStoreBefore(t *testing.T) {
	path, db := buildBeforeRoleJobsNoProject(t, true)
	project := insertProject(t, db)
	plan := insertPlan(t, db, project)
	task := insertTask(t, db, plan)
	insertJob(t, db, project, task, "task:1", "done")
	for _, kind := range []string{"foreman", "sweep", "sync", "land", "plan_review", "review", "role"} {
		exec(t, db, `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (?, NULL, ?, ?, 'fresh', '', 'queued', ?, ?)`, project, kind, kind+":old", ts, ts)
	}
	if _, err := db.Exec(projectlessRoleJobInsert, "role:41", ts, ts); err == nil || !strings.Contains(err.Error(), "NOT NULL") {
		t.Fatalf("project-less role job before the migration: err = %v; want NOT NULL", err)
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
	if got := queryStrings(t, s.db, "SELECT kind FROM jobs ORDER BY id"); strings.Join(got, ",") != "work,foreman,sweep,sync,land,plan_review,review,role" {
		t.Errorf("jobs after the upgrade = %v; want every old row kept", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM jobs WHERE project_id = ?", project); got != 8 {
		t.Errorf("jobs of the project after the upgrade = %d, want 8", got)
	}
	// The old rows satisfy the new CHECK: an update re-checks each.
	exec(t, s.db, "UPDATE jobs SET updated_at = ?", ts)
	assertProjectlessRoleJobs(t, s.db, project, task)
}

// TestRoleJobsNoProjectFromSQLOnlyStore upgrades a store whose earlier
// migrations ran without their Go schema edits. Its jobs table still
// carries 0001's CHECKs, which 0106 must replace as readily as the
// fully edited forms.
func TestRoleJobsNoProjectFromSQLOnlyStore(t *testing.T) {
	path, db := buildBeforeRoleJobsNoProject(t, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	project := insertProject(t, s.db)
	plan := insertPlan(t, s.db, project)
	task := insertTask(t, s.db, plan)
	insertJob(t, s.db, project, task, "task:1", "done")
	assertProjectlessRoleJobs(t, s.db, project, task)
}
