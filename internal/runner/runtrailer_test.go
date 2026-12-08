package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
)

// runGrant is a work job's grant on task 30's first run.
func runGrant(jobID, attempt int64) *api.JobGrant {
	return &api.JobGrant{
		JobID: jobID, TaskID: 30, Kind: "work", Attempt: attempt, SessionGen: 0,
		RepoURL: "", BaseRef: "main", Branch: "brigada/task-30",
	}
}

// prepareRun prepares the workspace for grant on remote, removed at the
// test's end.
func prepareRun(t *testing.T, cfg *Config, remote string, grant *api.JobGrant) *workspace {
	t.Helper()
	grant.RepoURL = remote
	ws, err := prepareWorkspace(context.Background(), cfg, grant)
	if err != nil {
		t.Fatalf("prepare the workspace of job %d: %v", grant.JobID, err)
	}
	t.Cleanup(func() { ws.remove(context.Background()) })
	return ws
}

// pushOther pushes a commit with msg onto branch from a clone of
// another writer, creating the branch from main when the remote lacks
// it, and returns the head it pushed.
func pushOther(t *testing.T, remote, branch, msg string) string {
	t.Helper()
	other := t.TempDir()
	git(t, "", "clone", "-q", remote, other)
	if strings.TrimSpace(git(t, other, "ls-remote", "origin", "refs/heads/"+branch)) != "" {
		git(t, other, "checkout", "-q", branch)
	} else {
		git(t, other, "checkout", "-q", "-b", branch, "origin/main")
	}
	git(t, other, "-c", "user.name=o", "-c", "user.email=o@brigada.invalid", "commit", "--allow-empty", "-m", msg)
	git(t, other, "push", "-q", "origin", branch)
	return remoteHead(t, remote, branch)
}

// TestReLeasedWorkJobPublishesOverItsOwnPushedBranch is issue #307's
// acceptance test: a work job that lost its lease after its first
// attempt pushed is re-leased, starts from the head its own attempt
// pushed — its tip carries the task run's Brigada-Run trailer — leases
// on it, and publishes, a rewrite of the branch included.
func TestReLeasedWorkJobPublishesOverItsOwnPushedBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	cfg := &Config{StateDir: t.TempDir()}
	first := prepareRun(t, cfg, remote, runGrant(301, 1))
	git(t, first.dir, "commit", "--allow-empty", "-m", "first attempt")
	if err := first.ensurePushed(ctx); err != nil {
		t.Fatalf("the first attempt's push: %v", err)
	}
	pushed := remoteHead(t, remote, "brigada/task-30")
	if out := git(t, first.dir, "log", "-1", "--format=%B", pushed); !strings.Contains(out, "Brigada-Run: 30/0/301/1") {
		t.Fatalf("the pushed tip = %q, want the Brigada-Run trailer", out)
	}
	first.remove(ctx) // the lease is lost

	grant := runGrant(301, 2)
	again := prepareRun(t, cfg, remote, grant)
	if again.base != pushed || again.leaseSHA != pushed {
		t.Fatalf("re-leased worktree starts at %s with lease %q, want its own pushed head %s", again.base, again.leaseSHA, pushed)
	}
	// The worker is told the branch it carries on, at the head it starts
	// from, as a seeded attempt is.
	if want := `built on "brigada/task-30" at commit ` + pushed; !strings.Contains(grant.Prompt, want) {
		t.Errorf("the base note = %q, want %q", grant.Prompt, want)
	}
	// Before it adds anything, the attempt holds the run's earlier work:
	// a stop now still reports the branch (§5.6).
	if !again.holdsWork(ctx) {
		t.Error("a worktree started at its run's own pushed head holds no work; want the earlier attempt's work held")
	}
	// The worker rebuilds the branch from the base: no fast-forward of
	// the pushed head, published under the lease on it.
	git(t, again.dir, "reset", "-q", "--hard", "main")
	git(t, again.dir, "commit", "--allow-empty", "-m", "second attempt")
	if err := again.ensurePushed(ctx); err != nil {
		t.Fatalf("the re-leased attempt's push: %v", err)
	}
	if got, want := remoteHead(t, remote, "brigada/task-30"), strings.TrimSpace(git(t, again.dir, "rev-parse", "HEAD")); got != want {
		t.Errorf("remote branch = %s, want the re-leased attempt's head %s", got, want)
	}
}

// TestPublishRetryOfTheSameRunPublishes: the publish retry of a task
// run — a new job of the same task and run — recognises a head the run
// pushed, whether the head was there when its worktree was built (it
// starts there) or landed after (ensurePushed leases on it).
func TestPublishRetryOfTheSameRunPublishes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	cfg := &Config{StateDir: t.TempDir()}

	// The retry is prepared before the earlier job's late push lands: its
	// lease is empty, and the own head it finds at push time is accepted.
	earlier := prepareRun(t, cfg, remote, runGrant(311, 1))
	retry := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, runGrant(312, 1))
	if retry.leaseSHA != "" {
		t.Fatalf("retry lease = %q, want the empty lease of a branch the remote lacks", retry.leaseSHA)
	}
	git(t, earlier.dir, "commit", "--allow-empty", "-m", "earlier job")
	if err := earlier.ensurePushed(ctx); err != nil {
		t.Fatalf("the earlier job's push: %v", err)
	}
	git(t, retry.dir, "commit", "--allow-empty", "-m", "retry")
	if err := retry.ensurePushed(ctx); err != nil {
		t.Fatalf("the publish retry's push over its own run's head: %v", err)
	}
	if got, want := remoteHead(t, remote, "brigada/task-30"), strings.TrimSpace(git(t, retry.dir, "rev-parse", "HEAD")); got != want {
		t.Errorf("remote branch = %s, want the retry's head %s", got, want)
	}

	// A retry prepared after the run's head was pushed starts from it.
	pushed := remoteHead(t, remote, "brigada/task-30")
	next := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, runGrant(313, 1))
	if next.base != pushed || next.leaseSHA != pushed {
		t.Fatalf("retry starts at %s with lease %q, want the run's pushed head %s", next.base, next.leaseSHA, pushed)
	}
	if err := next.ensurePushed(ctx); err != nil {
		t.Errorf("the retry's push from its run's head: %v", err)
	}
}

