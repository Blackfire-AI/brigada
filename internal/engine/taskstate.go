package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// Task states (§6.1): the road a task walks, and the places it can
// wait. checking is the runner's own step between a done worker and the
// completion that carries the check's result; the engine sees the two as
// one completion, so it never sets checking itself.
const (
	taskPending      = "pending"
	taskReady        = "ready"
	taskRunning      = "running"
	taskChecking     = "checking"
	taskReviewing    = "reviewing"
	taskDone         = "done"
	taskNeedsForeman = "needs_foreman"
	taskNeedsUser    = "needs_user"
	taskFailed       = "failed"
	taskCancelled    = "cancelled"
	taskRetired      = "retired"
)

// Plan states (§6.2) the engine sets: active from its creation, done
// when every task of it is done.
const planDone = "done"

// classImplement is the one class the review policy applies to (§7):
// every other class ends its work the same way — done when the run is
// done, no review. The class set stays open (§6.3).
const classImplement = "implement"

// The result block's statuses the state machine acts on (§5.4): the
// worker's three, plus the runner's check_failed for a done run whose
// check the runner ran and failed (§5.5) — the runner rewrites the
// block's status, so the engine reads one word either way.
const (
	workerDone        = "done"
	workerFailed      = "failed"
	workerNeedsHelp   = "needs_help"
	workerCheckFailed = "check_failed"
)

// The review's verdict block (§7): approve or changes, plus findings.
const (
	verdictApprove = "approve"
	verdictChanges = "changes"
)

// minSubstantiveFindings is how much findings text an approve must
// carry to count (§7): an approve below it is a lazy approval, which
// must not inflate the outcome record, so it reads as no verdict and
// waits for the foreman like any other unusable review.
const minSubstantiveFindings = 80

// ErrorKindInfra sorts a completion's Error as an infrastructure
// failure of the job's own plumbing (§3's transient error, the class a
// failed setup holds, §5.7): the runner could not fetch the
// repository's remote — the network not up yet in the seconds after a
// wake, a host that will not resolve, an outage of hours — or its CLI
// could not be built, started or connected. The engine retries the job
// on the infra backoff (§5.1), and neither the agent nor a round is
// charged.
const ErrorKindInfra = "infra"

// ErrorKindPublish sorts a completion's Error as a failure in the
// runner's publish step after the CLI finished (§5.4): the worker's
// branch could not be pushed to the remote — the lease refused it
// because the branch moved since the job started, or the push failed
// for another reason. The worker's own run was sound, so the failure
// is no verdict on the agent. The engine retries a work or fix job
// once (retryPublishFailureTx), then parks it for the foreman.
const ErrorKindPublish = "publish"

// ErrorKindBranchGuard sorts a completion's Error as the runner's branch
// guard refusing the worktree before it committed the result (§5.2):
// the worker left the task branch — another branch, a detached HEAD —
// or left the job's base, or, on a task whose lease carries tool
// grants, made commits of its own. It is a verdict on the run, not on
// the agent's health, so like a publish failure it never counts toward
// the failure streak; unlike one it is not retried, since a re-run
// would most likely do the same: the task parks for the foreman.
const ErrorKindBranchGuard = "branch_guard"

// taskRunningTx moves a task off ready when one of its jobs is leased
// (§6.1): running while the work happens. A fix round's lease also takes
// the task back out of reviewing (§3): the review asked for changes, the
// fix job on the author's session is the answer, and the task runs
// again. Every other task already past ready — reviewing under its
// review job, parked at needs_foreman by an earlier completion — keeps
// its state; only the road's first step is the lease's to take.
func taskRunningTx(tx *sql.Tx, j *jobRow, now time.Time) error {
	query := `UPDATE tasks SET state = ?, updated_at = ? WHERE id = ? AND state = ?`
	args := []any{taskRunning, fmtTime(now), j.TaskID, taskReady}
	if j.Kind == KindFix {
		query = `UPDATE tasks SET state = ?, updated_at = ? WHERE id = ? AND state IN (?, ?)`
		args = append(args[:3], taskReady, taskReviewing)
	}
	res, err := tx.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("mark task %d running: %w", j.TaskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark task %d running: %w", j.TaskID, err)
	}
	if n == 0 {
		return nil
	}
	_, err = appendEventTx(tx, evTaskRunning, j.ProjectID, j.TaskID, j.ID,
		eventPayload{Status: taskRunning}, now)
	return err
}

