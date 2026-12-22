package engine

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// see records a runner sighting without offering it a turn. A runner that
// heartbeats, or polls for work another harness offers, is present without
// leasing the turn the test is watching.
func (w *wakeEnv) see(runner int64) {
	w.t.Helper()
	if err := w.st.Update(w.ctx, func(tx *sql.Tx) error {
		return w.eng.runnerSeenTx(tx, runner, w.clock.Now())
	}); err != nil {
		w.t.Fatalf("see runner %d: %v", runner, err)
	}
}

// elapseWithRunnerPresent steps the clock normally while runner stays
// present without leasing the job the test watches.
func elapseWithRunnerPresent(e *env, d time.Duration, runner int64) {
	e.t.Helper()
	for d > 0 {
		s := e.eng.cfg.SweepInterval
		if d < s {
			s = d
		}
		e.clock.Advance(s)
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			return e.eng.runnerSeenTx(tx, runner, e.clock.Now())
		}); err != nil {
			e.t.Fatalf("see runner %d: %v", runner, err)
		}
		e.mustSweep()
		d -= s
	}
}

// elapseSeeing steps the clock normally while one runner stays present.
func (w *wakeEnv) elapseSeeing(d time.Duration, runner int64) {
	w.t.Helper()
	elapseWithRunnerPresent(w.env, d, runner)
}

// tie records a live session on runner-1.
func (w *wakeEnv) tie(text, session string) {
	w.t.Helper()
	w.send(text)
	g := w.take(w.runner1)
	w.complete(g, Completion{Result: "done", SessionID: session})
	if err := w.st.Update(w.ctx, func(tx *sql.Tx) error {
		return upsertSessionTx(tx, w.key(), w.runner1, session, w.clock.Now())
	}); err != nil {
		w.t.Fatalf("tie the session: %v", err)
	}
}

func (w *wakeEnv) wantWaiting(when string, turn int64) {
	w.t.Helper()
	if got := w.queued(); got != turn || turn == 0 {
		w.t.Fatalf("%s: queued turn = %d, want %d", when, got, turn)
	}
	if w.heldLayer(turn) == "" {
		w.t.Fatalf("%s: the turn has no hold", when)
	}
	if got := w.attempts(); got != 0 {
		w.t.Fatalf("%s: attempts = %d, want none", when, got)
	}
	if n := w.stalls(); n != 0 {
		w.t.Fatalf("%s: stall events = %d, want none", when, n)
	}
	if n := w.events(evEngineSuspended); n != 0 {
		w.t.Fatalf("%s: engine_suspended events = %d, want none", when, n)
	}
}

// A runner is away after half the queue limit, before its agents go stale.
// The turn waits from then, for either wake kind, however long the absence
// lasts, and the runner's return carries every message once.
func TestTurnWaitsWhenRunnerGoesAwayBeforeStale(t *testing.T) {
	for _, queue := range []time.Duration{10 * time.Minute, 4 * time.Minute} {
		for _, after := range []bool{false, true} {
			foremanWake(t, fmt.Sprintf("queue %s/seen after message %t", queue, after), func(w *wakeEnv) {
				w.eng.cfg.QueueTTL = queue
				w.eng.cfg.SweepInterval = 5 * time.Minute
				if !after {
					w.see(w.runner1)
				}
				w.send("the waiting message")
				if after {
					w.see(w.runner1)
				}
				turn := w.queued()
				w.elapse(queue / 2)
				w.wantWaiting("half a queue limit on", turn)
				held := w.heldNow()
				if len(held) != 1 || held[0].LastSeen != seedTS || held[0].Runner != 0 || held[0].Broken != "" {
					w.t.Errorf("held = %+v, want the ready agent's last sighting and no tie", held)
				}
				w.elapse(3 * queue / 2)
				w.wantWaiting("three queue limits on", turn)
				w.elapse(12 * time.Hour)
				w.wantWaiting("twelve hours on", turn)
				w.wantTaken(w.take(w.runner1), turn, "the waiting message")
			})
		}
	}
}

