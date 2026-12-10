package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// cloneRun is a jobRun for one land job of member on remote's main —
// a single landing, or a batch of one — under stateDir, with no clone
// prepared: the job itself makes it. The recorder keeps what the job
// told the engine.
func cloneRun(t *testing.T, stateDir, remote, gate, check string, batch bool, m engine.LandMember) (*jobRun, *bodyRecorder) {
	t.Helper()
	var identity []string
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		identity = append(identity, k+"_NAME=land test", k+"_EMAIL=land@brigada.invalid")
	}
	rec := &bodyRecorder{}
	r := &jobRun{
		cfg: &Config{StateDir: stateDir, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), GitEnv: identity,
			Clock: realClock(), CheckTimeout: 30 * time.Second,
			landRetryPause: func(int) time.Duration { return time.Millisecond }},
		client: rec.client(),
		grant: &api.JobGrant{JobID: 7, LeaseID: "lease", TaskID: m.TaskID, Kind: string(engine.KindLand),
			RepoURL: remote, LandTarget: "main", DefaultBranch: "main", GatePush: gate, CheckCmd: check},
	}
	if batch {
		r.grant.LandBatch, r.grant.LandMembers = true, []engine.LandMember{m}
	} else {
		r.grant.Branch, r.grant.BaseRef, r.grant.ApprovedHead, r.grant.LandMessage = m.Branch, m.BaseRef, m.ApprovedHead, m.Message
	}
	return r, rec
}

// run runs the land job whole, as runLandJob routes it.
func runCloneJob(ctx context.Context, r *jobRun) {
	switch {
	case r.grant.Push:
		r.runLandPushPhase(ctx)
	case r.grant.LandBatch:
		r.runLandBatch(ctx)
	default:
		r.runLandSquashPhase(ctx)
	}
}

// wantCloneGone fails the test when the task's landing clone is still
// on disk.
func wantCloneGone(t *testing.T, r *jobRun) {
	t.Helper()
	dir := landCloneDir(r.cfg.StateDir, r.grant)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the landing clone %s outlived its job (stat: %v)", dir, err)
	}
}

// wantReported fails the test unless the job told the engine want.
func wantReported(t *testing.T, rec *bodyRecorder, want string) {
	t.Helper()
	if !strings.Contains(strings.Join(rec.bodies(), "\n"), want) {
		t.Errorf("the job never reported %q; it said:\n%s", want, strings.Join(rec.bodies(), "\n"))
	}
}

// cloneProbe is a check that proves the job ran in the task's landing
// clone: it passes only when its working directory is that clone. Both
// sides are resolved to physical paths, because a textual one does not
// compare equal across a symlink: a temp state directory sits under
// /var/folders on macOS, a symlink to /private/var/folders, and the
// shell's working directory is the physical path.
func cloneProbe(stateDir string, task int64) string {
	return `test "$(pwd -P)" = "$(cd '` + landCloneDir(stateDir, &api.JobGrant{TaskID: task}) + `' && pwd -P)"`
}

