package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/caps"
)

// The runner-layer hold of a runner that reported a restart drain (§5.1,
// §8.1): a draining runner counts as full whatever its running job count,
// its repeated drain reports re-mark it on a restarted engine, and the
// hold ends on its register or, if it never comes back, when its runners
// sightings run out. All tests run an in-process engine on a stepped clock
// with heartbeats between steps, stepping at most one sweep interval at a
// time so no step ever reads as a host suspension.

func newRunnerDrainEnv(t *testing.T) *env {
	t.Helper()
	return newEnvCfg(t, func(c *Config) {
		c.PlanReview = nil // plan review on
		c.QueueTTL = 10 * time.Minute
		c.RunnerStale = 15 * time.Minute
		c.LeaseTTL = time.Hour
		c.SweepInterval = time.Minute // longer than the 30s default for the long cases
	})
}

func drainAdverts() []AgentAdvert {
	return []AgentAdvert{
		{Adapter: "claude", Harness: "claude", Model: "sonnet", Family: "claude", Account: "claude", Classes: []string{"implement", "review", "answer"}},
		{Adapter: "codex", Harness: "codex", Model: "gpt-5", Family: "codex", Account: "codex", Classes: []string{"review"}},
	}
}

// setupDrainRunner registers runner-1 with maxParallel slots and two
// agents covering work, plan review and the claude/sonnet turn pair, and
// leases running filler jobs on it (recording its poll harnesses).
func setupDrainRunner(t *testing.T, e *env, running, maxParallel int) ([]*LeaseGrant, []AgentAdvert) {
	t.Helper()
	adverts := drainAdverts()
	id, err := e.eng.Register(e.ctx, "runner-1", maxParallel, adverts)
	if err != nil {
		t.Fatalf("register runner-1: %v", err)
	}
	if id != e.runner1 {
		t.Fatalf("registered runner id = %d, want fixture runner %d", id, e.runner1)
	}
	var live []*LeaseGrant
	for i := 0; i < running; i++ {
		sr := e.submit(e.workOn(e.addTask("{}")))
		if sr.Answer != AnsCreated {
			t.Fatalf("submit filler work: answer = %s", sr.Answer)
		}
		g := e.lease(e.runner1, []string{"claude", "codex"}, nil)
		if g == nil || g.JobID != sr.JobID {
			t.Fatalf("filler lease = %+v, want work job %d", g, sr.JobID)
		}
		live = append(live, g)
	}
	return live, adverts
}

type drainTargets struct {
	work, planReview, foreman int64
	plan                      int64
	foremanText               string
}

func (d drainTargets) ids() []int64 { return []int64{d.work, d.planReview, d.foreman} }

func submitDrainTargets(t *testing.T, e *env) drainTargets {
	t.Helper()
	work := e.submit(e.workOn(e.addTask("{}"))).JobID

	pr := e.createPlan([]PlanTask{{Name: "a", Spec: "do a"}, {Name: "b", Spec: "do b", Deps: []string{"a"}}})
	if pr.State != planReviewing {
		t.Fatalf("plan state = %q, want %s", pr.State, planReviewing)
	}
	review := e.int("SELECT id FROM jobs WHERE kind = 'plan_review' AND key = ? AND status = 'queued'", planReviewKey(pr.PlanID))
	if review == 0 {
		t.Fatal("no queued plan_review job for the created plan")
	}

	repoURL := e.str("SELECT repo_url FROM projects WHERE id = ?", e.project)
	foremanText := "foreman work while the runner drains"
	if _, err := e.eng.AskForeman(e.ctx, repoURL, foremanText, "phone"); err != nil {
		t.Fatalf("ask foreman: %v", err)
	}
	foreman := e.int("SELECT id FROM jobs WHERE key = ? AND kind = 'foreman' AND status = 'queued'", fmt.Sprintf("foreman:%d", e.project))
	if foreman == 0 {
		t.Fatal("no queued foreman turn after AskForeman")
	}

	return drainTargets{
		work: work, planReview: review, foreman: foreman,
		plan: pr.PlanID, foremanText: foremanText,
	}
}

