package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// A check that could not run (§5.5): the classification, the reruns and
// the completion. The waits go through Config.checkRerunWait, so no test
// sleeps one out.

const checkEnvText = "the check could not run: exit 75 on 3 runs"

// rerunWaits records the waits asked for and ends each at once.
type rerunWaits struct {
	mu   sync.Mutex
	list []time.Duration
}

func (w *rerunWaits) wait(ctx context.Context, d time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, d)
	return ctx.Err() == nil
}

func (w *rerunWaits) got() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.list)
}

var bothWaits = []time.Duration{time.Minute, 5 * time.Minute}

// scriptedCheck is a check whose nth run does the nth of steps, the last
// one for every run after; each run adds a line to dir's runs file.
func scriptedCheck(dir string, steps ...string) string {
	runs := filepath.Join(dir, "runs")
	var b strings.Builder
	fmt.Fprintf(&b, "echo run >> '%s'; n=$(($(wc -l < '%s'))); echo \"output of run $n\"; case $n in ", runs, runs)
	for i, s := range steps[:len(steps)-1] {
		fmt.Fprintf(&b, "%d) %s;; ", i+1, s)
	}
	fmt.Fprintf(&b, "*) %s;; esac", steps[len(steps)-1])
	return b.String()
}

func rerunCount(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "runs"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func TestCouldNotRun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		res  CheckResult
		want bool
	}{
		"exit 75":     {CheckResult{ExitCode: 75}, true},
		"pass":        {CheckResult{}, false},
		"exit 1":      {CheckResult{ExitCode: 1}, false},
		"exit 74":     {CheckResult{ExitCode: 74}, false},
		"signal":      {CheckResult{ExitCode: -1}, false},
		"timed out":   {CheckResult{ExitCode: 75, TimedOut: true}, false},
		"not started": {CheckResult{ExitCode: 75, notStarted: true}, false},
		"words alone": {CheckResult{ExitCode: 1, Output: "exit 75: the check could not run"}, false},
	} {
		if got := tc.res.couldNotRun(); got != tc.want {
			t.Errorf("%s: couldNotRun = %v, want %v", name, got, tc.want)
		}
	}
	if !(CheckResult{ExitCode: 75}).Failed() {
		t.Error("exit 75 reads as a pass")
	}
}

// TestCheckWithReruns: the first run that ends any other way than 75 is
// the result, and only a 75 is run again.
func TestCheckWithReruns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		steps    []string
		timeout  time.Duration
		runs     int
		exit     int
		timedOut bool
		waits    []time.Duration
	}{
		{name: "pass", steps: []string{"exit 0"}, runs: 1},
		{name: "75 then pass", steps: []string{"exit 75", "exit 0"}, runs: 2, waits: bothWaits[:1]},
		{name: "75 twice then pass", steps: []string{"exit 75", "exit 75", "exit 0"}, runs: 3, waits: bothWaits},
		{name: "75 then a real failure", steps: []string{"exit 75", "exit 3"}, runs: 2, exit: 3, waits: bothWaits[:1]},
		{name: "75 three times", steps: []string{"exit 75"}, runs: 3, exit: 75, waits: bothWaits},
		{name: "another code", steps: []string{"echo 'exit 75'; exit 2"}, runs: 1, exit: 2},
		{name: "a signal", steps: []string{"kill -9 $$"}, runs: 1, exit: -1},
		{name: "a timeout", steps: []string{"exec sleep 60"}, timeout: 300 * time.Millisecond, runs: 1, exit: -1, timedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var waits rerunWaits
			cfg := slotConfig(t)
			cfg.checkRerunWait = waits.wait
			if tc.timeout > 0 {
				cfg.CheckTimeout = tc.timeout
			}
			check, runs, ran := slotRunOf(cfg, 1, 1, 0, scriptedCheck(dir, tc.steps...)).checkWithReruns(t.Context(), dir)
			if !ran || runs != tc.runs || check.ExitCode != tc.exit || check.TimedOut != tc.timedOut {
				t.Errorf("check = %+v, runs %d, ran %v; want exit %d, timed out %v after %d runs", check, runs, ran, tc.exit, tc.timedOut, tc.runs)
			}
			if want := fmt.Sprintf("output of run %d\n", tc.runs); tc.timeout == 0 && !strings.HasPrefix(check.Log, want) {
				t.Errorf("log = %q, want run %d's alone", check.Log, tc.runs)
			}
			// A run cut at a very short bound may not have reached its line.
			if n := rerunCount(t, dir); tc.timeout == 0 && n != tc.runs {
				t.Errorf("the command ran %d times, want %d", n, tc.runs)
			}
			if got := waits.got(); !slices.Equal(got, tc.waits) {
				t.Errorf("waits = %v, want %v", got, tc.waits)
			}
		})
	}
}

