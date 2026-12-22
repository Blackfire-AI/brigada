package engine

import "testing"

// The tests below keep a waiting or conflicting record standing across a
// raw default_branch change, as an earlier version's store or a recovery can.

func TestSyncNeedsYouOfChangedDefaultBranch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
		state  string
	}{
		{"waiting", waitingM1, syncStateWaiting},
		{"conflicting", `{"outcome":"conflict","behind":3,"conflict_files":["a.go"]}`, syncStateConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := syncTargetEnv(t)
			e.completeSync(e.leaseSync(), Completion{Result: tc.result})
			if items := e.syncNeedsYou(); len(items) != 1 || items[0].State != tc.state {
				t.Fatalf("sync needs-you = %+v, want the %s record", items, tc.state)
			}
			e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
			e.wantNoSyncLine()
			e.exec("UPDATE projects SET default_branch = 'main' WHERE id = ?", e.project)
			if items := e.syncNeedsYou(); len(items) != 1 || items[0].State != tc.state {
				t.Errorf("sync needs-you with the default set back = %+v, want the %s record", items, tc.state)
			}
		})
	}
}

func TestSyncPushApproveOfChangedDefaultBranch(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	e.wantNoSyncRelease()
	if got, want := e.syncRec(), "waiting|"+syncTargetA+"|main|m1"; got != want {
		t.Fatalf("sync record = %q, want it kept as %q", got, want)
	}
	e.exec("UPDATE projects SET default_branch = 'main' WHERE id = ?", e.project)
	if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
		t.Fatalf("PushApprove with the default set back: %v", err)
	}
	g := e.leaseSync()
	if !g.Push || g.LandCommit != "m1" || g.DefaultBranch != "main" {
		t.Errorf("grant = %+v, want the push of m1 from main", g)
	}
}

func TestSyncRecordSyncOfChangedDefaultBranch(t *testing.T) {
	e := syncTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateNever})
	const localMerge = `{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"local","push_cmd":"git push","default_head":"def-head"}`
	e.completeSync(e.leaseSync(), Completion{Result: localMerge})
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	live := e.int("SELECT id FROM jobs WHERE kind = 'sync' AND status = 'queued'")
	before := e.str("SELECT status FROM jobs WHERE id = ?", live)
	commit := SyncCommit{Commit: "m1", Default: "main", Head: "def-head"}
	if err := e.eng.RecordSync(e.ctx, envRepo, syncTargetA, []SyncCommit{commit}); err != nil {
		t.Fatal(err)
	}
	if got, want := e.syncRec(), "waiting|"+syncTargetA+"|main|m1"; got != want {
		t.Errorf("sync record after the old-default trailer = %q, want %q", got, want)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", live); got != before {
		t.Errorf("live sync status = %q, want %q after the old-default trailer", got, before)
	}

	e.exec("UPDATE projects SET default_branch = 'main' WHERE id = ?", e.project)
	if err := e.eng.RecordSync(e.ctx, envRepo, syncTargetA, []SyncCommit{commit}); err != nil {
		t.Fatal(err)
	}
	if got, want := e.syncRec(), "current|"+syncTargetA+"|main|m1"; got != want {
		t.Errorf("sync record after the present-default trailer = %q, want %q", got, want)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", live); got != statusCancelled {
		t.Errorf("live sync status = %q, want cancelled after the present-default trailer", got)
	}
}

func TestSyncCurrentKeepsOtherDefaultsWait(t *testing.T) {
	e := syncTargetEnv(t)
	e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	g := e.leaseSync()
	if g.DefaultBranch != "trunk" {
		t.Fatalf("grant = %+v, want a sync from trunk", g)
	}
	e.completeSync(g, Completion{Result: `{"outcome":"current"}`})
	if p, ok := e.eventPayloadOf(evSyncPushed); ok {
		t.Errorf("sync_pushed event = %+v, want none: nothing pushed m1", p)
	}
	if got, want := e.syncRec(), "current|"+syncTargetA+"|trunk|"; got != want {
		t.Errorf("sync record = %q, want %q", got, want)
	}
}

func TestSyncLostWaitUsesMergeLeaseDefault(t *testing.T) {
	e := syncTargetEnv(t)
	maker := e.leaseSync()
	e.completeSync(maker, Completion{Result: waitingM1})
	completing := e.leaseSync()
	if completing.DefaultBranch != "main" {
		t.Fatalf("completing grant = %+v, want main", completing)
	}
	e.exec("DELETE FROM land_syncs WHERE project_id = ?", e.project)
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	e.completeSync(completing, Completion{Result: `{"outcome":"behind stack","behind":3}`})
	if got, want := e.syncRec(), "waiting|"+syncTargetA+"|main|m1"; got != want {
		t.Errorf("rebuilt sync record = %q, want the merge lease's %q", got, want)
	}
	if n := e.staleMarks(syncTargetA); n != 0 {
		t.Errorf("stale marks = %d, want none while the completing lease is main too", n)
	}
}

