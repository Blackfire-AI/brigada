package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// fakeWaitReader answers wait's polls from a list of statuses, the last
// one repeated, and records the report ids each poll read after.
type fakeWaitReader struct {
	polls  []api.Status
	errAt  int // 1-based poll that fails with err; 0: none
	err    error
	calls  int
	sinces []int64
	alls   []bool
}

func (f *fakeWaitReader) next() (api.Status, error) {
	f.calls++
	if f.errAt != 0 && f.calls >= f.errAt {
		return api.Status{}, f.err
	}
	i := min(f.calls, len(f.polls)) - 1
	return f.polls[i], nil
}

func (f *fakeWaitReader) Status(context.Context) (api.Status, error) {
	f.sinces = append(f.sinces, -1)
	f.alls = append(f.alls, false)
	return f.next()
}

func (f *fakeWaitReader) StatusSince(_ context.Context, all bool, since int64) (api.Status, error) {
	f.sinces = append(f.sinces, since)
	f.alls = append(f.alls, all)
	return f.next()
}

// testLoop is a wait loop over r with a fake clock: each sleep moves the
// clock by the interval, so a timeout passes without real waiting.
func testLoop(r waitReader, sc waitScope, seen *waitState, timeout time.Duration) waitLoop {
	clock := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	l := waitLoop{
		reader:   r,
		runner:   func() string { return "up" },
		scope:    sc,
		seen:     seen,
		interval: 5 * time.Second,
		now:      func() time.Time { return clock },
		sleep:    func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil },
	}
	if timeout > 0 {
		l.deadline = clock.Add(timeout)
	}
	return l
}

