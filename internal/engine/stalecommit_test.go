package engine

import (
	"database/sql"
	"testing"
)

// TestRestartStaleRefMarkNamesTheForgottenCommit: recovery can restore the
// mark after the forgotten commit has reached the target. The commit lets
// the runner spend that mark without dropping a newer waiting stack.
func TestRestartStaleRefMarkNamesTheForgottenCommit(t *testing.T) {
	e := newEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.completeLandOf(e.task, author, `{"target_branch":"main","commit":"old123","check_passed":true,"pushed":"waiting"}`)
	e.exec("UPDATE tasks SET state = ? WHERE id = ?", taskNeedsForeman, e.task)
	if _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "again"); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT commit_sha FROM stale_land_refs WHERE project_id = ?", e.project); got != "old123" {
		t.Errorf("stale mark commit = %q, want old123", got)
	}
}

// TestPositionalDropFencesLostLandingReport: a lost squash runner's commit
// is gone after another job positionally drops its ref. Its report must not
// recreate a landing that waits on that commit.
func TestPositionalDropFencesLostLandingReport(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.runSyncAttempt(`{"outcome":"current"}`)
	lost := e.leaseGit(author)
	if lost == nil || lost.Kind != KindLand {
		t.Fatalf("land grant = %+v", lost)
	}
	e.expireLease()
	e.queueSync()
	e.exec("UPDATE jobs SET not_before = '2999-01-01T00:00:00Z' WHERE kind = 'land'")

	drop := e.leaseDueSync()
	e.completeOK(drop, Completion{Result: `{"outcome":"current"}`, StaleDropped: "brigada/landed"})
	e.exec("UPDATE jobs SET not_before = NULL WHERE kind = 'land'")

	if ans := e.complete(lost, Completion{Result: `{"target_branch":"brigada/landed","commit":"old123","check_passed":true,"pushed":"waiting"}`}); ans != AnsLost {
		t.Errorf("late report = %s, want %s", ans, AnsLost)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landings with the gone commit = %d, want none", n)
	}
	e.exec("UPDATE jobs SET not_before = '2999-01-01T00:00:00Z' WHERE kind <> 'land' AND status = 'queued'")
	again := e.leaseGit(author)
	if again == nil || again.Kind != KindLand || again.JobID != lost.JobID {
		t.Fatalf("re-made landing = %+v, want job %d", again, lost.JobID)
	}
	if ans := e.complete(lost, Completion{Result: `{"target_branch":"brigada/landed","commit":"old123","check_passed":true,"pushed":"waiting"}`}); ans != AnsLost {
		t.Errorf("repeated late report = %s, want %s", ans, AnsLost)
	}
	e.completeOK(again, Completion{Result: `{"target_branch":"brigada/landed","commit":"new456","check_passed":true,"pushed":"waiting"}`})
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ? AND commit_sha = 'new456'", e.task); n != 1 {
		t.Errorf("re-made landing records = %d, want one", n)
	}
}

