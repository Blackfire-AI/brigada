package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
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
)

// The project's check slots (the setting check_max_parallel) on the
// runner, with no engine behind it: a jobRun built by hand on a Config
// as the runner's jobs hold one, and real short check commands through
// runCheckIn. A command marks its start, waits for its own go file and
// marks its end, so the test — never a sleep — decides when a check
// ends, and what it waits for it polls under a deadline that only a
// real hang reaches.

// slotCheckCommand is a check command that marks its start, waits for
// its go file and marks its end. A go file that never comes it gives
// up on by itself, so a failed test leaves no check spinning behind it.
func slotCheckCommand(markers, name string) string {
	return fmt.Sprintf(": > '%[1]s/%[2]s.start'; n=0; while [ ! -e '%[1]s/%[2]s.go' ] && [ $n -lt 3000 ]; do sleep 0.01; n=$((n+1)); done; "+
		"test -e '%[1]s/%[2]s.go' && : > '%[1]s/%[2]s.end'", markers, name)
}

// slotMarkCommand is a command that marks name's ran file and passes.
func slotMarkCommand(markers, name string) string {
	return fmt.Sprintf(": > '%s/%s.ran'", markers, name)
}

// slotMarked reports whether name's command wrote its marker of kind:
// start, ran or end.
func slotMarked(markers, name, kind string) bool {
	return fileExists(filepath.Join(markers, name+"."+kind))
}

// slotStarted names the checks of names whose command has started.
func slotStarted(markers string, names ...string) []string {
	var started []string
	for _, name := range names {
		if slotMarked(markers, name, "start") {
			started = append(started, name)
		}
	}
	return started
}

// slotGo writes name's go file: its check ends.
func slotGo(t *testing.T, markers, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(markers, name+".go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// slotWait polls cond until it holds, failing the test at a deadline
// only a real hang reaches.
func slotWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// slotCounts reads project's bucket: how many checks hold a slot, and
// how many wait for one.
func slotCounts(reg *checkSlotRegistry, project int64) (running, waiting int) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if b := reg.buckets[project]; b != nil {
		return b.running, b.waiting
	}
	return 0, 0
}

// slotIs reports whether project's bucket shows exactly these counts.
func slotIs(reg *checkSlotRegistry, project int64, running, waiting int) bool {
	r, w := slotCounts(reg, project)
	return r == running && w == waiting
}

// wantSlots fails the test unless project's bucket shows these counts.
func wantSlots(t *testing.T, reg *checkSlotRegistry, project int64, running, waiting int, what string) {
	t.Helper()
	if !slotIs(reg, project, running, waiting) {
		r, w := slotCounts(reg, project)
		t.Errorf("%s: project %d has %d running and %d waiting, want %d and %d", what, project, r, w, running, waiting)
	}
}

// slotConfig is a Config as a jobRun built by hand gets one: defaults
// never ran on it, so it carries no registry until a capped check asks
// for one.
func slotConfig(t *testing.T) *Config {
	t.Helper()
	var identity []string
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		identity = append(identity, k+"_NAME=slot test", k+"_EMAIL=slot@brigada.invalid")
	}
	return &Config{StateDir: t.TempDir(), CheckTimeout: time.Minute, Log: discardLogger(), GitEnv: identity}
}