func allEvents(t *testing.T) map[string]bool {
	t.Helper()
	ev, err := parseWaitFor("all")
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func plan(id int64, state string, tasks ...engine.StatusTask) engine.StatusPlan {
	return engine.StatusPlan{ID: id, Title: "plan " + state, State: state, Tasks: tasks}
}

func task(id int64, state string) engine.StatusTask {
	return engine.StatusTask{ID: id, Title: "task", State: state, Class: "implement"}
}

// cursorOf reads the state a printed cursor carries.
func cursorOf(t *testing.T, out waitOutput) *waitState {
	t.Helper()
	s, err := decodeCursor(out.Cursor)
	if err != nil {
		t.Fatalf("cursor %q: %v", out.Cursor, err)
	}
	return &s
}

func TestWaitPlanAwaitingApproval(t *testing.T) {
	waiting := api.Status{
		Plans: []engine.StatusPlan{plan(5, "pending_approval", task(9, "pending"))},
		NeedsYou: []engine.NeedsYouItem{{Kind: "plan", ID: 5, State: "pending_approval", Title: "plan"},
			{Kind: "plan", ID: 6, State: "pending_approval", Title: "another plan"}},
	}
	r := &fakeWaitReader{polls: []api.Status{{}, {}, waiting}}
	out, code, err := testLoop(r, waitScope{plan: 5, events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	if out.Event != waitPlanAwaitingApproval || len(out.Events) != 1 {
		t.Fatalf("events = %+v, want plan 5's approval alone: its needs-you entry is not said twice, plan 6 is out of scope", out.Events)
	}
	if e := out.Events[0]; e.Plan != 5 || e.State != "pending_approval" || e.Command != "brigada status --plan 5" {
		t.Errorf("event = %+v", e)
	}
	if len(out.NeedsYou) != 2 {
		t.Errorf("needs_you = %+v, want the whole queue now", out.NeedsYou)
	}
	if r.calls != 3 {
		t.Errorf("polls = %d, want 3: the plan appeared on the third", r.calls)
	}
	// The cursor carries the approval: the same state reports nothing,
	// and the plan finishing reports again.
	done := api.Status{Plans: []engine.StatusPlan{plan(5, "done", task(9, "done"))}}
	r2 := &fakeWaitReader{polls: []api.Status{waiting, done}}
	out2, code, err := testLoop(r2, waitScope{plan: 5, events: allEvents(t)}, cursorOf(t, out), 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("second run = %d, %v", code, err)
	}
	if out2.Event != waitPlanFinished || r2.calls != 2 {
		t.Fatalf("second wait = %+v after %d polls, want plan_finished on the second", out2.Events, r2.calls)
	}
	var kinds []string
	for _, e := range out2.Events {
		kinds = append(kinds, e.Event)
	}
	if want := []string{waitPlanFinished, waitTaskFinished}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("events = %v, want %v", kinds, want)
	}
}

// A scoped plan already waiting when wait starts, with no cursor, is
// reported at once.
func TestWaitScopedPlanAlreadyWaiting(t *testing.T) {
	r := &fakeWaitReader{polls: []api.Status{{Plans: []engine.StatusPlan{plan(5, "pending_approval")}}}}
	out, code, _ := testLoop(r, waitScope{plan: 5, events: allEvents(t)}, nil, 0).run(context.Background())
	if code != 0 || out.Event != waitPlanAwaitingApproval || r.calls != 1 {
		t.Fatalf("code %d, out %+v after %d polls", code, out, r.calls)
	}
}

func TestWaitTaskDone(t *testing.T) {
	running := api.Status{Plans: []engine.StatusPlan{plan(1, "active", task(7, "running"), task(8, "running"))}}
	done := api.Status{Plans: []engine.StatusPlan{plan(1, "active", task(7, "done"), task(8, "running"))}}
	r := &fakeWaitReader{polls: []api.Status{running, running, done}}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	want := waitEvent{Event: waitTaskFinished, Task: 7, Plan: 1, State: "done", From: "running", Title: "task"}
	if len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("events = %+v, want %+v", out.Events, want)
	}
	// --task narrows: task 8 alone, which needs help next.
	help := api.Status{Plans: []engine.StatusPlan{plan(1, "active", task(7, "done"), task(8, "needs_foreman"))}}
	r2 := &fakeWaitReader{polls: []api.Status{done, help}}
	out2, _, _ := testLoop(r2, waitScope{task: 8, events: allEvents(t)}, cursorOf(t, out), 0).run(context.Background())
	if len(out2.Events) != 1 || out2.Events[0].Event != waitTaskNeedsHelp || out2.Events[0].Task != 8 {
		t.Fatalf("events = %+v, want task 8 needing help", out2.Events)
	}
}

// TestWaitWaitOver: a parked task's awaited task ended (§6.1) — the
// status carries the link's wait_over — and wait reports it once, naming
// both tasks and how the awaited one ended; it is in scope for the parked
// task and for the awaited one, and the cursor keeps it from repeating.
func TestWaitWaitOver(t *testing.T) {
	parked := func(over *engine.StatusWaitOver) api.Status {
		a := task(7, "needs_foreman")
		a.WaitsOn, a.WaitOver = 8, over
		return api.Status{Plans: []engine.StatusPlan{plan(1, "active", a, task(8, "running")), plan(2, "active", task(9, "running"))}}
	}
	waiting, over := parked(nil), parked(&engine.StatusWaitOver{Event: 40, Ended: "landed"})
	over.Plans[0].Tasks[1].State = "done"
	for _, sc := range []waitScope{{task: 7}, {task: 8}, {plan: 1}, {}} {
		sc.events = allEvents(t)
		r := &fakeWaitReader{polls: []api.Status{waiting, waiting, over}}
		out, code, err := testLoop(r, sc, cursorOf(t, waitOutput{Cursor: encodeCursor(newWaitView(waiting, "up").state())}), 0).run(context.Background())
		if err != nil || code != 0 {
			t.Fatalf("scope %+v: run = %d, %v", sc, code, err)
		}
		if out.Event != waitWaitOver || r.calls != 3 {
			t.Fatalf("scope %+v: events %+v after %d polls, want wait_over on the third", sc, out.Events, r.calls)
		}
		want := waitEvent{Event: waitWaitOver, Task: 7, Plan: 1, State: "needs_foreman", Title: "task", WaitsOn: 8, Ended: "landed",
			Reason: "task 7 waited for task 8, which landed", Command: "brigada history --task 7"}
		if out.Events[0] != want {
			t.Errorf("scope %+v: event = %+v, want %+v", sc, out.Events[0], want)
		}
		// The cursor carries it: the same status reports nothing more.
		r2 := &fakeWaitReader{polls: []api.Status{over}}
		out2, code, _ := testLoop(r2, sc, cursorOf(t, out), 10*time.Second).run(context.Background())
		if code != waitExitTimeout {
			t.Errorf("scope %+v: second wait = %d %+v, want the timeout", sc, code, out2.Events)
		}
	}
	// Another task's scope does not hear it.
	r := &fakeWaitReader{polls: []api.Status{waiting, over}}
	out, code, _ := testLoop(r, waitScope{task: 9, events: allEvents(t)}, cursorOf(t, waitOutput{Cursor: encodeCursor(newWaitView(waiting, "up").state())}), 10*time.Second).run(context.Background())
	if code != waitExitTimeout {
		t.Errorf("task 9's wait = %d %+v, want the timeout", code, out.Events)
	}
	// --for task selects it; --for report does not.
	if ev, _ := parseWaitFor("task"); !ev[waitWaitOver] {
		t.Error("--for task does not select wait_over")
	}
	if ev, _ := parseWaitFor("report"); ev[waitWaitOver] {
		t.Error("--for report selects wait_over")
	}
}

func TestWaitReportArrived(t *testing.T) {
	text := "Plan 39 is done.\n\nDecisions for you:\n1. a\n2. b\n3. c\nline 7\nline 8\nline 9\nline 10"
	before := api.Status{Report: &engine.StatusReport{EventID: 10, JobID: 40}}
	after := api.Status{
		Report:  &engine.StatusReport{EventID: 11, JobID: 99, Text: "Plan 39 is done.…"},
		Reports: []engine.StatusReport{{EventID: 11, JobID: 99, ProjectID: 2, Text: text}},
	}
	r := &fakeWaitReader{polls: []api.Status{before, before, after}}
	out, code, err := testLoop(r, waitScope{plan: 39, events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	if !reflect.DeepEqual(r.sinces, []int64{-1, 10, 10}) {
		t.Errorf("polls read reports after %v, want a plain status, then after report 10", r.sinces)
	}
	want := waitEvent{Event: waitReport, Job: 99, Project: 2,
		Head: "Plan 39 is done.\n\nDecisions for you:\n1. a\n2. b\n3. c\nline 7\nline 8", Truncated: true,
		Command: "brigada report --job 99"}
	if len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("events = %+v, want %+v", out.Events, want)
	}
	if got := cursorOf(t, out).Report; got != 11 {
		t.Errorf("cursor report = %d, want 11", got)
	}
}

// TestWaitVeryLongReportCarriesHeadAndCommand pins wait's own preview
// form for a very long report: the first reportHeadLines lines of the
// whole report (not the status's five-line preview), marked truncated,
// with wait's own pointer command naming the job.
func TestWaitVeryLongReportCarriesHeadAndCommand(t *testing.T) {
	lines := make([]string, 200)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	whole := strings.Join(lines, "\n")
	before := api.Status{Report: &engine.StatusReport{EventID: 6, JobID: 40}}
	after := api.Status{
		Report:  &engine.StatusReport{EventID: 7, JobID: 41, Text: "line 1\nline 2\nline 3\nline 4\nline 5… (full: brigada history --job 41)"},
		Reports: []engine.StatusReport{{EventID: 7, JobID: 41, ProjectID: 1, Text: whole}},
	}
	r := &fakeWaitReader{polls: []api.Status{before, after}}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	want := waitEvent{Event: waitReport, Job: 41, Project: 1,
		Head: strings.Join(lines[:reportHeadLines], "\n"), Truncated: true,
		Command: "brigada report --job 41"}
	if len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("events = %+v, want %+v", out.Events, want)
	}
}

// TestWaitReportBehindStatusNotRepeated covers a report that lands
// between the engine's status read and its reports read: it is only among
// the reports, and the cursor must still move past it.
func TestWaitReportBehindStatusNotRepeated(t *testing.T) {
	torn := api.Status{
		Report:  &engine.StatusReport{EventID: 10, JobID: 40},
		Reports: []engine.StatusReport{{EventID: 11, JobID: 99, Text: "turn"}},
	}
	r := &fakeWaitReader{polls: []api.Status{torn}}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, &waitState{Report: 10}, 0).run(context.Background())
	if err != nil || code != 0 || len(out.Events) != 1 || out.Events[0].Job != 99 {
		t.Fatalf("code %d err %v events %+v, want report 11", code, err, out.Events)
	}
	if got := cursorOf(t, out).Report; got != 11 {
		t.Errorf("cursor report = %d, want the delivered 11", got)
	}
	r2 := &fakeWaitReader{polls: []api.Status{torn}}
	out2, code, err := testLoop(r2, waitScope{events: allEvents(t)}, cursorOf(t, out), time.Minute).run(context.Background())
	if err != nil || code != waitExitTimeout {
		t.Fatalf("code %d err %v events %+v, want a timeout: report 11 was delivered", code, err, out2.Events)
	}
}

