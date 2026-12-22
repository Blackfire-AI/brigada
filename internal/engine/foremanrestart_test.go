package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// failForemanTurns fails the live foreman turns, each after its delay,
// until the wake queues no more. kind is the error kind of each failure.
func (e *env) failForemanTurns(kind string) {
	e.t.Helper()
	for i := 0; e.liveForeman() != 0; i++ {
		if i > 100 {
			e.t.Fatal("the wake never stopped")
		}
		if i > 0 {
			e.waitOutInfraRetry(e.foremanTurn().Key)
		}
		e.complete(e.leaseForemanRun(kind != ErrorKindInfra), Completion{Error: "boom", ErrorKind: kind})
	}
}

// parkSecond parks a second task, so that a second event waits.
func (e *env) parkSecond() int64 {
	e.t.Helper()
	task := e.addTask("{}")
	e.submit(SubmitParams{
		Key: fmt.Sprintf("task:%d", task), ProjectID: e.project, TaskID: task,
		Kind: KindWork, Mode: ModeFresh, Prompt: "p",
	})
	e.complete(e.lease(e.runner2, nil, nil), Completion{Result: `{"status":"needs_help","question":"and me?"}`})
	return task
}

func (e *env) switchForeman(harness, model, effort string) ForemanSetting {
	e.t.Helper()
	got, err := e.eng.SetProjectForemanEffort(e.ctx, envRepo, harness, model, effort)
	if err != nil {
		e.t.Fatalf("set the foreman %s/%s/%s: %v", harness, model, effort, err)
	}
	return got
}

// noSuspension fails when a step of the clock was read as a host sleep,
// which restarts the engine's clocks.
func (e *env) noSuspension() {
	e.t.Helper()
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evEngineSuspended); n != 0 {
		e.t.Errorf("engine_suspended events = %d, want none", n)
	}
}

func (e *env) outageEntries(project int64) []NeedsYouItem {
	e.t.Helper()
	info, err := e.eng.Status(e.ctx, project)
	if err != nil {
		e.t.Fatalf("status: %v", err)
	}
	var out []NeedsYouItem
	for _, it := range info.NeedsYou {
		if it.Kind == "foreman" && it.State == "outage" {
			out = append(out, it)
		}
	}
	return out
}

// A change of the foreman's harness or model starts a stopped foreman
// again with one turn that carries every waiting event.
func TestSwitchStartsAStoppedForeman(t *testing.T) {
	for _, to := range [][2]string{{"fake", "scripted"}, {"claude", "opus"}} {
		for name, kind := range map[string]string{"stall": "", "outage": ErrorKindInfra} {
			t.Run(to[0]+"/"+to[1]+" after a "+name, func(t *testing.T) {
				e := newEnv(t)
				e.park("which file?")
				second := e.parkSecond()
				e.failForemanTurns(kind)
				before := e.foremanJobs()
				e.switchForeman(to[0], to[1], "")
				e.wantCarried("after the switch", before+1)
				prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' AND status = 'queued'")
				for _, line := range []string{
					e.wakeLine(evTaskNeedsHelp, "which file?"),
					fmt.Sprintf("%s task %d another task: and me?", evTaskNeedsHelp, second),
				} {
					if n := strings.Count(prompt, line); n != 1 {
						t.Errorf("the prompt carries %q %d times, want once:\n%s", line, n, prompt)
					}
				}
				if got := e.inboxAttempts(); got != 0 {
					t.Errorf("attempts after the switch = %d, want 0", got)
				}
				e.noSuspension()
			})
		}
	}
}

