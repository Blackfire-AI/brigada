package runner

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
)

// commitFile makes one commit in dir and returns its hash.
func commitFile(t *testing.T, dir, file string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@brigada.invalid", "commit", "-qm", file)
	return strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
}

// staleWaitFixture clones a fresh remote and pushes a waiting ref one
// commit ahead of main; it returns the clone, the remote and the waiting
// commit.
func staleWaitFixture(t *testing.T) (r *jobRun, dir, remote, waiting string) {
	t.Helper()
	remote = newRemote(t)
	dir = t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, dir)
	git(t, dir, "checkout", "-q", "-b", "wait")
	waiting = commitFile(t, dir, "waiting.txt")
	git(t, dir, "push", "-q", "origin", "HEAD:"+landWaitRef("main"))
	git(t, dir, "checkout", "-q", "--detach", "main")
	r = &jobRun{cfg: &Config{Log: slog.Default()}}
	return r, dir, remote, waiting
}

// TestLandDropStaleWaitingKeepsLiveRef: a waiting ref the target can still
// fast-forward to is left on the remote.
func TestLandDropStaleWaitingKeepsLiveRef(t *testing.T) {
	r, dir, remote, waiting := staleWaitFixture(t)
	if err := r.landFetchWaiting(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropStaleWaiting(context.Background(), dir, "main"); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != waiting {
		t.Errorf("the live waiting ref = %q, want it kept at %s", got, waiting)
	}
}

// TestLandDropStaleWaitingDropsMovedPast: main moves past the waiting
// landing by another commit, so the ref no longer fast-forwards the
// target and goes.
func TestLandDropStaleWaitingDropsMovedPast(t *testing.T) {
	r, dir, remote, _ := staleWaitFixture(t)
	pushToMain(t, remote, "other.txt", "other\n")
	git(t, dir, "fetch", "-q", "origin", "+refs/heads/main:refs/heads/main")
	if err := r.landFetchWaiting(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropStaleWaiting(context.Background(), dir, "main"); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != "" {
		t.Errorf("the stale waiting ref = %q, want it dropped", got)
	}
	if r.landHasCommit(context.Background(), dir, landWaitRef("main")) {
		t.Error("the local copy of the stale ref remains")
	}
}

// TestLandDropMarkedWaitingDropsLiveRef (issue #205): the engine's
// record marks the waiting ref stale after a restart forgot its
// landings, so the ref goes even though main still fast-forwards to it,
// the drop is reported, and a retried attempt drops a ref pushed again
// since.
func TestLandDropMarkedWaitingDropsLiveRef(t *testing.T) {
	ctx := context.Background()
	r, dir, remote, _ := staleWaitFixture(t)
	r.grant = &api.JobGrant{LandTarget: "main", DropWaitingRef: true}
	if err := r.landFetchWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropMarkedWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != "" {
		t.Errorf("the marked waiting ref = %q, want it dropped", got)
	}
	if r.landHasCommit(ctx, dir, landWaitRef("main")) {
		t.Error("the local copy of the marked ref remains")
	}
	if r.staleDropped != "main" {
		t.Errorf("staleDropped = %q, want the drop of main reported", r.staleDropped)
	}

	// Between attempts a landing leased before the mark pushes the ref
	// again, its stack still on the forgotten commit: the retry drops it
	// too, before anything stacks on it.
	git(t, dir, "checkout", "-q", "--detach", "main")
	commitFile(t, dir, "unmarked.txt")
	git(t, dir, "push", "-q", "origin", "HEAD:"+landWaitRef("main"))
	if err := r.landFetchWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropMarkedWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != "" {
		t.Errorf("the waiting ref re-pushed between attempts = %q, want the retry to drop it", got)
	}
	if r.landHasCommit(ctx, dir, landWaitRef("main")) {
		t.Error("the local copy of the re-pushed ref remains after the retry")
	}
}

// TestLandDropMarkedWaitingKeepsUnmarkedRef: without the engine's mark a
// waiting ref main still fast-forwards to stays, and no drop is reported.
func TestLandDropMarkedWaitingKeepsUnmarkedRef(t *testing.T) {
	ctx := context.Background()
	r, dir, remote, waiting := staleWaitFixture(t)
	r.grant = &api.JobGrant{LandTarget: "main"}
	if err := r.landFetchWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropMarkedWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropStaleWaiting(ctx, dir, "main"); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != waiting {
		t.Errorf("the unmarked waiting ref = %q, want it kept at %s", got, waiting)
	}
	if r.staleDropped != "" {
		t.Errorf("staleDropped = %q, want no drop reported", r.staleDropped)
	}
}

// TestLandDropMarkedWaitingCommit: a restored mark is spent once its
// forgotten commit reached the target, but still drops a ref that contains
// the commit while the target lacks it.
func TestLandDropMarkedWaitingCommit(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		targetHolds bool
		want        string
	}{
		{"still needed drops", false, ""},
		{"spent on the target keeps the waiting stack", true, "waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, dir, remote, waiting := staleWaitFixture(t)
			if tc.targetHolds {
				git(t, dir, "push", "-q", "origin", waiting+":refs/heads/main")
				git(t, dir, "fetch", "-q", "origin", "+refs/heads/main:refs/heads/main")
			}
			r.grant = &api.JobGrant{LandTarget: "main", DropWaitingRef: true, DropWaitingCommit: waiting}
			if err := r.landFetchWaiting(ctx, dir); err != nil {
				t.Fatal(err)
			}
			if err := r.landDropMarkedWaiting(ctx, dir); err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "waiting" {
				want = waiting
			}
			if got := remoteRefCommit(t, remote, landWaitRef("main")); got != want {
				t.Errorf("waiting ref = %q, want %q", got, want)
			}
		})
	}
}

