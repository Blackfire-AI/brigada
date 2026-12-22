package engine

import (
	"strings"
	"testing"
	"time"
)

// The park of a cooling hold against the cooling-wait bound (§8.1).

// seenRunner keeps a runner that does not poll from going stale over a
// wait of hours: the cooling alone is at stake.
func seenRunner(c *Config) { c.RunnerStale = 48 * time.Hour }

func (e *env) jobStatus(job int64) string {
	e.t.Helper()
	return e.str("SELECT status FROM jobs WHERE id = ?", job)
}

func (e *env) coolingSince(job int64) string {
	e.t.Helper()
	return e.str("SELECT COALESCE(cooling_since, '') FROM jobs WHERE id = ?", job)
}

// assertParkedBeyond checks the park of a task job whose reset lies
// beyond the bound: the job failed, the event, the task and the reason.
func (e *env) assertParkedBeyond(job int64, agent string, until time.Time) {
	e.t.Helper()
	if got := e.jobStatus(job); got != statusFailed {
		e.t.Fatalf("job status = %q, want failed", got)
	}
	result := e.str("SELECT result FROM jobs WHERE id = ?", job)
	want := "cooling wait exceeded: " + agent + " is cooling until " + fmtTime(until) +
		", beyond the cooling-wait bound of " + capText(e.eng.cfg.CoolingWait)
	if !strings.Contains(result, want) {
		e.t.Errorf("result = %q, want it to contain %q", result, want)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND job_id = ?", evJobQueueTimedOut, job); n != 1 {
		e.t.Errorf("job_queue_timed_out events = %d, want 1", n)
	}
	task := e.int("SELECT task_id FROM jobs WHERE id = ?", job)
	if state := e.str("SELECT state FROM tasks WHERE id = ?", task); state != taskNeedsForeman {
		e.t.Errorf("task state = %q, want needs_foreman", state)
	}
}

func TestCoolingBeyondTheBoundParksAtOnce(t *testing.T) {
	e := newEnv(t)
	codex := e.addAgent(e.runner1, "codex", "gpt-5", "work")
	until := e.coolUntil(codex, 48*time.Hour)
	fix := e.pinnedFix(codex)
	e.mustSweep()
	e.assertParkedBeyond(fix.JobID, "codex/gpt-5", until)
}

func TestCoolingWithinTheBoundHoldsAndLeases(t *testing.T) {
	e := newEnvCfg(t, seenRunner)
	codex := e.addAgent(e.runner1, "codex", "gpt-5", "work")
	until := e.coolUntil(codex, time.Hour)
	fix := e.pinnedFix(codex)
	e.elapse(30 * time.Minute)
	if got := e.jobStatus(fix.JobID); got != statusQueued {
		t.Fatalf("job status = %q, want queued", got)
	}
	info, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(info.Held) != 1 || info.Held[0].Agent != "codex/gpt-5" || info.Held[0].Until != fmtTime(until) {
		t.Fatalf("held = %+v, want codex/gpt-5 until %s", info.Held, fmtTime(until))
	}
	e.elapse(31 * time.Minute)
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != fix.JobID {
		t.Fatalf("lease = %+v, want job %d once the cooling ended", g, fix.JobID)
	}
}

// syncPendingCooling is a land-target project whose first wave holds
// behind a pending sync while its only agent cools for d. The sync is
// never leased, since no poll carries the git label.
func syncPendingCooling(t *testing.T, bound, d time.Duration) (*env, int64, int64) {
	t.Helper()
	e := newEnvCfg(t, func(c *Config) {
		seenRunner(c)
		c.CoolingWait = bound
		c.QueueTTL = 24 * time.Hour // the unleased sync stays pending
	})
	e.set(map[string]string{SettingLandTarget: "brigada/landed"})
	codex := e.addAgent(e.runner1, "codex", "gpt-5", "work")
	e.coolUntil(codex, d)
	if _, err := e.eng.CreatePlan(e.ctx, e.project, "behind the sync", []PlanTask{{Name: "root", Spec: "the work"}}); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return e, codex, e.int("SELECT id FROM jobs WHERE kind = 'work' AND status = 'queued'")
}

// pollAndSweep interleaves lease polls with sweeps, a minute apart.
func (e *env) pollAndSweep(minutes int) {
	e.t.Helper()
	for range minutes {
		if g := e.leaseAny(e.runner1); g != nil {
			e.t.Fatalf("leased job %d while cooling behind the sync", g.JobID)
		}
		e.elapse(time.Minute)
	}
}

func TestSyncHoldKeepsTheCoolingClock(t *testing.T) {
	e, _, job := syncPendingCooling(t, 6*time.Hour, time.Hour)
	e.mustSweep()
	since := e.coolingSince(job)
	if since == "" {
		t.Fatal("no cooling_since on the cooling hold")
	}
	for range 3 {
		e.pollAndSweep(1)
		// The poll after the sweep is the sync's last word on the hold.
		e.leaseAny(e.runner1)
		if got := e.heldLayer(job); got != layerCooling {
			t.Fatalf("hold layer behind the sync = %q, want %q", got, layerCooling)
		}
	}
	if got := e.coolingSince(job); got != since {
		t.Errorf("cooling_since = %q, want the first hold's %q", got, since)
	}
	if layers := e.capHeldLayers(job); len(layers) != 1 || layers[0] != layerCooling {
		t.Errorf("job_cap_held events = %v, want exactly [cooling]", layers)
	}
}

