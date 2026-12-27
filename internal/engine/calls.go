package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// Progress is what a runner's heartbeat carries besides its hold on
// the job (§5.6): when the worker last made progress, the last sign of
// life, and the last few progress events. The timestamps land on the
// job's row; the events ride along for the runs the engine will have to
// report (a stall), whose storage arrives with the history.
type Progress struct {
	LastProgressAt time.Time
	LastActivityAt time.Time
	Events         []string
	// Loop reports the runner's loop watch tripped (§5.6): the worker
	// repeats the same tool call. LoopCall names the call. The signal
	// routes to the foreman like a stall; the run is not stopped.
	Loop     bool
	LoopCall string
}

// heartbeatDeadline bounds one heartbeat's transaction, which does not
// follow its request's cancellation.
const heartbeatDeadline = 30 * time.Second

// writeDeadline bounds one runner call's store transaction that does not
// follow its request's cancellation either (heartbeatDeadline's twin for
// complete, release, an artifact upload and a register): a request that
// gives up mid-call must not roll the store back while its statements
// still run — every later step would fail on a transaction already
// ended — while the deadline keeps a wedged store from holding the call
// forever.
const writeDeadline = 30 * time.Second

// Heartbeat reports the runner is still on the job and returns ok with
// a new expiry, or why not (§12.3): cancelled first, then gone for a
// job that ended (lost, not gone, when this very call's sweep just
// hard-capped the lease the caller holds), lost for a lease id that is
// no longer the job's or one the caller does not hold — the lease id is
// the capability, the owner the identity, and both must agree —
// stale_epoch once a recover fenced the caller out (§6.4), and lost
// past the hard cap. An expired lease nobody re-leased is revived: the
// job goes back to leased with the accrual clock restarted. Progress
// from a heartbeat that answers ok is recorded on the row; the others
// carry no hold, so they record nothing.
func (e *Engine) Heartbeat(ctx context.Context, owner, jobID int64, leaseID string, prog Progress) (Answer, time.Time, error) {
	var ans Answer
	var expires time.Time
	// A heartbeat that began is finished on a context of its own: a request
	// that gives up mid-sweep (a client timeout under load) must not roll
	// the transaction back and cost a live worker its lease. The deadline
	// keeps a wedged store from holding the call forever, and the bounded
	// busy retry rides out a store whose write lock a heavier writer held
	// past the busy timeout — the whole retry within the one deadline.
	err := retryBusyTx(ctx, heartbeatDeadline, func(ctx context.Context) error {
		// A retried beat starts clean: the failed attempt rolled back,
		// its answer and expiry with it, so only the committed attempt's
		// values return.
		ans, expires = "", time.Time{}
		return e.store.Update(ctx, func(tx *sql.Tx) error {
			now := e.cfg.Now()
			// The heartbeat shows the runner is here, before the sweep can
			// call it stale (§8 "Health").
			if err := e.runnerSeenTx(tx, owner, now); err != nil {
				return err
			}
			if e.beforeHeartbeatSweep != nil {
				e.beforeHeartbeatSweep()
			}
			rep, err := e.sweepTx(tx, now)
			if err != nil {
				return err
			}
			ans, expires, err = e.heartbeatTx(tx, owner, jobID, leaseID, prog, rep, now)
			if err != nil {
				return fmt.Errorf("heartbeat job %d: %w", jobID, err)
			}
			return e.faultBusy()
		})
	})
	if err != nil {
		// The last attempt rolled back, its answer and expiry with it:
		// only a committed beat's values leave the call.
		return "", time.Time{}, err
	}
	return ans, expires, nil
}

