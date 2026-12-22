package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// TestHandoffRunnerDrainGiveUpSaysWhatFollows: a drain's caller that
// gives up — Ctrl-C, or the hour a drain may take — leaves the request
// standing, and the runner honours it regardless; the error names what
// follows: the runner finishes its running jobs and exits, and
// `brigada start` starts the next one (§5.1).
func TestHandoffRunnerDrainGiveUpSaysWhatFollows(t *testing.T) {
	binary := helperRunnerBinary(t)
	state := t.TempDir()
	dir := filepath.Join(state, "runner")
	first, err := EnsureRunner(context.Background(), RunnerStartOptions{StateDir: state, Binary: binary})
	if err != nil {
		t.Fatalf("start the runner: %v", err)
	}
	defer syscall.Kill(first.Record.PID, syscall.SIGTERM)

	// Ctrl-C: a cancelled ctx ends the wait with the recovery named.
	cancelled, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan error, 1)
	go func() { gaveUp <- handoffRunner(cancelled, dir, runnerstate.RestartDrain) }()
	waitFor(t, "the drain request to stand", func() bool {
		_, ok := runnerstate.RestartRequested(dir)
		return ok
	})
	cancel()
	select {
	case err := <-gaveUp:
		if err == nil {
			t.Fatal("the cancelled drain reported success")
		}
		for _, want := range []string{"brigada start", "finishes its running jobs"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the cancelled drain's error %q misses %q", err.Error(), want)
			}
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled drain did not give up")
	}
	if _, running, _ := runnerstate.Running(dir); !running {
		t.Fatal("the cancelled drain took the runner down")
	}

	// The hour: for the test, a deadline far shorter than the jobs'
	// run; the same error shape names the recovery.
	oldWait := restartDrainWait
	restartDrainWait = 300 * time.Millisecond
	t.Cleanup(func() { restartDrainWait = oldWait })
	err = handoffRunner(context.Background(), dir, runnerstate.RestartDrain)
	if err == nil {
		t.Fatal("the short-deadline drain reported success")
	}
	for _, want := range []string{"brigada start", "finishes its running jobs"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the timed-out drain's error %q misses %q", err.Error(), want)
		}
	}
	if _, running, _ := runnerstate.Running(dir); !running {
		t.Fatal("the timed-out drain took the runner down")
	}

	// The hour-expiry path, chained end to end as `brigada start` walks
	// it: the request still stands, the waiting half (WaitRunnerExit)
	// blocks while the old runner's job still holds, and once the job
	// ends the start's EnsureRunner starts a fresh runner alone and the
	// restart request is gone.
	if _, ok := runnerstate.RestartRequested(dir); !ok {
		t.Fatal("the restart request did not survive the hour timeout")
	}
	stale := append(runnerstate.StalePIDs(dir), first.Record.PID)
	exitWait := make(chan error, 1)
	go func() { exitWait <- WaitRunnerExit(context.Background(), dir, stale) }()
	select {
	case err := <-exitWait:
		t.Fatalf("the recovery wait ended %v before the old runner's job finished", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exitWait:
		if err != nil {
			t.Fatalf("WaitRunnerExit after the job ended = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the recovery wait never ended after the old runner's job ended")
	}
	fresh, err := EnsureRunner(context.Background(), RunnerStartOptions{StateDir: state, Binary: binary})
	if err != nil {
		t.Fatalf("the recovery start: %v", err)
	}
	defer syscall.Kill(fresh.Record.PID, syscall.SIGTERM)
	if fresh.Existing || fresh.Record.PID == first.Record.PID {
		t.Fatalf("the recovery start = %+v, want the fresh runner", fresh)
	}
	waitFor(t, "the hour-drained first runner to be gone", func() bool { return procGone(first.Record.PID) })
	if _, ok := runnerstate.RestartRequested(dir); ok {
		t.Fatal("the restart request outlived the hour recovery")
	}
}

// TestWaitRunnerExit: the pending-restart wait returns once the
// observed runner exits, once a fresh runner takes the lock over — a
// second waiting starter can win the race — and unblocks with the
// ctx's error when the waiting caller gives up first.
func TestWaitRunnerExit(t *testing.T) {
	binary := helperRunnerBinary(t)
	state := t.TempDir()
	dir := filepath.Join(state, "runner")
	first, err := EnsureRunner(context.Background(), RunnerStartOptions{StateDir: state, Binary: binary})
	if err != nil {
		t.Fatalf("start the runner: %v", err)
	}
	stale := runnerstate.StalePIDs(dir)

	bgWait := make(chan error, 1)
	go func() { bgWait <- WaitRunnerExit(context.Background(), dir, stale) }()
	select {
	case err := <-bgWait:
		t.Fatalf("WaitRunnerExit returned %v while the runner ran", err)
	case <-time.After(500 * time.Millisecond):
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancelWait := make(chan error, 1)
	go func() { cancelWait <- WaitRunnerExit(ctx, dir, stale) }()
	cancel()
	select {
	case err := <-cancelWait:
		if err == nil {
			t.Fatal("WaitRunnerExit swallowed the ctx's cancellation")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("WaitRunnerExit stayed blocked after its ctx ended")
	}

	// A fresh runner takes over — the observed one is long gone: the
	// wait ends although a runner is running.
	if err := syscall.Kill(first.Record.PID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// procGone counts a zombie child as gone before its exit has released
	// the runner lock, so the next start can still read the dead runner's
	// record as live and return it as Existing. Wait for the lock release
	// too, and require the fresh runner rather than the dead one's record.
	waitFor(t, "the first runner to be gone and its lock released", func() bool {
		if !procGone(first.Record.PID) {
			return false
		}
		_, running, err := runnerstate.Running(dir)
		return err == nil && !running
	})
	second, err := EnsureRunner(context.Background(), RunnerStartOptions{StateDir: state, Binary: binary})
	if err != nil {
		t.Fatalf("start the fresh runner: %v", err)
	}
	if second.Existing || second.Record.PID == first.Record.PID {
		t.Fatalf("the fresh start = %+v, want a fresh runner", second)
	}
	defer syscall.Kill(second.Record.PID, syscall.SIGTERM)
	select {
	case err := <-bgWait:
		if err != nil {
			t.Fatalf("WaitRunnerExit = %v after the fresh takeover, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("WaitRunnerExit stayed blocked after the fresh takeover")
	}

	// And with no fresh runner, the exit itself ends the wait.
	stale = runnerstate.StalePIDs(dir)
	goneWait := make(chan error, 1)
	go func() { goneWait <- WaitRunnerExit(context.Background(), dir, stale) }()
	if err := syscall.Kill(second.Record.PID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-goneWait:
		if err != nil {
			t.Fatalf("WaitRunnerExit = %v after the runner exited, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("WaitRunnerExit stayed blocked after the runner exited")
	}
}
