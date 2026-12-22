package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releasePushRun makes a real candidate on the bare remote, then returns a
// fresh runner for its push phase.
func releasePushRun(t *testing.T, repo *releaseRepo, id int64) (*jobRun, *engine.ReleaseMergeRecord) {
	t.Helper()
	sha := remoteBranchCommit(t, repo.remote, "staging")
	merge, err := releaseRun(t, repo, id, sha).releaseMerge(t.Context())
	if err != nil || merge.Outcome != engine.ReleaseMerged {
		t.Fatalf("merge = %+v, %v", merge, err)
	}
	r := releaseRun(t, repo, id, sha)
	r.grant.Release.Phase = engine.ReleasePhasePush
	r.grant.Release.Commit = merge.Commit
	r.grant.Release.OldDefaultHead = merge.OldDefaultHead
	return r, merge
}

// TestReleasePushPublishesTheCandidate: the lease push moves main to the
// candidate CI read, with the old default and requested sha as its parents,
// and removes only its candidate branch.
func TestReleasePushPublishesTheCandidate(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, merge := releasePushRun(t, repo, 21)
	staging := remoteBranchCommit(t, repo.remote, "staging")
	rec, started, clear, err := r.releasePush(t.Context())
	if err != nil || !started || !clear || rec.Outcome != engine.ReleasePushed {
		t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
	}
	if got := remoteBranchCommit(t, repo.remote, "main"); got != merge.Commit {
		t.Errorf("main = %s, want M %s", got, merge.Commit)
	}
	if parents := repo.bare("log", "-1", "--format=%P", merge.Commit); parents != merge.OldDefaultHead+" "+merge.ResolvedSHA {
		t.Errorf("M's parents = %s", parents)
	}
	if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(21)); got != "" {
		t.Errorf("the candidate branch remains at %s", got)
	}
	if got := remoteBranchCommit(t, repo.remote, "staging"); got != staging {
		t.Errorf("staging moved to %s", got)
	}
}