// TestCheckRerunGivesTheSlotBack: during the wait another check of the
// project takes the only slot and runs, and the rerun queues behind it.
func TestCheckRerunGivesTheSlotBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	waiting, resume := make(chan struct{}), make(chan struct{})
	cfg.checkRerunWait = func(ctx context.Context, _ time.Duration) bool {
		close(waiting)
		select {
		case <-resume:
			return true
		case <-ctx.Done():
			return false
		}
	}
	first := slotRunOf(cfg, 1, 1, 1, scriptedCheck(markers, "exit 75", "exit 0"))
	other := slotRun(cfg, 1, 2, 1, markers, "other")

	done := make(chan slotOutcome, 1)
	go func() {
		check, _, ran := first.checkWithReruns(ctx, markers)
		done <- slotOutcome{check: check, ran: ran}
	}()
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("the check never waited for its rerun")
	}
	wantSlots(t, reg, 1, 0, 0, "the check waiting for its rerun")
	otherDone := startSlot(ctx, other, markers)
	slotWait(t, "the other check to start", func() bool { return slotMarked(markers, "other", "start") })
	close(resume)
	slotWait(t, "the rerun to queue for the slot", func() bool { return slotIs(reg, 1, 1, 1) })
	if n := rerunCount(t, markers); n != 1 {
		t.Errorf("the check ran %d times while another held the slot, want 1", n)
	}
	slotGo(t, markers, "other")
	wantSlotPassed(t, "the other check", awaitSlot(t, "the other check to end", otherDone))
	wantSlotPassed(t, "the rerun", awaitSlot(t, "the rerun to end", done))
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}

