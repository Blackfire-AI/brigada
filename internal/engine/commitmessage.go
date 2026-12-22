package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/landing"
)

// What a landing takes from the task's author jobs (§7.1), read one way
// for the land job's grant and for `brigada land`, and the refusal of a
// landing that has no commit message, or one without a required line.

// authorLandData is the part of a landing's data the author jobs give.
// JobID is the last done work or fix job, 0 when there is none; Summary,
// Family and Model are that job's. CommitMessage is the task's commit
// message, CommitLines the lines the task requires and MissingLines the
// required lines it lacks (commitMessageTx).
type authorLandData struct {
	JobID         int64
	Summary       string
	CommitMessage string
	CommitLines   []string
	MissingLines  []string
	Family        string
	Model         string
}

// authorLandDataTx reads a task's author data for its landing (§7.1).
func authorLandDataTx(tx *sql.Tx, taskID int64) (authorLandData, error) {
	var d authorLandData
	var agent int64
	var result string
	err := tx.QueryRow(`SELECT id, COALESCE(agent_id, 0), COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done' ORDER BY id DESC LIMIT 1`, taskID).
		Scan(&d.JobID, &agent, &result)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return d, fmt.Errorf("read the last author job of task %d: %w", taskID, err)
	default:
		if wr, ok := parseWorkerResult(jobResultText(result)); ok {
			d.Summary = wr.Summary
		}
	}
	if agent != 0 {
		err := tx.QueryRow("SELECT family, model FROM agents WHERE id = ?", agent).Scan(&d.Family, &d.Model)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return d, fmt.Errorf("read agent %d: %w", agent, err)
		}
	}
	d.CommitMessage, d.MissingLines, err = commitMessageTx(tx, taskID)
	if err != nil {
		return d, err
	}
	var rawLines string
	err = tx.QueryRow("SELECT commit_lines FROM tasks WHERE id = ?", taskID).Scan(&rawLines)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return d, fmt.Errorf("read the commit lines of task %d: %w", taskID, err)
	}
	d.CommitLines = parseCommitLines(rawLines)
	return d, nil
}

// commitMessageTx is the task's commit message (§5.4, §7.1), checked
// against the lines the task requires (§6.1): msg is the one recorded on
// the task (SetCommitMessage) when there is one, else the newest usable
// commit_message any work or fix job of the task returned, whatever the
// job's status; "" when neither gives one. missing are the required lines
// msg lacks: the chosen message alone is judged, an older one that has
// them never taking its place. A message with missing lines, like none,
// does not land.
func commitMessageTx(tx *sql.Tx, taskID int64) (msg string, missing []string, err error) {
	var recorded, rawLines string
	err = tx.QueryRow("SELECT commit_message, commit_lines FROM tasks WHERE id = ?", taskID).Scan(&recorded, &rawLines)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("read the commit message of task %d: %w", taskID, err)
	}
	msg = recorded
	if msg == "" {
		if msg, err = runCommitMessageTx(tx, taskID); err != nil || msg == "" {
			return "", nil, err
		}
	}
	return msg, landing.MissingLines(msg, parseCommitLines(rawLines)), nil
}

