package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// A land check that could not run (§5.5, §7.1): the same reruns as the
// worker check's, and an environment failure of the landing after the
// third.

// TestLandCheckReruns: a land check is run again only on 75, the setup is
// not repeated, and the log kept is the last run's behind the caller's
// header.
func TestLandCheckReruns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		steps   []string
		timeout time.Duration
		runs    int
		failed  bool
		env     bool
		waits   []time.Duration
	}{
		{name: "75 then pass", steps: []string{"exit 75", "exit 0"}, runs: 2, waits: bothWaits[:1]},
		{name: "75 then a real failure", steps: []string{"exit 75", "exit 3"}, runs: 2, failed: true, waits: bothWaits[:1]},
		{name: "75 three times", steps: []string{"exit 75"}, runs: 3, env: true, waits: bothWaits},
		{name: "a timeout", steps: []string{"exec sleep 60"}, timeout: 300 * time.Millisecond, runs: 1, failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, setups := t.TempDir(), t.TempDir()
			var waits rerunWaits
			cfg := slotConfig(t)
			cfg.checkRerunWait = waits.wait
			if tc.timeout > 0 {
				cfg.CheckTimeout = tc.timeout
			}
			r := slotRunOf(cfg, 1, 1, 0, scriptedCheck(dir, tc.steps...))
			r.grant.RepoURL = "file:///repo.git"
			r.grant.Setup = &engine.SetupSpec{Command: "echo run >> '" + filepath.Join(setups, "runs") + "'", TimeoutMinutes: 1}
			failed, _, _, err := r.landCheck(t.Context(), dir, "land-check.log", "the header\n")
			var env *landCheckEnvError
			if failed != tc.failed || errors.As(err, &env) != tc.env || (err != nil && !tc.env) {
				t.Errorf("land check = failed %v, %v; want failed %v, could not run %v", failed, err, tc.failed, tc.env)
			}
			if tc.env && (err.Error() != checkEnvText || landErrorKind(err) != engine.ErrorKindCheckEnv) {
				t.Errorf("error = %q of kind %q, want %q of kind check_env", err, landErrorKind(err), checkEnvText)
			}
			if got := waits.got(); !slices.Equal(got, tc.waits) {
				t.Errorf("waits = %v, want %v", got, tc.waits)
			}
			if n := rerunCount(t, setups); n != 1 {
				t.Errorf("the setup ran %d times, want once", n)
			}
			// A run cut at a very short bound may not have reached its line.
			if n := rerunCount(t, dir); tc.timeout == 0 && n != tc.runs {
				t.Errorf("the check ran %d times, want %d", n, tc.runs)
			}
			if !tc.failed && !tc.env || tc.timeout > 0 {
				return
			}
			log, err := os.ReadFile(filepath.Join(cfg.StateDir, "records", "land-check.log"))
			if want := fmt.Sprintf("the header\noutput of run %d\n", tc.runs); err != nil || string(log) != want {
				t.Errorf("log = %q (%v), want %q", log, err, want)
			}
		})
	}
}

// TestLandCheckGivesTheSlotBack: while a land check waits for its rerun
// another check of the project takes the only slot, and the rerun queues
// behind it.
func TestLandCheckGivesTheSlotBack(t *testing.T) {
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
	land := slotRunOf(cfg, 1, 1, 1, scriptedCheck(markers, "exit 75", "exit 0"))
	other := slotRun(cfg, 1, 2, 1, markers, "other")
	done := make(chan slotOutcome, 1)
	go func() {
		failed, _, _, err := land.landCheck(ctx, markers, "land-check.log", "")
		done <- slotOutcome{failed: failed, err: err}
	}()
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("the land check never waited for its rerun")
	}
	wantSlots(t, reg, 1, 0, 0, "the land check waiting for its rerun")
	otherDone := startSlot(ctx, other, markers)
	slotWait(t, "the other check to start", func() bool { return slotMarked(markers, "other", "start") })
	close(resume)
	slotWait(t, "the rerun to queue for the slot", func() bool { return slotIs(reg, 1, 1, 1) })
	slotGo(t, markers, "other")
	wantSlotPassed(t, "the other check", awaitSlot(t, "the other check to end", otherDone))
	if out := awaitSlot(t, "the land check to end", done); out.failed || out.err != nil {
		t.Errorf("land check = failed %v, %v; want a pass", out.failed, out.err)
	}
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}