// TestStaleRefMarksNeverNarrow: an unconditional mark stays unconditional,
// and two different forgotten commits widen to the unconditional form.
func TestStaleRefMarksNeverNarrow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		commits []string
		want    string
	}{
		{"unconditional then commit", []string{"", "aaa"}, ""},
		{"different commits", []string{"aaa", "bbb"}, ""},
		{"same commit", []string{"aaa", "aaa"}, "aaa"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
				for _, commit := range tc.commits {
					if err := e.eng.markStaleLandRefTx(tx, e.project, "main", commit, e.clock.Now()); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := e.str("SELECT COALESCE(commit_sha, '') FROM stale_land_refs WHERE project_id = ?", e.project); got != tc.want {
				t.Errorf("mark commit = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCorrectionMarkCommitProvenance: a recorded merge gives the mark its
// commit; a merely leased attempt keeps the unconditional form because its
// unreported merge is unknown.
func TestCorrectionMarkCommitProvenance(t *testing.T) {
	t.Run("recorded merge", func(t *testing.T) {
		e := landTargetEnv(t)
		e.set(map[string]string{SettingGatePush: GateAsk})
		e.runSyncAttempt(oldMergeWaits)
		e.correct("main", "master")
		if got := e.str("SELECT commit_sha FROM stale_land_refs WHERE project_id = ?", e.project); got != "m1" {
			t.Errorf("mark commit = %q, want m1", got)
		}
		if g := e.leaseDueSync(); g.DropWaitingCommit != "m1" {
			t.Errorf("grant commit = %q, want m1", g.DropWaitingCommit)
		}
	})
	t.Run("leased attempt", func(t *testing.T) {
		e := landTargetEnv(t)
		e.queueSync()
		e.leaseDueSync()
		e.correct("main", "master")
		if got := e.str("SELECT COALESCE(commit_sha, '') FROM stale_land_refs WHERE project_id = ?", e.project); got != "" {
			t.Errorf("mark commit = %q, want none", got)
		}
		if g := e.leaseDueSync(); !g.DropWaitingRef || g.DropWaitingCommit != "" {
			t.Errorf("grant = %+v, want an unconditional drop", g)
		}
	})
}

// TestCorrectionToLandTargetCarriesMergeCommit: no fresh sync runs when the
// corrected default is the land target, so the next landing carries it.
func TestCorrectionToLandTargetCarriesMergeCommit(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk, SettingLandTarget: "master"})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.runSyncAttempt(`{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"waiting"}`)
	e.correct("main", "master")
	g := e.leaseGit(author)
	if g == nil || g.Kind != KindLand || !g.DropWaitingRef || g.DropWaitingCommit != "m1" {
		t.Fatalf("land grant = %+v, want the commit-aware drop", g)
	}
	if n := e.liveSyncs(); n != 0 {
		t.Errorf("live syncs = %d, want none", n)
	}
}

// TestSyncBehindStackMarkNamesWaitingHead: the runner's new head field
// makes an unrecorded-ref mark commit-aware; an older runner omits it and
// retains the unconditional behavior covered by TestSyncMarksAnUnrecordedRef.
func TestSyncBehindStackMarkNamesWaitingHead(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	e.runSyncAttempt(`{"outcome":"conflict","behind":1,"conflict_files":["a.txt"]}`)
	report := `{"outcome":"behind stack","behind":3,"waiting_head":"wait123"}`
	e.runSyncAttempt(report)
	e.runSyncAttempt(report)
	if got := e.str("SELECT commit_sha FROM stale_land_refs WHERE project_id = ?", e.project); got != "wait123" {
		t.Errorf("mark commit = %q, want wait123", got)
	}
	if g := e.leaseDueSync(); g.DropWaitingCommit != "wait123" {
		t.Errorf("grant commit = %q, want wait123", g.DropWaitingCommit)
	}
}

// TestCorrectionDropFencesLostLandingReport: the correction mark path, as
// well as the positional path, fences a lost runner before its late report.
func TestCorrectionDropFencesLostLandingReport(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.runSyncAttempt(`{"outcome":"current"}`)
	lost := e.leaseGit(author)
	e.correct("main", "master")
	e.expireLease()
	e.dropThenRefused()
	e.completeOK(e.leaseDueSync(), Completion{Result: `{"outcome":"current"}`})
	if ans := e.complete(lost, Completion{Result: `{"target_branch":"brigada/landed","commit":"old123","check_passed":true,"pushed":"waiting"}`}); ans != AnsLost {
		t.Errorf("late report = %s, want %s", ans, AnsLost)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landings with the gone commit = %d, want none", n)
	}
	if again := e.leaseGit(author); again == nil || again.Kind != KindLand || again.JobID != lost.JobID {
		t.Errorf("re-made landing = %+v, want job %d", again, lost.JobID)
	}
}

// TestSyncCurrentSpendsStaleMark: a marked attempt that keeps the ref and
// finds the target current leaves no restored mark behind.
func TestSyncCurrentSpendsStaleMark(t *testing.T) {
	e := landTargetEnv(t)
	e.queueSync()
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		return e.eng.markStaleLandRefTx(tx, e.project, "brigada/landed", "old123", e.clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	g := e.leaseDueSync()
	if g.DropWaitingCommit != "old123" {
		t.Fatalf("sync grant commit = %q, want old123", g.DropWaitingCommit)
	}
	e.completeOK(g, Completion{Result: `{"outcome":"current"}`})
	if n := e.staleMarks("brigada/landed"); n != 0 {
		t.Errorf("stale marks = %d, want the mark spent", n)
	}
}
