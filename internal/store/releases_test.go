package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// releaseInsert is a user's release request as the engine records it.
const releaseInsert = `INSERT INTO releases (project_id, requester, sha, land_target, default_branch, created_at, updated_at)
	VALUES (?, 'user', 'abc1234', 'staging', 'main', ?, ?)`

// releaseJobInsert is a job of kind release with no task.
const releaseJobInsert = `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
	VALUES (?, NULL, 'release', ?, 'fresh', '', 'queued', ?, ?)`

// assertReleases checks what 0130 leaves: the releases table with its
// defaults and its one live release per project, and a jobs table that
// admits a task-less release job of a project alone.
func assertReleases(t *testing.T, db *sql.DB, project int64) {
	t.Helper()
	first := insertID(t, db, releaseInsert, project, ts, ts)
	if got := queryInt(t, db, `SELECT COUNT(*) FROM releases WHERE id = ? AND state = 'requested' AND outcome = '' AND issues = '[]'
		AND commit_issues = '[]' AND push_unclear = 0 AND approved_gate IS NULL AND settled_at IS NULL AND ci_wait_started_at IS NULL`, first); got != 1 {
		t.Error("a new release does not hold the defaults")
	}
	if _, err := db.Exec(releaseInsert, project, ts, ts); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("second live release: err = %v; want the unique index", err)
	}
	for _, state := range []string{"ci_wait", "held", "pushing", "after_release"} {
		exec(t, db, "UPDATE releases SET state = ? WHERE id = ?", state, first)
		if _, err := db.Exec(releaseInsert, project, ts, ts); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
			t.Errorf("second release beside one in %s: err = %v; want the unique index", state, err)
		}
	}
	for name, q := range map[string]string{
		"unknown state":           "UPDATE releases SET state = 'bogus' WHERE id = ?",
		"settled with no outcome": "UPDATE releases SET state = 'settled', settled_at = '" + ts + "' WHERE id = ?",
		"settled with no time":    "UPDATE releases SET state = 'settled', outcome = 'red' WHERE id = ?",
		"role with no address":    "UPDATE releases SET requester = 'role' WHERE id = ?",
		"push_unclear of 2":       "UPDATE releases SET push_unclear = 2 WHERE id = ?",
	} {
		if _, err := db.Exec(q, first); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Errorf("%s: err = %v; want a CHECK failure", name, err)
		}
	}
	exec(t, db, "UPDATE releases SET state = 'settled', outcome = 'red', settled_at = ? WHERE id = ?", ts, first)
	second := insertID(t, db, releaseInsert, project, ts, ts)

	exec(t, db, releaseJobInsert, project, "release:1", ts, ts)
	job := queryInt(t, db, "SELECT id FROM jobs WHERE kind = 'release'")
	exec(t, db, "UPDATE releases SET candidate_job = ? WHERE id = ?", job, second)
	if _, err := db.Exec(releaseJobInsert, nil, "release:2", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("release job without a project: err = %v; want the project CHECK to stand", err)
	}
	if _, err := db.Exec(strings.Replace(releaseJobInsert, "'release'", "'work'", 1), project, "work:2", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("work job without a task: err = %v; want the pairing CHECK to stand", err)
	}
	if _, err := db.Exec(strings.Replace(releaseJobInsert, "'release'", "'bogus'", 1), project, "bogus:1", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("job of an unknown kind: err = %v; want the kind CHECK to stand", err)
	}

	// A removed role leaves its release, which keeps the address.
	role := insertID(t, db, `INSERT INTO roles (name, project_id, definition_path, performer, harness, model, session, created_at, updated_at)
		VALUES ('release-lead', ?, '/roles/a.md', 'agent', 'claude', 'sonnet', 'fresh', ?, ?)`, project, ts, ts)
	exec(t, db, "UPDATE releases SET requester = 'role', requester_role_id = ?, requester_address = 'p/release-lead' WHERE id = ?", role, second)
	exec(t, db, "DELETE FROM roles WHERE id = ?", role)
	if got := queryString(t, db, "SELECT requester || ' ' || requester_address FROM releases WHERE requester_role_id IS NULL AND id = ?", second); got != "role p/release-lead" {
		t.Errorf("the release of a removed role = %q; want its address kept", got)
	}
	if got := queryString(t, db, "PRAGMA integrity_check"); got != "ok" {
		t.Errorf("integrity_check = %s", got)
	}
}