// stepDrain advances d in sweep-interval steps, heartbeating every job in
// live between steps so a live draining runner stays seen and its leases
// stay alive.
func stepDrain(t *testing.T, e *env, d time.Duration, live ...*LeaseGrant) {
	t.Helper()
	interval := e.eng.cfg.SweepInterval
	for d > 0 {
		s := min(interval, d)
		e.clock.Advance(s)
		for _, g := range live {
			if ans := e.heartbeat(g); ans != AnsOK {
				t.Fatalf("heartbeat of running job %d = %s, want ok", g.JobID, ans)
			}
		}
		e.mustSweep()
		d -= s
	}
}

func assertDrainHeld(t *testing.T, e *env, d drainTargets) {
	t.Helper()
	for _, id := range d.ids() {
		if st := e.str("SELECT status FROM jobs WHERE id = ?", id); st != statusQueued {
			t.Fatalf("job %d status = %q, want queued during drain", id, st)
		}
		if layer := e.heldLayer(id); layer != caps.LayerRunner {
			t.Fatalf("job %d hold layer = %q, want %q during drain", id, layer, caps.LayerRunner)
		}
		if n := e.int("SELECT attempts FROM jobs WHERE id = ?", id); n != 0 {
			t.Fatalf("job %d lease attempts = %d, want 0 during drain", id, n)
		}
		if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND job_id = ?", evJobLeased, id); n != 0 {
			t.Fatalf("job %d leased %d times during drain, want 0", id, n)
		}
	}
	if n := e.int("SELECT COALESCE(MAX(attempts), 0) FROM foreman_inbox WHERE project_id = ?", e.project); n != 0 {
		t.Fatalf("foreman wake attempts = %d, want 0 during drain", n)
	}
	if st := e.str("SELECT state FROM plans WHERE id = ?", d.plan); st != planReviewing {
		t.Fatalf("plan state = %q during drain, want %s (review not skipped)", st, planReviewing)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND json_extract(payload, '$.plan') = ? AND json_extract(payload, '$.status') = ?",
		evPlanReviewed, d.plan, planReviewSkipped); n != 0 {
		t.Fatalf("plan review skipped %d times during drain, want 0", n)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evEngineSuspended); n != 0 {
		t.Fatalf("engine_suspended events = %d, want 0 (stepped clock jumped)", n)
	}
}

// A draining runner with two slots, with a slot still free when the drain
// began or freed by one running job ending after it, holds every kind of
// queued job past 30 minutes (three queue TTLs): none times out, none is
// skipped, and no attempt is counted.
func TestDrainHoldsQueuedJobsPastThirtyMinutes(t *testing.T) {
	for _, tc := range []struct {
		name             string
		runningAtDrain   int
		endOneAfterDrain bool
	}{
		{"slot freed by one job ending after drain began", 2, true},
		{"slot already free when the drain began", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRunnerDrainEnv(t)
			live, _ := setupDrainRunner(t, e, tc.runningAtDrain, 2)
			if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
				t.Fatalf("mark draining: %v", err)
			}
			if !e.eng.runnerDraining() {
				t.Fatal("engine does not show the drain report")
			}
			d := submitDrainTargets(t, e)
			if tc.endOneAfterDrain {
				if ans := e.complete(live[0], done()); ans != AnsOK {
					t.Fatalf("complete one running job before drain hold = %s", ans)
				}
				live = live[1:]
			}

			// From the first minute on, all three kinds sit on the runner
			// layer, and at 30 minutes none has failed or been skipped.
			stepDrain(t, e, time.Minute, live...)
			assertDrainHeld(t, e, d)
			for m := 2; m <= 30; m++ {
				stepDrain(t, e, time.Minute, live...)
			}
			assertDrainHeld(t, e, d)
			used := e.int("SELECT COUNT(*) FROM jobs WHERE lease_owner = ? AND status IN ('leased', 'running')", e.runner1)
			if used >= 2 {
				t.Fatalf("draining runner runs %d jobs of 2, test wanted a free slot", used)
			}
		})
	}
}

// A draining runner does not poll; even if the polling-runner exception is
// handed its id, the drain mark decides and the hold stands.
func TestDrainMarkWinsOverPollingException(t *testing.T) {
	e := newRunnerDrainEnv(t)
	live, _ := setupDrainRunner(t, e, 1, 2)
	if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
		t.Fatal(err)
	}
	d := submitDrainTargets(t, e)
	stepDrain(t, e, time.Minute, live...)
	assertDrainHeld(t, e, d)

	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		return e.eng.holdBusyRunnersTx(tx, e.clock.Now(), e.runner1)
	}); err != nil {
		t.Fatalf("hold with polling runner = %v", err)
	}
	assertDrainHeld(t, e, d)
}

