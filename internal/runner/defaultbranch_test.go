package runner

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

func newRemoteOn(t *testing.T, b string) string {
	t.Helper()
	dir := t.TempDir()
	remote := filepath.Join(dir, "remote.git")
	seed := filepath.Join(dir, "seed")
	git(t, dir, "init", "--bare", "-b", b, remote)
	git(t, dir, "init", "-b", b, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "-c", "user.name=seed", "-c", "user.email=seed@brigada.invalid", "commit", "-m", "seed")
	git(t, seed, "push", "file://"+remote, b)
	return "file://" + remote
}

func landRunOn(t *testing.T, remote, tgt, def, cut, base string) (*jobRun, string) {
	t.Helper()
	m := batchMember(t, remote, 1, cut, nil, map[string]string{"a.txt": "a\n"})
	r, dir := batchRun(t, remote, engine.GateAuto, "true", m)
	r.grant.LandBatch = false
	r.grant.Branch = m.Branch
	r.grant.ApprovedHead = m.ApprovedHead
	r.grant.LandMessage = m.Message
	r.grant.LandTarget = tgt
	r.grant.DefaultBranch = def
	r.grant.BaseRef = base
	return r, dir
}

func wantMissingDefaultBranch(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error, want the missing default branch named")
	}
	msg := err.Error()
	for _, want := range []string{`"main"`, "`brigada init`"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to name %s", msg, want)
		}
	}
	for _, gitWords := range []string{"couldn't find remote ref", "no default branch to create it from"} {
		if strings.Contains(msg, gitWords) {
			t.Errorf("error = %q, still carries %q", msg, gitWords)
		}
	}
}

func wantNotMissingDefaultBranch(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error, want the unreachable remote's error")
	}
	if strings.Contains(err.Error(), "brigada init") {
		t.Fatalf("unreachable remote reported as a missing default branch: %v", err)
	}
	if !strings.Contains(err.Error(), "does not appear to be a git repository") {
		t.Fatalf("unreachable remote lost today's error: %v", err)
	}
}

func TestPrepareForemanCheckoutMissingDefaultBranch(t *testing.T) {
	remote := newRemoteOn(t, "master")
	for _, target := range []string{"", "brigada/landed"} {
		_, err := PrepareForemanCheckout(context.Background(), t.TempDir(), remote, target, "main", nil)
		wantMissingDefaultBranch(t, err)
	}

	gone := newRemoteOn(t, "master")
	path := strings.TrimPrefix(gone, "file://")
	if err := os.Rename(path, path+"-gone"); err != nil {
		t.Fatal(err)
	}
	_, err := PrepareForemanCheckout(context.Background(), t.TempDir(), gone, "", "main", nil)
	wantNotMissingDefaultBranch(t, err)
}

func TestForemanTurnMissingDefaultBranch(t *testing.T) {
	remote := newRemoteOn(t, "master")
	r, completions := sessionTurnRun(t, "")
	r.grant.Kind = string(engine.KindForeman)
	r.grant.ProjectID = 1
	r.grant.RepoURL = remote
	r.grant.BaseRef = "brigada/landed"
	r.grant.DefaultBranch = "main"
	r.runSessionTurn(context.Background(), r.foremanCaller())
	got := completions()
	if len(got) != 1 {
		t.Fatalf("completions = %+v, want one", got)
	}
	wantMissingDefaultBranch(t, &completionError{msg: got[0].Error})
	if got[0].ErrorKind != engine.ErrorKindInfra {
		t.Errorf("error kind = %q, want %q as today", got[0].ErrorKind, engine.ErrorKindInfra)
	}
}

type completionError struct{ msg string }

func (e *completionError) Error() string { return e.msg }

