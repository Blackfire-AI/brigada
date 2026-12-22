package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The operator-loop process test: one real engine, one real runner and the
// foreman serve a task end to end with no company roles and no messaging
// transport configured, driven by the operator's own commands — ask, wait,
// status and attach.
//
// Like the startup process tests (internal/lifecycle/startupcopy_test.go),
// it starts detached processes, so it runs only in the established
// isolated container (golang:1.27.5 image, --network none, fresh state,
// host module cache mounted read-only, own PID namespace, no host HOME or
// ~/.local/state mount):
//
//	docker run --rm --network none --user "$(id -u):$(id -g)" \
//	  -e BRIGADA_TEST_OPERATOR_PROCESS=1 \
//	  -e HOME=/tmp/op-home -e GOCACHE=/tmp/op-gocache \
//	  -e GOMODCACHE=/go/pkg/mod -e GOFLAGS=-buildvcs=false \
//	  -v "$(go env GOMODCACHE):/go/pkg/mod:ro" \
//	  -v "$PWD:/src:ro" -w /src golang:1.27.5 \
//	  go test -count=1 -v -timeout 5m ./cmd/brigada -run '^TestOperatorLoopWithoutRolesOrMessaging$'
//
// Inside, jobguardprocess_test.go's guardWorld isolates HOME,
// XDG_STATE_HOME and PATH, marks every process with guardRunVar, and kills
// whatever the test left behind. A scripted claude on PATH stands in for
// the models of the foreman, the worker and the reviewer, so the real
// claude adapter drives both the headless turns and the attached chat.

// operatorProcessGate arms TestOperatorLoopWithoutRolesOrMessaging.
const operatorProcessGate = "BRIGADA_TEST_OPERATOR_PROCESS"

// fakeOperatorClaudeArg selects the scripted claude helper in
// runAsHelperProcess.
const fakeOperatorClaudeArg = "fake-operator-claude"

const (
	operatorQuestion = "Which greeting should the worker write to greeting.txt?"
	operatorGreeting = "hello from the operator loop"
	operatorCheck    = `test "$(cat greeting.txt)" = "hello from the operator loop"`
	operatorAsk      = "Write a greeting file for the operator-loop test. Ask me which greeting first before planning."
)

// operatorMode is what one invocation of the scripted claude is.
type operatorMode int

const (
	operatorProbe operatorMode = iota
	operatorWorker
	operatorForeman
	operatorAttach
)

// classifyOperatorCLI tells a probe, a task job (worker or reviewer), a
// headless foreman turn and an attached chat apart from the CLI's flags:
// only the foreman turn and the chat carry --mcp-config, and only the
// headless runs carry -p.
func classifyOperatorCLI(args []string) operatorMode {
	bridge := slices.Contains(args, "--mcp-config")
	headless := slices.Contains(args, "-p")
	switch {
	case bridge && !headless:
		return operatorAttach
	case bridge:
		return operatorForeman
	case slices.Contains(args, "--version") && !headless:
		return operatorProbe
	default:
		return operatorWorker
	}
}

// TestClassifyOperatorCLI pins the scripted CLI's argument shapes against
// the real claude adapter's headless and attach commands.
func TestClassifyOperatorCLI(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want operatorMode
	}{
		{[]string{"--version"}, operatorProbe},
		{[]string{"-p", "--output-format", "stream-json", "--permission-mode", "bypassPermissions"}, operatorWorker},
		{[]string{"-p", "--mcp-config", "/tmp/mcp.json", "--resume", "sess-1"}, operatorForeman},
		{[]string{"the opening prompt", "--resume", "sess-1", "--fork-session", "--session-id", "sess-2", "--mcp-config", "/tmp/mcp.json"}, operatorAttach},
		{[]string{"--mcp-config", "/tmp/mcp.json", "--session-id", "sess-1"}, operatorAttach},
	} {
		if got := classifyOperatorCLI(tc.args); got != tc.want {
			t.Errorf("classifyOperatorCLI(%q) = %d, want %d", tc.args, got, tc.want)
		}
	}
}