// runCommitMessageTx is the newest usable commit_message of the task's
// work and fix jobs; "" when none returned one.
func runCommitMessageTx(tx *sql.Tx, taskID int64) (string, error) {
	rows, err := tx.Query(`SELECT COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') ORDER BY id DESC`, taskID)
	if err != nil {
		return "", fmt.Errorf("read the commit message of task %d: %w", taskID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return "", fmt.Errorf("read the commit message of task %d: %w", taskID, err)
		}
		if wr, ok := parseWorkerResult(jobResultText(result)); ok && landing.HasSubject(wr.CommitMessage) {
			return wr.CommitMessage, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read the commit message of task %d: %w", taskID, err)
	}
	return "", nil
}

// clearCommitMessageTx drops the message SetCommitMessage recorded, which
// a task_restart does (§7.1): it described the old attempt's diff. It
// reports whether there was one.
func clearCommitMessageTx(tx *sql.Tx, taskID int64) (bool, error) {
	r, err := tx.Exec("UPDATE tasks SET commit_message = '' WHERE id = ? AND commit_message <> ''", taskID)
	if err != nil {
		return false, fmt.Errorf("clear the commit message of task %d: %w", taskID, err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clear the commit message of task %d: %w", taskID, err)
	}
	return n > 0, nil
}

// quotedLines names required lines in a refusal.
func quotedLines(lines []string) string {
	q := make([]string, len(lines))
	for i, l := range lines {
		q[i] = strconv.Quote(l)
	}
	return strings.Join(q, ", ")
}

// noCommitMessageReason words the hold of a task with no commit message.
const noCommitMessageReason = "the landing is refused: the commit message is missing, for no work or fix run of the task returned a usable commit_message; write one with task_commit_message, or restart the task"

// landRefusalTx reports why the task's landing may not be squashed
// (§7.1): a stale base, no commit message, or one that lacks a required
// line. park is nil when nothing
// refuses it; else it parks the task, and why names the cause in a
// cancelled land job.
func (e *Engine) landRefusalTx(tx *sql.Tx, project, taskID int64, now time.Time) (park func() error, why string, err error) {
	dep, baseRef, depBranch, stale, err := staleBaseTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	if stale {
		return func() error {
			return e.parkStaleBaseTx(tx, project, taskID, dep, baseRef, depBranch, "the landing is refused", true, now)
		}, "the base is stale", nil
	}
	msg, missing, err := commitMessageTx(tx, taskID)
	if err != nil || (msg != "" && len(missing) == 0) {
		return nil, "", err
	}
	reason, why := noCommitMessageReason, "the commit message is missing"
	if len(missing) > 0 {
		reason = "the landing is refused: the commit message lacks a line the task requires: missing " + quotedLines(missing) +
			"; write one with task_commit_message, or restart the task"
		why = "the commit message lacks a required line"
	}
	// Only a done task lands, so only one is parked for its message: a job
	// that names a task still in work parks nothing.
	var state string
	if err := tx.QueryRow("SELECT state FROM tasks WHERE id = ?", taskID).Scan(&state); err != nil {
		return nil, "", fmt.Errorf("read task %d: %w", taskID, err)
	}
	if state != taskDone {
		return nil, "", nil
	}
	return func() error {
		return e.parkNoCommitMessageTx(tx, project, taskID, reason, now)
	}, why, nil
}

// parkNoCommitMessageTx parks a task that has no commit message it may
// land with (§7.1), reason saying which: needs_foreman under no land cause, any held land-gate hold
// beside it dropped, and the task_no_commit_message event sent to the
// foreman's wake.
func (e *Engine) parkNoCommitMessageTx(tx *sql.Tx, project, taskID int64, reason string, now time.Time) error {
	payload := eventPayload{Status: taskNeedsForeman, Reason: reason}
	if err := e.parkTaskTx(tx, taskID, noLandCause, evTaskNoCommitMessage, payload, now); err != nil {
		return fmt.Errorf("park task %d with no commit message: %w", taskID, err)
	}
	if _, err := tx.Exec(`DELETE FROM land_holds WHERE task_id = ? AND state = 'held'`, taskID); err != nil {
		return fmt.Errorf("drop the land hold of task %d: %w", taskID, err)
	}
	if err := inboxEventTx(tx, evTaskNoCommitMessage, project, taskID, 0, payload, now); err != nil {
		return err
	}
	return e.wakeForemanTx(tx, project, now)
}

// CommitMessageWaiting is SetCommitMessage's outcome when the land rule
// queued nothing yet: the landing waits, as any approved task's does.
const CommitMessageWaiting = "waiting"

// CommitMessageResult is what SetCommitMessage did: the message is
// recorded, and the land rule ran. Outcome is LandRetryQueued (JobID the
// land job, or Reason the batch it waits behind), LandRetryHeld or
// LandRetryStaleBase (Reason says why), or CommitMessageWaiting.
type CommitMessageResult struct {
	TaskID  int64
	Outcome string
	JobID   int64
	Reason  string
}

// CommitMessageRefusal is a commit message SetCommitMessage refuses;
// nothing changed.
type CommitMessageRefusal struct{ Reason string }

func (r CommitMessageRefusal) Error() string { return r.Reason }

// SetCommitMessage records the commit message of a task parked because no
// run returned one, or because the one chosen lacks a required line
// (§7.1), returns the task to done and runs the land
// rule on it, every gate applying. The message needs a subject line and
// at most landing.MessageBytes bytes, and each line the task requires as
// a line of its body. Any other task or message is refused with a
// CommitMessageRefusal.
func (e *Engine) SetCommitMessage(ctx context.Context, project, taskID int64, message string) (CommitMessageResult, error) {
	if !landing.HasSubject(message) {
		return CommitMessageResult{}, CommitMessageRefusal{"the commit message has no subject: its first line must say something"}
	}
	if len(message) > landing.MessageBytes {
		return CommitMessageResult{}, CommitMessageRefusal{fmt.Sprintf("the commit message is %d bytes, over the %d allowed", len(message), landing.MessageBytes)}
	}
	var res CommitMessageResult
	var refusal error
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		res, refusal = CommitMessageResult{TaskID: taskID}, nil
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		if err := commitMessageWantedTx(tx, project, taskID); err != nil {
			if errors.As(err, &CommitMessageRefusal{}) {
				refusal = err
				return nil // the sweep's own changes still commit
			}
			return err
		}
		var rawLines string
		if err := tx.QueryRow("SELECT commit_lines FROM tasks WHERE id = ?", taskID).Scan(&rawLines); err != nil {
			return fmt.Errorf("read the commit_lines of task %d: %w", taskID, err)
		}
		if missing := landing.MissingLines(message, parseCommitLines(rawLines)); len(missing) > 0 {
			refusal = CommitMessageRefusal{"the commit message lacks a line the task requires as a whole line of its body: missing " + quotedLines(missing)}
			return nil // the sweep's own changes still commit
		}
		if _, err := tx.Exec(`UPDATE tasks SET commit_message = ?, state = ?, land_env_cause = '', updated_at = ? WHERE id = ?`,
			message, taskDone, fmtTime(now), taskID); err != nil {
			return fmt.Errorf("record the commit message of task %d: %w", taskID, err)
		}
		if _, err := appendEventTx(tx, evTaskCommitMessageSet, project, taskID, 0,
			eventPayload{Status: taskDone}, now); err != nil {
			return err
		}
		// The return to done is a finish, with its dependents' release.
		if err := e.releaseDependentsTx(tx, project, taskID, now); err != nil {
			return err
		}
		r, err := e.landRuleTx(tx, taskID, now)
		if err != nil {
			return err
		}
		res.Outcome, res.JobID, res.Reason = r.Outcome, r.JobID, r.Reason
		if res.Outcome == "" {
			res.Outcome = CommitMessageWaiting
		}
		return nil
	})
	if err == nil {
		err = refusal
	}
	if err != nil {
		return CommitMessageResult{}, err
	}
	return res, nil
}

