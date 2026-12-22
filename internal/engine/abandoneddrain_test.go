package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/notify"
)

// The abandoned drain (§8.3): the engine's own pause of origin drain that
// stood 5 minutes with no job leased or running raises one needs-you
// entry of the engine's, one event and one notification.

// newDrainEnv is an env whose engine recorded its start, as the lifecycle
// does, with a recording notifier fed by the flushes the tests make.
func newDrainEnv(t *testing.T) (*env, *notify.Fake) {
	t.Helper()
	e := newEnv(t)
	e.startEngine()
	return e, &notify.Fake{}
}

// startEngine starts an engine over the env's store, now.
func (e *env) startEngine() {
	e.t.Helper()
	e.eng = New(e.st, e.eng.cfg)
	if err := e.eng.RecordInstance(e.ctx, 4242, e.clock.Now()); err != nil {
		e.t.Fatalf("record the engine instance: %v", err)
	}
}

// elapseTo is elapse up to the moment at, with a sweep exactly on it.
func (e *env) elapseTo(at time.Time) {
	e.t.Helper()
	d := at.Sub(e.clock.Now())
	if d <= 0 {
		e.t.Fatalf("elapse to %s, which is not after now %s", fmtTime(at), fmtTime(e.clock.Now()))
	}
	e.elapse(d)
}

// drainEntries is the engine's own entries in the status of project.
func (e *env) drainEntries(project int64) []NeedsYouItem {
	e.t.Helper()
	st, err := e.eng.Status(e.ctx, project)
	if err != nil {
		e.t.Fatalf("status: %v", err)
	}
	var out []NeedsYouItem
	for _, it := range st.NeedsYou {
		if it.Kind == needsYouEngine {
			out = append(out, it)
		}
	}
	return out
}

// wantDrain checks, at one moment, how many entries the unscoped status
// holds and how many events and notifications the store made in all.
func (e *env) wantDrain(when string, fake *notify.Fake, entries, made int) {
	e.t.Helper()
	if got := e.drainEntries(0); len(got) != entries {
		e.t.Fatalf("%s: engine entries = %+v, want %d", when, got, entries)
	}
	if got := e.drainEvents(); got != int64(made) {
		e.t.Fatalf("%s: drain_abandoned events = %d, want %d", when, got, made)
	}
	if err := notify.NewLoop(e.st, fake, nil).Flush(e.ctx); err != nil {
		e.t.Fatalf("flush the notifications: %v", err)
	}
	var notes []notify.Note // a job's own failure may raise banners beside it
	for _, n := range fake.Notes() {
		if strings.HasPrefix(n.Body, "a drain paused the engine at ") {
			notes = append(notes, n)
		}
	}
	if len(notes) != made {
		e.t.Fatalf("%s: the drain's notifications = %+v, want %d; all: %+v", when, notes, made, fake.Notes())
	}
}

// drainEvents counts the store's drain_abandoned events, which no project
// owns.
func (e *env) drainEvents() int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evDrainAbandoned)
}

// keepLease moves a leased job's expiry past the test, so nothing but the
// test ends it.
func (e *env) keepLease(job int64) {
	e.t.Helper()
	e.exec("UPDATE jobs SET lease_expires_at = ? WHERE id = ?", fmtTime(e.clock.Now().Add(24*time.Hour)), job)
}

