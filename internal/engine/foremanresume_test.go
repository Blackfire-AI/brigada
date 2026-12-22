package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// wantCarried fails unless the project has had turns foreman turns, the
// last one queued and carrying every inbox row not consumed yet.
func (e *env) wantCarried(when string, turns int64) {
	e.t.Helper()
	if got := e.foremanJobs(); got != turns {
		e.t.Fatalf("%s: foreman turns = %d, want %d", when, got, turns)
	}
	last := e.int("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE kind = 'foreman' AND status = 'queued'")
	carried := 0
	for _, s := range e.inboxStates() {
		switch {
		case s == fmt.Sprintf("delivered:%d", last):
			carried++
		case !strings.HasPrefix(s, inboxConsumed):
			e.t.Errorf("%s: inbox = %v, want every open event carried by turn %d", when, e.inboxStates(), last)
		}
	}
	if carried == 0 {
		e.t.Errorf("%s: inbox = %v, want an event carried by turn %d", when, e.inboxStates(), last)
	}
}

// sweepQuietly sweeps n times, ten seconds apart — inside an
// attach hold's life — and fails when a sweep
// queues a foreman turn. The first sweep may record what one wake
// evaluation records once; any event a later sweep appends fails too.
func (e *env) sweepQuietly(when string, n int) {
	e.t.Helper()
	turns := e.foremanJobs()
	var events int64
	for i := 0; i < n; i++ {
		e.mustSweep()
		if got := e.foremanJobs(); got != turns {
			e.t.Fatalf("%s: foreman turns after sweep %d = %d, want still %d", when, i+1, got, turns)
		}
		got := e.int("SELECT COUNT(*) FROM events")
		if i > 0 && got != events {
			e.t.Errorf("%s: sweep %d appended %d events, want none", when, i+1, got-events)
		}
		events = got
		e.clock.Advance(10 * time.Second)
	}
}

// limitForAnHour has the foreman's first turn hit a limit that resets in
// an hour, and returns the reset.
func (e *env) limitForAnHour() time.Time {
	e.t.Helper()
	until := e.clock.Now().Add(time.Hour)
	e.limitForeman(until.Format(time.RFC3339))
	return until
}

// nextMidnight is the end of the wake budget's current day.
func (e *env) nextMidnight() time.Time {
	_, end := wakeDayBounds(e.clock.Now())
	return end
}

func (e *env) advanceTo(at time.Time) {
	e.t.Helper()
	e.clock.Advance(at.Sub(e.clock.Now()))
}

// TestSweepWakesTheForemanWhenItsLimitResets is §4.4: the events a usage
// limit held are delivered by the first sweep at the reset, with no
// other event, also when another reader cleared the expired mark first.
func TestSweepWakesTheForemanWhenItsLimitResets(t *testing.T) {
	for _, cleared := range []bool{false, true} {
		t.Run(fmt.Sprintf("mark cleared before the sweep=%t", cleared), func(t *testing.T) {
			e := newEnv(t)
			until := e.limitForAnHour()
			e.sweepQuietly("before the reset", 3)
			e.advanceTo(until.Add(-time.Second))
			e.sweepQuietly("a second before the reset", 1)

			e.advanceTo(until)
			if cleared {
				if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
					_, err := e.eng.foremanWakeableTx(tx, e.project, e.clock.Now())
					return err
				}); err != nil {
					t.Fatalf("read whether the foreman is wakeable: %v", err)
				}
				if got := e.limitedState(); got != "" {
					t.Fatalf("limited state = %q, want it cleared before the sweep", got)
				}
			}
			e.mustSweep()
			e.wantCarried("at the reset", 2)
			e.sweepQuietly("after the turn was queued", 3)
		})
	}
}

// TestSweepWakesTheForemanWhenTheBudgetDayEnds is §4.3: the events a
// spent wake budget held are delivered by the first sweep of the new UTC
// day.
func TestSweepWakesTheForemanWhenTheBudgetDayEnds(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 1 })
	spendTheBudget(e)
	midnight := e.nextMidnight()
	e.sweepQuietly("on the spent day", 3)
	e.advanceTo(midnight.Add(-time.Second))
	e.sweepQuietly("a second before midnight", 1)

	e.advanceTo(midnight)
	e.mustSweep()
	e.wantCarried("at midnight", 2)
	e.sweepQuietly("after the turn was queued", 3)
}

