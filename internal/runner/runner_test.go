package runner

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The runner's tests run against the real thing: an engine, its store
// and its API in-process on a temp Unix socket, a local bare repo as
// the task's remote, and the fake adapter driving a scripted worker.
// The engine's clock is real, so the lease TTL is set per test; a test
// whose turn of events must not depend on when a heartbeat falls
// injects the runner's clock (Config.Clock) and fires the beats itself.

const e2eSeedTS = "2026-10-12T12:00:00.000000000Z"

const e2eTokens = `root admin root-secret-9
r1 runner r1-secret-9
r2 runner r2-secret-9
`

type testEnv struct {
	t        *testing.T
	ctx      context.Context
	st       *store.Store
	eng      *engine.Engine
	socket   string
	secrets  map[string]string
	stateDir string
	project  int64
	client   *http.Client

	handler http.Handler
	srv     *httptest.Server
}

func newTestEnv(t *testing.T, engCfg engine.Config) *testEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st := openFreshStore(t, filepath.Join(tmp, "store.db"))
	t.Cleanup(func() { st.Close() })
	tokenFile := filepath.Join(tmp, "tokens")
	if err := os.WriteFile(tokenFile, []byte(e2eTokens), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	// The plan review (§6.2) stays off in this suite's creations;
	// the plan review has its own tests.
	off := false
	if engCfg.PlanReview == nil {
		engCfg.PlanReview = &off
	}
	eng := engine.New(st, engCfg)
	srv, err := api.New(ctx, st, eng, nil, tokenFile)
	if err != nil {
		t.Fatalf("build api server: %v", err)
	}
	e := &testEnv{
		t: t, ctx: ctx, st: st, eng: eng,
		secrets:  map[string]string{"root": "root-secret-9", "r1": "r1-secret-9", "r2": "r2-secret-9"},
		stateDir: filepath.Join(tmp, "runner-state"),
	}
	// Not under t.TempDir(): its name carries the test's, and on the
	// platforms with long temporary directories that pushes a socket
	// path past the kernel's sun_path cap.
	e.socket = testsupport.ShortSocketPath(t)
	e.handler = srv.Handler()
	e.startAPI()
	t.Cleanup(e.stopAPI)
	e.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", e.socket)
		},
	}}
	t.Cleanup(e.client.CloseIdleConnections)
	return e
}

// startAPI serves the API on the env's socket. It is separate from
// newTestEnv so a test can blink the socket away and back: the engine
// and its store live on, only the listener dies, which is what a
// restarting engine looks like to a runner.
func (e *testEnv) startAPI() {
	e.t.Helper()
	_ = os.Remove(e.socket)
	l, err := net.Listen("unix", e.socket)
	if err != nil {
		e.t.Fatalf("listen: %v", err)
	}
	hs := httptest.NewUnstartedServer(e.handler)
	hs.Listener = l
	hs.Start()
	e.srv = hs
}

// stopAPI takes the listener down; the socket file it leaves is
// removed by the next startAPI.
func (e *testEnv) stopAPI() {
	if e.srv != nil {
		e.srv.Close()
		e.srv = nil
	}
}

