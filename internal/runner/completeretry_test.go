package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// The completion-retry tests (§12.3) cover a finished job's result
// outliving the engine's silence: while the engine does not answer, the
// completion is retried past the old three tries; once the engine has
// answered, one lease lifetime bounds the tries; and the engine's own
// idempotence keeps a retried result from applying twice. The e2e tests
// blink the test env's API away and back — what an engine restart looks
// like to a runner; the scripted tests stand a fake engine endpoint
// behind the client's transport and drive the runner's manual clock.

// count is how many of the runner log's lines held sub.
func (b *lockedBuffer) count(sub string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), sub)
}

// countResultLines counts the runs the worker's script recorded.
func countResultLines(t *testing.T, markers string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(markers, "runs"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "run")
}

// assertJobFinishedOnce proves the finished-job outcome end to end: the
// job ended done with its result stored, the task transitioned exactly
// once and the work never ran again (the review job the completion
// queues is the pipeline's own next step, not a re-run).
func assertJobFinishedOnce(t *testing.T, e *testEnv, job, task int64, markers string) {
	t.Helper()
	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if len(done.Result) == 0 {
		t.Fatalf("job %d ended done with no stored result", job)
	}
	if got := e.int64Of("SELECT COUNT(*) FROM events WHERE job_id = ? AND kind = 'job_completed'", job); got != 1 {
		t.Fatalf("job %d has %d job_completed events, want exactly one", job, got)
	}
	if got := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'work'", task); got != 1 {
		t.Fatalf("task %d has %d work jobs, want the one run alone", task, got)
	}
	if got := e.int64Of("SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = 'task_running'", task); got != 1 {
		t.Fatalf("task %d has %d task_running events, want the one transition", task, got)
	}
	if n := countResultLines(t, markers); n != 1 {
		t.Fatalf("the worker ran %d times, want exactly one", n)
	}
}

// waitCompleteFailures polls the runner's log until n completion tries
// have failed or the wait budget runs out: the engine stays away for at
// least that long, which is longer than the old three tries took.
func waitCompleteFailures(e *testEnv, log *lockedBuffer, n int) {
	e.waitUntil(fmt.Sprintf("%d failed completion tries logged", n), func() bool {
		return log.count("complete failed") >= n
	})
}

// outageWorker records its run and finishes with a done result that
// carries a real change, so the run ends where the delivery begins.
const outageWorker = `
echo run >> "$BRIGADA_TEST_MARKERS/runs"
echo '{"type":"system_init","session_id":"sess-outage"}'
echo '{"type":"assistant","text":"working"}'
br=$(git rev-parse --abbrev-ref HEAD)
echo work > work.txt
git add work.txt
git commit -qm 'work'
printf '%s\n' '{"type":"result","text":"{\"status\":\"done\",\"summary\":\"outlived the outage\"}"}'
`

