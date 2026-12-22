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
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// The runner's repeated drain report during a restart drain (§5.1): the
// report is repeated about every 30s while running jobs run out, each call
// under a short timeout of its own, and no report error ever delays the
// exit. Tests use the fake-client transport seam and manual clocks; the
// engine cases run an in-process engine and API handler on one store, with
// no engine process.

func waitDrainCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func statusResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestRestartDrainRepeatsReportAboutEveryThirtySeconds(t *testing.T) {
	rclk := newManualClock()
	var mu sync.Mutex
	calls := 0
	callTimeouts := []time.Duration{}
	tickerIntervals := []time.Duration{}

	client := api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/v1/runner/draining") {
			return statusResponse(http.StatusNotFound, `{"error":"unexpected path"}`), nil
		}
		mu.Lock()
		calls++
		n := calls
		if d, ok := req.Context().Deadline(); ok {
			callTimeouts = append(callTimeouts, time.Until(d))
		} else {
			callTimeouts = append(callTimeouts, -1)
		}
		mu.Unlock()
		if n == 2 {
			// A transient engine error on one report must not stop the
			// later reports or back off the runner's wait.
			return statusResponse(http.StatusInternalServerError, `{"error":"engine restarting"}`), nil
		}
		return statusResponse(http.StatusOK, `{"answer":"ok"}`), nil
	})}, "runner-token")

	cfg := &Config{
		StateDir: t.TempDir(),
		Clock: Clock{
			Now: rclk.Now,
			NewTicker: func(d time.Duration) Ticker {
				mu.Lock()
				tickerIntervals = append(tickerIntervals, d)
				mu.Unlock()
				return rclk.NewTicker(d)
			},
		},
		Log: discardLogger(),
	}
	if err := runnerstate.RequestRestart(cfg.StateDir, runnerstate.RestartDrain); err != nil {
		t.Fatalf("request restart: %v", err)
	}
	inflight := &inflightJobs{n: 1}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- restartExit(ctx, cfg, client, inflight, runnerstate.RestartDrain, time.Millisecond) }()

	count := func() int { mu.Lock(); defer mu.Unlock(); return calls }
	waitDrainCond(t, "the first drain report", func() bool { return count() >= 1 })

	for i := 2; i <= 4; i++ {
		rclk.Advance(30 * time.Second)
		want := i
		waitDrainCond(t, fmt.Sprintf("drain report number %d after another 30s", want), func() bool { return count() >= want })
	}

	mu.Lock()
	intervals := append([]time.Duration(nil), tickerIntervals...)
	timeouts := append([]time.Duration(nil), callTimeouts...)
	mu.Unlock()
	foundThirty := false
	for _, d := range intervals {
		if d == 30*time.Second {
			foundThirty = true
		}
	}
	if !foundThirty {
		t.Errorf("ticker intervals %v lack a 30s drain-report interval", intervals)
	}
	if len(timeouts) < 4 {
		t.Fatalf("recorded %d calls, want at least 4", len(timeouts))
	}
	for i, d := range timeouts[:4] {
		if d <= 0 || d > 5*time.Second {
			t.Errorf("report %d context time limit = %v, want its own short limit (0 < d <= 5s)", i+1, d)
		}
	}

	// Still draining while a job runs: the runner must not have exited.
	select {
	case err := <-done:
		t.Fatalf("draining runner exited while a job still runs: %v", err)
	default:
	}

	inflight.mu.Lock()
	inflight.n = 0
	inflight.mu.Unlock()
	rclk.Advance(100 * time.Millisecond)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("restartExit after jobs finished = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("restartExit did not exit once the last job finished")
	}
	if _, ok := runnerstate.RestartRequested(cfg.StateDir); ok {
		t.Error("restart request file was not cleared on drain exit")
	}
}