// update runs fn in one store write transaction, as the test's seeding
// does. It waits out a busy store longer than the engine's own bound:
// a sweep or lease of the running engine can hold the write lock past
// store.RetryBusy's five attempts under -race, so a round that comes
// back busy is re-run until a test-side deadline about 30s from the
// call (a test's own deadline caps it, less a margin), sleeping
// between rounds and stopping early if the context is done. A
// non-busy error or a success returns at once; a busy attempt rolled
// back, so fn re-runs clean. Giving up returns the last busy error
// wrapped with how long the helper waited.
func (e *testEnv) update(fn func(tx *sql.Tx) error) error {
	start := time.Now()
	deadline := start.Add(30 * time.Second)
	if d, ok := e.t.Deadline(); ok {
		if by := d.Add(-2 * time.Second); by.Before(deadline) {
			deadline = by
		}
	}
	for {
		err := store.RetryBusy(e.ctx, func() error { return e.st.Update(e.ctx, fn) })
		if err == nil || !store.IsBusy(err) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("update still busy after %v: %w", time.Since(start), err)
		}
		select {
		case <-e.ctx.Done():
			return fmt.Errorf("update still busy after %v: %w", time.Since(start), err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// seedProject makes a project over the given repo URL, the task's
// remote, plus its plan.
func (e *testEnv) seedProject(repoURL string) {
	e.t.Helper()
	err := e.update(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES (?, 'main', '{}', 'claude', 'sonnet', ?, ?)`, repoURL, e2eSeedTS, e2eSeedTS)
		if err != nil {
			return err
		}
		e.project, err = res.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at)
			VALUES (?, 'a plan', 'active', ?, ?)`, e.project, e2eSeedTS, e2eSeedTS)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed project: %v", err)
	}
}

// seedTask adds one ready task to the project with its check command.
// An empty repoURL means the project's repo (§6.1).
func (e *testEnv) seedTask(repoURL, checkCmd string) int64 {
	e.t.Helper()
	var task int64
	err := e.update(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, repo_url, base_ref, caps, created_at, updated_at)
			VALUES ((SELECT id FROM plans WHERE project_id = ?), 'a task', 'the task spec', ?, 'implement', 'ready', NULLIF(?, ''), 'main', '{}', ?, ?)`,
			e.project, e.sub(checkCmd), repoURL, e2eSeedTS, e2eSeedTS)
		if err != nil {
			return err
		}
		task, err = res.LastInsertId()
		return err
	})
	if err != nil {
		e.t.Fatalf("seed task: %v", err)
	}
	return task
}

// submitWork queues a work job for the task, as the admin submit does
// (§12.1), with the worker prompt the engine composed.
func (e *testEnv) submitWork(task int64, prompt string) int64 {
	e.t.Helper()
	body := fmt.Sprintf(`{"key":"task:%d","project_id":%d,"task_id":%d,"kind":"work","mode":"fresh","prompt":%q}`,
		task, e.project, task, prompt)
	var out struct {
		Answer string `json:"answer"`
		JobID  int64  `json:"job_id"`
	}
	e.doJSON(http.MethodPost, "/v1/jobs", "root", body, &out)
	if out.Answer != "created" {
		e.t.Fatalf("submit work: answered %q", out.Answer)
	}
	return out.JobID
}

// cancelJob stops a live job through the client API (§12.1).
func (e *testEnv) cancelJob(job int64) {
	e.t.Helper()
	var out struct {
		Answer string `json:"answer"`
	}
	e.doJSON(http.MethodPost, fmt.Sprintf("/v1/jobs/%d/cancel", job), "root", "", &out)
	if out.Answer != "ok" && out.Answer != "already" {
		e.t.Fatalf("cancel job %d: answered %q", job, out.Answer)
	}
}

func (e *testEnv) doJSON(method, path, token, body string, out any) {
	e.t.Helper()
	req, err := http.NewRequest(method, "http://brigada"+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+e.secrets[token])
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Fatalf("%s %s: decode %s: %v", method, path, data, err)
		}
	}
}

// runnerProc is one Run loop in flight.
type runnerProc struct {
	cancel context.CancelFunc
	done   chan error
	// exited closes when Run has returned. done holds one value for
	// whoever receives it first, so the cleanup cannot wait on it.
	exited chan struct{}
}

// awaitExit cancels the runner and waits until Run has returned, its
// jobs with it. startRunner registers it as a cleanup: a test that ends
// without stop would otherwise remove its directories while a job still
// works in them.
func (p *runnerProc) awaitExit(t *testing.T) {
	t.Helper()
	p.cancel()
	select {
	case <-p.exited:
	case <-time.After(waitBudget):
		t.Errorf("the runner loop was still running %s after its test ended and cancelled it", waitBudget)
	}
}

func (p *runnerProc) stop(t *testing.T) {
	t.Helper()
	p.cancel()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner loop did not stop")
	}
}

// startRunner runs Run against the env with the fake adapter driving
// script, at the given heartbeat cadence. Each adjust func, if any, is
// applied to the Config before the loop starts. The loop is stopped and
// waited for when the test ends, if the test has not stopped it itself.
func (e *testEnv) startRunner(script string, heartbeatEvery time.Duration, adjust ...func(*Config)) *runnerProc {
	e.t.Helper()
	ad := &fake.Adapter{Script: script}
	testName := e.t.Name()
	ctx, cancel := context.WithCancel(context.Background())
	p := &runnerProc{cancel: cancel, done: make(chan error, 1), exited: make(chan struct{})}
	// Cleanups run last in, first out: this one runs before those that
	// close the API server and the store and remove the temp dirs, all
	// registered before the runner started.
	e.t.Cleanup(func() { p.awaitExit(e.t) })
	go func() {
		defer close(p.exited)
		cfg := Config{
			Socket:         e.socket,
			Token:          e.secrets["r1"],
			StateDir:       e.stateDir,
			Agents:         []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1", Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}},
			Adapters:       []adapter.Adapter{ad},
			Labels:         []string{"test"},
			HeartbeatEvery: heartbeatEvery,
			LeaseWait:      300 * time.Millisecond,
			CheckTimeout:   10 * time.Second,
			Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		for _, fn := range adjust {
			fn(&cfg)
		}
		for i, a := range cfg.Adapters {
			cfg.Adapters[i] = envAdapter{a, testName}
		}
		p.done <- Run(ctx, cfg)
	}()
	return p
}

// TestStartRunnerCleanupWaitsForRun: a test that ends without stop
// leaves no runner behind it — by the time its cleanups are done, Run
// has returned.
func TestStartRunnerCleanupWaitsForRun(t *testing.T) {
	t.Parallel()
	var p *runnerProc
	t.Run("ends without stop", func(t *testing.T) {
		e := newTestEnv(t, engine.Config{})
		p = e.startRunner("", 100*time.Millisecond)
		e.waitUntil("the runner to take its state directory", func() bool {
			_, err := os.Stat(filepath.Join(e.stateDir, "runner.lock"))
			return err == nil
		})
	})
	if p == nil {
		t.Fatal("no runner was started")
	}
	select {
	case <-p.exited:
	default:
		t.Error("the subtest ended while its runner still ran")
	}
}

// waitBudget is how long waitJob and waitUntil give their condition. It
// is generous: parallel tests share the machine, and one job's clone,
// setup, worker and check can take most of a minute under -race on a
// loaded host.
const waitBudget = 60 * time.Second

// waitJob polls the job until cond holds, failing with the last state.
func (e *testEnv) waitJob(job int64, cond func(*engine.JobInfo) bool) *engine.JobInfo {
	e.t.Helper()
	deadline := time.Now().Add(waitBudget)
	for {
		jobInfo, err := e.eng.Job(e.ctx, job)
		if err != nil {
			e.t.Fatalf("read job %d: %v", job, err)
		}
		if jobInfo != nil && cond(jobInfo) {
			return jobInfo
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("job %d never reached the expected state; last: %+v result=%s check=%s",
				job, jobInfo, jobInfo.Result, jobInfo.CheckResult)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// waitUntil polls cond until it holds or waitBudget passes. Seconds of
// spawn under a loaded machine are not the condition failing, and what
// it waits on stays the check.
func (e *testEnv) waitUntil(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(waitBudget)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// waitParked waits for the task to park after its setup retries. Each
// retry is held on a growing engine-clock delay (§3, issue #46), so clk,
// the engine's clock, is stepped to the queued retry's not_before and no
// further: a clock that ran on while a retry was still waiting for its
// lease or running would expire its queue TTL or lease on a slow host.
func (e *testEnv) waitParked(clk *manualClock, task int64) {
	e.t.Helper()
	e.waitUntil("the task to park after its retries", func() bool {
		if e.strOf("SELECT state FROM tasks WHERE id = ?", task) == "needs_foreman" {
			return true
		}
		held := e.strOf("SELECT MAX(not_before) FROM jobs WHERE task_id = ? AND status = 'queued'", task)
		if held == "" {
			return false // no retry is waiting: one is running
		}
		until, err := time.Parse(engine.TimeLayout, held)
		if err != nil {
			e.t.Fatalf("not_before %q: %v", held, err)
		}
		if d := until.Sub(clk.Now()); d > 0 {
			clk.Advance(d)
		}
		return false
	})
}

// int64Of reads one integer column from the store.
func (e *testEnv) int64Of(query string, args ...any) int64 {
	e.t.Helper()
	var v int64
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(query, args...).Scan(&v)
	})
	if err != nil {
		e.t.Fatalf("query %q %v: %v", query, args, err)
	}
	return v
}

// get performs one GET with a token and returns the body, failing on
// anything but 200.
func (e *testEnv) get(path, token string) []byte {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://brigada"+path, nil)
	if err != nil {
		e.t.Fatalf("get %s: %v", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+e.secrets[token])
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("get %s: %v", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("get %s: read body: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("get %s: %d %s", path, resp.StatusCode, data)
	}
	return data
}

// workerResult unwraps the WorkerResult the runner completed with,
// which the engine stores as a JSON string inside the job's result.
func (e *testEnv) workerResult(job *engine.JobInfo) WorkerResult {
	e.t.Helper()
	var outer struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal(job.Result, &outer); err != nil {
		e.t.Fatalf("job result %s: %v", job.Result, err)
	}
	var res WorkerResult
	if err := json.Unmarshal([]byte(outer.Result), &res); err != nil {
		e.t.Fatalf("worker result %q: %v", outer.Result, err)
	}
	return res
}

// errorResult reads a completion delivered as an error (§12.3): the
// job's result is {"error": "..."}.
func (e *testEnv) errorResult(job *engine.JobInfo) string {
	e.t.Helper()
	var outer struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(job.Result, &outer); err != nil {
		e.t.Fatalf("job result %s: %v", job.Result, err)
	}
	return outer.Error
}

func (e *testEnv) checkResult(job *engine.JobInfo) CheckResult {
	e.t.Helper()
	var res CheckResult
	if err := json.Unmarshal(job.CheckResult, &res); err != nil {
		e.t.Fatalf("check result %s: %v", job.CheckResult, err)
	}
	return res
}

// testArtifact is one artifact row as the runner's tests read it.
type testArtifact struct {
	Kind   string
	Path   string
	Size   int64
	SHA256 string
}

// artifacts reads the job's artifact rows from the store.
func (e *testEnv) artifacts(job int64) map[string]testArtifact {
	e.t.Helper()
	out := map[string]testArtifact{}
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT kind, path, size, sha256 FROM artifacts WHERE job_id = ?", job)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a testArtifact
			if err := rows.Scan(&a.Kind, &a.Path, &a.Size, &a.SHA256); err != nil {
				return err
			}
			out[a.Kind] = a
		}
		return rows.Err()
	})
	if err != nil {
		e.t.Fatalf("read artifacts: %v", err)
	}
	return out
}

// assertNoWorktrees verifies the workspace came down (§5.1): no
// worktree directory left, or none was ever needed.
func (e *testEnv) assertNoWorktrees() {
	e.t.Helper()
	e.waitUntil("the worktrees to be cleaned up", func() bool {
		entries, err := os.ReadDir(filepath.Join(e.stateDir, "worktrees"))
		return os.IsNotExist(err) || (err == nil && len(entries) == 0)
	})
}

// holdLease keeps the lease client holds on job alive until the returned
// stop is called. The engine's clock is real, so a lease nobody beats
// lapses back into the queue, where any runner may take it — the one
// that lost it included (§12.3). A beat goes out every cadence and each
// must answer ok; the first that does not ends the hold. stop waits for
// the goroutine and reports that beat's failure, nil when every beat
// held; it may be called more than once.
func holdLease(ctx context.Context, client *api.Client, jobID int64, leaseID string, cadence time.Duration) (stop func() error) {
	quit := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		tk := time.NewTicker(cadence)
		defer tk.Stop()
		for {
			select {
			case <-quit:
				done <- nil
				return
			case <-tk.C:
			}
			bctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ans, _, err := client.Heartbeat(bctx, jobID, leaseID, api.Progress{})
			cancel()
			if err != nil {
				done <- err
				return
			}
			if ans != engine.AnsOK {
				done <- fmt.Errorf("the engine answered %s", ans)
				return
			}
		}
	}()
	var once sync.Once
	var err error
	return func() error {
		once.Do(func() { close(quit); err = <-done })
		return err
	}
}

// writeExecutable writes data to path with the executable bit: the
// fork-lock dance that keeps an exec off a still-open write descriptor
// lives in testsupport.WriteExecutable.
func writeExecutable(path string, data []byte) error {
	return testsupport.WriteExecutable(path, data)
}

// writeWorkerScript writes one scripted fake CLI.
func writeWorkerScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.sh")
	if err := writeExecutable(path, []byte("#!/bin/sh\n"+body)); err != nil {
		t.Fatalf("write worker script: %v", err)
	}
	return path
}

// fakeResultScript emits the fake adapter's result event with exactly
// the text given, as one verbatim line out of a quoted heredoc: Go
// renders the JSON (escapes and all), and no shell ever gets a say in
// it. That is the portability rule for these lines — dash's printf
// leaves an unknown escape like \" alone while bash's POSIX mode folds
// it to a bare quote, and dash's echo folds \\ where bash's leaves it,
// so a printf or echo whose format carries the JSON's own escapes
// reads differently on Linux and macOS however carefully it is quoted.
// A heredoc with a quoted delimiter expands nothing and interprets
// nothing; the text must only not hold the delimiter as a whole line.
func fakeResultScript(text string) string {
	// A struct of two strings cannot fail to marshal; the error is
	// ignored for that alone.
	line, _ := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{"result", text})
	return "cat <<'EOF_RESULT'\n" + string(line) + "\nEOF_RESULT\n"
}

// remoteBranchCommit returns the commit the remote holds for branch, or
// "" when it does not have it.
func remoteBranchCommit(t *testing.T, remote, branch string) string {
	t.Helper()
	out, err := exec.Command("git", "ls-remote", remote, "refs/heads/"+branch).Output()
	if err != nil {
		t.Fatalf("ls-remote %s: %v", remote, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// The scripted workers. They run in the worktree, emit the fake
// adapter's event stream, and end with a final message. The result
// block rides unfenced at the end of the message — the parser takes
// both forms, and printf keeps the shell honest about quotes.
const happyWorker = `
cat > /dev/null
# a banner the adapter must shrug off: not an event, not an error
echo "fake-cli 1.2.3 — starting session"
echo '{"type":"system_init","session_id":"sess-42"}'
# a word of progress before the pause, so the runner's heartbeats
# carry a last_progress_at that is real, not just the start
echo '{"type":"assistant","text":"reading the task"}'
sleep 0.15
echo '{"type":"tool_start","name":"Edit"}'
echo hello > work.txt
git add -A
git commit -qm 'fake work: add work.txt'
echo '{"type":"tool_end","name":"Edit"}'
br=$(git rev-parse --abbrev-ref HEAD)
printf '{"type":"result","text":"added work.txt: {\\"status\\":\\"done\\",\\"summary\\":\\"added work.txt\\",\\"commit_message\\":\\"feat: work\\",\\"branch\\":\\"%s\\"}"}\n' "$br"
`

const pushingWorker = `
cat > /dev/null
echo '{"type":"tool_start","name":"Edit"}'
echo pushed > work.txt
git add -A
git commit -qm 'fake work: add work.txt'
if git push -q origin HEAD 2>/dev/null; then
  : > "$TEST_MARKERS_DIR/push-succeeded"
else
  : > "$TEST_MARKERS_DIR/push-refused"
fi
echo '{"type":"tool_end","name":"Edit"}'
br=$(git rev-parse --abbrev-ref HEAD)
printf '{"type":"result","text":"done and pushed: {\\"status\\":\\"done\\",\\"summary\\":\\"pushed work.txt\\",\\"commit_message\\":\\"feat: work\\",\\"branch\\":\\"%s\\"}"}\n' "$br"
`

// editOnlyWorker has no shell of its own, as a worker that may only
// edit files: it leaves its edit uncommitted and reports done without
// naming a branch, so the commit, the push and the check are all the
// runner's (§5.3).
var editOnlyWorker = `
cat > /dev/null
echo '{"type":"tool_start","name":"Edit"}'
echo edited > work.txt
echo '{"type":"tool_end","name":"Edit"}'
` + fakeResultScript(`{"status":"done","summary":"edited work.txt"}`)

const noResultWorker = `
cat > /dev/null
echo '{"type":"assistant","text":"thinking hard about it"}'
echo '{"type":"result","text":"I finished everything, trust me"}'
`

// slowWorker runs for ~20 s and only then reports done; the markers say
// whether it ever started and whether it ran to the end — a killed
// worker leaves no finished marker. Its result line goes through
// fakeResultScript: an echo carrying the JSON's own \\ escapes reads
// differently on dash's echo and on bash's, and the tests must not
// care which /bin/sh they run under.
var slowWorker = `
cat > /dev/null
echo '{"type":"assistant","text":"starting"}'
: > "$BRIGADA_TEST_MARKERS/started"
i=0
while [ $i -lt 200 ]; do sleep 0.1; i=$((i+1)); done
` + fakeResultScript(`{"status":"done","summary":"finally done"}`) + `: > "$BRIGADA_TEST_MARKERS/finished"
`

// gatedWorker is a worker with no clock of its own: it reports started
// with its pid and ends only when a `release` marker appears in its
// markers directory — or once the directory is gone, as it is when a
// test that ended without it cleaned up. A test that asserts a kill
// runs it in place of slowWorker: however loaded the host, the worker
// cannot reach its own end before the assertion, and a `finished`
// marker can only be a released worker's. Its result line goes through
// fakeResultScript for slowWorker's reason.
var gatedWorker = `
cat > /dev/null
echo '{"type":"assistant","text":"starting"}'
echo $$ > "$BRIGADA_TEST_MARKERS/started"
while [ ! -e "$BRIGADA_TEST_MARKERS/release" ] && [ -d "$BRIGADA_TEST_MARKERS" ]; do sleep 0.1; done
` + fakeResultScript(`{"status":"done","summary":"released"}`) + `: > "$BRIGADA_TEST_MARKERS/finished"
`

// The per-test variables: what a test used to put in the process
// environment with t.Setenv (the markers directory, the task's branch)
// and so could never run in parallel. They are kept per test instead and
// reach the scripts two ways: the worker's environment (envAdapter) and,
// for checks and setup commands, which run without the runner's
// brigada-prefixed variables (§5.8), a literal substitution of
// $TEST_MARKERS_DIR in the command text (testEnv.sub).
var (
	testVarsMu sync.Mutex
	testVars   = map[string]map[string]string{}
)

// setTestVar sets one per-test variable for the worker scripts of t and
// its subtests.
func setTestVar(t testing.TB, key, val string) {
	t.Helper()
	name := t.Name()
	testVarsMu.Lock()
	defer testVarsMu.Unlock()
	if testVars[name] == nil {
		testVars[name] = map[string]string{}
		t.Cleanup(func() {
			testVarsMu.Lock()
			defer testVarsMu.Unlock()
			delete(testVars, name)
		})
	}
	testVars[name][key] = val
}

// testVarsOf returns the variables set for the test named name or the
// nearest parent of it, as KEY=value pairs.
func testVarsOf(name string) []string {
	testVarsMu.Lock()
	defer testVarsMu.Unlock()
	merged := map[string]string{}
	for {
		for k, v := range testVars[name] {
			if _, ok := merged[k]; !ok {
				merged[k] = v
			}
		}
		i := strings.LastIndex(name, "/")
		if i < 0 {
			break
		}
		name = name[:i]
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

// envAdapter adds a test's variables to the environment of every
// command its inner adapter builds.
type envAdapter struct {
	adapter.Adapter
	test string
}

func (a envAdapter) Command(job adapter.Job, workdir, resume string) (*exec.Cmd, error) {
	cmd, err := a.Adapter.Command(job, workdir, resume)
	if err != nil || cmd == nil {
		return cmd, err
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, testVarsOf(a.test)...)
	return cmd, nil
}

// ExplainFailure passes the optional adapter.FailureExplainer through
// the wrapper.
func (a envAdapter) ExplainFailure(run adapter.FailedRun, ev adapter.Event) (adapter.Event, error) {
	if x, ok := a.Adapter.(adapter.FailureExplainer); ok {
		return x.ExplainFailure(run, ev)
	}
	return ev, nil
}

// sub replaces $TEST_MARKERS_DIR in a command the runner will run as a
// check or a setup with the test's markers directory.
func (e *testEnv) sub(cmd string) string {
	for _, kv := range testVarsOf(e.t.Name()) {
		if v, ok := strings.CutPrefix(kv, "TEST_MARKERS_DIR="); ok {
			return strings.ReplaceAll(cmd, "$TEST_MARKERS_DIR", v)
		}
	}
	return cmd
}

func markerDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	setTestVar(t, "BRIGADA_TEST_MARKERS", dir)
	setTestVar(t, "TEST_MARKERS_DIR", dir)
	return dir
}

func TestRunnerHappyPath(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })

	// The result contract came through: done, with the branch named.
	res := e.workerResult(done)
	if res.Status != "done" || res.Summary != "added work.txt" || res.Branch != taskBranch(task, 1) {
		t.Errorf("worker result = %+v, want done with the worktree's branch", res)
	}

	// The branch is on the remote and holds the worker's commit (§5.4) —
	// the runner pushed it, the worker did not.
	commit := remoteBranchCommit(t, remote, taskBranch(task, 1))
	if commit == "" {
		t.Fatalf("branch %s was never pushed to the remote", taskBranch(task, 1))
	}
	// The result names the pushed head, which a re-review diffs from (§7).
	if res.Head != commit {
		t.Errorf("result head = %q, want the pushed commit %q", res.Head, commit)
	}
	clone := t.TempDir()
	git(t, "", "clone", "-q", "--branch", taskBranch(task, 1), remote, clone)
	if data, err := os.ReadFile(filepath.Join(clone, "work.txt")); err != nil || string(data) != "hello\n" {
		t.Errorf("the pushed branch does not hold the work: %q (%v)", data, err)
	}

	// The check ran and passed (§5.5), and its result is the job's.
	check := e.checkResult(done)
	if check.ExitCode != 0 || check.TimedOut {
		t.Errorf("check result = %+v, want a pass", check)
	}

	// The artifacts: the transcript with the session id, the check log.
	arts := e.artifacts(job)
	for _, kind := range []string{"transcript", "check_log"} {
		a, ok := arts[kind]
		if !ok {
			t.Fatalf("no %s artifact for job %d (have %v)", kind, job, arts)
		}
		data, err := os.ReadFile(a.Path)
		if err != nil {
			t.Fatalf("read the %s artifact: %v", kind, err)
		}
		if int64(len(data)) != a.Size {
			t.Errorf("%s artifact size = %d, file is %d", kind, a.Size, len(data))
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != a.SHA256 {
			t.Errorf("%s artifact digest does not match its file", kind)
		}
	}
	if data, _ := os.ReadFile(arts["transcript"].Path); !strings.Contains(string(data), "sess-42") {
		t.Errorf("the transcript does not carry the session event:\n%s", data)
	}

	// The session id was written back for the next round (§4.2).
	var session string
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COALESCE(harness_session_id, '') FROM sessions WHERE key = ?", fmt.Sprintf("task:%d", task)).Scan(&session)
	})
	if err != nil || session != "sess-42" {
		t.Errorf("session write-back = %q (%v), want sess-42", session, err)
	}

	// The heartbeats carried progress (§5.6).
	var progress string
	err = e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COALESCE(last_progress_at, '') FROM jobs WHERE id = ?", job).Scan(&progress)
	})
	if err != nil || progress == "" {
		t.Errorf("last_progress_at = %q (%v), want the heartbeats recorded", progress, err)
	}

	e.assertRegistration()
	e.assertNoWorktrees()
}

// TestRunnerRefusesWorkerPushAndPushesItself pins the push invariant
// (§5.7): a worker's `git push origin HEAD` from its worktree is
// refused, and the runner still pushes the task branch itself.
func TestRunnerRefusesWorkerPushAndPushesItself(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", `test -f work.txt`)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	markers := markerDir(t)

	p := e.startRunner(writeWorkerScript(t, pushingWorker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(done)
	if res.Status != "done" || res.Branch != taskBranch(task, 1) {
		t.Errorf("worker result = %+v, want done on %s", res, taskBranch(task, 1))
	}
	if _, err := os.Stat(filepath.Join(markers, "push-refused")); err != nil {
		t.Errorf("the worker's push was not refused: %v", err)
	}
	if remoteBranchCommit(t, remote, taskBranch(task, 1)) == "" {
		t.Error("the runner did not push the task branch")
	}
	if check := e.checkResult(done); check.ExitCode != 0 {
		t.Errorf("check = %+v, want a pass", check)
	}
	e.assertNoWorktrees()
}

// TestRunnerWorkerLeavesEditsUncommitted is the worker the template
// now describes (§5.3): it edits, commits nothing, names no branch, and
// the runner still commits, pushes, names the branch and runs the check.
func TestRunnerWorkerLeavesEditsUncommitted(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", `test "$(cat work.txt)" = edited`)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Edit work.txt.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, editOnlyWorker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(done)
	if res.Status != "done" || res.Branch != taskBranch(task, 1) {
		t.Errorf("worker result = %+v, want done on the runner's branch %s", res, taskBranch(task, 1))
	}
	if remoteBranchCommit(t, remote, taskBranch(task, 1)) == "" {
		t.Fatalf("branch %s was never pushed to the remote", taskBranch(task, 1))
	}
	clone := t.TempDir()
	git(t, "", "clone", "-q", "--branch", taskBranch(task, 1), remote, clone)
	if data, err := os.ReadFile(filepath.Join(clone, "work.txt")); err != nil || string(data) != "edited\n" {
		t.Errorf("the pushed branch does not hold the uncommitted edit: %q (%v)", data, err)
	}
	if check := e.checkResult(done); check.ExitCode != 0 || check.TimedOut {
		t.Errorf("check = %+v, want a pass on the runner's commit", check)
	}
	if res.Summary != "edited work.txt" {
		t.Errorf("done summary changed: %q", res.Summary)
	}
	if branch := fmt.Sprintf("%s-salvage-%d", taskBranch(task, 1), job); remoteBranchCommit(t, remote, branch) != "" {
		t.Error("a done run pushed a salvage branch")
	}
	e.assertNoWorktrees()
}

func TestRunnerNoResultBlock(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Do something.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, noResultWorker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(done)
	if res.Status != "failed" || res.Reason != reasonNoResult {
		t.Errorf("worker result = %+v, want failed/no-result (§5.4)", res)
	}
	if !strings.Contains(res.Summary, "trust me") {
		t.Errorf("the no-result summary should name what the worker said: %+v", res)
	}
	if branches := git(t, "", "ls-remote", "--heads", remote); strings.Count(branches, "\n") != 1 || !strings.Contains(branches, "refs/heads/main\n") {
		t.Errorf("a no-result run without changes pushed a branch: %s", branches)
	}
	e.assertNoWorktrees()
}

func TestRunnerSalvagesFailedWork(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		worker     string
		status     string
		reason     string
		existing   bool
		pushed     bool
		rejectPush bool
		wantSaved  bool
	}{
		{name: "no result with edits", worker: "echo edited > work.txt\n" + noResultWorker, status: statusFailed, reason: reasonNoResult, wantSaved: true},
		{name: "no result with commits", worker: "echo edited > work.txt\ngit add -A\ngit commit -qm work\n" + noResultWorker, status: statusFailed, reason: reasonNoResult, existing: true, wantSaved: true},
		{name: "failed with edits", worker: "echo edited > work.txt\n" + fakeResultScript(`{"status":"failed","summary":"unfinished"}`), status: statusFailed, existing: true, wantSaved: true},
		{name: "no result on existing branch without changes", worker: noResultWorker, status: statusFailed, reason: reasonNoResult, existing: true},
		{name: "no result already pushed", worker: "echo edited > work.txt\ngit add -A\ngit commit -qm work\ngit push -q __REMOTE__ HEAD:refs/heads/__BRANCH__\n" + noResultWorker, status: statusFailed, reason: reasonNoResult, pushed: true},
		{name: "needs help with edits", worker: "echo committed > committed.txt\ngit add committed.txt\ngit commit -qm work\necho edited > work.txt\n" + fakeResultScript(`{"status":"needs_help","summary":"waiting","question":"what next?"}`), status: statusNeedsHelp, existing: true, wantSaved: true},
		{name: "salvage push rejected", worker: "echo edited > work.txt\n" + noResultWorker, status: statusFailed, reason: reasonNoResult, existing: true, rejectPush: true},
		{name: "needs help salvage rejected", worker: "echo edited > work.txt\n" + fakeResultScript(`{"status":"needs_help","summary":"waiting","question":"what next?"}`), status: statusNeedsHelp, existing: true, rejectPush: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			remote := newRemote(t)
			e := newTestEnv(t, engine.Config{})
			e.seedProject(remote)
			task := e.seedTask("", "exit 99") // failed runs never run the check
			branch := taskBranch(task, 1)
			var before string
			if tt.existing {
				git(t, "", "--git-dir", strings.TrimPrefix(remote, "file://"), "branch", branch, "main")
				before = remoteBranchCommit(t, remote, branch)
			}
			if tt.rejectPush {
				hook := filepath.Join(strings.TrimPrefix(remote, "file://"), "hooks", "pre-receive")
				if err := writeExecutable(hook, []byte("#!/bin/sh\nexit 1\n")); err != nil {
					t.Fatal(err)
				}
			}
			job := e.submitWork(task, "Edit work.txt.")
			// A worker's own push goes by URL: its origin refuses pushes (§5.7).
			worker := strings.NewReplacer("__REMOTE__", remote, "__BRANCH__", branch).Replace(tt.worker)
			p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
			defer p.stop(t)
			done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
			res := e.workerResult(done)
			if res.Status != tt.status || res.Reason != tt.reason {
				t.Errorf("result = %+v, want %s/%s", res, tt.status, tt.reason)
			}
			if len(done.CheckResult) != 0 {
				t.Errorf("the failed run ran a check: %s", done.CheckResult)
			}
			salvage := fmt.Sprintf("%s-salvage-%d", branch, job)
			if tt.status == statusNeedsHelp {
				if tt.wantSaved && (res.SalvageBranch != salvage || res.SalvageGuardRefused || res.SalvageFailed) {
					t.Errorf("question salvage outcome = %+v, want a clean save on %s", res, salvage)
				}
				if tt.rejectPush {
					if !res.SalvageFailed || res.SalvageBranch != "" || !strings.Contains(res.Summary, "the edits were not saved") {
						t.Errorf("rejected question salvage = %+v, want a structured failure saying the edits were not saved", res)
					}
					if got := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'task_needs_help' AND task_id = ?", task); got != 1 {
						t.Errorf("the question reached the foreman %d times, want once", got)
					}
				}
			}
			if got := remoteBranchCommit(t, remote, salvage); (got != "") != tt.wantSaved {
				t.Fatalf("salvage branch commit = %q, want saved=%v", got, tt.wantSaved)
			}
			if tt.wantSaved {
				if !strings.HasSuffix(res.Summary, "edits saved on branch "+salvage) {
					t.Errorf("summary does not name the salvage branch: %q", res.Summary)
				}
				clone := t.TempDir()
				git(t, "", "clone", "-q", "--branch", salvage, remote, clone)
				if data, err := os.ReadFile(filepath.Join(clone, "work.txt")); err != nil || string(data) != "edited\n" {
					t.Errorf("salvage lost the worker's edit: %q (%v)", data, err)
				}
				if tt.status == statusNeedsHelp {
					if data, err := os.ReadFile(filepath.Join(clone, "committed.txt")); err != nil || string(data) != "committed\n" {
						t.Errorf("salvage lost the worker's own commit: %q (%v)", data, err)
					}
					if got := git(t, clone, "log", "--format=%s", "-2"); !strings.Contains(got, "work\n") {
						t.Errorf("salvage history = %q, want the worker's own commit", got)
					}
				}
			} else if tt.rejectPush {
				if !strings.Contains(res.Summary, "edits could not be saved on branch "+salvage) ||
					(tt.reason == reasonNoResult && !strings.Contains(res.Summary, "trust me")) {
					t.Errorf("summary does not retain the failure and rejected salvage: %q", res.Summary)
				}
			} else if strings.Contains(res.Summary, "edits saved") {
				t.Errorf("summary claims a salvage with no work saved: %q", res.Summary)
			}
			if tt.pushed {
				if remoteBranchCommit(t, remote, branch) == "" {
					t.Error("the worker did not push its work")
				}
			} else if got := remoteBranchCommit(t, remote, branch); got != before {
				t.Errorf("salvage moved the task's remote branch from %q to %q", before, got)
			}
			if res.Branch != "" {
				t.Errorf("salvage became the task's result branch: %q", res.Branch)
			}
			e.assertNoWorktrees()
		})
	}
}

func TestRunnerCheckFailed(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "echo check-boom; exit 3")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	// A failed check makes the job's outcome check_failed, not done
	// (§5.5).
	res := e.workerResult(done)
	if res.Status != statusCheckFail {
		t.Errorf("worker result = %+v, want status %q", res, statusCheckFail)
	}
	check := e.checkResult(done)
	if check.ExitCode != 3 || !strings.Contains(check.Output, "check-boom") {
		t.Errorf("check result = %+v, want exit 3 with the output kept", check)
	}
	if _, ok := e.artifacts(job)["check_log"]; !ok {
		t.Error("a failed check left no check log artifact")
	}
	e.assertNoWorktrees()
}

func TestRunnerHeartbeatCancelledKillsWorker(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Take your time.", "", ""))
	markers := markerDir(t)

	p := e.startRunner(writeWorkerScript(t, slowWorker), 100*time.Millisecond)
	defer p.stop(t)

	e.waitUntil("the worker to start", func() bool {
		_, err := os.Stat(filepath.Join(markers, "started"))
		return err == nil
	})
	e.cancelJob(job)
	e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "cancelled" })

	// The runner gave the job up — its worktree came down — and with it
	// the worker's process group (§12.3): the run never reached its end.
	e.assertNoWorktrees()
	if _, err := os.Stat(filepath.Join(markers, "finished")); err == nil {
		t.Fatal("the cancelled worker ran to the end; it was not killed")
	}
	// And nothing was completed for it.
	if len(e.artifacts(job)) != 0 {
		t.Errorf("a cancelled run delivered artifacts: %v", e.artifacts(job))
	}
}

func TestRunnerLeaseLostMidRun(t *testing.T) {
	remote := newRemote(t)
	// The lease lapses while our runner's worker runs, a second runner
	// takes the job over, and our runner's next heartbeat answers lost
	// (§12.3). Nothing in it turns on the host's speed. The engine's
	// clock is real and the lease short, but our runner's clock is the
	// test's (§5.6): its beats fire when the test advances the clock,
	// never on their own, so the lapsed lease stays lapsed until r2's
	// long poll takes it — there is no window between a lapse and the
	// next beat for r2 to hit. And the worker is gatedWorker: it cannot
	// run to its end while the test waits, however long that takes.
	e := newTestEnv(t, engine.Config{LeaseTTL: 2 * time.Second})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Take your time.", "", ""))
	markers := markerDir(t)

	clk := newManualClock()
	const beat = 3 * time.Second
	p := e.startRunner(writeWorkerScript(t, gatedWorker), beat, func(c *Config) { c.Clock = clk.Clock() })
	defer p.stop(t)

	e.waitUntil("the worker to start", func() bool { return markerHoldsPID(markers, "started") })
	worker := readMarkerPID(t, markers, "started")

	// The second runner long-polls until the lapse hands it the job.
	r2 := api.NewClient(e.socket, e.secrets["r2"])
	if err := r2.Register(e.ctx, nil, 0); err != nil {
		t.Fatalf("register r2: %v", err)
	}
	grant, err := r2.Lease(e.ctx, 30*time.Second, nil, nil)
	if err != nil || grant == nil {
		t.Fatalf("r2 never took over the job: grant=%v err=%v", grant, err)
	}
	if grant.JobID != job {
		t.Fatalf("r2 leased job %d, want %d", grant.JobID, job)
	}

	// r2 holds the lease it took, beat until the assertions are done.
	// Left alone it would lapse like our runner's did, the job would go
	// back into the queue, and our runner — its worker killed and its
	// worktree down — polls again at once and leases the job a third
	// time: a second run of the worker, in the same worktree, leaving
	// the same markers as the first. Re-leasing a job whose lease was
	// lost is the engine's design (§12.3); the hold keeps it out of
	// this test, so every assertion below is about the run whose lease
	// was lost, never a later one.
	ans, _, err := r2.Heartbeat(e.ctx, job, grant.LeaseID, api.Progress{})
	if err != nil || ans != engine.AnsOK {
		t.Fatalf("r2's first beat on the lease it took: answer=%s err=%v, want ok", ans, err)
	}
	stopHold := holdLease(e.ctx, r2, job, grant.LeaseID, e.eng.LeaseTTL()/4)
	t.Cleanup(func() { _ = stopHold() })

	// Our runner's next beat learns of the takeover.
	clk.Advance(beat)

	// It kills its worker — a gated one, so a group that is gone was
	// killed — takes the worktree down, and never completes.
	e.assertNoWorktrees()
	e.waitUntil("the worker's process group to be gone", func() bool { return testsupport.GroupGone(worker) })
	if _, err := os.Stat(filepath.Join(markers, "finished")); err == nil {
		t.Fatal("the worker whose lease was lost ran to the end; it was not killed")
	}
	if err := stopHold(); err != nil {
		t.Fatalf("the beat holding r2's lease failed: %v", err)
	}
	if got := e.int64Of("SELECT attempts FROM jobs WHERE id = ?", job); got != 2 {
		t.Errorf("the job was leased %d times, want twice — by our runner and by r2; a third lease ran the worker again", got)
	}
	e.cancelJob(job)
	final := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "cancelled" })
	if len(final.Result) != 0 {
		t.Errorf("the runner that lost the lease delivered a result: %s", final.Result)
	}
	if len(e.artifacts(job)) != 0 {
		t.Errorf("the run that lost its lease delivered artifacts: %v", e.artifacts(job))
	}
}

func TestRunnerRejectsRepoWithoutURL(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject("") // a project with no repo URL
	task := e.seedTask("", "true")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Anything.", "", ""))
	markers := markerDir(t)

	p := e.startRunner(writeWorkerScript(t, slowWorker), 100*time.Millisecond)
	defer p.stop(t)

	failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	if msg := e.errorResult(failed); !strings.Contains(msg, "no repo URL") {
		t.Errorf("failure = %q, want it to name the missing repo URL", msg)
	}
	// The worker never ran (product §5 rule 6).
	if _, err := os.Stat(filepath.Join(markers, "started")); err == nil {
		t.Error("the worker ran for a task with no repo URL")
	}
	e.assertNoWorktrees()
}

// sessionDirWorker plays the author across a work job and the fix round
// that resumes it, recording where each round ran and what it resumed:
// the fake adapter hands the resume session id to the script through
// BRIGADA_FAKE_RESUME, empty on the fresh first round.
var sessionDirWorker = `
cat > /dev/null
pwd > "$BRIGADA_TEST_MARKERS/pwd.$BRIGADA_FAKE_RESUME"
echo "$BRIGADA_FAKE_RESUME" > "$BRIGADA_TEST_MARKERS/resume.$BRIGADA_FAKE_RESUME"
echo '{"type":"system_init","session_id":"sess-42"}'
echo '{"type":"tool_start","name":"Edit"}'
if [ -n "$BRIGADA_FAKE_RESUME" ]; then echo fixed > work.txt; else echo hello > work.txt; fi
echo '{"type":"tool_end","name":"Edit"}'
` + fakeResultScript(`{"status":"done","summary":"round done"}`)

// TestRunnerFixRoundRunsInTheWorkJobsDirectory covers the session-stable
// worktree path end to end (§5.1, §3): a failed check queues a fix round
// that resumes the author's session, and the round runs in the same
// directory the work job started it in — the directory a harness session
// is tied to (issue #42: opencode resumes only where the session was
// created).
func TestRunnerFixRoundRunsInTheWorkJobsDirectory(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	// The check fails the work round's hello and passes the fix round's
	// fixed, so the fix round is queued and runs to its own done.
	task := e.seedTask("", `test "$(cat work.txt)" = fixed`)
	work := e.submitWork(task, prompt.ComposeWorkerPrompt("Write work.txt.", "", ""))

	p := e.startRunner(writeWorkerScript(t, sessionDirWorker), 100*time.Millisecond)
	defer p.stop(t)

	e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	fix := e.int64Of("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix'", task)
	if fix == 0 {
		t.Fatal("the failed check queued no fix round")
	}
	e.waitJob(fix, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if resume := strings.Join(markerLines(t, markers, "resume.sess-42"), ""); resume != "sess-42" {
		t.Fatalf("the fix round resumed %q, want the work round's sess-42", resume)
	}
	first := strings.Join(markerLines(t, markers, "pwd."), "")
	resumed := strings.Join(markerLines(t, markers, "pwd.sess-42"), "")
	if first == "" || resumed != first {
		t.Fatalf("the fix round ran in %q, want the work job's %q", resumed, first)
	}
	if want := filepath.Join(e.stateDir, "worktrees", fmt.Sprintf("task-%d-author-s0", task)); resumed != want {
		t.Errorf("the session's directory = %q, want the task's path %q", resumed, want)
	}
	e.assertNoWorktrees()
}

// assertRegistration verifies the advertisement was persisted (§5.1):
// one agents row for the runner, keyed by runner, adapter and model.
func (e *testEnv) assertRegistration() {
	e.t.Helper()
	var adapterName, harness, model, family, account, classes string
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT a.adapter, a.harness, a.model, a.family, a.account, a.classes
			FROM agents a JOIN runners r ON r.id = a.runner_id WHERE r.name = 'r1'`).Scan(
			&adapterName, &harness, &model, &family, &account, &classes)
	})
	if err != nil {
		e.t.Fatalf("read the registered agent: %v", err)
	}
	if adapterName != "fake" || harness != "fake" || model != "fake-1" ||
		family != "testfam" || account != "acct-1" || !strings.Contains(classes, "implement") {
		e.t.Errorf("registered agent = %s/%s/%s %s %s %s, want the fake advertisement",
			adapterName, harness, model, family, account, classes)
	}
}

