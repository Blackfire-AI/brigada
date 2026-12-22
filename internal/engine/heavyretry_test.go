package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func newHeavyRetryEnv(t *testing.T, weights map[string]int, heavy ...string) *env {
	t.Helper()
	e := newEnvCfg(t, func(c *Config) {
		c.Caps.Tier = map[string]string{}
		for _, name := range heavy {
			c.Caps.Tier[name+"/"+name+"-1"] = "heavy"
		}
		c.Caps.Cost = weights
	})
	e.exec(`UPDATE tasks SET effective_tier = 'heavy', effective_effort = 'high', caps = '{"fix_rounds":0}' WHERE id = ?`, e.task)
	return e
}

func heavyRetryJob(e *env) int64 {
	e.t.Helper()
	return e.int("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND kind = 'work' AND retry = 1", e.task)
}

func heavyRetryExclusions(e *env, job int64) []int64 {
	e.t.Helper()
	var got []int64
	if err := json.Unmarshal([]byte(e.str("SELECT exclude_agents FROM jobs WHERE id = ?", job)), &got); err != nil {
		e.t.Fatalf("decode exclusions of job %d: %v", job, err)
	}
	return got
}

func failCheckNumber(n int) string {
	return fmt.Sprintf(`{"exit_code":3,"timed_out":false,"output_tail":"FAIL TestBoom%d\ndistinct failure %d"}`, n, n)
}

func TestHeavyRetryBefore(t *testing.T) {
	tests := []struct {
		name string
		a, b agentCand
		want bool
	}{
		{"record before weight", agentCand{id: 1, attempts: 1, success: 1, weight: 2}, agentCand{id: 2, weight: 10}, true},
		{"weight after an exact score tie", agentCand{id: 1, weight: 10}, agentCand{id: 2, attempts: 2, success: 1, weight: 2}, true},
		{"id after score and weight ties", agentCand{id: 1, weight: 2}, agentCand{id: 2, weight: 2}, true},
		{"weaker record", agentCand{id: 1, weight: 10}, agentCand{id: 2, attempts: 1, success: 1, weight: 2}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := heavyRetryBefore(tc.a, tc.b); got != tc.want {
				t.Errorf("heavyRetryBefore() = %t, want %t", got, tc.want)
			}
			if heavyRetryBefore(tc.a, tc.b) && heavyRetryBefore(tc.b, tc.a) {
				t.Error("both candidates rank before each other")
			}
		})
	}
}

func TestHeavyRetryParksWithOneHeavyAgent(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author")
	author := e.agented("author", "author", "implement")
	e.agented("standard", "standard", "implement")
	e.submit(e.work())
	e.runWork(author, doneOn("", failCheck))

	if e.taskState(e.task) != taskNeedsForeman || e.countEvents(evTaskOutOfRounds) != 1 || e.countEvents(evTaskHeavyRetry) != 0 {
		t.Fatalf("task = %s, events %v", e.taskState(e.task), e.eventKinds())
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ?", e.task); n != 1 {
		t.Errorf("jobs = %d, want the failed work alone", n)
	}
	if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 0 {
		t.Errorf("heavy retry marker = %d, want 0", got)
	}
	if a, s := e.outcomeOf(e.agentOf(author), classImplement); a != 1 || s != 0 {
		t.Errorf("outcome = %d/%d, want 1/0", a, s)
	}
}