// TestLandJobRemovesItsCloneWhenItEnds (§7.1): a land job — single or a
// batch — makes the task's landing clone and removes it when the job
// ends, whatever the outcome: landed, a failed check, a conflict, a
// land_ready hold, a job that never could clone, and a run cut off.
func TestLandJobRemovesItsCloneWhenItEnds(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		if batch {
			name = "batch"
		}
		t.Run(name+"/landed", func(t *testing.T) {
			remote := newRemote(t)
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			state := t.TempDir()
			r, rec := cloneRun(t, state, remote, engine.GateAuto, cloneProbe(state, 1), batch, m)
			runCloneJob(context.Background(), r)
			wantReported(t, rec, `\"pushed\":\"pushed\"`)
			if got := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "show", "main:a.txt"); got != "a\n" {
				t.Errorf("main's a.txt = %q, want the landed a", got)
			}
			wantCloneGone(t, r)
		})
		t.Run(name+"/check failure", func(t *testing.T) {
			remote := newRemote(t)
			seed := remoteBranchCommit(t, remote, "main")
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			r, rec := cloneRun(t, t.TempDir(), remote, engine.GateAuto, "echo the check ran; false", batch, m)
			runCloneJob(context.Background(), r)
			wantReported(t, rec, "the check ran")
			if got := remoteBranchCommit(t, remote, "main"); got != seed {
				t.Errorf("main = %s after a failed check, want the seed %s", got, seed)
			}
			wantCloneGone(t, r)
		})
		t.Run(name+"/conflict", func(t *testing.T) {
			remote := newRemote(t)
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			moved := pushToMain(t, remote, "a.txt", "theirs\n")
			r, rec := cloneRun(t, t.TempDir(), remote, engine.GateAuto, "", batch, m)
			runCloneJob(context.Background(), r)
			wantReported(t, rec, `a.txt`)
			wantReported(t, rec, `conflict`)
			if got := remoteBranchCommit(t, remote, "main"); got != moved {
				t.Errorf("main = %s after a conflict, want %s", got, moved)
			}
			wantCloneGone(t, r)
		})
		t.Run(name+"/held", func(t *testing.T) {
			remote := landReadyRemote(t, "echo the window is closed\nexit 1\n")
			seed := remoteBranchCommit(t, remote, "main")
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			r, rec := cloneRun(t, t.TempDir(), remote, engine.GateAuto, "", batch, m)
			r.grant.LandReady = ".brigada/land-ready.sh"
			runCloneJob(context.Background(), r)
			wantReported(t, rec, "the window is closed")
			if got := remoteBranchCommit(t, remote, "main"); got != seed {
				t.Errorf("main = %s after a hold, want the seed %s", got, seed)
			}
			wantCloneGone(t, r)
		})
		t.Run(name+"/clone failure", func(t *testing.T) {
			m := engine.LandMember{TaskID: 1, Branch: "brigada/task-1", BaseRef: "main", Message: &engine.LandMessage{Title: "t"}}
			r, rec := cloneRun(t, t.TempDir(), "file://"+filepath.Join(t.TempDir(), "no-such-repo"), engine.GateAuto, "", batch, m)
			runCloneJob(context.Background(), r)
			wantReported(t, rec, "clone")
			wantCloneGone(t, r)
		})
		// A run cut off — cancelled, or its lease lost — while a clone a
		// crashed attempt left is on disk: the clone goes all the same.
		t.Run(name+"/context abort", func(t *testing.T) {
			remote := newRemote(t)
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			r, _ := cloneRun(t, t.TempDir(), remote, engine.GateAuto, "", batch, m)
			if err := r.prepareLandClone(context.Background(), landCloneDir(r.cfg.StateDir, r.grant), remote); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			runCloneJob(ctx, r)
			wantCloneGone(t, r)
		})
	}
}

// TestLandPushPhaseClonesAfreshAndRemovesItsClone (§7.1): the landing
// that waits at the push gate leaves no clone behind, so its push phase
// starts with none, clones the target, fetches the recorded commit from
// the waiting ref, pushes it — and removes its own clone in turn.
func TestLandPushPhaseClonesAfreshAndRemovesItsClone(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			remote := newRemote(t)
			seed := remoteBranchCommit(t, remote, "main")
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			state := t.TempDir()
			r, rec := cloneRun(t, state, remote, engine.GateAsk, "", batch, m)
			runCloneJob(context.Background(), r)
			wantReported(t, rec, `\"pushed\":\"waiting\"`)
			wantCloneGone(t, r)
			commit := remoteRefCommit(t, remote, landWaitRef("main"))
			if commit == "" || remoteBranchCommit(t, remote, "main") != seed {
				t.Fatalf("the waiting ref = %q, main = %s; want the landing waiting and main at the seed %s",
					commit, remoteBranchCommit(t, remote, "main"), seed)
			}

			p, prec := cloneRun(t, state, remote, engine.GateAsk, "", false, m)
			p.grant.Push, p.grant.LandCommit = true, commit
			runCloneJob(context.Background(), p)
			wantReported(t, prec, `\"pushed\":\"pushed\"`)
			if got := remoteBranchCommit(t, remote, "main"); got != commit {
				t.Errorf("main after the push phase = %s, want the recorded commit %s", got, commit)
			}
			wantCloneGone(t, p)
		})
	}
}

// TestLandPushPhaseRemovesItsCloneOnFailure (§7.1): a push phase whose
// recorded commit is nowhere fails, and its clone goes with it.
func TestLandPushPhaseRemovesItsCloneOnFailure(t *testing.T) {
	remote := newRemote(t)
	m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	p, rec := cloneRun(t, t.TempDir(), remote, engine.GateAsk, "", false, m)
	p.grant.Push, p.grant.LandCommit = true, strings.Repeat("ab", 20)
	runCloneJob(context.Background(), p)
	wantReported(t, rec, "the recorded landing commit")
	wantCloneGone(t, p)
}

