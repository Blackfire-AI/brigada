package engine

import (
	"database/sql"
	"strings"
	"testing"
)

const infraCause = "Cannot connect to API"

// TestPlanReviewInfraRetryDoesNotSayTheWindowWasOutlasted: a requeued
// plan review's event names the failure and the retry's time, on the
// same backoff (§5.1); only a spent window says `outlasted`.
func TestPlanReviewInfraRetryDoesNotSayTheWindowWasOutlasted(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	res := e.createPlan(nTasks(2))
	g := e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("no plan review round to lease: %+v", g)
	}
	if ans := e.complete(g, Completion{Error: infraCause, ErrorKind: ErrorKindInfra}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	at := fmtTime(e.clock.Now().Add(infraDelayFor(1)))
	if nb := e.str("SELECT not_before FROM jobs WHERE key = ? AND status = 'queued'", planReviewKey(res.PlanID)); nb != at {
		t.Errorf("retry not_before = %s, want %s", nb, at)
	}
	p, ok := e.eventPayloadOf(evPlanReviewQueued)
	if !ok || strings.Contains(p.Reason, "outlasted") || !strings.Contains(p.Reason, infraCause) ||
		!strings.Contains(p.Reason, "retried") || !strings.Contains(p.Reason, at) {
		t.Errorf("plan_review_queued reason = %q, want the failure and the retry at %s, no outlasted window", p.Reason, at)
	}
}

// TestPlanReviewInfraHoldWithoutAStreakNamesTheFailure: a stopped round
// reporting the infra kind ends stalled, so its key has no streak and
// the hold does not claim a spent window.
func TestPlanReviewInfraHoldWithoutAStreakNamesTheFailure(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.createPlan(nTasks(2))
	g := e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("no plan review round to lease: %+v", g)
	}
	if ans := e.complete(g, Completion{Result: `{"status":"stalled"}`, Outcome: OutcomeStalled, ErrorKind: ErrorKindInfra}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p, ok := e.eventPayloadOf(evPlanReviewed)
	if !ok || strings.Contains(p.Reason, "outlasted") || !strings.HasPrefix(p.Reason, "infrastructure failure") {
		t.Errorf("plan_reviewed reason = %q, want the failure named, no outlasted window", p.Reason)
	}
}

// TestWorkInfraParkWithoutAStreakDoesNotSayOutlasted is the same for a
// work job's park: the run's own words stand.
func TestWorkInfraParkWithoutAStreakDoesNotSayOutlasted(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "fam", "implement")
	e.submit(e.work())
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	if ans := e.complete(g, Completion{Result: `{"status":"stalled","reason":"the fetch hung"}`, Outcome: OutcomeStalled, ErrorKind: ErrorKindInfra}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p, ok := e.eventPayloadOf(evTaskFailed)
	if !ok || strings.Contains(p.Reason, "outlasted") || !strings.Contains(p.Reason, "the fetch hung") {
		t.Errorf("task_failed reason = %q, want the failure named, no outlasted window", p.Reason)
	}
}

// TestReviewInfraParkWithoutAStreakNamesTheFailure calls the review's
// park with no failed job on the key, a state no completion with an
// error produces.
func TestReviewInfraParkWithoutAStreakNamesTheFailure(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	lone := e.agented("lone", "google", "implement", "review")
	e.submit(e.work())
	e.runWork(author, doneOn("task/1-1", passCheck))
	g := e.leaseAny(lone)
	if g == nil || g.Kind != KindReview {
		t.Fatalf("the review job was not leased: %+v", g)
	}
	err := e.eng.store.Update(e.ctx, func(tx *sql.Tx) error {
		job, err := loadJobTx(tx, g.JobID)
		if err != nil {
			return err
		}
		return e.eng.retryReviewInfraTx(tx, job, Completion{Error: infraCause, ErrorKind: ErrorKindInfra}, e.clock.Now())
	})
	if err != nil {
		t.Fatalf("park the review: %v", err)
	}
	p, ok := e.eventPayloadOf(evReviewNoVerdict)
	if !ok || strings.Contains(p.Reason, "outlasted") || !strings.Contains(p.Reason, "infrastructure failure: "+infraCause) {
		t.Errorf("review_no_verdict reason = %q, want the failure named, no outlasted window", p.Reason)
	}
}