// TestLandDropMarkedWaitingCommitNotOnRef: a commit-aware mark does not
// drop a replacement ref that no longer contains its forgotten commit.
func TestLandDropMarkedWaitingCommitNotOnRef(t *testing.T) {
	ctx := context.Background()
	r, dir, remote, waiting := staleWaitFixture(t)
	git(t, dir, "checkout", "-q", "--detach", "main")
	replacement := commitFile(t, dir, "replacement.txt")
	git(t, dir, "push", "-q", "--force", "origin", replacement+":"+landWaitRef("main"))
	r.grant = &api.JobGrant{LandTarget: "main", DropWaitingRef: true, DropWaitingCommit: waiting}
	if err := r.landFetchWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := r.landDropMarkedWaiting(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != replacement {
		t.Errorf("waiting ref = %q, want replacement %s", got, replacement)
	}
}

// TestLandDropMarkedWaitingUnknownCommitKeepsReplacementRef: a fresh clone
// does not have the forgotten object after the ref was replaced. An unknown
// commit is not on the ref, so the landing proceeds and keeps the ref.
func TestLandDropMarkedWaitingUnknownCommitKeepsReplacementRef(t *testing.T) {
	ctx := context.Background()
	r, dir, remote, waiting := staleWaitFixture(t)
	git(t, dir, "checkout", "-q", "--detach", "main")
	replacement := commitFile(t, dir, "replacement.txt")
	git(t, dir, "push", "-q", "--force", "origin", replacement+":"+landWaitRef("main"))

	fresh := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, fresh)
	r.grant = &api.JobGrant{LandTarget: "main", DropWaitingRef: true, DropWaitingCommit: waiting}
	if err := r.landFetchWaiting(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if r.landHasCommit(ctx, fresh, waiting) {
		t.Fatal("the fresh clone unexpectedly holds the forgotten commit")
	}
	if err := r.landDropMarkedWaiting(ctx, fresh); err != nil {
		t.Fatalf("drop check with an unknown marked commit: %v", err)
	}
	if got := remoteRefCommit(t, remote, landWaitRef("main")); got != replacement {
		t.Errorf("waiting ref = %q, want replacement %s", got, replacement)
	}
}

// TestSyncAttemptReportsWaitingHead: a behind-stack report names the exact
// ref head the engine should put in its stale mark.
func TestSyncAttemptReportsWaitingHead(t *testing.T) {
	r, dir, remote, waiting := staleWaitFixture(t)
	git(t, dir, "checkout", "-q", "-b", "master", "main")
	commitFile(t, dir, "default.txt")
	git(t, dir, "push", "-q", "origin", "master")
	git(t, dir, "checkout", "-q", "--detach", "main")
	r.grant = &api.JobGrant{RepoURL: remote, LandTarget: "main", DefaultBranch: "master"}
	out, err := r.syncAttempt(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if out.outcome != syncOutcomeBehindStack || out.waitingHead != waiting {
		t.Errorf("sync outcome = %+v, want behind stack at %s", out, waiting)
	}
	if got := out.record().WaitingHead; got != waiting {
		t.Errorf("reported waiting head = %q, want %s", got, waiting)
	}
}