// TestRunnerStderrOnlyFailure covers the stderr pipeline (§5.2): a CLI
// that reports its failure only on stderr — here a resume that cannot
// be found, printed before any JSON — still fails the run as that
// error, and the line rides the uploaded transcript.
func TestRunnerStderrOnlyFailure(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Do something.", "", ""))
	markerDir(t)

	worker := `
cat > /dev/null
echo "error: resume session sess-gone not found" >&2
exit 1
`
	p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
	defer p.stop(t)

	failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	msg := e.errorResult(failed)
	if !strings.Contains(msg, "resume_failed") || !strings.Contains(msg, "not found") {
		t.Errorf("failure = %q, want the stderr-only resume failure named", msg)
	}

	// The transcript carries the stderr line, tagged as such (§9).
	arts := e.artifacts(job)
	a, ok := arts["transcript"]
	if !ok {
		t.Fatalf("no transcript artifact for job %d (have %v)", job, arts)
	}
	data, err := os.ReadFile(a.Path)
	if err != nil {
		t.Fatalf("read the transcript artifact: %v", err)
	}
	if !strings.Contains(string(data), "stderr: error: resume session sess-gone not found") {
		t.Errorf("the transcript does not carry the stderr line:\n%s", data)
	}
	e.assertNoWorktrees()
}

