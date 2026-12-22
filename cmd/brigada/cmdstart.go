package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// Tests can exercise the drain lift over an in-process API without a
// listener.
var connectStart = connect

func runStart(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("start",
		"brigada start",
		"Start the engine and detached runner with the agents saved by brigada init.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "start takes no arguments, got %q", extra)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	// The detached runner changes directory; pass absolute paths so relative
	// state and config flags still name the files the caller selected.
	var err error
	rt.stateDir, err = filepath.Abs(rt.stateDir)
	if err != nil {
		return fail(stderr, err)
	}
	rt.paths = lifecycle.PathsOf(rt.stateDir)
	if rt.explicitCfg {
		rt.configPath, err = filepath.Abs(rt.configPath)
		if err != nil {
			return fail(stderr, err)
		}
	}
	// An interrupted `stop --engine --drain` leaves its pause standing
	// (§8.3): an engine that still answers has it lifted now, for the
	// already-running path below starts none. The normal path lifts it
	// once its own engine is up.
	drainLifted := false
	engineUp := lifecycle.EngineRunning(ctx, rt.paths.Socket)
	if engineUp {
		liftDrainPause(ctx, rt, stdout, stderr)
		drainLifted = true
	}
	dir := runnerStateDir(rt)
	rec, running, err := runnerstate.Running(dir)
	if err != nil {
		return fail(stderr, err)
	}
	if mode, pending := runnerstate.RestartRequested(dir); pending {
		// A pending request whose starter gave up — Ctrl-C, its hour —
		// left the old runner draining with nobody to start the next
		// one: this start waits the exit out and then starts the runner
		// from the agents file as it stands after the wait (§5.1). The
		// check runs before EnsureRunner, which would queue behind the
		// start.lock the first command still holds.
		if running {
			what := "finishes its running jobs before it exits (--now on the agents command cuts them)"
			if mode == runnerstate.RestartNow {
				what = "stops at once"
			}
			fmt.Fprintf(stdout, "a runner restart is pending: the runner (pid %d) %s; waiting for it, then starting the runner\n", rec.PID, what)
		}
		// The wait ends at the observed runner's exit — or the moment a
		// fresh runner takes over, since another starter may win the race
		// to start it. Then fall through to the normal start path, whose
		// EnsureRunner serializes on start.lock and either starts the
		// runner or reports the one already running. A bare Running check
		// here could catch a fresh runner mid-Acquire holding runner.lock
		// before it overwrote the old pid inside it, and print that old
		// pid as running.
		stale := runnerstate.StalePIDs(dir)
		if rec.PID > 0 {
			stale = append(stale, rec.PID)
		}
		if err := lifecycle.WaitRunnerExit(ctx, dir, stale); err != nil {
			return fail(stderr, fmt.Errorf("waiting for the runner's running jobs to finish: %w", err))
		}
	} else if running {
		fmt.Fprintf(stdout, "runner already running (pid %d)\n", rec.PID)
		if engineUp {
			noteAnotherBuild(ctx, rt, stdout, stderr)
		}
		return 0
	}
	saved, err := runnerstate.LoadAgents(dir)
	if err != nil {
		return fail(stderr, err)
	}
	if len(saved) == 0 {
		return fail(stderr, fmt.Errorf("no saved agents; run brigada init in a repository first"))
	}
	if err := checkBadClassLines(saved); err != nil {
		return fail(stderr, err)
	}
	var agents agentSpecs
	for _, spec := range saved {
		if err := agents.Set(spec); err != nil {
			return fail(stderr, fmt.Errorf("saved agents: %w", err))
		}
	}
	if _, _, err := resolveRunnerAgents(rt, agents.specs, ""); err != nil {
		return fail(stderr, fmt.Errorf("saved agents: %w", err))
	}
	parallel, err := runnerstate.LoadParallel(dir)
	if err != nil {
		return fail(stderr, err)
	}
	if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{
		Socket: rt.paths.Socket, StateDir: rt.stateDir,
		ConfigPath: rt.configForStart(), Binary: initBinary,
	}); err != nil {
		return fail(stderr, err)
	}
	if !drainLifted {
		liftDrainPause(ctx, rt, stdout, stderr)
	}
	result, err := startDetachedRunner(ctx, rt, saved, parallel, "")
	if err != nil {
		return fail(stderr, err)
	}
	if result.Existing {
		fmt.Fprintf(stdout, "runner already running (pid %d)\n", result.Record.PID)
	} else {
		fmt.Fprintf(stdout, "runner started (pid %d); log: %s\n",
			result.Record.PID, filepath.Join(rt.stateDir, "runner.log"))
	}
	if engineUp {
		noteAnotherBuild(ctx, rt, stdout, stderr)
	}
	return 0
}

// noteAnotherBuild prints start's one extra line when the engine that
// answered or a connected runner is another build than this command (or
// reports no version) — the same line status prints. It reads the
// engine's status only, never starting an engine to compare; a status it
// cannot read prints nothing.
func noteAnotherBuild(ctx context.Context, rt *runtime, stdout, stderr io.Writer) {
	client, code := connectStart(ctx, rt, "client", true, stderr)
	if code != 0 {
		return
	}
	st, err := client.Status(ctx)
	if err != nil {
		return
	}
	if line := api.AnotherBuildLine(st.EngineVersion, version.String(), st.RunnerVersions...); line != "" {
		fmt.Fprintln(stdout, line)
	}
}

// liftDrainPause is start's half of §8.3's stopping story: a pause of
// origin `drain` is lifted here through the engine's drain-only lift —
// a resume, with its evaluation of the held wakes — while a user's
// pause is left alone and said to stay. The engine must already answer.
func liftDrainPause(ctx context.Context, rt *runtime, stdout, stderr io.Writer) {
	client, code := connectStart(ctx, rt, "client", true, stderr)
	if code != 0 {
		return // the pause survives; the next start lifts it
	}
	res, err := client.ResumeDrain(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "brigada: lift the drain pause: %v\n", err)
		return
	}
	if res.Resumed {
		fmt.Fprintln(stdout, "engine resumed: the drain pause is lifted")
		return
	}
	st, err := client.Status(ctx)
	if err != nil {
		return
	}
	for _, p := range st.Pauses {
		if p.ProjectID == 0 && p.Origin == engine.PauseOriginUser {
			fmt.Fprintln(stdout, "the engine stays paused (a user's pause); `brigada resume` lifts it")
		}
	}
}

// startDetachedRunner is shared by init, start and agents add, including
// init's restart after changing agents. A restart mode of "drain" or
// "now" hands a running runner the request first. EnsureRunner serializes
// starts and waits for readiness.
func startDetachedRunner(ctx context.Context, rt *runtime, specs []string, parallel int, restart string) (lifecycle.RunnerStartResult, error) {
	args := []string{"--max-parallel", strconv.Itoa(parallel)}
	for _, spec := range specs {
		args = append(args, "--agent", spec)
	}
	return lifecycle.EnsureRunner(ctx, lifecycle.RunnerStartOptions{
		StateDir: rt.stateDir, ConfigPath: rt.configForStart(),
		Binary: initBinary, Args: args, Restart: restart,
	})
}
