package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// correct corrects the fixture project's default branch, failing the test
// unless the engine did.
func (e *env) correct(oldBranch, newBranch string) {
	e.t.Helper()
	res, err := e.eng.CorrectDefaultBranch(e.ctx, envRepo, oldBranch, newBranch, "alice")
	if err != nil {
		e.t.Fatalf("correct %s to %s: %v", oldBranch, newBranch, err)
	}
	if !res.Corrected || res.DefaultBranch != newBranch {
		e.t.Fatalf("correct %s to %s = %+v, want it corrected", oldBranch, newBranch, res)
	}
}

// rowsOf reads a query's one text column.
func (e *env) rowsOf(query string, args ...any) []string {
	e.t.Helper()
	var out []string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	}); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
	return out
}

// syncState is everything a late sync completion could disturb: the
// standing record, the live sync jobs, the landings, the stale-ref marks
// and the events a sync writes.
func (e *env) syncState() []string {
	e.t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'record ' || state || ' ' || default_branch || ' ' || target_branch || ' ' || merge_commit FROM land_syncs`,
		`SELECT 'job ' || id || ' ' || status || ' ' || COALESCE(not_before, '') FROM jobs WHERE kind = 'sync' AND status IN ('queued', 'leased', 'running')`,
		`SELECT 'landing ' || task_id || ' ' || target_branch || ' ' || pushed FROM landings ORDER BY task_id`,
		`SELECT 'stale ' || target_branch FROM stale_land_refs`,
		`SELECT 'event ' || id || ' ' || kind FROM events WHERE kind LIKE 'sync%' OR kind IN ('job_completed', 'job_created') ORDER BY id`,
	} {
		out = append(out, e.rowsOf(q)...)
	}
	return out
}

// queueSync creates a plan whose first wave waits on the project's sync.
func (e *env) queueSync() {
	e.t.Helper()
	if _, err := e.eng.CreatePlan(e.ctx, e.project, "wants a sync", []PlanTask{
		{Name: "root", Spec: "the work", Class: "answer"},
	}); err != nil {
		e.t.Fatalf("create plan: %v", err)
	}
	if n := e.liveSyncs(); n != 1 {
		e.t.Fatalf("live syncs = %d, want 1", n)
	}
}

func (e *env) liveSyncs() int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'sync' AND status IN ('queued', 'leased', 'running')")
}

func (e *env) staleMarks(target string) int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM stale_land_refs WHERE project_id = ? AND target_branch = ?", e.project, target)
}

// TestCorrectDefaultBranchRecordsAndTells: a correction with the right old
// branch changes the record and leaves one event with the old branch, the
// new one and who asked, in no inbox, waking nobody.
func TestCorrectDefaultBranchRecordsAndTells(t *testing.T) {
	e := newEnv(t)
	res, err := e.eng.CorrectDefaultBranch(e.ctx, envRepo, "main", "master", "alice")
	if err != nil {
		t.Fatalf("correct: %v", err)
	}
	if want := (DefaultBranchCorrection{RepoURL: envRepo, Corrected: true, DefaultBranch: "master"}); res != want {
		t.Errorf("answer = %+v, want %+v", res, want)
	}
	if got := e.str("SELECT default_branch FROM projects WHERE id = ?", e.project); got != "master" {
		t.Errorf("recorded branch = %q, want master", got)
	}
	p, ok := e.eventPayloadOf(evDefaultBranchCorrected)
	if !ok || p.FromBranch != "main" || p.Branch != "master" || p.Caller != "alice" {
		t.Errorf("event = %+v (%v), want main to master by alice", p, ok)
	}
	if n := e.countEvents(evDefaultBranchCorrected); n != 1 {
		t.Errorf("correction events = %d, want 1", n)
	}
	if n := e.int("SELECT (SELECT COUNT(*) FROM foreman_inbox) + (SELECT COUNT(*) FROM role_inbox)"); n != 0 {
		t.Errorf("inbox rows = %d, want none", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs"); n != 0 {
		t.Errorf("jobs = %d, want none: a correction wakes nobody", n)
	}
}

// TestCorrectDefaultBranchOnlyOverTheRecordedOne: a correction whose old
// branch is not the recorded one changes nothing, writes no event and
// names the recorded branch; of two at once exactly one corrects.
func TestCorrectDefaultBranchOnlyOverTheRecordedOne(t *testing.T) {
	t.Run("wrong old branch", func(t *testing.T) {
		e := landTargetEnv(t)
		e.queueSync()
		before := append(e.syncState(), e.eventKinds()...)
		for _, c := range []struct{ from, to string }{{"trunk", "master"}, {"main", "main"}} {
			res, err := e.eng.CorrectDefaultBranch(e.ctx, envRepo, c.from, c.to, "alice")
			if err != nil || res.Corrected || res.DefaultBranch != "main" {
				t.Errorf("correct %s to %s = %+v (%v), want main named and nothing corrected", c.from, c.to, res, err)
			}
		}
		if after := append(e.syncState(), e.eventKinds()...); !slices.Equal(before, after) {
			t.Errorf("state moved:\n%v\nwant\n%v", after, before)
		}
		if got := e.str("SELECT base_ref FROM tasks WHERE id = ?", e.task); got != "main" {
			t.Errorf("task base = %q, want main", got)
		}
	})

	t.Run("two at once", func(t *testing.T) {
		e := newEnv(t)
		names := []string{"master", "trunk"}
		res := make([]DefaultBranchCorrection, len(names))
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res[i], errs[i] = e.eng.CorrectDefaultBranch(e.ctx, envRepo, "main", name, "alice")
			}()
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		if res[0].Corrected == res[1].Corrected {
			t.Fatalf("answers = %+v, want exactly one corrected", res)
		}
		recorded := e.str("SELECT default_branch FROM projects WHERE id = ?", e.project)
		for i, r := range res {
			if r.DefaultBranch != recorded || (r.Corrected && names[i] != recorded) {
				t.Errorf("answer %d = %+v, want the recorded branch %s named", i, r, recorded)
			}
		}
		if n := e.countEvents(evDefaultBranchCorrected); n != 1 {
			t.Errorf("correction events = %d, want 1", n)
		}
	})
}

// TestCorrectDefaultBranchRefusals: what the caller got wrong changes
// nothing.
func TestCorrectDefaultBranchRefusals(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		name, repo, from, to string
		want                 error
	}{
		{"a name git refuses", envRepo, "main", "no good~name", ErrInvalidDefaultBranch},
		{"no new branch", envRepo, "main", "", ErrInvalidDefaultBranch},
		{"no old branch", envRepo, "", "master", ErrInvalidDefaultBranch},
		{"no repo", "", "main", "master", ErrInvalidDefaultBranch},
		{"an unknown repo", "https://example.invalid/other.git", "main", "master", ErrNoProject},
	} {
		if _, err := e.eng.CorrectDefaultBranch(e.ctx, c.repo, c.from, c.to, "alice"); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := e.eng.ArchiveProject(e.ctx, envRepo, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.CorrectDefaultBranch(e.ctx, envRepo, "main", "master", "alice"); !errors.Is(err, ErrProjectArchived) {
		t.Errorf("a removed project: err = %v, want ErrProjectArchived", err)
	}
	if got := e.str("SELECT default_branch FROM projects WHERE id = ?", e.project); got != "main" {
		t.Errorf("recorded branch = %q, want main", got)
	}
	if n := e.countEvents(evDefaultBranchCorrected); n != 0 {
		t.Errorf("correction events = %d, want none", n)
	}
}

// TestCorrectDefaultBranchMovesTaskBases: every task based on the old
// branch moves, whatever its state; a landed one, one stacked on another
// branch and another project's keep theirs.
func TestCorrectDefaultBranchMovesTaskBases(t *testing.T) {
	for _, c := range []struct {
		name, state, base, landed, want string
	}{
		{"pending", taskPending, "main", "", "master"},
		{"ready", taskReady, "main", "", "master"},
		{"running", taskRunning, "main", "", "master"},
		{"reviewing", taskReviewing, "main", "", "master"},
		{"done and approved", taskDone, "main", "", "master"},
		{"needs_foreman", taskNeedsForeman, "main", "", "master"},
		{"cancelled", taskCancelled, "main", "", "master"},
		{"landed and pushed", taskDone, "main", "pushed", "main"},
		{"landed and waiting", taskDone, "main", "waiting", "main"},
		{"stacked on another branch", taskPending, "brigada/task-7", "", "brigada/task-7"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			id := seededDep(e, c.state, "main", c.landed)
			e.exec("UPDATE tasks SET base_ref = ? WHERE id = ?", c.base, id)
			e.correct("main", "master")
			if got := e.str("SELECT base_ref FROM tasks WHERE id = ?", id); got != c.want {
				t.Errorf("base = %q, want %q", got, c.want)
			}
			if got := e.str("SELECT state FROM tasks WHERE id = ?", id); got != c.state {
				t.Errorf("state = %q, want %q kept", got, c.state)
			}
		})
	}

	t.Run("another project's task", func(t *testing.T) {
		e := newEnv(t)
		e.exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/other.git', 'main', '{}', '', '', ?, ?)`, seedTS, seedTS)
		e.exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES ((SELECT MAX(id) FROM projects), 'other', 'active', ?, ?)`, seedTS, seedTS)
		id := seededDep(e, taskReady, "", "")
		e.exec("UPDATE tasks SET plan_id = (SELECT MAX(id) FROM plans) WHERE id = ?", id)
		e.correct("main", "master")
		if got := e.str("SELECT base_ref FROM tasks WHERE id = ?", id); got != "main" {
			t.Errorf("base = %q, want main", got)
		}
	})
}

// TestQueuedLandingFollowsCorrectedBranch: a land job queued before the
// correction names the new branch in its grant, for it is read at the
// lease: alone, as a batch, and as a batch leased again after a lost
// runner recorded its members' publication intent on the old base.
func TestQueuedLandingFollowsCorrectedBranch(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		reviewer := e.agented("reviewer", "google", "implement", "review")
		e.setSettings(`{"land_batch_max":1}`)
		e.runTaskToDone(e.task, author, reviewer)
		e.correct("main", "master")
		g := e.leaseGit(author)
		if g == nil || g.Kind != KindLand || g.BaseRef != "master" || g.LandTarget != "master" || g.DefaultBranch != "master" {
			t.Fatalf("land grant = %+v, want base, target and default master", g)
		}
	})

	batch := func(t *testing.T, e *env, g *LeaseGrant, tasks []int64) {
		t.Helper()
		if g == nil || !g.LandBatch || len(g.LandMembers) != len(tasks) {
			t.Fatalf("grant = %+v, want the batch of %d", g, len(tasks))
		}
		if g.BaseRef != "master" || g.LandTarget != "master" || g.DefaultBranch != "master" {
			t.Errorf("batch base/target/default = %s/%s/%s, want master", g.BaseRef, g.LandTarget, g.DefaultBranch)
		}
		for _, m := range g.LandMembers {
			if m.BaseRef != "master" {
				t.Errorf("member %d base = %q, want master", m.TaskID, m.BaseRef)
			}
		}
	}

	t.Run("batch", func(t *testing.T) {
		e, tasks, blocker := landBatchEnv(t)
		if ans := e.cancel(blocker); ans != AnsOK {
			t.Fatalf("cancel the stand-in batch: %s", ans)
		}
		e.formBatch()
		e.correct("main", "master")
		batch(t, e, e.leaseGit(e.runner1), tasks)
	})

	t.Run("batch with progress", func(t *testing.T) {
		e, tasks, g := leasedBatch(t)
		raw := fmt.Appendf(nil, `{"task_id":%d,"approved_head":"h1","base_ref":"main","commit":"c1","intent":"target"}`, tasks[0])
		if ans, err := e.eng.LandProgress(e.ctx, g.LeaseOwner, g.JobID, g.LeaseID, []json.RawMessage{raw}); err != nil || ans != AnsOK {
			t.Fatalf("land progress: %s, %v", ans, err)
		}
		e.correct("main", "master")
		e.expireLease() // the runner is lost; the batch queues again
		again := e.leaseGit(e.runner1)
		batch(t, e, again, tasks)
		if again.LandMembers[0].RecordedHead != "h1" {
			t.Errorf("recorded head = %q, want the first attempt's h1 kept", again.LandMembers[0].RecordedHead)
		}
	})
}

// TestRestartStartsFromCorrectedBranch: a parked task restarted after the
// correction gets a work grant on the new branch.
func TestRestartStartsFromCorrectedBranch(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.parkAtNeedsHelp(author, "which branch?")
	e.correct("main", "master")
	if _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "again"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	g := e.leaseAny(author)
	if g == nil || g.Kind != KindWork || g.BaseRef != "master" {
		t.Fatalf("restarted work grant = %+v, want base master", g)
	}
}

// heldLanding leaves the fixture's task approved with its land job held
// behind a sync that failed for want of the branch main.
func heldLanding(t *testing.T, target string) (e *env, author int64) {
	t.Helper()
	e = landTargetEnv(t)
	e.set(map[string]string{SettingLandTarget: target})
	author = e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.syncAttempt(Completion{Error: missingMainErr})
	if g := e.leaseGit(author); g != nil {
		t.Fatalf("leased beside the failing sync: %+v", g)
	}
	if items := e.syncNeedsYou(); len(items) != 1 {
		t.Fatalf("needs-you = %+v, want the missing branch's entry", items)
	}
	return e, author
}

// TestCorrectionToTheLandTargetEndsTheSync: with the corrected branch the
// land target itself nothing syncs any more: no job, no record and no
// needs-you entry stay, and the held landing leases.
func TestCorrectionToTheLandTargetEndsTheSync(t *testing.T) {
	e, author := heldLanding(t, "master")
	e.correct("main", "master")
	if n := e.liveSyncs(); n != 0 {
		t.Errorf("live syncs = %d, want none", n)
	}
	if n := e.int("SELECT COUNT(*) FROM land_syncs"); n != 0 {
		t.Errorf("sync records = %d, want none", n)
	}
	if items := e.syncNeedsYou(); len(items) != 0 {
		t.Errorf("needs-you = %+v, want the entry gone", items)
	}
	if got := e.str("SELECT json_extract(settings, '$.land_target') FROM projects WHERE id = ?", e.project); got != "master" {
		t.Errorf("land_target = %q, want it unchanged", got)
	}
	g := e.leaseGit(author)
	if g == nil || g.Kind != KindLand || g.LandTarget != "master" || g.BaseRef != "master" {
		t.Fatalf("land grant = %+v, want the held landing on master", g)
	}
	if g := e.leaseGit(e.runner1); g != nil {
		t.Errorf("a second poll leased %+v, want nothing", g)
	}
}

// TestCorrectionOffTheLandTargetQueuesOneSync: with the land target on a
// third branch the old sync gives way to exactly one, due at once, that
// names the corrected branch.
func TestCorrectionOffTheLandTargetQueuesOneSync(t *testing.T) {
	e, _ := heldLanding(t, "brigada/landed")
	old := e.int("SELECT MAX(id) FROM jobs WHERE kind = 'sync'")
	e.correct("main", "master")
	if n := e.liveSyncs(); n != 1 {
		t.Fatalf("live syncs = %d, want one", n)
	}
	if nb := e.queuedSyncNotBefore(); nb != "" {
		t.Errorf("not-before = %q, want it due at once", nb)
	}
	if items := e.syncNeedsYou(); len(items) != 0 {
		t.Errorf("needs-you = %+v, want the entry gone", items)
	}
	g := e.leaseGit(e.runner1)
	if g == nil || g.Kind != KindSync || g.JobID <= old || g.DefaultBranch != "master" || g.LandTarget != "brigada/landed" || g.DropWaitingRef {
		t.Fatalf("sync grant = %+v, want a fresh one of master into brigada/landed, dropping nothing", g)
	}
}

// TestLateSyncCompletionIsFencedByACorrection: however a sync leased
// before the correction ends, it is answered cancelled and moves nothing:
// not the record, not the sync that follows, not a landing, no event.
func TestLateSyncCompletionIsFencedByACorrection(t *testing.T) {
	dropped := "brigada/landed"
	endings := []struct {
		name string
		c    Completion
	}{
		{"an error", Completion{Error: missingMainErr}},
		{"a refused push", Completion{Error: "! [rejected] (non-fast-forward)"}},
		{"current", Completion{Result: `{"outcome":"current"}`}},
		{"a pushed merge", Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`}},
		{"a waiting merge", Completion{Result: `{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"waiting"}`}},
		{"a conflict", Completion{Result: `{"outcome":"conflict","behind":2,"conflict_files":["a.txt"]}`}},
		{"behind the stack", Completion{Result: `{"outcome":"behind stack","behind":2}`}},
		{"a drop beside a success", Completion{Result: `{"outcome":"current"}`, StaleDropped: dropped}},
		{"a drop beside an error", Completion{Error: missingMainErr, StaleDropped: dropped}},
	}
	after := []struct {
		name, corrected string
		// lapsed has the old lease expire before the correction: the job
		// is queued again, its lease id still good for a completion.
		lapsed bool
		// then is what happens between the correction and the completion.
		then func(e *env)
	}{
		{"the land target", "brigada/landed", false, nil},
		{"a third branch, the next sync queued", "master", false, nil},
		{"a third branch, the old lease lapsed", "master", true, nil},
		{"a third branch, the next sync recorded", "master", false, func(e *env) {
			g := e.leaseGit(e.runner2)
			if g == nil || g.Kind != KindSync {
				e.t.Fatalf("next sync grant = %+v", g)
			}
			if ans := e.complete(g, Completion{Result: `{"outcome":"merged","behind":1,"merge_commit":"m2","pushed":"waiting"}`}); ans != AnsOK {
				e.t.Fatalf("complete the next sync: %s", ans)
			}
		}},
	}
	for _, a := range after {
		for _, c := range endings {
			t.Run(a.name+"/"+c.name, func(t *testing.T) {
				e := landTargetEnv(t)
				e.set(map[string]string{SettingGatePush: GateAsk})
				e.queueSync()
				g := e.leaseGit(e.runner1)
				if g == nil || g.Kind != KindSync {
					t.Fatalf("sync grant = %+v", g)
				}
				// A landing that waits on the ref: a drop's report would
				// forget it.
				waiting := seededDep(e, taskDone, "brigada/landed", "waiting")
				if a.lapsed {
					e.expireLease()
				}
				e.correct("main", a.corrected)
				if a.then != nil {
					a.then(e)
				}
				before := e.syncState()
				for range 2 {
					if ans := e.complete(g, c.c); ans != AnsCancelled {
						t.Fatalf("late completion = %s, want cancelled", ans)
					}
				}
				if now := e.syncState(); !slices.Equal(before, now) {
					t.Errorf("state moved:\n%s\nwant\n%s", strings.Join(now, "\n"), strings.Join(before, "\n"))
				}
				if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", waiting); n != 1 {
					t.Errorf("the waiting landing is gone")
				}
				if n := e.staleMarks("brigada/landed"); n != 0 {
					t.Errorf("stale marks = %d, want none on a ref landings wait on", n)
				}
			})
		}
	}
}

