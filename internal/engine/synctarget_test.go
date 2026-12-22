package engine

import (
	"strings"
	"testing"
)

// The tests below change land_target around the land-target sync (§7.1):
// a sync's record counts only while its target is the project's land
// target, and a completion is recorded under the names of its lease.

const (
	syncTargetA = "brigada/landed" // landTargetEnv's
	syncTargetB = "brigada/next"
	waitingM1   = `{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"waiting","default_head":"def","target_head":"tgt"}`
)

// syncTargetEnv is a project that lands on syncTargetA under ask.
func syncTargetEnv(t *testing.T) *env {
	t.Helper()
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	return e
}

func (e *env) setLandTarget(target string) {
	e.t.Helper()
	e.set(map[string]string{SettingLandTarget: target})
}

// leaseSync leases the project's sync, submitted when none is queued,
// whatever its backoff.
func (e *env) leaseSync() *LeaseGrant {
	e.t.Helper()
	if e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status = 'queued'") == 0 {
		e.submit(SubmitParams{Key: syncKey(e.project), ProjectID: e.project, Kind: KindSync, Mode: ModeFresh, Labels: []string{"git"}})
	}
	e.exec("UPDATE jobs SET not_before = NULL WHERE kind = 'sync' AND status = 'queued'")
	g := e.leaseGit(e.runner1)
	if g == nil || g.Kind != KindSync {
		e.t.Fatalf("sync grant = %+v", g)
	}
	return g
}

func (e *env) completeSync(g *LeaseGrant, c Completion) {
	e.t.Helper()
	if ans := e.complete(g, c); ans != AnsOK {
		e.t.Fatalf("complete the sync: %s", ans)
	}
}

// syncRec reads the standing record as state|target|default|commit.
func (e *env) syncRec() string {
	e.t.Helper()
	return e.str(`SELECT COALESCE(MAX(state || '|' || target_branch || '|' || default_branch || '|' || merge_commit), '')
		FROM land_syncs WHERE project_id = ?`, e.project)
}

// wantNoSyncRelease approves the push and checks that it released no sync:
// nothing cancelled or queued, no push_approved event.
func (e *env) wantNoSyncRelease() {
	e.t.Helper()
	const jobs = "SELECT COALESCE(GROUP_CONCAT(id || ':' || status || ':' || prompt, ' '), '') FROM jobs WHERE kind = 'sync'"
	before := e.str(jobs)
	res, err := e.eng.PushApprove(e.ctx, envRepo)
	if err != nil || res.Released != 0 {
		e.t.Fatalf("PushApprove = %+v, %v; want nothing released", res, err)
	}
	if after := e.str(jobs); after != before {
		e.t.Errorf("the approve changed the sync jobs: %q, want %q", after, before)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evPushApproved); n != 0 {
		e.t.Errorf("push_approved events = %d, want none", n)
	}
}

func (e *env) wantNoSyncLine() {
	e.t.Helper()
	if items := e.syncNeedsYou(); len(items) != 0 {
		e.t.Errorf("sync needs-you = %+v, want none", items)
	}
}

// TestSyncWaitingMergeOfClearedTarget: a merge that waits for a target the
// project no longer syncs has no needs-you line and no approve releases it.
func TestSyncWaitingMergeOfClearedTarget(t *testing.T) {
	for name, target := range map[string]string{"cleared": "", "the default branch": "main"} {
		t.Run(name, func(t *testing.T) {
			e := syncTargetEnv(t)
			e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
			e.setLandTarget(target)
			e.wantNoSyncLine()
			e.wantNoSyncRelease()
			if got, want := e.syncRec(), "waiting|"+syncTargetA+"|main|m1"; got != want {
				t.Errorf("sync record = %q, want it kept as %q", got, want)
			}
		})
	}
}

