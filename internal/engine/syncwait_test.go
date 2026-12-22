package engine

import "testing"

// TestSyncLostWaitRebuild: an attempt that finds the waiting ref ahead of
// the target, with no record of a waiting merge, rebuilds the record only
// from a merge that still waits on that target with no landing on the ref
// (§7.1); in every other case the sync is behind the stack.
func TestSyncLostWaitRebuild(t *testing.T) {
	const landed = `{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"waiting","default_head":"def","target_head":"tgt"}`
	for _, tc := range []struct {
		name    string
		after   func(e *env) // what happens once m1 waits
		rebuilt bool
	}{
		{"the merge still waits", func(*env) {}, true},
		{"the last event is sync_pushed", func(e *env) {
			if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
				e.t.Fatalf("push approve: %v", err)
			}
			e.runSyncAttempt(`{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`)
			e.wantLastSyncEvent(evSyncPushed)
		}, false},
		{"the last event is sync_current", func(e *env) {
			e.runSyncAttempt(`{"outcome":"current"}`)
			e.wantLastSyncEvent(evSyncCurrent)
		}, false},
		{"the last sync_landed names another target", func(e *env) {
			e.set(map[string]string{SettingLandTarget: "brigada/other"})
		}, false},
		{"a landing waits under ask", func(e *env) {
			seededDep(e, taskDone, "brigada/landed", "waiting")
		}, false},
		{"a landing waits under never", func(e *env) {
			seededDep(e, taskDone, "brigada/landed", "local")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := landTargetEnv(t)
			e.set(map[string]string{SettingGatePush: GateAsk})
			e.runSyncAttempt(landed)
			e.wantLastSyncEvent(evSyncLanded)
			tc.after(e)
			e.exec("DELETE FROM land_syncs WHERE project_id = ?", e.project)
			e.runSyncAttempt(`{"outcome":"behind stack","behind":3,"default_head":"def2","target_head":"tgt"}`)

			want := "behind_stack|3|def2|tgt||"
			if tc.rebuilt {
				want = "waiting|2|def|tgt|m1|waiting"
			}
			got := e.str(`SELECT state || '|' || behind || '|' || default_head || '|' || target_head || '|' || merge_commit || '|' || pushed
				FROM land_syncs WHERE project_id = ?`, e.project)
			if got != want {
				t.Errorf("sync record = %q, want %q", got, want)
			}
		})
	}
}

// runSyncAttempt runs the project's sync, submitted when none is queued,
// and completes it with the runner's record.
func (e *env) runSyncAttempt(result string) {
	e.t.Helper()
	if e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status = 'queued'") == 0 {
		e.submit(SubmitParams{Key: syncKey(e.project), ProjectID: e.project, Kind: KindSync, Mode: ModeFresh, Labels: []string{"git"}})
	}
	e.exec("UPDATE jobs SET not_before = NULL WHERE kind = 'sync' AND status = 'queued'")
	g := e.leaseGit(e.runner1)
	if g == nil || g.Kind != KindSync {
		e.t.Fatalf("sync grant = %+v", g)
	}
	if ans := e.complete(g, Completion{Result: result}); ans != AnsOK {
		e.t.Fatalf("complete the sync: %s", ans)
	}
}

func (e *env) wantLastSyncEvent(kind string) {
	e.t.Helper()
	if got := e.str("SELECT kind FROM events WHERE kind IN (?, ?, ?) ORDER BY id DESC LIMIT 1",
		evSyncLanded, evSyncPushed, evSyncCurrent); got != kind {
		e.t.Fatalf("last sync event = %q, want %s", got, kind)
	}
}