func (e *Engine) heartbeatTx(tx *sql.Tx, owner, jobID int64, leaseID string, prog Progress, rep SweepReport, now time.Time) (Answer, time.Time, error) {
	job, err := loadJobTx(tx, jobID)
	if err != nil {
		return "", time.Time{}, err
	}
	switch {
	case job == nil:
		return AnsGone, time.Time{}, nil
	case job.Status == statusCancelled:
		return AnsCancelled, time.Time{}, nil
	case isTerminal(job.Status):
		if job.LeaseID == leaseID && slices.Contains(rep.HardCapped, jobID) {
			return AnsLost, time.Time{}, nil
		}
		return AnsGone, time.Time{}, nil
	case job.LeaseID == "" || job.LeaseID != leaseID:
		return AnsLost, time.Time{}, nil
	case job.LeaseOwner != owner:
		// The lease id matches but the caller is not its holder: the
		// heartbeat of a runner the job was never leased to is lost, so
		// one runner cannot keep another's lease alive.
		return AnsLost, time.Time{}, nil
	}
	epoch, err := epochTx(tx)
	if err != nil {
		return "", time.Time{}, err
	}
	if job.LeaseEpoch < epoch {
		return AnsStaleEpoch, time.Time{}, nil
	}
	// Past the hard cap the lease is lost and the job fails with the cap
	// named (§5.6). The cap measures from the current lease (last_leased),
	// so a re-leased run gets the whole cap again, and is the job's own
	// (jobHardCap), as its lease fixed it. The sweep
	// at the top of this call usually gets here first; this is the same
	// rule for a job the sweep could not fail.
	if c, ok := e.jobHardCap(job.Kind, job.HardCapParts); ok && job.LastLeased != "" {
		if last, err := parseTime(job.LastLeased); err == nil && now.Sub(last) > c.limit {
			capped := last.Add(c.limit)
			accrue := accrualFrom(job.LastLeased, capped)
			reason := capError(job.Kind, c)
			if err := failJobTx(tx, job.ID, reason, accrue, capped, now); err != nil {
				return "", time.Time{}, err
			}
			if _, err := appendEventTx(tx, evJobHardCapped, job.ProjectID, job.TaskID, job.ID,
				eventPayload{Status: statusFailed, Reason: reason}, now); err != nil {
				return "", time.Time{}, err
			}
			// A foreman turn capped here returns its events and
			// re-evaluates the wake like any ending (§4.2); for the
			// other kinds this is a no-op.
			if err := e.foremanFinishedTx(tx, job, statusFailed, now); err != nil {
				return "", time.Time{}, err
			}
			// A capped job whose task waited on a stop-running restart
			// ends without a stop completion: the restart is consumed
			// here, unseeded (§5.6).
			if _, err := e.consumeStopPendingTx(tx, job.ProjectID, job.TaskID, "", now); err != nil {
				return "", time.Time{}, err
			}
			return AnsLost, time.Time{}, nil
		}
	}
	expires := now.Add(e.cfg.LeaseTTL)
	if err := recordProgressTx(tx, job.ID, prog, now); err != nil {
		return "", time.Time{}, err
	}
	// The loop report routes to the foreman like a stall (§5.6), once
	// per job: the signal rides every beat from the trip until the run
	// ends, and one event is the whole of it. The run is not stopped —
	// the foreman decides.
	if prog.Loop && job.TaskID != 0 {
		if err := e.workerLoopTx(tx, job, prog.LoopCall, now); err != nil {
			return "", time.Time{}, err
		}
	}
	if job.Status == statusQueued {
		// The lease expired and nobody re-leased: revive it. last_leased
		// restarts here and only here, so the revived lease's wall time
		// is banked from this moment, not from the lapsed lease; it is the
		// same lease, so the parts of its hard cap stay. Any cap
		// hold on the queued stint is over: the job is live again.
		if _, err := tx.Exec(`UPDATE jobs SET status = 'leased', last_leased = ?, lease_expires_at = ?,
				queued_at = NULL, cap_held_at = NULL, cap_held_layer = NULL, cap_held_key = NULL, slot_hold = 0, updated_at = ? WHERE id = ?`,
			fmtTime(now), fmtTime(expires), fmtTime(now), job.ID); err != nil {
			return "", time.Time{}, fmt.Errorf("revive job %d: %w", job.ID, err)
		}
		if _, err := appendEventTx(tx, evLeaseRevived, job.ProjectID, job.TaskID, job.ID,
			eventPayload{Lease: leasePrefix(leaseID)}, now); err != nil {
			return "", time.Time{}, err
		}
	} else if _, err := tx.Exec(`UPDATE jobs SET lease_expires_at = ?, updated_at = ? WHERE id = ?`,
		fmtTime(expires), fmtTime(now), job.ID); err != nil {
		return "", time.Time{}, fmt.Errorf("extend job %d: %w", job.ID, err)
	}
	// The lease-scoped foreman token, when the job carries one, lives
	// and dies with the lease: a beat that extends the lease extends the
	// token to the same expiry (§12.1).
	if err := extendLeaseTokensTx(tx, job.ID, expires); err != nil {
		return "", time.Time{}, err
	}
	// A pending stop-running restart (§5.6) asks the runner to stop the
	// worker, push and complete stalled; the lease is extended all the
	// same, since that completion still needs it. Every beat repeats the
	// answer until the job ends, a re-lease's included.
	if stop, err := stopRunningTx(tx, job); err != nil {
		return "", time.Time{}, err
	} else if stop {
		return AnsStopRunning, expires, nil
	}
	return AnsOK, expires, nil
}