func TestSyncLostWaitOfNamelessLeaseUsesPresentDefault(t *testing.T) {
	e := syncTargetEnv(t)
	maker := e.leaseSync()
	e.completeSync(maker, Completion{Result: waitingM1})
	e.exec("UPDATE jobs SET prompt = '' WHERE id = ?", maker.JobID)
	e.exec("DELETE FROM land_syncs WHERE project_id = ?", e.project)
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	completing := e.leaseSync()
	e.completeSync(completing, Completion{Result: `{"outcome":"behind stack","behind":3}`})
	if got, want := e.syncRec(), "waiting|"+syncTargetA+"|trunk|m1"; got != want {
		t.Errorf("rebuilt sync record = %q, want the nameless lease to fall back to %q", got, want)
	}
	if n := e.staleMarks(syncTargetA); n != 0 {
		t.Errorf("stale marks = %d, want none for the present-default rebuild", n)
	}
}

func TestSyncBehindStackDisposesOfOtherDefaultsWait(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{false: "standing", true: "lost"}[lost], func(t *testing.T) {
			e := syncTargetEnv(t)
			e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
			if lost {
				e.exec("DELETE FROM land_syncs WHERE project_id = ?", e.project)
			}
			e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
			completing := e.leaseSync()
			e.completeSync(completing, Completion{Result: `{"outcome":"behind stack","behind":3,"waiting_head":"wait-old"}`})
			if got, want := e.syncRec(), "behind_stack|"+syncTargetA+"|trunk|"; got != want {
				t.Fatalf("sync record = %q, want %q with no old-default wait", got, want)
			}
			if got := e.str("SELECT COALESCE(commit_sha, '') FROM stale_land_refs WHERE project_id = ? AND target_branch = ?", e.project, syncTargetA); got != "wait-old" {
				t.Fatalf("stale mark = %q, want wait-old", got)
			}
			next := e.leaseSync()
			if next.DefaultBranch != "trunk" || !next.DropWaitingRef || next.DropWaitingCommit != "wait-old" {
				t.Fatalf("next grant = %+v, want trunk dropping wait-old", next)
			}
			e.completeSync(next, Completion{Result: `{"outcome":"current"}`, StaleDropped: syncTargetA})
			if got, want := e.syncRec(), "current|"+syncTargetA+"|trunk|"; got != want {
				t.Errorf("sync record after the drop = %q, want %q", got, want)
			}
			if n := e.staleMarks(syncTargetA); n != 0 {
				t.Errorf("stale marks after the drop = %d, want none", n)
			}
			if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status IN ('queued','leased','running')"); n != 0 {
				t.Errorf("live syncs after the drop = %d, want none", n)
			}
		})
	}
}

func TestSyncApprovedPushOfChangedDefaultBranch(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(map[bool]string{false: "changed", true: "set back"}[restored], func(t *testing.T) {
			e := syncTargetEnv(t)
			e.completeSync(e.leaseSync(), Completion{Result: waitingM1})
			if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
				t.Fatalf("push approve: %v", err)
			}
			e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
			if restored {
				e.exec("UPDATE projects SET default_branch = 'main' WHERE id = ?", e.project)
			}
			g := e.leaseSync()
			if restored {
				if !g.Push || g.LandCommit != "m1" || g.DefaultBranch != "main" {
					t.Fatalf("grant = %+v, want the push of m1 from main", g)
				}
				e.completeSync(g, Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`})
				if got, want := e.syncRec(), "current|"+syncTargetA+"|main|m1"; got != want {
					t.Errorf("sync record = %q, want %q", got, want)
				}
				return
			}
			if g.Push || g.LandCommit != "" || g.DefaultBranch != "trunk" || g.GatePush != GateAsk {
				t.Fatalf("grant = push %v, commit %q, default %q, gate %q; want a full attempt from trunk", g.Push, g.LandCommit, g.DefaultBranch, g.GatePush)
			}
			e.completeSync(g, Completion{Result: `{"outcome":"merged","behind":1,"merge_commit":"m2","pushed":"waiting"}`})
			if got, want := e.syncRec(), "waiting|"+syncTargetA+"|trunk|m2"; got != want {
				t.Errorf("sync record = %q, want %q", got, want)
			}
			if p, _ := e.eventPayloadOf(evSyncLanded); p.Branch != syncTargetA || p.Commit != "m2" {
				t.Errorf("sync_landed event = %+v, want m2 on %s", p, syncTargetA)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evSyncPushed); n != 0 {
				t.Errorf("sync_pushed events = %d, want none", n)
			}
		})
	}
}
