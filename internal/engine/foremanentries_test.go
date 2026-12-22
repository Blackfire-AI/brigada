package engine

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// wantForemanStates checks the states of the foreman's needs-you entries.
func (e *env) wantForemanStates(when string, want ...string) {
	e.t.Helper()
	var got []string
	for _, it := range e.foremanEntries() {
		got = append(got, it.State)
	}
	if !equalStrings(got, want) {
		e.t.Errorf("%s: foreman entries = %v, want %v", when, got, want)
	}
}

// stallText is the stalled foreman's entry, tail the words on the last
// failed turn.
func stallText(events, messages int, tail string) string {
	return fmt.Sprintf("wake stalled after 3 failed turns; events waiting: %d, your messages waiting: %d; "+
		"send `brigada ask`, or switch the foreman's harness or model with "+
		"`brigada project foreman --repo https://example.invalid/brigada.git --harness HARNESS --model MODEL`", events, messages) + tail
}

func (e *env) newestForemanJob() int64 {
	return e.int("SELECT MAX(id) FROM jobs WHERE kind = 'foreman'")
}

// stallForeman parks a task and fails its three turns, the last one as
// last says.
func (e *env) stallForeman(last Completion) {
	e.t.Helper()
	e.park("which file?")
	for i := 0; i < foremanWakeStallThreshold; i++ {
		c := Completion{Error: fmt.Sprintf("boom %d", i)}
		if i == foremanWakeStallThreshold-1 {
			c = last
		}
		e.complete(e.leaseForeman(), c)
		if i < foremanWakeStallThreshold-1 {
			e.waitOutInfraRetry(e.foremanTurn().Key)
		}
	}
}

func TestStalledForemanIsListedInStatus(t *testing.T) {
	e := newEnv(t)
	e.stallForeman(Completion{Error: "boom\nlast"})
	entries := e.foremanEntries()
	if len(entries) != 1 {
		t.Fatalf("foreman entries = %+v, want one", entries)
	}
	want := NeedsYouItem{Kind: "foreman", ID: e.project, State: "wake_stalled", Title: envRepo,
		Reason: stallText(1, 0, fmt.Sprintf("; the last failed turn, job %d: boom last", e.newestForemanJob()))}
	if got := entries[0]; got.Kind != want.Kind || got.ID != want.ID || got.State != want.State || got.Title != want.Title || got.Reason != want.Reason {
		t.Errorf("entry = %+v, want %+v", got, want)
	}
	e.mustSweep()
	if got := e.foremanJobs(); got != 3 {
		t.Errorf("foreman turns = %d, want no fourth", got)
	}
	e.noSuspension()
}

func TestStalledForemanWithoutAnErrorTextGaveNoAnswer(t *testing.T) {
	e := newEnv(t)
	e.stallForeman(Completion{Result: "a partial answer", Outcome: OutcomeStalled})
	entries := e.foremanEntries()
	want := stallText(1, 0, fmt.Sprintf("; the last failed turn, job %d: it gave no answer", e.newestForemanJob()))
	if len(entries) != 1 || entries[0].Reason != want {
		t.Errorf("foreman entries = %+v, want the reason %q", entries, want)
	}
	e.noSuspension()
}

// Each entry of a foreman that stopped goes once a turn starts, and hides
// while a chat is attached and once that chat has read everything.
func TestForemanStopEntriesGoWhenNothingWaits(t *testing.T) {
	stops := map[string]func(t *testing.T) *env{
		"wake_stalled": func(t *testing.T) *env {
			e := newEnv(t)
			e.stallForeman(Completion{Error: "boom"})
			return e
		},
		"outage": func(t *testing.T) *env {
			e := newEnv(t)
			e.park("which file?")
			e.failForemanTurns(ErrorKindInfra)
			return e
		},
		"prompt_too_big": func(t *testing.T) *env {
			e := newEnv(t)
			e.park("which file?")
			e.complete(e.leaseForeman(), foremanTooBig(231072, 131072))
			return e
		},
	}
	for state, stop := range stops {
		t.Run(state+", a chat", func(t *testing.T) {
			e := stop(t)
			e.wantForemanStates("stopped", state)
			turns := e.foremanJobs()
			hold := e.attach(false)
			e.wantForemanStates("under the chat")
			e.parkSecond()
			if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); got == 0 {
				t.Fatal("no event is pending under the chat: the case proves nothing")
			}
			e.wantForemanStates("an event under the chat")
			if _, err := e.eng.ForemanEvents(e.ctx, e.project); err != nil {
				t.Fatalf("read the events: %v", err)
			}
			e.releaseAttach(hold.HoldID, "")
			if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending'"); got != 0 {
				t.Fatalf("pending rows after the chat read everything = %d, want 0", got)
			}
			e.wantForemanStates("after the chat read everything")
			if state != "prompt_too_big" {
				return
			}
			// The hold stands: a new event brings the entry back.
			e.park("once more?")
			e.wantForemanStates("a new event", state)
			if got := e.foremanJobs(); got != turns {
				t.Errorf("foreman turns = %d, want %d: the prompt is still too long", got, turns)
			}
		})
	}
	for _, state := range []string{"wake_stalled", "outage"} {
		t.Run(state+", a turn", func(t *testing.T) {
			e := stops[state](t)
			e.parkSecond()
			if e.liveForeman() != 1 {
				t.Fatal("the new event started no turn")
			}
			e.wantForemanStates("a turn started")
		})
	}
}