func TestHeavyRetryChoosesWeightAndRecordsTheAttempt(t *testing.T) {
	e := newHeavyRetryEnv(t, map[string]int{"author/author-1": 5, "other/other-1": 10}, "author", "other")
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement")
	e.submit(e.work())
	e.runWork(author, doneOn("", failCheck))

	job := heavyRetryJob(e)
	otherAgent := e.agentOf(other)
	if job == 0 || e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", job) != otherAgent {
		t.Fatalf("heavy retry job %d is not pinned to %d", job, otherAgent)
	}
	if got := heavyRetryExclusions(e, job); !slices.Equal(got, []int64{e.agentOf(author)}) {
		t.Errorf("exclusions = %v, want the failed agent alone", got)
	}
	if e.countEvents(evTaskHeavyRetry) != 1 || e.countEvents(evTaskRestarted) != 1 {
		t.Fatalf("events = %v, want one heavy retry and one restart", e.eventKinds())
	}
	p, ok := e.eventPayloadOf(evTaskHeavyRetry)
	if !ok || p.Agent != otherAgent || p.Harness != "other" || p.Model != "other-1" ||
		p.FailedAgent != e.agentOf(author) || p.FromHarness != "author" || p.FromModel != "author-1" ||
		!slices.Equal(p.ExcludeAgents, []int64{e.agentOf(author)}) || p.Score != Score(0, 0) ||
		p.Weight == nil || *p.Weight != 10 || p.Reason != roundFix+" spent" || p.Run != 2 {
		t.Errorf("heavy retry payload = %+v (%t)", p, ok)
	}
	r, ok := e.eventPayloadOf(evTaskRestarted)
	if !ok || r.Status != taskReady || r.Run != 2 || r.Reason != roundFix+" spent" ||
		r.Caller != RestartAuto || r.Agent != otherAgent || r.RestartClass != restartHeavyRetry {
		t.Errorf("restart payload = %+v (%t)", r, ok)
	}
	if n := e.int("SELECT COUNT(*) FROM foreman_inbox"); n != 0 {
		t.Errorf("inbox rows = %d, want none", n)
	}
	if got := e.str("SELECT state || '|' || effective_tier || '|' || effective_effort FROM tasks WHERE id = ?", e.task); got != "ready|heavy|high" {
		t.Errorf("task = %q, want ready|heavy|high", got)
	}
	if got := e.str("SELECT restart || '|' || retry FROM jobs WHERE id = ?", job); got != "1|1" {
		t.Errorf("restart/retry = %q, want 1|1", got)
	}
	if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 1 {
		t.Errorf("heavy retry marker = %d, want 1", got)
	}
	if prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", job); !strings.Contains(prompt,
		"previous attempt (tier heavy, effort high) fix_rounds spent:") || !strings.Contains(prompt, "FAIL TestBoom") {
		t.Errorf("heavy retry prompt lacks the ladder note: %q", prompt)
	}
	g := e.leaseAny(other)
	if g == nil || g.JobID != job || g.Branch != fmt.Sprintf("brigada/task-%d-r1", e.task) || g.Mode != ModeFresh {
		t.Fatalf("heavy retry lease = %+v, want the pinned fresh -r1 job", g)
	}
}

func TestHeavyRetryRecordBeatsWeight(t *testing.T) {
	e := newHeavyRetryEnv(t, map[string]int{"author/author-1": 10, "other/other-1": 2}, "author", "other")
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement")
	e.record(e.agentOf(other), 1, 1)
	p := e.work()
	p.RequireAgent = e.agentOf(author)
	e.submit(p)
	e.runWork(author, doneOn("", failCheck))
	if got := e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", heavyRetryJob(e)); got != e.agentOf(other) {
		t.Errorf("pin = %d, want the better-record agent %d", got, e.agentOf(other))
	}
}

func TestHeavyRetryPrefersAnUntriedAgent(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "a", "b", "c")
	a := e.agented("a", "a", "implement")
	b := e.agented("b", "b", "implement")
	c := e.agented("c", "c", "implement")
	e.exec("UPDATE tasks SET effective_effort = 'medium' WHERE id = ?", e.task)
	e.submit(e.work())
	e.runWork(a, doneOn("", failCheckNumber(1)))
	if got := e.str("SELECT effective_effort FROM tasks WHERE id = ?", e.task); got != "high" {
		t.Fatalf("effort after the first failure = %q, want high", got)
	}
	e.runWork(b, doneOn("", failCheckNumber(2)))

	job := heavyRetryJob(e)
	if got := e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", job); got != e.agentOf(c) {
		t.Errorf("pin = %d, want untried agent %d", got, e.agentOf(c))
	}
	want := []int64{e.agentOf(b), e.agentOf(a)}
	if got := heavyRetryExclusions(e, job); !slices.Equal(got, want) {
		t.Errorf("exclusions = %v, want %v", got, want)
	}
}

func TestHeavyRetryUsesATriedAgentWhenNoneAreUntried(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "a", "b")
	a := e.agented("a", "a", "implement")
	b := e.agented("b", "b", "implement")
	e.exec("UPDATE tasks SET effective_effort = 'medium' WHERE id = ?", e.task)
	e.submit(e.work())
	e.runWork(a, doneOn("", failCheckNumber(1)))
	e.runWork(b, doneOn("", failCheckNumber(2)))

	job := heavyRetryJob(e)
	if got := e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", job); got != e.agentOf(a) {
		t.Errorf("pin = %d, want the tried alternative %d", got, e.agentOf(a))
	}
	if got, want := heavyRetryExclusions(e, job), []int64{e.agentOf(b)}; !slices.Equal(got, want) {
		t.Errorf("exclusions = %v, want %v", got, want)
	}
}

func TestHeavyRetrySpendsNoRestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps string
		n    int
	}{
		{"default three", `{"fix_rounds":0}`, 3},
		{"task override", `{"fix_rounds":0,"restart":2}`, 2},
		{"zero", `{"fix_rounds":0,"restart":0}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHeavyRetryEnv(t, nil, "author", "other")
			author := e.agented("author", "author", "implement")
			other := e.agented("other", "other", "implement")
			e.exec("UPDATE tasks SET caps = ? WHERE id = ?", tc.caps, e.task)
			e.submit(e.work())
			for i := 0; i < tc.n; i++ {
				p := e.work()
				p.Restart = true
				e.submit(p)
			}
			before := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1 AND retry = 0", e.task)
			if before != int64(tc.n) {
				t.Fatalf("counted restarts before = %d, want %d", before, tc.n)
			}
			e.runWork(author, doneOn("", failCheck))
			if heavyRetryJob(e) == 0 || e.taskState(e.task) != taskReady {
				t.Fatalf("no extra attempt at the restart cap: state %s, events %v", e.taskState(e.task), e.eventKinds())
			}
			after := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1 AND retry = 0", e.task)
			if after != before {
				t.Errorf("counted restarts = %d after, %d before", after, before)
			}
			g := e.leaseAny(other)
			if g == nil || g.JobID != heavyRetryJob(e) {
				t.Fatalf("extra attempt lease = %+v", g)
			}
			e.complete(g, doneOn("", failCheckNumber(2)))
			if e.taskState(e.task) != taskNeedsForeman || e.countEvents(evTaskHeavyRetry) != 1 || e.countEvents(evTaskOutOfRounds) != 1 {
				t.Fatalf("after the extra failure = %s, events %v", e.taskState(e.task), e.eventKinds())
			}
			if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix'", e.task); n != 0 {
				t.Errorf("fix jobs = %d, want none from the work job's retry flag", n)
			}
			if got := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1 AND retry = 0", e.task); got != before {
				t.Errorf("counted restarts after the park = %d, want %d", got, before)
			}
			var capped bool
			if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
				_, got, err := e.eng.roundCapReached(tx, SubmitParams{TaskID: e.task, Restart: true})
				capped = got
				return err
			}); err != nil || !capped {
				t.Errorf("restart cap after the attempt = %t, %v; want still capped", capped, err)
			}
		})
	}
}

func TestHeavyRetryDoesNotRepeatAfterItsFixRound(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author", "other", "third")
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement")
	third := e.agented("third", "third", "implement")
	e.exec(`UPDATE tasks SET caps = '{"fix_rounds":1}' WHERE id = ?`, e.task)
	e.submit(e.work())
	e.runWork(author, doneOn("", failCheckNumber(1)))
	e.runWork(author, doneOn("", failCheckNumber(2)))
	if heavyRetryJob(e) == 0 {
		t.Fatal("the first exhausted ladder did not queue its extra attempt")
	}
	e.runWork(other, doneOnSession("", failCheckNumber(3), "other-session"))
	fix := e.lease(other, []string{"other"}, nil)
	if fix == nil || fix.Kind != KindFix {
		t.Fatalf("the extra attempt's fix round = %+v; fix rows %s/%s/%s, other agent %s", fix,
			e.str("SELECT status FROM jobs WHERE task_id = ? AND kind = 'fix' ORDER BY id DESC LIMIT 1", e.task),
			e.str("SELECT harness FROM jobs WHERE task_id = ? AND kind = 'fix' ORDER BY id DESC LIMIT 1", e.task),
			e.str("SELECT COALESCE(require_agent, 0) FROM jobs WHERE task_id = ? AND kind = 'fix' ORDER BY id DESC LIMIT 1", e.task),
			e.str("SELECT health || '|' || COALESCE(cooling_until, '') FROM agents WHERE id = ?", e.agentOf(other)))
	}
	e.complete(fix, doneOn("", failCheckNumber(4)))

	if e.taskState(e.task) != taskNeedsForeman || e.countEvents(evTaskOutOfRounds) != 1 || e.countEvents(evTaskHeavyRetry) != 1 {
		t.Fatalf("final task = %s, events %v", e.taskState(e.task), e.eventKinds())
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'work'", e.task); n != 2 {
		t.Errorf("work jobs = %d, want the original and its one extra attempt", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND agent_id = ?", e.task, e.agentOf(third)); n != 0 {
		t.Errorf("jobs on the further agent = %d, want none", n)
	}
}

func TestHeavyRetryMarkerAndPinSurviveEngineRestart(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author", "other")
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement")
	e.submit(e.work())
	e.runWork(author, doneOn("", failCheck))
	job := heavyRetryJob(e)
	e.restartEngine()

	g := e.leaseAny(other)
	if g == nil || g.JobID != job || e.jobAgent(g.JobID) != e.agentOf(other) {
		t.Fatalf("lease after the engine restart = %+v, want job %d on agent %d", g, job, e.agentOf(other))
	}
	e.complete(g, doneOn("", failCheckNumber(2)))
	if e.taskState(e.task) != taskNeedsForeman || e.countEvents(evTaskHeavyRetry) != 1 {
		t.Fatalf("after the recovered attempt = %s, events %v", e.taskState(e.task), e.eventKinds())
	}
}

func TestHeavyRetryIsRenewedByTheForemansRestart(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "a", "b")
	a := e.agented("a", "a", "implement")
	b := e.agented("b", "b", "implement")
	e.submit(e.work())
	e.runWork(a, doneOn("", failCheckNumber(1)))
	e.runWork(b, doneOn("", failCheckNumber(2)))
	if e.taskState(e.task) != taskNeedsForeman {
		t.Fatalf("first extra attempt did not park: %s", e.taskState(e.task))
	}
	if _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "try again"); err != nil {
		t.Fatalf("foreman restart: %v", err)
	}
	if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 0 {
		t.Fatalf("marker after the foreman's restart = %d, want 0", got)
	}
	e.runWork(a, doneOn("", failCheckNumber(3)))
	job := e.int("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND retry = 1", e.task)
	if e.countEvents(evTaskHeavyRetry) != 2 || e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", job) != e.agentOf(b) {
		t.Fatalf("renewed retry = job %d, events %v; want one on b", job, e.eventKinds())
	}
}

func TestHeavyRetryFromFailedResult(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author", "other")
	author := e.agented("author", "author", "implement")
	e.agented("other", "other", "implement")
	e.submit(e.work())
	e.runWork(author, Completion{Result: `{"status":"failed","summary":"could not fix the parser"}`})
	p, ok := e.eventPayloadOf(evTaskHeavyRetry)
	if !ok || p.Reason != workerFailed || p.Run != 2 {
		t.Fatalf("heavy retry after a failed result = %+v (%t)", p, ok)
	}
	if prompt := e.str("SELECT prompt FROM jobs WHERE id = ?", heavyRetryJob(e)); !strings.Contains(prompt, "could not fix the parser") {
		t.Errorf("retry prompt lost the failure summary: %q", prompt)
	}
}

func TestHeavyRetryFromReviewRounds(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author", "other")
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement", "review")
	e.exec(`UPDATE tasks SET caps = '{"review_rounds":0}' WHERE id = ?`, e.task)
	e.submit(e.work())
	e.runWork(author, doneOn("", passCheck))
	e.runReview(other, changesVerdict)

	job := heavyRetryJob(e)
	p, ok := e.eventPayloadOf(evTaskHeavyRetry)
	if !ok || p.Reason != roundReview+" spent" || p.FailedAgent != e.agentOf(author) || p.Agent != e.agentOf(other) ||
		p.FromHarness != "author" || p.FromModel != "author-1" || p.Harness != "other" || p.Model != "other-1" {
		t.Fatalf("heavy retry after review rounds = %+v (%t)", p, ok)
	}
	if got := e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", job); got != e.agentOf(other) {
		t.Errorf("pin = %d, want the heavy reviewer %d, not the failed author", got, e.agentOf(other))
	}
	if got, want := heavyRetryExclusions(e, job), []int64{e.agentOf(author)}; !slices.Equal(got, want) {
		t.Errorf("exclusions = %v, want %v", got, want)
	}
}

func TestHeavyRetryFromNoResultOnlyAtHeavy(t *testing.T) {
	for _, tier := range []string{"heavy", "standard"} {
		t.Run(tier, func(t *testing.T) {
			e := newHeavyRetryEnv(t, nil, "author", "other")
			author := e.agented("author", "author", "implement")
			other := e.agented("other", "other", "implement")
			e.exec("UPDATE tasks SET effective_tier = ? WHERE id = ?", tier, e.task)
			e.submit(e.work())
			e.runWork(author, Completion{Result: "no result block"})
			if tier == "heavy" {
				if heavyRetryJob(e) == 0 || e.taskState(e.task) != taskReady {
					t.Fatalf("heavy no-result = %s, events %v", e.taskState(e.task), e.eventKinds())
				}
				if p, _ := e.eventPayloadOf(evTaskHeavyRetry); p.Reason != "no-result" {
					t.Errorf("heavy retry reason = %q, want no-result", p.Reason)
				}
				if g := e.leaseAny(other); g == nil {
					t.Fatal("the second heavy agent could not lease the no-result attempt")
				}
			} else if e.taskState(e.task) != taskNeedsForeman || e.countEvents(evTaskHeavyRetry) != 0 {
				t.Fatalf("standard no-result = %s, events %v", e.taskState(e.task), e.eventKinds())
			}
		})
	}
}

func TestHeavyRetryDeclinesCoolingAndZeroCap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		adjust func(*Config)
	}{
		{"cooling", nil},
		{"model cap zero", func(c *Config) { c.Caps.Model = map[string]int{"other-1": 0} }},
		{"account cap zero", func(c *Config) { c.Caps.Account = map[string]int{"other": 0} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) {
				c.Caps.Tier = map[string]string{"author/author-1": "heavy", "other/other-1": "heavy"}
				if tc.adjust != nil {
					tc.adjust(c)
				}
			})
			e.exec(`UPDATE tasks SET effective_tier = 'heavy', effective_effort = 'high', caps = '{"fix_rounds":0}' WHERE id = ?`, e.task)
			author := e.agented("author", "author", "implement")
			other := e.agented("other", "other", "implement")
			if tc.name == "cooling" {
				e.exec("UPDATE agents SET cooling_until = ? WHERE id = ?", fmtTime(e.clock.Now().Add(time.Hour)), e.agentOf(other))
			}
			e.submit(e.work())
			e.runWork(author, doneOn("", failCheck))
			if e.taskState(e.task) != taskNeedsForeman || e.countEvents(evTaskHeavyRetry) != 0 || heavyRetryJob(e) != 0 {
				t.Fatalf("task = %s, events %v", e.taskState(e.task), e.eventKinds())
			}
			if got := e.int("SELECT heavy_retry_spent FROM tasks WHERE id = ?", e.task); got != 0 {
				t.Errorf("marker = %d, want 0", got)
			}
		})
	}
}

func TestHeavyRetryQueuedOnceUnderAFullCap(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author", "other")
	e.eng.cfg.Caps.Account = map[string]int{"other": 1}
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement")
	otherTask := e.addTask("{}")
	e.submit(e.workOn(otherTask))
	if g := e.leaseAny(other); g == nil {
		t.Fatal("the other agent did not fill its account cap")
	}
	e.submit(e.work())
	e.runWork(author, doneOn("", failCheck))
	job := heavyRetryJob(e)
	if job == 0 || e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", job) != e.agentOf(other) {
		t.Fatalf("full-cap retry = %d, events %v", job, e.eventKinds())
	}
	for i := 0; i < 2; i++ {
		if g := e.leaseAny(other); g != nil {
			t.Fatalf("poll %d leased job %d through the full cap", i, g.JobID)
		}
	}
	if e.taskState(e.task) != taskReady || e.str("SELECT status FROM jobs WHERE id = ?", job) != statusQueued {
		t.Errorf("task/job under the cap = %s/%s", e.taskState(e.task), e.str("SELECT status FROM jobs WHERE id = ?", job))
	}
	if e.countEvents(evTaskHeavyRetry) != 1 || e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND job_id = ?", evJobCapHeld, job) != 1 {
		t.Errorf("events under the cap = %v", e.eventKinds())
	}
}

func TestHeavyRetryStatusIsReadyThenParked(t *testing.T) {
	e := newHeavyRetryEnv(t, nil, "author", "other")
	author := e.agented("author", "author", "implement")
	other := e.agented("other", "other", "implement")
	e.submit(e.work())
	e.runWork(author, doneOn("", failCheck))

	status, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status after queueing: %v", err)
	}
	if status.Jobs[statusQueued] != 1 || len(status.NeedsYou) != 0 {
		t.Errorf("status after queueing = jobs %v, needs you %+v", status.Jobs, status.NeedsYou)
	}
	found := false
	for _, plan := range status.Plans {
		for _, task := range plan.Tasks {
			if task.ID == e.task {
				found = true
				if task.State != taskReady || task.EffectiveTier != "heavy" || task.EffectiveEffort != "high" {
					t.Errorf("status task = %+v, want ready at heavy/high", task)
				}
			}
		}
	}
	if !found {
		t.Fatal("status omitted the task")
	}
	e.runWork(other, doneOn("", failCheckNumber(2)))
	status, err = e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status after the final failure: %v", err)
	}
	if len(status.NeedsYou) != 1 || status.NeedsYou[0].Kind != "task" || status.NeedsYou[0].ID != e.task ||
		!strings.Contains(status.NeedsYou[0].Reason, roundFix+" spent") || !strings.Contains(status.NeedsYou[0].Reason, "added the thing") {
		t.Errorf("needs you after the final failure = %+v", status.NeedsYou)
	}
}