// TestAbandonedDrainRaisedOnceAfterFiveMinutes: nothing at 4m59s, one
// entry, one event and one notification at 5 minutes, and no second one
// on the sweeps after it.
func TestAbandonedDrainRaisedOnceAfterFiveMinutes(t *testing.T) {
	e, fake := newDrainEnv(t)
	e.submit(e.work())
	e.elapse(2 * time.Minute)
	res := e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
	t0 := e.clock.Now()

	e.elapseTo(t0.Add(5*time.Minute - time.Second))
	e.wantDrain("at 4m59s", fake, 0, 0)

	e.elapseTo(t0.Add(5 * time.Minute))
	e.wantDrain("at 5m", fake, 1, 1)
	reason := "a drain paused the engine at " + res.StartedAt + " and never stopped it; 1 queued job held: `brigada start` or `brigada resume`"
	want := NeedsYouItem{Kind: "engine", ID: e.int("SELECT id FROM pauses"), State: "abandoned_drain", Title: "the engine", Reason: reason}
	got := e.drainEntries(0)[0]
	if got.Kind != want.Kind || got.ID != want.ID || got.State != want.State || got.Title != want.Title || got.Reason != want.Reason {
		t.Errorf("the entry = %+v, want %+v", got, want)
	}
	if body := fake.Notes()[0].Body; body != reason {
		t.Errorf("the notification = %q, want the entry's text %q", body, reason)
	}
	p, _ := e.eventPayloadOf(evDrainAbandoned)
	if p.Since != res.StartedAt || p.Count != 1 || p.Reason != reason {
		t.Errorf("the event = %+v, want the pause's start, 1 held job and the entry's text", p)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ? AND project_id IS NULL", evDrainAbandoned); n != 1 {
		t.Errorf("drain_abandoned events of no project = %d, want 1", n)
	}

	e.elapse(time.Hour)
	e.wantDrain("an hour later", fake, 1, 1)
	if n := e.livePauses(0); n != 1 {
		t.Errorf("live engine pauses = %d, want the drain's still standing: the engine never lifts it", n)
	}
}

// TestAbandonedDrainWaitsForTheLastJob: a job still leased at 10 minutes
// holds the entry back, whatever its project, and each way a job ends
// restarts the 5 minutes at the job's own end — 7 seconds after a sweep,
// and 23 before the next.
func TestAbandonedDrainWaitsForTheLastJob(t *testing.T) {
	ownWork := func(t *testing.T) (*env, *LeaseGrant) {
		e, _ := newDrainEnv(t)
		e.submit(e.work())
		return e, e.leaseAny(e.runner1)
	}
	// end ends the lease g at the moment at, which is the clock's now for
	// every way but the two the sweep finds later.
	complete := func(c Completion) func(*env, *LeaseGrant, time.Time) {
		return func(e *env, g *LeaseGrant, _ time.Time) {
			if ans := e.complete(g, c); ans != AnsOK {
				e.t.Fatalf("complete = %s", ans)
			}
		}
	}
	tests := []struct {
		name  string
		lease func(t *testing.T) (*env, *LeaseGrant)
		// before arranges, ahead of the end, an end the sweep finds.
		before func(e *env, g *LeaseGrant, at time.Time)
		end    func(e *env, g *LeaseGrant, at time.Time)
		status string
	}{
		{name: "completed", lease: ownWork, end: complete(done()), status: statusDone},
		{name: "failed", lease: ownWork, end: complete(Completion{Error: "boom"}), status: statusFailed},
		{name: "cancelled", lease: ownWork, end: func(e *env, g *LeaseGrant, _ time.Time) {
			if ans := e.cancel(g.JobID); ans != AnsOK {
				e.t.Fatalf("cancel = %s", ans)
			}
		}, status: statusCancelled},
		{name: "released", lease: ownWork, end: func(e *env, g *LeaseGrant, _ time.Time) {
			if ans := e.release(e.runner1, g, "the runner stops"); ans != AnsOK {
				e.t.Fatalf("release = %s", ans)
			}
		}, status: statusQueued},
		{name: "lease expired", lease: ownWork, before: func(e *env, g *LeaseGrant, at time.Time) {
			e.exec("UPDATE jobs SET lease_expires_at = ? WHERE id = ?", fmtTime(at), g.JobID)
		}, status: statusQueued},
		{name: "hard cap", lease: ownWork, before: func(e *env, g *LeaseGrant, at time.Time) {
			e.exec("UPDATE jobs SET last_leased = ? WHERE id = ?", fmtTime(at.Add(-e.eng.cfg.HardCaps[KindWork]-fixtureCheck)), g.JobID)
		}, status: statusFailed},
		{name: "another project's", lease: func(t *testing.T) (*env, *LeaseGrant) {
			e, _ := newDrainEnv(t)
			other := e.addProject("https://example.invalid/second.git")
			plan := e.addPlanState(other, "the other plan", "active", e.clock.Now())
			task := e.addTaskToPlan(plan, "the other task", "ready")
			e.submit(SubmitParams{Key: fmt.Sprintf("task:%d", task), ProjectID: other, TaskID: task,
				Kind: KindWork, Mode: ModeFresh, Prompt: "the other work"})
			return e, e.leaseAny(e.runner1)
		}, end: complete(done()), status: statusDone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, g := tt.lease(t)
			if g == nil {
				t.Fatal("the job was not leased")
			}
			fake := &notify.Fake{}
			e.keepLease(g.JobID)
			e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
			e.elapse(10 * time.Minute)
			e.wantDrain("with the job still leased at 10m", fake, 0, 0)

			ended := e.clock.Now().Add(7 * time.Second)
			if tt.before != nil {
				tt.before(e, g, ended)
				e.elapse(30 * time.Second) // the sweep that finds the end
			} else {
				e.clock.Advance(7 * time.Second)
				tt.end(e, g, ended)
			}
			if got := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); got != tt.status {
				t.Fatalf("the job is %s, want %s", got, tt.status)
			}
			if got := e.str("SELECT COALESCE(last_job_ended_at, '') FROM pauses"); got != fmtTime(ended) {
				t.Fatalf("the clock restarted at %q, want the job's end %s", got, fmtTime(ended))
			}
			e.elapseTo(ended.Add(5*time.Minute - time.Second))
			e.wantDrain("4m59s after the job's end", fake, 0, 0)
			e.elapseTo(ended.Add(5 * time.Minute))
			e.wantDrain("5m after the job's end", fake, 1, 1)
		})
	}
}

