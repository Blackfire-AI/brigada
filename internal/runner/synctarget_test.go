package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The tests below change land_target while a sync's merge waits at the
// push gate or while a sync runs (§7.1), over a real bare remote.

func (e *testEnv) setLandTarget(gate, target string) {
	e.t.Helper()
	e.setProjectSettings(`{"gate_push":"` + gate + `","land_target":"` + target + `"}`)
}

// pushBranch creates branch on the remote at commit.
func pushBranch(t *testing.T, clone, branch, commit string) {
	t.Helper()
	git(t, clone, "push", "-q", "origin", commit+":refs/heads/"+branch)
}

// syncRecord reads the standing record as state|target|commit.
func (e *testEnv) syncRecord() string {
	e.t.Helper()
	return e.strOf(`SELECT COALESCE(MAX(state || '|' || target_branch || '|' || merge_commit), '')
		FROM land_syncs WHERE project_id = ?`, e.project)
}

// approveReleasesNoSync approves the push and checks that the queued sync
// is the one it was, with no push job beside it.
func (e *testEnv) approveReleasesNoSync(t *testing.T, remote string, landings int) {
	t.Helper()
	before := e.queuedSync(t)
	res, err := e.eng.PushApprove(e.ctx, remote)
	if err != nil || res.Released != landings {
		t.Fatalf("PushApprove = %+v, %v; want %d landings released", res, err, landings)
	}
	if after := e.queuedSync(t); after != before {
		t.Fatalf("the approve queued sync job %d in place of %d: %s", after, before, e.strOf("SELECT prompt FROM jobs WHERE id = ?", after))
	}
}

