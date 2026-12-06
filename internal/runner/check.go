package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// checkTailBytes is how much of the check's output the result keeps
// (§5.5): enough to name the failure, never the whole log — the log
// itself is an artifact.
const checkTailBytes = 4 << 10

// checkKillGrace is how long a timed-out check's Wait keeps collecting
// output after its process group was killed (exec.Cmd.WaitDelay): the
// kill closes the pipes in practice, and the grace bounds the case a
// straggler holds one open anyway.
const checkKillGrace = 3 * time.Second

// defaultCheckTimeout bounds one check run when neither the runner's
// config nor the grant's check_timeout_minutes says otherwise; it keeps
// a hung check from holding the lease forever.
const defaultCheckTimeout = 10 * time.Minute

// checkTimeout is the bound of one check the runner runs: the runner's
// config when it sets one (tests do), else the grant's
// check_timeout_minutes, else the default for a grant from an older
// engine.
func (r *jobRun) checkTimeout() time.Duration {
	if r.cfg.CheckTimeout > 0 {
		return r.cfg.CheckTimeout
	}
	unit := time.Minute
	if r.cfg.checkUnit > 0 {
		unit = r.cfg.checkUnit
	}
	if m := r.grant.CheckTimeoutMinutes; m > 0 {
		return time.Duration(m) * unit
	}
	return 10 * unit
}

// compactDuration renders a bound as short as it reads: 20m, not 20m0s.
func compactDuration(d time.Duration) string {
	if d > 0 && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	}
	return d.String()
}

// noteTimeout puts the bound a timed-out check hit ahead of its output,
// so the failure reason names it. A check that did not time out is
// returned as it was.
func noteTimeout(res CheckResult, timeout time.Duration) CheckResult {
	if res.TimedOut {
		res.Output = "timed out after " + compactDuration(timeout) + "\n" + res.Output
	}
	return res
}

// CheckResult is what the runner reports about a check it ran (§5.5):
// the exit code, whether the timeout cut it short, and the last of its
// output. A non-zero exit is a failed check whatever it printed.
type CheckResult struct {
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Output   string `json:"output_tail"`
	// Log is the whole captured output, for the check log artifact (§9);
	// the tail above is what the result carries.
	Log string `json:"-"`
}

// Failed reports whether the check failed: a non-zero exit or a
// timeout. The kill a timeout performs usually shows up as a non-zero
// exit too, but the timeout is named on its own so a killed check can
// never read as a pass. A check that did not run (no command) has
// neither.
func (c CheckResult) Failed() bool {
	return c.ExitCode != 0 || c.TimedOut
}

// JSON renders the check result for the engine's check_result column.
func (c CheckResult) JSON() string {
	b, err := json.Marshal(c)
	if err != nil {
		return `{"exit_code":-1,"output_tail":"unserializable check result"}`
	}
	return string(b)
}

// runCheck runs the task's check command in dir (§5.5): the runner, not
// the worker, runs it, so the outcome record stays honest. The command
// runs through sh in its own process group; on timeout the whole group
// is killed — killing only sh would leave the check's grandchildren
// (a build, a test binary) holding the output pipe and the run hanging
// — and the last checkTailBytes of its combined output are kept.
//
// The command inherits the runner's whole environment, with env added;
// a task's check goes through runCheckIn with the scrubbed one.
func runCheck(ctx context.Context, dir, command string, timeout time.Duration, env ...string) CheckResult {
	return runCheckIn(ctx, dir, command, timeout, withEnv(nil, env))
}

// runCheckIn is runCheck with the command's complete environment given:
// the credential-scrubbed one a repository's own check runs under
// (Config.commandEnv, §5.8).
func runCheckIn(ctx context.Context, dir, command string, timeout time.Duration, env []string) CheckResult {
	if command == "" {
		return CheckResult{}
	}
	if timeout <= 0 {
		timeout = defaultCheckTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = processGroup()
	// The context's cancel kills the group, not just sh; WaitDelay
	// bounds the wait for the pipes the killed tree can no longer
	// close, so the timeout is enforced whatever the check spawned.
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = checkKillGrace
	out, err := cmd.CombinedOutput()
	res := CheckResult{
		ExitCode: exitCode(err),
		Output:   tailOf(string(out), checkTailBytes),
		Log:      string(out),
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
	}
	return res
}

// checkRecord is the digest of what a check runs (§7.1 "An identical
// tree is not checked again"): its command and the setup the runner runs
// before it. A work or fix job whose check passed reports it with the
// completion, and a land job compares the record of the job that pushed
// the approved head with its own: equal digests mean the same command
// after the same setup. "" when there is no command, which records
// nothing.
func checkRecord(command string, setup *engine.SetupSpec) string {
	if command == "" {
		return ""
	}
	b, err := json.Marshal(struct {
		Command string            `json:"command"`
		Setup   *engine.SetupSpec `json:"setup,omitempty"`
	}{command, setup})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// exitCode reads a command's exit status; -1 when it died to a signal
// or never ran, which a failed check is.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}