// TestAbandonedDrainCountsALeaseBetweenTwoSweeps: a foreman turn that
// carries a user message leases through the pause, and one that leases
// and ends with no tick between restarts the clock at its own end.
func TestAbandonedDrainCountsALeaseBetweenTwoSweeps(t *testing.T) {
	e, fake := newDrainEnv(t)
	e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
	e.elapse(4 * time.Minute)
	e.clock.Advance(5 * time.Second)
	if res, err := e.eng.AskForeman(e.ctx, "", "what is left?", "c1"); err != nil || res.Outcome != WakeWoken {
		t.Fatalf("ask under the pause = %+v, %v; want woken", res, err)
	}
	g := e.leaseForeman()
	if g == nil {
		t.Fatal("the turn the message woke did not lease through the pause")
	}
	e.clock.Advance(5 * time.Second)
	if ans := e.complete(g, Completion{Result: "nothing"}); ans != AnsOK {
		t.Fatalf("complete the turn: %s", ans)
	}
	ended := e.clock.Now()
	e.elapseTo(ended.Add(5*time.Minute - time.Second))
	e.wantDrain("4m59s after the turn's end", fake, 0, 0)
	e.elapseTo(ended.Add(5 * time.Minute))
	e.wantDrain("5m after the turn's end", fake, 1, 1)
}

// TestAbandonedDrainStandsThroughALaterTurn: once raised, a turn leased
// through the pause does not clear the entry, nor make a second event.
func TestAbandonedDrainStandsThroughALaterTurn(t *testing.T) {
	e, fake := newDrainEnv(t)
	e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
	e.elapse(5 * time.Minute)
	e.wantDrain("at 5m", fake, 1, 1)
	if _, err := e.eng.AskForeman(e.ctx, "", "what is left?", "c1"); err != nil {
		t.Fatalf("ask: %v", err)
	}
	g := e.leaseForeman()
	if g == nil {
		t.Fatal("the turn did not lease through the pause")
	}
	if got := e.drainEntries(0); len(got) != 1 {
		t.Fatalf("entries while the turn runs = %+v, want the one still standing", got)
	}
	if ans := e.complete(g, Completion{Result: "nothing"}); ans != AnsOK {
		t.Fatalf("complete the turn: %s", ans)
	}
	e.elapse(6 * time.Minute)
	if got := e.drainEntries(0); len(got) != 1 {
		t.Errorf("entries after the turn = %+v, want one", got)
	}
	if got := e.drainEvents(); got != 1 {
		t.Errorf("drain_abandoned events = %d, want 1", got)
	}
}