// syncAcrossChange runs the queued sync job, leased for target from, and
// changes land_target to to while the runner pushes the merge to from's
// waiting ref. The sync it leaves for the new target is due at once, so
// the runner runs that one too. It returns the merge made for from.
func (e *testEnv) syncAcrossChange(t *testing.T, remote string, job int64, from, to string) (merge string) {
	t.Helper()
	dir := t.TempDir()
	started, goOn := filepath.Join(dir, "started"), filepath.Join(dir, "go")
	hook := filepath.Join(strings.TrimPrefix(remote, "file://"), "hooks", "pre-receive")
	if err := writeExecutable(hook, []byte(`#!/bin/sh
while read old new ref; do
	if [ "$ref" = "`+landWaitRef(from)+`" ]; then
		: > "`+started+`"
		while [ ! -e "`+goOn+`" ]; do
			[ -d "`+dir+`" ] || exit 1
			sleep 0.1
		done
	fi
done
`)); err != nil {
		t.Fatal(err)
	}
	e.withLandRunner(t, reviewScript(reviewApproveResult), func() {
		e.waitUntil("the sync to push its merge", func() bool {
			_, err := os.Stat(started)
			return err == nil
		})
		e.setLandTarget("ask", to)
		if err := os.WriteFile(goOn, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		e.waitSyncEnd(job)
		next := e.int64Of("SELECT COALESCE(MIN(id), 0) FROM jobs WHERE kind = 'sync' AND id > ?", job)
		if next == 0 {
			t.Fatal("no sync was queued for the new target")
		}
		e.waitSyncEnd(next)
	})
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	merge = remoteRefCommit(t, remote, landWaitRef(from))
	if merge == "" {
		t.Fatalf("no merge waits for %s", from)
	}
	if b := e.strOf(`SELECT COALESCE(MAX(json_extract(payload, '$.branch')), '') FROM events
		WHERE kind = 'sync_landed' AND job_id = ?`, job); b != from {
		t.Fatalf("the sync_landed event names %q, want %s", b, from)
	}
	return merge
}

// TestRunnerSyncApproveAfterTargetChange: a merge that waits for staging
// is not pushed to the branch land_target names now, though that branch
// can fast-forward to it; the next sync settles the new target.
func TestRunnerSyncApproveAfterTargetChange(t *testing.T) {
	t.Parallel()
	remote, clone, stagingHead, mainHead := behindTargetRemote(t)
	base := parentOf(t, remote, stagingHead)
	pushBranch(t, clone, "next", base)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	e.assertSyncWaits(t, remote, "before the change", askWait("merge", merge))
	if !holds(t, remote, merge, base) {
		t.Fatalf("next cannot fast-forward to %s: the case is gone", merge)
	}

	e.setLandTarget("ask", "next")
	e.approveReleasesNoSync(t, remote, 0)
	e.runSync(t, e.queuedSync(t))
	if s, n := remoteBranchCommit(t, remote, "staging"), remoteBranchCommit(t, remote, "next"); s != stagingHead || n != base {
		t.Errorf("staging = %s, next = %s; want neither moved from %s, %s", s, n, stagingHead, base)
	}
	if got, want := e.syncRecord(), "waiting|next|"+mainHead; got != want {
		t.Errorf("sync record after the next sync = %q, want %q", got, want)
	}
}

// TestRunnerSyncTargetSetBack: a waiting merge counts again once
// land_target names its target again, and the approve pushes it there.
func TestRunnerSyncTargetSetBack(t *testing.T) {
	t.Parallel()
	remote, clone, stagingHead, _ := behindTargetRemote(t)
	base := parentOf(t, remote, stagingHead)
	pushBranch(t, clone, "next", base)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	merge := remoteRefCommit(t, remote, landWaitRef("staging"))
	e.setLandTarget("ask", "next")
	e.setLandTarget("ask", "staging")
	e.assertSyncWaits(t, remote, "with the target set back", askWait("merge", merge))
	e.approveSyncLands(t, remote, merge)
	if got := remoteBranchCommit(t, remote, "next"); got != base {
		t.Errorf("next = %s, want it unmoved at %s", got, base)
	}
}

// TestRunnerSyncTargetChangeBehindLanding: a sync that runs for one
// target while land_target changes to another, on which a landing waits,
// leaves its merge to the first: the approve releases the landing alone.
func TestRunnerSyncTargetChangeBehindLanding(t *testing.T) {
	t.Parallel()
	remote, clone := currentTargetRemote(t)
	// next holds staging, so staging can fast-forward to next's merge.
	git(t, clone, "checkout", "-b", "next")
	if err := os.WriteFile(filepath.Join(clone, "next.txt"), []byte("next\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "-c", "user.name=s", "-c", "user.email=s@brigada.invalid", "commit", "-m", "next work")
	git(t, clone, "push", "origin", "next")
	nextHead := remoteBranchCommit(t, remote, "next")
	e := newSyncEnv(t, remote, "ask")
	task, commit := e.landOnStaging(t, "waiting")
	pushToMain(t, remote, "hotfix.txt", "hand merge\n")

	e.setLandTarget("ask", "next")
	merge := e.syncAcrossChange(t, remote, e.newSync(t), "next", "staging")
	if !holds(t, remote, merge, remoteBranchCommit(t, remote, "staging")) {
		t.Fatalf("staging cannot fast-forward to %s: the case is gone", merge)
	}
	if got, want := e.syncRecord(), "behind_stack|staging|"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
	sync := e.queuedSync(t)
	e.approveReleasesNoSync(t, remote, 1)
	e.withLandRunner(t, reviewScript(reviewApproveResult), func() {
		e.waitLanding(task, "pushed")
		e.waitSyncEnd(sync) // woken by the settled stack
	})
	if got := remoteBranchCommit(t, remote, "staging"); got != commit {
		t.Errorf("staging = %s, want the landing %s", got, commit)
	}
	if wait := remoteRefCommit(t, remote, landWaitRef("staging")); wait == "" || holds(t, remote, wait, merge) {
		t.Errorf("staging's waiting ref = %q, want a merge of its own without %s", wait, merge)
	}
	if got := remoteBranchCommit(t, remote, "next"); got != nextHead {
		t.Errorf("next = %s, want it unmoved at %s", got, nextHead)
	}
}

// TestRunnerSyncTargetChangeAndBack: a merge made for staging while
// land_target changed counts again once the target is staging again, after
// the other target's sync replaced its record.
func TestRunnerSyncTargetChangeAndBack(t *testing.T) {
	t.Parallel()
	remote, clone, stagingHead, mainHead := behindTargetRemote(t)
	pushBranch(t, clone, "next", parentOf(t, remote, stagingHead))
	e := newSyncEnv(t, remote, "ask")
	merge := e.syncAcrossChange(t, remote, e.newSync(t), "staging", "next")
	if got, want := e.syncRecord(), "waiting|next|"+mainHead; got != want {
		t.Fatalf("sync record after next's sync = %q, want %q", got, want)
	}
	e.setLandTarget("ask", "staging")
	// The first attempt finds next's record, the second rebuilds staging's.
	e.runSync(t, e.queuedSync(t))
	e.runSync(t, e.queuedSync(t))
	e.assertSyncWaits(t, remote, "with the target set back", askWait("merge", merge))
	e.approveSyncLands(t, remote, merge)
}

// TestRunnerSyncOtherTargetsWaitUnderAuto: a merge that waits for staging
// does not hold the merge of a new target at ask once the gate is auto.
func TestRunnerSyncOtherTargetsWaitUnderAuto(t *testing.T) {
	t.Parallel()
	remote, clone, stagingHead, mainHead := behindTargetRemote(t)
	pushBranch(t, clone, "next", mainHead)
	e := newSyncEnv(t, remote, "ask")
	e.runSync(t, e.newSync(t))
	e.setLandTarget("ask", "next")
	e.runSync(t, e.queuedSync(t))
	if got, want := e.syncRecord(), "current|next|"; got != want {
		t.Fatalf("sync record = %q, want %q", got, want)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'sync_pushed'"); n != 0 {
		t.Errorf("sync_pushed events = %d, want none", n)
	}
	e.setLandTarget(engine.GateAuto, "next")
	head := pushToMain(t, remote, "later.txt", "later\n")
	e.runSync(t, e.newSync(t))
	if got := remoteBranchCommit(t, remote, "next"); got != head {
		t.Errorf("next = %s, want main's head %s pushed unasked", got, head)
	}
	if got := remoteBranchCommit(t, remote, "staging"); got != stagingHead {
		t.Errorf("staging = %s, want it unmoved at %s", got, stagingHead)
	}
}
