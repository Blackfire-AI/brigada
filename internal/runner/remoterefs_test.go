package runner

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// staleRemoteRefs leaves in the mirror what a fetch with an explicit
// refspec in a worktree leaves behind, plus a symbolic origin/HEAD.
func staleRemoteRefs(t *testing.T, mirror string) {
	t.Helper()
	git(t, "", "--git-dir", mirror, "update-ref", "refs/remotes/origin/main", "refs/heads/main")
	git(t, "", "--git-dir", mirror, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
}

// wantNoRemoteRefs: the mirror holds no origin/main and no origin/HEAD,
// and origin/main does not resolve in the worktree.
func wantNoRemoteRefs(t *testing.T, mirror, worktree string) {
	t.Helper()
	if got := git(t, "", "--git-dir", mirror, "for-each-ref", "refs/remotes/"); got != "" {
		t.Errorf("the mirror still holds refs under refs/remotes/:\n%s", got)
	}
	if out, err := exec.Command("git", "--git-dir", mirror, "symbolic-ref", "-q", "refs/remotes/origin/HEAD").Output(); err == nil {
		t.Errorf("refs/remotes/origin/HEAD is still symbolic: %s", out)
	}
	if out, err := exec.Command("git", "-C", worktree, "rev-parse", "--verify", "--quiet", "origin/main").Output(); err == nil {
		t.Errorf("origin/main resolves in the worktree to %s", out)
	}
}

// TestStaleRemoteRefsReadInWorkWorktree: a refs/remotes/ ref left in the
// shared mirror must not be readable in a work job's worktree.
func TestStaleRemoteRefsReadInWorkWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	cfg := &Config{StateDir: t.TempDir()}
	mirror := makeMirror(t, cfg.StateDir, remote)
	staleRemoteRefs(t, mirror)

	ws, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 1, TaskID: 1, Attempt: 1, RepoURL: remote, BaseRef: "main"})
	if err != nil {
		t.Fatalf("prepare the workspace: %v", err)
	}
	defer ws.remove(ctx)
	wantNoRemoteRefs(t, mirror, ws.dir)
}

// TestStaleRemoteRefsReadInReviewWorktrees: the same for the review and
// the plan review worktrees.
func TestStaleRemoteRefsReadInReviewWorktrees(t *testing.T) {
	t.Parallel()
	for name, grant := range map[string]api.JobGrant{
		"review": {JobID: 2, TaskID: 1, Attempt: 1, Kind: string(engine.KindReview),
			BaseRef: "main", ReviewBranch: "brigada/task-1-a1"},
		"plan review": {JobID: 3, Attempt: 1, Kind: string(engine.KindPlanReview),
			BaseRef: "main", DefaultBranch: "main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			remote := newRemote(t)
			git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "branch", "brigada/task-1-a1", "main")
			cfg := &Config{StateDir: t.TempDir()}
			mirror := makeMirror(t, cfg.StateDir, remote)
			staleRemoteRefs(t, mirror)

			grant.RepoURL = remote
			ws, err := prepareWorkspace(ctx, cfg, &grant)
			if err != nil {
				t.Fatalf("prepare the workspace: %v", err)
			}
			defer ws.remove(ctx)
			wantNoRemoteRefs(t, mirror, ws.dir)
		})
	}
}