// TestOtherPausesAreNeverAbandoned: the user's engine pause, a project's
// pause of either origin and a drain over a user's pause stand an hour
// with no entry.
func TestOtherPausesAreNeverAbandoned(t *testing.T) {
	for _, tt := range []struct {
		name  string
		pause func(e *env)
	}{
		{"the user's", func(e *env) { e.pauseEngine(PauseOriginUser, "cli") }},
		{"a project's", func(e *env) { e.pauseProject(PauseOriginUser, "cli") }},
		{"a project's drain", func(e *env) { e.pauseProject(PauseOriginDrain, "cli") }},
		{"a drain over the user's", func(e *env) {
			e.pauseEngine(PauseOriginUser, "cli")
			e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, fake := newDrainEnv(t)
			tt.pause(e)
			e.elapse(time.Hour)
			e.wantDrain("after an hour", fake, 0, 0)
		})
	}
}

// TestAbandonedDrainClears: the lift `brigada start` makes, the user's
// resume and the user's own pause each take the entry down for good, and
// a later drain is a pause of its own, with its own entry and event.
func TestAbandonedDrainClears(t *testing.T) {
	for _, tt := range []struct {
		name  string
		clear func(e *env) error
		// userPause says the pause stands on, the user's now.
		userPause bool
	}{
		{name: "ResumeDrain", clear: func(e *env) error { _, err := e.eng.ResumeDrain(e.ctx, "start"); return err }},
		{name: "Resume", clear: func(e *env) error { _, err := e.eng.Resume(e.ctx, 0, "cli"); return err }},
		{name: "a user's Pause", clear: func(e *env) error {
			_, err := e.eng.Pause(e.ctx, 0, PauseOriginUser, "cli")
			return err
		}, userPause: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, fake := newDrainEnv(t)
			e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
			e.elapse(5 * time.Minute)
			e.wantDrain("at 5m", fake, 1, 1)
			if err := tt.clear(e); err != nil {
				t.Fatal(err)
			}
			e.wantDrain("right after", fake, 0, 1)
			e.elapse(time.Hour)
			e.wantDrain("an hour after", fake, 0, 1)
			if tt.userPause {
				return
			}
			e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
			e.elapse(4 * time.Minute)
			e.wantDrain("4m into a second drain", fake, 0, 1)
			e.elapse(time.Minute)
			e.wantDrain("5m into a second drain", fake, 1, 2)
		})
	}
}

// TestAbandonedDrainAfterAnEngineStart: an engine started over an old
// drain pause raises nothing until it has been up 5 minutes itself; when
// the pause's event is already recorded the entry returns then, with no
// second event or notification.
func TestAbandonedDrainAfterAnEngineStart(t *testing.T) {
	e, fake := newDrainEnv(t)
	e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
	e.elapse(4 * time.Minute)

	e.clock.Advance(2 * time.Hour) // no engine runs
	e.startEngine()
	start := e.clock.Now()
	e.mustSweep()
	e.wantDrain("at the start", fake, 0, 0)
	e.elapseTo(start.Add(5*time.Minute - time.Second))
	e.wantDrain("4m59s after the start", fake, 0, 0)
	e.elapseTo(start.Add(5 * time.Minute))
	e.wantDrain("5m after the start", fake, 1, 1)

	e.clock.Advance(2 * time.Hour)
	e.startEngine()
	start = e.clock.Now()
	e.mustSweep()
	e.wantDrain("at the second start", fake, 0, 1)
	e.elapseTo(start.Add(5*time.Minute - time.Second))
	e.wantDrain("4m59s after the second start", fake, 0, 1)
	e.elapseTo(start.Add(5 * time.Minute))
	e.wantDrain("5m after the second start", fake, 1, 1)
	e.elapse(time.Hour)
	e.wantDrain("an hour later", fake, 1, 1)
}