// recordProgressTx stores a heartbeat's progress timestamps on the job
// (§5.6): last_progress_at when the worker last made progress,
// last_activity_at for the last sign of life — a heartbeat with no
// progress yet still counts as activity, since the runner is on the
// job. Of the events only one line is stored, the newest that is not a
// tool end: a tool end carries the call's id, not the tool's name, so
// it says nothing to a person. The rest ride the protocol for the
// reports that need them.
func recordProgressTx(tx *sql.Tx, jobID int64, prog Progress, now time.Time) error {
	progress, activity := prog.LastProgressAt, prog.LastActivityAt
	if activity.IsZero() {
		activity = now
	}
	var sets []string
	var args []any
	if !progress.IsZero() {
		sets = append(sets, "last_progress_at = ?")
		args = append(args, fmtTime(progress))
	}
	for i := len(prog.Events) - 1; i >= 0; i-- {
		// The newest event that names something, one short line, for
		// the status views (§10); the rules read only the times. A
		// heartbeat of tool ends alone leaves the last event as it was.
		if strings.HasPrefix(prog.Events[i], "tool_end") {
			continue
		}
		sets = append(sets, "last_event = ?")
		args = append(args, oneLine(prog.Events[i], lastEventLimit))
		break
	}
	sets = append(sets, "last_activity_at = ?", "updated_at = ?")
	args = append(args, fmtTime(activity), fmtTime(now))
	args = append(args, jobID)
	if _, err := tx.Exec("UPDATE jobs SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		return fmt.Errorf("record progress on job %d: %w", jobID, err)
	}
	return nil
}

// Completion is a runner's answer for a job (§5.4, §5.5, §12.3):
// exactly one of Result or Error, the check result when the runner ran
// the task's check, and the harness session the run ended on — written
// back so the next session-mode job on the key resumes it (§4.2).
// Artifacts are not the completion's to name: the runner uploads them
// through the artifact endpoint (§9), which stores them itself, so a
// runner can never point the engine's readers at a path of its
// choosing. Outcome, when set, names a run the runner stopped itself
// (§5.6): stalled, or past its class time cap. It rides with a Result
// — the stopped run's outcome block — and ends the job as stalled
// rather than done.
type Completion struct {
	Usage       *adapter.Usage
	WallSeconds *float64
	Result      string
	Error       string
	CheckResult string
	// CheckRecord is, with a passing check, the digest of what the check
	// ran — its command and the setup run before it (§7.1 "An identical
	// tree is not checked again"). Kept on the job only beside a check
	// that ran and passed.
	CheckRecord string
	SessionID   string
	Outcome     string
	// PushStarted and PushClear say whether a release's git push began and
	// whether the attempt gave a clear answer.
	PushStarted bool
	PushClear   bool
	// ErrorKind sorts an Error — "limit" when the CLI hit its
	// subscription limit (§4.4), "setup" or "infra" when the job's own
	// environment or plumbing failed (§5.7, §5.1) — and LimitUntil is
	// the reset time then, RFC3339, empty when unknown. LimitModel is the
	// model line the limit named, empty for the whole quota scope.
	ErrorKind  string
	LimitUntil string
	LimitModel string
	// PromptSize and PromptLimit ride with the error kind prompt_too_big
	// (§5.2), in bytes: the longest argument of the command, its closing
	// zero byte included, and the most the runner's system takes for one;
	// or, with no PromptLimit, the arguments and environment together. 0
	// on every other completion, and from an older runner.
	PromptSize  int64
	PromptLimit int64
	// Branch and its size against the task's base (files changed, lines
	// added and removed) ride with the error kind check_env (§5.5): the
	// branch the runner published before the check that could not run.
	// Empty on every other completion, whose branch its Result names.
	Branch       string
	FilesChanged int64
	LinesAdded   int64
	LinesRemoved int64
	// StaleDropped names the target branch whose stale waiting ref a
	// land job deleted (§7.1): the landings that waited on it land again.
	StaleDropped string
}

// Complete finishes a job as done or failed — or, when the completion
// carries a stop outcome, as stalled (§5.6). It is accepted while the
// lease id matches and the caller is the lease's holder, even after the
// lease expired and the job went back to queued, as long as nobody
// re-leased it: a runner returning from an outage delivers its answer
// instead of forcing a re-run (§12.3). It is idempotent per lease id,
// answers gone when the job was finished by someone else, lost after a
// re-lease or from a runner that does not hold the lease, and cancelled
// when the job was cancelled.
func (e *Engine) Complete(ctx context.Context, owner, jobID int64, leaseID string, c Completion) (Answer, error) {
	if (c.Result == "") == (c.Error == "") {
		return "", fmt.Errorf("complete job %d: exactly one of result or error is required", jobID)
	}
	if c.Outcome != "" {
		if !isStopOutcome(c.Outcome) && !isLandOutcome(c.Outcome) {
			return "", fmt.Errorf("complete job %d: outcome must be %s, %s, %s, %s or %s when set, not %q",
				jobID, OutcomeStalled, OutcomeTimeCap, OutcomeLandHeld, OutcomeLandNotReady, OutcomeLandReady, c.Outcome)
		}
		if c.Error != "" {
			return "", fmt.Errorf("complete job %d: an outcome names a stopped run's result, not an error", jobID)
		}
	}
	var ans Answer
	// A completion that began is finished on a context of its own, like a
	// heartbeat: a request that gives up mid-call must not roll the
	// transaction back while its statements still run.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeDeadline)
	defer cancel()
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		a, err := e.completeTx(tx, owner, jobID, leaseID, c, now)
		if err != nil {
			return fmt.Errorf("complete job %d: %w", jobID, err)
		}
		ans = a
		return nil
	})
	return ans, err
}