// landCheckSettings are the settings of a project that lands under auto
// with check as its default check.
func landCheckSettings(t *testing.T, check string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"gate_push": "auto", "default_check": check})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRunnerLandCheckEnvParksThenRetries, end to end: three runs that end
// with 75 park the task under the cause check with nothing pushed and the
// last run's log kept; land_retry takes the task, and the landing whose own
// check passes lands it and clears the cause.
func TestRunnerLandCheckEnvParksThenRetries(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	var waits rerunWaits
	task, _, p := e.landTestRunner(t, remote, landCheckSettings(t, scriptedCheck(markers, "exit 75", "exit 75", "exit 75", "exit 0")),
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult),
		func(c *Config) { c.checkRerunWait = waits.wait })
	defer p.stop(t)

	e.waitTaskState(task, "needs_foreman")
	land := e.landJobID(task)
	if got := e.strOf("SELECT land_env_cause FROM tasks WHERE id = ?", task); !strings.HasPrefix(got, "check:") {
		t.Errorf("land cause = %q, want the class check", got)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved: %s, want the seed %s", got, seed)
	}
	if got := waits.got(); !slices.Equal(got, bothWaits) {
		t.Errorf("waits = %v, want %v", got, bothWaits)
	}
	if n := rerunCount(t, markers); n != 3 {
		t.Errorf("the check ran %d times, want 3", n)
	}
	if _, ok := e.artifacts(land)["check_log"]; !ok {
		t.Error("the land job kept no check log")
	}
	why := e.strOf("SELECT payload FROM events WHERE kind = 'land_env_failed'")
	if !strings.Contains(why, checkEnvText) || !strings.Contains(why, "land job "+strconv.FormatInt(land, 10)) {
		t.Errorf("land_env_failed = %s, want the message and land job %d", why, land)
	}

	res, err := e.eng.RetryLanding(e.ctx, e.project, task)
	if err != nil || res.Outcome != engine.LandRetryQueued {
		t.Fatalf("RetryLanding = %+v, %v; want queued", res, err)
	}
	commit := e.waitLanding(task, "pushed")
	if got := remoteBranchCommit(t, remote, "main"); got != commit {
		t.Errorf("main = %s, want the landing %s", got, commit)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'land_env_recovered'"); n != 1 {
		t.Errorf("land_env_recovered events = %d, want 1 from the check that ran", n)
	}
}