// TestAbandonedDrainBelongsToNoProject: each project's view holds the
// entry and the unscoped one holds it once, its count the whole engine's;
// the project list counts it nowhere, and no foreman is woken.
func TestAbandonedDrainBelongsToNoProject(t *testing.T) {
	e, fake := newDrainEnv(t)
	e.startEngine()
	other := e.addProject("https://example.invalid/second.git")
	plan := e.addPlanState(other, "the other plan", "active", e.clock.Now())
	task := e.addTaskToPlan(plan, "the other task", "ready")
	e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
	e.submit(e.work())
	e.submit(SubmitParams{Key: fmt.Sprintf("task:%d", task), ProjectID: other, TaskID: task,
		Kind: KindWork, Mode: ModeFresh, Prompt: "the other work"})
	needs := func() map[int64]int {
		t.Helper()
		projects, err := e.eng.Projects(e.ctx)
		if err != nil {
			t.Fatalf("list the projects: %v", err)
		}
		out := map[int64]int{}
		for _, p := range projects {
			out[p.ProjectID] = p.NeedsYou
		}
		return out
	}
	const wakes = `SELECT (SELECT COUNT(*) FROM jobs) * 1000000
		+ (SELECT COUNT(*) FROM foreman_inbox) * 1000`
	before, queued := needs(), e.int(wakes)

	e.elapse(5 * time.Minute)
	e.wantDrain("at 5m", fake, 1, 1)
	for _, project := range []int64{0, e.project, other} {
		got := e.drainEntries(project)
		if len(got) != 1 {
			t.Fatalf("entries in the view of project %d = %+v, want one", project, got)
		}
		want := abandonedDrainReason(e.str("SELECT started_at FROM pauses"), 2)
		if got[0].Reason != want {
			t.Errorf("the reason in the view of project %d = %q, want %q", project, got[0].Reason, want)
		}
	}
	after := needs()
	if len(before) < 2 || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("project list counts = %v, want them unchanged: %v", after, before)
	}
	if got := e.int(wakes); got != queued {
		t.Errorf("jobs and foreman inbox rows = %d, want %d: the event wakes nothing", got, queued)
	}
}

// pausesOf is the live pauses of the status of project.
func (e *env) pausesOf(project int64) []LivePause {
	e.t.Helper()
	st, err := e.eng.Status(e.ctx, project)
	if err != nil {
		e.t.Fatalf("status: %v", err)
	}
	return st.Pauses
}

// TestAbandonedDrainMarksThePause: the engine's drain pause carries
// Abandoned from the sweep that raised the entry until the pause is
// lifted, in every view; a drain not yet abandoned, a user's pause and a
// project's pause never do, and the JSON field is left out when false.
func TestAbandonedDrainMarksThePause(t *testing.T) {
	e, _ := newDrainEnv(t)
	other := e.addProject("https://example.invalid/second.git")
	e.pauseEngine(PauseOriginDrain, "stop --engine --drain")
	t0 := e.clock.Now()
	marks := func(project int64) []bool {
		var out []bool
		for _, p := range e.pausesOf(project) {
			out = append(out, p.Abandoned)
		}
		return out
	}
	e.elapseTo(t0.Add(5*time.Minute - time.Second))
	if got := marks(0); len(got) != 1 || got[0] {
		t.Fatalf("at 4m59s: abandoned = %v, want [false]", got)
	}
	if b, _ := json.Marshal(e.pausesOf(0)[0]); strings.Contains(string(b), "abandoned") {
		t.Errorf("a pause that is not abandoned marshals as %s, want no abandoned field", b)
	}
	e.elapseTo(t0.Add(5 * time.Minute))
	for _, project := range []int64{0, e.project, other} {
		if got := marks(project); len(got) != 1 || !got[0] {
			t.Errorf("at 5m, project %d: abandoned = %v, want [true]", project, got)
		}
	}
	if b, _ := json.Marshal(e.pausesOf(0)[0]); !strings.Contains(string(b), `"abandoned":true`) {
		t.Errorf("an abandoned pause marshals as %s, want abandoned true", b)
	}
	// A user's pause over it is the user's: no mark, no entry.
	e.pauseEngine(PauseOriginUser, "pause")
	if got := marks(0); len(got) != 1 || got[0] {
		t.Errorf("after the user's pause: abandoned = %v, want [false]", got)
	}
}