// A wake that already spent two attempts does not spend its third while
// the runner last seen in the first half of the wait window is away.
func TestTurnWithTwoAttemptsWaitsForAwayRunner(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.send("the waiting message")
		for i := 0; i < 2; i++ {
			w.breakAgent(breaks[0].c, 1)
			w.reset("claude", "sonnet")
		}
		if got := w.attempts(); got != 2 {
			w.t.Fatalf("attempts before the absence = %d, want two", got)
		}
		turn := w.queued()
		w.see(w.runner1)
		w.elapse(30 * time.Minute)
		if got := w.queued(); got != turn {
			w.t.Fatalf("queued turn = %d, want %d", got, turn)
		}
		if got := w.attempts(); got != 2 {
			w.t.Fatalf("attempts after the absence = %d, want still two", got)
		}
		if n := w.stalls(); n != 0 {
			w.t.Fatalf("stall events = %d, want none", n)
		}
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

// Presence alone is not the away hold: a runner that keeps polling without
// taking the turn, and a full runner that only heartbeats, fail as before.
func TestPresentRunnerThatDoesNotTakeTurnStillTimesOut(t *testing.T) {
	for _, full := range []bool{false, true} {
		name := "polls for another harness"
		if full {
			name = "full and heartbeats"
		}
		foremanWake(t, name, func(w *wakeEnv) {
			w.eng.cfg.QueueTTL = 4 * time.Minute
			w.eng.cfg.SweepInterval = time.Minute
			w.eng.cfg.LeaseTTL = time.Hour
			var running *LeaseGrant
			if full {
				work := w.submit(w.work())
				running = w.leaseAny(w.runner1)
				if running == nil || running.JobID != work.JobID {
					w.t.Fatalf("the runner filled its slot with %+v, want work %d", running, work.JobID)
				}
			}
			w.send("the waiting message")
			turn := w.queued()
			for i := 0; i < 5; i++ {
				w.clock.Advance(time.Minute)
				if full {
					if ans := w.heartbeat(running); ans != AnsOK {
						w.t.Fatalf("heartbeat = %s, want ok", ans)
					}
				} else if g := w.lease(w.runner1, []string{"codex"}, nil); g != nil {
					w.t.Fatalf("the poll for another harness leased %+v", g)
				}
			}
			if got := w.str("SELECT status FROM jobs WHERE id = ?", turn); got != statusFailed {
				w.t.Errorf("the present runner's turn = %s, want failed", got)
			}
			if got := w.attempts(); got != 1 {
				w.t.Errorf("attempts = %d, want one", got)
			}
		})
	}
}

// An untied turn uses the present runner of two. A tied turn waits for its
// own runner, whether that runner's agent is ready or broken.
func TestAwayRunnerAmongTwo(t *testing.T) {
	foremanWake(t, "untied", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = time.Minute
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		w.send("the waiting message")
		turn := w.queued()
		w.elapseSeeing(6*time.Minute, w.runner2)
		w.wantTaken(w.take(w.runner2), turn, "the waiting message")
	})
	foremanWake(t, "tied", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = time.Minute
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		w.tie("the first message", "tie-session")
		w.send("the waiting message")
		turn := w.queued()
		w.elapseSeeing(6*time.Minute, w.runner2)
		w.wantHeld("the tied runner away", turn, layerBroken)
		held := w.heldNow()
		if len(held) != 1 || held[0].LastSeen != seedTS || held[0].Runner != w.runner1 {
			w.t.Errorf("held = %+v, want runner %d last seen at %s", held, w.runner1, seedTS)
		}
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

func TestTurnTiedToBrokenAgentWaitsDespiteReadyOtherRunner(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		w.tie("the first message", "tie-session")
		w.exec("UPDATE agents SET health = 'broken', health_reason = 'auth' WHERE id = ?", w.agent)
		w.send("the waiting message")
		turn := w.queued()
		w.mustSweep()
		w.wantHeld("the tied agent broken", turn, layerBroken)
	})
}

