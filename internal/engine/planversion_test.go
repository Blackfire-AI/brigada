package engine

import (
	"database/sql"
	"slices"
	"testing"
)

// latestReview is latestPlanReviewTx for a test.
func (e *env) latestReview(plan int64) (status string, version int64) {
	e.t.Helper()
	if err := e.eng.store.Update(e.ctx, func(tx *sql.Tx) (err error) {
		status, version, err = latestPlanReviewTx(tx, plan)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	return status, version
}

func (e *env) planVersion(plan int64) int64 {
	e.t.Helper()
	return e.int("SELECT version FROM plans WHERE id = ?", plan)
}

// reviewedPlan creates a two-task plan under review with a reviewer to
// take it.
func reviewedPlan(t *testing.T) (*env, int64) {
	t.Helper()
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	return e, e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b"}}).PlanID
}

// TestPlanReviewRecordsTheVersion: the queued and reviewed events carry
// the version the job read, for approve and changes, and an amendment
// after the verdict moves the plan past it.
func TestPlanReviewRecordsTheVersion(t *testing.T) {
	amendments := map[string]PlanAmendment{
		"added task":  {Add: []PlanTask{{Name: "c", Spec: "do c"}}},
		"cancel only": {Cancel: []PlanCancel{{Task: "b", Reason: "not needed"}}},
	}
	for name, am := range amendments {
		t.Run(name, func(t *testing.T) {
			e, plan := reviewedPlan(t)
			read := e.planVersion(plan)
			if got := e.int("SELECT json_extract(payload, '$.version') FROM events WHERE kind = ?", evPlanReviewQueued); got != read {
				t.Errorf("queued version = %d, want %d", got, read)
			}
			if status, version := e.latestReview(plan); status != "" || version != 0 {
				t.Errorf("before the verdict = %q, %d, want none", status, version)
			}
			e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
			if status, version := e.latestReview(plan); status != verdictApprove || version != read {
				t.Fatalf("latest review = %q, %d, want approve of version %d", status, version, read)
			}
			e.amend(plan, am)
			// An added task queues a new round; its verdict is not in yet.
			if _, version := e.latestReview(plan); version == e.planVersion(plan) {
				t.Errorf("latest review still names the amended version %d", version)
			}
		})
	}
	t.Run("changes", func(t *testing.T) {
		e, plan := reviewedPlan(t)
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictChanges, theFindings)
		if status, version := e.latestReview(plan); status != verdictChanges || version != e.planVersion(plan) {
			t.Errorf("latest review = %q, %d, want changes of version %d", status, version, e.planVersion(plan))
		}
	})
}

// TestPlanReviewRetryKeepsTheVersion: a retry carries the same input, so
// its verdict names the version the first job read, not one an amendment
// reached since.
func TestPlanReviewRetryKeepsTheVersion(t *testing.T) {
	e, plan := reviewedPlan(t)
	e.offerSecondReviewer()
	read := e.planVersion(plan)
	g := e.lease(e.runner2, nil, nil)
	e.amend(plan, PlanAmendment{Cancel: []PlanCancel{{Task: "b", Reason: "not needed"}}})
	e.complete(g, Completion{Result: "no verdict block"})
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	if status, version := e.latestReview(plan); status != verdictApprove || version != read {
		t.Errorf("latest review = %q, %d, want approve of version %d", status, version, read)
	}
}

// TestPlanReviewFoldedOrSkippedCarriesNoVersion: a verdict over waiting
// amendment work at spent rounds, and a skipped review, are reviews of no
// version.
func TestPlanReviewFoldedOrSkippedCarriesNoVersion(t *testing.T) {
	t.Run("waiting amendment at spent rounds", func(t *testing.T) {
		e, plan := reviewedPlan(t)
		e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictChanges, theFindings)
		e.amend(plan, PlanAmendment{Respec: []PlanRespec{{Task: "a", Spec: "do a, and only a"}}})
		g := e.lease(e.runner2, nil, nil)
		e.amend(plan, PlanAmendment{Add: []PlanTask{{Name: "c", Spec: "do c"}}})
		e.reviewVerdict(g, verdictApprove, theFindings)
		if status, version := e.latestReview(plan); status != verdictApprove || version != 0 {
			t.Errorf("latest review = %q, %d, want approve with no version", status, version)
		}
	})
	t.Run("skipped", func(t *testing.T) {
		e := newPlanReviewEnv(t)
		e.offerForeman(e.runner1)
		plan := e.createPlan(nTasks(2)).PlanID
		if status, version := e.latestReview(plan); status != planReviewSkipped || version != 0 {
			t.Errorf("latest review = %q, %d, want skipped with no version", status, version)
		}
	})
}

// TestStatusPlanVersion: status carries the plan's version and whether a
// rule holds tasks of it.
func TestStatusPlanVersion(t *testing.T) {
	e, plan := reviewedPlan(t)
	e.reviewVerdict(e.lease(e.runner2, nil, nil), verdictApprove, theFindings)
	check := func(held bool) {
		t.Helper()
		st, err := e.eng.Status(e.ctx, e.project)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(st.Plans, func(p StatusPlan) bool { return p.ID == plan })
		if i < 0 || st.Plans[i].Version != e.planVersion(plan) || st.Plans[i].HasHeldTasks != held {
			t.Errorf("status plans = %+v, want plan %d at version %d, held %v", st.Plans, plan, e.planVersion(plan), held)
		}
	}
	check(false)
	id := e.int("SELECT id FROM tasks WHERE plan_id = ? AND name = 'b'", plan)
	e.exec("UPDATE tasks SET state = ? WHERE id = ?", taskNeedsForeman, id)
	e.exec("INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES (?, ?, ?, '{}', ?)",
		evTaskPlanHeld, e.project, id, seedTS)
	check(true)
}
