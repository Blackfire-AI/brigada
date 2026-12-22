package engine

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

// The unrecorded waiting ref and a recovered store (§7.1, §6.4): the
// recovery may have lost the record of a landing that waits on the ref, so
// a sync marks nothing until one has made a merge since.

// recovered runs the last step of a recover and waits the dispatch hold
// out.
func (e *env) recovered() {
	e.t.Helper()
	if _, err := e.eng.MarkRecovered(e.ctx); err != nil {
		e.t.Fatalf("mark recovered: %v", err)
	}
	e.clock.Advance(e.eng.LeaseTTL() + time.Second)
}

// wantMarks runs two attempts that end behind the stack and checks the
// stale marks on target after them.
func (e *env) wantMarks(target string, want int64) {
	e.t.Helper()
	for range 2 {
		e.runSyncAttempt(syncBehindAns)
	}
	if n := e.staleMarks(target); n != want {
		e.t.Errorf("stale marks on %s = %d, want %d", target, n, want)
	}
	if got := e.str("SELECT state FROM land_syncs WHERE project_id = ?", e.project); got != syncStateBehindStack {
		e.t.Errorf("sync state = %q, want %s", got, syncStateBehindStack)
	}
}

// TestSyncMarksAnUnrecordedRef: the ref is marked by the attempt that
// asked for a lost merge to rebuild and found none, so not by one that
// starts from a record of another state.
func TestSyncMarksAnUnrecordedRef(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	e.runSyncAttempt(`{"outcome":"conflict","behind":1,"conflict_files":["a.txt"]}`)
	e.runSyncAttempt(syncBehindAns)
	if n := e.staleMarks("brigada/landed"); n != 0 {
		t.Errorf("stale marks after the attempt that did not ask = %d, want 0", n)
	}
	e.runSyncAttempt(syncBehindAns)
	if n := e.staleMarks("brigada/landed"); n != 1 {
		t.Errorf("stale marks after the attempt that asked = %d, want 1", n)
	}
	if g := e.leaseDueSync(); !g.DropWaitingRef {
		t.Errorf("next grant = %+v, want the drop", g)
	}
}

// TestSyncPushedKeepsTheRecoveryGuard: a waiting merge the snapshot held
// is found on the target after the recovery. None of the ways that records
// it looks at what is on the ref now, so nothing is marked.
func TestSyncPushedKeepsTheRecoveryGuard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pushed func(e *env)
	}{
		{"an attempt finds the target current", func(e *env) {
			e.runSyncAttempt(`{"outcome":"current"}`)
		}},
		{"an approved push", func(e *env) {
			if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
				e.t.Fatalf("push approve: %v", err)
			}
			e.runSyncAttempt(`{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`)
		}},
		{"the trailer scan", func(e *env) {
			if err := e.eng.RecordSync(e.ctx, envRepo, "brigada/landed", []SyncCommit{{Commit: "m1", Default: "main", Head: "def"}}); err != nil {
				e.t.Fatalf("record the sync: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := landTargetEnv(t)
			e.set(map[string]string{SettingGatePush: GateAsk})
			e.runSyncAttempt(oldMergeWaits)
			e.recovered()
			tc.pushed(e)
			if p, ok := e.eventPayloadOf(evSyncPushed); !ok || p.Commit != "m1" {
				t.Fatalf("sync_pushed = %+v (%v), want m1", p, ok)
			}
			e.wantMarks("brigada/landed", 0)
			e.wantMarks("brigada/landed", 0)
		})
	}
}