func TestRestartDrainReportErrorsAndCancelNeverDelayExit(t *testing.T) {
	t.Run("transport errors never delay exit", func(t *testing.T) {
		rclk := newManualClock()
		var mu sync.Mutex
		calls := 0
		client := api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return nil, transportError
		})}, "runner-token")
		count := func() int { mu.Lock(); defer mu.Unlock(); return calls }

		t.Run("no running jobs", func(t *testing.T) {
			cfg := &Config{StateDir: t.TempDir(), Clock: rclk.Clock(), Log: discardLogger()}
			done := make(chan error, 1)
			go func() {
				done <- restartExit(context.Background(), cfg, client, &inflightJobs{}, runnerstate.RestartDrain, time.Millisecond)
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("restartExit with failing report = %v, want nil", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("failing drain report delayed exit with no running jobs")
			}
			if count() < 1 {
				t.Fatal("no initial drain report attempted")
			}
		})

		t.Run("jobs finish during repeated failing reports", func(t *testing.T) {
			cfg := &Config{StateDir: t.TempDir(), Clock: rclk.Clock(), Log: discardLogger()}
			if err := runnerstate.RequestRestart(cfg.StateDir, runnerstate.RestartDrain); err != nil {
				t.Fatal(err)
			}
			inflight := &inflightJobs{n: 1}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			before := count()
			go func() { done <- restartExit(ctx, cfg, client, inflight, runnerstate.RestartDrain, time.Millisecond) }()
			waitDrainCond(t, "first failing report in this run", func() bool { return count() > before })
			rclk.Advance(30 * time.Second)
			waitDrainCond(t, "a repeat report after transport errors", func() bool { return count() >= before+2 })

			inflight.mu.Lock()
			inflight.n = 0
			inflight.mu.Unlock()
			rclk.Advance(100 * time.Millisecond)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("restartExit = %v, want nil", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("failing repeated reports delayed exit after jobs finished")
			}
		})
	})

	t.Run("hanging report ends with caller cancel", func(t *testing.T) {
		rclk := newManualClock()
		started := make(chan struct{})
		var once sync.Once
		client := api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(req *http.Request) (*http.Response, error) {
			once.Do(func() { close(started) })
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}, "runner-token")
		cfg := &Config{StateDir: t.TempDir(), Clock: rclk.Clock(), Log: discardLogger()}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- restartExit(ctx, cfg, client, &inflightJobs{n: 1}, runnerstate.RestartDrain, time.Millisecond)
		}()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("first report never started")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("restartExit after cancel = %v, want context.Canceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("restartExit stuck in hanging report after cancel")
		}
	})
}

// engineHandler is a swappable API handler for a runner client transport,
// so a test can put a new engine over the same store behind the socket.
type engineHandler struct {
	mu sync.RWMutex
	h  http.Handler
}

func (s *engineHandler) set(h http.Handler) {
	s.mu.Lock()
	s.h = h
	s.mu.Unlock()
}

func (s *engineHandler) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.RLock()
	h := s.h
	s.mu.RUnlock()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

type drainRun struct {
	t        *testing.T
	e        *testEnv
	eclk     *manualClock
	rclk     *manualClock
	engCfg   engine.Config
	handler  *engineHandler
	client   *api.Client
	cfg      *Config
	inflight *inflightJobs

	mu        sync.Mutex
	eng       *engine.Engine
	drainReqs int
}

func newDrainRun(t *testing.T, planReviewOn bool) (*drainRun, int64, *engine.LeaseGrant) {
	t.Helper()
	eclk := newManualClock()
	engCfg := engine.Config{Now: eclk.Now, QueueTTL: 10 * time.Minute, SweepInterval: time.Minute, LeaseTTL: time.Hour}
	if planReviewOn {
		on := true
		engCfg.PlanReview = &on
	}
	e := newTestEnv(t, engCfg)
	tokenFile := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokenFile, []byte(e2eTokens), 0o600); err != nil {
		t.Fatal(err)
	}
	srv1, err := api.New(e.ctx, e.st, e.eng, nil, tokenFile)
	if err != nil {
		t.Fatalf("build api server: %v", err)
	}
	dr := &drainRun{
		t: t, e: e, eclk: eclk, rclk: newManualClock(), eng: e.eng, engCfg: engCfg,
		handler:  &engineHandler{h: srv1.Handler()},
		inflight: &inflightJobs{},
	}
	transport := usageTransport(func(req *http.Request) (*http.Response, error) {
		resp, err := dr.handler.RoundTrip(req)
		if strings.HasSuffix(req.URL.Path, "/v1/runner/draining") {
			dr.mu.Lock()
			dr.drainReqs++
			dr.mu.Unlock()
		}
		return resp, err
	})
	dr.client = api.NewClientWithHTTPClient(&http.Client{Transport: transport}, e.secrets["r1"])
	dr.cfg = &Config{
		StateDir: t.TempDir(),
		Clock:    dr.rclk.Clock(),
		Log:      discardLogger(),
	}

	remote := newRemote(t)
	e.seedProject(remote)
	ads := dr.adverts()
	rid, err := e.eng.Register(e.ctx, "r1", 2, ads)
	if err != nil {
		t.Fatalf("register r1: %v", err)
	}
	ft := e.seedTask("", "true")
	fsr, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key: fmt.Sprintf("task:%d", ft), ProjectID: e.project, TaskID: ft,
		Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "filler work",
	})
	if err != nil || fsr.Answer != engine.AnsCreated {
		t.Fatalf("submit filler = %+v, %v", fsr, err)
	}
	fg, err := e.eng.Lease(e.ctx, rid, []string{"claude", "codex", "fake"}, nil)
	if err != nil || fg == nil || fg.JobID != fsr.JobID {
		t.Fatalf("lease filler = %+v, %v; want job %d", fg, err, fsr.JobID)
	}
	dr.inflight.n = 1
	return dr, rid, fg
}