func (e *Engine) completeTx(tx *sql.Tx, owner, jobID int64, leaseID string, c Completion, now time.Time) (Answer, error) {
	job, err := loadJobTx(tx, jobID)
	if err != nil {
		return "", err
	}
	switch {
	case job == nil:
		return AnsGone, nil
	case job.Status == statusCancelled:
		return AnsCancelled, nil
	case isTerminal(job.Status):
		if job.DoneLease == leaseID {
			return AnsAlready, nil
		}
		return AnsGone, nil
	case job.LeaseID == "" || job.LeaseID != leaseID:
		return AnsLost, nil
	case job.LeaseOwner != owner:
		// As in release: the lease id is the capability, the owner the
		// identity, and a completion from anyone else is lost.
		return AnsLost, nil
	}
	epoch, err := epochTx(tx)
	if err != nil {
		return "", err
	}
	if job.LeaseEpoch < epoch {
		return AnsStaleEpoch, nil
	}

	// The land_ready gate's outcomes (issue #87) belong to a land job
	// alone; anything else completing with one is a caller's mistake.
	if isLandOutcome(c.Outcome) && job.Kind != KindLand {
		return "", fmt.Errorf("complete job %d: the %s outcome belongs to a land job", jobID, c.Outcome)
	}

	// A land job that deleted the target's stale waiting ref says so on
	// whatever completion it ends with, an error included.
	if job.Kind == KindLand && c.StaleDropped != "" {
		if err := e.relandStaleWaitingTx(tx, job, c.StaleDropped, now); err != nil {
			return "", err
		}
	}
	// A sync attempt drops the same stale ref (§7.1): the landings that
	// waited on it land again, and the waiting sync's merge is forgotten.
	if job.Kind == KindSync && c.StaleDropped != "" {
		if err := e.syncStaleDroppedTx(tx, job, c.StaleDropped, now); err != nil {
			return "", err
		}
	}

	// A stop outcome ends the job as stalled (§5.6); the land_ready
	// gate's outcomes (issue #87) end it done, for the gate answered.
	status := statusDone
	if isStopOutcome(c.Outcome) {
		status = statusStalled
	}
	result, err := json.Marshal(struct {
		Result    string `json:"result"`
		SessionID string `json:"session_id,omitempty"`
	}{c.Result, c.SessionID})
	if err != nil {
		return "", fmt.Errorf("encode result: %w", err)
	}
	if c.Error != "" {
		status = statusFailed
		result, err = json.Marshal(struct {
			Error string `json:"error"`
		}{c.Error})
		if err != nil {
			return "", fmt.Errorf("encode error: %w", err)
		}
	}
	errorKind := ""
	if c.Error != "" {
		errorKind = c.ErrorKind
	}
	usage := c.Usage
	if usage == nil {
		usage = &adapter.Usage{}
	}
	cost, sessionCost, err := jobCostTx(tx, job.ID, c.SessionID, usage)
	if err != nil {
		return "", err
	}
	accrue := accrualFrom(job.LastLeased, now)
	checkRecord := ""
	if _, ran := parseCheckResult(c.CheckResult); ran && checkPassed(c.CheckResult) && c.Error == "" {
		checkRecord = c.CheckRecord
	}
	if err := jobLeaseEndedTx(tx, job.ID, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE jobs SET status = ?, result = ?, done_lease = ?,
		lease_expires_at = NULL, last_leased = NULL, queued_at = NULL,
		leased_seconds = leased_seconds + ?, updated_at = ?, check_record = ?,
		check_result = COALESCE(NULLIF(?, ''), check_result), error_kind = ?,
		input_tokens = ?, output_tokens = ?, cached_input_tokens = ?, reasoning_tokens = ?, cost_usd = ?, session_cost_usd = ?, wall_seconds = ?, model_calls = ?
		WHERE id = ?`, status, string(result), leaseID, accrue, fmtTime(now), checkRecord, c.CheckResult, errorKind,
		usage.InputTokens, usage.OutputTokens, usage.CachedInputTokens, usage.ReasoningTokens, cost, sessionCost, c.WallSeconds, usage.ModelCalls, job.ID); err != nil {
		return "", fmt.Errorf("finish job %d: %w", job.ID, err)
	}
	// The turn is over, and its lease-scoped foreman token with it
	// (§12.1): revoked here, in the same transaction as the completion.
	if err := revokeLeaseTokensTx(tx, job.ID); err != nil {
		return "", err
	}
	// Artifacts arrive only through the upload endpoint (§9), which
	// stores the blob itself: a completion carries references to
	// nothing the engine can be pointed at.
	eventID, err := appendEventTx(tx, evJobCompleted, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Status: completionStatus(c), Lease: leasePrefix(leaseID)}, now)
	if err != nil {
		return "", err
	}
	if c.Result != "" && job.Kind != KindLand && job.Kind != KindSweep && job.Kind != KindSync && job.Kind != KindRelease {
		// The run's answer is a conversation item too (§9): what the
		// worker ended saying, kept with the event that ended the job. Land,
		// sweep, sync and release jobs have no worker; their internal records are the
		// job's result and the events below, never a worker's words.
		if err := appendMessageTx(tx, job.ProjectID, eventID, msgKindWorkerResult,
			authorWorker, workerResultMessage(c.Result), now); err != nil {
			return "", err
		}
	}
	if c.SessionID != "" && job.Kind != KindReview && job.Kind != KindPlanReview {
		// A review's session is never the key's resume target (§7): the
		// key holds several sessions in turn — the author's, a
		// cross-family reviewer's — and the fix round a changes verdict
		// queues must resume the author's, whose runner the session's
		// affinity also pins (§8). Writing the reviewer's id here would
		// send that fix round to the reviewer's session instead. A plan
		// review's session is nobody's resume target either (§6.2):
		// its key holds the plan's review rounds alone.
		// A foreman turn that ran on another harness than the project's
		// current one (the project switched while it ran) must not leave
		// its session behind: the new foreman would resume the old CLI's.
		stale, err := foremanSessionStaleTx(tx, job)
		if err != nil {
			return "", err
		}
		if !stale {
			if err := upsertSessionTx(tx, job.Key, job.LeaseOwner, c.SessionID, now); err != nil {
				return "", err
			}
		}
	}
	if job.Kind == KindFix && c.Error != "" && c.ErrorKind == string(adapter.ErrResumeFailed) {
		// The CLI no longer knows the session the fix round tried to resume
		// (§5.6): clear the key's stored id, after the write-back above, so
		// the fresh job this completion queues — and any later session-mode
		// job on the key — starts fresh instead of resuming the refused id
		// again. Without the clear, a fresh job that fails before reporting
		// a session id would let its retry resume the refused id, be refused
		// again and earn another fresh start, looping.
		if _, err := tx.Exec(`UPDATE sessions SET harness_session_id = NULL WHERE key = ?`, job.Key); err != nil {
			return "", fmt.Errorf("clear the refused session of %s: %w", job.Key, err)
		}
	}
	// The agent's quota and health follow its completion (§8): a limit
	// cools the account, an auth error or a streak of failures breaks
	// the agent.
	if err := e.agentOutcomeTx(tx, job, c, now); err != nil {
		return "", err
	}
	if job.Kind == KindForeman {
		// A limit hit marks the foreman limited before the inbox settles,
		// so the settle's wake already sees it (§4.4).
		if err := foremanLimitHitTx(tx, job, c, e.cfg.LimitCooling, now); err != nil {
			return "", err
		}
		// A prompt too big to start the CLI holds the foreman the same way.
		if err := foremanPromptTooBigTx(tx, job, c, now); err != nil {
			return "", err
		}
		// A done turn reports to the user (§3, §10) before the inbox
		// settles, so the report is in the log ahead of anything the
		// settle's wake appends.
		if status == statusDone {
			if err := foremanReportTx(tx, job, c, now); err != nil {
				return "", err
			}
		}
		// The turn's events are consumed by its completion, never before
		// (§4.2), and the next wake is evaluated in this same transaction.
		return AnsOK, e.foremanFinishedTx(tx, job, status, now)
	}
	if job.Kind == KindLand {
		// A landing (§7.1): the completion's payload is the landing
		// record, and the task lands or parks on its outcome.
		return AnsOK, e.landCompletedTx(tx, job, c, now)
	}
	if job.Kind == KindSync {
		// The land-target sync (§7.1): the completion's payload is the
		// sync record; the project's standing record and gate move on its
		// outcome, and no task parks. A land target changed while it ran
		// gets its own attempt behind it.
		if err := e.syncCompletedTx(tx, job, c, now); err != nil {
			return "", err
		}
		return AnsOK, e.syncRetargetTx(tx, job, now)
	}
	if job.Kind == KindRelease {
		// A release's phase (§7.1): the completion's payload is the phase's
		// record, and the release moves on or settles by it.
		return AnsOK, e.releaseCompletedTx(tx, job, c, now)
	}
	if job.Kind == KindPlanReview {
		// A plan review (§6.2): the verdict block moves the plan,
		// its amendment rounds or its approval-rule evaluation.
		return AnsOK, e.planReviewCompletedTx(tx, job, c, now)
	}
	if job.TaskID == 0 && job.Kind == KindReview {
		// A standalone review has no task to move (§7): its verdict goes
		// to the outcome record and the history alone.
		return AnsOK, e.standaloneReviewCompletedTx(tx, job, c, now)
	}
	if job.TaskID != 0 {
		// The task's state follows its job's completion (§3, §6.1, §7):
		// reviewing behind a passed check, done behind a verdict or a
		// non-implement class, or parked at needs_foreman — each move in
		// this same transaction, each with its event.
		if err := e.taskAfterCompletionTx(tx, job, c, now); err != nil {
			return "", err
		}
	}
	return AnsOK, nil
}

// Release gives a job back (§12.3): queued again with the attempt
// refunded and the lease cleared — a late heartbeat or complete from
// the releaser is lost — while the releaser does not see the job again
// until the exclusion lapses. The caller must be the lease's owner: a
// release under anyone else's name is lost, so released_by and the
// exclusion window can never be pinned on a runner that does not hold
// the lease. The reason is kept, bounded to 500 bytes. Idempotent per
// lease id. The one job it ends instead of queueing is a release's after
// job (§7.1), whose command may have run.
func (e *Engine) Release(ctx context.Context, owner, jobID int64, leaseID, reason string) (Answer, error) {
	return e.release(ctx, owner, jobID, leaseID, reason, true)
}

// ReleaseCut gives back a job the runner's own shutdown cut (§5.1): a
// release as above, but with no exclusion window. The runner is going
// away, not refusing the job, and the runner that starts next on its
// state directory registers under the same id, so an exclusion would
// keep the job from the one runner meant to take it.
func (e *Engine) ReleaseCut(ctx context.Context, owner, jobID int64, leaseID, reason string) (Answer, error) {
	return e.release(ctx, owner, jobID, leaseID, reason, false)
}

func (e *Engine) release(ctx context.Context, owner, jobID int64, leaseID, reason string, exclude bool) (Answer, error) {
	var ans Answer
	// As a completion: a release that began is finished on a context of
	// its own, so the request's end cannot roll it back mid-write.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeDeadline)
	defer cancel()
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		a, err := e.releaseTx(tx, owner, jobID, leaseID, reason, exclude, now)
		if err != nil {
			return fmt.Errorf("release job %d: %w", jobID, err)
		}
		ans = a
		return nil
	})
	return ans, err
}

func (e *Engine) releaseTx(tx *sql.Tx, owner, jobID int64, leaseID, reason string, exclude bool, now time.Time) (Answer, error) {
	job, err := loadJobTx(tx, jobID)
	if err != nil {
		return "", err
	}
	switch {
	case job == nil:
		return AnsGone, nil
	case job.Status == statusCancelled:
		return AnsCancelled, nil
	case leaseID != "" && job.ReleasedLease == leaseID:
		return AnsAlready, nil
	case isTerminal(job.Status):
		return AnsGone, nil
	case job.LeaseID == "" || job.LeaseID != leaseID:
		return AnsLost, nil
	case job.LeaseOwner != owner:
		// The lease id matches but the caller is not its holder: losing
		// here keeps released_by — and with it the exclusion window —
		// from landing on a runner the job was never leased to.
		return AnsLost, nil
	}
	epoch, err := epochTx(tx)
	if err != nil {
		return "", err
	}
	if job.LeaseEpoch < epoch {
		return AnsStaleEpoch, nil
	}
	// An after_release job is given back to nobody: its command may have run.
	if ended, err := e.endAfterReleaseJobTx(tx, job, "the runner gave the job back: "+boundNote(reason), now, now); err != nil {
		return "", err
	} else if ended {
		if _, err := tx.Exec("UPDATE jobs SET release_note = ?, released_lease = ? WHERE id = ?", boundNote(reason), leaseID, job.ID); err != nil {
			return "", fmt.Errorf("record the release of job %d: %w", job.ID, err)
		}
		return AnsOK, nil
	}
	if err := markReleasePushLeaseEndedTx(tx, job.ID); err != nil {
		return "", err
	}
	if err := requeueForemanTurnTx(tx, job, now); err != nil {
		return "", err
	}
	accrue := accrualFrom(job.LastLeased, now)
	// The exclusion names the releaser and its window; a cut job's
	// release (ReleaseCut) sets neither, so any runner leases it next.
	var releasedBy, releasedUntil any
	if exclude {
		releasedBy, releasedUntil = owner, fmtTime(now.Add(e.cfg.ReleaseExclude))
	}
	if err := jobLeaseEndedTx(tx, job.ID, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE jobs SET status = 'queued', lease_id = NULL, lease_owner = NULL,
		lease_expires_at = NULL, lease_epoch = NULL, attempts = max(attempts - 1, 0),
		queued_at = ?, released_by = ?, released_until = ?, release_note = ?, released_lease = ?,
		last_leased = NULL, leased_seconds = leased_seconds + ?, updated_at = ?
		WHERE id = ?`,
		fmtTime(now), releasedBy, releasedUntil, boundNote(reason), leaseID,
		accrue, fmtTime(now), job.ID); err != nil {
		return "", fmt.Errorf("requeue job %d: %w", job.ID, err)
	}
	if job.Kind == KindForeman {
		// A turn requeued after a harness switch opens a fresh session.
		if err := e.refreshQueuedForemanTurnsTx(tx, job.ProjectID, now); err != nil {
			return "", err
		}
	}
	// The lease the token was minted for is gone, so the token is too
	// (§12.1); the turn's next lease mints a fresh one.
	if err := revokeLeaseTokensTx(tx, job.ID); err != nil {
		return "", err
	}
	if _, err := appendEventTx(tx, evJobReleased, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Reason: boundNote(reason), Lease: leasePrefix(leaseID), Owner: owner}, now); err != nil {
		return "", err
	}
	return AnsOK, nil
}