// TestRunnerStderrErrorWeighsAgainstTheExit covers the weighing (§5.2,
// §5.6): stderr carries the CLI's warnings beside its failures, so an
// error sorted from it fails the run only when the CLI did not end
// clean — a warning beside a good result never does.
func TestRunnerStderrErrorWeighsAgainstTheExit(t *testing.T) {
	t.Parallel()
	t.Run("an error beside a clean exit and a good result", func(t *testing.T) {
		remote := newRemote(t)
		e := newTestEnv(t, engine.Config{})
		e.seedProject(remote)
		task := e.seedTask("", `test "$(cat work.txt)" = hello`)
		job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
		markerDir(t)

		worker := `
cat > /dev/null
echo '{"type":"error","kind":"auth","message":"MCP server github requires authentication"}' >&2
echo hello > work.txt
git add -A
git commit -qm 'fake work: add work.txt'
printf '{"type":"result","text":"done amid warnings: {\\"status\\":\\"done\\",\\"summary\\":\\"added work.txt\\"}"}\n'
`
		p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
		defer p.stop(t)

		done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
		res := e.workerResult(done)
		if res.Status != "done" {
			t.Errorf("worker result = %+v, want done: the stderr warning must not fail a clean run", res)
		}
		e.assertNoWorktrees()
	})
	t.Run("an error against a non-zero exit", func(t *testing.T) {
		remote := newRemote(t)
		e := newTestEnv(t, engine.Config{})
		e.seedProject(remote)
		task := e.seedTask("", "true")
		job := e.submitWork(task, prompt.ComposeWorkerPrompt("Do something.", "", ""))
		markerDir(t)

		worker := `
cat > /dev/null
echo '{"type":"error","kind":"auth","message":"invalid API key provided"}' >&2
exit 1
`
		p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
		defer p.stop(t)

		failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
		msg := e.errorResult(failed)
		if !strings.Contains(msg, "auth") || !strings.Contains(msg, "invalid API key") {
			t.Errorf("failure = %q, want the stderr error against the non-clean exit", msg)
		}
		e.assertNoWorktrees()
	})
}