// A change of the effort alone starts no stopped foreman.
func TestEffortChangeStartsNoStoppedForeman(t *testing.T) {
	for name, kind := range map[string]string{"stall": "", "outage": ErrorKindInfra} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.park("which file?")
			e.failForemanTurns(kind)
			before, attempts := e.foremanJobs(), e.inboxAttempts()
			e.switchForeman("claude", "sonnet", "high")
			if got := e.foremanJobs(); got != before {
				t.Errorf("foreman turns after the effort change = %d, want %d", got, before)
			}
			if got := e.inboxAttempts(); got != attempts {
				t.Errorf("attempts after the effort change = %d, want %d", got, attempts)
			}
			e.noSuspension()
		})
	}
}

// A foreman whose events only wait after a cancelled turn has not
// stopped: a switch starts nothing.
func TestSwitchAfterACancelledTurnStartsNothing(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	e.complete(e.leaseForeman(), Completion{Error: "boom"})
	e.cancelForeman()
	before := e.foremanJobs()
	e.switchForeman("claude", "opus", "")
	if got := e.foremanJobs(); got != before {
		t.Errorf("foreman turns after the switch = %d, want %d", got, before)
	}
}

// A turn queued at the switch moves to the new foreman, which has three
// tries at its events.
func TestSwitchGivesAQueuedTurnThreeTries(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	for i := 0; i < 2; i++ {
		e.complete(e.leaseForeman(), Completion{Error: "boom"})
		e.waitOutInfraRetry(e.foremanTurn().Key)
	}
	if got := e.switchForeman("claude", "opus", ""); len(got.MovedTurns) != 1 {
		t.Fatalf("moved turns = %v, want the queued one", got.MovedTurns)
	}
	for i, want := range []int64{4, 5, 5} {
		if i > 0 {
			e.waitOutInfraRetry(e.foremanTurn().Key)
		}
		e.complete(e.leaseForeman(), Completion{Error: "boom"})
		if got := e.foremanJobs(); got != want {
			t.Fatalf("foreman turns after failure %d of the new foreman = %d, want %d", i+1, got, want)
		}
	}
	e.noSuspension()
}

// The outage streak counts no turn the old foreman was leased.
func TestForemanOutageStreakStartsAtTheSwitch(t *testing.T) {
	infra := Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}
	t.Run("a turn running at the switch", func(t *testing.T) {
		e := newEnv(t)
		e.park("which file?")
		start := e.clock.Now()
		g := e.leaseForemanRaw()
		for e.clock.Now().Sub(start) <= infraRetryWindow {
			e.complete(g, infra)
			e.waitOutInfraRetry(e.foremanTurn().Key)
			g = e.leaseForemanRaw()
		}
		e.switchForeman("claude", "opus", "")
		e.complete(g, infra)
		if n := e.countEvents(evForemanOutageSpent); n != 0 {
			t.Errorf("foreman_outage_spent events = %d, want none", n)
		}
		if got := e.outageEntries(e.project); len(got) != 0 {
			t.Errorf("outage entries = %+v, want none", got)
		}
		e.noSuspension()
	})
	t.Run("a queued turn that moved", func(t *testing.T) {
		e := newEnv(t)
		e.park("which file?")
		for i := 0; i < 2; i++ {
			e.complete(e.leaseForemanRaw(), infra)
			e.waitOutInfraRetry(e.foremanTurn().Key)
		}
		e.switchForeman("claude", "opus", "")
		e.complete(e.leaseForemanRaw(), infra)
		// The delay of a streak of one: the moved turn alone.
		want := fmtTime(e.clock.Now().Add(infraDelayFor(1)))
		if got := e.str("SELECT not_before FROM jobs WHERE kind = 'foreman' AND status = 'queued'"); got != want {
			t.Errorf("re-wake not_before = %s, want %s", got, want)
		}
		e.noSuspension()
	})
}