func TestCoolingAgainBehindSyncParksOnTheWaitedBound(t *testing.T) {
	e, codex, job := syncPendingCooling(t, 30*time.Minute, 20*time.Minute)
	e.pollAndSweep(15)
	e.coolUntil(codex, 20*time.Minute) // cools again, still within the bound
	e.pollAndSweep(14)
	if got := e.jobStatus(job); got != statusQueued {
		t.Fatalf("job status within the bound = %q, want queued", got)
	}
	e.pollAndSweep(2)
	if got := e.jobStatus(job); got != statusFailed {
		t.Fatalf("job status past the bound = %q, want failed", got)
	}
	result := e.str("SELECT result FROM jobs WHERE id = ?", job)
	if want := "no runner leased the job within " + capText(30*time.Minute); !strings.Contains(result, want) {
		t.Errorf("result = %q, want the waited-time reason %q", result, want)
	}
}

func TestEveryTierCoolingAgainstTheBound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		soon   time.Duration
		parked bool
	}{
		{"beyond", 48 * time.Hour, true},
		{"within", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
			opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
			e.coolUntil(sonnet, 72*time.Hour)
			until := e.coolUntil(opus, tc.soon)
			job := e.tierWork("standard")
			e.mustSweep()
			if tc.parked {
				e.assertParkedBeyond(job.JobID, "claude/opus", until)
				return
			}
			e.assertHeld(job.JobID, layerCooling)
		})
	}
}

func TestPausedCoolingBeyondTheBoundIsNotParked(t *testing.T) {
	e := newEnvCfg(t, seenRunner)
	codex := e.addAgent(e.runner1, "codex", "gpt-5", "work")
	fix := e.pinnedFix(codex)
	e.pauseProject("user", "")
	e.coolUntil(codex, 48*time.Hour)
	e.elapse(7 * time.Hour)
	if got := e.jobStatus(fix.JobID); got != statusQueued {
		t.Fatalf("paused job status = %q, want queued: %s; %v", got, e.str("SELECT COALESCE(result, '') FROM jobs WHERE id = ?", fix.JobID), e.eventKinds())
	}
}

func TestStaleCoolingStampClearsWhenTheHoldLifts(t *testing.T) {
	e := newEnv(t)
	codex := e.addAgent(e.runner1, "codex", "gpt-5", "work")
	fix := e.pinnedFix(codex)
	e.exec("UPDATE jobs SET cap_held_layer = 'global', cooling_since = ? WHERE id = ?", seedTS, fix.JobID)
	e.mustSweep()
	if got := e.coolingSince(fix.JobID); got != "" {
		t.Fatalf("cooling_since with an agent available = %q, want it cleared", got)
	}
	e.clock.Advance(time.Minute)
	e.coolUntil(codex, time.Hour)
	e.mustSweep()
	if got, want := e.coolingSince(fix.JobID), fmtTime(e.clock.Now()); got != want {
		t.Errorf("cooling_since of the later hold = %q, want %q", got, want)
	}
}

// A turn whose reset lies beyond the bound is held, not parked at once.
// Its waited-time bound would park it before that reset, so the reset is
// reached in one jump, as after a host sleep.
func TestCoolingForemanTurnIsNotParkedAtOnce(t *testing.T) {
	e := newEnvCfg(t, seenRunner)
	e.park("which file?")
	turn := e.int("SELECT id FROM jobs WHERE kind = 'foreman' AND status = 'queued'")
	e.offerForeman(e.runner2)
	e.exec("UPDATE agents SET cooling_until = ? WHERE runner_id = ?", fmtTime(e.clock.Now().Add(8*time.Hour)), e.runner2)
	for _, d := range []time.Duration{time.Second, time.Hour, 4 * time.Hour} {
		elapseWithRunnerPresent(e, d, e.runner2)
		if got := e.jobStatus(turn); got != statusQueued {
			t.Fatalf("turn status = %q, want queued", got)
		}
		if got := e.heldLayer(turn); got != layerCooling {
			t.Fatalf("turn hold layer = %q, want %q", got, layerCooling)
		}
	}
	if n := e.int("SELECT COALESCE(SUM(attempts), 0) FROM foreman_inbox WHERE job_id = ?", turn); n != 0 {
		t.Errorf("inbox attempts = %d, want 0", n)
	}
	e.clock.Advance(4 * time.Hour)
	if g := e.leaseClaude(e.runner2); g == nil || g.JobID != turn {
		t.Fatalf("lease = %+v, want the turn %d after the reset", g, turn)
	}
}