func TestLandAttemptMissingDefaultBranch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		tgt, base string
	}{
		{"target is the missing default", "main", "main"},
		{"base is the missing default while target exists", "master", "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := newRemoteOn(t, "master")
			r, dir := landRunOn(t, remote, tc.tgt, "main", "master", tc.base)
			_, err := r.landAttempt(ctx, dir)
			wantMissingDefaultBranch(t, err)

			gone := newRemoteOn(t, "master")
			r2, dir2 := landRunOn(t, gone, tc.tgt, "main", "master", tc.base)
			path := strings.TrimPrefix(gone, "file://")
			if err := os.Rename(path, path+"-gone"); err != nil {
				t.Fatal(err)
			}
			_, err = r2.landAttempt(ctx, dir2)
			wantNotMissingDefaultBranch(t, err)
		})
	}
}

func TestLandBatchMissingDefaultBranch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		tgt, base string
	}{
		{"target is the missing default", "main", "master"},
		{"base is the missing default while target exists", "master", "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := newRemoteOn(t, "master")
			m := batchMember(t, remote, 1, "master", nil, map[string]string{"a.txt": "a\n"})
			m.BaseRef = tc.base
			r, dir := batchRun(t, remote, engine.GateAuto, "true", m)
			r.grant.LandTarget = tc.tgt
			r.grant.DefaultBranch = "main"
			errMsg, _ := r.landBatchLoop(ctx, dir, map[int64]landMemberJSON{})
			wantMissingDefaultBranch(t, &completionError{msg: errMsg})

			gone := newRemoteOn(t, "master")
			m2 := batchMember(t, gone, 1, "master", nil, map[string]string{"a.txt": "a\n"})
			m2.BaseRef = tc.base
			r2, dir2 := batchRun(t, gone, engine.GateAuto, "true", m2)
			r2.grant.LandTarget = tc.tgt
			r2.grant.DefaultBranch = "main"
			path := strings.TrimPrefix(gone, "file://")
			if err := os.Rename(path, path+"-gone"); err != nil {
				t.Fatal(err)
			}
			errMsg, _ = r2.landBatchLoop(ctx, dir2, map[int64]landMemberJSON{})
			wantNotMissingDefaultBranch(t, &completionError{msg: errMsg})
		})
	}
}

func TestSyncAttemptMissingDefaultBranch(t *testing.T) {
	ctx := context.Background()
	remote := newRemoteOn(t, "master")
	r, _ := landRunOn(t, remote, "master", "main", "master", "master")
	grant := &api.JobGrant{JobID: 8, ProjectID: 1, RepoURL: remote, LandTarget: "master", DefaultBranch: "main"}
	r.grant = grant
	dir := syncCloneDir(r.cfg.StateDir, grant)
	if err := r.prepareLandClone(ctx, dir, remote); err != nil {
		t.Fatal(err)
	}
	_, err := r.syncAttempt(ctx, dir)
	wantMissingDefaultBranch(t, err)

	gone := newRemoteOn(t, "master")
	r2, _ := landRunOn(t, gone, "master", "main", "master", "master")
	grant2 := &api.JobGrant{JobID: 9, ProjectID: 1, RepoURL: gone, LandTarget: "master", DefaultBranch: "main"}
	r2.grant = grant2
	dir2 := syncCloneDir(r2.cfg.StateDir, grant2)
	if err := r2.prepareLandClone(ctx, dir2, gone); err != nil {
		t.Fatal(err)
	}
	path := strings.TrimPrefix(gone, "file://")
	if err := os.Rename(path, path+"-gone"); err != nil {
		t.Fatal(err)
	}
	_, err = r2.syncAttempt(ctx, dir2)
	wantNotMissingDefaultBranch(t, err)
}

