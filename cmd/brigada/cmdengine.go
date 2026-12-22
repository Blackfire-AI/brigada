package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// runEngine is the engine role (§13): the store, the rules and the API
// on the Unix socket, one instance per state directory, until it is
// stopped, it fails, or it has been idle long enough. Meant to run in
// the background — a client that needs it starts it detached (§13).
func runEngine(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("engine",
		"brigada engine [--idle-minutes N]",
		"Run the engine and its API on the Unix socket.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	var idleMinutes float64
	fs.Float64Var(&idleMinutes, "idle-minutes", 0,
		"exit after this many minutes with no live jobs and no connected requests (default 30; config file's idle_minutes in between)")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if args := fs.Args(); len(args) > 0 {
		return usagef(stderr, "engine takes no arguments, got %q", args)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	if code := moveToStateDir(rt, stderr); code != 0 {
		return code
	}
	idle := time.Duration(0)
	switch {
	case idleMinutes > 0:
		idle = time.Duration(idleMinutes * float64(time.Minute))
	case rt.file.IdleMinutes > 0:
		idle = time.Duration(rt.file.IdleMinutes * float64(time.Minute))
	}
	err := lifecycle.Run(ctx, engineConfig(rt, idle))
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintln(stdout, "engine stopped")
	return 0
}

// engineConfig is the lifecycle.Config `brigada engine` runs with: the
// state directory, the idle time and every setting and reference of the
// machine config the engine reads.
func engineConfig(rt *runtime, idle time.Duration) lifecycle.Config {
	return lifecycle.Config{
		StateDir: rt.stateDir,
		Idle:     idle,
		Caps:     rt.file.Caps,
		Notify:   rt.file.Notify,

		NotifyWebhook: rt.file.NotifyWebhook,
		Warnings:      rt.file.Warnings,
		SnapshotDir:   rt.file.SnapshotDir,
		Retention:     time.Duration(rt.file.RetentionDays) * 24 * time.Hour,
		TaskAutoRetry: rt.file.TaskAutoRetry,
		Rounds:        rt.file.Rounds,
		TimeCaps:      rt.file.TimeCaps,
		Review:        rt.file.Review,

		ForemanWakeBudget: rt.file.ForemanWakesPerDay,
		DefaultReviewer:   rt.file.DefaultReviewer,
		TrackerTokens:     rt.file.TrackerTokens,

		TrackerWriteTokens:     rt.file.TrackerWriteTokens,
		TrackerRoleWriteTokens: rt.file.TrackerRoleWriteTokens,
	}
}