// TestDropRemoteRefsKeepsEverythingElse: only refs/remotes/ goes. The
// other refs, what a symbolic ref points to, and a live worktree's
// branch, index and HEAD stay.
func TestDropRemoteRefsKeepsEverythingElse(t *testing.T) {
	t.Parallel()
	for name, headTarget := range map[string]string{
		"origin/HEAD at a tracking ref": "refs/remotes/origin/main",
		"origin/HEAD at a branch":       "refs/heads/main",
		"origin/HEAD at nothing":        "refs/remotes/origin/gone",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			remote := newRemote(t)
			var logs bytes.Buffer
			cfg := &Config{StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(&logs, nil))}
			first, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 1, TaskID: 1, Attempt: 1, RepoURL: remote, BaseRef: "main"})
			if err != nil {
				t.Fatalf("prepare the first workspace: %v", err)
			}
			defer first.remove(ctx)
			if strings.Contains(logs.String(), "refs/remotes") {
				t.Errorf("a mirror with nothing under refs/remotes/ logged:\n%s", logs.String())
			}
			mirror := first.mirror
			if err := os.WriteFile(filepath.Join(first.dir, "staged.txt"), []byte("staged\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(t, first.dir, "add", "staged.txt")
			git(t, "", "--git-dir", mirror, "update-ref", "refs/brigada/land/main", "refs/heads/main")
			git(t, "", "--git-dir", mirror, "update-ref", "refs/tags/v1", "refs/heads/main")
			state := func() string {
				return git(t, "", "--git-dir", mirror, "for-each-ref", "refs/heads/", "refs/brigada/", "refs/tags/") +
					git(t, first.dir, "symbolic-ref", "HEAD") +
					git(t, first.dir, "rev-parse", "HEAD") +
					git(t, first.dir, "ls-files", "--stage")
			}
			before := state()
			git(t, "", "--git-dir", mirror, "update-ref", "refs/remotes/upstream/main", "refs/heads/main")
			git(t, "", "--git-dir", mirror, "symbolic-ref", "refs/remotes/origin/HEAD", headTarget)
			if headTarget == "refs/remotes/origin/main" {
				git(t, "", "--git-dir", mirror, "update-ref", headTarget, "refs/heads/main")
			}

			// A plan review adds no branch, so the refs compare whole.
			second, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 2, Attempt: 1, Kind: string(engine.KindPlanReview),
				RepoURL: remote, BaseRef: "main", DefaultBranch: "main"})
			if err != nil {
				t.Fatalf("prepare the second workspace: %v", err)
			}
			defer second.remove(ctx)
			wantNoRemoteRefs(t, mirror, second.dir)
			if after := state(); after != before {
				t.Errorf("state changed:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// TestFetchHeadOutlivesNextJob: the commit a worktree fetched stays
// named by its FETCH_HEAD after another job's workspace is prepared.
func TestFetchHeadOutlivesNextJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	cfg := &Config{StateDir: t.TempDir()}
	first, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 1, TaskID: 1, Attempt: 1, RepoURL: remote, BaseRef: "main"})
	if err != nil {
		t.Fatalf("prepare the first workspace: %v", err)
	}
	defer first.remove(ctx)
	dir := t.TempDir()
	git(t, dir, "clone", "--quiet", remote, "c")
	c := filepath.Join(dir, "c")
	git(t, c, "-c", "user.name=t", "-c", "user.email=t@brigada.invalid", "commit", "--allow-empty", "-m", "newer")
	git(t, c, "push", "--quiet", remote, "HEAD:main")
	want := git(t, c, "rev-parse", "HEAD")
	git(t, first.dir, "fetch", "--quiet", "origin", "main")

	second, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 2, TaskID: 2, Attempt: 1, RepoURL: remote, BaseRef: "main"})
	if err != nil {
		t.Fatalf("prepare the second workspace: %v", err)
	}
	defer second.remove(ctx)
	if got := git(t, first.dir, "rev-parse", "FETCH_HEAD"); got != want {
		t.Errorf("FETCH_HEAD = %s, want %s", got, want)
	}
}

// TestDropRemoteRefsFailureOnlyWarns: a ref that cannot be deleted
// leaves a warning and does not fail the job.
func TestDropRemoteRefsFailureOnlyWarns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	var logs bytes.Buffer
	cfg := &Config{StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(&logs, nil))}
	mirror := makeMirror(t, cfg.StateDir, remote)
	staleRemoteRefs(t, mirror)
	lock := filepath.Join(mirror, "refs", "remotes", "origin", "main.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 7, TaskID: 1, Attempt: 1, RepoURL: remote, BaseRef: "main"})
	if err != nil {
		t.Fatalf("prepare the workspace: %v", err)
	}
	defer ws.remove(ctx)
	for _, want := range []string{"level=WARN", "job_id=7", "ref=refs/remotes/origin/main"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, logs.String())
		}
	}
}