func (dr *drainRun) adverts() []engine.AgentAdvert {
	return []engine.AgentAdvert{
		{Adapter: "claude", Harness: "claude", Model: "sonnet", Family: "claude", Account: "claude", Classes: []string{"implement", "review", "answer"}},
		{Adapter: "codex", Harness: "codex", Model: "gpt-5", Family: "codex", Account: "codex", Classes: []string{"review"}},
	}
}

func (dr *drainRun) apiAgents() []api.Agent {
	return []api.Agent{
		{Adapter: "claude", Harness: "claude", Model: "sonnet", Family: "claude", Account: "claude", Classes: []string{"implement", "review", "answer"}},
		{Adapter: "codex", Harness: "codex", Model: "gpt-5", Family: "codex", Account: "codex", Classes: []string{"review"}},
	}
}

func (dr *drainRun) drainCalls() int {
	dr.mu.Lock()
	defer dr.mu.Unlock()
	return dr.drainReqs
}

func (dr *drainRun) currentEngine() *engine.Engine {
	dr.mu.Lock()
	defer dr.mu.Unlock()
	return dr.eng
}

func (dr *drainRun) restartOnSameStore() *engine.Engine {
	dr.t.Helper()
	tokenFile := filepath.Join(dr.t.TempDir(), "tokens")
	if err := os.WriteFile(tokenFile, []byte(e2eTokens), 0o600); err != nil {
		dr.t.Fatal(err)
	}
	eng2 := engine.New(dr.e.st, dr.engCfg)
	dr.t.Cleanup(eng2.StopReleaseCI)
	srv, err := api.New(dr.e.ctx, dr.e.st, eng2, nil, tokenFile)
	if err != nil {
		dr.t.Fatalf("api server on new engine: %v", err)
	}
	dr.mu.Lock()
	dr.eng = eng2
	dr.handler.set(srv.Handler())
	dr.mu.Unlock()
	return eng2
}

func (dr *drainRun) startRestartExit() chan error {
	dr.t.Helper()
	if err := runnerstate.RequestRestart(dr.cfg.StateDir, runnerstate.RestartDrain); err != nil {
		dr.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	dr.t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- restartExit(ctx, dr.cfg, dr.client, dr.inflight, runnerstate.RestartDrain, time.Millisecond)
	}()
	return done
}