// operatorSession is what one scripted session saw and answered.
type operatorSession struct {
	Mode    operatorMode `json:"mode"`
	Resume  string       `json:"resume"`
	Session string       `json:"session"`
	Prompt  string       `json:"prompt"`
	Status  mcpAnswer    `json:"status"`
	Write   mcpAnswer    `json:"write"`
}

// operatorFlag reads a --name value out of the CLI's arguments.
func operatorFlag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// writeOperatorRecord writes v to <dir>/<name>.json atomically, so a
// polling reader never sees half a record.
func writeOperatorRecord(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name+".json"))
}

// waitOperatorMarker polls for a release marker the test writes once the
// operator command under test is watching. The deadline only trips on a
// real hang, and a test that died without its cleanup still releases the
// helper once its parent exits.
func waitOperatorMarker(path string) error {
	ppid := os.Getppid()
	deadline := time.Now().Add(90 * time.Second)
	for !fileExists(path) {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", path)
		}
		if !processAlive(ppid) {
			return fmt.Errorf("the parent of the scripted claude exited before %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// emitClaudeResult prints the stream-json lines the claude adapter reads
// from a headless run: the session id, then the final result message.
func emitClaudeResult(sessionID, result string) {
	initLine, _ := json.Marshal(map[string]any{"type": "system", "subtype": "init", "session_id": sessionID})
	resLine, _ := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "result": result, "session_id": sessionID,
	})
	fmt.Println(string(initLine))
	fmt.Println(string(resLine))
}

// fakeOperatorClaude stands in for the claude CLI on the guardWorld's
// PATH. args are the record directory, the brigada binary, the state
// directory, the config file, then the CLI's own arguments.
func fakeOperatorClaude(args []string) error {
	record, cli := args[0], args[4:]
	mode := classifyOperatorCLI(cli)
	if mode == operatorProbe {
		fmt.Println("2.0.0-fake")
		return nil
	}
	resume, session := operatorFlag(cli, "--resume"), operatorFlag(cli, "--session-id")
	if session == "" {
		session = resume
	}
	if session == "" {
		session = "foreman-sess-1"
	}

	if mode == operatorWorker {
		prompt, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		if strings.Contains(string(prompt), "End your final message with exactly one JSON verdict block") {
			if err := writeOperatorRecord(record, "review-"+strconv.Itoa(os.Getpid()), operatorSession{Mode: mode, Prompt: string(prompt)}); err != nil {
				return err
			}
			emitClaudeResult("review-sess-"+strconv.Itoa(os.Getpid()), "```json\n"+`{"verdict":"approve","findings":"The change matches the plan: one greeting task with a concrete check, and the diff writes only the requested greeting file with the chosen text."}`+"\n```")
			return nil
		}
		if err := writeOperatorRecord(record, "worker", operatorSession{Mode: mode, Prompt: string(prompt)}); err != nil {
			return err
		}
		// Hold the work job open until the test's `brigada wait` is
		// watching, so the wait observes the transition to done rather
		// than a finished task that was already there.
		if err := waitOperatorMarker(filepath.Join(record, "release-worker")); err != nil {
			return err
		}
		if err := os.WriteFile("greeting.txt", []byte(operatorGreeting+"\n"), 0o644); err != nil {
			return err
		}
		for _, gitArgs := range [][]string{
			{"add", "greeting.txt"},
			{"-c", "user.name=brigada fake", "-c", "user.email=fake@brigada.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "add greeting.txt"},
		} {
			if out, err := exec.Command("git", gitArgs...).CombinedOutput(); err != nil {
				return fmt.Errorf("git %v: %v: %s", gitArgs, err, out)
			}
		}
		out, err := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD").Output()
		if err != nil {
			return err
		}
		result, _ := json.Marshal(map[string]string{
			"status": "done", "summary": "Wrote greeting.txt with the operator's greeting.",
			"branch":         strings.TrimSpace(string(out)),
			"commit_message": "feat: write the operator greeting\n\nAdd greeting.txt with the greeting the user chose.",
		})
		emitClaudeResult("worker-sess-"+strconv.Itoa(os.Getpid()), "```json\n"+string(result)+"\n```")
		return nil
	}

	mcpConfig := operatorFlag(cli, "--mcp-config")
	prompt, err := io.ReadAll(os.Stdin)
	if mode == operatorAttach && len(cli) > 0 && !strings.HasPrefix(cli[0], "-") {
		prompt, err = []byte(cli[0]), nil
	}
	if err != nil {
		return err
	}
	cur := operatorSession{Mode: mode, Resume: resume, Session: session, Prompt: string(prompt)}

	if mode == operatorAttach {
		// A request with the hold's token is the bridge proof the client
		// reads before writing the chat's minted session id back (§4.2).
		answers, err := callGuardBridge(mcpConfig, mcpCall(1, "status", map[string]any{}))
		if err != nil {
			return err
		}
		cur.Status = answers[0]
		if err := writeOperatorRecord(record, "attach", cur); err != nil {
			return err
		}
		fmt.Println("Attached to the foreman; the greeting plan is done.")
		return nil
	}

	// A headless foreman turn: ask the user once, plan once when the
	// answer arrives, and report the live status on every later wake.
	if !fileExists(filepath.Join(record, "asked-user")) {
		if err := os.WriteFile(filepath.Join(record, "asked-user"), nil, 0o600); err != nil {
			return err
		}
		if err := waitOperatorMarker(filepath.Join(record, "release-ask-user")); err != nil {
			return err
		}
		answers, err := callGuardBridge(mcpConfig, mcpCall(1, "ask_user", map[string]any{"text": operatorQuestion}))
		if err != nil {
			return err
		}
		cur.Write = answers[0]
		if err := writeOperatorRecord(record, "turn-ask", cur); err != nil {
			return err
		}
		emitClaudeResult(session, "Question for you: "+operatorQuestion+" Answer with brigada ask.")
		return nil
	}
	if !fileExists(filepath.Join(record, "plan-created")) {
		if err := os.WriteFile(filepath.Join(record, "plan-created"), nil, 0o600); err != nil {
			return err
		}
		answers, err := callGuardBridge(mcpConfig, mcpCall(1, "plan_create", map[string]any{
			"title": "Write the operator greeting",
			"tasks": []map[string]any{{
				"title": "Write greeting.txt",
				"name":  "greeting",
				"tier":  "light",
				"spec":  "Write the line '" + operatorGreeting + "' to greeting.txt and commit it on the task branch.",
				"check": operatorCheck,
			}},
		}))
		if err != nil {
			return err
		}
		cur.Write = answers[0]
		if err := writeOperatorRecord(record, "turn-plan", cur); err != nil {
			return err
		}
		emitClaudeResult(session, "Plan 1 is created and under review; the worker will write the greeting next.")
		return nil
	}
	answers, err := callGuardBridge(mcpConfig, mcpCall(1, "status", map[string]any{}))
	if err != nil {
		return err
	}
	cur.Status = answers[0]
	if err := writeOperatorRecord(record, "turn-status-"+strconv.Itoa(os.Getpid()), cur); err != nil {
		return err
	}
	emitClaudeResult(session, "The operator greeting plan is done: greeting.txt landed on main.")
	return nil
}

// waitOperator polls cond until it holds, dumping the engine and runner
// logs when the deadline trips so a failure explains itself.
func waitOperator(t *testing.T, state, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			for _, name := range []string{"engine.log", "runner.log"} {
				if data, err := os.ReadFile(filepath.Join(state, name)); err == nil {
					t.Logf("%s:\n%s", name, data)
				}
			}
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// readOperatorSession polls for one record written by the scripted CLI.
func readOperatorSession(t *testing.T, state, record, name string) operatorSession {
	t.Helper()
	var got operatorSession
	waitOperator(t, state, "the scripted claude's "+name+" record", func() bool {
		data, err := os.ReadFile(filepath.Join(record, name+".json"))
		if err != nil {
			return false
		}
		return json.Unmarshal(data, &got) == nil
	})
	return got
}

// operatorWaitResult is one real `brigada wait` process's outcome.
type operatorWaitResult struct {
	out waitOutput
	err error
}

// startOperatorWait runs `brigada wait` as a real process in the
// repository and delivers its single JSON line when it exits.
func startOperatorWait(w *guardWorld, r guardRun, args ...string) <-chan operatorWaitResult {
	ch := make(chan operatorWaitResult, 1)
	go func() {
		full := append([]string{"wait", "--config", w.config, "--interval", "1s", "--timeout", "3m"}, args...)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, w.bin, full...)
		cmd.Dir, cmd.Env = w.repo, w.env(r)
		cmd.WaitDelay = 10 * time.Second
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		runErr := cmd.Run()
		var res operatorWaitResult
		if runErr != nil {
			code := -1
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
			res.err = fmt.Errorf("brigada %q = %d: %v\n%s\n%s", full, code, runErr, out.String(), errb.String())
		} else if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &res.out); err != nil {
			res.err = fmt.Errorf("decode wait output %q: %w", out.String(), err)
		}
		ch <- res
	}()
	return ch
}

// receiveOperatorWait waits for one background wait under a deadline
// generous enough for a loaded host.
func receiveOperatorWait(t *testing.T, ch <-chan operatorWaitResult, what string) waitOutput {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s: %v", what, res.err)
		}
		return res.out
	case <-time.After(4 * time.Minute):
		t.Fatalf("%s did not wake", what)
	}
	return waitOutput{}
}