// taskConflictRoundTx takes a done task back to running for its conflict
// round (§6.1, §7.1): the one edge from done into the work cycle, taken
// by the land rule's conflict. The task keeps its attempt, its branch and
// its history; the round's fix job goes on to reviewing and done as any
// fix round does.
func taskConflictRoundTx(tx *sql.Tx, taskID int64, now time.Time) error {
	res, err := tx.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ? AND state = ?`,
		taskRunning, fmtTime(now), taskID, taskDone)
	if err != nil {
		return fmt.Errorf("return task %d to running for its conflict round: %w", taskID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("return task %d to running for its conflict round: %w", taskID, err)
	} else if n == 0 {
		return fmt.Errorf("return task %d to running for its conflict round: the task is not done", taskID)
	}
	return nil
}

// taskAfterCompletionTx moves a task's state after one of its jobs
// completed (§3, §6.1, §7), inside the completion's own transaction:
//
//   - a work or fix job of an implement task that ended done with its
//     check passed moves the task to reviewing and queues its review
//     job;
//   - a work or fix job of any other class that ended done finishes the
//     task;
//   - a failed check of an implement task with rounds left queues a fix
//     round on the author's session (§3); spent rounds and worker failures
//     try the next tier with a fresh attempt before parking at needs_foreman;
//   - needs_help, stopped runs and errors the retry rules declined go
//     straight to the foreman (§3);
//   - a review job's verdict finishes the task, asks for a fix round,
//     or names itself unusable and retries on another agent of the
//     cycle's bounded set (§7).
//
// A classified transient work failure can instead spend the first restart
// on another eligible agent, before any failure judgment is emitted (§3).
func (e *Engine) taskAfterCompletionTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	// A task waiting on a stop-running restart (§5.6) takes it now, the
	// job settled: the stopped run's stalled completion — or any other
	// ending — queues the fresh attempt, seeded from the branch the run
	// pushed, instead of routing to the foreman.
	if job.Key == fmt.Sprintf("task:%d", job.TaskID) {
		if consumed, err := e.consumeStopPendingTx(tx, job.ProjectID, job.TaskID, stopSeed(job, c), now); err != nil || consumed {
			return err
		}
	}
	switch job.Kind {
	case KindWork, KindFix:
		var class string
		if err := tx.QueryRow("SELECT class FROM tasks WHERE id = ?", job.TaskID).Scan(&class); err != nil {
			return fmt.Errorf("read task %d: %w", job.TaskID, err)
		}
		return e.workCompletedTx(tx, job, c, class, now)
	case KindReview:
		return e.reviewCompletedTx(tx, job, c, now)
	case KindLand:
		// A land job that ended without a record — lost to its runner too
		// many times (§3) — parks the task like any failed landing: the
		// reason, the needs-you entry and the foreman's wake.
		return e.landCompletedTx(tx, job, c, now)
	default:
		return nil // a foreman turn belongs to no task (§4)
	}
}

// workCompletedTx applies a work or fix job's completion to its task.
func (e *Engine) workCompletedTx(tx *sql.Tx, job *jobRow, c Completion, class string, now time.Time) error {
	// Retry only classified CLI errors or terminal runner loss. A result
	// contract failure, stopped run or failed check belongs to its own path.
	if c.Error != "" {
		switch {
		case c.ErrorKind == ErrorKindSetup:
			if retried, err := e.retrySetupFailureTx(tx, job, c, now); err != nil || retried {
				return err
			}
		case c.ErrorKind == ErrorKindInfra:
			if retried, err := e.retryInfraFailureTx(tx, job, c, now); err != nil || retried {
				return err
			}
		case c.ErrorKind == ErrorKindPublish:
			if retried, err := e.retryPublishFailureTx(tx, job, c, now); err != nil || retried {
				return err
			}
		case c.ErrorKind == ErrorKindBranchGuard:
			// The branch guard refused the worktree (§5.2): never
			// retried — a re-run would most likely do the same — so the
			// task parks for the foreman below, with the guard's words.
		case transientCLIError(c.ErrorKind):
			if retried, err := e.autoRestartTaskTx(tx, job, c.ErrorKind, c.Error, now); err != nil || retried {
				return err
			}
		}
	}
	wr, haveResult := parseWorkerResult(c.Result)
	// Discoveries (§5.4) reach the foreman's inbox whatever the task does
	// next, so a park in this same completion carries them in its wake.
	// They never wake the foreman alone: a later wake delivers them with
	// the rest of the inbox (§4.2).
	if haveResult && wr.Discoveries != "" {
		if err := inboxEventTx(tx, evTaskDiscoveries, job.ProjectID, job.TaskID, job.ID,
			eventPayload{Discoveries: boundNote(wr.Discoveries)}, now); err != nil {
			return err
		}
	}
	// The task's branch follows the work that certainly shipped (§6.4):
	// a done run's, a check-failed run's too — the push precedes the
	// check (§5.5) — so those completions repoint it, each to the branch
	// the engine named the job (a restart's branch above all, so the
	// review behind it reads the new attempt's work). Nothing else
	// moves it: a questioning or failed run pushed nothing, and a
	// stopped one's push is a rescue of half-made work, not a result —
	// its branch, a restart's especially, may hold no work at all. The
	// value is the job's, not the result block's: the branch is the
	// engine's to name (§5.1), and the runner fills the block with this
	// same name when the worker left it empty.
	if job.Branch != "" && haveResult &&
		(wr.Status == workerDone || wr.Status == workerCheckFailed || !checkPassed(c.CheckResult)) {
		if _, err := tx.Exec(`UPDATE tasks SET branch = ?, updated_at = ? WHERE id = ?`,
			job.Branch, fmtTime(now), job.TaskID); err != nil {
			return fmt.Errorf("record the branch of task %d: %w", job.TaskID, err)
		}
	}
	// A conflict round's result names the head of the conflict ref the
	// runner merged (§7.1): kept on the job, so the review after the
	// round can name the merged head it judges against.
	if job.ConflictRef != "" {
		var mh struct {
			MergedHead string `json:"merged_head"`
		}
		if json.Unmarshal([]byte(c.Result), &mh) == nil && mh.MergedHead != "" {
			if _, err := tx.Exec(`UPDATE jobs SET merged_head = ? WHERE id = ?`, mh.MergedHead, job.ID); err != nil {
				return fmt.Errorf("record the merged head of job %d: %w", job.ID, err)
			}
		}
	}
	// The task's real changed paths (§6.3, §7.1) follow the work that
	// shipped: recorded when the runner reported them, so the land
	// gate's protected-path rule matches the paths the work touched,
	// not the spec's words. A later round of the same attempt reports
	// them again, its done overwriting the earlier set whole.
	var cp struct {
		ChangedPaths []string `json:"changed_paths"`
		// Unchanged is the runner's word that the done branch changes
		// nothing against the base (§14.2).
		Unchanged bool `json:"unchanged"`
	}
	if haveResult {
		if json.Unmarshal([]byte(c.Result), &cp) == nil && cp.ChangedPaths != nil {
			if b, err := json.Marshal(cp.ChangedPaths); err == nil {
				if _, err := tx.Exec(`UPDATE tasks SET changed_paths = ?, updated_at = ? WHERE id = ?`,
					string(b), fmtTime(now), job.TaskID); err != nil {
					return fmt.Errorf("record the changed paths of task %d: %w", job.TaskID, err)
				}
			}
		}
	}
	// A retro that found nothing to change (§14.2) is a result: the
	// engine retires it, with no review and no landing.
	noChangeRetro := false
	if haveResult && wr.Status == workerDone && cp.Unchanged {
		retro, err := retroTaskTx(tx, job.TaskID)
		if err != nil {
			return err
		}
		noChangeRetro = retro
	}
	switch {
	case noChangeRetro:
		// Its outside findings are kept from this result, read by no
		// reviewer (§14.2).
		if err := recordRetroOutsideTx(tx, job.ProjectID, job.TaskID, job.ID, c.Result, true, now); err != nil {
			return err
		}
		_, err := e.retireTx(tx, job.ProjectID, []int64{job.TaskID}, RetroNoChange, RetireByEngine, now)
		return err
	case !haveResult || (wr.Status != workerDone && wr.Status != workerCheckFailed && wr.Status != workerNeedsHelp):
		// A failure the retry policy could not carry, a stopped run, or
		// a block that never parsed: all
		// the foreman's to judge (§3, §5.6), each with what the run
		// said for itself.
		reason := wr.Summary
		if reason == "" {
			reason = wr.Reason
		}
		if reason == "" {
			reason = c.Error
		}
		if reason == "" {
			reason = "no result block"
		}
		if c.ErrorKind == ErrorKindInfra {
			// The infra retries are spent (§5.1): the outage, not the
			// work, is what the foreman and the needs-you queue read.
			reason = infraOutageText(c.Error)
		}
		if c.ErrorKind == ErrorKindPublish {
			// The one publish retry is spent (§5.4): the push, not the
			// work, failed, and the work is still the runner's alone.
			reason = publishFailureText(job, c.Error)
		}
		if c.Error == "" && c.Outcome == "" && (wr.Status == workerFailed || !haveResult) {
			why := workerFailed
			if !haveResult {
				why = "no-result"
			}
			// A missing result may be the runner's own fault: it climbs
			// the effort steps but never raises the tier (§8).
			if bumped, err := e.escalateTierTx(tx, job, why, reason, haveResult, now); err != nil || bumped {
				return err
			}
		}
		// A time-capped or stalled run names where its work sits and
		// how big it is (§5.6), so the foreman can choose a restart that
		// continues from it.
		p := eventPayload{Reason: boundNote(reason)}
		if branch, ds := stoppedRunWork(job, c); branch != "" {
			p.Branch, p.FilesChanged, p.LinesAdded, p.LinesRemoved = branch, ds.Files, ds.Added, ds.Removed
		}
		return e.needsForemanTx(tx, job, evTaskFailed, p, now)
	case wr.Status == workerNeedsHelp:
		// §3: the question is the foreman's to answer, verbatim.
		return e.needsForemanTx(tx, job, evTaskNeedsHelp, eventPayload{Question: boundNote(wr.Question)}, now)
	case wr.Status == workerCheckFailed || !checkPassed(c.CheckResult):
		// The check the runner ran failed (§5.5) — the runner says so
		// itself, or the done carries a failed check result. The tail
		// names the failure; a check that left no usable report is not
		// a pass either.
		tail := checkTail(c.CheckResult)
		if tail == "" {
			tail = wr.Summary
		}
		cmd, err := taskCheckTx(tx, job.TaskID)
		if err != nil {
			return err
		}
		co, ran := parseCheckResult(c.CheckResult)
		failure := &checkFailure{Cmd: cmd, ExitCode: co.ExitCode, TimedOut: co.TimedOut, Output: co.Output}
		if !ran {
			// The runner said the check failed but sent no report: no
			// exit code to quote.
			failure.ExitCode = -1
		}
		feedback := tail
		if ran {
			feedback = failure.feedback()
		}
		if class != classImplement {
			// No fix rounds behind any other class (§7: a review-class
			// task has none unless asked): the failure is the foreman's.
			return e.needsForemanTx(tx, job, evTaskCheckFailed, failure.payload(boundNote(tail)), now)
		}
		// §3: the failed check is a fix round's to answer, with the
		// check's own command, exit code and output as the feedback; the
		// event keeps them for the history whatever follows.
		if _, err := appendEventTx(tx, evTaskCheckFailed, job.ProjectID, job.TaskID, job.ID,
			failure.payload(boundNote(tail)), now); err != nil {
			return err
		}
		note := wr.Summary
		if note == "" {
			note = tail
		}
		return e.queueFixRoundTx(tx, job, roundFix, feedback, note, failure, now)
	case class != classImplement:
		// No review behind any other class (§7): done is done.
		return e.taskDoneTx(tx, job, now)
	default:
		return e.queueReviewTx(tx, job, wr, c.CheckResult, now)
	}
}

// retrySetupFailureTx answers a failed setup (§5.7) like a transient error
// (§3): the work job is queued again, up to setupRetries times, on any
// eligible agent — the environment failed, not the agent, and no fix round
// or agent health is charged. A fix job, or a task whose retries are spent,
// falls through to the foreman's park with the failure as its reason.
func (e *Engine) retrySetupFailureTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) (bool, error) {
	if job.Kind != KindWork {
		return false, nil
	}
	failed, err := setupRetryCountTx(tx, job.TaskID)
	if err != nil {
		return false, err
	}
	if failed > setupRetries {
		return false, nil
	}
	// The retry is a fresh attempt that spends no restart (§5.7): the
	// restart cap neither gates nor counts it, so the work job's own
	// transient restart stays available after it.
	reason := boundNote(c.Error)
	note := reason + "\nThe environment failed before any work was judged; nothing of the previous attempt is lost or to be fixed."
	r, err := e.queueTaskRestartTx(tx, job.ProjectID, job.TaskID, note, 0, true, now.Add(retryDelayFor(failed)), now)
	if err != nil {
		return false, err
	}
	_, err = appendEventTx(tx, evTaskRestarted, job.ProjectID, job.TaskID, r.JobID,
		eventPayload{Status: taskReady, Run: int64(r.Run), Reason: reason, Caller: RestartAuto}, now)
	return err == nil, err
}

// retryDelays is the growing pause a retried job must wait out before it
// may be leased again, indexed by the consecutive failure (1 = first):
// a network that is not up in the seconds after a wake needs time to
// come back, and a longer outage must not be hammered every second
// (issue #46). The sequence tops out at a couple of minutes, long enough
// to cover a wake. Setup retries (§5.7), a fix round's transient retry
// (its first step) and the foreman's re-wake (§4.2) wait on this table;
// a work job's transient restart on another agent waits on none, and
// infrastructure failures wait on their own, minutes-scale one below
// (§5.1).
var retryDelays = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute}

// retryDelayFor is the pause before the consecutive-th retry: 5s after
// the first failure, then 15s, 45s and 2m, capped at 2m. A count of zero
// or less — no failure yet — is no pause.
func retryDelayFor(consecutive int) time.Duration {
	if consecutive <= 0 {
		return 0
	}
	i := consecutive - 1
	if i >= len(retryDelays) {
		i = len(retryDelays) - 1
	}
	return retryDelays[i]
}

// infraRetryDelays is the growing pause an infrastructure failure waits
// out before its retry may be leased, indexed by the consecutive
// failure (1 = first). Minutes, not seconds: an outage — a host that
// slept, a network down for an hour — outlasts any seconds-scale table,
// so the infra class has a table of its own, separate from the short
// 5s..2m one (§5.7), and the sequence tops out at 15m and stays there
// while the retry window (§5.1) lasts.
var infraRetryDelays = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// infraRetryWindow bounds the infra retries by elapsed time (§5.1): a
// run of infra failures that has filled this window from its first
// failure is spent, and the next one goes to the foreman with the
// outage as its reason. Hours, because an outage that outlasts it is an
// outage a person should hear of.
const infraRetryWindow = 3 * time.Hour

// infraDelayFor is the pause before the consecutive-th infra retry: 1m
// after the first failure, then 2m, 5m and 15m, capped at 15m. A count
// of zero or less — no failure yet — is no pause.
func infraDelayFor(consecutive int) time.Duration {
	if consecutive <= 0 {
		return 0
	}
	i := consecutive - 1
	if i >= len(infraRetryDelays) {
		i = len(infraRetryDelays) - 1
	}
	return infraRetryDelays[i]
}

// infraStreakTx measures a key's current run of consecutive
// infrastructure failures (§5.1): how many of the key's jobs, newest
// first, ended failed on the infra kind before a job that ended any
// other way, and when the run began (the creation of its oldest
// member). The completing failure is already written, so the streak
// counts it. Zero when the key's latest job did not fail on the
// infrastructure.
func infraStreakTx(tx *sql.Tx, key string) (n int, began string, err error) {
	rows, err := tx.Query(`SELECT status, COALESCE(error_kind, ''), created_at FROM jobs
		WHERE key = ? ORDER BY id DESC`, key)
	if err != nil {
		return 0, "", fmt.Errorf("read the jobs of key %s: %w", key, err)
	}
	defer rows.Close()
	for rows.Next() {
		var status, kind, created string
		if err := rows.Scan(&status, &kind, &created); err != nil {
			return 0, "", fmt.Errorf("read the jobs of key %s: %w", key, err)
		}
		// A publish failure is not an infra failure: it ends the streak.
		if status != statusFailed || kind != ErrorKindInfra {
			break
		}
		n++
		began = created
	}
	return n, began, rows.Err()
}

// infraStreakSpent reports whether an infra streak has filled the retry
// window (§5.1): the time elapsed since its first failure, less held —
// the time a dispatch pause held the key since then (§8.3 "Clocks") —
// is past infraRetryWindow, so the failure being answered is not
// retried again. An empty began — no streak — is never spent.
func infraStreakSpent(began string, now time.Time, held time.Duration) bool {
	if began == "" {
		return false
	}
	first, err := parseTime(began)
	if err != nil {
		return false
	}
	return now.Sub(first)-held > infraRetryWindow
}

// infraStreakSpentTx is the infra-retry window check every streak
// shares — a task job's retry, the foreman wake and the plan review's
// retry (§5.1) — with the window shifted by the time a pause of the
// project or the engine held the streak (§8.3 "Clocks"): the union of
// the scope's pause intervals since the streak began, overlapping
// pauses counted once. The streak's start is its oldest failed job's
// creation, so the held time is computed against it rather than
// stored: a streak whose wake the pause held with no job queued is
// shifted the same as one whose retry waited queued, and a pause by
// itself never spends the window.
func infraStreakSpentTx(tx *sql.Tx, project int64, began string, now time.Time) (bool, error) {
	if began == "" {
		return false, nil
	}
	first, err := parseTime(began)
	if err != nil {
		return false, nil
	}
	held, err := heldSinceTx(tx, project, first, now)
	if err != nil {
		return false, err
	}
	return infraStreakSpent(began, now, held), nil
}

// infraOutageText words the park of an infra streak the retry window
// gave up on (§5.1): the outage, its bound, and the failure's own words
// — the needs-you queue's line names the outage, not a task failure
// (§10).
func infraOutageText(text string) string {
	return fmt.Sprintf("the network outage outlasted the %s infra retry window: %s",
		capText(infraRetryWindow), boundNote(text))
}

// retryInfraFailureTx answers an infrastructure failure of the job's
// own plumbing (§5.1): a work or fix job (a review job's failure is
// answered by retryReviewInfraTx, a plan review's by
// retryPlanReviewInfraTx) is queued again on the same
// key — the same question, the same placement, held out of leasing for
// the infra backoff's not-before — until the streak fills the retry
// window. The network or the remote failed, not the work: the task
// keeps its state, no restart, round or foreman wake is spent, and the
// agent's health is not charged. A spent window, or a kind with no
// infra retry of its own, falls through to the foreman's park with the
// outage as its reason.
func (e *Engine) retryInfraFailureTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) (bool, error) {
	switch job.Kind {
	case KindWork, KindFix:
	default:
		return false, nil
	}
	streak, began, err := infraStreakTx(tx, job.Key)
	if err != nil {
		return false, err
	}
	spent, err := infraStreakSpentTx(tx, job.ProjectID, began, now)
	if err != nil {
		return false, err
	}
	if streak == 0 || spent {
		return false, nil
	}
	p := SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		TaskID:        job.TaskID,
		Kind:          job.Kind,
		Mode:          job.Mode,
		Prompt:        job.Prompt,
		PromptMeta:    job.PromptMeta,
		Harness:       job.Harness,
		Labels:        jobLabels(job),
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: job.ExcludeAgents,
		RequireAgent:  job.RequireAgent,
		NotBefore:     now.Add(infraDelayFor(streak)),
	}
	if job.Kind == KindFix {
		// The round was never attempted, so the retry spends none of
		// the task's rounds (§3), like the transient CLI retry.
		p.Round = roundNone
	}
	// The completing job freed the key earlier in this transaction, so
	// no live job can hold this submit; an answer but a created job is
	// an error, not a silent loss of the retry.
	sr, err := e.submitTx(tx, p, now)
	if err != nil {
		return false, err
	}
	if sr.Answer != AnsCreated {
		return false, fmt.Errorf("queue the infra retry of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	_, err = appendEventTx(tx, evTaskInfraRetry, job.ProjectID, job.TaskID, sr.JobID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(c.Error)}, now)
	return err == nil, err
}

// publishFailureText words the park of a publish failure whose one
// retry is spent (§5.4): a lease refusal or another push failure, and
// that the worker's work is on the job's branch in the runner's local
// worktree, not on the remote.
func publishFailureText(job *jobRow, text string) string {
	what := "the push failed"
	if strings.Contains(text, "lease refused") {
		what = "the lease refused the push: the branch moved on the remote since the job started"
	}
	branch := "the job's branch"
	if job.Branch != "" {
		branch = "the job's branch " + job.Branch
	}
	return fmt.Sprintf("publish failure, retried once: %s; the worker's work is on %s locally, not on the remote: %s",
		what, branch, boundNote(text))
}

// retryPublishFailureTx answers a publish failure of a work or fix job
// (§5.4): the worker's run was sound but the runner could not push its
// branch, so the job is queued again once on the same key — the same
// question, the same placement and labels, leasable at once with no
// infra backoff — and a fix round's retry spends no round. A publish
// failure whose key's newest terminal job before it was itself a
// publish failure is not retried: it falls through to the foreman's
// park, with no restart and no tier escalation.
func (e *Engine) retryPublishFailureTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) (bool, error) {
	switch job.Kind {
	case KindWork, KindFix:
	default:
		return false, nil
	}
	var status, kind string
	err := tx.QueryRow(`SELECT status, COALESCE(error_kind, '') FROM jobs
		WHERE key = ? AND id < ? AND status IN (?, ?, ?, ?)
		ORDER BY id DESC LIMIT 1`, job.Key, job.ID,
		statusDone, statusFailed, statusCancelled, statusStalled).Scan(&status, &kind)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return false, fmt.Errorf("read the jobs of key %s: %w", job.Key, err)
	case status == statusFailed && kind == ErrorKindPublish:
		return false, nil // the one retry is spent
	}
	p := SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		TaskID:        job.TaskID,
		Kind:          job.Kind,
		Mode:          job.Mode,
		Prompt:        job.Prompt,
		PromptMeta:    job.PromptMeta,
		Harness:       job.Harness,
		Labels:        jobLabels(job),
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: job.ExcludeAgents,
		RequireAgent:  job.RequireAgent,
		NotBefore:     now,
	}
	if job.Kind == KindFix {
		// The round's work was done but never published, so the retry
		// spends none of the task's rounds (§3).
		p.Round = roundNone
	}
	sr, err := e.submitTx(tx, p, now)
	if err != nil {
		return false, err
	}
	if sr.Answer != AnsCreated {
		return false, fmt.Errorf("queue the publish retry of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	_, err = appendEventTx(tx, evTaskPublishRetry, job.ProjectID, job.TaskID, sr.JobID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(c.Error)}, now)
	return err == nil, err
}

// retryReviewInfraTx answers a review job that failed on the job's own
// plumbing (§5.1) as a work job's infra failure is answered: the same
// question is requeued on the review's key — the same prompt, the same
// exclusions, held out of leasing for the infra backoff's not-before —
// until the streak fills the retry window. The task stays in review and
// no review retry, round, restart or foreman wake is spent. A spent
// window parks the task at needs_foreman with the outage as the reason.
func (e *Engine) retryReviewInfraTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	streak, began, err := infraStreakTx(tx, job.Key)
	if err != nil {
		return err
	}
	spent, err := infraStreakSpentTx(tx, job.ProjectID, began, now)
	if err != nil {
		return err
	}
	if streak == 0 || spent {
		return e.needsForemanTx(tx, job, evReviewNoVerdict,
			eventPayload{Reason: boundNote(infraOutageText(c.Error))}, now)
	}
	reviewPrompt, reviewMeta, err := retryPromptTx(tx, job)
	if err != nil {
		return err
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		TaskID:        job.TaskID,
		Kind:          KindReview,
		Mode:          ModeFresh,
		Prompt:        reviewPrompt,
		PromptMeta:    reviewMeta,
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: job.ExcludeAgents,
		NotBefore:     now.Add(infraDelayFor(streak)),
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated {
		return fmt.Errorf("queue the infra retry of the review of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	_, err = appendEventTx(tx, evTaskInfraRetry, job.ProjectID, job.TaskID, sr.JobID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(c.Error)}, now)
	return err
}

// transientCLIError reports whether a completion's error kind is a
// transient CLI failure (§3): the worker's CLI could not run the job
// through no fault of the work — a quota limit, a failed login, a
// server error, a lost runner. This is the one set the automatic retry
// carries, for a work job and a fix round alike.
func transientCLIError(kind string) bool {
	switch kind {
	case "limit", "balance", "auth", string(adapter.ErrModel), string(adapter.ErrOutputLimit), "other", "runner_lost":
		return true
	}
	return false
}

// autoRestartTaskTx carries a classified transient CLI failure (§3): a
// work job's failure spends the first restart on another ready agent; a
// fix round's failure retries the round once on the author's session or
// another agent (issue #41). Both are gated by TaskAutoRetry, need the
// failed agent recorded, and are decided before task_failed is emitted:
// the retry is the completion's single answer to the failure, with its
// kind and text in the reason.
func (e *Engine) autoRestartTaskTx(tx *sql.Tx, job *jobRow, kind, text string, now time.Time) (bool, error) {
	if !*e.cfg.TaskAutoRetry || job.AgentID == 0 {
		return false, nil
	}
	switch job.Kind {
	case KindWork:
		return e.autoRestartWorkTx(tx, job, kind, text, now)
	case KindFix:
		return e.autoRetryFixTx(tx, job, kind, text, now)
	}
	return false, nil
}

// autoRestartWorkTx spends the first restart, at most once, on a
// different ready agent (§3, §8). Reviews keep their existing policy.
// Decide before emitting task_failed: the restart is the inbox's single
// judgment event for this failure, with its kind and text in the reason.
func (e *Engine) autoRestartWorkTx(tx *sql.Tx, job *jobRow, kind, text string, now time.Time) (bool, error) {
	var restarts int
	// A setup retry (§5.7) is a restart that spends nothing, so it does
	// not use up this one.
	if err := tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1 AND retry = 0", job.TaskID).Scan(&restarts); err != nil {
		return false, fmt.Errorf("count the restarts of task %d: %w", job.TaskID, err)
	}
	if restarts != 0 {
		return false, nil
	}
	if _, capped, err := e.roundCapReached(tx, SubmitParams{TaskID: job.TaskID, Restart: true}); err != nil || capped {
		return false, err
	}
	// Retry candidates must offer the task's own class. Keep this filter
	// local to retry selection: ordinary work/fix dispatch uses implement.
	var class string
	if err := tx.QueryRow("SELECT class FROM tasks WHERE id = ?", job.TaskID).Scan(&class); err != nil {
		return false, fmt.Errorf("read the class of task %d: %w", job.TaskID, err)
	}
	// Use the dispatcher's eligibility and ranking, across runners, without
	// a family exclusion: a work retry may use the same family.
	cands, _, err := eligibleAgentsTx(tx, &e.cfg, e.cfg.Rand, 0, &jobRow{
		ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: KindWork, ExcludeAgents: []int64{job.AgentID},
	}, class, fmtTime(now))
	if err != nil || len(cands) == 0 {
		return false, err
	}
	agent := cands[0].id
	reason := boundNote(fmt.Sprintf("%s: %s", kind, text))
	// A CLI error has no usable result summary. Carry the last progress
	// the runner persisted, when available, into the fresh session (§5.6).
	var lastEvent string
	if err := tx.QueryRow("SELECT COALESCE(last_event, '') FROM jobs WHERE id = ?", job.ID).Scan(&lastEvent); err != nil {
		return false, fmt.Errorf("read the last progress of job %d: %w", job.ID, err)
	}
	note := reason
	if lastEvent != "" {
		note += "\nLast progress: " + boundNote(lastEvent)
	}
	r, err := e.queueTaskRestartTx(tx, job.ProjectID, job.TaskID, note, agent, false, time.Time{}, now)
	if err != nil {
		return false, err
	}
	if err := inboxEventTx(tx, evTaskRestarted, job.ProjectID, job.TaskID, r.JobID,
		eventPayload{Status: taskReady, Run: int64(r.Run), Reason: reason, Agent: agent, Caller: RestartAuto}, now); err != nil {
		return false, err
	}
	return true, e.wakeForemanTx(tx, job.ProjectID, now)
}

// autoRetryFixTx retries a fix round whose CLI failed transiently (§3,
// issue #41): once, resuming the author's session on the author's agent
// when that agent can still take it, else on a fresh session on another
// eligible agent of the tier, with the round's feedback in the prompt.
// The retry keeps the task's branch and spends no round — the round was
// never attempted — and it is counted like the first-job retry: the
// retry flag marks it, the restart budget gates it, and a second
// transient failure parks, as a non-transient one does at once.
func (e *Engine) autoRetryFixTx(tx *sql.Tx, job *jobRow, kind, text string, now time.Time) (bool, error) {
	// A retry's own failure is the park, not another retry.
	if job.Retry {
		return false, nil
	}
	// Counted like the first-job retry: the same restart budget.
	if _, capped, err := e.roundCapReached(tx, SubmitParams{TaskID: job.TaskID, Restart: true}); err != nil || capped {
		return false, err
	}
	// The author's placement: resume the same session on the author's
	// agent when it can still take the job — ready and not cooling — and
	// the failure was not a lost runner, whose agent's runner is gone.
	sameAgent := kind != "runner_lost"
	if sameAgent {
		cands, _, err := eligibleAgentsTx(tx, &e.cfg, nil, 0, &jobRow{
			ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: KindFix,
			Harness: job.Harness, RequireAgent: job.AgentID,
		}, classImplement, fmtTime(now))
		if err != nil {
			return false, err
		}
		sameAgent = len(cands) > 0
	}
	mode, harness, agent := ModeSession, job.Harness, job.AgentID
	if !sameAgent {
		// Another eligible agent of the tier, on a fresh session. The
		// round's feedback is the job's own prompt, carried verbatim; the
		// branch stays the task's, named at the retry's lease.
		cands, _, err := eligibleAgentsTx(tx, &e.cfg, e.cfg.Rand, 0, &jobRow{
			ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: KindFix, ExcludeAgents: []int64{job.AgentID},
		}, classImplement, fmtTime(now))
		if err != nil || len(cands) == 0 {
			return false, err
		}
		mode, harness, agent = ModeFresh, "", cands[0].id
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:          job.Key,
		ProjectID:    job.ProjectID,
		TaskID:       job.TaskID,
		Kind:         KindFix,
		Mode:         mode,
		Prompt:       job.Prompt,
		PromptMeta:   job.PromptMeta,
		Harness:      harness,
		RequireAgent: agent,
		Round:        roundNone,
		NotBefore:    now.Add(retryDelayFor(1)),
	}, now)
	if err != nil {
		return false, err
	}
	if sr.Answer != AnsCreated {
		// The failed fix round freed the key earlier in this transaction,
		// so no live job can hold this submit and roundNone spends no
		// budget. An event without its job would log a retry that was
		// never queued.
		return false, fmt.Errorf("queue the fix retry of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	// Mark the retry: a fix round's retry is not a restart — it keeps
	// the task's branch and spends no round — and the flag is what lets
	// a second transient failure park instead of retrying again. The
	// submit's not-before backoff holds it out of leasing for the
	// retry's short pause (§3): the CLI that just failed is not hit
	// again at once.
	if _, err := tx.Exec(`UPDATE jobs SET retry = 1 WHERE id = ?`, sr.JobID); err != nil {
		return false, fmt.Errorf("mark the fix retry of task %d: %w", job.TaskID, err)
	}
	_, err = appendEventTx(tx, evTaskFixRetry, job.ProjectID, job.TaskID, sr.JobID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(fmt.Sprintf("%s: %s", kind, text))}, now)
	return err == nil, err
}

// escalateTierTx climbs the escalation ladder one step (§8), spending one
// restart on it before asking the foreman: first the effective effort one
// step up on the same tier (low -> medium -> high, an empty effort counting
// as medium, never to max), and only from high effort the next tier, with
// the effective effort reset to the task's own. raiseTier false keeps the
// task on its tier: a run with no readable result may be the runner's
// fault, so it gets the effort steps alone. Callers have not yet recorded
// this attempt's unsuccessful outcome. The events are rule decisions: none
// creates an inbox row or wakes a turn.
func (e *Engine) escalateTierTx(tx *sql.Tx, job *jobRow, reason, note string, raiseTier bool, now time.Time) (bool, error) {
	var before, effBefore string
	if err := tx.QueryRow("SELECT effective_tier, COALESCE(NULLIF(effective_effort, ''), effort) FROM tasks WHERE id = ?", job.TaskID).
		Scan(&before, &effBefore); err != nil {
		return false, fmt.Errorf("read the tier of task %d: %w", job.TaskID, err)
	}
	// The ladder starts from the effort the lease resolved: with no task
	// effort, the agent's explicit one when it is one of brigada's levels.
	shownEffort := effBefore
	if shownEffort == "" && job.AgentID != 0 {
		var agentEffort string
		if err := tx.QueryRow("SELECT effort FROM agents WHERE id = ?", job.AgentID).Scan(&agentEffort); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("read the effort of agent %d: %w", job.AgentID, err)
		}
		if adapter.ValidateTaskEffort(agentEffort) == nil {
			shownEffort = agentEffort
		}
	}
	if shownEffort == "" {
		shownEffort = defaultTaskEffort
	}
	effAfter := nextEffort(shownEffort)
	var after string
	if effAfter == "" {
		if !raiseTier {
			return false, nil
		}
		switch before {
		case adapter.TierLight:
			after = adapter.TierStandard
		case adapter.TierStandard:
			after = adapter.TierHeavy
		default:
			return false, nil
		}
	}
	if _, capped, err := e.roundCapReached(tx, SubmitParams{TaskID: job.TaskID, Restart: true}); err != nil || capped {
		return false, err
	}
	if err := recordTaskOutcomeTx(tx, job, false, now); err != nil {
		return false, err
	}
	if effAfter != "" {
		if _, err := tx.Exec("UPDATE tasks SET effective_effort = ?, updated_at = ? WHERE id = ?", effAfter, fmtTime(now), job.TaskID); err != nil {
			return false, fmt.Errorf("bump the effort of task %d: %w", job.TaskID, err)
		}
		if _, err := appendEventTx(tx, evTaskEffortBumped, job.ProjectID, job.TaskID, job.ID,
			eventPayload{Reason: reason, EffortFrom: shownEffort, EffortTo: effAfter}, now); err != nil {
			return false, err
		}
	} else {
		if _, err := tx.Exec("UPDATE tasks SET effective_tier = ?, effective_effort = effort, updated_at = ? WHERE id = ?", after, fmtTime(now), job.TaskID); err != nil {
			return false, fmt.Errorf("bump the tier of task %d: %w", job.TaskID, err)
		}
		if _, err := appendEventTx(tx, evTaskTierBumped, job.ProjectID, job.TaskID, job.ID,
			eventPayload{Reason: reason, TierAsked: before, TierServed: after}, now); err != nil {
			return false, err
		}
	}
	note = boundNote(fmt.Sprintf("previous attempt (tier %s, effort %s) %s: %s", before, shownEffort, reason, note))
	r, err := e.queueTaskRestartTx(tx, job.ProjectID, job.TaskID, note, 0, false, time.Time{}, now)
	if err != nil {
		return false, err
	}
	_, err = appendEventTx(tx, evTaskRestarted, job.ProjectID, job.TaskID, r.JobID,
		eventPayload{Status: taskReady, Run: int64(r.Run), Reason: reason, Caller: RestartAuto}, now)
	return err == nil, err
}

// nextEffort is the escalation ladder's effort step (§8): low to medium,
// medium to high. High and max have no step, so the ladder never raises
// effort to max; "" means the tier comes next.
func nextEffort(effort string) string {
	switch effort {
	case "low":
		return "medium"
	case "medium":
		return "high"
	default:
		return ""
	}
}

// queueFixRoundTx queues the task's next fix round (§3): a job of kind
// fix on the task's own key, in session mode, so it resumes the author's
// session on the author's agent — the required agent is the pin, the
// harness beside it, and the session's affinity the runner (§8). The
// prompt is engine-composed (§1.4, §5.3): the worker template, the spec
// verbatim, and the feedback verbatim — the check's output after a
// failed check, the review's findings after a changes verdict. The
// round names the budget it spends (§7): fix rounds after a failed
// check, review rounds after changes. When the budget is spent the task
// tries a tier bump; otherwise it parks with the event naming the cap and
// note beside it — the check's tail or the findings, the shorter line
// of the same matter — for the foreman's judgment (§3, §10).
func (e *Engine) queueFixRoundTx(tx *sql.Tx, job *jobRow, round, feedback, note string, failure *checkFailure, now time.Time) error {
	// A failure repeated across the fix rounds is a loop (§5.6): nothing
	// changed, so another round of the same feedback — or the escalation
	// a spent budget would start — would answer nothing, and the task
	// parks for the foreman like a stalled run: same route, the loop as
	// the reason, and the attempt counts as a spent round's. It is judged
	// before the round cap, so a loop that fills the budget on its last
	// round (the defaults: the work job and both fix rounds failing the
	// same way) still parks as a loop; a restart begins a fresh chain.
	if round == roundFix && failure != nil {
		if loop, why, err := e.checkLoopTx(tx, job, failure.Output); err != nil {
			return err
		} else if loop {
			if err := recordTaskOutcomeTx(tx, job, false, now); err != nil {
				return err
			}
			return e.needsForemanTx(tx, job, evTaskLoop, failure.payload(why), now)
		}
	}
	_, capped, err := e.roundCapReached(tx, SubmitParams{TaskID: job.TaskID, Round: round})
	if err != nil {
		return err
	}
	if capped {
		return e.outOfRoundsTx(tx, job, round, note, failure, now)
	}
	spec, err := taskSpecTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	check, err := taskCheckTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	guidance, meta, err := taskWorkerGuidanceTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	harness, agent, err := authorPlacementTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:          job.Key,
		ProjectID:    job.ProjectID,
		TaskID:       job.TaskID,
		Kind:         KindFix,
		Mode:         ModeSession,
		Prompt:       prompt.ComposeWorkerPrompt(spec, check, feedback, guidance...),
		PromptMeta:   meta,
		Harness:      harness,
		RequireAgent: agent,
		Round:        round,
	}, now)
	if err != nil {
		return err
	}
	switch sr.Answer {
	case AnsCreated:
		_, err = appendEventTx(tx, evTaskFixRound, job.ProjectID, job.TaskID, job.ID,
			eventPayload{Run: int64(sr.Run), Reason: round}, now)
		return err
	case AnsCapped:
		return e.outOfRoundsTx(tx, job, round, note, failure, now)
	default:
		// The completing job freed the key earlier in this transaction,
		// so no live job can hold this submit. An event without its job
		// would log a round that was never queued, so the impossible
		// answer is an error instead.
		return fmt.Errorf("queue the fix round of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
}

// outOfRoundsTx tries the next tier for a task whose rounds are spent
// (§3). Already heavy, or out of restarts, it parks for the foreman's
// judgment. The parking event names which cap ran out and
// carries what asked for the round — the check's tail or the review's
// findings, bounded — beside it: that note is the needs-you queue's
// reason line, the foreman's first word of the matter (§10).
func (e *Engine) outOfRoundsTx(tx *sql.Tx, job *jobRow, round, note string, failure *checkFailure, now time.Time) error {
	feedback := note
	if failure != nil {
		feedback = failure.feedback()
	}
	if bumped, err := e.escalateTierTx(tx, job, round+" spent", feedback, true, now); err != nil || bumped {
		return err
	}
	reason := "the task's " + round + " are spent"
	if failure != nil {
		// The check's command and exit code render first (needsYouReason),
		// so the reason keeps the round's name and the worker's words.
		reason = round + " spent"
	}
	if note != "" {
		reason += ": " + boundNote(note)
	}
	if err := recordTaskOutcomeTx(tx, job, false, now); err != nil {
		return err
	}
	payload := eventPayload{Reason: reason}
	if failure != nil {
		payload = failure.payload(reason)
	}
	return e.needsForemanTx(tx, job, evTaskOutOfRounds, payload, now)
}

// checkFailure is a failed check as the events and the fix round's
// feedback quote it: the command the task carries, the exit code, whether
// the timeout cut it short, and the tail of its output.
type checkFailure struct {
	Cmd      string
	ExitCode int
	TimedOut bool
	Output   string
}

// payload is the event payload of a failed check: the reason beside the
// bounded command, exit code and output tail.
func (f *checkFailure) payload(reason string) eventPayload {
	return eventPayload{
		Reason: reason, Check: boundNote(f.Cmd), ExitCode: f.ExitCode,
		TimedOut: f.TimedOut, CheckOutput: boundNote(f.Output),
	}
}

// feedback renders the failed check as the fix round's feedback: which
// command, how it ended, then its output tail verbatim.
func (f *checkFailure) feedback() string {
	out := f.Output
	if out == "" {
		out = "(the check printed nothing)"
	}
	return checkHeadline("The check", f.Cmd, f.ExitCode, f.TimedOut) + ".\n" + out
}

// checkEventText renders tier bumps and check failures for status and wakes.
// A check failure names the command,
// its exit code and its output (or "no output") first, then, for the
// spent rounds, the reason beside them. A tier bump names its old and new
// tiers. ok is false for other events and check failures with no command.
func checkEventText(kind string, p eventPayload) (text string, ok bool) {
	if kind == evTaskTierBumped {
		return fmt.Sprintf("task tier %s -> %s: %s", p.TierAsked, p.TierServed, p.Reason), true
	}
	if kind == evTaskEffortBumped {
		return fmt.Sprintf("task effort %s -> %s: %s", p.EffortFrom, p.EffortTo, p.Reason), true
	}
	if p.Check == "" || (kind != evTaskCheckFailed && kind != evTaskOutOfRounds) {
		return "", false
	}
	text = checkHeadline("check", p.Check, p.ExitCode, p.TimedOut)
	if p.CheckOutput == "" {
		text += " (no output)"
	} else {
		text += ": " + p.CheckOutput
	}
	if kind == evTaskOutOfRounds && p.Reason != "" {
		text += "; " + p.Reason
	}
	return text, true
}

// checkHeadline words a failed check: `<subject> "<command>" exited <code>`,
// plus " after the timeout" when the timeout cut it short.
func checkHeadline(subject, cmd string, exitCode int, timedOut bool) string {
	s := subject
	if cmd != "" {
		s += ` "` + cmd + `"`
	}
	s += " exited " + strconv.Itoa(exitCode)
	if timedOut {
		s += " after the timeout"
	}
	return s
}

// authorPlacementTx reads the placement the task's fix rounds pin to
// (§3, §8): the agent the latest work or fix job was leased to — the
// job a fix round resumes, whose session sits on its runner — and that
// agent's harness. The agent is the pin: the harness alone does not
// name it, for another runner may offer the same harness and the
// author's own may hold a second agent of it. An author with no agent
// — an agent-less runner, or one a re-register has since dropped —
// leaves the agent open and falls back to the job's own harness
// constraint, the record's only word on where the work ran.
func authorPlacementTx(tx *sql.Tx, taskID int64) (harness string, agent int64, err error) {
	var agentHarness, jobHarness string
	err = tx.QueryRow(`SELECT CASE WHEN a.id IS NULL THEN 0 ELSE j.agent_id END, COALESCE(a.harness, ''), COALESCE(j.harness, '')
		FROM jobs j LEFT JOIN agents a ON a.id = j.agent_id
		WHERE j.task_id = ? AND j.kind IN ('work', 'fix')
		ORDER BY j.id DESC LIMIT 1`, taskID).Scan(&agent, &agentHarness, &jobHarness)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil // no author job: the fix round's placement stays open
	}
	if err != nil {
		return "", 0, fmt.Errorf("read the author job of task %d: %w", taskID, err)
	}
	if agentHarness != "" {
		return agentHarness, agent, nil
	}
	return jobHarness, agent, nil
}

// queueReviewTx moves an implement task into reviewing and queues its
// review job (§7): same key, placed by the review family policy — an
// agent of another family than the author's under
// review.family=require, the family steps of issue #126 under prefer —
// in a fresh session — except the review after a fix round that answered
// a changes verdict, which resumes that verdict's reviewer's session
// (resumedReviewTx) and is shown the fix round alone. The engine
// composes the reviewer's prompt itself
// (§1.4: only the engine composes prompts) — the review template, the
// spec and the check result verbatim, the feedback the author was given
// for the round (the completing job's prompt is its record: a fix
// round's check output or findings, a restart's note), and the diff
// command naming the task's base and the result branch. The
// implementer's summary is
// deliberately no input of the composition (§7's anti-steering rule);
// the branch and base stay on the task's own row for the runner's
// grant to read at lease time. The branch itself is the engine's, from
// the job it was named for at lease time — the runner pushed exactly
// it (§5.1) — and a worker's block naming another branch cannot
// redirect the review: the block's name stands in only for a job no
// engine named a branch for.
func (e *Engine) queueReviewTx(tx *sql.Tx, job *jobRow, wr workerResultFields, checkJSON string, now time.Time) error {
	branch := job.Branch
	if branch == "" {
		branch = wr.Branch
	}
	// An unknown author family leaves ExcludeFamily empty; review placement
	// independently excludes the agent of the latest work or fix job.
	exclude, err := agentFamilyTx(tx, job.AgentID)
	if err != nil {
		return err
	}
	// A fix round that answered a changes verdict is re-reviewed by the
	// reviewer who gave it, in its own session, when that reviewer can be
	// had; every other review is fresh (§7).
	resumed, why, err := e.resumedReviewTx(tx, job, exclude, now)
	if err != nil {
		return err
	}
	reviewing := eventPayload{Status: taskReviewing, Branch: branch}
	switch {
	case resumed != nil:
		// The history prints the reason line; the pick and the agent stay
		// in the payload for the JSON item.
		reviewing.Pick, reviewing.Agent = pickResumed, resumed.agent
		reviewing.Reason = fmt.Sprintf("resumed review: the previous reviewer's session on agent %d", resumed.agent)
	case why != "":
		reviewing.Reason = "fresh review: " + why
	}
	if _, err := tx.Exec(`UPDATE tasks SET state = ?, branch = COALESCE(NULLIF(?, ''), branch), updated_at = ?
		WHERE id = ?`, taskReviewing, branch, fmtTime(now), job.TaskID); err != nil {
		return fmt.Errorf("move task %d to reviewing: %w", job.TaskID, err)
	}
	if _, err := appendEventTx(tx, evTaskReviewing, job.ProjectID, job.TaskID, job.ID, reviewing, now); err != nil {
		return err
	}
	spec, base, err := taskSpecAndBaseTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	reviewGuidance, reviewMeta, err := taskReviewerGuidanceTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	// A fresh review of a branch a conflict round merged into (§7.1) names
	// the merged head and the merge's unmerged paths, as the merged
	// re-review it stands in for would have; a re-review says it itself.
	if resumed == nil {
		merge, err := conflictMergeSinceTx(tx, job.TaskID)
		if err != nil {
			return err
		}
		if merge != nil {
			reviewGuidance = append(reviewGuidance, prompt.WithConflictMerge(merge.head, merge.unmerged))
		}
	}
	// The one-live-job-per-key rule is free here: the work job went
	// terminal earlier in this completion's transaction. A review spends
	// none of the task's rounds (§7 caps the review loop's fix rounds,
	// not the reviews), so nothing here answers capped.
	params := SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		TaskID:        job.TaskID,
		Kind:          KindReview,
		Mode:          ModeFresh,
		Prompt:        prompt.ComposeReviewPrompt(spec, prompt.WorkerFeedback(job.Prompt), checkJSON, base, branch, reviewGuidance...),
		PromptMeta:    reviewMeta,
		ExcludeFamily: exclude,
	}
	if resumed != nil {
		// The reviewer's session holds the spec, the findings and the
		// diff it read: the prompt says what changed since (§7).
		params.Mode = ModeSession
		params.Prompt = reReviewPrompt(wr, checkJSON, base, branch, resumed)
		// A retro's re-review judges the fix round's outside findings
		// too (§14.2): the round may have changed them.
		if retro, err := retroTaskTx(tx, job.TaskID); err != nil {
			return err
		} else if retro {
			kept, dropped, err := keptRetroOutsideTx(tx, job.TaskID, wr.Outside)
			if err != nil {
				return err
			}
			params.Prompt += prompt.RetroOutsideSection(kept, dropped)
		}
		params.PromptMeta = marshalPromptMeta(promptMeta{Template: prompt.ReReviewTemplateVersion})
		params.Harness, params.RequireAgent = resumed.harness, resumed.agent
	}
	if _, err = e.submitTx(tx, params, now); err != nil {
		return err
	}
	// A review nobody could ever take is flagged at once, not at the
	// next sweep: the user hears of it when the task starts waiting.
	return flagUnservableReviewsTx(tx, e.cfg.Review.Family, now)
}

// agentFamilyTx reads the family a review must differ from (§7): the
// family of the agent the author job ran on. No agent — an agent-less
// runner — or an agent a re-register has since dropped excludes
// nothing: the job record is the family's only witness.
func agentFamilyTx(tx *sql.Tx, agent int64) (string, error) {
	if agent == 0 {
		return "", nil
	}
	var family string
	err := tx.QueryRow("SELECT family FROM agents WHERE id = ?", agent).Scan(&family)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read agent %d: %w", agent, err)
	}
	return family, nil
}

// reviewCompletedTx applies a review job's verdict block (§7):
// a substantive approve finishes the task; changes asks for a fix round
// on the author's session with the findings as the feedback (§3), or
// parks the task when the review rounds are spent. Both substantive
// verdicts count as successful reviews on the outcome record; anything
// else — no block, a malformed one, an approve without substantive
// findings, a run that ended in an error — is no verdict and records a
// reliability failure on the review class, and the review goes to another
// agent of the cycle, up to the bound of distinct agents, before the task
// parks waiting for the foreman.
func (e *Engine) reviewCompletedTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	var v verdictBlock
	haveVerdict := json.Unmarshal([]byte(c.Result), &v) == nil &&
		(v.Verdict == verdictApprove || v.Verdict == verdictChanges)
	switch {
	case haveVerdict && v.Verdict == verdictApprove && len(v.Findings) >= minSubstantiveFindings:
		if err := recordOutcomeTx(tx, job, now); err != nil {
			return err
		}
		return e.taskDoneTx(tx, job, now)
	case haveVerdict && v.Verdict == verdictChanges:
		// A substantive changes verdict is a successful review too (§8):
		// the reviewer answered the contract, whatever it judged.
		if err := recordOutcomeTx(tx, job, now); err != nil {
			return err
		}
		// The findings are the fix round's feedback (§3) and the event's
		// own payload (§9): the review's words are kept whatever follows.
		placement, err := jobPlacementTx(tx, job.ID)
		if err != nil {
			return err
		}
		if _, err := appendEventTx(tx, evReviewChanges, job.ProjectID, job.TaskID, job.ID,
			eventPayload{Findings: boundNote(v.Findings), Placement: placement}, now); err != nil {
			return err
		}
		return e.queueFixRoundTx(tx, job, roundReview, v.Findings, v.Findings, nil, now)
	case c.Error != "" && c.ErrorKind == ErrorKindInfra:
		// The job's own plumbing failed, not the reviewer: the infra
		// backoff and window bound the requeue (§5.1).
		return e.retryReviewInfraTx(tx, job, c, now)
	case reviewerUnavailable(c), reReviewNotResumed(job, c):
		return e.requeueReviewTx(tx, job, c, now)
	default:
		reason := "no verdict in the review result"
		switch {
		case c.Error != "":
			// The run itself failed — the reviewer's CLI crashed, its
			// account hit a limit — and the error is the retry's to
			// carry, not lost beside a generic no-verdict.
			reason = c.Error
		case haveVerdict:
			reason = "approve without substantive findings"
		}
		// A stall, a missing result, a malformed block or a thin approve
		// is a reliability failure of the review class (§7, §8, §11):
		// none of them answered the contract with a usable verdict.
		if err := recordReviewFailureTx(tx, job, now); err != nil {
			return err
		}
		return e.queueReviewRetryTx(tx, job, reason, now)
	}
}

// reviewerUnavailable reports whether a completion's failure means the
// reviewer could not run at all — its account hit a limit, its login
// failed, its setup broke or its checkout could not be fetched —
// rather than that it ran and answered badly. Such a review says
// nothing about the change. An infra failure is counted here too, but
// reviewCompletedTx answers it first, on the infra backoff, so it never
// reaches the plain requeue.
func reviewerUnavailable(c Completion) bool {
	if c.Error == "" {
		return false
	}
	switch c.ErrorKind {
	case "limit", "balance", "auth", string(adapter.ErrModel), ErrorKindSetup, ErrorKindInfra:
		return true
	}
	return false
}

// reReviewNotResumed reports whether a re-review failed because its
// session could not be resumed — gone from the reviewer's CLI, or not
// continuable. The review said nothing about the change, and the session
// was a saving, not a requirement: it goes back as a fresh review, like an
// unavailable reviewer's, and spends no retry.
func reReviewNotResumed(job *jobRow, c Completion) bool {
	return job.Mode == ModeSession && c.Error != "" && c.ErrorKind == string(adapter.ErrResumeFailed)
}

// requeueReviewTx puts a review whose reviewer was unavailable back in the
// queue as a new job of the same cycle: same prompt, same exclusions, so
// the question and who may answer it are unchanged. It spends no retry.
// The failed agent is kept out by the account cooling and broken-agent
// rules, and the requeued job waits under the cooling hold like any review
// whose qualifying agents are all cooling.
//
// Requeue and unservable: an infra failure never comes here, for it is
// bounded by the infra backoff and window (retryReviewInfraTx); the other
// unavailable kinds wait on the account cooling and the broken-agent
// rules, and when every qualifying agent is broken or auth-failed the job
// just waits queued. When no agent at all
// qualifies — what reviewUnservableTx tests — the review can never run,
// so the task parks like an unusable one instead of waiting forever.
func (e *Engine) requeueReviewTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	var harness, model string
	if job.AgentID != 0 {
		if err := tx.QueryRow("SELECT harness, model FROM agents WHERE id = ?", job.AgentID).Scan(&harness, &model); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read agent %d: %w", job.AgentID, err)
		}
	}
	reason := fmt.Sprintf("reviewer unavailable (%s): %s/%s", c.ErrorKind, harness, model)
	if reReviewNotResumed(job, c) {
		reason = fmt.Sprintf("re-review could not resume its session (%s): %s/%s", c.ErrorKind, harness, model)
	}
	requeue := &jobRow{ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: KindReview,
		ExcludeFamily: job.ExcludeFamily, ExcludeAgents: job.ExcludeAgents}
	noAgent, err := noReviewAgentTx(tx, e.cfg.Review.Family, requeue)
	if err != nil {
		return err
	}
	if noAgent {
		return e.needsForemanTx(tx, job, evReviewNoVerdict,
			eventPayload{Reason: boundNote(reason + "; no agent can take the review")}, now)
	}
	reviewPrompt, reviewMeta, err := retryPromptTx(tx, job)
	if err != nil {
		return err
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		TaskID:        job.TaskID,
		Kind:          KindReview,
		Mode:          ModeFresh,
		Prompt:        reviewPrompt,
		PromptMeta:    reviewMeta,
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: job.ExcludeAgents,
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated {
		return fmt.Errorf("requeue the review of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	_, err = appendEventTx(tx, evReviewRetry, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(reason + "; requeued")}, now)
	return err
}

// maxStageAgents is the bound of distinct agents one logical attempt of
// a stage may try (§7): a review cycle — the reviews of the change the
// task's latest author job produced — runs its first review and its
// retries on agents it has not failed on, three in all. Exhaustion
// parks the task for the foreman; a new attempt (a restart, a fix
// round's new cycle) starts the count fresh.
const maxStageAgents = 3

// appendExcluded adds the agent that just failed to the attempt's
// exclusion set, keeping the set a set: an agent already in it, and the
// agent-less 0, add nothing.
func appendExcluded(set []int64, agent int64) []int64 {
	if agent == 0 || slices.Contains(set, agent) {
		return set
	}
	return slices.Concat(set, []int64{agent})
}

// queueReviewRetryTx answers an unusable review with another reviewer
// (§7): a new review job of the same cycle — a cycle being the review of
// the change the task's latest author job produced — placed by the
// review family policy on an agent the cycle has not failed on. The
// retry asks the same question of the unchanged head: its prompt is the
// unusable review's own, which the engine composed from the same
// template and the same verbatim data. The cycle's exclusion set holds:
// every agent that failed it stays excluded for the whole cycle,
// appended on each retry and never lifted, so a reviewer that stalled
// or answered unusably never reads its own output again however long
// the wait. The cycle tries at most maxStageAgents distinct agents;
// when the bound is reached or no eligible reviewer remains, the task
// parks at needs_foreman with the no-verdict event, for the foreman's
// judgment.
func (e *Engine) queueReviewRetryTx(tx *sql.Tx, job *jobRow, reason string, now time.Time) error {
	excluded := appendExcluded(job.ExcludeAgents, job.AgentID)
	spent := len(excluded) >= maxStageAgents
	if !spent {
		var err error
		spent, err = reviewRetrySpentTx(tx, job)
		if err != nil {
			return err
		}
	}
	retry := &jobRow{ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: KindReview,
		ExcludeFamily: job.ExcludeFamily, ExcludeAgents: excluded}
	noAgent, err := noReviewAgentTx(tx, e.cfg.Review.Family, retry)
	if err != nil {
		return err
	}
	if spent || noAgent {
		var why string
		if noAgent && !spent && len(job.ExcludeAgents) == 0 {
			// The cycle's first review found no other reviewer ever:
			// the retry was impossible, not spent.
			onlyAuthor, err := onlyAuthorReviewerTx(tx, retry)
			if err != nil {
				return err
			}
			switch {
			case onlyAuthor:
				why = noReviewerAuthor
			case familyPrefer(e.cfg.Review.Family):
				why = "no other agent can take the retry"
			default:
				why = "no other agent of another family can take the retry"
			}
		}
		text, err := reviewParkedText(tx, job, reviewOutcomeWord(reason), why)
		if err != nil {
			return err
		}
		placement, err := jobPlacementTx(tx, job.ID)
		if err != nil {
			return err
		}
		return e.needsForemanTx(tx, job, evReviewNoVerdict, eventPayload{Reason: text, Placement: placement}, now)
	}
	reviewPrompt, reviewMeta, err := retryPromptTx(tx, job)
	if err != nil {
		return err
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:           job.Key,
		ProjectID:     job.ProjectID,
		TaskID:        job.TaskID,
		Kind:          KindReview,
		Mode:          ModeFresh,
		Prompt:        reviewPrompt,
		PromptMeta:    reviewMeta,
		ExcludeFamily: job.ExcludeFamily,
		ExcludeAgents: excluded,
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated {
		// The unusable review freed the key earlier in this transaction,
		// and a retry spends none of the task's rounds (§7), so no answer
		// but a created job is expected here; an event without its job
		// would log a retry that was never queued.
		return fmt.Errorf("queue the review retry of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	_, err = appendEventTx(tx, evReviewRetry, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(reason)}, now)
	return err
}

// reviewRetrySpentTx reports whether this review's cycle has tried the
// bound of agents (§7): the reviews of one cycle are the review jobs
// queued after the task's latest author job, so maxStageAgents of them
// means the bound is reached. It is the backstop the exclusion set
// cannot be: a review that ran with no agent records no exclusion, and
// the count bounds its retries too. A restarted review — one a restart
// round replaced, §5.6 — is the same review asked again, not another
// reviewer's word, so it does not count. Author jobs — work or fix,
// including restarts — begin a new cycle with a fresh first review. A
// review whose reviewer could not run (error kind limit, auth, model,
// setup or infra) never gave an answer, so it is not counted either;
// the job being judged is the unusable answer itself, the one the count
// adds.
func reviewRetrySpentTx(tx *sql.Tx, job *jobRow) (bool, error) {
	var reviews int64
	err := tx.QueryRow(`SELECT COUNT(*) FROM jobs
		WHERE task_id = ? AND kind = 'review' AND restart = 0
		AND error_kind NOT IN ('limit', 'auth', 'model', ?, ?)
		AND NOT (mode = 'session' AND error_kind = ?)
		AND id > COALESCE((SELECT MAX(id) FROM jobs WHERE task_id = ? AND kind IN ('work', 'fix')), 0)`,
		job.TaskID, ErrorKindSetup, ErrorKindInfra, string(adapter.ErrResumeFailed), job.TaskID).Scan(&reviews)
	if err != nil {
		return false, fmt.Errorf("count the reviews of task %d: %w", job.TaskID, err)
	}
	return reviews >= maxStageAgents, nil
}

// verdictBlock is the review's answer (§7): what the reviewer's final
// message ends with, as the runner delivers it.
type verdictBlock struct {
	Verdict  string `json:"verdict"`
	Findings string `json:"findings"`
}

// recordOutcomeTx counts a substantive verdict — an approve with
// substantive findings or a changes verdict — on the outcome record
// (§7, §8, §11): the reviewer's agent, on the review class, one attempt
// and one success. Answering the contract is what a successful review
// is, which is why the lazy approval next to it reads as a failure
// instead. The valid completion also resets the agent's class-scoped
// reliability cooldown. A review that ran with no agent — an agent-less
// runner — has nobody to score and records nothing.
func recordOutcomeTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	if job.AgentID == 0 {
		return nil
	}
	skills, err := taskSkillCountTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	if err := resetClassCooldownTx(tx, job.AgentID, string(KindReview)); err != nil {
		return err
	}
	if retro, err := retroTaskTx(tx, job.TaskID); err != nil || retro {
		return err // a retro's review adds nothing to the record (§14.3)
	}
	_, err = tx.Exec(`INSERT INTO outcomes (project_id, agent_id, class, skills, attempts, successes, updated_at)
		VALUES (?, ?, ?, ?, 1, 1, ?)
		ON CONFLICT(project_id, agent_id, class, skills) DO UPDATE SET
			attempts = attempts + 1, successes = successes + 1, updated_at = excluded.updated_at`,
		job.ProjectID, job.AgentID, string(KindReview), skills, fmtTime(now))
	if err != nil {
		return fmt.Errorf("record the outcome of job %d: %w", job.ID, err)
	}
	return nil
}

// recordReviewFailureTx counts an unusable review on the outcome record
// (§7, §8, §11): the reviewer's agent, on the review class, one attempt
// and no success — a stall, a missing result, a malformed verdict or an
// approve without substantive findings is a reliability failure of the
// review, not a judgment of the change. The failure also advances the
// agent's class-scoped reliability cooldown, which repeated contract
// failures grow into a short quarantine. Quota, auth, setup and
// infrastructure failures never come here: they are availability events,
// not quality history. A review that ran with no agent — an agent-less
// runner — has nobody to score and records nothing.
func recordReviewFailureTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	if job.AgentID == 0 {
		return nil
	}
	skills, err := taskSkillCountTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	if err := recordClassFailureTx(tx, job.AgentID, string(KindReview), now); err != nil {
		return err
	}
	if retro, err := retroTaskTx(tx, job.TaskID); err != nil || retro {
		return err // a retro's review adds nothing to the record (§14.3)
	}
	_, err = tx.Exec(`INSERT INTO outcomes (project_id, agent_id, class, skills, attempts, successes, updated_at)
		VALUES (?, ?, ?, ?, 1, 0, ?)
		ON CONFLICT(project_id, agent_id, class, skills) DO UPDATE SET
			attempts = attempts + 1, updated_at = excluded.updated_at`,
		job.ProjectID, job.AgentID, string(KindReview), skills, fmtTime(now))
	if err != nil {
		return fmt.Errorf("record the failure of job %d: %w", job.ID, err)
	}
	return nil
}

// recordTaskOutcomeTx counts a task's end on the outcome record (§8,
// §11): one attempt on the task's class for the agent of the task's last
// work or fix job — the author of the final result, which a fix round may
// have moved off the first agent — and one success when the task ended
// approved: its check passed and its review approved within the rounds.
// A task that ran out of rounds counts the attempt alone. An author with
// no agent — an agent-less runner, a task cancelled before it ran — has
// nobody to score and records nothing. The task's state guards the
// count: a task already past its end (done, failed, cancelled, or parked
// at needs_foreman by the same end) was counted once, so a second
// processing of the same end adds nothing. A retro task counts nothing
// (§14.3), and neither does its review (recordOutcomeTx,
// recordReviewFailureTx). It runs before the transition
// that moves the state, in that transition's transaction.
func recordTaskOutcomeTx(tx *sql.Tx, job *jobRow, success bool, now time.Time) error {
	var state, class string
	var retro bool
	if err := tx.QueryRow("SELECT state, class, retro FROM tasks WHERE id = ?", job.TaskID).Scan(&state, &class, &retro); err != nil {
		return fmt.Errorf("read task %d: %w", job.TaskID, err)
	}
	if retro {
		// A retro's outcomes would distort the implement class's record
		// (§14.3): its end counts nothing.
		return nil
	}
	switch state {
	case taskDone, taskFailed, taskCancelled, taskNeedsForeman:
		return nil
	}
	var agent int64
	err := tx.QueryRow(`SELECT COALESCE(agent_id, 0) FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix')
		ORDER BY id DESC LIMIT 1`, job.TaskID).Scan(&agent)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && agent == 0) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the author job of task %d: %w", job.TaskID, err)
	}
	successes := 0
	if success {
		successes = 1
	}
	skills, err := taskSkillCountTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO outcomes (project_id, agent_id, class, skills, attempts, successes, updated_at)
		VALUES (?, ?, ?, ?, 1, ?, ?)
		ON CONFLICT(project_id, agent_id, class, skills) DO UPDATE SET
			attempts = attempts + 1, successes = successes + excluded.successes, updated_at = excluded.updated_at`,
		job.ProjectID, agent, class, skills, successes, fmtTime(now))
	if err != nil {
		return fmt.Errorf("record the outcome of task %d: %w", job.TaskID, err)
	}
	return nil
}