// TestRunnerHistoryEndToEnd is the whole story on one page (§9): a fake
// worker run uploads its transcript and check log as artifacts —
// content-addressed on the engine's own disk — and the history reads
// the job's timeline: events and messages merged, oldest first.
func TestRunnerHistoryEndToEnd(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	// The fixture has one agent: review.family=require keeps its reviews
	// parked as the asserted story says (issue #126).
	e := newTestEnv(t, engine.Config{Review: engine.ReviewConfig{Family: engine.ReviewFamilyRequire}})
	e.seedProject(remote)
	task := e.seedTask("", `test "$(cat work.txt)" = hello`)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt with hello in it.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond)
	defer p.stop(t)

	e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })

	// The artifacts live in the engine's data directory, addressed by
	// their content.
	arts := e.artifacts(job)
	for _, kind := range []string{"transcript", "check_log"} {
		a, ok := arts[kind]
		if !ok {
			t.Fatalf("no %s artifact for job %d (have %v)", kind, job, arts)
		}
		if !strings.Contains(a.Path, filepath.Join("artifacts", a.SHA256[:2], a.SHA256)) {
			t.Errorf("the %s artifact's path = %q, want the content-addressed layout", kind, a.Path)
		}
		if _, err := os.Stat(a.Path); err != nil {
			t.Errorf("the %s blob is not on the engine's disk: %v", kind, err)
		}
	}
	transcriptID := e.int64Of("SELECT id FROM artifacts WHERE job_id = ? AND kind = 'transcript'", job)
	if got := e.int64Of("SELECT COALESCE(transcript_id, 0) FROM jobs WHERE id = ?", job); got != transcriptID {
		t.Errorf("the job's transcript ref = %d, want the uploaded artifact %d", got, transcriptID)
	}

	// The history shows the job's whole timeline, oldest first: the run
	// itself, then the review the completion queued (§7) — its created
	// event names the review job, not the work job's id.
	var page struct {
		Items []struct {
			Type    string `json:"type"`
			Kind    string `json:"kind"`
			JobID   int64  `json:"job_id"`
			Author  string `json:"author"`
			Content string `json:"content"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	e.doJSON(http.MethodGet, fmt.Sprintf("/v1/history?task=%d&limit=50", task), "root", "", &page)
	var story []string
	for _, it := range page.Items {
		story = append(story, it.Type+":"+it.Kind)
	}
	want := []string{
		"event:job_created", "message:task_spec",
		"event:job_leased", "event:job_agent_picked", "event:task_running",
		"event:job_completed", "event:task_reviewing", "event:job_created",
		// The fixture has one agent: the review has no reviewer of another family.
		"event:review_unservable",
		"message:worker_result", "message:task_spec",
	}
	if strings.Join(story, " ") != strings.Join(want, " ") {
		t.Errorf("the task's timeline:\n got %v\nwant %v", story, want)
	}
	reviewJob := e.int64Of("SELECT id FROM jobs WHERE task_id = ? AND kind = 'review'", task)
	for _, it := range page.Items {
		if it.JobID != 0 && it.JobID != job && it.JobID != reviewJob {
			t.Errorf("item %s names job %d, want %d or its review %d", it.Kind, it.JobID, job, reviewJob)
		}
	}
	if len(page.Items) < 2 || page.Items[1].Author != "engine" || page.Items[1].Content != "the task spec" {
		t.Errorf("the task_spec message = %+v, want the seeded spec from the engine", page.Items[1])
	}
	// The worker's own words are in the story: the done block of §5.4.
	var workerResult string
	var haveWorkerResult bool
	for _, it := range page.Items {
		if it.Kind == "worker_result" {
			workerResult, haveWorkerResult = it.Content, it.Author == "worker"
		}
	}
	if !haveWorkerResult || !strings.Contains(workerResult, `"status":"done"`) {
		t.Errorf("the worker_result message = %q (%t), want the worker's done block", workerResult, haveWorkerResult)
	}

	// The artifacts endpoint streams the blob the path names.
	transcript := e.get("/v1/artifacts/"+fmt.Sprint(transcriptID), "root")
	if !strings.Contains(string(transcript), "sess-42") {
		t.Errorf("the streamed transcript does not carry the session event:\n%s", transcript)
	}
}

// retroE2EWorker plays every agent of TestRetroEndToEnd, told apart by
// the prompt's own words: the retro's reviewer (the retro review
// contract) approves; the retro's worker (the retro worker contract)
// adds a rule to the worker's role file and a docs skill and ends done;
// any other worker asks for help, which flags its task (§14.1). Each
// retro prompt is kept in a marker file for the test to read.
var retroE2EWorker = `
prompt=$(cat)
M="$BRIGADA_TEST_MARKERS"
case "$prompt" in
*"This change is a retro's"*)
	printf '%s' "$prompt" > "$M/retro-review-prompt"
	` + reviewApproveResult + `
	;;
*"This task is a retro:"*)
	printf '%s' "$prompt" > "$M/retro-work-prompt"
	printf 'a rule\nread docs/index.md before you edit a doc\n' > .brigada/instructions/worker.md
	mkdir -p kit/skills/docs
	printf -- '---\nname: docs\ndescription: change the docs\n---\nstart from docs/index.md\n' > kit/skills/docs/SKILL.md
	git add -A
	git commit -qm 'retro: point workers at the docs index'
	br=$(git rev-parse --abbrev-ref HEAD)
	printf '{"type":"result","text":"changed: {\\"status\\":\\"done\\",\\"summary\\":\\"pointed workers at the docs index\\",\\"commit_message\\":\\"feat: work\\",\\"branch\\":\\"%s\\"}"}\n' "$br"
	;;
