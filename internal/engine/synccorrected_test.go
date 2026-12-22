package engine

import (
	"strings"
	"testing"
)

// The waiting ref after a corrected default branch (§7.1): a cancelled
// attempt's late push can leave the old branch's merge on it.

const (
	oldMergeWaits  = `{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"waiting","default_head":"def","target_head":"tgt"}`
	syncBehindAns  = `{"outcome":"behind stack","behind":3,"default_head":"def2","target_head":"tgt"}`
	refPushRefused = "push the sync merge to the waiting ref of brigada/landed: ! [rejected] (non-fast-forward)"
)

// leaseDueSync leases the queued sync whatever its backoff.
func (e *env) leaseDueSync() *LeaseGrant {
	e.t.Helper()
	e.exec("UPDATE jobs SET not_before = NULL WHERE kind = 'sync' AND status = 'queued'")
	g := e.leaseGit(e.runner1)
	if g == nil || g.Kind != KindSync {
		e.t.Fatalf("sync grant = %+v", g)
	}
	return g
}

func (e *env) completeOK(g *LeaseGrant, c Completion) {
	e.t.Helper()
	if ans := e.complete(g, c); ans != AnsOK {
		e.t.Fatalf("complete job %d: %s", g.JobID, ans)
	}
}

// dropThenRefused is the fresh sync that dropped the waiting ref and then
// had its own push to it refused by the old runner's late one.
func (e *env) dropThenRefused() {
	e.t.Helper()
	e.completeOK(e.leaseDueSync(), Completion{Error: refPushRefused, StaleDropped: "brigada/landed"})
}

func (e *env) waitingRecords() int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM land_syncs WHERE state = 'waiting'")
}

// TestSyncAfterCorrectionNeverRebuildsTheOldMerge: the old branch's merge
// was recorded as waiting and is on the ref again after the correction:
// the record is not rebuilt, nothing offers it, and the ref is marked.
func TestSyncAfterCorrectionNeverRebuildsTheOldMerge(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	e.runSyncAttempt(oldMergeWaits)
	e.correct("main", "master")
	e.dropThenRefused()
	e.runSyncAttempt(syncBehindAns)

	if n := e.waitingRecords(); n != 0 {
		t.Errorf("waiting sync records = %d, want the old merge off the record", n)
	}
	for _, it := range e.syncNeedsYou() {
		if strings.Contains(it.Reason, "m1") {
			t.Errorf("needs-you = %+v, want no line naming the old merge", it)
		}
	}
	if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
		t.Fatalf("push approve: %v", err)
	}
	if g := e.leaseDueSync(); g.Push || !g.DropWaitingRef {
		t.Errorf("next grant = %+v, want a full attempt with the drop", g)
	}
}

// TestSyncAfterCorrectionDropsAnUnrecordedRef: with no earlier sync merge
// on record, the late push on the ref does not hold the landings for good.
func TestSyncAfterCorrectionDropsAnUnrecordedRef(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.correct("main", "master")
	e.dropThenRefused()
	e.runSyncAttempt(syncBehindAns)

	g := e.leaseDueSync()
	if !g.DropWaitingRef {
		t.Fatalf("next grant = %+v, want the drop", g)
	}
	e.completeOK(g, Completion{Result: `{"outcome":"current"}`, StaleDropped: "brigada/landed"})
	if l := e.leaseGit(author); l == nil || l.Kind != KindLand {
		t.Fatalf("grant after the current sync = %+v, want the landing", l)
	}
}

// TestSyncAfterCorrectionFreesALostLanding: a landing whose lease was lost
// may have left its squash on the ref unrecorded. The ref is dropped and
// the queued land job makes the landing again.
func TestSyncAfterCorrectionFreesALostLanding(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.runSyncAttempt(`{"outcome":"current"}`)
	land := e.leaseGit(author)
	if land == nil || land.Kind != KindLand {
		t.Fatalf("land grant = %+v", land)
	}
	e.correct("main", "master")
	e.expireLease() // the land runner is lost; its job queues again
	e.runSyncAttempt(syncBehindAns)

	if n := e.staleMarks("brigada/landed"); n != 1 {
		t.Fatalf("stale marks = %d, want 1", n)
	}
	g := e.leaseDueSync()
	if !g.DropWaitingRef {
		t.Fatalf("next grant = %+v, want the drop", g)
	}
	e.completeOK(g, Completion{Result: `{"outcome":"current"}`, StaleDropped: "brigada/landed"})
	again := e.leaseGit(author)
	if again == nil || again.Kind != KindLand || again.JobID != land.JobID {
		t.Fatalf("grant after the drop = %+v, want the queued land job %d", again, land.JobID)
	}
}