// TestCheckRerunWaitEndsWithTheRun: the wait on the run's own clock, which
// never fires here, ends at once with the run's context.
func TestCheckRerunWaitEndsWithTheRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := slotConfig(t)
	clk := newManualClock()
	asked := make(chan time.Duration, 1)
	cfg.Clock = Clock{Now: clk.Now, NewTicker: func(d time.Duration) Ticker {
		asked <- d
		return clk.NewTicker(d)
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan slotOutcome, 1)
	go func() {
		check, _, ran := slotRunOf(cfg, 1, 1, 1, scriptedCheck(dir, "exit 75")).checkWithReruns(ctx, dir)
		done <- slotOutcome{check: check, ran: ran}
	}()
	select {
	case d := <-asked:
		if d != time.Minute {
			t.Errorf("first wait = %s, want 1m", d)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the check never waited for its rerun")
	}
	cancel()
	if out := awaitSlot(t, "the cancelled wait to end", done); out.ran {
		t.Errorf("a cancelled wait gave a result: %+v", out.check)
	}
	if n := rerunCount(t, dir); n != 1 {
		t.Errorf("the check ran %d times, want 1", n)
	}
	wantSlots(t, cfg.checkSlotRegistry(), 1, 0, 0, "after the cancelled wait")
}

// startCheckEnvRunner starts a runner whose rerun waits end at once.
func (e *testEnv) startCheckEnvRunner(script string, waits *rerunWaits) *runnerProc {
	return e.startRunner(script, 100*time.Millisecond, func(c *Config) { c.checkRerunWait = waits.wait })
}

func TestRunnerCheckEnvThenPass(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(newRemote(t))
	markers := markerDir(t)
	task := e.seedTask("", scriptedCheck(markers, "exit 75", "exit 0"))
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	var waits rerunWaits
	p := e.startCheckEnvRunner(writeWorkerScript(t, happyWorker), &waits)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if res := e.workerResult(done); res.Status != statusDone {
		t.Errorf("result = %+v, want done", res)
	}
	if check := e.checkResult(done); check.ExitCode != 0 || !strings.Contains(check.Output, "output of run 2") {
		t.Errorf("check = %+v, want the second run's pass", check)
	}
	if rec := e.strOf("SELECT check_record FROM jobs WHERE id = ?", job); rec == "" {
		t.Error("the pass left no check record")
	}
}

func TestRunnerCheckEnvThenFailure(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(newRemote(t))
	markers := markerDir(t)
	task := e.seedTask("", scriptedCheck(markers, "exit 75", "exit 3"))
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	var waits rerunWaits
	p := e.startCheckEnvRunner(writeWorkerScript(t, happyWorker), &waits)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if res := e.workerResult(done); res.Status != statusCheckFail {
		t.Errorf("result = %+v, want %s", res, statusCheckFail)
	}
	if check := e.checkResult(done); check.ExitCode != 3 || !strings.Contains(check.Output, "output of run 2") {
		t.Errorf("check = %+v, want the second run's failure", check)
	}
}

// wantCheckEnvJob checks a job that ended with the check never run: the
// message, the published branch with its size on task_failed, no check
// result or record, and the log of the last of the command's runs alone.
func (e *testEnv) wantCheckEnvJob(remote string, task int64, job *engine.JobInfo, runs int) {
	e.t.Helper()
	if got := e.errorResult(job); got != checkEnvText {
		e.t.Errorf("error = %q, want %q", got, checkEnvText)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE id = ? AND error_kind = 'check_env' AND check_result IS NULL AND check_record = ''", job.ID); n != 1 {
		e.t.Error("the job is not of kind check_env, or kept a check result or record")
	}
	if state := e.strOf("SELECT state FROM tasks WHERE id = ?", task); state != "needs_foreman" {
		e.t.Errorf("task state = %q, want needs_foreman", state)
	}
	var p struct {
		Reason, Branch string
		Files          int `json:"files_changed"`
	}
	raw := e.strOf("SELECT payload FROM events WHERE kind = 'task_failed' AND task_id = ?", task)
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		e.t.Fatalf("task_failed %s: %v", raw, err)
	}
	if p.Reason != checkEnvText || p.Branch != taskBranch(task, 1) || p.Files != 1 {
		e.t.Errorf("task_failed = %s, want the message, branch %s and one file", raw, taskBranch(task, 1))
	}
	if remoteBranchCommit(e.t, remote, taskBranch(task, 1)) == "" {
		e.t.Error("the finished work was not published")
	}
	log, err := os.ReadFile(filepath.Join(e.stateDir, "records", fmt.Sprintf("job-%d-check.log", job.ID)))
	if want := fmt.Sprintf("output of run %d\n", runs); err != nil || string(log) != want {
		e.t.Errorf("check log = %q (%v), want the last run's alone, %q", log, err, want)
	}
	if _, ok := e.artifacts(job.ID)["check_log"]; !ok {
		e.t.Error("no check log artifact")
	}
	e.assertNoWorktrees()
}