// TestWaitReportAfterReadsDeliveredOnce covers a report that lands after a
// wait's reads: the next wait with the cursor delivers it, and only it.
func TestWaitReportAfterReadsDeliveredOnce(t *testing.T) {
	first := engine.StatusReport{EventID: 11, JobID: 99, Text: "turn"}
	later := engine.StatusReport{EventID: 12, JobID: 100, Text: "next turn"}
	r := &fakeWaitReader{polls: []api.Status{{
		Report:  &engine.StatusReport{EventID: 10, JobID: 40},
		Reports: []engine.StatusReport{first},
	}}}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, &waitState{Report: 10}, 0).run(context.Background())
	if err != nil || code != 0 || len(out.Events) != 1 || out.Events[0].Job != 99 {
		t.Fatalf("code %d err %v events %+v, want report 11 alone", code, err, out.Events)
	}
	after := api.Status{
		Report:  &engine.StatusReport{EventID: 12, JobID: 100},
		Reports: []engine.StatusReport{first, later},
	}
	r2 := &fakeWaitReader{polls: []api.Status{after}}
	out2, code, err := testLoop(r2, waitScope{events: allEvents(t)}, cursorOf(t, out), 0).run(context.Background())
	if err != nil || code != 0 || len(out2.Events) != 1 || out2.Events[0].Job != 100 {
		t.Fatalf("code %d err %v events %+v, want report 12 alone", code, err, out2.Events)
	}
	r3 := &fakeWaitReader{polls: []api.Status{after}}
	out3, code, err := testLoop(r3, waitScope{events: allEvents(t)}, cursorOf(t, out2), time.Minute).run(context.Background())
	if err != nil || code != waitExitTimeout {
		t.Fatalf("code %d err %v events %+v, want a timeout: both reports were delivered", code, err, out3.Events)
	}
}

func TestWaitNeedsYou(t *testing.T) {
	queue := api.Status{NeedsYou: []engine.NeedsYouItem{{Kind: "task", ID: 3, PlanID: 1, State: "done", Title: "land it", Reason: "held by rule gate_land"}}}
	// No cursor: what stands waiting is reported at once.
	r := &fakeWaitReader{polls: []api.Status{queue}}
	out, code, _ := testLoop(r, waitScope{events: allEvents(t)}, nil, 0).run(context.Background())
	want := waitEvent{Event: waitNeedsYou, Kind: "task", Task: 3, Plan: 1, State: "done", Title: "land it", Reason: "held by rule gate_land"}
	if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("code %d events %+v, want %+v", code, out.Events, want)
	}
	// With its cursor the same entry is not news: the wait times out.
	r2 := &fakeWaitReader{polls: []api.Status{queue}}
	out2, code, _ := testLoop(r2, waitScope{events: allEvents(t)}, cursorOf(t, out), time.Minute).run(context.Background())
	if code != waitExitTimeout || out2.Event != waitTimeout || len(out2.NeedsYou) != 1 {
		t.Fatalf("code %d out %+v, want a timeout that still lists the standing entry", code, out2)
	}
}

func TestWaitEngineDown(t *testing.T) {
	r := &fakeWaitReader{polls: []api.Status{{}}, errAt: 2, err: errors.New("dial unix: connection refused")}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != waitExitEngineDown || out.Event != waitEngineDown || out.Cursor == "" {
		t.Fatalf("code %d err %v out %+v, want engine_down with a cursor", code, err, out)
	}
	// An API error is not the engine going down.
	r2 := &fakeWaitReader{polls: []api.Status{{}}, errAt: 1, err: &api.StatusError{Status: 403}}
	if _, code, err := testLoop(r2, waitScope{events: allEvents(t)}, nil, 0).run(context.Background()); code != 1 || err == nil {
		t.Fatalf("code %d err %v, want 1 and the error", code, err)
	}
}

func TestWaitTimeout(t *testing.T) {
	r := &fakeWaitReader{polls: []api.Status{{Plans: []engine.StatusPlan{plan(1, "active")}}}}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, nil, 30*time.Second).run(context.Background())
	if err != nil || code != waitExitTimeout || out.Event != waitTimeout || out.Cursor == "" {
		t.Fatalf("code %d err %v out %+v", code, err, out)
	}
	if r.calls != 7 {
		t.Errorf("polls = %d, want 7: one every 5s over 30s", r.calls)
	}
}

func TestWaitRunnerDown(t *testing.T) {
	r := &fakeWaitReader{polls: []api.Status{{}}}
	l := testLoop(r, waitScope{events: allEvents(t)}, nil, 0)
	runner := []string{"up", "up", "down"}
	n := 0
	l.runner = func() string { s := runner[min(n, len(runner)-1)]; n++; return s }
	out, code, _ := l.run(context.Background())
	if code != 0 || out.Event != waitRunnerDown || r.calls != 3 {
		t.Fatalf("code %d out %+v after %d polls", code, out, r.calls)
	}
	// Its cursor knows the runner is down: no second report.
	l2 := testLoop(&fakeWaitReader{polls: []api.Status{{}}}, waitScope{events: allEvents(t)}, cursorOf(t, out), 10*time.Second)
	l2.runner = func() string { return "down" }
	if _, code, _ := l2.run(context.Background()); code != waitExitTimeout {
		t.Fatalf("code %d, want a timeout", code)
	}
}

func TestWaitCoolingBlocksPlan(t *testing.T) {
	st := api.Status{
		Plans: []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(5, "ready"))},
		Held: []engine.HeldJob{
			{ID: 70, TaskID: 5, Kind: "work", Layer: "cooling", Agent: "codex/gpt-5", Until: "2026-12-02T12:00:00Z"},
			{ID: 71, TaskID: 4, Kind: "work", Layer: "cooling", Agent: "claude/opus", Until: "2026-12-02T11:00:00Z"},
		},
	}
	r := &fakeWaitReader{polls: []api.Status{{Plans: st.Plans}, st}}
	out, code, _ := testLoop(r, waitScope{plan: 1, events: allEvents(t)}, nil, 0).run(context.Background())
	want := waitEvent{Event: waitCooling, Agent: "claude/opus", Task: 4, Plan: 1, Job: 71, Until: "2026-12-02T11:00:00Z", Reason: "a queued job waits for this cooling agent"}
	if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("events %+v, want plan 1's cooling agent alone: %+v", out.Events, want)
	}
}

func heldCooling(id, taskID int64, agent, until string) engine.HeldJob {
	return engine.HeldJob{ID: id, TaskID: taskID, Kind: "work", Layer: "cooling", Agent: agent, Until: until}
}

func coolingEvent(agent string, task, plan, job int64, until string) waitEvent {
	return waitEvent{Event: waitCooling, Agent: agent, Task: task, Plan: plan, Job: job, Until: until, Reason: "a queued job waits for this cooling agent"}
}