// TestRunnerLandCheckEnvCancelledDuringWait: a land job cancelled while its
// check waits for a rerun ends at once and pushes nothing.
func TestRunnerLandCheckEnvCancelledDuringWait(t *testing.T) {
	t.Parallel()
	markers := markerDir(t)
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	e := newTestEnv(t, engine.Config{})
	waiting, ended := make(chan struct{}, 8), make(chan struct{}, 8)
	task, _, p := e.landTestRunner(t, remote, landCheckSettings(t, scriptedCheck(markers, "exit 75")),
		"Add work.txt with hello in it.", `test "$(cat work.txt)" = hello`, reviewScript(reviewApproveResult),
		func(c *Config) {
			c.checkRerunWait = func(ctx context.Context, _ time.Duration) bool {
				waiting <- struct{}{}
				<-ctx.Done()
				ended <- struct{}{}
				return false
			}
		})
	defer p.stop(t)
	await := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(60 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	await("the land check to wait for its rerun", waiting)
	land := e.landJobID(task)
	e.cancelJob(land)
	await("the wait to end", ended)
	final, err := e.eng.Job(e.ctx, land)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != "cancelled" || len(final.Result) != 0 {
		t.Errorf("land job = %s with result %s, want cancelled with none", final.Status, final.Result)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved: %s, want the seed %s", got, seed)
	}
}

// landBody is what these tests read of a land job's completion.
type landBody struct {
	Result    string `json:"result"`
	Error     string `json:"error"`
	ErrorKind string `json:"error_kind"`
}

// landCompletion is the one completion among the recorded bodies.
func landCompletion(t *testing.T, rec *bodyRecorder) landBody {
	t.Helper()
	var got []landBody
	for _, b := range rec.bodies() {
		var c landBody
		if json.Unmarshal([]byte(b), &c) == nil && (c.Result != "" || c.Error != "") {
			got = append(got, c)
		}
	}
	if len(got) != 1 {
		t.Fatalf("completions = %+v, want one", got)
	}
	return got[0]
}

// TestLandSingleCheckEnv: a one-task landing whose check could not run
// completes with the error and its kind, and pushes nothing under any gate.
func TestLandSingleCheckEnv(t *testing.T) {
	for _, gate := range []string{engine.GateAuto, engine.GateAsk, engine.GateNever} {
		t.Run(gate, func(t *testing.T) {
			remote := newRemote(t)
			seed := remoteBranchCommit(t, remote, "main")
			m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
			var waits rerunWaits
			var rec bodyRecorder
			r, _ := batchRun(t, remote, gate, scriptedCheck(t.TempDir(), "exit 75"), m)
			r.client, r.cfg.checkRerunWait, r.cfg.CheckTimeout = rec.client(), waits.wait, time.Minute
			r.grant.LandBatch, r.grant.LandMembers = false, nil
			r.grant.Branch, r.grant.BaseRef, r.grant.ApprovedHead = m.Branch, m.BaseRef, m.ApprovedHead
			r.grant.LandMessage = m.Message
			r.runLandSquashPhase(context.Background())
			if got := landCompletion(t, &rec); got.Error != checkEnvText || got.ErrorKind != engine.ErrorKindCheckEnv {
				t.Errorf("completion = %+v, want %q of kind check_env", got, checkEnvText)
			}
			if got := remoteBranchCommit(t, remote, "main"); got != seed {
				t.Errorf("main moved: %s, want the seed %s", got, seed)
			}
			if got := remoteRefCommit(t, remote, landWaitRef("main")); got != "" {
				t.Errorf("the waiting ref = %s, want none", got)
			}
		})
	}
}

// TestLandBatchCheckEnvOnAMiddleMember: a middle member's check that could
// not run stops the batch. The member that failed its own check keeps that
// outcome; the one checked before and the one not yet attempted are left to
// the job's error, and nothing is pushed.
func TestLandBatchCheckEnvOnAMiddleMember(t *testing.T) {
	remote := newRemote(t)
	seed := remoteBranchCommit(t, remote, "main")
	var members []engine.LandMember
	for i, f := range []string{"bad.txt", "good.txt", "env.txt", "late.txt"} {
		members = append(members, batchMember(t, remote, int64(i+1), "main", nil, map[string]string{f: "x\n"}))
	}
	var waits rerunWaits
	var rec bodyRecorder
	r, _ := batchRun(t, remote, engine.GateAuto, "if test -f env.txt; then exit 75; fi; test ! -f bad.txt", members...)
	r.client, r.cfg.checkRerunWait, r.cfg.CheckTimeout = rec.client(), waits.wait, time.Minute
	r.runLandBatch(context.Background())

	var res landBatchJSON
	var results []landBatchJSON
	for _, b := range rec.bodies() {
		var c landBody
		if json.Unmarshal([]byte(b), &c) == nil && c.Result != "" {
			if err := json.Unmarshal([]byte(c.Result), &res); err != nil {
				t.Fatal(err)
			}
			results = append(results, res)
		}
	}
	if len(results) != 1 {
		t.Fatalf("completions = %d, want one", len(results))
	}
	if res.Error != checkEnvText || res.ErrorKind != engine.ErrorKindCheckEnv || res.Publication != nil {
		t.Errorf("batch = %+v, want %q of kind check_env and no publication", res, checkEnvText)
	}
	if len(res.Members) != 1 || res.Members[0].TaskID != 1 || res.Members[0].Outcome != landMemberParked {
		t.Errorf("members = %+v, want task 1's own failed check alone", res.Members)
	}
	if got := waits.got(); !slices.Equal(got, bothWaits) {
		t.Errorf("waits = %v, want %v", got, bothWaits)
	}
	if got := remoteBranchCommit(t, remote, "main"); got != seed {
		t.Errorf("main moved: %s, want the seed %s", got, seed)
	}
}

// TestLandRecordsSayWhetherTheCheckRan: only a landing whose own check ran
// says so, never one of a project with no check.
func TestLandRecordsSayWhetherTheCheckRan(t *testing.T) {
	for check, want := range map[string]bool{"true": true, "": false} {
		remote := newRemote(t)
		m := batchMember(t, remote, 1, "main", nil, map[string]string{"a.txt": "a\n"})
		r, dir := batchRun(t, remote, engine.GateAuto, check, m)
		r.cfg.CheckTimeout = time.Minute
		settled, errMsg, _ := batchLoop(r, dir)
		if errMsg != "" {
			t.Fatalf("the batch stopped: %s", errMsg)
		}
		if rec := settled[1].Record; rec == nil || !rec.CheckPassed || rec.CheckRan != want {
			t.Errorf("check %q: record = %+v, want check_ran %v", check, rec, want)
		}
		// A second run finds the landing by its trailers and checks nothing.
		settled, errMsg, _ = batchLoop(r, dir)
		if rec := settled[1].Record; errMsg != "" || rec == nil || rec.CheckRan {
			t.Errorf("check %q: the reconciled record = %+v (%s), want no check_ran", check, rec, errMsg)
		}
	}
}