// Cancel stops a live job (§12.1): it goes to cancelled whatever lease
// is running on it, and the key's follow-up flag clears. The runner
// learns on its next heartbeat or complete. Cancel is not fenced: it
// carries no lease, so a client may cancel through a recover (§6.4).
func (e *Engine) Cancel(ctx context.Context, jobID int64) (Answer, error) {
	var ans Answer
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		job, err := loadJobTx(tx, jobID)
		if err != nil {
			return err
		}
		switch {
		case job == nil:
			ans = AnsGone
		case job.Status == statusCancelled:
			ans = AnsAlready
		case isTerminal(job.Status):
			ans = AnsGone
		default:
			ans, err = e.cancelTx(tx, job, "", now)
		}
		if err != nil {
			return fmt.Errorf("cancel job %d: %w", jobID, err)
		}
		return nil
	})
	return ans, err
}

// cancelTx ends a live job as cancelled, banking whatever the lease in
// force has run up. Reason names who asked: empty for a plain cancel, or
// the submit that replaced the job with a restart round (§5.6).
func (e *Engine) cancelTx(tx *sql.Tx, job *jobRow, reason string, now time.Time) (Answer, error) {
	if job.Attempts > 0 {
		if err := markReleasePushLeaseEndedTx(tx, job.ID); err != nil {
			return "", err
		}
	}
	accrue := accrualFrom(job.LastLeased, now)
	if err := jobLeaseEndedTx(tx, job.ID, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE jobs SET status = 'cancelled', followup = 0, lease_expires_at = NULL,
		last_leased = NULL, queued_at = NULL, leased_seconds = leased_seconds + ?, updated_at = ?
		WHERE id = ?`, accrue, fmtTime(now), job.ID); err != nil {
		return "", fmt.Errorf("cancel job %d: %w", job.ID, err)
	}
	if err := revokeLeaseTokensTx(tx, job.ID); err != nil {
		return "", err
	}
	// A cancelled task job leaves no stop-running restart to consume
	// (§5.6): its stop never completes.
	if job.TaskID != 0 && job.Key == fmt.Sprintf("task:%d", job.TaskID) {
		if err := clearStopPendingTx(tx, job.TaskID, now); err != nil {
			return "", err
		}
	}
	if _, err := appendEventTx(tx, evJobCancelled, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Reason: reason}, now); err != nil {
		return "", err
	}
	// A release whose after job is cancelled is pushed already (§7.1): it
	// settles here, whoever cancelled the job.
	if job.Kind == KindRelease {
		why := "the job was cancelled"
		if reason != "" {
			why += ": " + reason
		}
		if err := e.settleLostAfterReleaseTx(tx, job.ID, why, now); err != nil {
			return "", err
		}
	}
	// A cancelled foreman turn returns its events to pending (§4.2), and
	// the wake that follows runs in this same transaction.
	if err := e.foremanFinishedTx(tx, job, statusCancelled, now); err != nil {
		return "", err
	}
	return AnsOK, nil
}

// BumpFenceEpoch raises the store-wide fence epoch (§6.4), for recover:
// from here on, every lease, heartbeat or complete that references the
// pre-recovery epoch is refused, so a late runner cannot write into the
// rebuilt store.
func (e *Engine) BumpFenceEpoch(ctx context.Context) (int, error) {
	var epoch int64
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		var err error
		epoch, err = e.bumpFenceEpochTx(tx, e.cfg.Now())
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("bump fence epoch: %w", err)
	}
	return int(epoch), nil
}

func (e *Engine) bumpFenceEpochTx(tx *sql.Tx, now time.Time) (int64, error) {
	if _, err := e.sweepTx(tx, now); err != nil {
		return 0, err
	}
	if _, err := tx.Exec("UPDATE meta SET fence_epoch = fence_epoch + 1 WHERE id = 1"); err != nil {
		return 0, fmt.Errorf("bump fence_epoch: %w", err)
	}
	// Every lease the bump fences out takes its lease-scoped token
	// with it (§6.4, §12.1); leases granted under the new epoch mint
	// fresh ones.
	if err := revokeAllLeaseTokensTx(tx); err != nil {
		return 0, err
	}
	epoch, err := epochTx(tx)
	if err != nil {
		return 0, err
	}
	_, err = appendEventTx(tx, evFenceEpochBumped, 0, 0, 0, eventPayload{Epoch: epoch}, now)
	return epoch, err
}

// MarkRecovered is the last step of a recover (§6.4), in one transaction:
// it bumps the fence epoch, so a late runner's lease, heartbeat or
// complete from before the recovery is refused, and stamps the recovery
// time, from which the engine holds dispatch for one lease-expiry window
// (dispatchHeldTx) so the runners whose heartbeats now fail have killed
// their workers before anything is leased again.
func (e *Engine) MarkRecovered(ctx context.Context) (epoch int, err error) {
	var n int64
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		var err error
		if n, err = e.bumpFenceEpochTx(tx, now); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE meta SET recovered_at = ? WHERE id = 1", fmtTime(now)); err != nil {
			return fmt.Errorf("stamp recovered_at: %w", err)
		}
		_, err = appendEventTx(tx, evStoreRecovered, 0, 0, 0, eventPayload{Epoch: n}, now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("mark recovered: %w", err)
	}
	return int(n), nil
}

// dispatchHeldTx reports whether the dispatch hold after a recover is
// still on at now: recovered_at plus one lease TTL.
func (e *Engine) dispatchHeldTx(tx *sql.Tx, now time.Time) (bool, error) {
	var at sql.NullString
	if err := tx.QueryRow("SELECT recovered_at FROM meta WHERE id = 1").Scan(&at); err != nil {
		return false, fmt.Errorf("read recovered_at: %w", err)
	}
	if !at.Valid || at.String == "" {
		return false, nil
	}
	t, err := parseTime(at.String)
	if err != nil {
		return false, fmt.Errorf("recovered_at: %w", err)
	}
	return now.Before(t.Add(e.cfg.LeaseTTL)), nil
}

// planWorkerSecondsTx sums the leased wall time the plan's jobs have
// banked, the plan's worker time, inside the caller's read transaction.
// Foreman turns belong to no task, so they are not worker time.
func planWorkerSecondsTx(tx *sql.Tx, planID int64) (time.Duration, error) {
	var secs int64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(j.leased_seconds), 0)
		FROM jobs j JOIN tasks t ON t.id = j.task_id
		WHERE t.plan_id = ?`, planID).Scan(&secs); err != nil {
		return 0, fmt.Errorf("sum worker time of plan %d: %w", planID, err)
	}
	return time.Duration(secs) * time.Second, nil
}