// TestReleasePushRefusals: an outside head wins as default_moved, while a
// hook's own rejection is push_refused with its bounded text.
func TestReleasePushRefusals(t *testing.T) {
	t.Parallel()
	t.Run("default moved", func(t *testing.T) {
		repo := newReleaseRepo(t)
		r, _ := releasePushRun(t, repo, 22)
		outside := repo.commit("main", "outside.txt", "outside\n", "outside")
		rec, started, clear, err := r.releasePush(t.Context())
		if err != nil || !started || !clear || rec.Outcome != engine.ReleaseDefaultMoved {
			t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
		}
		if got := remoteBranchCommit(t, repo.remote, "main"); got != outside {
			t.Errorf("main = %s, want the outside commit %s", got, outside)
		}
		if !strings.Contains(rec.Reason, outside) {
			t.Errorf("reason = %q, want the outside head", rec.Reason)
		}
	})
	t.Run("hook", func(t *testing.T) {
		repo := newReleaseRepo(t)
		r, merge := releasePushRun(t, repo, 23)
		hook := filepath.Join(strings.TrimPrefix(repo.remote, "file://"), "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\necho protected-by-hook >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		rec, started, clear, err := r.releasePush(t.Context())
		if err != nil || !started || !clear || rec.Outcome != engine.ReleasePushRefused || !strings.Contains(rec.Reason, "protected-by-hook") {
			t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
		}
		if got := remoteBranchCommit(t, repo.remote, "main"); got != merge.OldDefaultHead {
			t.Errorf("main = %s, want its old head", got)
		}
	})
}

// TestReleasePushTwiceAndPastIt: a repeated attempt reconciles M at the
// default head or below it, even after the candidate was deleted and another
// commit landed above M.
func TestReleasePushTwiceAndPastIt(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, merge := releasePushRun(t, repo, 24)
	for _, outside := range []bool{false, true} {
		if outside {
			repo.commit("main", "later.txt", "later\n", "later")
		}
		rec, started, clear, err := r.releasePush(t.Context())
		if err != nil || !started || !clear || rec.Outcome != engine.ReleasePushed {
			t.Fatalf("repeat (outside %v) = %+v, started %v clear %v, %v", outside, rec, started, clear, err)
		}
	}
	if got := repo.bare("merge-base", "--is-ancestor", merge.Commit, "main"); got != "" {
		t.Errorf("M is not on main: %s", got)
	}
}

// TestReleasePushAnswerLost: the pre-push hook makes the push itself and
// then fails without a ref rejection. The remote holds M, but this attempt
// reports a started push without a clear answer.
func TestReleasePushAnswerLost(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, merge := releasePushRun(t, repo, 25)
	dir := releaseCloneDir(r.cfg.StateDir, r.grant)
	if err := r.prepareLandClone(t.Context(), dir, r.grant.RepoURL); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\nwhile read lref lsha rref rsha; do git push --quiet --no-verify origin \"$lsha:$rref\" || exit 2; done\nexit 1\n"
	if err := writeExecutable(filepath.Join(dir, ".git", "hooks", "pre-push"), []byte(hook)); err != nil {
		t.Fatal(err)
	}
	rec, started, clear, err := r.releasePush(t.Context())
	if err == nil || !started || clear || rec.Outcome != "" {
		t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
	}
	if got := remoteBranchCommit(t, repo.remote, "main"); got != merge.Commit {
		t.Errorf("main = %s, want the push whose answer was lost, %s", got, merge.Commit)
	}

	// The remote is back for the next attempt: the stale lease reconciles
	// the branch already holding M into one clear success.
	r, _ = releasePushRunFromCandidate(t, repo, 25, merge)
	rec, started, clear, err = r.releasePush(t.Context())
	if err != nil || !started || !clear || rec.Outcome != engine.ReleasePushed {
		t.Fatalf("retry = %+v, started %v clear %v, %v", rec, started, clear, err)
	}
}

// releasePushRunFromCandidate builds another push attempt without merging
// again, for the candidate an earlier attempt already made.
func releasePushRunFromCandidate(t *testing.T, repo *releaseRepo, id int64, merge *engine.ReleaseMergeRecord) (*jobRun, *engine.ReleaseMergeRecord) {
	t.Helper()
	r := releaseRun(t, repo, id, merge.ResolvedSHA)
	r.grant.Release.Phase = engine.ReleasePhasePush
	r.grant.Release.Commit = merge.Commit
	r.grant.Release.OldDefaultHead = merge.OldDefaultHead
	return r, merge
}

// TestReleasePushErrorBeforeStart: an unreachable remote before the push is
// an error with no push-started or clear answer.
func TestReleasePushErrorBeforeStart(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, _ := releasePushRun(t, repo, 26)
	r.grant.RepoURL = repo.remote + "-gone"
	rec, started, clear, err := r.releasePush(t.Context())
	if err == nil || started || clear || rec.Outcome != "" {
		t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
	}
}

// TestReleasePushNeverCreatesMissingDefault: deletion and rename both end
// as push_refused before a push, and no old or new branch is moved or made.
func TestReleasePushNeverCreatesMissingDefault(t *testing.T) {
	t.Parallel()
	for _, renamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted", true: "renamed"}[renamed], func(t *testing.T) {
			repo := newReleaseRepo(t)
			r, merge := releasePushRun(t, repo, 27)
			if renamed {
				repo.bare("branch", "-m", "main", "trunk")
			} else {
				repo.drop("main")
			}
			rec, started, clear, err := r.releasePush(t.Context())
			if err != nil || started || clear || rec.Outcome != engine.ReleasePushRefused || !rec.MissingDefaultBranch {
				t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
			}
			if got := remoteBranchCommit(t, repo.remote, "main"); got != "" {
				t.Errorf("main was created at %s", got)
			}
			if renamed && remoteBranchCommit(t, repo.remote, "trunk") != merge.OldDefaultHead {
				t.Error("the renamed branch moved")
			}
			if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(27)); got != merge.Commit {
				t.Errorf("candidate = %s, want it left for inspection", got)
			}
		})
	}
}