func TestRunnerCheckEnvParksTheWork(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	task := e.seedTask("", scriptedCheck(markers, "exit 75"))
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	var waits rerunWaits
	p := e.startCheckEnvRunner(writeWorkerScript(t, happyWorker), &waits)
	defer p.stop(t)

	failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	e.wantCheckEnvJob(remote, task, failed, 3)
	if got := waits.got(); !slices.Equal(got, bothWaits) {
		t.Errorf("waits = %v, want %v", got, bothWaits)
	}
	if n := rerunCount(t, markers); n != 3 {
		t.Errorf("the check ran %d times, want 3", n)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 1 {
		t.Errorf("jobs of the task = %d, want the one: no fix round and no restart", n)
	}
}

func TestRunnerCheckEnvParksTheFixRound(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	task := e.seedTask("", scriptedCheck(markers, "exit 1", "exit 75"))
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Write work.txt.", "", ""))
	var waits rerunWaits
	p := e.startCheckEnvRunner(writeWorkerScript(t, sessionDirWorker), &waits)
	defer p.stop(t)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	fix := e.int64Of("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix'", task)
	if fix == 0 {
		t.Fatal("the failed check queued no fix round")
	}
	failed := e.waitJob(fix, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	e.wantCheckEnvJob(remote, task, failed, 4)
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ?", task); n != 2 {
		t.Errorf("jobs of the task = %d, want the work and its one fix round", n)
	}
}

// TestRunnerCheckEnvCancelledDuringWait: a job cancelled while its check
// waits for a rerun ends at once and delivers nothing.
func TestRunnerCheckEnvCancelledDuringWait(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(newRemote(t))
	markers := markerDir(t)
	task := e.seedTask("", scriptedCheck(markers, "exit 75"))
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	waiting, ended := make(chan struct{}), make(chan struct{})
	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond, func(c *Config) {
		c.checkRerunWait = func(ctx context.Context, _ time.Duration) bool {
			close(waiting)
			<-ctx.Done()
			close(ended)
			return false
		}
	})
	defer p.stop(t)
	await := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	await("the check to wait for its rerun", waiting)
	e.cancelJob(job)
	await("the wait to end", ended)
	e.assertNoWorktrees()
	final, err := e.eng.Job(e.ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != "cancelled" || len(final.Result) != 0 {
		t.Errorf("job = %s with result %s, want cancelled with none", final.Status, final.Result)
	}
	if n := rerunCount(t, markers); n != 1 {
		t.Errorf("the check ran %d times, want 1", n)
	}
}

// TestConflictRoundCheckEnv: a conflict round whose merge was clean runs no
// worker, and its check that could not run ends it the same way, with the
// merge published.
func TestConflictRoundCheckEnv(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	m := batchMember(t, remote, 51, "main", nil, map[string]string{"task.txt": "task\n"})
	before := remoteBranchCommit(t, remote, m.Branch)
	pushToMain(t, remote, "main.txt", "main\n")
	var rec bodyRecorder
	var waits rerunWaits
	r := &jobRun{
		cfg: &Config{
			StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Clock: realClock(), HeartbeatEvery: 50 * time.Millisecond, CheckTimeout: time.Minute, checkRerunWait: waits.wait,
			Agents:   []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1", Family: "testfam", Classes: []string{"implement"}}},
			Adapters: []adapter.Adapter{&fake.Adapter{Script: writeWorkerScript(t, "exit 1")}},
		},
		client: rec.client(),
		grant: &api.JobGrant{
			JobID: 51, TaskID: 51, Attempt: 1, RepoURL: remote, BaseRef: "main",
			Kind: string(engine.KindFix), Branch: m.Branch, ConflictRef: "main", CheckCmd: scriptedCheck(t.TempDir(), "exit 75"),
			Agent: "fake", AgentAdapter: "fake", AgentModel: "fake-1", Mode: "fresh", LeaseID: "lease",
		},
	}
	r.execute(context.Background())
	type completion struct {
		Result, Error, Branch string
		ErrorKind             string `json:"error_kind"`
		CheckResult           string `json:"check_result"`
		CheckRecord           string `json:"check_record"`
	}
	var got []completion
	for _, b := range rec.bodies() {
		if !strings.Contains(b, `"error_kind"`) {
			continue
		}
		var c completion
		if err := json.Unmarshal([]byte(b), &c); err != nil {
			t.Fatalf("decode %s: %v", b, err)
		}
		got = append(got, c)
	}
	want := completion{Error: checkEnvText, ErrorKind: "check_env", Branch: m.Branch}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("completions = %+v, want one %+v; bodies %v", got, want, rec.bodies())
	}
	if !slices.Equal(waits.got(), bothWaits) {
		t.Errorf("waits = %v, want %v", waits.got(), bothWaits)
	}
	if head := remoteBranchCommit(t, remote, m.Branch); head == before {
		t.Error("the merge was not published")
	}
}