// TestOperatorLoopWithoutRolesOrMessaging serves one task end to end with
// engine, runner and foreman running as real processes and no company
// roles or messaging configured, exercising the operator's contact loop:
// ask (the request and the answer to the foreman's ask_user), wait (waking
// on the question's report and on the work), status (the live state) and
// attach (joining the same foreman session).
func TestOperatorLoopWithoutRolesOrMessaging(t *testing.T) {
	if os.Getenv(operatorProcessGate) == "" {
		t.Skip(operatorProcessGate + " is unset; the real-process operator loop runs only in the isolated container")
	}
	if os.Getenv(testsupport.IsolatedHomeVar) == "" {
		t.Fatal("TestMain must isolate the home through testsupport.IsolateHome")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	w := newGuardWorld(t)
	record, opXDG := filepath.Join(w.root, "record"), filepath.Join(w.root, "operator-xdg")
	state := filepath.Join(opXDG, "brigada")
	if err := os.MkdirAll(record, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec " + shellQuote(self) + " " + fakeOperatorClaudeArg + " " +
		shellQuote(record) + " " + shellQuote(w.bin) + " " + shellQuote(state) + " " + shellQuote(w.config) + " \"$@\"\n"
	if err := testsupport.WriteExecutable(filepath.Join(w.path, "claude"), []byte(script)); err != nil {
		t.Fatal(err)
	}
	// guardWorld's PATH carries git and sh alone; the task's check reads
	// greeting.txt with cat. The bare remote's HEAD names main, the branch
	// the landing clones and merges into.
	if cat, err := exec.LookPath("cat"); err != nil {
		t.Fatal(err)
	} else if err := os.Symlink(cat, filepath.Join(w.path, "cat")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "--git-dir", w.remote, "symbolic-ref", "HEAD", "refs/heads/main").CombinedOutput(); err != nil {
		t.Fatalf("point the bare remote at main: %v: %s", err, out)
	}
	// Two agents on one fake CLI: sonnet (standard) serves the foreman and
	// reviews the work; haiku (light) reviews the plan and writes the code.
	saveAgentLines(t, state,
		"harness=claude,model=sonnet,classes=implement+review",
		"harness=claude,model=haiku,classes=implement+answer+review")
	user := guardRun{xdg: opXDG}
	started := guardRun{mark: w.marked, xdg: opXDG}

	// The machine config carries no messaging and no role settings, and
	// the default (canary) state directory holds no running engine.
	cfg, err := lifecycle.LoadConfigFile(w.config)
	if err != nil || cfg.NotifyWebhook != "" || len(cfg.Warnings) != 0 {
		t.Fatalf("the scenario config = %+v, %v; want a clean config with no webhook or warnings", cfg, err)
	}

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		if code, out, errs := w.run(t, user, "status", "--config", w.config, "--json"); code == 0 {
			t.Logf("status --json:\n%s", out)
		} else {
			t.Logf("status --json failed: %d %s", code, errs)
		}
		for _, name := range []string{"engine.log", "runner.log"} {
			if data, err := os.ReadFile(filepath.Join(state, name)); err == nil {
				t.Logf("%s:\n%s", name, data)
			}
		}
		if db, err := sql.Open("sqlite", "file:"+lifecycle.PathsOf(state).Store+"?mode=ro"); err == nil {
			defer db.Close()
			for _, q := range []string{
				"SELECT id, state, review_verdict FROM plans",
				"SELECT id, state, branch, class FROM tasks",
				"SELECT id, kind, key, status, agent_id, attempts, error_kind, COALESCE(last_event, '') FROM jobs ORDER BY id",
				"SELECT id, kind, COALESCE(task_id, 0), COALESCE(job_id, 0), substr(payload, 1, 240) FROM events ORDER BY id",
			} {
				if rows, err := db.Query(q); err == nil {
					cols, _ := rows.Columns()
					for rows.Next() {
						vals := make([]any, len(cols))
						args := make([]any, len(cols))
						for i := range vals {
							args[i] = &vals[i]
						}
						_ = rows.Scan(args...)
						t.Logf("%s -> %v", q, vals)
					}
					rows.Close()
				}
			}
		}
	})

	w.mustRun(t, started, "start", "--config", w.config)
	waitOperator(t, state, "the engine to answer and the runner to register", func() bool {
		_, running, _ := runnerstate.Running(filepath.Join(state, "runner"))
		return running && lifecycle.EngineRunning(context.Background(), lifecycle.PathsOf(state).Socket)
	})

	// Choose the project's foreman through the real CLI (§4.1): a project
	// with a foreman alone, no roles and no messaging.
	out := w.mustRun(t, user, "project", "foreman", "--config", w.config, "--harness", "claude", "--model", "sonnet")
	if !strings.Contains(out, "foreman set: harness=claude model=sonnet") {
		t.Fatalf("project foreman printed %q", out)
	}
	// The project's default check matches the task's check, so the plan
	// gate (§6.3) lets the plan run without an approval hold.
	w.mustRun(t, user, "project", "set", "--config", w.config, "default_check="+operatorCheck)

	// 1. brigada ask: the request reaches the foreman's inbox and wakes a
	// headless turn. The scripted turn holds before ask_user so the wait
	// below starts while the turn is still live; the explicit empty cursor
	// makes the wait independent of which poll lands first.
	out = w.mustRun(t, user, "ask", "--config", w.config, operatorAsk)
	if !strings.Contains(out, "sent to the foreman of project 1: it is waking up to act on it") {
		t.Fatalf("brigada ask printed %q", out)
	}
	waitOperator(t, state, "the first foreman turn to reach ask_user", func() bool {
		return fileExists(filepath.Join(record, "asked-user"))
	})
	if hist := w.mustRun(t, user, "history", "--config", w.config, "--raw"); !strings.Contains(hist, "user_message") || !strings.Contains(hist, "Ask me which greeting first") {
		t.Errorf("history --raw lacks the user message reaching the foreman:\n%s", hist)
	}

	// 2. brigada wait: the foreman's ask_user question reaches the user
	// surface as the turn's report, waking the waiting operator.
	firstCh := startOperatorWait(w, user, "--for", "report", "--cursor", encodeCursor(waitState{Runner: "up"}))
	if err := os.WriteFile(filepath.Join(record, "release-ask-user"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	firstWait := receiveOperatorWait(t, firstCh, "the first wait for the question report")
	if firstWait.Event != waitReport || len(firstWait.Events) == 0 ||
		!strings.Contains(firstWait.Events[0].Head, operatorQuestion) || firstWait.Cursor == "" {
		t.Fatalf("the first wait = %+v, want the foreman's question report", firstWait)
	}
	askTurn := readOperatorSession(t, state, record, "turn-ask")
	if !askTurn.Write.served() || !strings.Contains(askTurn.Write.text(), "question 1 recorded") {
		t.Errorf("the foreman's ask_user call = %+v, want question 1 recorded", askTurn.Write)
	}
	if status := w.mustRun(t, user, "status", "--config", w.config); !strings.Contains(status, "foreman report:") ||
		!strings.Contains(status, operatorQuestion) || !strings.Contains(status, "jobs:") {
		t.Errorf("status after ask_user did not render the question report:\n%s", status)
	}
	if report := w.mustRun(t, user, "report", "--config", w.config); !strings.Contains(report, operatorQuestion) {
		t.Errorf("brigada report did not print the question: %s", report)
	}

	// 3. Answer the foreman's ask_user through brigada ask — the retained
	// operator contact path. The next turn reads the answer in its
	// <user-message> section and calls plan_create.
	out = w.mustRun(t, user, "ask", "--config", w.config, "Use the greeting '"+operatorGreeting+"' in greeting.txt.")
	if !strings.Contains(out, "foreman of project 1") {
		t.Fatalf("the answering ask printed %q", out)
	}
	planTurn := readOperatorSession(t, state, record, "turn-plan")
	if !strings.Contains(planTurn.Prompt, "<user-message>") || !strings.Contains(planTurn.Prompt, operatorGreeting) {
		t.Errorf("the planning turn's prompt lacks the user's answer in <user-message>:\n%s", planTurn.Prompt)
	}
	if !planTurn.Write.served() || !strings.Contains(planTurn.Write.text(), "plan 1") {
		t.Fatalf("the foreman's plan_create call = %+v, want plan 1 created", planTurn.Write)
	}

	// 4. brigada wait --plan 1: from the first wait's cursor, watch the
	// plan review, the leased work job (held open until the wait is up),
	// the task review and the landing through to the plan's close.
	waitOperator(t, state, "the plan review to approve and the work job to lease", func() bool {
		return fileExists(filepath.Join(record, "worker.json"))
	})
	workCh := startOperatorWait(w, user, "--plan", "1", "--cursor", firstWait.Cursor)
	if err := os.WriteFile(filepath.Join(record, "release-worker"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second := receiveOperatorWait(t, workCh, "the wait for the work")
	seen := second.Events
	if !slices.ContainsFunc(seen, func(e waitEvent) bool { return e.Event == waitPlanFinished }) {
		third := runOperatorWaitSync(t, w, user, "--plan", "1", "--cursor", second.Cursor)
		seen = append(seen, third.Events...)
	}
	var taskDone, planDone, sawReport bool
	for _, e := range seen {
		if e.Event == waitTaskFinished && e.Task == 1 && e.State == "done" {
			taskDone = true
		}
		if e.Event == waitPlanFinished && e.Plan == 1 && e.State == "done" {
			planDone = true
		}
		if e.Event == waitReport {
			sawReport = true
		}
	}
	if !taskDone || !planDone || !sawReport {
		t.Fatalf("the work waits saw task_done=%t plan_done=%t report=%t in %+v", taskDone, planDone, sawReport, seen)
	}

	// 5. brigada status renders the finished plan and task, and the
	// greeting landed on main in the throwaway remote.
	var live api.Status
	if err := json.Unmarshal([]byte(w.mustRun(t, user, "status", "--config", w.config, "--json")), &live); err != nil {
		t.Fatal(err)
	}
	if len(live.Plans) != 1 || live.Plans[0].State != "done" || len(live.Plans[0].Tasks) != 1 ||
		live.Plans[0].Tasks[0].State != "done" || live.Report == nil {
		t.Fatalf("status --json = %+v, want the done plan, its done task and the final report", live)
	}
	if text := w.mustRun(t, user, "status", "--config", w.config); !strings.Contains(text, "#1 done") ||
		!strings.Contains(text, "foreman report:") {
		t.Errorf("status text does not render the done plan and report:\n%s", text)
	}
	landed, err := exec.Command("git", "--git-dir", w.remote, "show", "main:greeting.txt").CombinedOutput()
	if err != nil || string(landed) != operatorGreeting+"\n" {
		t.Errorf("landed greeting.txt = %q (%v), want %q", landed, err, operatorGreeting+"\n")
	}

	// 6. brigada attach joins the same foreman session the headless turns
	// used, proves its bridge call, and releases the hold with the minted id.
	attachOut := w.mustRun(t, user, "attach", "--config", w.config)
	if !strings.Contains(attachOut, "attached to the foreman of project 1") {
		t.Errorf("brigada attach printed %q", attachOut)
	}
	attached := readOperatorSession(t, state, record, "attach")
	if attached.Resume != askTurn.Session || attached.Resume == "" {
		t.Errorf("the attached chat resumed %q, want the headless foreman's session %q", attached.Resume, askTurn.Session)
	}
	if !strings.Contains(attached.Prompt, "You are the foreman of one brigada project") || !attached.Status.served() {
		t.Errorf("the attached chat's opening prompt or bridge status = %+v", attached)
	}
	if !uuidRe.MatchString(attached.Session) {
		t.Errorf("the attached chat's minted session id = %q, want a UUID", attached.Session)
	}

	assertOperatorAbsence(t, state, w, attached.Session)
}

// runOperatorWaitSync runs one foreground wait, for a close that landed
// after the previous wait's batch on a loaded host.
func runOperatorWaitSync(t *testing.T, w *guardWorld, r guardRun, args ...string) waitOutput {
	t.Helper()
	return receiveOperatorWait(t, startOperatorWait(w, r, args...), "the follow-up wait")
}

// assertOperatorAbsence checks that no company-role session or row, no
// messaging transport configuration and no canary write took part in the
// scenario, while the foreman's one session, its wakes and its plan
// served the whole task.
func assertOperatorAbsence(t *testing.T, state string, w *guardWorld, attachSession string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+lifecycle.PathsOf(state).Store+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{
		"roles", "role_inbox", "role_messages", "role_tokens", "role_schedules", "role_attach_tokens",
		"messaging_positions", "matrix_rooms", "matrix_members", "matrix_channels", "matrix_sync",
		"matrix_appservice", "matrix_secrets",
	} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s has %d rows, want none without company roles or messaging", table, n)
		}
	}
	var roleSessions, sessions int
	if err := db.QueryRow("SELECT COUNT(*) FROM sessions WHERE key NOT IN ('foreman:1', 'task:1')").Scan(&roleSessions); err != nil {
		t.Fatal(err)
	}
	if roleSessions != 0 {
		t.Errorf("%d sessions sit outside the foreman and its one task, want none", roleSessions)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 2 {
		t.Errorf("sessions = %d, want the foreman's session and its task's worker session", sessions)
	}
	var foremanSession string
	if err := db.QueryRow("SELECT harness_session_id FROM sessions WHERE key = 'foreman:1'").Scan(&foremanSession); err != nil {
		t.Fatal(err)
	}
	if foremanSession != attachSession {
		t.Errorf("foreman:1 session = %q after detach, want the attached chat's minted id %q", foremanSession, attachSession)
	}
	var nonSubstrateJobs, unanswered int
	if err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE kind NOT IN ('foreman', 'plan_review', 'work', 'review', 'land')`).Scan(&nonSubstrateJobs); err != nil {
		t.Fatal(err)
	}
	if nonSubstrateJobs != 0 {
		t.Errorf("%d jobs ran outside the foreman/plan/task substrate", nonSubstrateJobs)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM questions WHERE task_id IS NULL AND answer IS NULL").Scan(&unanswered); err != nil {
		t.Fatal(err)
	}
	if unanswered != 1 {
		t.Errorf("open ask_user questions = %d, want the one durable question the operator answered", unanswered)
	}

	// No messaging transport in the machine config or the engine's log,
	// and the marked default state directory never had an engine.
	rawConfig, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"messaging.", "matrix", "role_"} {
		if strings.Contains(string(rawConfig), key) {
			t.Errorf("the machine config names %q: %s", key, rawConfig)
		}
	}
	if log, err := os.ReadFile(filepath.Join(state, "engine.log")); err == nil && strings.Contains(string(log), "messaging") {
		t.Errorf("the engine log names a messaging transport:\n%s", log)
	}
	if fileExists(filepath.Join(w.marked, "store.db")) || lifecycle.EnginePid(lifecycle.PathsOf(w.marked).Lock) != 0 {
		t.Error("the marked default state directory was opened by an engine")
	}
	if _, running, _ := runnerstate.Running(filepath.Join(w.marked, "runner")); running {
		t.Error("a runner is running on the marked default state directory")
	}
}