// TestReleasePushMissingAfterUnclear: after a lost answer, deletion of the
// default branch gives the missing answer on the next attempt. Deleting the
// candidate too changes nothing.
func TestReleasePushMissingAfterUnclear(t *testing.T) {
	t.Parallel()
	for _, candidateGone := range []bool{false, true} {
		t.Run(map[bool]string{false: "candidate kept", true: "candidate gone"}[candidateGone], func(t *testing.T) {
			repo := newReleaseRepo(t)
			r, merge := releasePushRun(t, repo, 28)
			dir := releaseCloneDir(r.cfg.StateDir, r.grant)
			if err := r.prepareLandClone(t.Context(), dir, r.grant.RepoURL); err != nil {
				t.Fatal(err)
			}
			hook := "#!/bin/sh\nwhile read lref lsha rref rsha; do git push --quiet --no-verify origin \"$lsha:$rref\" || exit 2; done\nexit 1\n"
			if err := writeExecutable(filepath.Join(dir, ".git", "hooks", "pre-push"), []byte(hook)); err != nil {
				t.Fatal(err)
			}
			if _, started, clear, err := r.releasePush(t.Context()); err == nil || !started || clear {
				t.Fatalf("lost push = started %v clear %v, %v", started, clear, err)
			}
			repo.drop("main")
			if candidateGone {
				repo.drop(engine.ReleaseBranch(28))
			}
			r, _ = releasePushRunFromCandidate(t, repo, 28, merge)
			rec, started, clear, err := r.releasePush(t.Context())
			if err != nil || started || clear || rec.Outcome != engine.ReleasePushRefused || !rec.MissingDefaultBranch {
				t.Fatalf("next attempt = %+v, started %v clear %v, %v", rec, started, clear, err)
			}
		})
	}
}

// TestReleasePushWithoutOldHead: an empty old head is terminal before git
// push and cannot mean a lease on a branch that must not exist.
func TestReleasePushWithoutOldHead(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, merge := releasePushRun(t, repo, 29)
	repo.drop("main")
	r.grant.Release.OldDefaultHead = ""
	rec, started, clear, err := r.releasePush(t.Context())
	if err != nil || started || clear || rec.Outcome != engine.ReleaseError || !strings.Contains(rec.Reason, "this attempt pushed nothing") {
		t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
	}
	if got := remoteBranchCommit(t, repo.remote, "main"); got != "" {
		t.Errorf("main was created at %s", got)
	}
	if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(29)); got != merge.Commit {
		t.Errorf("candidate = %s", got)
	}
}

// TestReleasePushNeedsADescendant: a whole old head that M does not descend
// from, one the repository lacks included, ends as error before any push.
func TestReleasePushNeedsADescendant(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, merge := releasePushRun(t, repo, 30)
	outside := repo.commit("main", "outside.txt", "outside\n", "outside")
	for name, old := range map[string]string{"outside": outside, "unknown": strings.Repeat("ab", 20), "zero": strings.Repeat("0", 40)} {
		r.grant.Release.OldDefaultHead = old
		rec, started, clear, err := r.releasePush(t.Context())
		if err != nil || started || clear || rec.Outcome != engine.ReleaseError || !strings.Contains(rec.Reason, "does not descend") {
			t.Errorf("%s: push = %+v, started %v clear %v, %v", name, rec, started, clear, err)
		}
	}
	if got := remoteBranchCommit(t, repo.remote, "main"); got != outside {
		t.Errorf("main = %s, want %s", got, outside)
	}
	if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(30)); got != merge.Commit {
		t.Errorf("candidate = %s", got)
	}
}

// TestReleasePushRefusedThenAsked: after a refusal the remote decides. A
// branch deleted during the push is missing; a remote that went away during
// it gives no clear answer.
func TestReleasePushRefusedThenAsked(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, hook string }{
		{"deleted during the push", "#!/bin/sh\nrm -f refs/heads/main\nsed -i '/refs.heads.main$/d' packed-refs 2>/dev/null\nexit 1\n"},
		{"remote away", "#!/bin/sh\nmv HEAD HEAD.away\nexit 1\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := newReleaseRepo(t)
			r, _ := releasePushRun(t, repo, 31)
			bare := strings.TrimPrefix(repo.remote, "file://")
			if err := os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte(c.hook), 0o755); err != nil {
				t.Fatal(err)
			}
			rec, started, clear, err := r.releasePush(t.Context())
			if c.name == "remote away" {
				if err == nil || !started || clear || rec.Outcome != "" || !strings.Contains(err.Error(), "could not be asked") {
					t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
				}
				return
			}
			if err != nil || !started || rec.Outcome != engine.ReleasePushRefused || !rec.MissingDefaultBranch {
				t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
			}
			if got := remoteBranchCommit(t, repo.remote, "main"); got != "" {
				t.Errorf("main was created at %s", got)
			}
		})
	}
}

