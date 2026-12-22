package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// TestStatusGolden runs `brigada status` against a real engine started
// in-process (§13), over a store seeded with plans in every listed
// state: the plans print with their tasks indented beneath them, the
// finished plans trim to the three newest with one count line for the
// rest, the pending plan lists with its tasks, the latest foreman
// report shows beneath the plans with its time and first lines, and
// the needs-you queue names each entry with its reason — one line per
// entry, the sections exactly as the foreman's MCP tool renders them.
// A second run with --all lists every finished plan and counts none.
func TestStatusGolden(t *testing.T) {
	state := testsupport.ShortStateDir(t)

	// Seed the store the engine will open: the golden's rows, written
	// before the engine starts.
	seedMigratedStore(t, lifecycle.PathsOf(state).Store)
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatalf("open the seeded store: %v", err)
	}
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(d).UTC().Format(engine.TimeLayout) }
	err = st.Update(context.Background(), func(tx *sql.Tx) error {
		exec := func(query string, args ...any) sql.Result {
			t.Helper()
			res, err := tx.Exec(query, args...)
			if err != nil {
				t.Fatalf("seed %q: %v", query, err)
			}
			return res
		}
		exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/golden.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`,
			at(0), at(0))
		exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'fix the frobnicator', 'active', ?, ?)`, at(0), at(0))
		exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'stale work', 'done', ?, ?)`, at(-48*time.Hour), at(-25*time.Hour))
		exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'fresh work', 'done', ?, ?)`, at(-2*time.Hour), at(-time.Hour))
		exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'roll out v2', 'pending_approval', ?, ?)`, at(0), at(0))
		exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'ancient work', 'done', ?, ?)`, at(-72*time.Hour), at(-30*time.Hour))
		exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (1, 'roll back v1', 'cancelled', ?, ?)`, at(-3*time.Hour), at(-2*time.Hour))
		exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
			VALUES (1, 'the frobnicator', 'the spec', 'go test ./...', 'implement', 'ready', 'main', '{}', ?, ?)`, at(0), at(0))
		exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, branch, base_ref, caps, created_at, updated_at)
			VALUES (1, 'wire the sprocket', 'the spec', 'go test ./...', 'implement', 'needs_foreman', 'task/2-1', 'main', '{}', ?, ?)`, at(0), at(0))
		exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, branch, base_ref, caps, created_at, updated_at)
			VALUES (3, 'tidy the docs', 'the spec', NULL, 'answer', 'done', 'task/3-1', 'main', '{}', ?, ?)`, at(-2*time.Hour), at(-time.Hour))
		exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, branch, base_ref, caps, created_at, updated_at)
			VALUES (1, 'review the gadget', 'the spec', 'go test ./...', 'implement', 'reviewing', 'task/4-1', 'main', '{}', ?, ?)`, at(0), at(0))
		// One agent, of the author's family, and the task's review job
		// waiting for a reviewer of another family: nobody can take it.
		exec(`INSERT INTO runners (name, created_at) VALUES ('solo', ?)`, at(0))
		exec(`INSERT INTO agents (runner_id, adapter, harness, model, family, account, classes, created_at, updated_at)
			VALUES (1, 'claude', 'claude', 'sonnet', 'claude', 'claude', '["implement","review"]', ?, ?)`, at(0), at(0))
		exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, exclude_family, queued_at, created_at, updated_at)
			VALUES (1, 4, 'review', 'task:4', 'fresh', 'review it', 'queued', 'claude', ?, ?, ?)`, at(0), at(0), at(0))
		// A second reviewing task, whose review was leased and placed on
		// an agent of the author's own family (issue #126): status names
		// the placement. The waiting review above has none to name.
		exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, branch, base_ref, caps, created_at, updated_at)
			VALUES (1, 'review the widget', 'the spec', 'go test ./...', 'implement', 'reviewing', 'task/5-1', 'main', '{}', ?, ?)`, at(0), at(0))
		exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, agent_id, queued_at, created_at, updated_at)
			VALUES (1, 5, 'review', 'task:5', 'fresh', 'review it', 'done', 1, ?, ?, ?)`, at(0), at(0), at(0))
		exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
			VALUES ('job_agent_picked', 1, 5, 2, '{"agent":1,"pick":"sampled","placement":"same_family"}', ?)`, at(0))
		exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
			VALUES ('task_needs_help', 1, 2, NULL, '{"question":"should the sprocket be blue?"}', ?)`, at(0))
		exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
			VALUES ('foreman_report', 1, NULL, NULL, '{"report":"plan 3 done: merge task/3-1\nnothing else needs you"}', ?)`,
			at(-30*time.Minute))
		return nil
	})
	st.Close()
	if err != nil {
		t.Fatalf("seed the store: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// One agent of the author's family: review.family=require keeps the
	// seeded review unservable, as the golden's needs-you line says
	// (issue #126).
	go func() {
		done <- lifecycle.Run(ctx, lifecycle.Config{StateDir: state, Idle: time.Minute,
			Review: engine.ReviewConfig{Family: engine.ReviewFamilyRequire}})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the engine stopped with an error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the engine did not stop")
		}
	})
	socket := lifecycle.PathsOf(state).Socket
	deadline := time.Now().Add(10 * time.Second)
	for !lifecycle.EngineRunning(ctx, socket) {
		if time.Now().After(deadline) {
			t.Fatal("the engine did not answer in time")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// runStatus runs `brigada status` with the given extra flags and
	// returns its whole stdout.
	runStatus := func(extra ...string) string {
		t.Helper()
		args := append([]string{"status", "--state-dir", state, "--no-start"}, extra...)
		var stdout, stderr bytes.Buffer
		if code := run(ctx, args, &stdout, &stderr); code != 0 {
			t.Fatalf("status %v exit = %d, stderr = %q", extra, code, stderr.String())
		}
		return stdout.String()
	}

	// The first two lines name the engine and count the jobs; their
	// values vary (a real pid, a real uptime), their shape does not.
	// The running section follows, empty: no runner holds a job.
	out := runStatus()
	lines := strings.SplitN(out, "plans:\n", 2)
	if len(lines) != 2 {
		t.Fatalf("status printed %q, want a plans section in it", out)
	}
	head := strings.Split(strings.TrimSuffix(lines[0], "\n"), "\n")
	if len(head) != 3 || head[2] != "running: none" {
		t.Fatalf("status head = %q, want the engine line, the jobs line and an empty running section", lines[0])
	}
	if matched, _ := regexp.MatchString(`^engine pid [0-9]+ up [0-9hms]+ \(.+\)$`, head[0]); !matched {
		t.Errorf("the engine line = %q, want `engine pid <pid> up <uptime> (<version>)`", head[0])
	}
	if want := "jobs: queued 1 leased 0 running 0 done 1 failed 0 cancelled 0 stalled 0"; head[1] != want {
		t.Errorf("the jobs line = %q, want %q", head[1], want)
	}

	// The default sections: the active plan with its tasks, the pending
	// plan with its tasks, the three newest finished plans — done or
	// cancelled — and one count line for the ancient one, then the
	// report and the queue.
	want := fmt.Sprintf(`plans:
#1 active fix the frobnicator
  task #1 ready the frobnicator
  task #2 needs_foreman wire the sprocket [task/2-1]
  task #4 reviewing review the gadget [task/4-1]
  task #5 reviewing review the widget [task/5-1]  review: same_family
#2 done stale work
#3 done fresh work
  task #3 done tidy the docs [task/3-1]
#4 pending_approval roll out v2
#6 cancelled roll back v1
1 older finished plans hidden; pass all=true
foreman report:
%s project #1: plan 3 done: merge task/3-1
  nothing else needs you
needs you:
task #2 needs_foreman: should the sprocket be blue?
task #4 reviewing: no reviewer: needs a reviewer of another family than the author (claude); offer an agent of another family to the runner (--agent harness=…) or review by hand, review.family=require
plan #4 pending_approval, version 1
foreman instructions (project #1): base none, not configured
plan_review instructions (project #1): base none, not configured
worker instructions (project #1): base none, not configured
reviewer instructions (project #1): base none, not configured
`, at(-30*time.Minute))
	if got := "plans:\n" + lines[1]; got != want {
		t.Errorf("status sections =\n%s\nwant the golden:\n%s", got, want)
	}

	// The --all view: every finished plan, the ancient one included, and
	// no count line.
	allLines := strings.SplitN(runStatus("--all"), "plans:\n", 2)
	if len(allLines) != 2 {
		t.Fatal("status --all printed no plans section")
	}
	// --plan: one plan's compact summary, none of the global sections.
	planOut := runStatus("--plan", "1")
	for _, want := range []string{"plan #1 active fix the frobnicator", "needs_foreman 1", "ready 1", "reviewing 2",
		"blockers:", "task #2 needs_foreman: should the sprocket be blue?", "land head: none", "spend: 0 tokens, $0.00"} {
		if !strings.Contains(planOut, want) {
			t.Errorf("status --plan 1 lacks %q:\n%s", want, planOut)
		}
	}
	for _, unwanted := range []string{"engine pid", "jobs:", "stale work", "roll out v2", "foreman report:", "skill "} {
		if strings.Contains(planOut, unwanted) {
			t.Errorf("status --plan 1 prints the global %q:\n%s", unwanted, planOut)
		}
	}
	// --json: the API's JSON, plan-scoped with --plan.
	var scoped struct {
		Plans     []struct{ ID int64 } `json:"plans"`
		PlanScope *struct {
			PlanID int64 `json:"plan_id"`
		} `json:"plan_scope"`
	}
	if err := json.Unmarshal([]byte(runStatus("--plan", "1", "--json")), &scoped); err != nil {
		t.Fatalf("status --plan 1 --json is not JSON: %v", err)
	}
	if len(scoped.Plans) != 1 || scoped.Plans[0].ID != 1 || scoped.PlanScope == nil || scoped.PlanScope.PlanID != 1 {
		t.Errorf("status --plan 1 --json = %+v", scoped)
	}
	var global struct {
		Plans []struct{ ID int64 } `json:"plans"`
	}
	if err := json.Unmarshal([]byte(runStatus("--json")), &global); err != nil || len(global.Plans) < 2 {
		t.Errorf("status --json = %+v, %v; want the global plans", global, err)
	}
	// history --plan: the plan's timeline alone.
	var histOut, histErr bytes.Buffer
	if code := run(ctx, []string{"history", "--plan", "1", "--raw", "--state-dir", state, "--no-start"}, &histOut, &histErr); code != 0 {
		t.Fatalf("history --plan 1 exit = %d, stderr = %q", code, histErr.String())
	}
	if !strings.Contains(histOut.String(), "task_needs_help") || strings.Contains(histOut.String(), "foreman_report") {
		t.Errorf("history --plan 1 --raw = %q, want the plan's task events and not the report", histOut.String())
	}
	// An unknown plan fails.
	if code := run(ctx, []string{"status", "--plan", "99", "--state-dir", state, "--no-start"}, &histOut, &histErr); code == 0 {
		t.Error("status --plan 99 succeeded")
	}
	wantAll := fmt.Sprintf(`plans:
#1 active fix the frobnicator
  task #1 ready the frobnicator
  task #2 needs_foreman wire the sprocket [task/2-1]
  task #4 reviewing review the gadget [task/4-1]
  task #5 reviewing review the widget [task/5-1]  review: same_family
#2 done stale work
#3 done fresh work
  task #3 done tidy the docs [task/3-1]
#4 pending_approval roll out v2
#5 done ancient work
#6 cancelled roll back v1
foreman report:
%s project #1: plan 3 done: merge task/3-1
  nothing else needs you
needs you:
task #2 needs_foreman: should the sprocket be blue?
task #4 reviewing: no reviewer: needs a reviewer of another family than the author (claude); offer an agent of another family to the runner (--agent harness=…) or review by hand, review.family=require
plan #4 pending_approval, version 1
foreman instructions (project #1): base none, not configured
plan_review instructions (project #1): base none, not configured
worker instructions (project #1): base none, not configured
reviewer instructions (project #1): base none, not configured
`, at(-30*time.Minute))
	if got := "plans:\n" + allLines[1]; got != wantAll {
		t.Errorf("status --all sections =\n%s\nwant the golden:\n%s", got, wantAll)
	}
}

// TestStatusPlanFlagUsageErrors: --plan and --json refuse what cannot
// combine or parse, before any engine is reached.
func TestStatusPlanFlagUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"status", "--plan", "x"},
		{"status", "--plan", "-1"},
		{"status", "--plan", "1", "--all"},
		{"status", "--plan", "1", "--line"},
		{"status", "--json", "--line"},
		{"history", "--plan", "x"},
		{"history", "--plan", "-1"},
		{"status", "--plam", "1"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), append(args, "--no-start"), &stdout, &stderr); code != 2 {
			t.Errorf("%v exit = %d, want 2 (stderr %q)", args, code, stderr.String())
		}
	}
}

// TestStatusPlanOmitsVersions pins that `brigada status --plan` prints no
// engine line, version parenthetical or runner build line and its --json
// answer omits engine_version and runner_versions, while unscoped status
// still reports both. Runs against an in-process API handler; no engine
// process is started.
func TestStatusPlanOmitsVersions(t *testing.T) {
	const runnerBuild = "9.9.9-runner"
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(engine.TimeLayout)
	var planID int64
	if err := st.Update(context.Background(), func(tx *sql.Tx) error {
		pres, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/planver.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, now, now)
		if err != nil {
			return err
		}
		projectID, err := pres.LastInsertId()
		if err != nil {
			return err
		}
		plres, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'fix the frobnicator', 'active', ?, ?)`, projectID, now, now)
		if err != nil {
			return err
		}
		planID, err = plres.LastInsertId()
		return err
	}); err != nil {
		t.Fatal(err)
	}

	eng := engine.New(st, engine.Config{})
	runnerID, err := eng.Register(context.Background(), "version-runner", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.SetRunnerVersion(runnerID, runnerBuild)
	srv, err := api.New(context.Background(), st, eng, nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	oldConnect := connectClient
	vc := versionClient(srv.Handler(), nil)
	connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		return vc(rt, role, stderr)
	}
	t.Cleanup(func() { connectClient = oldConnect })

	runStatus := func(extra ...string) string {
		t.Helper()
		args := append([]string{"status", "--state-dir", state, "--no-start"}, extra...)
		var out, errs bytes.Buffer
		if code := run(context.Background(), args, &out, &errs); code != 0 {
			t.Fatalf("status %v exit = %d, stderr = %q", extra, code, errs.String())
		}
		return out.String()
	}
	planArg := fmt.Sprintf("%d", planID)

	plain := runStatus("--plan", planArg)
	if !strings.Contains(plain, "active fix the frobnicator") {
		t.Errorf("status --plan lacks the plan summary:\n%s", plain)
	}
	for _, unwanted := range []string{"engine pid", "jobs:", "version not reported", version.String(), runnerBuild, "version-runner", "another build", "report its version"} {
		if strings.Contains(plain, unwanted) {
			t.Errorf("status --plan output contains %q:\n%s", unwanted, plain)
		}
	}

	var scoped map[string]any
	if err := json.Unmarshal([]byte(runStatus("--plan", planArg, "--json")), &scoped); err != nil {
		t.Fatalf("status --plan --json: %v", err)
	}
	if _, ok := scoped["plan_scope"]; !ok {
		t.Errorf("status --plan --json lacks plan_scope: %v", scoped)
	}
	for _, key := range []string{"engine_version", "runner_versions"} {
		if _, ok := scoped[key]; ok {
			t.Errorf("status --plan --json carries %s: %v", key, scoped)
		}
	}

	globalText := runStatus()
	if !strings.Contains(globalText, "("+version.String()+")") || !strings.Contains(globalText, runnerBuild) {
		t.Errorf("unscoped status text omits versions:\n%s", globalText)
	}
	var global map[string]any
	if err := json.Unmarshal([]byte(runStatus("--json")), &global); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	if global["engine_version"] != version.String() {
		t.Errorf("unscoped --json engine_version = %v, want %q", global["engine_version"], version.String())
	}
	if list, ok := global["runner_versions"].([]any); !ok || len(list) == 0 {
		t.Errorf("unscoped --json runner_versions = %v, want one runner", global["runner_versions"])
	}
}

// TestStatusPlanShape pins the remaining shape on `brigada status --plan`
// (§6.2 "Plan shape"): the text prints the label line and the `shape:`
// line right after `spend:`, --json carries the same shape as
// plan_scope.shape — the six counts alone, an unknown estimate absent —
// and unscoped status prints no shape line. Runs against an in-process
// API handler; no engine process is started.
func TestStatusPlanShape(t *testing.T) {
	state := testsupport.ShortStateDir(t)
	paths := lifecycle.PathsOf(state)
	st := openFreshStore(t, paths.Store)
	t.Cleanup(func() { st.Close() })
	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(engine.TimeLayout)
	var planID int64
	if err := st.Update(context.Background(), func(tx *sql.Tx) error {
		pres, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES ('https://example.invalid/planshape.git', 'main', '{}', 'claude', 'sonnet', ?, ?)`, now, now)
		if err != nil {
			return err
		}
		projectID, err := pres.LastInsertId()
		if err != nil {
			return err
		}
		plres, err := tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'fix the frobnicator', 'active', ?, ?)`, projectID, now, now)
		if err != nil {
			return err
		}
		planID, err = plres.LastInsertId()
		if err != nil {
			return err
		}
		// A done, a cancelled and a retired task are out of the remaining
		// scope; a pending and a ready one are it.
		for _, task := range []struct{ state, class string }{
			{"done", "answer"}, {"cancelled", "implement"}, {"retired", "implement"}, {"pending", "implement"}, {"ready", "implement"},
		} {
			if _, err := tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
				VALUES (?, 'a task', 'the spec', 'go test ./...', ?, ?, 'main', '{}', ?, ?)`, planID, task.class, task.state, now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := api.New(context.Background(), st, engine.New(st, engine.Config{}), nil, paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	oldConnect := connectClient
	vc := versionClient(srv.Handler(), nil)
	connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		return vc(rt, role, stderr)
	}
	t.Cleanup(func() { connectClient = oldConnect })

	runStatus := func(extra ...string) string {
		t.Helper()
		args := append([]string{"status", "--state-dir", state, "--no-start"}, extra...)
		var out, errs bytes.Buffer
		if code := run(context.Background(), args, &out, &errs); code != 0 {
			t.Fatalf("status %v exit = %d, stderr = %q", extra, code, errs.String())
		}
		return out.String()
	}
	planArg := fmt.Sprintf("%d", planID)

	plain := runStatus("--plan", planArg)
	block := "spend: 0 tokens, $0.00\nremaining shape (tasks not done, cancelled or retired):\n" +
		"shape: tasks 2; critical_path 1; expected_work 8; expected_fix 16; expected_review 16; verification_runs 0; " +
		"est_tokens insufficient_history; est_usd insufficient_history; est_wall_seconds insufficient_history"
	if !strings.Contains(plain, block) {
		t.Errorf("status --plan lacks the remaining shape after the spend:\n%s", plain)
	}

	var scoped struct {
		PlanScope *struct {
			Shape json.RawMessage `json:"shape"`
		} `json:"plan_scope"`
	}
	if err := json.Unmarshal([]byte(runStatus("--plan", planArg, "--json")), &scoped); err != nil {
		t.Fatalf("status --plan --json: %v", err)
	}
	shape := json.RawMessage("nil")
	if scoped.PlanScope != nil {
		var oneLine bytes.Buffer
		if err := json.Compact(&oneLine, scoped.PlanScope.Shape); err != nil {
			t.Fatalf("compact plan_scope.shape: %v", err)
		}
		shape = oneLine.Bytes()
	}
	if want := `{"tasks":2,"critical_path":1,"expected_work":8,"expected_fix":16,"expected_review":16,"verification_runs":0}`; string(shape) != want {
		t.Errorf("status --plan --json plan_scope.shape = %s, want %s", scoped.PlanScope.Shape, want)
	}

	if globalText := runStatus(); strings.Contains(globalText, "shape:") || strings.Contains(globalText, "remaining shape") {
		t.Errorf("unscoped status prints a shape:\n%s", globalText)
	}
}

// TestStatusBoundsVeryLongReportPreview covers `brigada status` in text
// and --json against an in-process API (no engine process): a 200-line
// report renders as the bounded five-line block ending with the exact
// history pointer, once, and --json carries the same preview in report.text.
func TestStatusBoundsVeryLongReportPreview(t *testing.T) {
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
	oldConnect := connectClient
	vc := versionClient(srv.Handler(), nil)
	connectClient = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		return vc(rt, role, stderr)
	}
	t.Cleanup(func() { connectClient = oldConnect })

	now := time.Now().UTC().Format(engine.TimeLayout)
	lines := make([]string, 200)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	report := strings.Join(lines, "\n")
	payload, _ := json.Marshal(map[string]string{"report": report})
	if err := st.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES (1, 'example.invalid/org/app', 'main', '{}', 'claude', 'sonnet', ?, ?)`, now, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs (id, project_id, kind, key, mode, prompt, status, created_at, updated_at)
			VALUES (41, 1, 'foreman', 'report:41', 'fresh', '', 'done', ?, ?)`, now, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO events (kind, project_id, job_id, payload, created_at)
			VALUES ('foreman_report', 1, 41, ?, ?)`, string(payload), now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	runStatus := func(extra ...string) string {
		t.Helper()
		args := append([]string{"status", "--state-dir", state, "--no-start"}, extra...)
		var out, errs bytes.Buffer
		if code := run(ctx, args, &out, &errs); code != 0 {
			t.Fatalf("status %v exit = %d, stderr = %q", extra, code, errs.String())
		}
		return out.String()
	}

	text := runStatus()
	block := "foreman report:\n" + now + " project #1: line 1\n  line 2\n  line 3\n  line 4\n  line 5… (full: brigada history --job 41)\n"
	if !strings.Contains(text, block) {
		t.Errorf("status text lacks the bounded report block:\n%s", text)
	}
	if n := strings.Count(text, "(full: brigada history --job 41)"); n != 1 {
		t.Errorf("status text shows the pointer %d times, want once:\n%s", n, text)
	}
	if strings.Contains(text, "  line 6\n") {
		t.Errorf("status text shows a line past the preview:\n%s", text)
	}

	var sj api.Status
	if err := json.Unmarshal([]byte(runStatus("--json")), &sj); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	wantPreview := "line 1\nline 2\nline 3\nline 4\nline 5… (full: brigada history --job 41)"
	if sj.Report == nil || sj.Report.JobID != 41 || sj.Report.Text != wantPreview {
		t.Errorf("status --json report = %+v, want the five-line preview with the pointer", sj.Report)
	}
}