// The hold ends when the runner registers again: its queue clock starts
// anew there, and every held job is then leased and executed exactly once,
// with no new message, duplicate review or duplicate lease.
func TestDrainHoldLiftsOnRegisterAndJobsRunOnce(t *testing.T) {
	e := newRunnerDrainEnv(t)
	live, adverts := setupDrainRunner(t, e, 1, 2)
	if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
		t.Fatal(err)
	}
	d := submitDrainTargets(t, e)
	stepDrain(t, e, 12*time.Minute, live...)
	assertDrainHeld(t, e, d)

	for _, g := range live {
		if ans := e.cancel(g.JobID); ans != AnsOK {
			t.Fatalf("end filler job %d = %s", g.JobID, ans)
		}
	}
	id, err := e.eng.Register(e.ctx, "runner-1", 2, adverts)
	if err != nil || id != e.runner1 {
		t.Fatalf("re-register = %d, %v", id, err)
	}
	if e.eng.runnerDraining() {
		t.Fatal("drain mark survived register")
	}
	e.mustSweep()
	nowStr := fmtTime(e.clock.Now())
	for _, jid := range d.ids() {
		if layer := e.heldLayer(jid); layer != "" {
			t.Fatalf("hold layer after register = %q on job %d, want lifted", layer, jid)
		}
		if at := e.str("SELECT COALESCE(cap_held_at, '') FROM jobs WHERE id = ?", jid); at != nowStr {
			t.Errorf("job %d cap_held_at = %q, want the lift time %q restarting the clock", jid, at, nowStr)
		}
	}

	wantCompletion := map[int64]Completion{
		d.work:       done(),
		d.planReview: {Result: fmt.Sprintf(`{"verdict":%q,"findings":%q}`, verdictApprove, theFindings)},
		d.foreman:    {Result: "done"},
	}
	leases := map[int64]int{}
	doneCount := 0
	for step := 0; step < 40 && doneCount < 3; step++ {
		g := e.lease(e.runner1, []string{"claude", "codex"}, nil)
		if g == nil {
			t.Fatalf("nothing leased on step %d with three held jobs waiting", step)
		}
		switch g.JobID {
		case d.work, d.planReview, d.foreman:
			leases[g.JobID]++
			if leases[g.JobID] > 1 {
				t.Fatalf("job %d leased a second time", g.JobID)
			}
			c := wantCompletion[g.JobID]
			if ans := e.complete(g, c); ans != AnsOK {
				t.Fatalf("complete job %d (%s) = %s", g.JobID, e.str("SELECT kind FROM jobs WHERE id = ?", g.JobID), ans)
			}
			doneCount++
		default:
			// A job queued by a completion's own pipeline step (a task
			// review after the work job, or the plan's first wave after
			// its review approved): cancel it so it holds no slot.
			e.cancel(g.JobID)
		}
	}
	if doneCount != 3 {
		t.Fatalf("completed %d of the 3 target jobs, want 3", doneCount)
	}

	for _, jid := range d.ids() {
		if st := e.str("SELECT status FROM jobs WHERE id = ?", jid); st != statusDone {
			t.Errorf("job %d status = %q, want done", jid, st)
		}
		if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND job_id = ?", evJobLeased, jid); n != 1 {
			t.Errorf("job %d job_leased events = %d, want 1", jid, n)
		}
		if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND job_id = ?", evJobCompleted, jid); n != 1 {
			t.Errorf("job %d job_completed events = %d, want 1", jid, n)
		}
		if n := e.int("SELECT attempts FROM jobs WHERE id = ?", jid); n != 1 {
			t.Errorf("job %d attempts = %d, want 1", jid, n)
		}
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE key = ?", planReviewKey(d.plan)); n != 1 {
		t.Errorf("plan review jobs on the key = %d, want 1 (no duplicate review)", n)
	}
	if v := e.str("SELECT review_verdict FROM plans WHERE id = ?", d.plan); v != verdictApprove {
		t.Errorf("plan review verdict = %q, want approve", v)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE key = ?", fmt.Sprintf("foreman:%d", e.project)); n != 1 {
		t.Errorf("foreman turn jobs on the key = %d, want 1 (no new message)", n)
	}
	p := e.str("SELECT prompt FROM jobs WHERE id = ?", d.foreman)
	if n := strings.Count(p, d.foremanText); n != 1 {
		t.Errorf("foreman prompt carries message %d times, want once", n)
	}
}

