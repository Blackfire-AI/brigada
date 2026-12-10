package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// makeMirror makes the runner's mirror of remote under stateDir, as a
// work job would.
func makeMirror(t *testing.T, stateDir, remote string) string {
	t.Helper()
	mirror := mirrorPath(stateDir, remote)
	if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, "", "clone", "--quiet", "--mirror", remote, mirror)
	return mirror
}

// sharesAnObject reports whether some file under the clone's objects/
// is the same file (or has more than one link) as the mirror's.
func sharesAnObject(t *testing.T, clone, mirror string) bool {
	t.Helper()
	shared := false
	_ = filepath.Walk(filepath.Join(clone, ".git", "objects"), func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(filepath.Join(clone, ".git"), p)
		if mi, err := os.Stat(filepath.Join(mirror, rel)); err == nil && os.SameFile(fi, mi) {
			shared = true
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			shared = true
		}
		return nil
	})
	return shared
}

// TestLandCloneCutFromMirror: with the runner's mirror present the
// landing clone hardlinks its objects, has no alternates, keeps origin
// at the real remote with no pushurl, and the land still lands.
func TestLandCloneCutFromMirror(t *testing.T) {
	remote := newRemote(t)
	m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	state := t.TempDir()
	mirror := makeMirror(t, state, remote)
	mirrorRefs := git(t, "", "--git-dir", mirror, "for-each-ref")

	r, _ := cloneRun(t, state, remote, "", "", false, m)
	dir := landCloneDir(state, r.grant)
	if err := r.prepareLandClone(context.Background(), dir, remote); err != nil {
		t.Fatal(err)
	}
	if !sharesAnObject(t, dir, mirror) {
		t.Errorf("no object file of the landing clone is shared with the mirror")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Errorf("the clone has alternates (stat: %v)", err)
	}
	if got := strings.TrimSpace(git(t, dir, "config", "--get", "remote.origin.url")); got != remote {
		t.Errorf("origin url = %q, want the real remote %q", got, remote)
	}
	if out, err := r.landGit(context.Background(), dir, "config", "--get-all", "remote.origin.pushurl"); err == nil {
		t.Errorf("origin has a pushurl: %q", out)
	}
	if got := strings.TrimSpace(git(t, dir, "for-each-ref")); got != "" {
		t.Errorf("the clone kept refs from the mirror:\n%s", got)
	}
	landClones.hold(dir)
	runCloneJob(context.Background(), r)
	if got := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "show", "main:a.txt"); got != "a\n" {
		t.Errorf("main's a.txt = %q, want the landed a", got)
	}
	_, _ = landClones.release(dir)
	if got := git(t, "", "--git-dir", mirror, "for-each-ref"); got != mirrorRefs {
		t.Errorf("the land moved the mirror's refs:\n%s\nwas\n%s", got, mirrorRefs)
	}
}

// TestLandCloneWithoutMirrorClonesInFull: no mirror, the full clone
// from the remote still lands, and no mirror appears.
func TestLandCloneWithoutMirrorClonesInFull(t *testing.T) {
	remote := newRemote(t)
	m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	state := t.TempDir()
	r, rec := cloneRun(t, state, remote, engine.GateAuto, "", false, m)
	runCloneJob(context.Background(), r)
	wantReported(t, rec, `\"pushed\":\"pushed\"`)
	if got := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "show", "main:a.txt"); got != "a\n" {
		t.Errorf("main's a.txt = %q, want the landed a", got)
	}
	if _, err := os.Stat(mirrorPath(state, remote)); !os.IsNotExist(err) {
		t.Errorf("the landing created a mirror (stat: %v)", err)
	}
}

// TestLandWithLaggingMirrorAndStaleRefs: the mirror lags the remote's
// main and holds stale same-named refs; the land uses the remote's.
func TestLandWithLaggingMirrorAndStaleRefs(t *testing.T) {
	remote := newRemote(t)
	bare := strings.TrimPrefix(remote, "file://")
	m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	state := t.TempDir()
	mirror := makeMirror(t, state, remote)
	stale := remoteBranchCommit(t, remote, "main")
	moved := pushToMain(t, remote, "b.txt", "b\n")
	// Stale refs of the names the landing reads, in the mirror.
	git(t, "", "--git-dir", mirror, "update-ref", "refs/brigada/land/main", stale)
	git(t, "", "--git-dir", mirror, "update-ref", "refs/heads/"+m.Branch, stale)
	git(t, "", "--git-dir", mirror, "update-ref", "refs/remotes/origin/main", stale)

	r, rec := cloneRun(t, state, remote, engine.GateAuto, "", false, m)
	runCloneJob(context.Background(), r)
	wantReported(t, rec, `\"pushed\":\"pushed\"`)
	if got := git(t, "", "--git-dir", bare, "show", "main:b.txt"); got != "b\n" {
		t.Errorf("the target's newer commit %s was lost: b.txt = %q", moved, got)
	}
	if got := git(t, "", "--git-dir", bare, "show", "main:a.txt"); got != "a\n" {
		t.Errorf("a.txt = %q, want the landed a", got)
	}
	if got := git(t, "", "--git-dir", bare, "rev-parse", "main~1"); strings.TrimSpace(got) != moved {
		t.Errorf("the land's parent = %s, want the remote's %s (stale %s)", strings.TrimSpace(got), moved, stale)
	}
}