// TestCorrectionDropsAWaitingMergeOfTheOldBranch: the waiting ref of a
// sync merge holds the old branch, so the ref is marked stale and the next
// job of the target carries the drop: the sync when one follows, the
// landing when none does.
func TestCorrectionDropsAWaitingMergeOfTheOldBranch(t *testing.T) {
	waitingMerge := func(t *testing.T) (*env, int64) {
		t.Helper()
		e := landTargetEnv(t)
		e.set(map[string]string{SettingGatePush: GateAsk})
		author := e.agented("author", "anthropic", "implement")
		reviewer := e.agented("reviewer", "google", "implement", "review")
		e.runToDone(author, reviewer)
		e.syncAttempt(Completion{Result: `{"outcome":"merged","behind":2,"merge_commit":"m1","pushed":"waiting"}`})
		return e, author
	}

	t.Run("the next sync", func(t *testing.T) {
		e, _ := waitingMerge(t)
		e.correct("main", "master")
		if n := e.staleMarks("brigada/landed"); n != 1 {
			t.Fatalf("stale marks = %d, want 1", n)
		}
		g := e.leaseGit(e.runner1)
		if g == nil || g.Kind != KindSync || !g.DropWaitingRef || g.DefaultBranch != "master" {
			t.Fatalf("sync grant = %+v, want the drop and master", g)
		}
	})

	t.Run("the next landing", func(t *testing.T) {
		e, author := waitingMerge(t)
		e.correct("main", "brigada/landed")
		g := e.leaseGit(author)
		if g == nil || g.Kind != KindLand || !g.DropWaitingRef {
			t.Fatalf("land grant = %+v, want the drop", g)
		}
	})

	t.Run("the push was approved and its job leased", func(t *testing.T) {
		e, _ := waitingMerge(t)
		if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
			t.Fatal(err)
		}
		push := e.leaseGit(e.runner1)
		if push == nil || !push.Push {
			t.Fatalf("push grant = %+v", push)
		}
		e.correct("main", "master")
		if ans := e.complete(push, Completion{Result: `{"outcome":"merged","merge_commit":"m1","pushed":"pushed"}`}); ans != AnsCancelled {
			t.Errorf("late push completion = %s, want cancelled", ans)
		}
		g := e.leaseGit(e.runner1)
		if g == nil || g.Kind != KindSync || g.Push || !g.DropWaitingRef {
			t.Fatalf("sync grant = %+v, want a full attempt with the drop", g)
		}
	})
}