// A draining runner that keeps heartbeating its running jobs is not held
// away: the drain mark decides past the away window. Once it is never seen
// again, turns pass to the away hold after the away window, and after
// the runner-stale window task jobs' runner hold lifts and today's queue
// TTL (including plan review skip) applies from the lift.
func TestDrainHoldEndsWhenDrainingRunnerDisappears(t *testing.T) {
	e := newRunnerDrainEnv(t)
	live, _ := setupDrainRunner(t, e, 1, 2)
	if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
		t.Fatal(err)
	}
	d := submitDrainTargets(t, e)

	// Twelve minutes of heartbeats: past both the away window (5m) and the
	// queue TTL (10m), neither the away hold nor the TTL touches them.
	stepDrain(t, e, 12*time.Minute, live...)
	assertDrainHeld(t, e, d)

	// Now the runner is never seen again: no more heartbeats and no polls.
	if ans := e.cancel(live[0].JobID); ans != AnsOK {
		t.Fatalf("cancel filler = %s", ans)
	}
	lastSeen, err := parseTime(e.str("SELECT COALESCE(last_seen_at, '') FROM runners WHERE id = ?", e.runner1))
	if err != nil {
		t.Fatalf("parse last_seen_at: %v", err)
	}
	awayAfter := e.eng.cfg.RunnerStale
	if e.eng.cfg.QueueTTL/2 < awayAfter {
		awayAfter = e.eng.cfg.QueueTTL / 2
	}

	// Advance to lastSeen + awayAfter + 1m in sweep-interval steps.
	stepDrain(t, e, lastSeen.Add(awayAfter+time.Minute).Sub(e.clock.Now()))
	if st := e.str("SELECT status FROM jobs WHERE id = ?", d.foreman); st != statusQueued {
		t.Fatalf("away foreman turn status = %q, want queued", st)
	}
	if layer := e.heldLayer(d.foreman); layer != layerBroken {
		t.Errorf("foreman hold after away window = %q, want %q", layer, layerBroken)
	}
	for _, taskJob := range []int64{d.work, d.planReview} {
		if layer := e.heldLayer(taskJob); layer != caps.LayerRunner {
			t.Errorf("task-kind job %d hold while agents not yet stale = %q, want %q", taskJob, layer, caps.LayerRunner)
		}
	}

	// Step minute by minute until past RunnerStale; the runner hold on
	// task kinds lifts once their agents are broken stale and one sweep
	// lifts the hold, restarting cap_held_at at the lift.
	liftAt := time.Time{}
	for now := e.clock.Now(); now.Before(lastSeen.Add(e.eng.cfg.RunnerStale + 2*time.Minute)); now = e.clock.Now() {
		stepDrain(t, e, time.Minute)
		if e.heldLayer(d.work) == "" {
			liftAt = e.clock.Now()
			break
		}
	}
	if liftAt.IsZero() {
		t.Fatal("runner hold on work job never lifted after the runner disappeared")
	}
	if liftAt.Before(lastSeen.Add(e.eng.cfg.RunnerStale)) {
		t.Fatalf("runner hold lifted at %s, before stale window %s", liftAt, lastSeen.Add(e.eng.cfg.RunnerStale))
	}
	if layer := e.heldLayer(d.planReview); layer != "" {
		t.Errorf("plan review hold at task-kind lift = %q, want lifted", layer)
	}
	if at := e.str("SELECT COALESCE(cap_held_at, '') FROM jobs WHERE id = ?", d.work); at != fmtTime(liftAt) {
		t.Errorf("work cap_held_at at lift = %q, want %q", at, fmtTime(liftAt))
	}

	// For the whole queue TTL from the lift, work and plan review stay
	// queued; the turns stay held on the away hold with no wake attempts.
	stepDrain(t, e, e.eng.cfg.QueueTTL-2*time.Minute)
	for _, jid := range []int64{d.work, d.planReview} {
		if st := e.str("SELECT status FROM jobs WHERE id = ?", jid); st != statusQueued {
			t.Fatalf("job %d failed before a full queue TTL after the hold lift: %q", jid, st)
		}
	}
	// One step past the queue TTL from the lift: today's rule applies.
	stepDrain(t, e, 3*time.Minute)
	for _, jid := range []int64{d.work, d.planReview} {
		if st := e.str("SELECT status FROM jobs WHERE id = ?", jid); st != statusFailed {
			t.Errorf("job %d status after TTL past lift = %q, want failed", jid, st)
		}
		if res := e.str("SELECT COALESCE(result, '') FROM jobs WHERE id = ?", jid); !strings.Contains(res, "queue TTL") {
			t.Errorf("job %d result = %q, want queue TTL failure", jid, res)
		}
	}
	if v := e.str("SELECT review_verdict FROM plans WHERE id = ?", d.plan); v != planReviewSkipped {
		t.Errorf("plan review verdict = %q, want %q under today's TTL rule", v, planReviewSkipped)
	}
	if st := e.str("SELECT status FROM jobs WHERE id = ?", d.foreman); st != statusQueued {
		t.Errorf("foreman status = %q, want still queued under away hold", st)
	}
	if layer := e.heldLayer(d.foreman); layer != layerBroken {
		t.Errorf("foreman layer = %q, want %q", layer, layerBroken)
	}
	if n := e.int("SELECT COALESCE(MAX(attempts), 0) FROM foreman_inbox WHERE project_id = ?", e.project); n != 0 {
		t.Errorf("foreman wake attempts under away hold = %d, want 0", n)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evEngineSuspended); n != 0 {
		t.Errorf("engine_suspended events = %d, want 0", n)
	}
}