// TestRunnerSyncWithMirrorPresent: a sync with a lagging mirror still
// merges the default branch into the target as before.
func TestRunnerSyncWithMirrorPresent(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	clone := t.TempDir()
	git(t, clone, "clone", remote, ".")
	git(t, clone, "checkout", "-b", "staging")
	git(t, clone, "push", "origin", "staging")
	stagingBefore := remoteBranchCommit(t, remote, "staging")

	e := newTestEnv(t, engine.Config{})
	makeMirror(t, e.stateDir, remote)
	git(t, clone, "checkout", "main")
	if err := os.WriteFile(filepath.Join(clone, "hotfix.txt"), []byte("hand merge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "hotfix")
	git(t, clone, "push", "origin", "main")
	mainHead := remoteBranchCommit(t, remote, "main")

	e.seedProject(remote)
	e.setProjectSettings(`{"gate_push":"auto","land_target":"staging"}`)
	e.submitSync(t)
	stagingHead := remoteBranchCommit(t, remote, "staging")
	if stagingHead == stagingBefore {
		t.Fatalf("staging did not move")
	}
	bare := strings.TrimPrefix(remote, "file://")
	if mb := strings.TrimSpace(git(t, "", "--git-dir", bare, "merge-base", mainHead, stagingHead)); mb != mainHead {
		t.Errorf("staging does not hold main's head %s (merge-base %s)", mainHead, mb)
	}
	if state := e.strOf("SELECT state FROM land_syncs WHERE project_id = ?", e.project); state != "current" {
		t.Errorf("sync state = %q, want current", state)
	}
}

// TestLandWithMirrorWhoseHeadDangles: the remote renames its default
// branch and the mirror's pruning fetch drops the old one, leaving the
// mirror's HEAD dangling; the land falls back to a full clone and lands.
func TestLandWithMirrorWhoseHeadDangles(t *testing.T) {
	remote := newRemote(t)
	bare := strings.TrimPrefix(remote, "file://")
	state := t.TempDir()
	mirror := makeMirror(t, state, remote)
	git(t, "", "--git-dir", bare, "branch", "-m", "main", "trunk")
	git(t, "", "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/trunk")
	git(t, "", "--git-dir", mirror, "fetch", "--prune", "origin", "+refs/heads/*:refs/heads/*")
	m := batchMember(t, remote, 1, "trunk", nil, map[string]string{"a.txt": "a\n"})
	r, rec := cloneRun(t, state, remote, engine.GateAuto, "", false, m)
	r.grant.LandTarget, r.grant.DefaultBranch = "trunk", "trunk"
	runCloneJob(context.Background(), r)
	wantReported(t, rec, `\"pushed\":\"pushed\"`)
	if got := git(t, "", "--git-dir", bare, "show", "trunk:a.txt"); got != "a\n" {
		t.Errorf("trunk's a.txt = %q, want the landed a", got)
	}
}

// TestLiveLandCloneSurvivesMirrorMaintenance: a work job's fetch and
// gc --prune=now of the mirror, or a re-clone of it, while a landing
// clone is live leaves the clone sound and the land lands, without the
// land moving the mirror's refs.
func TestLiveLandCloneSurvivesMirrorMaintenance(t *testing.T) {
	for _, name := range []string{"fetch and gc", "re-clone"} {
		t.Run(name, func(t *testing.T) {
			remote := newRemote(t)
			bare := strings.TrimPrefix(remote, "file://")
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			state := t.TempDir()
			mirror := makeMirror(t, state, remote)
			r, rec := cloneRun(t, state, remote, engine.GateAuto, "", false, m)
			dir := landCloneDir(state, r.grant)
			landClones.hold(dir)
			if err := r.prepareLandClone(context.Background(), dir, remote); err != nil {
				t.Fatal(err)
			}
			pushToMain(t, remote, "b.txt", "b\n")
			if name == "re-clone" {
				if err := os.RemoveAll(mirror); err != nil {
					t.Fatal(err)
				}
				git(t, "", "clone", "--quiet", "--mirror", remote, mirror)
			} else {
				git(t, "", "--git-dir", mirror, "fetch", "--prune", "origin", "+refs/heads/*:refs/heads/*")
				git(t, "", "--git-dir", mirror, "reflog", "expire", "--expire=now", "--all")
				git(t, "", "--git-dir", mirror, "gc", "--prune=now", "--quiet")
			}
			git(t, dir, "fsck", "--full")
			before := git(t, "", "--git-dir", mirror, "for-each-ref")
			runCloneJob(context.Background(), r)
			wantReported(t, rec, `\"pushed\":\"pushed\"`)
			if got := git(t, "", "--git-dir", bare, "show", "main:a.txt"); got != "a\n" {
				t.Errorf("main's a.txt = %q, want the landed a", got)
			}
			if got := git(t, "", "--git-dir", mirror, "for-each-ref"); got != before {
				t.Errorf("the land moved the mirror's refs:\n%s\nwas\n%s", got, before)
			}
			_, _ = landClones.release(dir)
		})
	}
}

// TestLandWithCorruptMirrorClonesInFull: a mirror git cannot clone from
// does not fail the landing; it clones the remote in full and lands.
func TestLandWithCorruptMirrorClonesInFull(t *testing.T) {
	remote := newRemote(t)
	bare := strings.TrimPrefix(remote, "file://")
	state := t.TempDir()
	mirror := makeMirror(t, state, remote)
	if err := os.WriteFile(filepath.Join(mirror, "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	r, rec := cloneRun(t, state, remote, engine.GateAuto, "", false, m)
	runCloneJob(context.Background(), r)
	wantReported(t, rec, `\"pushed\":\"pushed\"`)
	if got := git(t, "", "--git-dir", bare, "show", "main:a.txt"); got != "a\n" {
		t.Errorf("main's a.txt = %q, want the landed a", got)
	}
}