// TestSyncMergeLiftsTheRecoveryGuard: a sync that made a merge or a
// fast-forward since the latest recovery compared the ref with the target
// first, so from then on a ref that holds nothing recorded is marked.
func TestSyncMergeLiftsTheRecoveryGuard(t *testing.T) {
	waits := func(e *env) {
		e.set(map[string]string{SettingGatePush: GateAsk})
		e.runSyncAttempt(oldMergeWaits)
		if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
			e.t.Fatalf("push approve: %v", err)
		}
		e.runSyncAttempt(`{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`)
	}
	pushes := func(result string) func(e *env) {
		return func(e *env) {
			e.set(map[string]string{SettingGatePush: GateAuto})
			e.runSyncAttempt(result)
			if p, ok := e.eventPayloadOf(evSyncCurrent); !ok || p.Commit != "m1" {
				e.t.Fatalf("sync_current = %+v (%v), want it to name m1", p, ok)
			}
			e.set(map[string]string{SettingGatePush: GateAsk})
		}
	}
	const merged = `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`
	for _, tc := range []struct {
		name  string
		steps func(e *env)
		marks int64
	}{
		{"never recovered", func(*env) {}, 1},
		{"nothing since", func(e *env) { e.recovered() }, 0},
		{"a merge that waited", func(e *env) { e.recovered(); waits(e) }, 1},
		{"a merge pushed under auto", func(e *env) { e.recovered(); pushes(merged)(e) }, 1},
		{"a fast-forward pushed under auto", func(e *env) {
			e.recovered()
			pushes(strings.Replace(merged, "merged", syncOutcomeFastForwarded, 1))(e)
		}, 1},
		{"merges before the recovery alone", func(e *env) { waits(e); pushes(merged)(e); e.recovered() }, 0},
		{"a merge before the latest recovery", func(e *env) { e.recovered(); waits(e); e.recovered() }, 0},
		{"a merge before a later interrupted recovery", func(e *env) { e.recovered(); waits(e); e.planRecovered(e.project) }, 0},
		{"a merge for another target", func(e *env) {
			e.recovered()
			e.set(map[string]string{SettingLandTarget: "brigada/other"})
			pushes(merged)(e)
			e.set(map[string]string{SettingLandTarget: "brigada/landed"})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := landTargetEnv(t)
			e.set(map[string]string{SettingGatePush: GateAsk})
			tc.steps(e)
			e.wantMarks("brigada/landed", tc.marks)
		})
	}
}

// planRecovered writes the event a recover leaves with each plan it
// rebuilds or updates, as applyPlanFileTx does, and no store_recovered.
func (e *env) planRecovered(project int64) {
	e.t.Helper()
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		_, err := appendEventTx(tx, evPlanRecovered, project, 0, 0,
			eventPayload{Plan: e.plan, Status: PlanRebuilt, Count: 1}, e.clock.Now())
		return err
	}); err != nil {
		e.t.Fatalf("append plan_recovered: %v", err)
	}
}

// TestSyncInterruptedRecoveryHoldsTheGuard: a recover killed before its
// last step leaves the plans it applied, each with its plan_recovered, and
// no store_recovered. The guard stands for those plans' project, until a
// sync of it made a merge, and for no other project.
func TestSyncInterruptedRecoveryHoldsTheGuard(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := landTargetEnv(t)
		e.set(map[string]string{SettingGatePush: GateAsk})
		return e
	}
	t.Run("a plan of this project", func(t *testing.T) {
		e := setup(t)
		e.planRecovered(e.project)
		e.wantMarks("brigada/landed", 0)
		e.runSyncAttempt(strings.Replace(oldMergeWaits, "m1", "m2", 1))
		e.wantLastSyncEvent(evSyncLanded)
		if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
			t.Fatalf("push approve: %v", err)
		}
		e.runSyncAttempt(`{"outcome":"merged","merge_commit":"m2","pushed":"pushed"}`)
		e.wantMarks("brigada/landed", 1)
	})
	t.Run("a plan of another project", func(t *testing.T) {
		e := setup(t)
		e.exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://forge.example/other.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, seedTS, seedTS)
		e.planRecovered(e.int("SELECT MAX(id) FROM projects"))
		e.wantMarks("brigada/landed", 1)
	})
}
