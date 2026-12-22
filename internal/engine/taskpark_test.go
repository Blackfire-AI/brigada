package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// The task-park writers' own events and foreman wakes.

// parkEnv is a project with one active plan.
type parkEnv struct {
	*env
	plan CreatePlanResult
}

func newParkEnv(t *testing.T, tasks int) *parkEnv {
	t.Helper()
	e := &parkEnv{env: newEnv(t)}
	e.plan = e.createPlan(nTasks(tasks))
	if e.plan.State != "active" {
		t.Fatalf("plan state = %q, want active", e.plan.State)
	}
	e.quiet()
	return e
}

// quiet ends every live job and consumes the foreman inbox, so the next
// wake shows as a new turn.
func (e *parkEnv) quiet() {
	e.t.Helper()
	e.exec("UPDATE jobs SET status = 'cancelled' WHERE status IN ('queued', 'leased', 'running')")
	e.exec("UPDATE foreman_inbox SET state = ?", inboxConsumed)
}

func (e *parkEnv) task(i int) int64 { return e.plan.Tasks[i].TaskID }

// job is a job row of the task, as a completion's would be.
func (e *parkEnv) job(task int64) *jobRow {
	e.t.Helper()
	id := e.int("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ?", task)
	return &jobRow{ID: id, ProjectID: e.project, TaskID: task, Kind: KindWork, Key: fmt.Sprintf("task:%d", task)}
}

func (e *parkEnv) tx(fn func(tx *sql.Tx) error) {
	e.t.Helper()
	if err := e.st.Update(e.ctx, fn); err != nil {
		e.t.Fatal(err)
	}
}

// parkFootprint is what a park left for the foreman: the kinds of the
// task's events, the foreman's inbox rows and its turns.
type parkFootprint struct {
	kinds        string
	inbox, turns int64
}

func (e *parkEnv) footprint(task, after int64) parkFootprint {
	e.t.Helper()
	var kinds []string
	e.tx(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT kind FROM events WHERE id > ? AND task_id = ? ORDER BY id", after, task)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			kinds = append(kinds, k)
		}
		return rows.Err()
	})
	return parkFootprint{
		kinds: strings.Join(kinds, ","),
		inbox: e.int("SELECT COUNT(*) FROM foreman_inbox WHERE event_id > ?", after),
		turns: e.int("SELECT COUNT(*) FROM jobs WHERE project_id = ? AND kind = 'foreman' AND status = 'queued'", e.project),
	}
}

// parkWriters is one case per writer that parks a task, or per park kind
// through needsForemanTx: the park, its event kind and what the writer leaves
// the foreman.
var parkWriters = []struct {
	name string
	park func(e *parkEnv, tx *sql.Tx, task int64) error
	kind string
	want string
	foot parkFootprint
}{
	{"needs_help", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.needsForemanTx(tx, e.job(task), evTaskNeedsHelp, eventPayload{Question: "which port\ndoes it listen on?"}, e.clock.Now())
	}, evTaskNeedsHelp, "which port does it listen on?", parkFootprint{evTaskNeedsHelp, 1, 1}},
	{"review_changes", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.needsForemanTx(tx, e.job(task), evReviewChanges, eventPayload{Findings: "the export drops the last row"}, e.clock.Now())
	}, evReviewChanges, "the export drops the last row", parkFootprint{evReviewChanges, 1, 1}},
	{"task_failed", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.needsForemanTx(tx, e.job(task), evTaskFailed, eventPayload{Reason: "the run hit its time cap"}, e.clock.Now())
	}, evTaskFailed, "the run hit its time cap", parkFootprint{evTaskFailed, 1, 1}},
	{"check_failed", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.needsForemanTx(tx, e.job(task), evTaskOutOfRounds,
			eventPayload{Check: "go test ./...", ExitCode: 1, CheckOutput: "FAIL export_test.go"}, e.clock.Now())
	}, evTaskOutOfRounds, "FAIL export_test.go", parkFootprint{evTaskOutOfRounds, 1, 1}},
	{"stale base, woken", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.parkStaleBaseTx(tx, e.project, task, 0, "brigada/task-1", "brigada/task-1-2", "", true, e.clock.Now())
	}, evTaskBaseStale, "restart the task to rebuild on the new base", parkFootprint{evTaskBaseStale, 1, 1}},
	{"stale base, logged", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.parkStaleBaseTx(tx, e.project, task, 0, "brigada/task-1", "brigada/task-1-2", "", false, e.clock.Now())
	}, evTaskBaseStale, "restart the task to rebuild on the new base", parkFootprint{evTaskBaseStale, 0, 0}},
	{"no commit message", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.parkNoCommitMessageTx(tx, e.project, task, "no run returned a commit message", e.clock.Now())
	}, evTaskNoCommitMessage, "no run returned a commit message", parkFootprint{evTaskNoCommitMessage, 1, 1}},
	{"land environment", func(e *parkEnv, tx *sql.Tx, task int64) error {
		return e.eng.landEnvFailedTx(tx, e.job(task), landEnvNetKey, "the network would not carry the fetch", landEnvFetchErr, e.clock.Now())
	}, evTaskLandFailed, "could not resolve host example.invalid", parkFootprint{evTaskLandFailed + "," + evLandEnvFailed, 1, 1}},
	{"plan budget", func(e *parkEnv, tx *sql.Tx, task int64) error {
		_, err := (&budgetGate{heldReason: "plan_budget: the plan spent 12 USD of 10"}).parkTx(e.eng, tx, e.project, task, e.clock.Now())
		return err
	}, evTaskPlanHeld, "plan_budget: the plan spent 12 USD of 10", parkFootprint{evTaskPlanHeld, 0, 0}},
}