// TestSweepWakesAtMidnightAfterAnAskedTurnOnTheSpentDay: a turn the user
// asked for after the budget was spent does not use up the budget's
// hold, for the day records its spent budget once.
func TestSweepWakesAtMidnightAfterAnAskedTurnOnTheSpentDay(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 1 })
	spendTheBudget(e)
	midnight := e.nextMidnight()
	e.clock.Advance(time.Hour)
	res, err := e.eng.AskForeman(e.ctx, "", "status?", "cli")
	if err != nil || res.Outcome != WakeWoken {
		t.Fatalf("ask on the spent day = %+v, %v, want a turn", res, err)
	}
	// The turn carries the failed turn's event too, so it waits the
	// short re-wake delay.
	e.clock.Advance(retryDelayFor(1))
	e.complete(e.leaseForeman(), Completion{Result: "judged"})
	e.park("again?")
	if got := e.countEvents(evForemanWakeBudgetSpent); got != 1 {
		t.Fatalf("foreman_wake_budget_spent events = %d, want the day's one", got)
	}
	e.sweepQuietly("on the spent day", 2)

	e.advanceTo(midnight)
	e.mustSweep()
	e.wantCarried("at midnight", 3)
}

// TestSweepLeavesALimitWithNoResetToTheSwitch: a limit that named no
// reset never ends by time (§4.4).
func TestSweepLeavesALimitWithNoResetToTheSwitch(t *testing.T) {
	e := newEnv(t)
	e.limitForeman("")
	e.clock.Advance(10 * 24 * time.Hour)
	e.sweepQuietly("ten days on", 3)
	if _, err := e.eng.SetProjectForeman(e.ctx, envRepo, "claude", "opus"); err != nil {
		t.Fatalf("switch the foreman: %v", err)
	}
	e.wantCarried("after the switch", 2)
}

// TestSweepKeepsEveryOtherHold: the hold that ended is the only one the
// round answers to. A pause, a chat, a stalled wake, a missing foreman
// and a removed project still keep the events where they are.
func TestSweepKeepsEveryOtherHold(t *testing.T) {
	ended := map[string]func(t *testing.T) (*env, time.Time){
		"limit": func(t *testing.T) (*env, time.Time) {
			e := newEnv(t)
			return e, e.limitForAnHour()
		},
		"budget": func(t *testing.T) (*env, time.Time) {
			e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 1 })
			spendTheBudget(e)
			return e, e.nextMidnight()
		},
	}
	others := map[string]func(e *env){
		"paused project": func(e *env) { e.pauseProject(PauseOriginUser, "cli") },
		"paused engine":  func(e *env) { e.pauseEngine(PauseOriginUser, "cli") },
		"attached chat": func(e *env) {
			e.attach(false)
			// The attach took the waiting event; this one stays pending.
			e.park("again?")
		},
		"stalled wake": func(e *env) {
			e.exec("UPDATE foreman_inbox SET attempts = ?", foremanWakeStallThreshold)
		},
		"no foreman": func(e *env) {
			e.exec("UPDATE projects SET foreman_harness = '', foreman_model = '' WHERE id = ?", e.project)
		},
		"archived project": func(e *env) {
			e.exec("UPDATE projects SET archived_at = ? WHERE id = ?", seedTS, e.project)
		},
	}
	for hold, setup := range ended {
		for name, apply := range others {
			t.Run(hold+" ended, "+name, func(t *testing.T) {
				e, end := setup(t)
				e.advanceTo(end)
				apply(e)
				if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); got == 0 {
					t.Fatal("no event is pending: the case proves nothing")
				}
				e.sweepQuietly(name, 3)
			})
		}
	}
}