*)
	` + fakeResultScript(`{"status":"needs_help","question":"where is the docs index kept?"}`) + `
	;;
esac
`

// TestRetroEndToEnd walks one retro through the real engine and runner
// (§14): two tasks flagged by their needs_help settle and their plan's
// close makes the offer; the one-task retro plan binds it; the retro's
// work job carries the evidence, passes the scope check and the project's
// check, is approved by a reviewer reading the retro's contract, lands
// and is published, and the engine applies its texts, which the next
// created task resolves. An import from a working copy without the
// retro's commit then changes nothing and says behind retro.
func TestRetroEndToEnd(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	canon, err := engine.Canonicalize(remote)
	if err != nil {
		t.Fatal(err)
	}
	const roleFile, oldRule = ".brigada/instructions/worker.md", "a rule\n"
	const newRule = "a rule\nread docs/index.md before you edit a doc\n"
	projectYAML := []byte("schema: 1\nrepo: " + canon + "\n" +
		"default_check: test -s .brigada/instructions/worker.md\ngate_push: auto\nretro_min_tasks: 2\n" +
		"skills_dir: kit/skills\ninstructions:\n  worker: " + roleFile + "\n")
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	for f, text := range map[string]string{roleFile: oldRule, engine.ProjectConfigPath: string(projectYAML)} {
		full := filepath.Join(scratch, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=seed", "-c", "user.email=seed@brigada.invalid", "commit", "-qm", "the project's texts")
	git(t, scratch, "push", "-q", "origin", "main")
	configured := strings.TrimSpace(git(t, scratch, "rev-parse", "HEAD"))

	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	client := api.NewClient(e.socket, e.secrets["root"])
	roles := map[string]string{engine.RoleWorker: oldRule}
	if _, err := client.ImportProjectConfigRetro(e.ctx, remote, projectYAML, nil, roles, &[]engine.Skill{}, true, nil); err != nil {
		t.Fatalf("the first import: %v", err)
	}
	p := e.startLandRunner(t, retroE2EWorker)
	stopped := false
	defer func() {
		if !stopped {
			p.stop(t)
		}
	}()

	// Two tasks ask for help, are retired, and their plan's close makes
	// the offer over both.
	flagged, err := e.eng.CreatePlan(e.ctx, e.project, "the flagged work", []engine.PlanTask{
		{Title: "flagged one", Spec: "edit the docs"},
		{Title: "flagged two", Spec: "edit the docs again"},
	})
	if err != nil {
		t.Fatalf("create the flagged plan: %v", err)
	}
	var ids []int64
	for _, ct := range flagged.Tasks {
		ids = append(ids, ct.TaskID)
		e.waitUntil(fmt.Sprintf("task %d to ask for help", ct.TaskID), func() bool {
			return e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'task_needs_help' AND task_id = ?", ct.TaskID) > 0
		})
	}
	if _, err := e.eng.Retire(e.ctx, e.project, ids, "the docs index is missing", "user"); err != nil {
		t.Fatalf("retire the flagged tasks: %v", err)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'retro_offered' AND project_id = ?", e.project); n != 1 {
		t.Fatalf("retro_offered events = %d, want the flagged plan's close to make one", n)
	}
	offer := e.strOf("SELECT tasks FROM retro_offers WHERE project_id = ? AND retro_task_id IS NULL AND lapsed_at IS NULL", e.project)
	for _, id := range ids {
		if !strings.Contains(offer, fmt.Sprintf(`"task_id":%d`, id)) {
			t.Errorf("the open offer %s lacks flagged task %d", offer, id)
		}
	}

	// The foreman's answer: a one-task retro plan, which binds the offer.
	retroPlan, err := e.eng.CreatePlan(e.ctx, e.project, "retro", []engine.PlanTask{{Spec: "look at why the workers keep asking for the docs index", Retro: true}})
	if err != nil {
		t.Fatalf("create the retro plan: %v", err)
	}
	retro, work := retroPlan.Tasks[0].TaskID, retroPlan.Tasks[0].JobID
	if got := e.int64Of("SELECT COALESCE(retro_task_id, 0) FROM retro_offers WHERE project_id = ?", e.project); got != retro {
		t.Fatalf("the offer is bound to %d, want the retro task %d", got, retro)
	}

	// The work: the evidence in its prompt, the scope check's pass ahead of
	// the project's check.
	done := e.waitJob(work, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if res, check := e.workerResult(done), e.checkResult(done); res.Status != statusDone || check.Failed() || !strings.HasPrefix(check.Output, scopePassed) {
		t.Fatalf("the retro's work = %+v, check %+v; want done past the scope check", res, check)
	}
	workPrompt, err := os.ReadFile(filepath.Join(markers, "retro-work-prompt"))
	if err != nil {
		t.Fatalf("the retro's work prompt: %v", err)
	}
	for _, want := range []string{"flagged one", "flagged two", "where is the docs index kept?", roleFile, "kit/skills/*/SKILL.md"} {
		if !strings.Contains(string(workPrompt), want) {
			t.Errorf("the retro's work prompt lacks %q", want)
		}
	}

	// The review, the landing and its publication.
	commit := e.waitLanding(retro, "pushed")
	e.waitTaskState(retro, "done")
	reviewPrompt, err := os.ReadFile(filepath.Join(markers, "retro-review-prompt"))
	if err != nil || !strings.Contains(string(reviewPrompt), "where is the docs index kept?") {
		t.Errorf("the retro's review prompt (err %v) lacks the evidence:\n%s", err, reviewPrompt)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("remote main = %s, want the retro's landing %s", got, commit)
	}

	// The application: the texts stored with the source retro and the
	// landed commit, recorded once, and named by the retro plan's done.
	e.waitUntil("the retro's texts to be applied", func() bool {
		return e.strOf("SELECT source FROM role_instructions WHERE project_id = ? AND role = 'worker'", e.project) == engine.SourceRetro
	})
	if text, at := e.strOf("SELECT text FROM role_instructions WHERE project_id = ? AND role = 'worker'", e.project),
		e.strOf("SELECT retro_commit FROM role_instructions WHERE project_id = ? AND role = 'worker'", e.project); text != newRule || at != commit {
		t.Errorf("the worker's text = %q at %q, want the retro's %q at %s", text, at, newRule, commit)
	}
	if src := e.strOf("SELECT source || ' ' || retro_commit FROM skills WHERE project_id = ? AND name = 'docs'", e.project); src != engine.SourceRetro+" "+commit {
		t.Errorf("the docs skill = %q, want the retro's at %s", src, commit)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'retro_applied' AND project_id = ?", e.project); n != 1 {
		t.Errorf("retro_applied events = %d, want one", n)
	}
	if got := e.strOf("SELECT COALESCE(applied_commit, '') FROM retro_offers WHERE retro_task_id = ?", retro); got != commit {
		t.Errorf("the offer's applied commit = %q, want %s", got, commit)
	}
	e.waitUntil("the retro plan's done", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'plan_done' AND project_id = ? AND payload LIKE '%kit/skills/docs/SKILL.md%'", e.project) == 1
	})
	p.stop(t)
	stopped = true

	// The next created task resolves the applied texts.
	next, err := e.eng.CreatePlan(e.ctx, e.project, "next", []engine.PlanTask{{Title: "next", Spec: "edit the docs", Skills: []string{"docs"}}})
	if err != nil {
		t.Fatalf("create the next plan: %v", err)
	}
	nextTask := next.Tasks[0].TaskID
	if got := e.strOf("SELECT instructions FROM tasks WHERE id = ?", nextTask); got != newRule {
		t.Errorf("the next task's instructions = %q, want the retro's %q", got, newRule)
	}
	if got := e.strOf("SELECT skills FROM tasks WHERE id = ?", nextTask); !strings.Contains(got, "start from docs/index.md") {
		t.Errorf("the next task's skills = %q, want the retro's docs skill", got)
	}

	// A working copy without the retro's commit still holds the replaced
	// text and no docs skill: its import changes nothing and says behind
	// retro for both.
	behind := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, behind)
	git(t, behind, "checkout", "-q", configured)
	text, err := os.ReadFile(filepath.Join(behind, filepath.FromSlash(roleFile)))
	if err != nil {
		t.Fatal(err)
	}
	has := exec.Command("git", "merge-base", "--is-ancestor", commit, "HEAD")
	has.Dir = behind
	anc := engine.RetroAncestors{commit: has.Run() == nil}
	if anc.Has(commit) {
		t.Fatalf("the behind working copy has the retro's commit %s", commit)
	}
	res, err := client.ImportProjectConfigRetro(e.ctx, remote, projectYAML, nil,
		map[string]string{engine.RoleWorker: string(text)}, &[]engine.Skill{}, false, anc)
	if err != nil {
		t.Fatalf("the import behind the retro: %v", err)
	}
	var got []string
	for _, b := range res.Behind {
		got = append(got, b.Key+"@"+b.Commit)
	}
	if want := []string{"instructions.worker@" + commit, "skill.docs@" + commit}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("behind = %v, want %v", got, want)
	}
	if text := e.strOf("SELECT text FROM role_instructions WHERE project_id = ? AND role = 'worker'", e.project); text != newRule {
		t.Errorf("the worker's text after the import behind = %q, want the retro's kept", text)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM skills WHERE project_id = ? AND name = 'docs' AND source = 'retro'", e.project); n != 1 {
		t.Error("the import behind the retro dropped its docs skill")
	}
}

// TestRunnerLongCheckKeepsLease covers the fix for a check that
// outlives several lease TTLs: the heartbeats span the push, the check
// and the delivery, so a slow check does not lapse the lease and turn
// finished work into a lost answer (§12.3). The lease here is shorter
// than the check by design.
func TestRunnerLongCheckKeepsLease(t *testing.T) {
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{LeaseTTL: 400 * time.Millisecond})
	e.seedProject(remote)
	// A check that crosses several lease windows, then passes.
	task := e.seedTask("", "sleep 1.2 && echo check-ok")
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	res := e.workerResult(done)
	if res.Status != "done" {
		t.Errorf("worker result = %+v, want done: the lease lapsed during the check", res)
	}
	if check := e.checkResult(done); check.ExitCode != 0 || !strings.Contains(check.Output, "check-ok") {
		t.Errorf("check result = %+v, want the slow check to have run to its end", check)
	}
	e.assertNoWorktrees()
}

// TestRunnerCancelDuringCheckKillsCheck covers a cancel that lands
// while the runner itself is running the check (§5.5): the heartbeat
// answers cancelled, the check's process group is killed — not left to
// finish — and nothing is completed.
func TestRunnerCancelDuringCheckKillsCheck(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	check := `touch "$TEST_MARKERS_DIR/check-started" && sleep 5 && touch "$TEST_MARKERS_DIR/check-finished" && exit 0`
	task := e.seedTask("", check)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))

	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond)
	defer p.stop(t)

	// The worker finished; the runner is inside the check now.
	e.waitUntil("the check to start", func() bool {
		_, err := os.Stat(filepath.Join(markers, "check-started"))
		return err == nil
	})
	e.cancelJob(job)
	e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "cancelled" })

	// The check was killed with the run: it never reached its end, and
	// nothing was completed for the job.
	e.assertNoWorktrees()
	if _, err := os.Stat(filepath.Join(markers, "check-finished")); err == nil {
		t.Fatal("the cancelled check ran to the end; it was not killed")
	}
	final, err := e.eng.Job(e.ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Result) != 0 {
		t.Errorf("a run cancelled during its check delivered a result: %s", final.Result)
	}
	// The transcript the worker's session already earned stays (§9: it
	// is uploaded after every job); the check log of a killed check —
	// and any completion — must not join it.
	arts := e.artifacts(job)
	if _, ok := arts["transcript"]; !ok {
		t.Errorf("the cancelled run's transcript was not kept: %v", arts)
	}
	if _, ok := arts["check_log"]; ok {
		t.Errorf("the cancelled check delivered a log: %v", arts)
	}
}

// TestRunnerSurvivesSocketBlink covers the loop's answer to an engine
// that goes away and comes back: a registration or lease failure costs
// a backoff and a re-register, not the runner's life. The engine and
// its store live on; only the socket blinks, which is what a restart
// looks like from outside.
func TestRunnerSurvivesSocketBlink(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	markerDir(t)

	// The runner starts with the socket already down: its first
	// registration fails and must be retried, not returned.
	e.stopAPI()
	p := e.startRunner(writeWorkerScript(t, happyWorker), 100*time.Millisecond,
		func(c *Config) { c.BackoffMin, c.BackoffMax = 20*time.Millisecond, 100*time.Millisecond })
	defer p.stop(t)

	e.startAPI() // back within the first backoff window
	// Let the runner register and settle into an empty long-poll…
	time.Sleep(100 * time.Millisecond)
	// …then blink the socket mid-poll: the in-flight lease fails, the
	// next round re-registers (the engine may have a fresh store) and
	// polls again.
	e.stopAPI()
	time.Sleep(50 * time.Millisecond)
	e.startAPI()

	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if res := e.workerResult(done); res.Status != "done" {
		t.Errorf("worker result = %+v, want done after the blink", res)
	}
	e.assertNoWorktrees()
	// The runner loop is still alive: p.done has nothing to say.
	select {
	case err := <-p.done:
		t.Fatalf("the runner died on the blink: %v", err)
	default:
	}
}

// TestRunnerScrubsGitEnvFromWorker covers the credential boundary
// (§5.1): the variables the runner's own git credentials ride
// (GitEnv) reach the runner's pushes but never the worker's
// environment.
func TestRunnerScrubsGitEnvFromWorker(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	markers := markerDir(t)

	// The worker fails loudly if it ever sees the credential variable.
	worker := `