// TestFinishedJobResultSurvivesEngineOutage: a finished job's result is
// no longer lost when the engine does not answer for a few seconds — the
// original report's case. The engine blinks away as the worker ends; the
// completion keeps failing past the old three tries; when the engine is
// back it takes the result once, the task transitions once and the job
// never runs again.
func TestFinishedJobResultSurvivesEngineOutage(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{LeaseTTL: time.Minute})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	markers := markerDir(t)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	var log lockedBuffer
	p := e.startRunner(writeWorkerScript(t, outageWorker), 250*time.Millisecond, func(cfg *Config) {
		cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	defer p.stop(t)

	// The engine goes unreachable just as the run ends: the worker has
	// started, so only the push, the check and the completion are left.
	e.waitUntil("the worker to start", func() bool { return countResultLines(t, markers) == 1 })
	e.stopAPI()
	waitCompleteFailures(e, &log, 6)
	e.startAPI()

	assertJobFinishedOnce(t, e, job, task, markers)
}

// TestCompleteResultTakenOnceAfterOutagePastTheLease: the engine stays
// away longer than the lease and comes back with nobody having leased
// the job again: the late result is still taken, once, and the task
// transitions exactly once.
func TestCompleteResultTakenOnceAfterOutagePastTheLease(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{LeaseTTL: 2 * time.Second})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	markers := markerDir(t)
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	var log lockedBuffer
	p := e.startRunner(writeWorkerScript(t, outageWorker), 250*time.Millisecond, func(cfg *Config) {
		cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	defer p.stop(t)

	e.waitUntil("the worker to start", func() bool { return countResultLines(t, markers) == 1 })
	e.stopAPI()
	// Six tries are ~5 s at the second-scale pause, past the 2 s lease:
	// the lease has lapsed long before the engine comes back.
	waitCompleteFailures(e, &log, 6)
	e.startAPI()

	assertJobFinishedOnce(t, e, job, task, markers)
}

// scriptEngine is a scripted engine endpoint for the delivery-retry
// tests: it counts the completion and heartbeat calls it serves and
// answers each from the test's func, which returns the status, the body
// and a transport error — a nil error with a 0 status is a connection
// failure, what the engine's silence looks like on the wire.
type scriptEngine struct {
	mu        sync.Mutex
	completes int
	beats     int
	complete  func(n int) (status int, body string, err error)
	beat      func(n int) (status int, body string, err error)
}

func (s *scriptEngine) client() *api.Client {
	return api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(req *http.Request) (*http.Response, error) {
		s.mu.Lock()
		var n int
		var fn func(int) (int, string, error)
		switch {
		case strings.HasSuffix(req.URL.Path, "/v1/runner/complete"):
			s.completes++
			n, fn = s.completes, s.complete
		case strings.HasSuffix(req.URL.Path, "/v1/runner/heartbeat"):
			s.beats++
			n, fn = s.beats, s.beat
		default:
			s.mu.Unlock()
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"error":"not scripted"}`)), Header: make(http.Header)}, nil
		}
		s.mu.Unlock()
		if fn == nil {
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":"unscripted call"}`)), Header: make(http.Header)}, nil
		}
		status, body, err := fn(n)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}, "runner-test-token")
}

func (s *scriptEngine) completeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.completes
}

func (s *scriptEngine) beatCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beats
}

// retryTestRun builds a run over the scripted engine: the grant's lease
// expires ttl after the run started, the manual clock stands at the
// grant's expiry minus the ttl, and the heartbeats beat once a second on
// it. kind names the job kind — a work job in one test, a land job in
// another, since land has no hard cap of its own.
func retryTestRun(t *testing.T, clk *manualClock, kind string, ttl time.Duration, eng *scriptEngine) *jobRun {
	t.Helper()
	t0 := clk.Now()
	cfg := &Config{
		StateDir:       t.TempDir(),
		HeartbeatEvery: time.Second,
		Clock:          clk.Clock(),
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r := &jobRun{cfg: cfg, client: eng.client(), grant: &api.JobGrant{
		JobID: 1, TaskID: 1, Kind: kind, LeaseID: "lease-1", LeaseExpiresAt: t0.Add(ttl),
	}}
	r.startedAt = t0
	return r
}

// transportError is what the engine's silence looks like to the client.
var transportError = errors.New("dial unix engine.sock: connection refused")

// retryResult waits out one complete call run to its answer.
type retryResult struct {
	ans engine.Answer
	err error
}

func runComplete(r *jobRun, ctx context.Context) chan retryResult {
	ch := make(chan retryResult, 1)
	go func() {
		ans, err := r.complete(ctx, api.Completion{Result: `{"status":"done"}`})
		ch <- retryResult{ans, err}
	}()
	return ch
}

// awaitComplete takes the complete call's result, failing after a
// generous budget: a shared host is slow, a hang is the failure.
func awaitComplete(t *testing.T, ch chan retryResult) retryResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(30 * time.Second):
		t.Fatal("complete did not end within 30s")
		return retryResult{}
	}
}

// driveClock advances the manual clock until stop closes, so a run's
// pause and heartbeat tickers fire while the test waits on answers.
func driveClock(clk *manualClock, stop chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		clk.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
}