// The retry window begins no earlier than the switch.
func TestForemanRetryWindowBeginsAtTheSwitch(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	e.elapse(infraRetryWindow + time.Minute)
	if got := e.switchForeman("claude", "opus", ""); len(got.MovedTurns) != 1 {
		t.Fatalf("moved turns = %v, want the queued one", got.MovedTurns)
	}
	e.complete(e.leaseForemanRaw(), Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra})
	if n := e.countEvents(evForemanOutageSpent); n != 0 {
		t.Errorf("foreman_outage_spent events = %d, want none", n)
	}
	if got := e.liveForeman(); got != 1 {
		t.Errorf("live foreman turns = %d, want the retry", got)
	}
	e.noSuspension()
}

// A switch ends the outage and not the day's wake budget.
func TestSwitchEndsTheOutageEntryButNotTheBudgets(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.SweepInterval = time.Minute })
	e.park("which file?")
	e.failForemanTurns(ErrorKindInfra)
	if _, err := e.eng.SetWakeBudget(e.ctx, envRepo, 1); err != nil {
		t.Fatalf("set the budget: %v", err)
	}
	e.parkSecond()
	before := e.foremanJobs()
	if len(e.outageEntries(e.project)) != 1 || e.budgetEntry() == nil {
		t.Fatal("want both the outage and the budget entry before the switch")
	}
	e.switchForeman("claude", "opus", "")
	if got := e.outageEntries(e.project); len(got) != 0 {
		t.Errorf("outage entries after the switch = %+v, want none", got)
	}
	if e.budgetEntry() == nil {
		t.Error("the switch removed the budget entry")
	}
	if got := e.foremanJobs(); got != before {
		t.Errorf("foreman turns with the budget spent = %d, want %d", got, before)
	}
	e.elapse(e.nextMidnight().Sub(e.clock.Now()))
	e.mustSweep()
	e.wantCarried("on the next day", before+1)
	e.noSuspension()
}

// Each project's status lists its own outage.
func TestStatusListsOnlyTheProjectsOutage(t *testing.T) {
	e := newEnv(t)
	other, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/other.git", "claude", "sonnet")
	if err != nil {
		t.Fatalf("add the other project: %v", err)
	}
	for _, id := range []int64{e.project, other.ProjectID} {
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			// The entry shows only while something waits.
			if err := inboxEventTx(tx, evUserMessage, id, 0, 0, eventPayload{Reason: "hello"}, e.clock.Now()); err != nil {
				return err
			}
			_, err := appendEventTx(tx, evForemanOutageSpent, id, 0, 0, eventPayload{Reason: "outage"}, e.clock.Now())
			return err
		}); err != nil {
			t.Fatalf("append the outage event: %v", err)
		}
	}
	for _, id := range []int64{e.project, other.ProjectID} {
		if got := e.outageEntries(id); len(got) != 1 || got[0].ID != id {
			t.Errorf("outage entries of project %d = %+v, want its own alone", id, got)
		}
	}
	if got := e.outageEntries(0); len(got) != 2 {
		t.Errorf("outage entries of all projects = %+v, want 2", got)
	}
}

// Failures that reach the stall's count while the outage run has room do
// not stop the foreman: it goes on by itself once the budget allows.
func TestForemanWaitingOutAnOutageIsNotStopped(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 3 })
	e.park("which file?")
	e.failForemanTurns(ErrorKindInfra)
	if jobs, attempts := e.foremanJobs(), e.inboxAttempts(); jobs != 3 || attempts != 3 {
		t.Fatalf("turns = %d, attempts = %d, want 3 and 3", jobs, attempts)
	}
	stopped := func() (got bool) {
		t.Helper()
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			var err error
			got, err = foremanStoppedTx(tx, e.project)
			return err
		}); err != nil {
			t.Fatalf("read whether the foreman stopped: %v", err)
		}
		return got
	}
	if stopped() {
		t.Error("the foreman is stopped inside the retry window")
	}
	// The third failure spent the day's budget: the next day has a turn.
	e.eng.cfg.SweepInterval = 5 * time.Minute
	e.elapse(e.nextMidnight().Sub(e.clock.Now()))
	e.mustSweep()
	e.wantCarried("on the next day", 4)
	e.noSuspension()
}