// TestWaitCoolingAnotherPlansOlderJobDoesNotHideWatchedWork: plan 2's
// job is held on the cooling agent first and plan 1's starts waiting
// later; `wait --plan 1` (and `--task 4`) names plan 1's own job, not
// the older out-of-scope one the status lists first.
func TestWaitCoolingAnotherPlansOlderJobDoesNotHideWatchedWork(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(5, "ready"))}
	other := heldCooling(70, 5, "claude/opus", "2026-12-02T11:00:00Z")
	own := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{other, own}}
	want := coolingEvent("claude/opus", 4, 1, 71, "2026-12-02T11:00:00Z")
	for _, sc := range []waitScope{{plan: 1}, {task: 4}} {
		sc.events = allEvents(t)
		r := &fakeWaitReader{polls: []api.Status{{Plans: plans, Held: []engine.HeldJob{other}}, blocked}}
		out, code, _ := testLoop(r, sc, nil, 10*time.Second).run(context.Background())
		if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
			t.Fatalf("scope %+v: code %d, events %+v, want %+v", sc, code, out.Events, want)
		}
		// One wait period is reported once: the cursor the wait printed
		// does not repeat the event.
		r2 := &fakeWaitReader{polls: []api.Status{blocked}}
		if out2, code, _ := testLoop(r2, sc, cursorOf(t, out), 10*time.Second).run(context.Background()); code != waitExitTimeout {
			t.Fatalf("scope %+v: second wait = %d %+v, want a timeout", sc, code, out2.Events)
		}
	}
}

// TestWaitCoolingForemanTurnDoesNotHideWatchedWork: the same, with the
// older held job a foreman turn — a job with no task.
func TestWaitCoolingForemanTurnDoesNotHideWatchedWork(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready"))}
	foreman := engine.HeldJob{ID: 70, Kind: "foreman", Layer: "cooling", Agent: "claude/opus", Until: "2026-12-02T11:00:00Z"}
	own := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{foreman, own}}
	r := &fakeWaitReader{polls: []api.Status{{Plans: plans, Held: []engine.HeldJob{foreman}}, blocked}}
	out, code, _ := testLoop(r, waitScope{plan: 1, events: allEvents(t)}, nil, 10*time.Second).run(context.Background())
	want := coolingEvent("claude/opus", 4, 1, 71, "2026-12-02T11:00:00Z")
	if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("code %d, events %+v, want %+v", code, out.Events, want)
	}
}

// TestWaitCoolingWatchedWorkWaitingAtTheStartIsTheBaseline: without a
// cursor, another plan's job already waiting for the agent is part of
// the baseline; plan 1's job starting to wait later is reported.
func TestWaitCoolingWatchedWorkWaitingAtTheStartIsTheBaseline(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(5, "ready"))}
	other := heldCooling(70, 5, "claude/opus", "2026-12-02T11:00:00Z")
	own := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	r := &fakeWaitReader{polls: []api.Status{
		{Plans: plans, Held: []engine.HeldJob{other}},
		{Plans: plans, Held: []engine.HeldJob{other, own}},
	}}
	out, code, _ := testLoop(r, waitScope{plan: 1, events: allEvents(t)}, nil, 10*time.Second).run(context.Background())
	want := coolingEvent("claude/opus", 4, 1, 71, "2026-12-02T11:00:00Z")
	if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("code %d, events %+v, want %+v", code, out.Events, want)
	}
}

// TestWaitCoolingWatchedWorkAcrossCursorWaits: the same, over two waits
// joined by --cursor: the first wait's cursor holds the other plan's
// waiting task, and the second wait reports plan 1's job that started
// waiting in between.
func TestWaitCoolingWatchedWorkAcrossCursorWaits(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(5, "ready"))}
	other := heldCooling(70, 5, "claude/opus", "2026-12-02T11:00:00Z")
	own := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	sc := waitScope{plan: 1, events: allEvents(t)}
	r1 := &fakeWaitReader{polls: []api.Status{{Plans: plans, Held: []engine.HeldJob{other}}}}
	out1, code1, _ := testLoop(r1, sc, nil, 10*time.Second).run(context.Background())
	if code1 != waitExitTimeout {
		t.Fatalf("first wait = %d %+v, want a timeout: only another plan's job waits", code1, out1.Events)
	}
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{other, own}}
	r2 := &fakeWaitReader{polls: []api.Status{blocked}}
	out2, code2, _ := testLoop(r2, sc, cursorOf(t, out1), 10*time.Second).run(context.Background())
	want := coolingEvent("claude/opus", 4, 1, 71, "2026-12-02T11:00:00Z")
	if code2 != 0 || len(out2.Events) != 1 || out2.Events[0] != want {
		t.Fatalf("second wait = %d %+v, want %+v", code2, out2.Events, want)
	}
}

// TestWaitCoolingOutOfScopeHeldGivesNoEvent: only a job of another plan
// waits for the agent; the scoped wait has nothing to say.
func TestWaitCoolingOutOfScopeHeldGivesNoEvent(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(5, "ready"))}
	other := heldCooling(70, 5, "claude/opus", "2026-12-02T11:00:00Z")
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{other}}
	for _, sc := range []waitScope{{plan: 1}, {task: 4}} {
		sc.events = allEvents(t)
		r := &fakeWaitReader{polls: []api.Status{blocked}}
		out, code, _ := testLoop(r, sc, nil, 10*time.Second).run(context.Background())
		if code != waitExitTimeout || out.Event != waitTimeout {
			t.Fatalf("scope %+v: code %d, events %+v, want a timeout with no event", sc, code, out.Events)
		}
	}
}

// TestWaitCoolingUnscopedOneEventPerAgent: without --plan or --task,
// one event per agent for its first held job, and a cursor that saw it
// does not repeat it.
func TestWaitCoolingUnscopedOneEventPerAgent(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(6, "ready"))}
	own := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	other := heldCooling(72, 6, "codex/gpt-5", "2026-12-02T12:00:00Z")
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{own, other}}
	sc := waitScope{events: allEvents(t)}
	r := &fakeWaitReader{polls: []api.Status{{Plans: plans}, blocked}}
	out, code, _ := testLoop(r, sc, nil, 0).run(context.Background())
	want := []waitEvent{
		coolingEvent("claude/opus", 4, 1, 71, "2026-12-02T11:00:00Z"),
		coolingEvent("codex/gpt-5", 6, 2, 72, "2026-12-02T12:00:00Z"),
	}
	if code != 0 || !reflect.DeepEqual(out.Events, want) {
		t.Fatalf("code %d, events %+v, want %+v", code, out.Events, want)
	}
	r2 := &fakeWaitReader{polls: []api.Status{blocked}}
	if out2, code, _ := testLoop(r2, sc, cursorOf(t, out), 10*time.Second).run(context.Background()); code != waitExitTimeout {
		t.Fatalf("second wait = %d %+v, want a timeout", code, out2.Events)
	}
}