// TestSweepStartsNoTurnTwiceForOneLimit: the turn the reset started uses
// the hold up, also when the user cancels it.
func TestSweepStartsNoTurnTwiceForOneLimit(t *testing.T) {
	e := newEnv(t)
	e.advanceTo(e.limitForAnHour())
	e.mustSweep()
	e.wantCarried("at the reset", 2)
	e.cancelForeman()
	e.sweepQuietly("after the cancel", 3)
	e.advanceTo(e.nextMidnight())
	e.sweepQuietly("on the next day", 3)
}

// TestSweepStartsNoTurnTwiceForOneSpentBudget: a turn started after the
// budget's day ended uses the hold up. Cancelled, it is started again
// neither that day nor after the next UTC midnight.
func TestSweepStartsNoTurnTwiceForOneSpentBudget(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 1 })
	spendTheBudget(e)
	e.advanceTo(e.nextMidnight())
	e.mustSweep()
	e.wantCarried("at midnight", 2)
	e.cancelForeman()
	e.sweepQuietly("after the cancel", 3)
	e.advanceTo(e.nextMidnight())
	e.sweepQuietly("after the next midnight", 3)
}

// TestSweepPassesALimitsResetOnToTheSpentBudget: a limit that resets
// into a spent budget records the budget's one event of the day, and the
// next UTC midnight delivers what waits.
func TestSweepPassesALimitsResetOnToTheSpentBudget(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 1 })
	e.advanceTo(e.limitForAnHour())
	e.sweepQuietly("at the reset", 3)
	if got := e.countEvents(evForemanWakeBudgetSpent); got != 1 {
		t.Fatalf("foreman_wake_budget_spent events = %d, want the day's one", got)
	}
	e.advanceTo(e.nextMidnight())
	e.mustSweep()
	e.wantCarried("at midnight", 2)
}

// spendTheOutageWindow fails the live foreman turns on the
// infrastructure until the retry window is spent and no turn is live,
// then puts the waiting events back to no attempt. That is the state a
// plain wake evaluation answers with one more turn.
func (e *env) spendTheOutageWindow() {
	e.t.Helper()
	// A first turn that follows a failure waits the short re-wake delay.
	e.clock.Advance(retryDelayFor(1))
	start := e.clock.Now()
	for i := 0; e.liveForeman() != 0; i++ {
		if i > 100 {
			e.t.Fatal("the wake never stopped inside a window-sized outage")
		}
		if i > 0 {
			e.waitOutInfraRetry(e.foremanTurn().Key)
		}
		g := e.leaseForemanRaw()
		if g == nil {
			e.t.Fatal("the foreman turn was not leased")
		}
		e.complete(g, Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra})
	}
	if spent := e.clock.Now().Sub(start); spent <= infraRetryWindow {
		e.t.Fatalf("the wake stopped after %s, want the retry window spent", spent)
	}
	e.exec("UPDATE foreman_inbox SET attempts = 0 WHERE state = 'pending'")
	if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); got == 0 {
		e.t.Fatal("no event is pending after the outage")
	}
}

// TestSweepStartsNoTurnInAnOutage: an outage is no hold that ends by
// time, so the sweeps after a spent window queue nothing (§5.1), with
// no other hold on record or with one an earlier turn used up.
func TestSweepStartsNoTurnInAnOutage(t *testing.T) {
	t.Run("no limit and no spent budget", func(t *testing.T) {
		e := newEnv(t)
		e.park("which file?")
		e.spendTheOutageWindow()
		e.sweepQuietly("after the spent window", 5)
		e.advanceTo(e.nextMidnight())
		e.sweepQuietly("on the next day", 5)
	})
	t.Run("an earlier day's spent budget", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 1 })
		spendTheBudget(e)
		e.advanceTo(e.nextMidnight())
		if _, err := e.eng.SetWakeBudget(e.ctx, envRepo, 100); err != nil {
			t.Fatalf("raise the budget: %v", err)
		}
		e.wantCarried("on the new day", 2)
		e.spendTheOutageWindow()
		e.sweepQuietly("after the spent window", 5)
		e.advanceTo(e.nextMidnight())
		e.sweepQuietly("on the next day", 5)
	})
}

