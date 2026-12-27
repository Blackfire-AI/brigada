package runner

import (
	"context"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// couldNotRun reports whether the check says that it could not run and
// judged nothing (§5.5): its process started, ended by itself within its
// time, and exited with the reserved code. A timeout, a signal (exit code
// -1) and every other non-zero code are a failed check.
func (c CheckResult) couldNotRun() bool {
	return c.ExitCode == engine.CheckEnvExitCode && !c.TimedOut && !c.notStarted
}

// checkWithReruns runs the project's check in dir as checkInSlot does, and
// runs it again while it could not run (§5.5): one rerun after each of
// engine.CheckRerunWaits, counted from the end of the run before it. The
// check slot is given back for each wait and taken again after it; the
// setup is not run again. check is the last run's result, still one that
// could not run when every rerun ended so, and runs is how many were made.
//
// ran is false when the context ended a wait, for a slot or for a rerun:
// the run is over, and there is no check result to read.
func (r *jobRun) checkWithReruns(ctx context.Context, dir string) (check CheckResult, runs int, ran bool) {
	waits := engine.CheckRerunWaits()
	for {
		if check, ran = r.checkInSlot(ctx, dir); !ran {
			return CheckResult{}, runs, false
		}
		runs++
		if !check.couldNotRun() || runs > len(waits) {
			return check, runs, true
		}
		wait := waits[runs-1]
		r.cfg.Log.WarnContext(ctx, "the check could not run; running it again after a wait",
			"job_id", r.grant.JobID, "exit_code", check.ExitCode, "run", runs, "wait", wait)
		if !r.waitCheckRerun(ctx, wait) {
			return CheckResult{}, runs, false
		}
	}
}

// waitCheckRerun waits d before a check's rerun, on the run's clock unless
// the Config carries a wait of its own. False means the context ended it.
func (r *jobRun) waitCheckRerun(ctx context.Context, d time.Duration) bool {
	if r.cfg.checkRerunWait != nil {
		return r.cfg.checkRerunWait(ctx, d)
	}
	return r.waitOnClock(ctx, d)
}

// finishCheckEnv completes the job whose check could not run on any of its
// runs (§5.5): an error of kind engine.ErrorKindCheckEnv, with the branch
// finishDone already published and its size against the task's base. No
// check result goes with it, since the check judged nothing.
func (r *jobRun) finishCheckEnv(ctx context.Context, ws *workspace, runs int) {
	comp := api.Completion{
		Error:     engine.CheckEnvError(runs),
		ErrorKind: engine.ErrorKindCheckEnv,
		SessionID: r.sessionIDOf(),
		Branch:    ws.branch,
	}
	// The size is a note for the foreman, never the job's: a failure to
	// read it is logged and the completion goes without.
	if ds, err := ws.diffstat(ctx, r.grant.BaseRef); err != nil {
		r.cfg.Log.WarnContext(ctx, "read the diffstat of the branch whose check could not run", "job_id", r.grant.JobID, "err", err)
	} else {
		comp.FilesChanged, comp.LinesAdded, comp.LinesRemoved = int64(ds.Files), int64(ds.Added), int64(ds.Removed)
	}
	r.deliverError(ctx, comp)
}