// A new engine on the same store has no drain marks until the draining
// runner's next report reaches it; after that report the queued jobs are
// held again and survive the full drain past the queue TTL.
func TestDrainHoldReturnsOnNewEngineAfterNextReport(t *testing.T) {
	e := newRunnerDrainEnv(t)
	live, _ := setupDrainRunner(t, e, 1, 2)
	if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
		t.Fatal(err)
	}
	d := submitDrainTargets(t, e)
	stepDrain(t, e, 6*time.Minute, live...)
	assertDrainHeld(t, e, d)

	eng2 := New(e.st, e.eng.cfg)
	t.Cleanup(eng2.StopReleaseCI)
	e.eng = eng2
	if eng2.runnerDraining() {
		t.Fatal("new engine started with drain marks of its own")
	}
	e.mustSweep()
	if layer := e.heldLayer(d.work); layer == caps.LayerRunner {
		t.Fatal("new engine still held the free-slot runner job before any new report")
	}

	// The runner's next report lands on the new engine.
	if err := eng2.MarkDraining(e.ctx, e.runner1); err != nil {
		t.Fatal(err)
	}
	stepDrain(t, e, 24*time.Minute, live...) // 30 minutes on the clock, 24 on the new engine
	assertDrainHeld(t, e, d)
	for _, key := range []string{planReviewKey(d.plan), fmt.Sprintf("foreman:%d", e.project), keyOf(e.int("SELECT task_id FROM jobs WHERE id = ?", d.work))} {
		if n := e.int("SELECT COUNT(*) FROM jobs WHERE key = ?", key); n != 1 {
			t.Errorf("jobs on key %q = %d, want 1 across the engine restart", key, n)
		}
	}
}