// TestSweepDeliversAnEventAfterThreeLimits: each reset wakes the foreman
// again, and limits never stall the wake (§4.2).
func TestSweepDeliversAnEventAfterThreeLimits(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	for i := int64(1); i <= foremanWakeStallThreshold; i++ {
		until := e.clock.Now().Add(time.Hour)
		e.complete(e.leaseForeman(), Completion{Error: "foreman CLI failed (limit)", ErrorKind: "limit", LimitUntil: until.Format(time.RFC3339)})
		e.sweepQuietly(fmt.Sprintf("under limit %d", i), 2)
		e.advanceTo(until)
		e.mustSweep()
		e.wantCarried(fmt.Sprintf("after reset %d", i), i+1)
	}
	if got := e.inboxAttempts(); got != 0 {
		t.Errorf("attempts after three limits = %d, want 0", got)
	}
	if got := e.countEvents(evForemanWakeStalled); got != 0 {
		t.Errorf("foreman_wake_stalled events = %d, want none", got)
	}
}

// TestLimitResetWhileTheEngineIsDown: a new engine over the same store
// queues the turn at its start, and its first sweep queues no second
// one (§13).
func TestLimitResetWhileTheEngineIsDown(t *testing.T) {
	e := newEnv(t)
	until := e.limitForAnHour()
	cfg := e.eng.cfg
	e.advanceTo(until.Add(time.Hour))
	e.eng = New(e.st, cfg)
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		t.Fatalf("recover the foreman wakes: %v", err)
	}
	e.wantCarried("at the start", 2)
	e.sweepQuietly("after the start", 3)
}

// TestSweepGoesOnPastAProjectItCannotWake: a project whose wake cannot
// be evaluated logs a line and holds up neither the sweep nor the next
// project.
func TestSweepGoesOnPastAProjectItCannotWake(t *testing.T) {
	e := newEnv(t)
	until := e.limitForAnHour()
	// A second project in the same state, behind the first in id order.
	var second int64
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		insert := func(query string, args ...any) (int64, error) {
			res, err := tx.Exec(query, args...)
			if err != nil {
				return 0, err
			}
			return res.LastInsertId()
		}
		var err error
		if second, err = insert(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/second.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, seedTS, seedTS); err != nil {
			return err
		}
		job, err := insert(`INSERT INTO jobs (project_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (?, 'foreman', ?, 'session', 'wake', 'failed', ?, ?)`, second, fmt.Sprintf("foreman:%d", second), seedTS, seedTS)
		if err != nil {
			return err
		}
		if _, err := appendEventTx(tx, evForemanLimited, second, 0, job, eventPayload{Until: fmtTime(until)}, e.clock.Now()); err != nil {
			return err
		}
		event, err := appendEventTx(tx, evTaskNeedsHelp, second, 0, 0, eventPayload{Reason: "which file?"}, e.clock.Now())
		if err != nil {
			return err
		}
		_, err = insert("INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (?, ?, ?)", event, second, inboxPending)
		return err
	}); err != nil {
		t.Fatalf("seed the second project: %v", err)
	}
	e.exec("UPDATE projects SET settings = '{broken' WHERE id = ?", e.project)
	var warned []string
	e.eng.cfg.Warnf = func(format string, args ...any) { warned = append(warned, fmt.Sprintf(format, args...)) }

	e.advanceTo(until)
	if _, err := e.eng.Sweep(context.Background()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := e.int("SELECT COUNT(*) FROM jobs WHERE project_id = ? AND status = 'queued'", second); got != 1 {
		t.Errorf("turns queued for the second project = %d, want 1", got)
	}
	if got := e.foremanJobs(); got != 1 {
		t.Errorf("foreman turns of the broken project = %d, want 1", got)
	}
	var named bool
	for _, w := range warned {
		named = named || strings.Contains(w, fmt.Sprintf("project %d", e.project))
	}
	if !named {
		t.Errorf("warnings = %q, want a line naming project %d", warned, e.project)
	}
}