// TestReleasePushCandidateDeletionFails: a remote that refuses to delete the
// candidate branch does not fail the push.
func TestReleasePushCandidateDeletionFails(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	r, merge := releasePushRun(t, repo, 32)
	repo.bare("config", "receive.denyDeletes", "true")
	rec, started, clear, err := r.releasePush(t.Context())
	if err != nil || !started || !clear || rec.Outcome != engine.ReleasePushed {
		t.Fatalf("push = %+v, started %v clear %v, %v", rec, started, clear, err)
	}
	if remoteBranchCommit(t, repo.remote, "main") != merge.Commit || remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(32)) != merge.Commit {
		t.Error("want M on main and the candidate branch left")
	}
}

// TestReleasePushRefusedWords: only git's own status line is a refusal.
func TestReleasePushRefusedWords(t *testing.T) {
	for out, want := range map[string]bool{
		" ! [rejected]        abc -> main (stale info)\nerror: failed to push some refs": true,
		"remote: no\n ! [remote rejected] abc -> main (pre-receive hook declined)":       true,
		" ! [remote failure]  abc -> main (remote failed to report status)":              false,
		"remote: ! [rejected] says a hook\nfatal: the remote end hung up unexpectedly":   false,
		"error: failed to push some refs to 'x'":                                         false,
	} {
		if got := releasePushRefused([]byte(out)); got != want {
			t.Errorf("refused(%q) = %v", out, got)
		}
	}
}