// slotClient answers every call ok: no engine is behind these runs.
func slotClient() *api.Client {
	return api.NewClientWithHTTPClient(&http.Client{Transport: usageTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"answer":"ok"}`)), Header: make(http.Header)}, nil
	})}, "test-token")
}

// slotRunOf is a work job of project whose check runs command and whose
// grant caps the project's parallel checks at limit.
func slotRunOf(cfg *Config, project, job int64, limit int, command string) *jobRun {
	return &jobRun{cfg: cfg, client: slotClient(), grant: &api.JobGrant{
		JobID: job, ProjectID: project, Kind: string(engine.KindWork), CheckCmd: command, CheckMaxParallel: limit}}
}

// slotRun is slotRunOf with name's marking, waiting command.
func slotRun(cfg *Config, project, job int64, limit int, markers, name string) *jobRun {
	return slotRunOf(cfg, project, job, limit, slotCheckCommand(markers, name))
}

// slotOutcome is how a launched check ended: the worker call site's
// result, or the land call site's answer.
type slotOutcome struct {
	check  CheckResult
	ran    bool
	failed bool
	err    error
}

// startSlot runs the run's check in its own goroutine, as the worker
// check does, and returns the channel its outcome arrives on.
func startSlot(ctx context.Context, r *jobRun, dir string) <-chan slotOutcome {
	done := make(chan slotOutcome, 1)
	go func() {
		check, ran := r.checkInSlot(ctx, dir)
		done <- slotOutcome{check: check, ran: ran}
	}()
	return done
}

// startLandSlot is startSlot through landCheck, the land job's call
// site: an outcome carries its answer, or the error that ended it.
func startLandSlot(ctx context.Context, r *jobRun, dir string) <-chan slotOutcome {
	done := make(chan slotOutcome, 1)
	go func() {
		failed, _, _, err := r.landCheck(ctx, dir, "slot-check.log", "")
		done <- slotOutcome{failed: failed, err: err}
	}()
	return done
}

// awaitSlot waits for a launched check's outcome: a call that never
// returns is the failure, and the deadline names it.
func awaitSlot(t *testing.T, what string, done <-chan slotOutcome) slotOutcome {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return slotOutcome{}
	}
}

// wantSlotPassed fails the test unless the worker call site's outcome
// is a check that ran and passed.
func wantSlotPassed(t *testing.T, what string, out slotOutcome) {
	t.Helper()
	if !out.ran || out.check.ExitCode != 0 || out.check.TimedOut {
		t.Errorf("%s = ran %v, %+v; want a check that ran and passed", what, out.ran, out.check)
	}
}

// TestCheckSlotCapOne: under a cap of one, two checks of a project
// never overlap — the second runs only once the first ended — and a
// check of another project runs while the first holds.
func TestCheckSlotCapOne(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	a := slotRun(cfg, 1, 1, 1, markers, "a")
	b := slotRun(cfg, 1, 2, 1, markers, "b")
	other := slotRun(cfg, 2, 3, 1, markers, "other")

	aDone := startSlot(ctx, a, markers)
	slotWait(t, "check a to start", func() bool { return slotMarked(markers, "a", "start") })
	wantSlots(t, reg, 1, 1, 0, "check a running")

	// The second check of the project queues behind a and runs nothing
	// while a holds the only slot.
	bDone := startSlot(ctx, b, markers)
	slotWait(t, "check b to wait", func() bool { return slotIs(reg, 1, 1, 1) })
	if slotMarked(markers, "b", "start") {
		t.Error("check b started while check a held the project's only slot")
	}

	// Another project's check takes nothing from the first: it runs
	// while a holds.
	otherDone := startSlot(ctx, other, markers)
	slotWait(t, "the other project's check to start", func() bool { return slotMarked(markers, "other", "start") })
	wantSlots(t, reg, 2, 1, 0, "the other project's check running")
	if slotMarked(markers, "a", "end") {
		t.Error("check a ended before its go file: the other project's check did not run beside it")
	}
	slotGo(t, markers, "other")
	wantSlotPassed(t, "the other project's check", awaitSlot(t, "the other project's check to end", otherDone))
	wantSlots(t, reg, 1, 1, 1, "check a still holding, b still waiting")

	// a ends, and only then b runs.
	slotGo(t, markers, "a")
	wantSlotPassed(t, "check a", awaitSlot(t, "check a to end", aDone))
	slotWait(t, "check b to start", func() bool { return slotMarked(markers, "b", "start") })
	if !slotMarked(markers, "a", "end") {
		t.Error("check b started before check a ended: the two overlapped")
	}
	slotGo(t, markers, "b")
	wantSlotPassed(t, "check b", awaitSlot(t, "check b to end", bDone))
	for _, project := range []int64{1, 2} {
		wantSlots(t, reg, project, 0, 0, "every slot released at the end")
	}
}

// TestCheckSlotCapTwo: under a cap of two, two checks of a project run
// together, and a third starts only once one of them has ended — while
// the other still runs.
func TestCheckSlotCapTwo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	a := slotRun(cfg, 1, 1, 2, markers, "a")
	b := slotRun(cfg, 1, 2, 2, markers, "b")
	c := slotRun(cfg, 1, 3, 2, markers, "c")

	aDone := startSlot(ctx, a, markers)
	bDone := startSlot(ctx, b, markers)
	slotWait(t, "checks a and b to start together", func() bool {
		return slotMarked(markers, "a", "start") && slotMarked(markers, "b", "start")
	})
	wantSlots(t, reg, 1, 2, 0, "two checks running under a cap of two")

	// The third waits behind the two.
	cDone := startSlot(ctx, c, markers)
	slotWait(t, "check c to wait", func() bool { return slotIs(reg, 1, 2, 1) })
	if slotMarked(markers, "c", "start") {
		t.Error("check c started while two checks of the project already ran")
	}

	// One ends: c starts, and b is still running.
	slotGo(t, markers, "a")
	wantSlotPassed(t, "check a", awaitSlot(t, "check a to end", aDone))
	slotWait(t, "check c to start once one of two ended", func() bool { return slotMarked(markers, "c", "start") })
	if !slotMarked(markers, "a", "end") {
		t.Error("check c started before check a ended")
	}
	if !slotMarked(markers, "b", "start") || slotMarked(markers, "b", "end") {
		t.Error("check b was not still running when check c started: c waited for both to end")
	}
	wantSlots(t, reg, 1, 2, 0, "b and c running after a ended")

	slotGo(t, markers, "b")
	slotGo(t, markers, "c")
	wantSlotPassed(t, "check b", awaitSlot(t, "check b to end", bDone))
	wantSlotPassed(t, "check c", awaitSlot(t, "check c to end", cDone))
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}

// TestCheckSlotUnset: a grant without the project's cap takes no slot
// at all. Two checks of one project start together, and the Config
// never gets a registry: no lock is taken, no bucket is touched.
func TestCheckSlotUnset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	x := slotRun(cfg, 1, 1, 0, markers, "x")
	y := slotRun(cfg, 1, 2, 0, markers, "y")

	xDone := startSlot(ctx, x, markers)
	yDone := startSlot(ctx, y, markers)
	slotWait(t, "the uncapped checks to start together", func() bool {
		return slotMarked(markers, "x", "start") && slotMarked(markers, "y", "start")
	})
	if cfg.checkSlots != nil {
		t.Error("an uncapped check reached for a registry of check slots: it takes no lock at all")
	}
	slotGo(t, markers, "x")
	slotGo(t, markers, "y")
	wantSlotPassed(t, "check x", awaitSlot(t, "check x to end", xDone))
	wantSlotPassed(t, "check y", awaitSlot(t, "check y to end", yDone))
	if cfg.checkSlots != nil {
		t.Error("an uncapped check made a registry of check slots")
	}
}

// TestCheckSlotCancelledWaiter: a waiter whose context ends while it
// waits runs no command and holds no permit. It returns at once while
// the holder still holds — no other check of the project starts or
// ends — and the next check still acquires and finishes. The worker
// call site answers that no check ran; the land call site, an error
// naming the wait.
func TestCheckSlotCancelledWaiter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	holder := slotRun(cfg, 1, 1, 1, markers, "holder")
	worker := slotRun(cfg, 1, 2, 1, markers, "worker")
	land := &jobRun{cfg: cfg, client: slotClient(), grant: &api.JobGrant{
		JobID: 3, ProjectID: 1, Kind: string(engine.KindLand), CheckCmd: slotCheckCommand(markers, "land"), CheckMaxParallel: 1}}
	next := slotRun(cfg, 1, 4, 1, markers, "next")

	holderDone := startSlot(ctx, holder, markers)
	slotWait(t, "the holder to start", func() bool { return slotMarked(markers, "holder", "start") })

	// Two waiters, whose runs end while they wait behind the holder.
	workerCtx, endWorker := context.WithCancel(ctx)
	defer endWorker()
	workerDone := startSlot(workerCtx, worker, markers)
	landCtx, endLand := context.WithCancel(ctx)
	defer endLand()
	landDone := startLandSlot(landCtx, land, markers)
	slotWait(t, "both waiters to wait", func() bool { return slotIs(reg, 1, 1, 2) })
	endWorker()
	endLand()
	if out := awaitSlot(t, "the cancelled worker check to return", workerDone); out.ran {
		t.Errorf("the cancelled worker check ran: %+v", out.check)
	}
	if out := awaitSlot(t, "the cancelled land check to return", landDone); out.err == nil || !strings.Contains(out.err.Error(), "check slot") {
		t.Errorf("the cancelled land check = failed %v, err %v; want an error naming the wait for a check slot", out.failed, out.err)
	}
	for _, name := range []string{"worker", "land"} {
		if slotMarked(markers, name, "start") {
			t.Errorf("the cancelled %s check ran its command", name)
		}
	}
	if !slotMarked(markers, "holder", "start") || slotMarked(markers, "holder", "end") {
		t.Error("the holder did not hold from before the waiters' return to after it")
	}
	wantSlots(t, reg, 1, 1, 0, "after the cancelled waiters returned: no permit and no waiter left behind")

	// The bucket still works: the next check waits for the holder, then
	// acquires and finishes.
	nextDone := startSlot(ctx, next, markers)
	slotWait(t, "the next check to wait", func() bool { return slotIs(reg, 1, 1, 1) })
	slotGo(t, markers, "holder")
	wantSlotPassed(t, "the holder", awaitSlot(t, "the holder to end", holderDone))
	slotWait(t, "the next check to start", func() bool { return slotMarked(markers, "next", "start") })
	slotGo(t, markers, "next")
	wantSlotPassed(t, "the next check", awaitSlot(t, "the next check to end", nextDone))
	for _, name := range []string{"worker", "land"} {
		if slotMarked(markers, name, "start") {
			t.Errorf("the cancelled %s check ran its command after all", name)
		}
	}
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}

// TestCheckSlotBoundStartsAtAcquire: the check's bound starts when the
// slot is taken, not before the wait. A waiter that waited longer than
// the whole bound still gets all of it — its command, a quarter of the
// bound long, passes — and the bound is whole, not more: a command
// that outruns it is cut at the bound, naming it. The bound is the
// grant's check_timeout_minutes over a shortened unit, so the holder
// keeps a bound of its own, far longer.
func TestCheckSlotBoundStartsAtAcquire(t *testing.T) {
	t.Parallel()
	const bound = 2 * time.Second
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	cfg.CheckTimeout, cfg.checkUnit = 0, 100*time.Millisecond
	reg := cfg.checkSlotRegistry()
	withBound := func(job int64, command string, minutes int) *jobRun {
		r := slotRunOf(cfg, 1, job, 1, command)
		r.grant.CheckTimeoutMinutes = minutes
		return r
	}
	holder := withBound(1, slotCheckCommand(markers, "holder"), 600)
	late := withBound(2, "sleep 0.5; echo finished", 20)
	long := withBound(3, "sleep 3; echo never", 20)

	holderDone := startSlot(ctx, holder, markers)
	slotWait(t, "the holder to start", func() bool { return slotMarked(markers, "holder", "start") })
	lateDone := startSlot(ctx, late, markers)
	slotWait(t, "the late check to wait", func() bool { return slotIs(reg, 1, 1, 1) })
	// The wait outlasts the bound before the holder ends: the clock is
	// the condition, polled like any other.
	queued := time.Now()
	slotWait(t, "the wait to outlast the bound", func() bool { return time.Since(queued) >= bound })
	slotGo(t, markers, "holder")
	wantSlotPassed(t, "the holder", awaitSlot(t, "the holder to end", holderDone))
	lateOut := awaitSlot(t, "the late check to end", lateDone)
	if !lateOut.ran || lateOut.check.TimedOut || lateOut.check.ExitCode != 0 || !strings.Contains(lateOut.check.Output, "finished") {
		t.Errorf("the check that waited past the bound = ran %v, %+v; want the whole bound from its own start", lateOut.ran, lateOut.check)
	}

	// The bound is the whole bound: a command that outruns it is cut.
	longOut := awaitSlot(t, "the long check to end", startSlot(ctx, long, markers))
	if !longOut.ran || !longOut.check.TimedOut || !strings.HasPrefix(longOut.check.Output, "timed out after 2s\n") {
		t.Errorf("the check that outran the bound = ran %v, %+v; want a timeout naming 2s", longOut.ran, longOut.check)
	}
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}

// TestCheckSlotOneRegistry: a land jobRun and a worker jobRun of one
// project share one bucket, on one Config as the runner builds its
// runs — defaults, then every jobRun on that one Config — and several
// runs racing on a Config that has no registry yet all reach one
// registry.
func TestCheckSlotOneRegistry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := Config{
		Socket: "engine.sock", Token: "token", StateDir: t.TempDir(), CheckTimeout: time.Minute, Log: discardLogger(),
		Agents:   []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake"}},
		Adapters: []adapter.Adapter{&fake.Adapter{}},
	}
	if err := cfg.defaults(); err != nil {
		t.Fatal(err)
	}
	reg := cfg.checkSlots
	if reg == nil {
		t.Fatal("defaults made no registry of check slots")
	}
	land := &jobRun{cfg: &cfg, client: slotClient(), grant: &api.JobGrant{
		JobID: 1, ProjectID: 7, Kind: string(engine.KindLand), CheckCmd: slotCheckCommand(markers, "land"), CheckMaxParallel: 1}}
	work := &jobRun{cfg: &cfg, client: slotClient(), grant: &api.JobGrant{
		JobID: 2, ProjectID: 7, Kind: string(engine.KindWork), CheckCmd: slotCheckCommand(markers, "work"), CheckMaxParallel: 1}}

	landDone := startLandSlot(ctx, land, markers)
	slotWait(t, "the land check to start", func() bool { return slotMarked(markers, "land", "start") })
	workDone := startSlot(ctx, work, markers)
	slotWait(t, "the worker check to wait behind the land check", func() bool { return slotIs(reg, 7, 1, 1) })
	if slotMarked(markers, "work", "start") {
		t.Error("the worker check ran while the land check of its project held the only slot: the two do not share a bucket")
	}
	slotGo(t, markers, "land")
	if out := awaitSlot(t, "the land check to end", landDone); out.err != nil || out.failed {
		t.Errorf("the land check = failed %v, err %v; want a pass", out.failed, out.err)
	}
	slotWait(t, "the worker check to start", func() bool { return slotMarked(markers, "work", "start") })
	if !slotMarked(markers, "land", "end") {
		t.Error("the worker check started before the land check ended: the two overlapped")
	}
	slotGo(t, markers, "work")
	wantSlotPassed(t, "the worker check", awaitSlot(t, "the worker check to end", workDone))
	wantSlots(t, reg, 7, 0, 0, "every slot released at the end")

	// Several runs racing on a Config that has no registry yet.
	fresh := slotConfig(t)
	if fresh.checkSlots != nil {
		t.Fatal("a hand-built Config carries a registry before its first use")
	}
	const runs = 8
	dirs := make([]string, runs)
	for i := range dirs {
		dirs[i] = t.TempDir()
	}
	reached := make([]*checkSlotRegistry, runs)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range runs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := slotRunOf(fresh, int64(i+1), int64(i+1), 1, slotMarkCommand(markers, fmt.Sprintf("race-%d", i)))
			<-start
			reached[i] = r.cfg.checkSlotRegistry()
			if check, ran := r.checkInSlot(ctx, dirs[i]); !ran || check.ExitCode != 0 {
				t.Errorf("run %d = ran %v, %+v; want a pass", i, ran, check)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	for i, got := range reached {
		if got == nil || got != fresh.checkSlots {
			t.Errorf("run %d reached registry %p, want the one registry %p", i, got, fresh.checkSlots)
		}
	}
}

// TestCheckSlotOnlyChecksTakeASlot: nothing but the two checks waits on
// the project's slots. The setup that runs before the check, land_ready,
// after_land and after_release each run while a check of the same
// project holds its only slot, and none of them queues behind it.
func TestCheckSlotOnlyChecksTakeASlot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	const project = 9
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	holder := slotRun(cfg, project, 1, 1, markers, "holder")
	holderDone := startSlot(ctx, holder, markers)
	slotWait(t, "the holder to start", func() bool { return slotMarked(markers, "holder", "start") })

	// besideHolder runs one step and checks it ran while the holder
	// held the only slot: its mark is there, the holder has not ended,
	// and nothing queued.
	besideHolder := func(name string, step func()) {
		t.Helper()
		step()
		if !slotMarked(markers, name, "ran") {
			t.Errorf("%s did not run while the holder held the only slot", name)
		}
		if !slotMarked(markers, "holder", "start") || slotMarked(markers, "holder", "end") {
			t.Errorf("%s did not run beside the holder: the holder has start %v and end %v", name,
				slotMarked(markers, "holder", "start"), slotMarked(markers, "holder", "end"))
		}
		wantSlots(t, reg, project, 1, 0, name+" left the bucket")
	}

	// The setup that runs again before the worker check.
	setup := &jobRun{cfg: cfg, client: slotClient(), grant: &api.JobGrant{
		JobID: 2, ProjectID: project, Kind: string(engine.KindWork), CheckMaxParallel: 1,
		Setup: &engine.SetupSpec{Command: slotMarkCommand(markers, "setup")}}}
	besideHolder("setup", func() {
		if why := setup.runSetup(ctx, t.TempDir(), false); why != "" {
			t.Errorf("the setup before the check = %q, want it to pass", why)
		}
	})

	// land_ready and after_land, in a landing clone of a local remote.
	landing, landDir := landRunOn(t, newRemoteOn(t, "main"), "main", "main", "main", "main")
	landing.cfg, landing.client = cfg, slotClient()
	landing.grant.ProjectID, landing.grant.CheckMaxParallel = project, 1
	landing.grant.LandReady = slotMarkCommand(markers, "land_ready")
	besideHolder("land_ready", func() {
		if held, notReady := landing.landReadyAnswer(ctx, landDir); held != nil || notReady != nil {
			t.Errorf("land_ready = held %+v, not ready %+v; want its yes", held, notReady)
		}
	})
	landing.grant.AfterLand = slotMarkCommand(markers, "after_land")
	besideHolder("after_land", func() {
		if why := landing.runAfterLand(ctx, landDir); why != "" {
			t.Errorf("after_land = %q, want a pass", why)
		}
	})

	// after_release, in a release clone of a local remote.
	repo := newReleaseRepo(t)
	release := releaseRun(t, repo, 31, "")
	release.cfg, release.client = cfg, slotClient()
	release.grant.ProjectID, release.grant.CheckMaxParallel = project, 1
	release.grant.Release.Phase = engine.ReleasePhaseAfter
	release.grant.Release.Commit = remoteBranchCommit(t, repo.remote, "main")
	release.grant.Release.AfterRelease = slotMarkCommand(markers, "after_release")
	besideHolder("after_release", func() {
		rec, err := release.releaseAfter(ctx)
		if err != nil || !rec.Ran || rec.Ended != engine.ReleaseAfterPassed {
			t.Errorf("after_release = %+v, %v; want a pass", rec, err)
		}
	})

	slotGo(t, markers, "holder")
	wantSlotPassed(t, "the holder", awaitSlot(t, "the holder to end", holderDone))
	wantSlots(t, reg, project, 0, 0, "every slot released at the end")
}

// TestCheckSlotCapacityGrows: the capacity is the limit of the latest
// grant to reach the bucket. One check holds under a limit of one and
// two wait; a check whose grant says three arrives, and three run — the
// newcomer and one waiter beside the holder, none of them interrupted —
// while the last waits until one of the three ends.
func TestCheckSlotCapacityGrows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	names := []string{"holder", "w1", "w2", "wide"}
	limits := []int{1, 1, 1, 3}
	dones := map[string]<-chan slotOutcome{}
	for i, name := range names {
		r := slotRun(cfg, 1, int64(i+1), limits[i], markers, name)
		dones[name] = startSlot(ctx, r, markers)
		if i == 0 {
			slotWait(t, "the holder to start", func() bool { return slotMarked(markers, name, "start") })
		} else if i < 3 {
			slotWait(t, name+" to wait", func() bool { return slotIs(reg, 1, 1, i) })
		}
	}

	// The limit-3 grant reached the bucket: three run at once — the
	// newcomer, admitted at once, among them — one still waits, and the
	// holder was not interrupted.
	slotWait(t, "three checks to run under the raised limit", func() bool { return slotIs(reg, 1, 3, 1) })
	if slotMarked(markers, "holder", "end") {
		t.Error("the holder was interrupted when the capacity grew")
	}
	running := func() []string { return slotStarted(markers, names...) }
	slotWait(t, "three checks to have started", func() bool { return len(running()) == 3 })
	if started := running(); !slices.Contains(started, "wide") {
		t.Errorf("started = %v: the check whose grant raised the limit was not admitted at once", started)
	}
	var last string
	for _, name := range names {
		if !slotMarked(markers, name, "start") {
			last = name
		}
	}
	three := running()
	if len(three) != 3 || last == "" {
		t.Fatalf("running = %v and waiting = %q, want three running and one waiting", three, last)
	}

	// One of the three ends: the last starts, and the other two still run.
	slotGo(t, markers, three[0])
	wantSlotPassed(t, three[0], awaitSlot(t, three[0]+" to end", dones[three[0]]))
	slotWait(t, last+" to start once one of three ended", func() bool { return slotMarked(markers, last, "start") })
	for _, name := range three[1:] {
		if slotMarked(markers, name, "end") {
			t.Errorf("%s ended though its go file was not written", name)
		}
	}
	rest := append([]string{last}, three[1:]...)
	for _, name := range rest {
		slotGo(t, markers, name)
	}
	for _, name := range names[1:] {
		wantSlotPassed(t, name, awaitSlot(t, name+" to end", dones[name]))
	}
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}

// TestCheckSlotCapacityShrinks: three checks run, and a check whose
// grant says two arrives: it waits until fewer than two run — it is
// admitted once two of the three have ended, not once one has, with
// the third still running.
func TestCheckSlotCapacityShrinks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	markers := t.TempDir()
	cfg := slotConfig(t)
	reg := cfg.checkSlotRegistry()
	three := []string{"a", "b", "c"}
	dones := map[string]<-chan slotOutcome{}
	for i, name := range three {
		dones[name] = startSlot(ctx, slotRun(cfg, 1, int64(i+1), 3, markers, name), markers)
	}
	slotWait(t, "three checks to start under a cap of three", func() bool {
		return slotIs(reg, 1, 3, 0) && slotMarked(markers, "a", "start") && slotMarked(markers, "b", "start") && slotMarked(markers, "c", "start")
	})

	// The limit-2 grant reaches a bucket where three run.
	narrow := slotRun(cfg, 1, 4, 2, markers, "narrow")
	narrowDone := startSlot(ctx, narrow, markers)
	slotWait(t, "the limit-2 check to wait behind three", func() bool { return slotIs(reg, 1, 3, 1) })

	// One of the three ends: two still run, and two is not fewer than
	// the limit.
	slotGo(t, markers, "a")
	wantSlotPassed(t, "check a", awaitSlot(t, "check a to end", dones["a"]))
	wantSlots(t, reg, 1, 2, 1, "after one of three ended: the limit-2 check still waits")
	if slotMarked(markers, "narrow", "start") {
		t.Error("the limit-2 check started once one of three had ended, with two still running")
	}

	// A second ends: fewer than two run, and it is admitted.
	slotGo(t, markers, "b")
	wantSlotPassed(t, "check b", awaitSlot(t, "check b to end", dones["b"]))
	slotWait(t, "the limit-2 check to start once two of three ended", func() bool { return slotMarked(markers, "narrow", "start") })
	if !slotMarked(markers, "c", "start") || slotMarked(markers, "c", "end") {
		t.Error("check c was not still running when the limit-2 check started")
	}
	wantSlots(t, reg, 1, 2, 0, "c and the limit-2 check running")
	slotGo(t, markers, "c")
	slotGo(t, markers, "narrow")
	wantSlotPassed(t, "check c", awaitSlot(t, "check c to end", dones["c"]))
	wantSlotPassed(t, "the limit-2 check", awaitSlot(t, "the limit-2 check to end", narrowDone))
	wantSlots(t, reg, 1, 0, 0, "every slot released at the end")
}