// commitMessageWantedTx refuses, with a CommitMessageRefusal, every task
// but one of the project parked at needs_foreman for its commit message:
// missing, or without a required line.
func commitMessageWantedTx(tx *sql.Tx, project, taskID int64) error {
	refuse := func(format string, args ...any) error {
		return CommitMessageRefusal{fmt.Sprintf(format, args...)}
	}
	var owner int64
	var state string
	err := tx.QueryRow(`SELECT p.project_id, t.state FROM tasks t JOIN plans p ON p.id = t.plan_id
		WHERE t.id = ?`, taskID).Scan(&owner, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse("no such task %d", taskID)
	}
	if err != nil {
		return fmt.Errorf("read task %d: %w", taskID, err)
	}
	if owner != project {
		return refuse("task %d belongs to project %d, not %d", taskID, owner, project)
	}
	if err := activeProjectTx(tx, owner); err != nil {
		return refuse("%s", err.Error())
	}
	if state != taskNeedsForeman {
		return refuse("task %d is %s, not parked at needs_foreman for a missing commit message", taskID, state)
	}
	var kind string
	kinds := "'" + strings.Join(parkingEventKinds, "', '") + "'"
	err = tx.QueryRow(`SELECT kind FROM events WHERE task_id = ? AND kind IN (`+kinds+`)
		ORDER BY id DESC LIMIT 1`, taskID).Scan(&kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read what parked task %d: %w", taskID, err)
	}
	if kind != evTaskNoCommitMessage {
		return refuse("task %d is %s for another cause, not for a missing commit message", taskID, state)
	}
	return nil
}