// TestReleasesFreshStore pins 0130 on a fresh store, and that a project's
// removal takes its releases.
func TestReleasesFreshStore(t *testing.T) {
	f := newFixture(t)
	assertReleases(t, f.db, f.project)
	exec(t, f.db, "DELETE FROM projects WHERE id = ?", f.project)
	if got := queryInt(t, f.db, "SELECT COUNT(*) FROM releases"); got != 0 {
		t.Errorf("releases after the project's removal = %d, want 0", got)
	}
}

// TestReleasesMigrationKeepsTheJobs upgrades a store that stands at 0129
// and holds a job of every kind with rows that refer to them: every job
// and every reference survives, and satisfies the widened CHECKs.
func TestReleasesMigrationKeepsTheJobs(t *testing.T) {
	path, db := buildBefore(t, "releases", 129)
	project := insertProject(t, db)
	task := insertTask(t, db, insertPlan(t, db, project))
	work := insertJob(t, db, project, task, "task:1", "done")
	for _, kind := range []string{"foreman", "sweep", "sync", "land", "plan_review", "review", "role"} {
		exec(t, db, `INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (?, NULL, ?, ?, 'fresh', '', 'queued', ?, ?)`, project, kind, kind+":old", ts, ts)
	}
	exec(t, db, projectlessRoleJobInsert, "role:41", ts, ts)
	exec(t, db, "INSERT INTO artifacts (job_id, kind, path, size, sha256, created_at) VALUES (?, 'transcript', 'a', 1, 'x', ?)", work, ts)
	exec(t, db, "INSERT INTO events (kind, project_id, task_id, job_id, created_at) VALUES ('job_created', ?, ?, ?, ?)", project, task, work, ts)
	if _, err := db.Exec(releaseJobInsert, project, "release:1", ts, ts); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("release job before the migration: err = %v; want the kind CHECK", err)
	}
	const all = "SELECT id || ' ' || kind || ' ' || key || ' ' || status || ' ' || COALESCE(project_id, 0) || ' ' || COALESCE(task_id, 0) FROM jobs ORDER BY id"
	before := strings.Join(queryStrings(t, db, all), "\n")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	if got := strings.Join(queryStrings(t, s.db, all), "\n"); got != before {
		t.Errorf("jobs after the upgrade:\n%s\nwant:\n%s", got, before)
	}
	if got := queryInt(t, s.db, "SELECT (SELECT COUNT(*) FROM artifacts WHERE job_id = ?) * 10 + (SELECT COUNT(*) FROM events WHERE job_id = ?)", work, work); got != 11 {
		t.Errorf("references to the old job = %d, want its artifact and its event (11)", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM pragma_foreign_key_check"); got != 0 {
		t.Errorf("broken references after the upgrade = %d, want 0", got)
	}
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM releases"); got != 0 {
		t.Errorf("releases after the upgrade = %d, want none", got)
	}
	// An update re-checks each old row against the widened CHECKs.
	exec(t, s.db, "UPDATE jobs SET updated_at = ?", ts)
	assertReleases(t, s.db, project)
}

// TestReleasesFromSQLOnlyStore upgrades a store whose migrations ran
// without their Go schema edits: its jobs table still carries 0001's
// CHECKs, which 0130 must replace as readily as the edited forms.
func TestReleasesFromSQLOnlyStore(t *testing.T) {
	migs, err := allMigrations()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "store.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs[:129] {
		exec(t, db, m.sql)
	}
	exec(t, db, "PRAGMA user_version = 129")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	project := insertProject(t, s.db)
	exec(t, s.db, releaseJobInsert, project, "release:1", ts, ts)
	if got := queryInt(t, s.db, "SELECT COUNT(*) FROM jobs WHERE kind = 'release' AND task_id IS NULL"); got != 1 {
		t.Errorf("release jobs after the upgrade = %d, want 1", got)
	}
}