// TestParkPerWriter checks each writer's own events, inbox rows and
// foreman wakes.
func TestParkPerWriter(t *testing.T) {
	for _, c := range parkWriters {
		t.Run(c.name, func(t *testing.T) {
			e := newParkEnv(t, 1)
			task := e.task(0)
			after := e.int("SELECT COALESCE(MAX(id), 0) FROM events")
			e.tx(func(tx *sql.Tx) error { return c.park(e, tx, task) })
			if got := e.str("SELECT state FROM tasks WHERE id = ?", task); got != taskNeedsForeman {
				t.Fatalf("task state = %q, want needs_foreman", got)
			}
			if foot := e.footprint(task, after); foot != c.foot {
				t.Errorf("the writer left %+v, want %+v", foot, c.foot)
			}
		})
	}
}

// TestParkEnvironmentCause: one environment cause parking two tasks wakes
// the foreman once for the cause.
func TestParkEnvironmentCause(t *testing.T) {
	e := newParkEnv(t, 2)
	for i := 0; i < 2; i++ {
		task := e.task(i)
		e.tx(func(tx *sql.Tx) error {
			return e.eng.landEnvFailedTx(tx, e.job(task), landEnvNetKey, "the network would not carry the fetch", landEnvFetchErr, e.clock.Now())
		})
		if cause := e.str("SELECT land_env_cause FROM tasks WHERE id = ?", task); cause != landEnvNetKey {
			t.Errorf("task %d land cause = %q, want %q", task, cause, landEnvNetKey)
		}
	}
	if n := e.countEvents(evLandEnvFailed); n != 1 {
		t.Errorf("land_env_failed events = %d, want 1", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE project_id = ? AND kind = 'foreman' AND status = 'queued'", e.project); n != 1 {
		t.Errorf("queued foreman turns = %d, want 1: one wake per cause", n)
	}
}

// TestParkPlanHold: an amendment that adds a task a rule holds, and a
// respecified task a rule holds, leaves task_plan_held in no foreman inbox
// and wakes no foreman turn.
func TestParkPlanHold(t *testing.T) {
	e := &parkEnv{env: newEnv(t)}
	e.setSettings(`{"approval_protected_paths": "secret/"}`)
	e.plan = e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Deps: []string{"a"}}})
	if e.plan.State != "active" {
		t.Fatalf("plan state = %q, want active", e.plan.State)
	}
	e.quiet()
	after := e.int("SELECT COALESCE(MAX(id), 0) FROM events")
	am := e.amend(e.plan.PlanID, PlanAmendment{Add: []PlanTask{{Name: "more", Title: "the import", Spec: "and secret/import.go"}}, Caller: "foreman"})
	if len(am.Held) != 1 {
		t.Fatalf("held = %+v, want the added task", am.Held)
	}
	held := am.Held[0]
	if got := e.str("SELECT state FROM tasks WHERE id = ?", held.TaskID); got != taskNeedsForeman {
		t.Fatalf("added task state = %q, want needs_foreman", got)
	}
	if foot := e.footprint(held.TaskID, after); foot != (parkFootprint{kinds: evTaskSpecRecorded + "," + evTaskPlanHeld}) {
		t.Errorf("the hold left %+v, want task_plan_held alone, in no foreman inbox, with no foreman turn", foot)
	}

	// A respecified task a rule holds enters the state once: only a
	// pending task has its spec changed.
	b := e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = 'b'", e.plan.PlanID)
	after = e.int("SELECT COALESCE(MAX(id), 0) FROM events")
	am = e.amend(e.plan.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "b", Spec: "do b in secret/b.go"}}, Caller: "foreman"})
	if len(am.Held) != 1 || am.Held[0].TaskID != b {
		t.Fatalf("respec: held = %+v, want task b", am.Held)
	}
	if foot := e.footprint(b, after); foot != (parkFootprint{kinds: evTaskSpecRecorded + "," + evTaskPlanHeld}) {
		t.Errorf("respec: the hold left %+v, want task_plan_held with no foreman inbox row and no turn", foot)
	}
	if got := e.str("SELECT spec FROM tasks WHERE id = ?", b); got != "do b in secret/b.go" {
		t.Errorf("spec of the held task = %q, want the respec's", got)
	}
}

// TestParkPlanReviewHold: a task the plan review's verdict holds at the plan
// gate has task_plan_held in no foreman inbox.
func TestParkPlanReviewHold(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.setSettings(`{"approval_protected_paths": "secret/"}`)
	res := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}})
	g := e.lease(e.runner2, nil, nil)
	e.reviewVerdict(g, verdictApprove, theFindings)
	if got := e.str("SELECT state FROM plans WHERE id = ?", res.PlanID); got != "active" {
		t.Fatalf("plan state after the approve verdict = %q, want active", got)
	}
	e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "c", Title: "the import", Spec: "do secret/c"}}, Caller: "foreman"})
	g = e.lease(e.runner2, nil, nil)
	if g == nil {
		t.Fatal("no review round for the amendment")
	}
	e.reviewVerdict(g, verdictApprove, theFindings)
	c := e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = 'c'", res.PlanID)
	if got := e.str("SELECT state FROM tasks WHERE id = ?", c); got != taskNeedsForeman {
		t.Fatalf("added task after its review = %q, want held", got)
	}
	if n := e.int(`SELECT COUNT(*) FROM foreman_inbox i JOIN events ev ON ev.id = i.event_id WHERE ev.kind = ?`, evTaskPlanHeld); n != 0 {
		t.Errorf("task_plan_held rows in the foreman's inbox = %d, want none", n)
	}
}
