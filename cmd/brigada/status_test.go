package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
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
	if matched, _ := regexp.MatchString(`^engine pid [0-9]+ up [0-9hms]+$`, head[0]); !matched {
		t.Errorf("the engine line = %q, want `engine pid <pid> up <uptime>`", head[0])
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
plan #4 pending_approval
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
plan #4 pending_approval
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