// TestLandRetryAfterItsCloneWasRemovedLands (§7.1): a landing that
// parked on a failed check, or went back for a conflict round, left no
// clone; its retry clones the target again and lands as before.
func TestLandRetryAfterItsCloneWasRemovedLands(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		if batch {
			name = "batch"
		}
		t.Run(name+"/after a failed check", func(t *testing.T) {
			remote := newRemote(t)
			seed := remoteBranchCommit(t, remote, "main")
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			state := t.TempDir()
			pass := filepath.Join(t.TempDir(), "pass")
			check := "test -f '" + pass + "'"
			r, _ := cloneRun(t, state, remote, engine.GateAuto, check, batch, m)
			runCloneJob(context.Background(), r)
			if got := remoteBranchCommit(t, remote, "main"); got != seed {
				t.Fatalf("main = %s after the failed check, want the seed %s", got, seed)
			}
			wantCloneGone(t, r)

			if err := os.WriteFile(pass, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			retry, rec := cloneRun(t, state, remote, engine.GateAuto, check, batch, m)
			runCloneJob(context.Background(), retry)
			wantReported(t, rec, `\"pushed\":\"pushed\"`)
			if got := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "show", "main:a.txt"); got != "a\n" {
				t.Errorf("main's a.txt = %q after the retry, want the landed a", got)
			}
			if got := commitCount(t, remote, "main"); got != "2" {
				t.Errorf("commits on main = %s, want the seed and one squash", got)
			}
			wantCloneGone(t, retry)
		})
		t.Run(name+"/after a conflict", func(t *testing.T) {
			remote := newRemote(t)
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			pushToMain(t, remote, "a.txt", "theirs\n")
			state := t.TempDir()
			r, rec := cloneRun(t, state, remote, engine.GateAuto, "", batch, m)
			runCloneJob(context.Background(), r)
			wantReported(t, rec, "conflict")
			wantCloneGone(t, r)

			// The conflict round's answer: the task's branch rebuilt on
			// the moved target, approved again.
			git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "update-ref", "-d", "refs/heads/"+m.Branch)
			fixed := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "ours and theirs\n"})
			retry, rrec := cloneRun(t, state, remote, engine.GateAuto, "", batch, fixed)
			runCloneJob(context.Background(), retry)
			wantReported(t, rrec, `\"pushed\":\"pushed\"`)
			if got := git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "show", "main:a.txt"); got != "ours and theirs\n" {
				t.Errorf("main's a.txt = %q after the retry, want the resolved text", got)
			}
			wantCloneGone(t, retry)
		})
	}
}

// TestLandCloneHeldByAnotherJobSurvives (§7.1): a job's end removes its
// landing clone only when no other live job holds it; the last holder's
// release removes it.
func TestLandCloneHeldByAnotherJobSurvives(t *testing.T) {
	remote := newRemote(t)
	m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
	r, rec := cloneRun(t, t.TempDir(), remote, engine.GateAuto, "", false, m)
	dir := landCloneDir(r.cfg.StateDir, r.grant)
	// Another live job of this runner holds the same clone.
	landClones.hold(dir)
	runCloneJob(context.Background(), r)
	wantReported(t, rec, `\"pushed\":\"pushed\"`)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Fatalf("the clone another live job holds was removed: %v", err)
	}
	removed, err := landClones.release(dir)
	if err != nil || !removed {
		t.Fatalf("the last holder's release = %v, %v; want the clone removed", removed, err)
	}
	wantCloneGone(t, r)
	landClones.mu.Lock()
	_, left := landClones.held[dir]
	landClones.mu.Unlock()
	if left {
		t.Error("the registry still names the clone after its last holder released it")
	}
}