// TestCorrectionMarksTheRefOfACancelledAttempt: an attempt leased before
// the correction may have put its merge on the waiting ref, and its
// report is refused: the ref is marked, or the next sync would queue
// behind a stack no landing is on. The next sync's own waiting merge
// spends the mark, so it is not dropped in its turn.
func TestCorrectionMarksTheRefOfACancelledAttempt(t *testing.T) {
	e := landTargetEnv(t)
	e.set(map[string]string{SettingGatePush: GateAsk})
	e.queueSync()
	if g := e.leaseGit(e.runner1); g == nil || g.Kind != KindSync {
		t.Fatalf("sync grant = %+v", g)
	}
	e.correct("main", "master")
	g := e.leaseGit(e.runner2)
	if g == nil || g.Kind != KindSync || !g.DropWaitingRef {
		t.Fatalf("next sync grant = %+v, want the drop", g)
	}
	// The old attempt pushed nothing: the ref is gone, no drop to report.
	if ans := e.complete(g, Completion{Result: `{"outcome":"merged","behind":1,"merge_commit":"m2","pushed":"waiting"}`}); ans != AnsOK {
		t.Fatalf("complete the next sync: %s", ans)
	}
	if n := e.staleMarks("brigada/landed"); n != 0 {
		t.Errorf("stale marks = %d, want the waiting merge to spend it", n)
	}
	e.clock.Advance(time.Minute)
	if g := e.leaseGit(e.runner2); g == nil || g.Kind != KindSync || g.DropWaitingRef {
		t.Errorf("the following attempt = %+v, want no drop of the new merge", g)
	}
}
