package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// promptTooBig is the runner's completion of a prompt its CLI could not
// be started with (§5.2).
var promptTooBig = Completion{
	Error:       "start the reviewer: the prompt is too big for kimi (model kimi-k2): one argument of its command line takes 140,001 bytes with the closing zero byte, and this system allows 131,072",
	ErrorKind:   ErrorKindPromptTooBig,
	PromptSize:  140001,
	PromptLimit: 131072,
}

// assertHealthy checks that nothing was charged to the agent's health.
func assertHealthy(e *env, agent int64, after string) {
	e.t.Helper()
	if health, reason, cooling := e.agentState(agent); health != "ready" || reason != "" || cooling != "" {
		e.t.Errorf("agent after %s = %s (%q), cooling %q, want ready and not cooling", after, health, reason, cooling)
	}
}

// TestPromptTooBigLeavesTheWorkersHealth: two work jobs in a row whose
// prompt was too big leave the agent ready, and such a failure between
// real ones neither counts as one nor hides them.
func TestPromptTooBigLeavesTheWorkersHealth(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "claude", "sonnet", "work")
	e.runPinned(e.runner1, "claude", promptTooBig)
	e.runPinned(e.runner1, "claude", promptTooBig)
	assertHealthy(e, agent, "two prompts too big")
	if n := e.countEvents(evAgentBroken); n != 0 {
		t.Errorf("agent_broken events = %d, want none", n)
	}

	streak := newEnv(t)
	streak.offerForeman(streak.runner1)
	real := Completion{Error: "the harness is on fire"}
	agent = failTurns(streak, real, promptTooBig)
	assertHealthy(streak, agent, "a real failure and a prompt too big")
	failTurns(streak, real)
	if h, why, _ := streak.agentState(agent); h != "broken" || why != brokenFailures {
		t.Errorf("health after two real failures with a prompt too big between = %q (%q), want broken(%q)", h, why, brokenFailures)
	}
}

// TestPromptTooBigLeavesTheReviewersHealth: the same for two reviews in
// a row on one agent.
func TestPromptTooBigLeavesTheReviewersHealth(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "review")
	for i := 0; i < 2; i++ {
		if i > 0 {
			e.task = e.addTask("{}")
		}
		review := e.runToReview(author)
		g := e.leaseAny(reviewer)
		if g == nil || g.JobID != review {
			t.Fatalf("the reviewer leased %+v, want the review %d", g, review)
		}
		if ans := e.complete(g, promptTooBig); ans != AnsOK {
			t.Fatalf("complete the review: %s", ans)
		}
	}
	assertHealthy(e, e.agentOf(reviewer), "two reviews too big")
	if n := e.countEvents(evAgentBroken); n != 0 {
		t.Errorf("agent_broken events = %d, want none", n)
	}
}

// TestPromptTooBigReviewGoesToAnotherAgent: a code review that fails
// this way is queued at once, with the agent excluded, past the bound of
// three agents: a third refusal still leaves the fourth agent to ask.
func TestPromptTooBigReviewGoesToAnotherAgent(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.runToReview(author)
	excluded := []string{}
	for i, family := range []string{"google", "moonshot", "zhipu"} {
		reviewer := e.agented("reviewer"+fmt.Sprint(i), family, "review")
		g := e.leaseAny(reviewer)
		if g == nil || g.Kind != KindReview {
			t.Fatalf("reviewer %d leased %+v, want the review", i, g)
		}
		// Another reviewer is there to take the retry.
		e.agented("reviewer"+fmt.Sprint(i+1), []string{"moonshot", "zhipu", "mistral"}[i], "review")
		if ans := e.complete(g, promptTooBig); ans != AnsOK {
			t.Fatalf("complete the review: %s", ans)
		}
		excluded = append(excluded, fmt.Sprint(e.agentOf(reviewer)))
		queued := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'review' AND status = 'queued'")
		if queued != 1 {
			t.Fatalf("queued reviews after failure %d = %d, want one", i+1, queued)
		}
		if got, want := e.str("SELECT exclude_agents FROM jobs WHERE kind = 'review' AND status = 'queued'"), "["+strings.Join(excluded, ",")+"]"; got != want {
			t.Errorf("exclude_agents after failure %d = %s, want %s", i+1, got, want)
		}
		if nb := e.str("SELECT COALESCE(not_before, '') FROM jobs WHERE kind = 'review' AND status = 'queued'"); nb != "" {
			t.Errorf("the retry waits until %s, want no backoff", nb)
		}
	}
	if n := e.countEvents(evTaskInfraRetry); n != 0 {
		t.Errorf("task_infra_retry events = %d, want none", n)
	}
}

// TestPromptTooBigPlanReviewIsNoOutage: a plan review that fails this
// way gets no infra backoff, no event speaks of an outage, and its next
// run goes to another agent.
func TestPromptTooBigPlanReviewIsNoOutage(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.offerSecondReviewer()
	res := e.createPlan(nTasks(2))
	g := e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the plan review", g)
	}
	first := e.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID)
	if ans := e.complete(g, promptTooBig); ans != AnsOK {
		t.Fatalf("complete the plan review: %s", ans)
	}
	if nb := e.str("SELECT COALESCE(not_before, '') FROM jobs WHERE key = ? AND status = 'queued'", planReviewKey(res.PlanID)); nb != "" {
		t.Errorf("the retry waits until %s, want no backoff", nb)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE payload LIKE '%outage%' OR payload LIKE '%infra%'"); n != 0 {
		t.Errorf("events that speak of an outage = %d, want none", n)
	}
	if p, ok := e.eventPayloadOf(evPlanReviewQueued); !ok || !strings.Contains(p.Reason, "140,001 bytes") || !strings.Contains(p.Reason, "retried on another reviewer") {
		t.Errorf("plan_review_queued payload = %+v (%t), want the size and the other reviewer", p, ok)
	}
	// No clock moves: the next run is there at once.
	g = e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview {
		t.Fatalf("lease = %+v, want the retry", g)
	}
	if got := e.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID); got == first {
		t.Errorf("the retry ran on the agent %d that could not take the prompt", got)
	}
}

// TestPromptTooBigEndsTheInfraStreak: it is no infra failure, so only
// the infra failures after it count for the backoff and the window.
func TestPromptTooBigEndsTheInfraStreak(t *testing.T) {
	e := newEnv(t)
	e.offerForeman(e.runner1)
	infra := Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}
	failTurns(e, infra, infra, promptTooBig, infra)
	var n int
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		n, err = infraStreakTx(tx, e.str("SELECT key FROM jobs ORDER BY id DESC LIMIT 1"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("infra streak after infra, infra, prompt too big, infra = %d, want 1", n)
	}
}