// TestSweepLandClonesRemovesStaleTaskClones (§7.1): on start the runner
// removes every lands/task-* directory no live job holds, and nothing
// else — the sync clones, other names and a held clone stay.
func TestSweepLandClonesRemovesStaleTaskClones(t *testing.T) {
	state := t.TempDir()
	lands := filepath.Join(state, "lands")
	for _, d := range []string{"task-1", "task-22", "task-3", "sync-proj", "other", "xtask-4"} {
		if err := os.MkdirAll(filepath.Join(lands, d, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A read-only tree inside a stale clone does not stop the sweep.
	if err := os.Chmod(filepath.Join(lands, "task-22", ".git"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lands, "task-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(lands, "task-3")
	landClones.hold(held)
	defer landClones.release(held)

	var logged strings.Builder
	sweepLandClones(context.Background(), state, slog.New(slog.NewTextHandler(&logged, nil)))
	for _, gone := range []string{"task-1", "task-22"} {
		if _, err := os.Stat(filepath.Join(lands, gone)); !os.IsNotExist(err) {
			t.Errorf("the stale clone %s survived the sweep (stat: %v)", gone, err)
		}
	}
	for _, kept := range []string{"task-3", "sync-proj", "other", "xtask-4", "task-file"} {
		if _, err := os.Stat(filepath.Join(lands, kept)); err != nil {
			t.Errorf("the sweep removed %s: %v", kept, err)
		}
	}
	if !strings.Contains(logged.String(), "removed=2") {
		t.Errorf("the sweep's log %q does not count the 2 clones removed", logged.String())
	}
	// A state directory with no lands at all is swept in silence.
	logged.Reset()
	sweepLandClones(context.Background(), t.TempDir(), slog.New(slog.NewTextHandler(&logged, nil)))
	if logged.Len() != 0 {
		t.Errorf("sweeping a state directory with no clones logged %q", logged.String())
	}
}

// TestRunnerStartSweepsStaleLandClones (§7.1): a starting runner sweeps
// the task clones a dead runner left before it leases any job, and
// keeps the sync clones.
func TestRunnerStartSweepsStaleLandClones(t *testing.T) {
	t.Parallel()
	markerDir(t)
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	stale := filepath.Join(e.stateDir, "lands", "task-999")
	sync := filepath.Join(e.stateDir, "lands", "sync-proj")
	for _, d := range []string{stale, sync} {
		if err := os.MkdirAll(filepath.Join(d, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	task, _ := e.landTest(t, remote, `{"gate_push":"auto"}`,
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult))
	e.waitLanding(task, "pushed")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale clone survived the runner's start (stat: %v)", err)
	}
	if _, err := os.Stat(sync); err != nil {
		t.Errorf("the runner's start removed a sync clone: %v", err)
	}
	// The landing's own clone goes once the job has ended.
	own := landCloneDir(e.stateDir, &api.JobGrant{TaskID: task})
	e.waitUntil("the landing's clone to be removed", func() bool {
		_, err := os.Stat(own)
		return os.IsNotExist(err)
	})
}

// withLandSeams swaps the rename and delete seams for one test.
func withLandSeams(t *testing.T, rename func(a, b string) error, remove func(string) error) {
	t.Helper()
	or, od := landRenameDir, landRemoveDir
	if rename != nil {
		landRenameDir = rename
	}
	if remove != nil {
		landRemoveDir = remove
	}
	t.Cleanup(func() { landRenameDir, landRemoveDir = or, od })
}

func mkClone(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestLandCloneRemovalDoesNotBlockOtherHolds proves the lock is dropped
// before the delete: while one release's delete is stuck, a hold and a
// release on another dir return, and the stuck dir was already renamed
// aside to a task-*.removing-* sibling.
func TestLandCloneRemovalDoesNotBlockOtherHolds(t *testing.T) {
	lands := filepath.Join(t.TempDir(), "lands")
	a, b := filepath.Join(lands, "task-1"), filepath.Join(lands, "task-2")
	mkClone(t, a)
	mkClone(t, b)
	started, unblock := make(chan string), make(chan struct{})
	withLandSeams(t, nil, func(p string) error {
		if strings.Contains(p, "task-1") {
			started <- p
			<-unblock
		}
		return removeAllWritableErr(p)
	})
	landClones.hold(a)
	done := make(chan struct{})
	go func() { landClones.release(a); close(done) }()
	aside := <-started
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Errorf("the clone was not renamed aside before the delete (stat: %v)", err)
	}
	if filepath.Dir(aside) != lands || !strings.HasPrefix(filepath.Base(aside), "task-1.removing-") {
		t.Errorf("aside name = %s", aside)
	}
	ok := make(chan struct{})
	go func() {
		landClones.hold(b)
		landClones.release(b)
		close(ok)
	}()
	select {
	case <-ok:
	case <-time.After(5 * time.Second):
		t.Fatal("a hold on another dir blocked behind a removal in progress")
	}
	close(unblock)
	<-done
	if _, err := os.Stat(aside); !os.IsNotExist(err) {
		t.Errorf("the aside dir survived (stat: %v)", err)
	}
}

// TestLandCloneHoldDuringReleaseKeepsFreshClone proves a hold taken on
// the same dir while a release's delete runs clones into a fresh dir
// that the delete never touches.
func TestLandCloneHoldDuringReleaseKeepsFreshClone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lands", "task-5")
	mkClone(t, dir)
	started, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	withLandSeams(t, nil, func(p string) error {
		once.Do(func() { close(started); <-unblock })
		return removeAllWritableErr(p)
	})
	landClones.hold(dir)
	done := make(chan struct{})
	go func() { landClones.release(dir); close(done) }()
	<-started
	landClones.hold(dir)
	mkClone(t, dir) // the new holder's fresh clone
	close(unblock)
	<-done
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Fatalf("the fresh clone was removed by the earlier release: %v", err)
	}
	landClones.mu.Lock()
	n := landClones.held[dir]
	landClones.mu.Unlock()
	if n != 1 {
		t.Errorf("holds = %d, want 1", n)
	}
	landClones.release(dir)
}

// TestLandCloneRemovalContract pins (removed, err): held by another job
// false,nil; removed true,nil; missing dir true,nil; delete fails after
// the rename true,err with the aside dir left for the sweep; rename
// fails false,err with the dir where it was.
func TestLandCloneRemovalContract(t *testing.T) {
	lands := filepath.Join(t.TempDir(), "lands")
	dir := filepath.Join(lands, "task-9")

	mkClone(t, dir)
	landClones.hold(dir)
	landClones.hold(dir)
	if rm, err := landClones.release(dir); rm || err != nil {
		t.Errorf("release while held = %v, %v; want false, nil", rm, err)
	}
	if rm, err := landClones.removeUnheld(dir); rm || err != nil {
		t.Errorf("removeUnheld while held = %v, %v; want false, nil", rm, err)
	}
	if rm, err := landClones.release(dir); !rm || err != nil {
		t.Errorf("last release = %v, %v; want true, nil", rm, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("clone survived (stat: %v)", err)
	}
	if rm, err := landClones.removeUnheld(dir); !rm || err != nil {
		t.Errorf("missing dir removeUnheld = %v, %v; want true, nil", rm, err)
	}

	// Delete fails after the rename.
	for _, viaRelease := range []bool{true, false} {
		mkClone(t, dir)
		boom := errors.New("delete boom")
		withLandSeams(t, nil, func(string) error { return boom })
		var rm bool
		var err error
		if viaRelease {
			landClones.hold(dir)
			rm, err = landClones.release(dir)
		} else {
			rm, err = landClones.removeUnheld(dir)
		}
		if !rm || !errors.Is(err, boom) {
			t.Errorf("delete failure (release=%v) = %v, %v; want true, boom", viaRelease, rm, err)
		}
		left, _ := filepath.Glob(dir + ".removing-*")
		if len(left) != 1 {
			t.Fatalf("leftover aside dirs = %v, want one", left)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("the original dir is still there (stat: %v)", err)
		}
		if err := os.RemoveAll(left[0]); err != nil {
			t.Fatal(err)
		}
		landRenameDir, landRemoveDir = os.Rename, removeAllWritableErr
	}

	// Rename fails.
	for _, viaRelease := range []bool{true, false} {
		mkClone(t, dir)
		boom := errors.New("rename boom")
		withLandSeams(t, func(a, b string) error { return boom }, nil)
		var rm bool
		var err error
		if viaRelease {
			landClones.hold(dir)
			rm, err = landClones.release(dir)
		} else {
			rm, err = landClones.removeUnheld(dir)
		}
		if rm || !errors.Is(err, boom) {
			t.Errorf("rename failure (release=%v) = %v, %v; want false, boom", viaRelease, rm, err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
			t.Errorf("the dir moved or went despite the failed rename: %v", err)
		}
		landRenameDir = os.Rename
		os.RemoveAll(dir)
	}
}

// TestSweepLandClonesRemovesAsideDirs proves the sweep collects a
// task-<id>.removing-* dir a crash left, and still keeps a held exact dir.
func TestSweepLandClonesRemovesAsideDirs(t *testing.T) {
	state := t.TempDir()
	lands := filepath.Join(state, "lands")
	for _, d := range []string{"task-4.removing-00ab", "task-6", "task-6.removing-ff"} {
		mkClone(t, filepath.Join(lands, d))
	}
	held := filepath.Join(lands, "task-6")
	landClones.hold(held)
	defer landClones.release(held)
	sweepLandClones(context.Background(), state, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, gone := range []string{"task-4.removing-00ab", "task-6.removing-ff"} {
		if _, err := os.Stat(filepath.Join(lands, gone)); !os.IsNotExist(err) {
			t.Errorf("%s survived the sweep (stat: %v)", gone, err)
		}
	}
	if _, err := os.Stat(held); err != nil {
		t.Errorf("the held dir was removed: %v", err)
	}
}