// A lease that lapses when its runner dies requeues the same turn; the
// away hold keeps that turn until the runner returns.
func TestRequeuedTurnWaitsForRunnerReturn(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.send("the waiting message")
		turn := w.queued()
		g := w.take(w.runner1)
		if g.JobID != turn {
			w.t.Fatalf("leased %d, want %d", g.JobID, turn)
		}
		w.elapse(w.eng.cfg.LeaseTTL + time.Second)
		if got := w.queued(); got != turn {
			w.t.Fatalf("turn after the lease lapsed = %d, want requeued %d", got, turn)
		}
		w.elapse(30 * time.Minute)
		w.wantHeld("the dead runner away", turn, layerBroken)
		w.elapse(12 * time.Hour)
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

// Returning without a free slot starts no queue clock: the turn runs when
// the runner's long-lived other job completes.
func TestRunnerReturnWithoutSlotDoesNotFailTurn(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.eng.cfg.LeaseTTL = 24 * time.Hour
		w.eng.cfg.HardCaps[KindWork] = 24 * time.Hour
		work := w.submit(w.work())
		running := w.leaseClaude(w.runner1)
		if running == nil || running.JobID != work.JobID {
			w.t.Fatalf("the runner filled its slot with %+v, want work %d", running, work.JobID)
		}
		w.send("the waiting message")
		turn := w.queued()
		w.elapse(12 * time.Hour)
		w.wantHeld("the runner away", turn, layerBroken)
		for i := 0; i < 6; i++ {
			w.clock.Advance(5 * time.Minute)
			if ans := w.heartbeat(running); ans != AnsOK {
				w.t.Fatalf("the returning runner's heartbeat = %s, want ok", ans)
			}
		}
		if got := w.queued(); got != turn {
			w.t.Fatalf("the full returning runner's turn = %d, want queued %d", got, turn)
		}
		w.complete(running, done())
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

// An engine sleep resets runner sightings and the queue clock. Staying
// quiet after wake starts the away hold again.
func TestEngineSleepRestartsAwayHold(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.send("the waiting message")
		turn := w.queued()
		w.mustSweep()
		w.clock.Advance(2 * time.Hour)
		w.mustSweep()
		if got := w.queued(); got != turn {
			w.t.Fatalf("the turn after the engine slept = %d, want %d", got, turn)
		}
		if n := w.events(evEngineSuspended); n != 1 {
			w.t.Fatalf("engine_suspended events = %d, want the sleep", n)
		}
		w.elapse(12 * time.Hour)
		if got := w.queued(); got != turn || w.heldLayer(turn) != layerBroken {
			w.t.Fatalf("after the post-sleep absence: turn %d, hold %q; want %d broken", w.queued(), w.heldLayer(turn), turn)
		}
		if got := w.attempts(); got != 0 {
			w.t.Fatalf("attempts = %d, want none", got)
		}
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

// Away candidates do not mask a present runner's cooling agent or full
// slot. A tied cooling agent waits for its own runner, and cooling applies
// again as soon as that runner returns.
func TestAwayRunnerWithCoolingOrFullAlternative(t *testing.T) {
	foremanWake(t, "other runner cooling", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		second := w.addAgent(w.runner2, "claude", "sonnet", "other")
		w.coolUntil(second, time.Hour)
		w.send("the waiting message")
		turn := w.queued()
		w.elapseSeeing(30*time.Minute, w.runner2)
		w.wantHeld("one runner away and one cooling", turn, layerCooling)
		w.elapseSeeing(30*time.Minute, w.runner2)
		w.wantTaken(w.take(w.runner2), turn, "the waiting message")
	})
	foremanWake(t, "other runner full", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.eng.cfg.LeaseTTL = 2 * time.Hour
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		work := w.submit(w.work())
		running := w.leaseClaude(w.runner2)
		if running == nil || running.JobID != work.JobID {
			w.t.Fatalf("runner 2 filled its slot with %+v, want work %d", running, work.JobID)
		}
		w.send("the waiting message")
		turn := w.queued()
		for i := 0; i < 6; i++ {
			w.clock.Advance(5 * time.Minute)
			if ans := w.heartbeat(running); ans != AnsOK {
				w.t.Fatalf("heartbeat = %s, want ok", ans)
			}
		}
		if got := w.queued(); got != turn {
			w.t.Fatalf("one away and one full: queued %d, want %d (original %s, hold %q, attempts %d)", got, turn,
				w.str("SELECT status FROM jobs WHERE id = ?", turn), w.heldLayer(turn), w.attempts())
		}
		w.complete(running, done())
		w.wantTaken(w.take(w.runner2), turn, "the waiting message")
	})
	foremanWake(t, "tied runner cooling", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		w.tie("the first message", "tie-session")
		w.coolUntil(w.agent, time.Hour)
		w.send("the waiting message")
		turn := w.queued()
		w.elapseSeeing(30*time.Minute, w.runner2)
		w.wantWaiting("the tied cooling runner away", turn)
		w.see(w.runner1)
		w.mustSweep()
		w.wantHeld("the tied runner returns still cooling", turn, layerCooling)
		w.elapseSeeing(30*time.Minute, w.runner1)
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

func TestOnlyRunnerAwayWhileItsAgentCools(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = time.Minute
		w.coolUntil(w.agent, time.Hour)
		w.send("the waiting message")
		turn := w.queued()
		w.elapse(6 * time.Minute)
		w.wantHeld("the only runner away", turn, layerBroken)
		w.see(w.runner1)
		w.mustSweep()
		w.wantHeld("the runner returns still cooling", turn, layerCooling)
	})
}

// The held entry reports the named away agent's own runner sighting, and
// keeps the probe detail of an agent broken by repeated failures.
func TestAwayRunnerHeldEntryLastSeen(t *testing.T) {
	foremanWake(t, "named agent of two runners", func(w *wakeEnv) {
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		own := fmtTime(w.clock.Now().Add(-10 * time.Minute))
		w.exec("UPDATE runners SET last_seen_at = ? WHERE id = ?", own, w.runner1)
		w.exec("UPDATE runners SET last_seen_at = ? WHERE id = ?", fmtTime(w.clock.Now().Add(-6*time.Minute)), w.runner2)
		w.send("the waiting message")
		w.mustSweep()
		held := w.heldNow()
		if len(held) != 1 || held[0].Key != fmt.Sprint(w.agent) || held[0].LastSeen != own || held[0].Runner != 0 {
			w.t.Errorf("held = %+v, want the named agent's own away sighting %s", held, own)
		}
	})
	foremanWake(t, "present repeated failures, other runner away", func(w *wakeEnv) {
		w.addAgent(w.runner2, "claude", "sonnet", "other")
		probe := fmtTime(w.clock.Now().Add(time.Hour))
		w.exec("UPDATE runners SET last_seen_at = ? WHERE id = ?", fmtTime(w.clock.Now()), w.runner1)
		w.exec("UPDATE runners SET last_seen_at = ? WHERE id = ?", fmtTime(w.clock.Now().Add(-6*time.Minute)), w.runner2)
		w.exec("UPDATE agents SET health = 'broken', health_reason = ?, probe_at = ? WHERE id = ?", brokenFailures, probe, w.agent)
		w.send("the waiting message")
		w.mustSweep()
		held := w.heldNow()
		if len(held) != 1 || held[0].Key != fmt.Sprint(w.agent) || held[0].Broken != "failures" || held[0].Until != probe || held[0].LastSeen != "" || held[0].Runner != 0 {
			w.t.Errorf("held = %+v, want the present failures agent with no away sighting", held)
		}
	})
	foremanWake(t, "repeated failures", func(w *wakeEnv) {
		last := fmtTime(w.clock.Now().Add(-6 * time.Minute))
		probe := fmtTime(w.clock.Now().Add(time.Hour))
		w.exec("UPDATE runners SET last_seen_at = ? WHERE id = ?", last, w.runner1)
		w.exec("UPDATE agents SET health = 'broken', health_reason = ?, probe_at = ? WHERE id = ?", brokenFailures, probe, w.agent)
		w.send("the waiting message")
		w.mustSweep()
		held := w.heldNow()
		if len(held) != 1 || held[0].LastSeen != last || held[0].Broken != "failures" || held[0].Until != probe {
			w.t.Errorf("held = %+v, want repeated failures, last seen %s and probe %s", held, last, probe)
		}
	})
}

// The away rule extends no hold to task jobs, reviews or plan reviews.
func TestAwayRunnerHoldsNoTaskJobs(t *testing.T) {
	for _, kind := range []Kind{KindWork, KindReview, KindPlanReview} {
		t.Run(string(kind), func(t *testing.T) {
			e := newEnv(t)
			e.addAgent(e.runner1, "claude", "sonnet", "work")
			p := e.work()
			p.Kind = kind
			if kind == KindPlanReview {
				p.Key, p.TaskID = fmt.Sprintf("plan:%d:review", e.plan), 0
			}
			job := e.submit(p).JobID
			e.elapse(11 * time.Minute)
			if got := e.str("SELECT status FROM jobs WHERE id = ?", job); got != statusFailed {
				t.Errorf("job with its runner away = %s, want failed as before", got)
			}
			if got := e.heldLayer(job); got != "" {
				t.Errorf("hold = %q, want none", got)
			}
		})
	}
}