// jobCostTx is the job's own cost and the session total it reported. An
// adapter that flags its cost cumulative (Claude's total_cost_usd on a
// resumed session) reports the session's running total; the job's cost is
// that minus the latest earlier job's recorded total for the same session,
// never below zero. With no earlier total (first job, fresh or forked
// session) the reported value stands. Other adapters report per-invocation
// cost, which is stored as is and records no session total.
func jobCostTx(tx *sql.Tx, jobID int64, sessionID string, usage *adapter.Usage) (cost, sessionCost *float64, err error) {
	if usage.CostUSD == nil || !usage.CostCumulative {
		return usage.CostUSD, nil, nil
	}
	total := *usage.CostUSD
	sessionCost = &total
	cost = &total
	if sessionID == "" {
		return cost, sessionCost, nil
	}
	var prev sql.NullFloat64
	err = tx.QueryRow(`SELECT session_cost_usd FROM jobs
		WHERE id < ? AND session_cost_usd IS NOT NULL AND json_extract(result, '$.session_id') = ?
		ORDER BY id DESC LIMIT 1`, jobID, sessionID).Scan(&prev)
	if err == sql.ErrNoRows {
		return cost, sessionCost, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("job %d earlier session cost: %w", jobID, err)
	}
	delta := math.Max(total-prev.Float64, 0)
	return &delta, sessionCost, nil
}