// TestBranchMovedByAnotherWriterIsStillRefused: a tip without the
// Brigada-Run trailer, or with one naming another task run, is no head
// of the job's own: a work job built while it sits there starts from
// the base under the empty lease, one built before it landed keeps its
// own lease, and both pushes are refused, the remote keeping the tip.
func TestBranchMovedByAnotherWriterIsStillRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct{ name, msg string }{
		{"no trailer", "someone else"},
		{"another run", "an earlier run\n\nBrigada-Run: 30/1/1/1"},
		{"another task", "another task\n\nBrigada-Run: 31/0/1/1"},
	} {
		t.Run(tc.name+" before the job", func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t)
			theirs := pushOther(t, remote, "brigada/task-30", tc.msg)
			ws := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, runGrant(321, 2))
			if ws.leaseSHA != "" {
				t.Fatalf("lease = %q, want the empty lease: the tip is not the run's own", ws.leaseSHA)
			}
			git(t, ws.dir, "commit", "--allow-empty", "-m", "mine")
			if err := ws.ensurePushed(ctx); err == nil || !isLeaseRefused(err) {
				t.Errorf("push over another writer's tip = %v, want a lease refusal", err)
			}
			if got := remoteHead(t, remote, "brigada/task-30"); got != theirs {
				t.Errorf("remote branch = %s, want the other writer's %s kept", got, theirs)
			}
		})
		t.Run(tc.name+" after the job", func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t)
			ws := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, runGrant(322, 1))
			theirs := pushOther(t, remote, "brigada/task-30", tc.msg)
			git(t, ws.dir, "commit", "--allow-empty", "-m", "mine")
			if err := ws.ensurePushed(ctx); err == nil || !isLeaseRefused(err) {
				t.Errorf("push over another writer's tip = %v, want a lease refusal", err)
			}
			if got := remoteHead(t, remote, "brigada/task-30"); got != theirs {
				t.Errorf("remote branch = %s, want the other writer's %s kept", got, theirs)
			}
		})
	}
}

// TestStaleAttemptCannotReplaceANewerAttemptsHead: an attempt that
// outlived its lost lease, or the job a publish retry replaced, is no
// owner of the head a later lease or job of the same run published: its
// late push is refused, and the remote keeps the newer head.
func TestStaleAttemptCannotReplaceANewerAttemptsHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		stale, newer *api.JobGrant
	}{
		{"re-leased attempt", runGrant(331, 1), runGrant(331, 2)},
		{"publish retry", runGrant(332, 1), runGrant(333, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t)
			stale := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, tc.stale)
			newer := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, tc.newer)
			git(t, newer.dir, "commit", "--allow-empty", "-m", "newer")
			if err := newer.ensurePushed(ctx); err != nil {
				t.Fatalf("the newer attempt's push: %v", err)
			}
			theirs := remoteHead(t, remote, "brigada/task-30")
			git(t, stale.dir, "commit", "--allow-empty", "-m", "stale")
			if err := stale.ensurePushed(ctx); err == nil || !isLeaseRefused(err) {
				t.Errorf("the stale attempt's push over the newer head = %v, want a lease refusal", err)
			}
			if got := remoteHead(t, remote, "brigada/task-30"); got != theirs {
				t.Errorf("remote branch = %s, want the newer attempt's %s kept", got, theirs)
			}
			// Nor does a stale lease prepared after the newer head landed
			// start from it.
			late := prepareRun(t, &Config{StateDir: t.TempDir()}, remote, tc.stale)
			if late.ownStart || late.leaseSHA != "" {
				t.Errorf("a stale lease starts at the newer head (own %v, lease %q); want the base and the empty lease", late.ownStart, late.leaseSHA)
			}
		})
	}
}

// TestRunStampParse: a Brigada-Run value is four numbers; anything else
// is no stamp.
func TestRunStampParse(t *testing.T) {
	t.Parallel()
	if s, ok := parseRunStamp(" 30/0/301/2 "); !ok || s != (runStamp{30, 0, 301, 2}) || s.String() != "30/0/301/2" {
		t.Errorf("parse = %+v, %v; want 30/0/301/2", s, ok)
	}
	for _, v := range []string{"", "30/0", "30/0/301", "30/0/x/1", "30/0/301/2/9"} {
		if _, ok := parseRunStamp(v); ok {
			t.Errorf("parse %q succeeded; want no stamp", v)
		}
	}
}