// TestWaitCoolingOldCursorWithAgentNamesOnly: a cursor an older version
// wrote names the agent without the waiting task ids; the watched work
// still waiting is reported once more, and the new cursor it prints
// carries the ids, so nothing repeats.
func TestWaitCoolingOldCursorWithAgentNamesOnly(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready"))}
	own := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{own}}
	sc := waitScope{plan: 1, events: allEvents(t)}
	old := &waitState{Cooling: []string{"claude/opus"}}
	r := &fakeWaitReader{polls: []api.Status{blocked}}
	out, code, _ := testLoop(r, sc, old, 10*time.Second).run(context.Background())
	want := coolingEvent("claude/opus", 4, 1, 71, "2026-12-02T11:00:00Z")
	if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("code %d, events %+v, want %+v", code, out.Events, want)
	}
	r2 := &fakeWaitReader{polls: []api.Status{blocked}}
	if out2, code, _ := testLoop(r2, sc, cursorOf(t, out), 10*time.Second).run(context.Background()); code != waitExitTimeout {
		t.Fatalf("second wait = %d %+v, want a timeout", code, out2.Events)
	}
}

// TestWaitCoolingTwoTasksOneEventNamesLowestJob: two of the watched
// plan's tasks start waiting for the same agent in the same read; one
// event names the held job with the lowest id, whatever order the
// status listed them in.
func TestWaitCoolingTwoTasksOneEventNamesLowestJob(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(7, "ready"), task(8, "ready"))}
	high := heldCooling(72, 8, "claude/opus", "2026-12-02T11:00:00Z")
	low := heldCooling(71, 7, "claude/opus", "2026-12-02T11:00:00Z")
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{high, low}}
	r := &fakeWaitReader{polls: []api.Status{{Plans: plans}, blocked}}
	out, code, _ := testLoop(r, waitScope{plan: 1, events: allEvents(t)}, nil, 10*time.Second).run(context.Background())
	want := coolingEvent("claude/opus", 7, 1, 71, "2026-12-02T11:00:00Z")
	if code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("code %d, events %+v, want the one event %+v", code, out.Events, want)
	}
}

// TestWaitCoolingCursorCarriesAcrossPlans: the cursor a --plan 1 wait
// wrote records every scope's waiting task ids, so a --plan 2 wait with
// it still hears plan 2's work that started waiting in between.
func TestWaitCoolingCursorCarriesAcrossPlans(t *testing.T) {
	plans := []engine.StatusPlan{plan(1, "active", task(4, "ready")), plan(2, "active", task(5, "ready"))}
	own1 := heldCooling(71, 4, "claude/opus", "2026-12-02T11:00:00Z")
	own2 := heldCooling(80, 5, "claude/opus", "2026-12-02T11:00:00Z")
	r1 := &fakeWaitReader{polls: []api.Status{{Plans: plans, Held: []engine.HeldJob{own1}}}}
	out1, code1, _ := testLoop(r1, waitScope{plan: 1, events: allEvents(t)}, nil, 10*time.Second).run(context.Background())
	if code1 != waitExitTimeout {
		t.Fatalf("first wait = %d %+v, want a timeout: plan 1's job is the baseline", code1, out1.Events)
	}
	blocked := api.Status{Plans: plans, Held: []engine.HeldJob{own1, own2}}
	r2 := &fakeWaitReader{polls: []api.Status{blocked}}
	out2, code2, _ := testLoop(r2, waitScope{plan: 2, events: allEvents(t)}, cursorOf(t, out1), 10*time.Second).run(context.Background())
	want := coolingEvent("claude/opus", 5, 2, 80, "2026-12-02T11:00:00Z")
	if code2 != 0 || len(out2.Events) != 1 || out2.Events[0] != want {
		t.Fatalf("second wait = %d %+v, want %+v", code2, out2.Events, want)
	}
}

// --for selects events: a report wanted alone lets a task finishing pass.
func TestWaitFor(t *testing.T) {
	ev, err := parseWaitFor("report")
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeWaitReader{polls: []api.Status{
		{Plans: []engine.StatusPlan{plan(1, "active", task(2, "running"))}},
		{Plans: []engine.StatusPlan{plan(1, "active", task(2, "done"))}},
		{Plans: []engine.StatusPlan{plan(1, "active", task(2, "done"))}, Report: &engine.StatusReport{EventID: 3}, Reports: []engine.StatusReport{{EventID: 3, JobID: 4, Text: "ok"}}},
	}}
	out, _, _ := testLoop(r, waitScope{events: ev}, nil, 0).run(context.Background())
	if len(out.Events) != 1 || out.Events[0].Event != waitReport || r.calls != 3 {
		t.Fatalf("events %+v after %d polls, want the report alone", out.Events, r.calls)
	}
	if _, err := parseWaitFor("approval,bogus"); err == nil {
		t.Error("an unknown --for word was accepted")
	}
}

// TestWaitSchema pins the JSON field names the guide documents.
func TestWaitSchema(t *testing.T) {
	out := waitOutput{Event: waitReport, At: "2026-12-02T10:00:00Z", Cursor: "c",
		Events: []waitEvent{{Event: waitReport, Plan: 1, Task: 2, Job: 3, Project: 4, Kind: "task", State: "done", From: "running",
			Title: "t", Reason: "r", Agent: "a/b", Until: "u", WaitsOn: 5, Ended: "landed", Head: "h", Truncated: true, Command: "brigada report --job 3"}},
		NeedsYou: []engine.NeedsYouItem{{Kind: "plan", ID: 1, State: "pending_approval", Title: "t"}}}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"event", "at", "events", "needs_you", "cursor"} {
		if _, ok := m[k]; !ok {
			t.Errorf("line lacks %q: %s", k, b)
		}
	}
	got := m["events"].([]any)[0].(map[string]any)
	for _, k := range []string{"event", "plan", "task", "job", "project", "kind", "state", "from", "title", "reason", "agent", "until", "waits_on", "ended", "head", "truncated", "command"} {
		if _, ok := got[k]; !ok {
			t.Errorf("event lacks %q: %s", k, b)
		}
	}
	if len(got) != 17 {
		t.Errorf("event has %d fields, want the 17 documented: %v", len(got), got)
	}
	ny := m["needs_you"].([]any)[0].(map[string]any)
	for _, k := range []string{"kind", "id", "state", "title"} {
		if _, ok := ny[k]; !ok {
			t.Errorf("needs_you entry lacks %q", k)
		}
	}
	// Every event name is one the guide lists.
	guide := guideCorpus(t)
	for _, name := range []string{waitPlanAwaitingApproval, waitPlanFinished, waitTaskFinished, waitTaskNeedsHelp, waitWaitOver, waitReport,
		waitNeedsYou, waitRunnerDown, waitCooling, waitEngineDown, waitTimeout} {
		if !strings.Contains(guide, "`"+name+"`") {
			t.Errorf("GUIDE.md does not document the event %q", name)
		}
	}
}