func (dr *drainRun) stopDrainCleanly(done chan error) {
	dr.t.Helper()
	dr.inflight.mu.Lock()
	dr.inflight.n = 0
	dr.inflight.mu.Unlock()
	dr.rclk.Advance(100 * time.Millisecond)
	select {
	case err := <-done:
		if err != nil {
			dr.t.Fatalf("restartExit = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		dr.t.Fatal("draining runner did not exit after its jobs finished")
	}
	if _, ok := runnerstate.RestartRequested(dr.cfg.StateDir); ok {
		dr.t.Fatal("restart request not cleared after clean drain exit")
	}
}

// A restarted engine on the same store has no drain marks; while the
// runner is still draining, its next repeated drain report marks it again
// on the new engine and the queued jobs are held again.
func TestRestartDrainNextReportRestoresHoldOnNewEngine(t *testing.T) {
	dr, rid, fg := newDrainRun(t, false)
	e := dr.e
	eng1 := dr.currentEngine()

	t1 := e.seedTask("", "true")
	j1, err := eng1.Submit(e.ctx, engine.SubmitParams{Key: fmt.Sprintf("task:%d", t1), ProjectID: e.project, TaskID: t1, Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "queued one"})
	if err != nil {
		t.Fatal(err)
	}
	t2 := e.seedTask("", "true")
	j2, err := eng1.Submit(e.ctx, engine.SubmitParams{Key: fmt.Sprintf("task:%d", t2), ProjectID: e.project, TaskID: t2, Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "queued two"})
	if err != nil {
		t.Fatal(err)
	}
	jobs := []int64{j1.JobID, j2.JobID}
	layer := func(id int64) string {
		return e.strOf("SELECT COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", id)
	}

	done := dr.startRestartExit()
	waitDrainCond(t, "initial drain report to engine 1", func() bool {
		st, err := eng1.Status(e.ctx, 0)
		return err == nil && st.RunnerDraining
	})
	for i := 0; i < 2; i++ {
		dr.eclk.Advance(time.Minute)
		if _, _, err := eng1.Heartbeat(e.ctx, rid, fg.JobID, fg.LeaseID, engine.Progress{}); err != nil {
			t.Fatal(err)
		}
		eng1.Sweep(e.ctx)
	}
	for _, id := range jobs {
		if got := layer(id); got != "runner" {
			t.Fatalf("job %d hold on free-slot runner before restart = %q, want runner (drain mark)", id, got)
		}
	}

	eng2 := dr.restartOnSameStore()
	dr.eclk.Advance(time.Minute)
	if _, _, err := eng2.Heartbeat(e.ctx, rid, fg.JobID, fg.LeaseID, engine.Progress{}); err != nil {
		t.Fatal(err)
	}
	eng2.Sweep(e.ctx)
	for _, id := range jobs {
		if got := layer(id); got == "runner" || e.strOf("SELECT status FROM jobs WHERE id = ?", id) != "queued" {
			t.Fatalf("job %d before next report on new engine: layer %q (want lift on fresh engine without mark)", id, got)
		}
	}

	callsBefore := dr.drainCalls()
	dr.rclk.Advance(30 * time.Second)
	waitDrainCond(t, "the next repeated drain report to reach engine 2", func() bool { return dr.drainCalls() > callsBefore })
	waitDrainCond(t, "engine 2 to hold the jobs again after the next report", func() bool {
		if _, err := eng2.Sweep(e.ctx); err != nil {
			return false
		}
		return layer(jobs[0]) == "runner" && layer(jobs[1]) == "runner"
	})
	for _, id := range jobs {
		if st := e.strOf("SELECT status FROM jobs WHERE id = ?", id); st != "queued" {
			t.Fatalf("job %d status = %q, want queued", id, st)
		}
		if n := e.int64Of("SELECT attempts FROM jobs WHERE id = ?", id); n != 0 {
			t.Fatalf("job %d attempts = %d, want 0", id, n)
		}
	}

	if _, err := eng2.Cancel(e.ctx, fg.JobID); err != nil {
		t.Fatal(err)
	}
	dr.stopDrainCleanly(done)
}

// The original scenario end to end in isolated in-process state: a drain
// lasting longer than the ten-minute queue TTL, with heartbeats on its
// running job and repeated drain reports every 30s, survives an engine
// restart on the same store (re-marked by the next report); when the
// runner registers again the queued work job and plan review each execute
// exactly once, the review approved and not skipped.
func TestDrainLongerThanQueueTTLExecutesWorkAndPlanReviewOnce(t *testing.T) {
	dr, rid, fg := newDrainRun(t, true)
	e := dr.e
	eng1 := dr.currentEngine()

	planRes, err := eng1.CreatePlan(e.ctx, e.project, "drain plan", []engine.PlanTask{
		{Name: "a", Spec: "do a"},
		{Name: "b", Spec: "do b", Deps: []string{"a"}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	if planRes.State != "reviewing" {
		t.Fatalf("created plan state = %q, want reviewing", planRes.State)
	}
	prJob := e.int64Of("SELECT id FROM jobs WHERE kind = 'plan_review' AND status = 'queued' AND key = ?",
		fmt.Sprintf("plan_review:%d", planRes.PlanID))
	if prJob == 0 {
		t.Fatal("no queued plan review job")
	}

	wt := e.seedTask("", "true")
	ws, err := eng1.Submit(e.ctx, engine.SubmitParams{
		Key: fmt.Sprintf("task:%d", wt), ProjectID: e.project, TaskID: wt,
		Kind: engine.KindWork, Mode: engine.ModeFresh, Prompt: "the queued work job spec",
	})
	if err != nil || ws.Answer != engine.AnsCreated {
		t.Fatalf("submit work = %+v, %v", ws, err)
	}
	workJob := ws.JobID
	targets := []int64{workJob, prJob}

	done := dr.startRestartExit()
	waitDrainCond(t, "initial drain report", func() bool { return dr.drainCalls() >= 1 })

	// Thirty half-minute steps: 15 simulated minutes, three times the
	// ten-minute queue TTL, with heartbeats and repeated reports at each
	// step and at most 30s (half a sweep interval of 1m) per clock jump.
	restarted := false
	for i := 1; i <= 30; i++ {
		before := dr.drainCalls()
		dr.eclk.Advance(30 * time.Second)
		cur := dr.currentEngine()
		if ans, _, err := cur.Heartbeat(e.ctx, rid, fg.JobID, fg.LeaseID, engine.Progress{}); err != nil || ans != engine.AnsOK {
			t.Fatalf("heartbeat at step %d = %s, %v", i, ans, err)
		}
		if _, err := cur.Sweep(e.ctx); err != nil {
			t.Fatal(err)
		}
		dr.rclk.Advance(30 * time.Second)
		waitDrainCond(t, fmt.Sprintf("repeated drain report after 30s at step %d", i), func() bool {
			return dr.drainCalls() > before
		})

		if i == 10 {
			// Five minutes into the drain the engine restarts on the same
			// store: before the next report it holds nothing for the drain.
			eng2 := dr.restartOnSameStore()
			restarted = true
			if _, err := eng2.Sweep(e.ctx); err != nil {
				t.Fatal(err)
			}
			st, err := eng2.Status(e.ctx, 0)
			if err != nil || st.RunnerDraining {
				t.Fatalf("new engine status RunnerDraining = %v, %v; want false before next report", st.RunnerDraining, err)
			}
			for _, id := range targets {
				if l := e.strOf("SELECT COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", id); l == "runner" {
					t.Fatalf("job %d still drain-held on new engine before its next report", id)
				}
			}
			// One more 30s report cycle brings the hold back on engine 2.
			b := dr.drainCalls()
			dr.eclk.Advance(30 * time.Second)
			if _, _, err := eng2.Heartbeat(e.ctx, rid, fg.JobID, fg.LeaseID, engine.Progress{}); err != nil {
				t.Fatal(err)
			}
			dr.rclk.Advance(30 * time.Second)
			waitDrainCond(t, "drain report to new engine after restart", func() bool { return dr.drainCalls() > b })
			if _, err := eng2.Sweep(e.ctx); err != nil {
				t.Fatal(err)
			}
			for _, id := range targets {
				if l := e.strOf("SELECT COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", id); l != "runner" {
					t.Fatalf("job %d layer after next report on new engine = %q, want runner hold again", id, l)
				}
			}
			continue
		}
		if restarted {
			cur := dr.currentEngine()
			if _, err := cur.Sweep(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range targets {
			if st := e.strOf("SELECT status FROM jobs WHERE id = ?", id); st != "queued" {
				t.Fatalf("job %d status = %q at step %d, want queued through 15m drain", id, st, i)
			}
			if l := e.strOf("SELECT COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", id); l != "runner" {
				t.Fatalf("job %d hold layer = %q at step %d, want runner", id, l, i)
			}
			if n := e.int64Of("SELECT attempts FROM jobs WHERE id = ?", id); n != 0 {
				t.Fatalf("job %d attempts = %d during drain, want 0", id, n)
			}
			if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'job_leased' AND job_id = ?", id); n != 0 {
				t.Fatalf("job %d leased %d times during drain, want 0", id, n)
			}
		}
		if v := e.strOf("SELECT COALESCE(review_verdict, '') FROM plans WHERE id = ?", planRes.PlanID); v == "skipped" {
			t.Fatalf("plan review skipped during drain at step %d", i)
		}
		if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'engine_suspended'"); n != 0 {
			t.Fatalf("engine_suspended events = %d, want 0", n)
		}
	}
	if !restarted {
		t.Fatal("engine restart leg did not run")
	}
	if n := dr.drainCalls(); n < 25 {
		t.Fatalf("drain HTTP calls during 15m drain = %d, want the initial report plus ~30 repeats", n)
	}

	// The running job ends and the drain exits cleanly; the new runner
	// registers on the live engine and clears the drain mark.
	if ans, err := dr.currentEngine().Cancel(e.ctx, fg.JobID); err != nil || ans != engine.AnsOK {
		t.Fatalf("cancel filler = %s, %v", ans, err)
	}
	dr.stopDrainCleanly(done)
	if err := dr.client.Register(e.ctx, dr.apiAgents(), 2); err != nil {
		t.Fatalf("register via client after drain: %v", err)
	}
	cur := dr.currentEngine()
	if st, err := cur.Status(e.ctx, 0); err != nil || st.RunnerDraining {
		t.Fatalf("status draining after register = %v, %v; want false", st, err)
	}
	if _, err := cur.Sweep(e.ctx); err != nil {
		t.Fatal(err)
	}

	// Lease and execute both target jobs until both are done once.
	leases := map[int64]int{}
	doneSeen := map[int64]bool{}
	for step := 0; step < 20 && (len(doneSeen) < 2); step++ {
		g, err := cur.Lease(e.ctx, rid, []string{"claude", "codex"}, nil)
		if err != nil || g == nil {
			t.Fatalf("lease after register step %d = %+v, %v", step, g, err)
		}
		switch g.JobID {
		case workJob:
			leases[g.JobID]++
			ans, err := cur.Complete(e.ctx, rid, g.JobID, g.LeaseID, engine.Completion{Result: `{"status":"done","summary":"built"}`})
			if err != nil || ans != engine.AnsOK {
				t.Fatalf("complete work job = %s, %v", ans, err)
			}
			doneSeen[g.JobID] = true
		case prJob:
			leases[g.JobID]++
			findings := "The second task duplicates the first one's work; split the storage layer out before any of this runs."
			ans, err := cur.Complete(e.ctx, rid, g.JobID, g.LeaseID, engine.Completion{
				Result: fmt.Sprintf(`{"verdict":%q,"findings":%q}`, "approve", findings),
			})
			if err != nil || ans != engine.AnsOK {
				t.Fatalf("complete plan review = %s, %v", ans, err)
			}
			doneSeen[g.JobID] = true
		default:
			// The plan's own first-wave job once its review approved.
			if _, err := cur.Cancel(e.ctx, g.JobID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(doneSeen) != 2 {
		t.Fatalf("executed %d of 2 target jobs, want both", len(doneSeen))
	}
	for _, id := range targets {
		if st := e.strOf("SELECT status FROM jobs WHERE id = ?", id); st != "done" {
			t.Errorf("job %d final status = %q, want done", id, st)
		}
		if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'job_completed' AND job_id = ?", id); n != 1 {
			t.Errorf("job %d job_completed events = %d, want exactly 1", id, n)
		}
		if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'job_leased' AND job_id = ?", id); n != 1 {
			t.Errorf("job %d job_leased events = %d, want exactly 1", id, n)
		}
		if n := e.int64Of("SELECT attempts FROM jobs WHERE id = ?", id); n != 1 {
			t.Errorf("job %d attempts = %d, want 1", id, n)
		}
		if leases[id] != 1 {
			t.Errorf("job %d leased %d times by the loop, want 1", id, leases[id])
		}
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'work'", wt); n != 1 {
		t.Errorf("work jobs for target task = %d, want 1", n)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = 'task_running'", wt); n != 1 {
		t.Errorf("task_running events for target task = %d, want 1", n)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE key = ?", fmt.Sprintf("plan_review:%d", planRes.PlanID)); n != 1 {
		t.Errorf("plan_review jobs on the key = %d, want 1 (no duplicate review)", n)
	}
	if v := e.strOf("SELECT review_verdict FROM plans WHERE id = ?", planRes.PlanID); v != "approve" {
		t.Errorf("plan review verdict = %q, want approve", v)
	}
	if st := e.strOf("SELECT state FROM plans WHERE id = ?", planRes.PlanID); st != "active" {
		t.Errorf("plan state after approve = %q, want active", st)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'plan_reviewed' AND json_extract(payload, '$.plan') = ? AND json_extract(payload, '$.status') = 'approve'", planRes.PlanID); n != 1 {
		t.Errorf("approve plan_reviewed events = %d, want 1", n)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'plan_reviewed' AND json_extract(payload, '$.plan') = ? AND json_extract(payload, '$.status') = 'skipped'", planRes.PlanID); n != 0 {
		t.Errorf("skipped plan_reviewed events = %d, want 0", n)
	}
}