// TestSyncAfterCorrectionRefusesALateReport: the lost land runner comes
// back after the ref was marked and reports the squash that was on it. It
// is answered lost, so no landing waits with a commit the drop took away,
// and the queued job makes the landing again.
func TestSyncAfterCorrectionRefusesALateReport(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.runSyncAttempt(`{"outcome":"current"}`)
	land := e.leaseGit(author)
	if land == nil || land.Kind != KindLand {
		t.Fatalf("land grant = %+v", land)
	}
	e.correct("main", "master")
	e.expireLease()
	e.runSyncAttempt(syncBehindAns)
	e.completeOK(e.leaseDueSync(), Completion{Result: `{"outcome":"current"}`, StaleDropped: "brigada/landed"})

	if ans := e.complete(land, Completion{Result: `{"target_branch":"brigada/landed","commit":"abc123","check_passed":true,"pushed":"waiting"}`}); ans != AnsLost {
		t.Errorf("the late report = %s, want %s", ans, AnsLost)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landings of the task = %d, want none with the dropped commit", n)
	}
	if again := e.leaseGit(author); again == nil || again.Kind != KindLand || again.JobID != land.JobID {
		t.Errorf("grant after the late report = %+v, want the queued land job %d", again, land.JobID)
	}
}

// TestSyncAfterCorrectionLeavesAnInFlightLandingsRef: while a land job is
// leased the ref may hold its unreported squash: nothing is marked, the
// old merge is still not rebuilt, and the landing it then records stays.
func TestSyncAfterCorrectionLeavesAnInFlightLandingsRef(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	e.runSyncAttempt(oldMergeWaits)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.correct("main", "master")
	e.dropThenRefused()
	// An earlier landing waits, so a sync queues behind it and the next
	// landing leases while a sync runs.
	stack := seededDep(e, taskDone, "brigada/landed", "waiting")
	e.runSyncAttempt(syncBehindAns)
	running := e.leaseDueSync()
	e.runToDone(author, reviewer)
	land := e.leaseGit(author)
	if land == nil || land.Kind != KindLand {
		t.Fatalf("land grant behind the stack = %+v", land)
	}
	e.exec("DELETE FROM landings WHERE task_id = ?", stack) // the stack settles
	e.completeOK(running, Completion{Result: syncBehindAns})

	if n := e.staleMarks("brigada/landed"); n != 0 {
		t.Errorf("stale marks = %d, want none while a landing is in flight", n)
	}
	if n := e.waitingRecords(); n != 0 {
		t.Errorf("waiting sync records = %d, want the old merge off the record", n)
	}

	e.completeOK(land, Completion{Result: `{"target_branch":"brigada/landed","commit":"abc123","check_passed":true,"pushed":"waiting"}`})
	e.runSyncAttempt(syncBehindAns)
	if n := e.staleMarks("brigada/landed"); n != 0 {
		t.Errorf("stale marks = %d, want none on a ref a landing waits on", n)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ? AND pushed = 'waiting'", e.task); n != 1 {
		t.Errorf("waiting landings of the task = %d, want it kept on record", n)
	}
}

// TestSyncAfterCorrectionGuards: a merge made since the correction is
// still rebuilt when its record is lost, and a ref a landing waits on is
// never marked. TestSyncLostWaitRebuild covers the rebuild with no
// correction.
func TestSyncAfterCorrectionGuards(t *testing.T) {
	t.Run("a lost record of the corrected branch", func(t *testing.T) {
		e := landTargetEnv(t)
		e.set(map[string]string{SettingGatePush: GateAsk})
		e.queueSync()
		e.correct("main", "master")
		e.runSyncAttempt(strings.Replace(oldMergeWaits, "m1", "m2", 1))
		e.exec("DELETE FROM land_syncs")
		e.runSyncAttempt(syncBehindAns)
		if got := e.str("SELECT state || ' ' || default_branch || ' ' || merge_commit FROM land_syncs"); got != "waiting master m2" {
			t.Errorf("sync record = %q, want m2 of master rebuilt", got)
		}
		if n := e.staleMarks("brigada/landed"); n != 0 {
			t.Errorf("stale marks = %d, want none", n)
		}
	})
	t.Run("a landing waits", func(t *testing.T) {
		e := landTargetEnv(t)
		e.set(map[string]string{SettingGatePush: GateAsk})
		e.queueSync()
		e.correct("main", "master")
		e.dropThenRefused()
		seededDep(e, taskDone, "brigada/landed", "waiting")
		e.runSyncAttempt(syncBehindAns)
		if got := e.str("SELECT state FROM land_syncs"); got != syncStateBehindStack {
			t.Errorf("sync state = %q, want %s", got, syncStateBehindStack)
		}
		if n := e.staleMarks("brigada/landed"); n != 0 {
			t.Errorf("stale marks = %d, want none", n)
		}
	})
}