// needsForemanTx parks a task at needs_foreman (§3): the completion was
// nothing the rules can carry forward on their own, so the task waits
// for the foreman's judgment. The event kind names what waited and the
// payload what the foreman will read. The event lands in the foreman's
// inbox (§4.2) and a wake is evaluated, both in this same transaction:
// the park itself is what makes the foreman's turn happen. A park by
// anything but an environmental land failure drops the task off any land
// cause it held (issue #116): the cause's listing reads the column.
func (e *Engine) needsForemanTx(tx *sql.Tx, job *jobRow, kind string, payload eventPayload, now time.Time) error {
	// A job that ended with no completion — hard-capped, timed out in the
	// queue after a lapsed lease — while its task waited on a stop-running
	// restart (§5.6) consumes the restart, unseeded, instead of parking.
	if consumed, err := e.consumeStopPendingTx(tx, job.ProjectID, job.TaskID, "", now); err != nil || consumed {
		return err
	}
	if _, err := tx.Exec(`UPDATE tasks SET state = ?, land_env_cause = '', updated_at = ? WHERE id = ?`,
		taskNeedsForeman, fmtTime(now), job.TaskID); err != nil {
		return fmt.Errorf("park task %d at needs_foreman: %w", job.TaskID, err)
	}
	payload.Status = taskNeedsForeman
	if err := inboxEventTx(tx, kind, job.ProjectID, job.TaskID, job.ID, payload, now); err != nil {
		return err
	}
	return e.wakeForemanTx(tx, job.ProjectID, now)
}