// TestSyncApprovedPushOfChangedTarget: an approved push whose target was
// changed before the lease is leased as a full attempt for the new target,
// and completes as one.
func TestSyncApprovedPushOfChangedTarget(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
	if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
		t.Fatalf("push approve: %v", err)
	}
	e.setLandTarget(syncTargetB)
	g := e.leaseSync()
	if g.Push || g.LandCommit != "" || g.LandTarget != syncTargetB || g.GatePush != GateAsk {
		t.Fatalf("grant = push %v, commit %q, target %q, gate %q; want a full attempt for %s", g.Push, g.LandCommit, g.LandTarget, g.GatePush, syncTargetB)
	}
	e.completeSync(g, Completion{Result: `{"outcome":"merged","behind":1,"merge_commit":"m2","pushed":"waiting"}`})
	if got, want := e.syncRec(), "waiting|"+syncTargetB+"|main|m2"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
	if p, _ := e.eventPayloadOf(evSyncLanded); p.Branch != syncTargetB || p.Commit != "m2" {
		t.Errorf("sync_landed event = %+v, want m2 on %s", p, syncTargetB)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evSyncPushed); n != 0 {
		t.Errorf("sync_pushed events = %d, want none", n)
	}
}

// TestSyncApprovedPushOfRestoredTarget: the approved push goes through
// when the target is set back before the lease, and a push lease that was
// given back keeps its mark.
func TestSyncApprovedPushOfRestoredTarget(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
	if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
		t.Fatalf("push approve: %v", err)
	}
	e.setLandTarget(syncTargetB)
	e.setLandTarget(syncTargetA)
	for _, when := range []string{"first", "second"} {
		g := e.leaseSync()
		if !g.Push || g.LandCommit != "m1" || g.LandTarget != syncTargetA {
			t.Fatalf("%s grant = %+v, want the push of m1 to %s", when, g, syncTargetA)
		}
		if when == "first" {
			if ans, err := e.eng.ReleaseCut(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID, "cut"); err != nil || ans != AnsOK {
				t.Fatalf("release = %s, %v", ans, err)
			}
			continue
		}
		e.completeSync(g, Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`})
	}
	if got, want := e.syncRec(), "current|"+syncTargetA+"|main|m1"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
}

// TestSyncConflictOfChangedTarget: a conflict's needs-you line stands
// while its target is the land target, and only then.
func TestSyncConflictOfChangedTarget(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: `{"outcome":"conflict","behind":3,"conflict_files":["a.go"]}`})
	wantLine := func(when string) {
		t.Helper()
		if items := e.syncNeedsYou(); len(items) != 1 || items[0].State != syncStateConflict || !strings.Contains(items[0].Reason, "merge main into "+syncTargetA+" by hand") {
			t.Fatalf("%s: sync needs-you = %+v, want the conflict", when, items)
		}
	}
	wantLine("with the target unchanged")
	for _, target := range []string{syncTargetB, "", "main"} {
		e.setLandTarget(target)
		e.wantNoSyncLine()
	}
	e.setLandTarget(syncTargetA)
	wantLine("with the target set back")
}

// TestSyncCompletesAfterTargetChange: a sync leased for one target that
// completes after land_target names another is recorded under the target
// it was leased for, and one full attempt for the new target is due at
// once, whatever the outcome.
func TestSyncCompletesAfterTargetChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		push  bool // the sync that runs is the push of an approved m1
		c     Completion
		rec   string // the record's state and commit, "" for none
		event string
	}{
		{"merged and waiting", false, Completion{Result: waitingM1}, "waiting m1", evSyncLanded},
		{"current", false, Completion{Result: `{"outcome":"current"}`}, "current ", evSyncCurrent},
		{"merged and pushed", false, Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`}, "current m1", evSyncCurrent},
		{"an approved push", true, Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`}, "current m1", evSyncPushed},
		{"a conflict", false, Completion{Result: `{"outcome":"conflict","behind":1,"conflict_files":["a.go"]}`}, "conflict ", evSyncConflict},
		{"behind the stack", false, Completion{Result: `{"outcome":"behind stack","behind":1}`}, "behind_stack ", evSyncBehindStack},
		{"an error", false, unreachable, "", ""},
		{"a refused push", true, Completion{Error: "! [rejected] (non-fast-forward)"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := syncTargetEnv(t)
			if tc.push {
				e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
				if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
					t.Fatalf("push approve: %v", err)
				}
			}
			g := e.leaseSync()
			if g.LandTarget != syncTargetA || g.Push != tc.push {
				t.Fatalf("grant = target %q, push %v; want %s, %v", g.LandTarget, g.Push, syncTargetA, tc.push)
			}
			e.setLandTarget(syncTargetB)
			e.completeSync(g, tc.c)

			want := ""
			if state, commit, ok := strings.Cut(tc.rec, " "); ok {
				want = state + "|" + syncTargetA + "|main|" + commit
			}
			if got := e.syncRec(); got != want {
				t.Errorf("sync record = %q, want %q", got, want)
			}
			if tc.event != "" {
				if p, ok := e.eventPayloadOf(tc.event); !ok || p.Branch != syncTargetA {
					t.Errorf("%s event = %+v (%t), want it on %s", tc.event, p, ok, syncTargetA)
				}
			}
			e.wantNoSyncLine()
			if !tc.push { // its own approve left an event and a job
				e.wantNoSyncRelease()
			}
			if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status IN ('queued','leased','running')"); n != 1 {
				t.Fatalf("live syncs = %d, want one for the new target", n)
			}
			if nb := e.queuedSyncNotBefore(); nb != "" {
				t.Errorf("the sync for the new target waits until %s, want it due at once", nb)
			}
			next := e.leaseGit(e.runner1)
			if next == nil || next.Kind != KindSync || next.Push || next.LandTarget != syncTargetB {
				t.Errorf("next grant = %+v, want a full attempt for %s", next, syncTargetB)
			}
		})
	}
}

// TestSyncCompletesAfterDefaultBranchChange: the default branch the lease
// named is recorded too, and its change queues the attempt as well.
func TestSyncCompletesAfterDefaultBranchChange(t *testing.T) {
	e := syncTargetEnv(t)
	g := e.leaseSync()
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	e.completeSync(g, Completion{Result: `{"outcome":"current"}`})
	if got, want := e.syncRec(), "current|"+syncTargetA+"|main|"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
	if next := e.leaseGit(e.runner1); next == nil || next.Kind != KindSync || next.DefaultBranch != "trunk" {
		t.Errorf("next grant = %+v, want a sync from trunk", next)
	}
}

// TestSyncLeasedWithoutNamesUsesPresentSettings: a job an earlier version
// leased carries no names; its completion is recorded under the present
// settings and queues nothing more.
func TestSyncLeasedWithoutNamesUsesPresentSettings(t *testing.T) {
	e := syncTargetEnv(t)
	g := e.leaseSync()
	e.exec("UPDATE jobs SET prompt = '' WHERE id = ?", g.JobID)
	e.setLandTarget(syncTargetB)
	e.completeSync(g, Completion{Result: `{"outcome":"current"}`})
	if got, want := e.syncRec(), "current|"+syncTargetB+"|main|"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status = 'queued'"); n != 0 {
		t.Errorf("queued syncs = %d, want none", n)
	}
}

// TestSyncCurrentKeepsOtherTargetsWait: a sync that finds the new target
// current records no push of the merge that waits for the old one, and the
// old one's wait does not hold the new target's merge at ask under auto.
func TestSyncCurrentKeepsOtherTargetsWait(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
	e.setLandTarget(syncTargetB)
	e.completeSync(e.leaseSync(), Completion{Result: `{"outcome":"current"}`})
	if p, ok := e.eventPayloadOf(evSyncPushed); ok {
		t.Errorf("sync_pushed event = %+v, want none: nothing pushed m1", p)
	}
	e.set(map[string]string{SettingGatePush: GateAuto})
	g := e.leaseSync()
	if g.LandTarget != syncTargetB || g.GatePush != GateAuto {
		t.Fatalf("grant = target %q, gate %q; want %s under auto", g.LandTarget, g.GatePush, syncTargetB)
	}
	e.completeSync(g, Completion{Result: `{"outcome":"merged","merge_commit":"m2","pushed":"pushed"}`})
	if got, want := e.syncRec(), "current|"+syncTargetB+"|main|m2"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
	// m1 was never pushed, so the old target still asks.
	e.setLandTarget(syncTargetA)
	if g := e.leaseSync(); g.LandTarget != syncTargetA || g.GatePush != GateAsk {
		t.Errorf("grant = target %q, gate %q; want %s at ask", g.LandTarget, g.GatePush, syncTargetA)
	}
}