// TestWaitDoesNotStartTheEngine: over a state directory with no engine,
// wait prints engine_down and exits 3 at once, starting no engine and
// creating no store.
func TestWaitDoesNotStartTheEngine(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"wait", "--state-dir", state, "--timeout", "1m"}, &stdout, &stderr)
	if code != waitExitEngineDown {
		t.Fatalf("exit = %d, want %d; stderr %q", code, waitExitEngineDown, stderr.String())
	}
	var out waitOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Event != waitEngineDown {
		t.Fatalf("stdout %q (%v), want one engine_down line", stdout.String(), err)
	}
	paths := lifecycle.PathsOf(state)
	if lifecycle.EngineRunning(context.Background(), paths.Socket) {
		t.Fatal("wait started an engine")
	}
	for _, p := range []string{paths.Store, paths.Socket} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("wait created %s", p)
		}
	}
}

// methodRecorder serves an in-process engine's handler and records every
// request's method and path.
type methodRecorder struct {
	handler http.Handler
	mu      *sync.Mutex
	seen    *[]string
}

func (m methodRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	*m.seen = append(*m.seen, req.Method+" "+req.URL.Path)
	m.mu.Unlock()
	w := httptest.NewRecorder()
	m.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

// TestWaitAndReportOverTheAPI runs wait, report and status --json
// against a real engine's handler: wait returns on the plan's approval
// request and again on its completion, each line parseable, its cursor
// carried between them; the report prints whole; status --json carries
// the whole reports after an id. Every request wait and report make is
// a GET: they never write.
func TestWaitAndReportOverTheAPI(t *testing.T) {
	ctx := context.Background()
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(ctx, st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	old := connectClient
	connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		_, token, err := lifecycle.TokenForRole(lifecycle.PathsOf(rt.stateDir).Tokens, role)
		if err != nil {
			return nil, fail(stderr, err)
		}
		return api.NewClientWithHTTPClient(&http.Client{Transport: methodRecorder{handler: srv.Handler(), mu: &mu, seen: &requests}}, token), 0
	}
	t.Cleanup(func() { connectClient = old })
	oldProbe := waitRunnerProbe
	waitRunnerProbe = func(string) string { return "up" }
	t.Cleanup(func() { waitRunnerProbe = oldProbe })

	now := time.Now().UTC().Format(engine.TimeLayout)
	exec := func(q string, args ...any) {
		t.Helper()
		if err := st.Update(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES (1, 'example.invalid/org/app', 'main', '{}', 'claude', 'sonnet', ?, ?)`, now, now)
	exec(`INSERT INTO plans (id, project_id, title, state, created_at, updated_at)
		VALUES (1, 1, 'split deploy', 'pending_approval', ?, ?)`, now, now)
	exec(`INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, created_at, updated_at)
		VALUES (1, 1, 'split it', 'Split it.', 'implement', 'pending', 'main', ?, ?)`, now, now)

	wait := func(args ...string) (waitOutput, int) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(ctx, append([]string{"wait", "--state-dir", state, "--interval", "1s", "--timeout", "5s"}, args...), &stdout, &stderr)
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("wait printed %q, want one line; stderr %q", stdout.String(), stderr.String())
		}
		var out waitOutput
		if err := json.Unmarshal([]byte(lines[0]), &out); err != nil {
			t.Fatalf("wait line %q: %v", lines[0], err)
		}
		return out, code
	}
	out, code := wait("--plan", "1")
	if code != 0 || out.Event != waitPlanAwaitingApproval || out.Events[0].Plan != 1 {
		t.Fatalf("first wait = %d %+v, want plan 1 awaiting approval", code, out)
	}

	// The plan is approved and runs to the end, and the foreman reports.
	exec(`UPDATE plans SET state = 'done' WHERE id = 1`)
	exec(`UPDATE tasks SET state = 'done' WHERE id = 1`)
	exec(`INSERT INTO jobs (id, project_id, kind, key, mode, prompt, status, created_at, updated_at)
		VALUES (41, 1, 'foreman', 'report:41', 'fresh', '', 'done', ?, ?)`, now, now)
	report := "Plan 1 is done.\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nDecide: keep the old path?"
	payload, _ := json.Marshal(map[string]string{"report": report})
	exec(`INSERT INTO events (kind, project_id, job_id, payload, created_at) VALUES ('foreman_report', 1, 41, ?, ?)`, string(payload), now)

	out2, code := wait("--plan", "1", "--cursor", out.Cursor)
	if code != 0 || out2.Event != waitPlanFinished {
		t.Fatalf("second wait = %d %+v, want plan_finished", code, out2)
	}
	var saw []string
	for _, e := range out2.Events {
		saw = append(saw, e.Event)
	}
	if want := []string{waitPlanFinished, waitTaskFinished, waitReport}; !reflect.DeepEqual(saw, want) {
		t.Errorf("events = %v, want %v", saw, want)
	}

	// A third wait with that cursor has nothing new: it times out.
	if out3, code := wait("--cursor", out2.Cursor, "--timeout", "1s"); code != waitExitTimeout || out3.Event != waitTimeout {
		t.Errorf("third wait = %d %+v, want a timeout", code, out3)
	}

	var stdout, stderr bytes.Buffer
	for _, args := range [][]string{{"report"}, {"report", "--job", "41"}} {
		stdout.Reset()
		if code := run(ctx, append(args, "--state-dir", state), &stdout, &stderr); code != 0 {
			t.Fatalf("%v = %d, stderr %q", args, code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "foreman report: job 41, project #1, ") || !strings.HasSuffix(stdout.String(), "\n"+report+"\n") {
			t.Errorf("%v printed %q, want the whole report", args, stdout.String())
		}
	}
	mu.Lock()
	for _, r := range requests {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("wait or report made %s: they only read", r)
		}
	}
	mu.Unlock()

	stdout.Reset()
	if code := run(ctx, []string{"status", "--state-dir", state, "--json", "--reports-since", "0"}, &stdout, &stderr); code != 0 {
		t.Fatalf("status --json --reports-since = %d, stderr %q", code, stderr.String())
	}
	var sj api.Status
	if err := json.Unmarshal(stdout.Bytes(), &sj); err != nil {
		t.Fatal(err)
	}
	if len(sj.Reports) != 1 || sj.Reports[0].Text != report || sj.Reports[0].JobID != 41 || sj.Report == nil || sj.Report.EventID != sj.Reports[0].EventID {
		t.Errorf("status --json reports = %+v, report = %+v; want the whole report, its event id on both", sj.Reports, sj.Report)
	}
	if wantPreview := "Plan 1 is done.\nline 2\nline 3\nline 4\nline 5… (full: brigada history --job 41)"; sj.Report.Text != wantPreview {
		t.Errorf("status --json report.text = %q, want the five-line preview with the exact pointer:\n%q", sj.Report.Text, wantPreview)
	}
	if sj.NeedsYou == nil {
		t.Error("status --json has no needs_you list")
	}
	stdout.Reset()
	if code := run(ctx, []string{"status", "--state-dir", state, "--json", "--reports-since", "999"}, &stdout, &stderr); code != 0 {
		t.Fatal(stderr.String())
	}
	if strings.Contains(stdout.String(), `"reports"`) {
		t.Errorf("no report after 999, yet status printed a reports list: %s", stdout.String())
	}
	if code := run(ctx, []string{"status", "--state-dir", state, "--reports-since", "0"}, io.Discard, io.Discard); code != 2 {
		t.Errorf("--reports-since without --json exit = %d, want 2", code)
	}
}

// TestWaitReadsEveryPlanWhenOneLeavesTheWindow covers the default view's
// window of finished plans: a watched plan that finished out of it is
// read with every plan, once, and still reported.
func TestWaitReadsEveryPlanWhenOneLeavesTheWindow(t *testing.T) {
	newer := []engine.StatusPlan{plan(5, "done"), plan(6, "done"), plan(7, "done")}
	running := api.Status{Plans: append([]engine.StatusPlan{plan(1, "active", task(2, "running"))}, newer...)}
	windowed := api.Status{Plans: newer}
	full := api.Status{Plans: append([]engine.StatusPlan{plan(1, "done", task(2, "done"))}, newer...)}
	r := &fakeWaitReader{polls: []api.Status{running, running, windowed, full}}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	if !reflect.DeepEqual(r.alls, []bool{false, false, false, true}) {
		t.Errorf("reads all = %v, want the default view until plan 1 left it, then one full read", r.alls)
	}
	var got []string
	for _, ev := range out.Events {
		got = append(got, ev.Event)
	}
	if !reflect.DeepEqual(got, []string{waitPlanFinished, waitTaskFinished}) {
		t.Fatalf("events = %+v, want plan 1 and task 2 finished", out.Events)
	}
	// The next wait from this cursor reads the default view again: a
	// finished plan out of the window is not looked for.
	r2 := &fakeWaitReader{polls: []api.Status{windowed}}
	if _, code, _ := testLoop(r2, waitScope{events: allEvents(t)}, cursorOf(t, out), time.Minute).run(context.Background()); code != waitExitTimeout {
		t.Fatalf("code = %d, want a timeout", code)
	}
	if slices.Contains(r2.alls, true) {
		t.Errorf("reads all = %v, want none", r2.alls)
	}
}

// TestWaitScopedPlanFinishedLongAgo covers --plan naming a plan that
// finished before the window of finished plans: it is reported at once.
func TestWaitScopedPlanFinishedLongAgo(t *testing.T) {
	windowed := api.Status{Plans: []engine.StatusPlan{plan(5, "done"), plan(6, "done"), plan(7, "done")},
		Report: &engine.StatusReport{EventID: 30}}
	full := api.Status{Plans: append([]engine.StatusPlan{plan(1, "cancelled")}, windowed.Plans...),
		Reports: []engine.StatusReport{{EventID: 30, JobID: 9, Text: "not news"}}}
	r := &fakeWaitReader{polls: []api.Status{windowed, full}}
	out, code, err := testLoop(r, waitScope{plan: 1, events: allEvents(t)}, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	if !reflect.DeepEqual(r.sinces, []int64{-1, 30}) || !reflect.DeepEqual(r.alls, []bool{false, true}) {
		t.Errorf("reads = since %v all %v, want a plain status, then every plan after report 30", r.sinces, r.alls)
	}
	if len(out.Events) != 1 || out.Events[0].Event != waitPlanFinished || out.Events[0].Plan != 1 {
		t.Fatalf("events = %+v, want plan 1 finished alone", out.Events)
	}
}

// TestWaitReportDuringFullReadDelivered covers a report that lands between
// a cursorless wait's first status read and its full read: it is after the
// baseline, so this wait delivers it and the next does not.
func TestWaitReportDuringFullReadDelivered(t *testing.T) {
	windowed := api.Status{Plans: []engine.StatusPlan{plan(5, "done"), plan(6, "done"), plan(7, "done")},
		Report: &engine.StatusReport{EventID: 30, JobID: 8}}
	full := api.Status{Plans: append([]engine.StatusPlan{plan(1, "cancelled")}, windowed.Plans...),
		Report:  &engine.StatusReport{EventID: 31, JobID: 9},
		Reports: []engine.StatusReport{{EventID: 31, JobID: 9, Text: "turn"}}}
	sc := waitScope{plan: 1, events: allEvents(t)}
	r := &fakeWaitReader{polls: []api.Status{windowed, full}}
	out, code, err := testLoop(r, sc, nil, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	if len(out.Events) != 2 || out.Events[0].Event != waitPlanFinished || out.Events[1].Event != waitReport || out.Events[1].Job != 9 {
		t.Fatalf("events = %+v, want plan 1 finished and report 31", out.Events)
	}
	if got := cursorOf(t, out).Report; got != 31 {
		t.Errorf("cursor report = %d, want the delivered 31", got)
	}
	r2 := &fakeWaitReader{polls: []api.Status{windowed, full}}
	out2, code, err := testLoop(r2, sc, cursorOf(t, out), time.Minute).run(context.Background())
	if err != nil || code != waitExitTimeout {
		t.Fatalf("code %d err %v events %+v, want a timeout: report 31 was delivered", code, err, out2.Events)
	}
}

// TestWaitPagesReports covers a backlog past ReportsSinceLimit: each wait
// reports the page it read and its cursor stops at the page's last
// report, so the next wait reads the rest.
func TestWaitPagesReports(t *testing.T) {
	var page []engine.StatusReport
	for i := int64(1); i <= engine.ReportsSinceLimit; i++ {
		page = append(page, engine.StatusReport{EventID: 100 + i, JobID: i, Text: "turn"})
	}
	newest := &engine.StatusReport{EventID: 500, JobID: 77}
	r := &fakeWaitReader{polls: []api.Status{{Report: newest, Reports: page}}}
	seen := &waitState{Report: 100}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, seen, 0).run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run = %d, %v", code, err)
	}
	if len(out.Events) != engine.ReportsSinceLimit {
		t.Fatalf("events = %d, want the page's %d reports", len(out.Events), engine.ReportsSinceLimit)
	}
	if len(r.sinces) == 0 || r.sinces[0] != 100 {
		t.Errorf("reads asked for reports after %v, want the cursor's 100 from the first read", r.sinces)
	}
	if got := cursorOf(t, out).Report; got != 100+engine.ReportsSinceLimit {
		t.Errorf("cursor report = %d, want the page's last, %d, not the newest", got, 100+engine.ReportsSinceLimit)
	}
}

// TestWaitConnectFailureWithTheEngineUp covers a connection that fails
// while the engine answers, a missing token say: the error is reported
// as itself, not as engine_down.
func TestWaitConnectFailureWithTheEngineUp(t *testing.T) {
	oldConnect, oldRunning := connectClient, waitEngineRunning
	connectClient = func(_ context.Context, _ *runtime, _ string, _ bool, stderr io.Writer) (*api.Client, int) {
		fmt.Fprintln(stderr, "brigada: no client token")
		return nil, 1
	}
	waitEngineRunning = func(context.Context, string) bool { return true }
	t.Cleanup(func() { connectClient, waitEngineRunning = oldConnect, oldRunning })
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"wait", "--state-dir", testsupport.ShortStateDir(t)}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "no client token") {
		t.Fatalf("exit %d stdout %q stderr %q, want exit 1 with the token error", code, stdout.String(), stderr.String())
	}
}

// TestWaitFullReadFailure covers a full read that fails: the wait ends as
// engine_down and its cursor still holds the plan it was looking for, so
// the next wait reports it.
func TestWaitFullReadFailure(t *testing.T) {
	newer := []engine.StatusPlan{plan(5, "done"), plan(6, "done"), plan(7, "done")}
	r := &fakeWaitReader{polls: []api.Status{{Plans: newer}}, errAt: 2, err: errors.New("connection refused")}
	seen := &waitState{Plans: map[string][]int64{"active": {1}, "done": {5, 6, 7}}, Report: 40}
	out, code, err := testLoop(r, waitScope{events: allEvents(t)}, seen, 0).run(context.Background())
	if err != nil || code != waitExitEngineDown {
		t.Fatalf("run = %d, %v, want engine_down", code, err)
	}
	if !reflect.DeepEqual(r.sinces, []int64{40, 40}) || !reflect.DeepEqual(r.alls, []bool{false, true}) {
		t.Errorf("reads = since %v all %v, want the windowed and the full read after report 40", r.sinces, r.alls)
	}
	if got := cursorOf(t, out).Plans["active"]; !reflect.DeepEqual(got, []int64{1}) {
		t.Errorf("cursor's active plans = %v, want plan 1 kept", got)
	}
	r2 := &fakeWaitReader{polls: []api.Status{{Plans: newer}, {Plans: append([]engine.StatusPlan{plan(1, "done")}, newer...)}}}
	out2, code, _ := testLoop(r2, waitScope{events: allEvents(t)}, cursorOf(t, out), 0).run(context.Background())
	if code != 0 || len(out2.Events) != 1 || out2.Events[0].Event != waitPlanFinished || out2.Events[0].Plan != 1 {
		t.Fatalf("code %d events %+v, want plan 1 finished", code, out2.Events)
	}
}

// TestWaitReportsAHeldRelease: the entry is a needs-you event naming the
// release, with its whole line, and the cursor reports it once.
func TestWaitReportsAHeldRelease(t *testing.T) {
	entry := engine.NeedsYouItem{Kind: "release", ID: 5, State: "held", Title: "https://example.invalid/r.git",
		Reason: "release 5: staging@0123456789ab -> main, CI green, requested by the user; release: brigada release approve 5; reject: brigada release reject 5"}
	held := api.Status{NeedsYou: []engine.NeedsYouItem{entry}}
	sc := waitScope{events: allEvents(t)}
	r := &fakeWaitReader{polls: []api.Status{{}, held}}
	out, code, err := testLoop(r, sc, nil, time.Minute).run(context.Background())
	want := waitEvent{Event: waitNeedsYou, Kind: "release", State: "held", Title: entry.Title, Reason: entry.Reason, Release: 5}
	if err != nil || code != 0 || len(out.Events) != 1 || out.Events[0] != want {
		t.Fatalf("code %d err %v events %+v, want %+v", code, err, out.Events, want)
	}
	again := &fakeWaitReader{polls: []api.Status{held}}
	if out, code, _ := testLoop(again, sc, cursorOf(t, out), time.Minute).run(context.Background()); code != waitExitTimeout || len(out.NeedsYou) != 1 {
		t.Fatalf("code %d out %+v, want a timeout listing the standing entry", code, out)
	}
}

// TestWaitReportsTheAbandonedDrain: the engine's entry is a new needs-you
// event under every scope, as a broken agent's is, with its whole reason;
// a cursor that has seen it does not report it again.
func TestWaitReportsTheAbandonedDrain(t *testing.T) {
	entry := engine.NeedsYouItem{Kind: "engine", ID: 12, State: "abandoned_drain", Title: "the engine",
		Reason: "a drain paused the engine at 2026-12-02T09:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"}
	quiet := api.Status{Plans: []engine.StatusPlan{plan(1, "active", task(3, "running"))}}
	raised := quiet
	raised.NeedsYou = []engine.NeedsYouItem{entry}
	want := waitEvent{Event: waitNeedsYou, Kind: "engine", State: "abandoned_drain", Title: "the engine", Reason: entry.Reason}
	for name, sc := range map[string]waitScope{
		"unscoped":    {events: allEvents(t)},
		"plan scoped": {events: allEvents(t), plan: 1},
		"task scoped": {events: allEvents(t), task: 3},
	} {
		t.Run(name, func(t *testing.T) {
			// New while waiting: a quiet status, then the entry.
			r := &fakeWaitReader{polls: []api.Status{quiet, raised}}
			out, code, err := testLoop(r, sc, nil, time.Minute).run(context.Background())
			if err != nil || code != 0 || len(out.Events) != 1 || out.Events[0] != want {
				t.Fatalf("code %d err %v events %+v, want %+v", code, err, out.Events, want)
			}
			// Seen: the cursor holds it and the wait times out.
			r2 := &fakeWaitReader{polls: []api.Status{raised}}
			out2, code, _ := testLoop(r2, sc, cursorOf(t, out), time.Minute).run(context.Background())
			if code != waitExitTimeout || len(out2.NeedsYou) != 1 {
				t.Fatalf("code %d out %+v, want a timeout listing the standing entry", code, out2)
			}
		})
	}
}