func TestForemanShowsOneReasonForItsStop(t *testing.T) {
	t.Run("an outage and a stall", func(t *testing.T) {
		e := newEnv(t)
		e.park("which file?")
		e.failForemanTurns(ErrorKindInfra)
		e.wantForemanStates("both", "outage")
		e.noSuspension()
	})
	for state, set := range map[string]func(e *env){
		"limited": func(e *env) { e.limitForeman("") },
		"prompt_too_big": func(e *env) {
			e.park("which file?")
			e.complete(e.leaseForeman(), foremanTooBig(231072, 131072))
		},
	} {
		t.Run(state+" and a stall", func(t *testing.T) {
			e := newEnv(t)
			set(e)
			e.exec("UPDATE foreman_inbox SET attempts = ?", foremanWakeStallThreshold)
			e.wantForemanStates("both", state)
		})
	}
	t.Run("no foreman", func(t *testing.T) {
		e := newEnv(t)
		e.stallForeman(Completion{Error: "boom"})
		e.exec("UPDATE projects SET foreman_harness = '', foreman_model = ''")
		e.wantForemanStates("no foreman")
	})
}

func TestStalledForemanShowsInItsOwnProject(t *testing.T) {
	e := newEnv(t)
	other, err := e.eng.SetProjectForeman(e.ctx, "https://example.invalid/other.git", "claude", "sonnet")
	if err != nil {
		t.Fatalf("add the other project: %v", err)
	}
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		if err := inboxEventTx(tx, evUserMessage, other.ProjectID, 0, 0, eventPayload{Reason: "hello"}, e.clock.Now()); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE foreman_inbox SET attempts = ?", foremanWakeStallThreshold)
		return err
	}); err != nil {
		t.Fatalf("stall the other project: %v", err)
	}
	for project, want := range map[int64]int{e.project: 0, other.ProjectID: 1, 0: 1} {
		info, err := e.eng.Status(e.ctx, project)
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		var got []NeedsYouItem
		for _, it := range info.NeedsYou {
			if it.State == "wake_stalled" {
				got = append(got, it)
			}
		}
		if len(got) != want || want == 1 && got[0].ID != other.ProjectID {
			t.Errorf("entries of project %d = %+v, want %d of project %d", project, got, want, other.ProjectID)
		}
	}
}

// failThirdOnOutage fails two turns on the outage and leases the third.
func (e *env) failThirdOnOutage() *LeaseGrant {
	e.t.Helper()
	e.park("which file?")
	for i := 0; i < 2; i++ {
		e.complete(e.leaseForemanRaw(), outageFailure)
		e.waitOutInfraRetry(e.foremanTurn().Key)
	}
	return e.leaseForemanRaw()
}

var outageFailure = Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}

// A foreman that waits out an outage has not stopped while the retry
// window has room, though no turn is live.
func TestForemanWaitingOutAnOutageHasNoStallEntry(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		e := newEnv(t)
		g := e.failThirdOnOutage()
		e.pauseProject(PauseOriginUser, "cli")
		e.complete(g, outageFailure)
		if e.liveForeman() != 0 {
			t.Fatal("a turn is live under the pause")
		}
		e.wantForemanStates("paused")
		info, err := e.eng.Status(e.ctx, e.project)
		if err != nil || len(info.Pauses) != 1 {
			t.Fatalf("pauses = %+v (%v), want the one", info.Pauses, err)
		}
		e.resumeProject("cli")
		e.wantCarried("after the resume", 4)
		e.noSuspension()
	})
	t.Run("budget spent", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.ForemanWakeBudget = 3 })
		e.complete(e.failThirdOnOutage(), outageFailure)
		e.wantForemanStates("budget spent", "budget_spent")
		// Time alone spends nothing of the outage run.
		e.elapse(infraRetryWindow + time.Minute)
		e.wantForemanStates("past the window", "budget_spent")
		e.noSuspension()
	})
}