if [ "$BRIGADA_TEST_GITCRED" != "" ]; then
	echo leak > "$BRIGADA_TEST_MARKERS/leaked"
	exit 9
fi
cat > /dev/null
echo '{"type":"tool_start","name":"Edit"}'
echo scrubbed > work.txt
git add -A
git commit -qm 'fake work'
echo '{"type":"tool_end","name":"Edit"}'
br=$(git rev-parse --abbrev-ref HEAD)
printf '{"type":"result","text":"done: {\\"status\\":\\"done\\",\\"summary\\":\\"edited\\",\\"commit_message\\":\\"feat: work\\",\\"branch\\":\\"%s\\"}"}\n' "$br"
`
	p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond,
		func(c *Config) { c.GitEnv = []string{"BRIGADA_TEST_GITCRED=hush-hush"} })
	defer p.stop(t)

	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if res := e.workerResult(done); res.Status != "done" {
		t.Errorf("worker result = %+v, want done: the credential scrub broke the run", res)
	}
	if _, err := os.Stat(filepath.Join(markers, "leaked")); err == nil {
		t.Fatal("the runner's git credential variable reached the worker")
	}
	// The branch made it to the remote, so the runner's own git — with
	// the credential in its environment — kept working.
	if remoteBranchCommit(t, remote, taskBranch(task, 1)) == "" {
		t.Error("the branch was never pushed")
	}
	e.assertNoWorktrees()
}