// TestHealthyDefaultBranchMakesNoExtraLookup proves a repository whose
// default branch is on the remote still works and asks the remote for
// refs/heads/main no more often than before.
func TestHealthyDefaultBranchMakesNoExtraLookup(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	logPath := filepath.Join(bin, "lookups")
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"ls-remote\" ]; then\n    printf '%s\\n' \"$*\" >> " + logPath + "\n    break\n  fi\ndone\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	mainLookups := func() int {
		data, _ := os.ReadFile(logPath)
		return strings.Count(string(data), "refs/heads/main")
	}

	ctx := context.Background()
	remote := newRemoteOn(t, "main")
	before := mainLookups()
	if _, err := PrepareForemanCheckout(ctx, t.TempDir(), remote, "", "main", nil); err != nil {
		t.Fatalf("healthy checkout: %v", err)
	}
	if got := mainLookups() - before; got != 0 {
		t.Errorf("healthy checkout made %d ls-remote calls for refs/heads/main, want 0", got)
	}

	seed := t.TempDir()
	git(t, "", "clone", "-q", remote, seed)
	git(t, seed, "checkout", "-q", "-b", "master")
	git(t, seed, "push", "-q", "origin", "master")

	r, dir := landRunOn(t, remote, "main", "main", "main", "main")
	before = mainLookups()
	if _, err := r.landAttempt(ctx, dir); err != nil {
		t.Fatalf("healthy landing: %v", err)
	}
	if got := mainLookups() - before; got != 1 {
		t.Errorf("healthy landing made %d ls-remote calls for refs/heads/main, want the 1 target lookup", got)
	}

	r.grant = &api.JobGrant{JobID: 8, ProjectID: 1, RepoURL: remote, LandTarget: "master", DefaultBranch: "main"}
	sdir := syncCloneDir(r.cfg.StateDir, r.grant)
	if err := r.prepareLandClone(ctx, sdir, remote); err != nil {
		t.Fatal(err)
	}
	before = mainLookups()
	if _, err := r.syncAttempt(ctx, sdir); err != nil {
		t.Fatalf("healthy sync: %v", err)
	}
	if got := mainLookups() - before; got != 0 {
		t.Errorf("healthy sync made %d ls-remote calls for refs/heads/main, want 0", got)
	}
}

// TestRunnerWholePathOnMasterOnly: on a remote that has only master, a new
// project records master, the foreman's checkout reads it, and a task's work
// and landing pass with no land_target; no sync runs and no main appears.
func TestRunnerWholePathOnMasterOnly(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemoteOn(t, "master")
	e := newTestEnv(t, engine.Config{})
	asked := engine.LookupRemoteBranch(e.ctx, "", remote)
	if asked.Err != nil || asked.Branch != "master" {
		t.Fatalf("the remote's branch = %+v, want master", asked)
	}
	if _, err := e.eng.SetProjectForeman(engine.WithDefaultBranch(e.ctx, asked.Branch), remote, "claude", "sonnet"); err != nil {
		t.Fatal(err)
	}
	e.project = e.int64Of("SELECT id FROM projects")
	recorded := e.strOf("SELECT default_branch FROM projects WHERE id = ?", e.project)
	if recorded != "master" {
		t.Fatalf("the new project records %q, want master", recorded)
	}
	before := remoteBranchCommit(t, remote, "master")
	checkout, err := PrepareForemanCheckout(e.ctx, t.TempDir(), remote, "", recorded, nil)
	if err != nil {
		t.Fatal(err)
	}
	if checkout.Branch != "master" || checkout.Commit != before {
		t.Errorf("the foreman's checkout is %s at %s, want master at %s", checkout.Branch, checkout.Commit, before)
	}

	var task int64
	if err := e.update(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'a plan', 'active', ?, ?)`, e.project, e2eSeedTS, e2eSeedTS); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
			VALUES ((SELECT id FROM plans), 'a task', 'the task spec', 'true', 'implement', 'ready', ?, '{}', ?, ?)`, recorded, e2eSeedTS, e2eSeedTS)
		if err != nil {
			return err
		}
		task, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("write the file", "", ""))
	setTestVar(t, "BRIGADA_TEST_BRANCH", taskBranch(task, 1))
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "master"); got != commit || got == before {
		t.Errorf("master = %s, want the landing %s over %s", got, commit, before)
	}
	if out := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "for-each-ref", "refs/heads/main"); strings.TrimSpace(out) != "" {
		t.Errorf("the landing made main: %s", out)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'sync'"); n != 0 {
		t.Errorf("%d sync jobs, want none", n)
	}
}