// Guards: today's queue TTL and runner holds without a drain, and with a
// second candidate runner that has a free slot.
func TestDrainHoldGuards(t *testing.T) {
	t.Run("no drain: free-slot candidate that never polls fails TTL", func(t *testing.T) {
		e := newRunnerDrainEnv(t)
		live, _ := setupDrainRunner(t, e, 1, 2) // 2 slots, 1 running job, not draining
		p := e.workOn(e.addTask("{}"))
		sr := e.submit(p)
		t0 := e.clock.Now()
		for now := e.clock.Now(); now.Before(t0.Add(9 * time.Minute)); now = e.clock.Now() {
			stepDrain(t, e, time.Minute, live...)
		}
		if st := e.str("SELECT status FROM jobs WHERE id = ?", sr.JobID); st != statusQueued {
			t.Fatalf("job with free-slot runner at 9m = %q, want queued", st)
		}
		if layer := e.heldLayer(sr.JobID); layer != "" {
			t.Fatalf("job with free-slot runner hold = %q, want no runner hold", layer)
		}
		stepDrain(t, e, 2*time.Minute, live...)
		if st := e.str("SELECT status FROM jobs WHERE id = ?", sr.JobID); st != statusFailed {
			t.Fatalf("job with free non-polling runner at 11m = %q, want failed by queue TTL", st)
		}
	})

	t.Run("no drain: full runner still holds past TTL", func(t *testing.T) {
		e := newRunnerDrainEnv(t)
		live, _ := setupDrainRunner(t, e, 1, 1) // 1 slot, running, not draining
		sr := e.submit(e.workOn(e.addTask("{}")))
		stepDrain(t, e, 15*time.Minute, live...)
		if st := e.str("SELECT status FROM jobs WHERE id = ?", sr.JobID); st != statusQueued {
			t.Fatalf("job behind full non-draining runner at 15m = %q, want queued", st)
		}
		if layer := e.heldLayer(sr.JobID); layer != caps.LayerRunner {
			t.Fatalf("job behind full non-draining runner layer = %q, want runner", layer)
		}
	})

	t.Run("free-slot candidate on another runner takes the job during drain", func(t *testing.T) {
		e := newRunnerDrainEnv(t)
		live, adverts := setupDrainRunner(t, e, 1, 2)
		id2, err := e.eng.Register(e.ctx, "runner-2", 2, adverts)
		if err != nil || id2 != e.runner2 {
			t.Fatalf("register runner-2 = %d, %v", id2, err)
		}
		if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
			t.Fatal(err)
		}
		task := e.addTask("{}")
		sr := e.submit(e.workOn(task))
		g := e.lease(e.runner2, []string{"claude", "codex"}, nil)
		if g == nil || g.JobID != sr.JobID {
			t.Fatalf("free-slot runner's lease during other runner's drain = %+v, want job %d", g, sr.JobID)
		}
		if ans := e.complete(g, done()); ans != AnsOK {
			t.Fatalf("complete on free-slot runner = %s", ans)
		}
		if st := e.str("SELECT status FROM jobs WHERE id = ?", sr.JobID); st != statusDone {
			t.Fatalf("job status = %q, want done", st)
		}
		stepDrain(t, e, 2*time.Minute, live...)
	})

	t.Run("free-slot candidate that never takes the job fails at the queue limit", func(t *testing.T) {
		e := newRunnerDrainEnv(t)
		live, adverts := setupDrainRunner(t, e, 1, 2)
		id2, err := e.eng.Register(e.ctx, "runner-2", 2, adverts)
		if err != nil || id2 != e.runner2 {
			t.Fatalf("register runner-2 = %d, %v", id2, err)
		}
		// Runner 2 runs one filler of two slots and only heartbeats it from
		// then on: it has a free slot and a recorded offer, never polls for
		// the targets.
		f2 := e.submit(e.workOn(e.addTask("{}")))
		g2 := e.lease(e.runner2, []string{"claude", "codex"}, nil)
		if g2 == nil || g2.JobID != f2.JobID {
			t.Fatalf("runner-2 filler lease = %+v, want %d", g2, f2.JobID)
		}
		if err := e.eng.MarkDraining(e.ctx, e.runner1); err != nil {
			t.Fatal(err)
		}
		d := submitDrainTargets(t, e)
		t0 := e.clock.Now()
		stepDrain(t, e, time.Minute, append(live, g2)...)
		for _, jid := range d.ids() {
			if layer := e.heldLayer(jid); layer != "" {
				t.Fatalf("job %d hold with a free-slot candidate = %q, want no hold", jid, layer)
			}
		}
		for now := e.clock.Now(); now.Before(t0.Add(9 * time.Minute)); now = e.clock.Now() {
			stepDrain(t, e, time.Minute, append(live, g2)...)
			for _, jid := range d.ids() {
				if st := e.str("SELECT status FROM jobs WHERE id = ?", jid); st != statusQueued {
					t.Fatalf("job %d failed before queue limit at %s: %q", jid, e.clock.Now().Sub(t0), st)
				}
			}
		}
		stepDrain(t, e, 2*time.Minute, append(live, g2)...)
		for _, jid := range d.ids() {
			if st := e.str("SELECT status FROM jobs WHERE id = ?", jid); st != statusFailed {
				t.Errorf("job %d status after queue limit with free-slot candidate = %q, want failed", jid, st)
			}
			if res := e.str("SELECT COALESCE(result, '') FROM jobs WHERE id = ?", jid); !strings.Contains(res, "queue TTL") {
				t.Errorf("job %d result = %q, want queue TTL text", jid, res)
			}
		}
	})
}