// taskDoneTx finishes a task and, when that closed the plan's last open
// task, the plan with it (§6.1, §6.2). The plan_done event names the
// task and the job that ended it; the user's notification (§3, §10)
// rides on that event later. The plan_done event is a judgment event too
// (§4.2) — the foreman reports the finished plan — so it lands in the
// inbox and wakes a turn, in this same transaction.
func (e *Engine) taskDoneTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	if err := recordTaskOutcomeTx(tx, job, true, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ?`,
		taskDone, fmtTime(now), job.TaskID); err != nil {
		return fmt.Errorf("finish task %d: %w", job.TaskID, err)
	}
	if _, err := appendEventTx(tx, evTaskDone, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Status: taskDone}, now); err != nil {
		return err
	}
	if err := e.releaseDependentsTx(tx, job.ProjectID, job.TaskID, now); err != nil {
		return err
	}
	var plan int64
	if err := tx.QueryRow("SELECT plan_id FROM tasks WHERE id = ?", job.TaskID).Scan(&plan); err != nil {
		return fmt.Errorf("read the plan of task %d: %w", job.TaskID, err)
	}
	// The land rule (§7.1): a done, approved, dependencies-landed task
	// gets its land job — or holds at the land gate. A hold leaves the
	// task done, so it runs after the release of the task's dependents and
	// does not disturb the plan-closed check below.
	if err := e.maybeLandTaskTx(tx, job.TaskID, now); err != nil {
		return err
	}
	// The stale-base rule (§6.1, issue #124): this done recorded the
	// branch the task's dependents must sit on, so any of them started on
	// a superseded round parks here, one wake naming all — after the land
	// rule, whose queueing the parks must not disturb.
	if err := e.sweepStaleDependentsTx(tx, job.ProjectID, job.TaskID, now); err != nil {
		return err
	}
	_, err := e.finishPlanIfClosedTx(tx, job.ProjectID, plan, job.TaskID, job.ID, now)
	return err
}

// parseWorkerResult decodes the worker's result block (§5.4). ok is
// false when the completion carried nothing the engine can act on: no
// block, a malformed one, or one with no status word.
func parseWorkerResult(result string) (workerResultFields, bool) {
	var wr workerResultFields
	if json.Unmarshal([]byte(result), &wr) != nil || wr.Status == "" {
		return workerResultFields{}, false
	}
	return wr, true
}

// checkOutcome is the runner's check result (§5.5) as the state machine
// reads it: the exit code, whether the timeout cut it short, and the
// tail of its output.
type checkOutcome struct {
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Output   string `json:"output_tail"`
}

// checkPassed reports whether a done run's check allows the review
// (§5.5): no check ran, or it exited 0 within its time. A check result
// that will not parse is a failure, not an absence — the check ran, and
// a broken report is not a pass.
func checkPassed(check string) bool {
	co, ran := parseCheckResult(check)
	return !ran || (co.ExitCode == 0 && !co.TimedOut)
}

// checkTail returns the output tail a failed check's event carries, or
// "" when there is nothing usable to name it.
func checkTail(check string) string {
	co, _ := parseCheckResult(check)
	return co.Output
}

func parseCheckResult(check string) (checkOutcome, bool) {
	if check == "" {
		return checkOutcome{}, false
	}
	var co checkOutcome
	if json.Unmarshal([]byte(check), &co) != nil {
		return checkOutcome{ExitCode: -1, Output: "unparsable check result: " + tailOf(check, 200)}, true
	}
	return co, true
}
