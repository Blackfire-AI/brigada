package engine

import (
	"fmt"
	"slices"
	"time"
)

// A check that could not run (§5.5): what the runner that reruns it and
// the engine that sizes the job's hard cap and parks its task share.

// CheckEnvExitCode is the exit code (EX_TEMPFAIL) reserved for a check
// that could not run: something it needs is missing or exhausted, and it
// judged nothing. The code is the only signal; output is never read for it.
const CheckEnvExitCode = 75

// ErrorKindCheckEnv sorts a completion's Error as a check that could not
// run on any of its runs (§5.5). The worker's run was sound and its
// branch is published, so the failure is no verdict on the work or the
// agent: it never counts toward the failure streak, and it is not
// retried, since a retry would start over from the job's own seed. The
// task parks for the foreman, its task_failed naming the branch. On a land
// job it is an environment failure of the landing, of class landEnvCheck
// (§7.1): nothing is pushed, and land_retry takes the task.
const ErrorKindCheckEnv = "check_env"

// checkRerunWaits is how long the runner waits before each rerun of a
// check that could not run, from the end of the run before it.
var checkRerunWaits = [...]time.Duration{time.Minute, 5 * time.Minute}

// CheckRerunWaits are the waits before the reruns of a check that could
// not run, in order: one rerun for each.
func CheckRerunWaits() []time.Duration { return slices.Clone(checkRerunWaits[:]) }

// CheckEnvError is the message of a completion of kind ErrorKindCheckEnv,
// after runs runs. It never carries the output, which the check log keeps.
func CheckEnvError(runs int) string {
	return fmt.Sprintf("the check could not run: exit %d on %d runs", CheckEnvExitCode, runs)
}

// checkRunsMax is how many times the runner runs one check at most.
const checkRunsMax = int64(len(checkRerunWaits)) + 1

// checkWaitsTotal is what the waits before all the reruns add up to.
func checkWaitsTotal() time.Duration {
	var sum time.Duration
	for _, d := range checkRerunWaits {
		sum += d
	}
	return sum
}