// TestCompleteLostWhenAnotherLeaseTookTheJob: the engine stayed away
// past the lease and someone leased the job again before the result
// arrived — the late completion is answered lost, the tries end at once
// and nothing is delivered into the other runner's job.
func TestCompleteLostWhenAnotherLeaseTookTheJob(t *testing.T) {
	t.Parallel()
	clk := &manualClock{now: time.Now()}
	eng := &scriptEngine{
		complete: func(n int) (int, string, error) {
			if n == 1 {
				return 0, "", transportError // the engine is away
			}
			return 200, `{"answer":"lost"}`, nil // a new lease took the job
		},
		beat: func(n int) (int, string, error) {
			return 200, `{"answer":"ok","expires_at":` + jsonTime(clk.Now().Add(30*time.Second)) + `}`, nil
		},
	}
	r := retryTestRun(t, clk, "work", 30*time.Second, eng)
	stop := make(chan struct{})
	defer close(stop)
	go driveClock(clk, stop)
	res := awaitComplete(t, runComplete(r, context.Background()))
	if res.err != nil || res.ans != engine.AnsLost {
		t.Fatalf("complete = %q, %v; want lost, no error", res.ans, res.err)
	}
	if n := eng.completeCount(); n != 2 {
		t.Fatalf("the completion was tried %d times, want the failed try and the lost answer alone", n)
	}
}

// jsonTime renders t the way the engine's wire carries a time.
func jsonTime(t time.Time) string {
	b, _ := t.UTC().MarshalJSON()
	return string(b)
}