// pushQueued waits for the release's candidate and then stands in for green
// CI under auto: the job queued again is the push. The insert and the state
// move share one transaction, as in startReleasePushTx: a lease walk that
// saw the job while the release was still in ci_wait would end it as dead.
func (e *testEnv) pushQueued(id int64) {
	e.t.Helper()
	e.waitUntil("the merge job to end", func() bool {
		return e.strOf("SELECT r.state || '|' || j.status FROM releases r JOIN jobs j ON j.id = r.candidate_job WHERE r.id = ?", id) == "ci_wait|done"
	})
	payload, _ := json.Marshal(map[string]any{"release": id, "phase": engine.ReleasePhasePush})
	err := e.update(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO jobs (key, project_id, kind, mode, status, prompt, labels, queued_at, created_at, updated_at)
			SELECT key, project_id, kind, mode, 'queued', ?, labels, updated_at, created_at, updated_at FROM jobs WHERE id = (SELECT candidate_job FROM releases WHERE id = ?)`, string(payload), id); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE releases SET state = 'pushing', push_job = (SELECT MAX(id) FROM jobs WHERE kind = 'release') WHERE id = ?", id)
		return err
	})
	if err != nil {
		e.t.Fatalf("queue the push of release %d: %v", id, err)
	}
}

// TestPushQueuedWithConcurrentLease: a push job queued while a runner polls
// must never be handed out before its release is in pushing, or the lease
// walk cancels it as a dead job and the release settles as error.
func TestPushQueuedWithConcurrentLease(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	e := repo.env(t)
	client := api.NewClient(e.socket, e.secrets["r2"])
	if err := client.Register(e.ctx, nil, 0, engine.CapabilityRelease); err != nil {
		t.Fatal(err)
	}
	pollCtx, stopPoll := context.WithCancel(e.ctx)
	pollDone := make(chan error, 1)
	go func() {
		for {
			grant, err := client.Lease(pollCtx, time.Millisecond, nil, []string{"git"})
			if pollCtx.Err() != nil {
				pollDone <- nil
				return
			}
			if err != nil {
				pollDone <- err
				return
			}
			if grant == nil {
				continue
			}
			r := releaseRun(t, repo, grant.Release.ID, grant.Release.SHA)
			r.cfg.Clock.fill()
			r.cfg.HeartbeatEvery = 50 * time.Millisecond
			r.client, r.grant = client, grant
			r.runReleaseJob(pollCtx)
		}
	}()
	defer func() {
		stopPoll()
		if err := <-pollDone; err != nil {
			t.Errorf("concurrent lease poll: %v", err)
		}
	}()

	for i := range 8 {
		sha := repo.commit("staging", fmt.Sprintf("landed-%d.txt", i), "x\n", "landing")
		id := e.requestRelease(sha)
		e.pushQueued(id)
		e.waitUntil("the release to settle", func() bool { return e.strOf("SELECT state FROM releases WHERE id = ?", id) == "settled" })
		if got := e.strOf("SELECT outcome FROM releases WHERE id = ?", id); got != engine.ReleaseReleased {
			t.Fatalf("release %d settled as %s (%s), want released", id, got, e.strOf("SELECT reason FROM releases WHERE id = ?", id))
		}
		if main, m := remoteBranchCommit(t, repo.remote, "main"), e.strOf("SELECT candidate_commit FROM releases WHERE id = ?", id); main != m {
			t.Errorf("main = %s, want M %s", main, m)
		}
	}
}

// TestRunnerReleasePush runs both phases against an engine: the push moves
// main to M and the release ends as released; a default branch deleted or
// renamed after green CI, with after_release set, ends it once as
// push_refused, with no retry and no branch made, and the next request is
// accepted.
func TestRunnerReleasePush(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"", "deleted", "renamed"} {
		t.Run("default "+change, func(t *testing.T) {
			repo := newReleaseRepo(t)
			e := repo.env(t)
			if change != "" {
				e.setProjectSettings(`{"gate_release":"auto","land_target":"staging","after_release":"./deploy"}`)
			}
			sha := remoteBranchCommit(t, repo.remote, "staging")
			id := e.requestRelease(sha)
			e.startLandRunner(t, reviewScript(reviewApproveResult))
			if got := e.releaseMoved(id); got != "ci_wait|" {
				t.Fatalf("release = %s", got)
			}
			old := remoteBranchCommit(t, repo.remote, "main")
			m := e.strOf("SELECT candidate_commit FROM releases WHERE id = ?", id)
			switch change {
			case "deleted":
				repo.drop("main")
			case "renamed":
				repo.bare("branch", "-m", "main", "trunk")
			}
			e.pushQueued(id)
			e.waitUntil("the release to settle", func() bool { return e.strOf("SELECT state FROM releases WHERE id = ?", id) == "settled" })
			outcome, reason := e.strOf("SELECT outcome FROM releases WHERE id = ?", id), e.strOf("SELECT reason FROM releases WHERE id = ?", id)
			main := remoteBranchCommit(t, repo.remote, "main")
			if change == "" {
				if outcome != engine.ReleaseReleased || main != m {
					t.Errorf("release = %s (%s) with main at %s, want M %s", outcome, reason, main, m)
				}
			} else {
				if outcome != engine.ReleasePushRefused || main != "" || !strings.Contains(reason, "main is not on the remote; nothing was pushed") {
					t.Errorf("release = %s (%s) with main at %q", outcome, reason, main)
				}
				if change == "renamed" && remoteBranchCommit(t, repo.remote, "trunk") != old {
					t.Error("the renamed branch moved")
				}
			}
			if got := e.strOf(`SELECT COUNT(*) || '|' || (SELECT COUNT(*) FROM jobs WHERE kind = 'release') || '|' || (SELECT COUNT(*) FROM jobs WHERE kind = 'release' AND status IN ('queued', 'leased', 'running'))
				FROM events WHERE kind = 'release_settled'`); got != "1|2|0" {
				t.Errorf("settlements, release jobs and live ones = %s, want one, the two phases and none", got)
			}
			if next := e.requestRelease(sha); next == id {
				t.Error(fmt.Sprintf("the new request got release %d again", next))
			}
		})
	}
}
