package runner

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
)

// checkEnv is the complete environment these tests give runCheckIn: what
// production gives a check, built by the same helper and behind the same
// credential boundary — Config.markedCommandEnv, the process's
// environment scrubbed (§5.8) and without the model sign-ins; the bare
// Config sets no job-guard mark — with PATH named outright after it and
// then the variables a case needs. No case reads os.Environ() or leans on
// a credential of the ambient environment to pass.
func checkEnv(extra ...string) []string {
	return (&Config{}).markedCommandEnv(append([]string{"PATH=" + os.Getenv("PATH")}, extra...)...)
}

func TestRunCheck(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// A passing check: exit 0, the tail carries the output.
	res := runCheckIn(ctx, dir, "echo all good", time.Second, checkEnv())
	if res.ExitCode != 0 || res.TimedOut || res.Failed() {
		t.Errorf("passing check = %+v, want exit 0 and no failure", res)
	}
	if !strings.Contains(res.Output, "all good") {
		t.Errorf("output tail = %q, want the check's output", res.Output)
	}

	// A failing check names its exit code.
	res = runCheckIn(ctx, dir, "echo boom >&2; exit 3", time.Second, checkEnv())
	if res.ExitCode != 3 || !res.Failed() {
		t.Errorf("failing check = %+v, want exit 3 and failure", res)
	}
	if !strings.Contains(res.Output, "boom") {
		t.Errorf("output tail = %q, want stderr in the combined tail", res.Output)
	}

	// A timeout cuts the check short and marks it.
	res = runCheckIn(ctx, dir, "sleep 5", 100*time.Millisecond, checkEnv())
	if !res.TimedOut || !res.Failed() {
		t.Errorf("timed-out check = %+v, want timed out and failed", res)
	}

	// No command runs nothing: the absence of a check is not a failure.
	if res := runCheckIn(ctx, dir, "", time.Second, checkEnv()); res.ExitCode != 0 || res.Output != "" {
		t.Errorf("empty check = %+v, want a silent pass", res)
	}
}

func TestRunCheckTailCapped(t *testing.T) {
	dir := t.TempDir()
	res := runCheckIn(context.Background(), dir, "seq 1 100000", 30*time.Second, checkEnv())
	if len(res.Output) > checkTailBytes {
		t.Errorf("tail is %d bytes, capped at %d", len(res.Output), checkTailBytes)
	}
	if !strings.HasSuffix(strings.TrimSpace(res.Output), "100000") {
		t.Errorf("the tail lost the end of the output: %q", tailOf(res.Output, 40))
	}
	// The full log is kept for the artifact.
	if len(res.Log) <= checkTailBytes {
		t.Errorf("the log was not kept whole: %d bytes", len(res.Log))
	}
}

func TestRunCheckRunsInDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("here"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := runCheckIn(context.Background(), dir, "test -f marker", time.Second, checkEnv())
	if res.ExitCode != 0 {
		t.Errorf("check in the worktree = %+v, want it to see the worktree's files", res)
	}
}

// TestRunCheckTimeoutKillsTree covers the case the old test could not
// see: a check whose child outlives its sh. `sleep 30 & wait` leaves
// the sleep holding the output pipe, so a timeout that killed only sh
// would block on the pipe until the sleep exited; killing the group
// must cut the run short and still report it.
func TestRunCheckTimeoutKillsTree(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	res := runCheckIn(context.Background(), dir, "sleep 30 & wait", 100*time.Millisecond, checkEnv())
	elapsed := time.Since(start)
	if !res.TimedOut || !res.Failed() {
		t.Errorf("check = %+v, want timed out and failed", res)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the timed-out check took %s; the tree was not killed", elapsed)
	}
}

func TestCheckTimeoutPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cfg   time.Duration
		grant int
		want  time.Duration
	}{
		{"config beats the grant", 3 * time.Second, 20, 3 * time.Second},
		{"the grant beats the default", 0, 20, 20 * time.Minute},
		{"neither is the default", 0, 0, 10 * time.Minute},
	} {
		r := &jobRun{cfg: &Config{CheckTimeout: tc.cfg}, grant: &api.JobGrant{CheckTimeoutMinutes: tc.grant}}
		if got := r.checkTimeout(); got != tc.want {
			t.Errorf("%s: checkTimeout = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTimedOutCheckNamesItsBound(t *testing.T) {
	t.Parallel()
	res := noteTimeout(runCheckIn(context.Background(), t.TempDir(), "echo partial; sleep 30", 500*time.Millisecond, checkEnv()), 20*time.Minute)
	if !res.TimedOut || !strings.HasPrefix(res.Output, "timed out after 20m\n") || !strings.Contains(res.Output, "partial") {
		t.Errorf("result = %+v, want a timeout whose output opens with the compact bound and keeps the output", res)
	}
	if ok := noteTimeout(CheckResult{Output: "ok"}, time.Minute); ok.Output != "ok" {
		t.Errorf("a check that did not time out was changed: %q", ok.Output)
	}
	if s := compactDuration(1500 * time.Millisecond); s != "1.5s" {
		t.Errorf("compactDuration(1.5s) = %q", s)
	}
}

// TestRunCheckPassesWithStragglerHoldingOutput covers a check that ends 0
// on its own but leaves a background process holding its output pipes
// (a "server &" with no redirection): the run is a pass, its tail names
// the straggler, and the process dies with the check's group.
func TestRunCheckPassesWithStragglerHoldingOutput(t *testing.T) {
	dir := t.TempDir()
	res := runCheckIn(context.Background(), dir, "sleep 60 & echo $! > stray; echo done", time.Minute, checkEnv())
	if res.ExitCode != 0 || res.TimedOut || res.Failed() {
		t.Fatalf("check = %+v, want a pass", res)
	}
	assertStragglerNote(t, res.Output)
	waitProcGone(t, readMarkerPID(t, dir, "stray"), "the check's background straggler")
}

// stragglerVar makes TestStragglerHelper the straggler rather than a
// test that does nothing.
const stragglerVar = "RUNCHECK_TEST_STRAGGLER"

// TestStragglerHelper is no test of its own: re-run by a check, it
// leaves the check's process group as setsid(1) would, which macOS
// lacks, records its process id in the file stray and stays, holding
// the check's output.
func TestStragglerHelper(t *testing.T) {
	if os.Getenv(stragglerVar) == "" {
		return
	}
	if _, err := syscall.Setsid(); err != nil {
		t.Fatalf("setsid: %v", err)
	}
	// Renamed into place, so a reader never sees half of it.
	if err := os.WriteFile("stray.tmp", []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("stray.tmp", "stray"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

// stragglerCommand is the shell command that starts TestStragglerHelper
// in the background and waits until it has left the check's group: a
// check whose shell ended sooner would take it along.
func stragglerCommand(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return stragglerVar + "=1 '" + self + "' -test.run='^TestStragglerHelper$' & while [ ! -f stray ]; do sleep 0.05; done; "
}

// TestRunCheckStragglerOutsideGroupPasses covers a straggler that left
// the check's process group (setsid): the check still passes with the
// note, and the note does not claim the process was ended —
// terminateGroup reaches only the command's group, so the test ends the
// straggler itself.
func TestRunCheckStragglerOutsideGroupPasses(t *testing.T) {
	dir := t.TempDir()
	res := runCheckIn(context.Background(), dir, stragglerCommand(t)+"echo done", time.Minute, checkEnv())
	if res.ExitCode != 0 || res.TimedOut || res.Failed() {
		t.Fatalf("check = %+v, want a pass", res)
	}
	assertStragglerNote(t, res.Output)
	killStraggler(t, readMarkerPID(t, dir, "stray"))
}

// TestRunCheckWithStragglerKeepsFailingExit covers a straggler alongside
// a genuine non-zero exit: the exit code stands, whatever the pipes.
func TestRunCheckWithStragglerKeepsFailingExit(t *testing.T) {
	dir := t.TempDir()
	res := runCheckIn(context.Background(), dir, "sleep 60 & echo $! > stray; echo boom >&2; exit 3", time.Minute, checkEnv())
	if res.ExitCode != 3 || !res.Failed() {
		t.Fatalf("check = %+v, want exit 3 and failure", res)
	}
	waitProcGone(t, readMarkerPID(t, dir, "stray"), "the check's background straggler")
}

// TestRunCheckWithStragglerTimesOut covers a straggler that outlives the
// check's time limit while holding its pipes: the run is a timeout, not
// a pass. The straggler left the group, so the test ends it itself.
func TestRunCheckWithStragglerTimesOut(t *testing.T) {
	dir := t.TempDir()
	res := runCheckIn(context.Background(), dir, stragglerCommand(t)+"sleep 60", 10*time.Second, checkEnv())
	if !res.TimedOut || !res.Failed() {
		t.Fatalf("check = %+v, want a timeout and failure", res)
	}
	killStraggler(t, readMarkerPID(t, dir, "stray"))
}

// assertStragglerNote checks that an output tail carries the line a run
// whose command ended 0 gains when a process it started still held the
// pipes, and that the line claims nothing about ending the process:
// brigada stops waiting for the output; a process that left the group
// (setsid) lives on.
func assertStragglerNote(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{"ended with exit 0", "still held its output", "stopped waiting"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want the straggler note naming %q", out, want)
		}
	}
	for _, claim := range []string{"killed", "terminated", "ended the process"} {
		if strings.Contains(out, claim) {
			t.Errorf("output = %q, the note must not claim the straggler was %s", out, claim)
		}
	}
}

// killStraggler ends a process that left its run's group — the runner
// cannot reach it — and waits for it to die.
func killStraggler(t *testing.T, pid int) {
	t.Helper()
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find the straggler: %v", err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("end the straggler: %v", err)
	}
	_, _ = proc.Wait()
	waitProcGone(t, pid, "the straggler")
}

// TestRunCheckEndsWhatItLeftRunning covers a check that passes on its
// own with a child still running in the background (§5.1): the child
// holds none of the check's pipes, so the check returns at once, and it
// dies with the check's group instead of outliving it.
func TestRunCheckEndsWhatItLeftRunning(t *testing.T) {
	dir := t.TempDir()
	res := runCheckIn(context.Background(), dir, `sh -c 'echo $$ > child; sleep 60' >/dev/null 2>&1 </dev/null &
while [ ! -s child ]; do sleep 0.01; done`, time.Minute, checkEnv())
	if res.Failed() {
		t.Fatalf("check = %+v, want a pass", res)
	}
	waitProcGone(t, readMarkerPID(t, dir, "child"), "the check's background child")
}