// TestCompleteAlreadyWhenTheAckWasLost: the engine took the result but
// its answer never arrived; the next try is answered already and the
// result is not applied twice. The engine is the real in-process one;
// the sabotage transport forwards the first completion — which applies
// — and then loses the response.
func TestCompleteAlreadyWhenTheAckWasLost(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	owner, err := e.eng.Register(e.ctx, "r1", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.eng.Lease(e.ctx, owner, []string{"fake"}, nil)
	if err != nil || g == nil {
		t.Fatalf("lease the work job = %+v, %v", g, err)
	}

	var mu sync.Mutex
	lost := false
	client := api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/v1/runner/complete") {
			rec := httptest.NewRecorder()
			e.handler.ServeHTTP(rec, req)
			return rec.Result(), nil
		}
		mu.Lock()
		lose := !lost
		lost = true
		mu.Unlock()
		rec := httptest.NewRecorder()
		e.handler.ServeHTTP(rec, req) // the engine takes the result
		if lose {
			return nil, errors.New("the answer was lost on the way back")
		}
		return rec.Result(), nil
	})}, e.secrets["r1"])

	cfg := &Config{StateDir: t.TempDir(), Clock: realClock(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r := &jobRun{cfg: cfg, client: client, grant: &api.JobGrant{
		JobID: g.JobID, TaskID: g.TaskID, Kind: "work", LeaseID: g.LeaseID, LeaseExpiresAt: g.LeaseExpiresAt,
	}}
	r.startedAt = time.Now()
	res := awaitComplete(t, runComplete(r, e.ctx))
	if res.err != nil || res.ans != engine.AnsAlready {
		t.Fatalf("complete = %q, %v; want already, no error", res.ans, res.err)
	}
	job := e.waitJob(g.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if len(job.Result) == 0 {
		t.Fatalf("job %d has no stored result", g.JobID)
	}
	if got := e.int64Of("SELECT COUNT(*) FROM events WHERE job_id = ? AND kind = 'job_completed'", g.JobID); got != 1 {
		t.Fatalf("job %d has %d job_completed events, want the one application", g.JobID, got)
	}
}

// TestCompleteDroppedWhenHeartbeatEndsHoldBetweenTries: a heartbeat
// answers lost while the completion waits out its pause between two
// tries — the tries end at once, before the next attempt. The real
// clock decouples the beat (50 ms) from the pause (a second), so the
// hold ends long before the pause does whatever the host's load.
func TestCompleteDroppedWhenHeartbeatEndsHoldBetweenTries(t *testing.T) {
	t.Parallel()
	eng := &scriptEngine{
		complete: func(n int) (int, string, error) { return 0, "", transportError },
		beat:     func(n int) (int, string, error) { return 200, `{"answer":"lost"}`, nil },
	}
	cfg := &Config{
		StateDir:       t.TempDir(),
		HeartbeatEvery: 50 * time.Millisecond,
		Clock:          realClock(),
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r := &jobRun{cfg: cfg, client: eng.client(), grant: &api.JobGrant{
		JobID: 1, TaskID: 1, Kind: "work", LeaseID: "lease-1", LeaseExpiresAt: time.Now().Add(30 * time.Second),
	}}
	r.startedAt = time.Now()
	runCtx, abort := context.WithCancel(context.Background())
	beatsDone := make(chan struct{})
	go r.heartbeats(runCtx, abort, beatsDone)
	t.Cleanup(func() {
		abort()
		<-beatsDone
	})
	ch := runComplete(r, context.Background())
	e := &testEnv{t: t} // for waitUntil's budget alone
	e.waitUntil("the first failed completion try", func() bool { return eng.completeCount() == 1 })
	res := awaitComplete(t, ch)
	if !errors.Is(res.err, errDropped) {
		t.Fatalf("complete = %q, %v; want errDropped", res.ans, res.err)
	}
	if n := eng.completeCount(); n != 1 {
		t.Fatalf("the completion was tried %d times, want the one attempt before the hold ended", n)
	}
}

// TestCompleteRetryEndsAtOnceOnStop: a stop of the runner during the
// tries is not delayed by the pause between them.
func TestCompleteRetryEndsAtOnceOnStop(t *testing.T) {
	t.Parallel()
	clk := &manualClock{now: time.Now()}
	eng := &scriptEngine{
		complete: func(n int) (int, string, error) { return 0, "", transportError },
		beat: func(n int) (int, string, error) {
			return 200, `{"answer":"ok","expires_at":` + jsonTime(clk.Now().Add(30*time.Second)) + `}`, nil
		},
	}
	r := retryTestRun(t, clk, "work", 30*time.Second, eng)
	ctx, cancel := context.WithCancel(context.Background())
	ch := runComplete(r, ctx)
	e := &testEnv{t: t}
	e.waitUntil("the first failed completion try", func() bool { return eng.completeCount() == 1 })
	// The pause would never end on its own: the manual clock does not
	// advance. Ending anyway proves the stop was not delayed by it.
	cancel()
	res := awaitComplete(t, ch)
	if res.err == nil || errors.Is(res.err, errDropped) {
		t.Fatalf("complete = %q, %v; want the transport error the stop returned", res.ans, res.err)
	}
	if n := eng.completeCount(); n != 1 {
		t.Fatalf("the completion was tried %d times after the stop, want none", n-1)
	}
}

// TestCompleteRetryEndsWithinLeaseLifetimeOnDrain: a draining restart
// ends the tries within one lease lifetime at the latest, even while
// the engine is silent on the completion and the heartbeats alike.
func TestCompleteRetryEndsWithinLeaseLifetimeOnDrain(t *testing.T) {
	t.Parallel()
	clk := &manualClock{now: time.Now()}
	eng := &scriptEngine{
		complete: func(n int) (int, string, error) { return 0, "", transportError },
		beat:     func(n int) (int, string, error) { return 0, "", transportError },
	}
	r := retryTestRun(t, clk, "work", 30*time.Second, eng)
	if err := runnerstate.RequestRestart(r.cfg.StateDir, runnerstate.RestartDrain); err != nil {
		t.Fatal(err)
	}
	ch := runComplete(r, context.Background())
	e := &testEnv{t: t} // for waitUntil's budget alone
	e.waitUntil("the first failed completion try", func() bool { return eng.completeCount() == 1 })
	t0 := clk.Now()
	// Each try waits the pause on the manual clock, and the drain window
	// runs one lease lifetime from the first try, so the advances begin
	// only once that try has happened: one lease lifetime of advances past
	// the first try must end the tries, and a stop cleans up whatever the
	// deadline left.
	var res retryResult
	ended := false
	for i := 0; i < 40 && !ended; i++ {
		select {
		case res = <-ch:
			ended = true
		default:
			clk.Advance(time.Second)
			time.Sleep(10 * time.Millisecond)
		}
	}
	// An answer the loop's last advance set in flight is not a late one,
	// so the scheduling budget takes it before any failure is declared; a
	// completion still silent after it hangs, and awaitComplete fails the
	// test itself.
	if !ended {
		res = awaitComplete(t, ch)
	}
	if res.err == nil {
		t.Fatal("complete succeeded against a silent engine")
	}
	if n := eng.completeCount(); n > 35 {
		t.Fatalf("the completion was tried %d times, want it bounded near one lease lifetime", n)
	}
	if got := clk.Now(); got.Before(t0.Add(30 * time.Second)) {
		t.Fatalf("the tries ended %v after the first try, before the lease-lifetime window ends at %v", got.Sub(t0), t0.Add(30*time.Second))
	}
}

// TestCompleteGivesUpAfterLeaseLifetimeWithAnsweredHeartbeats: the
// completion times out each time while the heartbeats are answered —
// the runner gives up one lease lifetime after the engine's first
// answer, for a work job and for a land job, which has no hard cap of
// its own; the run then stops heartbeating, so the lease can run out.
func TestCompleteGivesUpAfterLeaseLifetimeWithAnsweredHeartbeats(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"work", "land"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			clk := &manualClock{now: time.Now()}
			eng := &scriptEngine{
				complete: func(n int) (int, string, error) { return 0, "", transportError },
				beat: func(n int) (int, string, error) {
					return 200, `{"answer":"ok","expires_at":` + jsonTime(clk.Now().Add(30*time.Second)) + `}`, nil
				},
			}
			r := retryTestRun(t, clk, kind, 30*time.Second, eng)
			runCtx, abort := context.WithCancel(context.Background())
			beatsDone := make(chan struct{})
			go r.heartbeats(runCtx, abort, beatsDone)
			ch := runComplete(r, context.Background())
			e := &testEnv{t: t} // for waitUntil's budget alone
			e.waitUntil("the first failed completion try", func() bool { return eng.completeCount() == 1 })
			// Each try waits the pause on the manual clock; the window
			// opens at the first heartbeat answer after the first try, and
			// one lease lifetime of advances must run it out: the give-up
			// must land inside it plus slack, not run on unbounded.
			var res retryResult
			ended := false
			for i := 0; i < 40 && !ended; i++ {
				select {
				case res = <-ch:
					ended = true
				default:
					clk.Advance(time.Second)
					time.Sleep(10 * time.Millisecond)
				}
			}
			// An answer the loop's last advance set in flight is not a late
			// one, so the scheduling budget takes it before any failure is
			// declared; a completion still silent after it hangs, and
			// awaitComplete fails the test itself.
			if !ended {
				res = awaitComplete(t, ch)
			}
			if res.err == nil || errors.Is(res.err, errDropped) {
				t.Fatalf("complete = %q, %v; want the give-up's transport error", res.ans, res.err)
			}
			if n := eng.completeCount(); n > 35 {
				t.Fatalf("the completion was tried %d times, want it bounded near one lease lifetime", n)
			}
			abort()
			<-beatsDone
			beats := eng.beatCount()
			// The run has ended: no heartbeat may follow for the job,
			// so the lease it would have kept alive runs out.
			clk.Advance(10 * time.Second)
			time.Sleep(20 * time.Millisecond)
			if got := eng.beatCount(); got != beats {
				t.Fatalf("heartbeats went on after the give-up (%d -> %d), so the lease would never run out", beats, got)
			}
		})
	}
}
