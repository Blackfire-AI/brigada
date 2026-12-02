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
			Title: "t", Reason: "r", Agent: "a/b", Until: "u", Head: "h", Truncated: true, Command: "brigada report --job 3"}},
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
	for _, k := range []string{"event", "plan", "task", "job", "project", "kind", "state", "from", "title", "reason", "agent", "until", "head", "truncated", "command"} {
		if _, ok := got[k]; !ok {
			t.Errorf("event lacks %q: %s", k, b)
		}
	}
	if len(got) != 15 {
		t.Errorf("event has %d fields, want the 15 documented: %v", len(got), got)
	}
	ny := m["needs_you"].([]any)[0].(map[string]any)
	for _, k := range []string{"kind", "id", "state", "title"} {
		if _, ok := ny[k]; !ok {
			t.Errorf("needs_you entry lacks %q", k)
		}
	}
	// Every event name is one the guide lists.
	guide, err := os.ReadFile(docPath("docs/GUIDE.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{waitPlanAwaitingApproval, waitPlanFinished, waitTaskFinished, waitTaskNeedsHelp, waitReport,
		waitNeedsYou, waitRunnerDown, waitCooling, waitEngineDown, waitTimeout} {
		if !strings.Contains(string(guide), "`"+name+"`") {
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
		Reports: []engine.StatusReport{{EventID: 31, JobID: 9, Text: "not news"}}}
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
