package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// The push phase (07-review.md, "Phase 2: the push"): its completion moves
// the recorded candidate to the recorded default branch, or settles the
// release with the push's own outcome. PushStarted and PushClear make an
// interrupted push visible instead of letting a retry call the branch
// unchanged.

// releasePushCompletedTx applies a push completion. A missing default
// branch is the one clear answer that preserves an earlier unclear flag:
// this attempt pushed nothing, while an earlier one may have reached the
// branch before it was renamed.
func (e *Engine) releasePushCompletedTx(tx *sql.Tx, job *jobRow, r *releaseRow, phase releasePhase, c Completion, now time.Time) error {
	if c.Error != "" {
		if err := recordPushAnswerTx(tx, r.id, c, false); err != nil {
			return err
		}
		return e.releasePhaseErrorTx(tx, job, r, phase, c.Error, now)
	}
	var rec ReleasePushRecord
	if err := json.Unmarshal([]byte(c.Result), &rec); err != nil {
		if err := recordPushAnswerTx(tx, r.id, c, false); err != nil {
			return err
		}
		return e.releasePhaseErrorTx(tx, job, r, phase, "unreadable release push record", now)
	}
	bad := func(format string, args ...any) error {
		return e.releasePhaseErrorTx(tx, job, r, phase, "the release push record "+fmt.Sprintf(format, args...), now)
	}
	if err := recordPushAnswerTx(tx, r.id, c, rec.MissingDefaultBranch); err != nil {
		return err
	}
	if rec.Commit != r.candidate || rec.DefaultBranch != r.defaultBranch || rec.OldDefaultHead != r.oldHead {
		return bad("does not name the release's candidate, default branch and old head")
	}
	settle := releaseSettlement{outcome: rec.Outcome, reason: rec.Reason, job: job.ID}
	switch rec.Outcome {
	case ReleasePushed:
		if !c.PushClear {
			return bad("of a push has no clear answer")
		}
		return e.releasePushSucceededTx(tx, job, r, now)
	case ReleaseDefaultMoved:
		if !c.PushClear {
			return bad("of a moved default branch has no clear answer")
		}
		if settle.reason == "" {
			settle.reason = fmt.Sprintf("the default branch %s moved without the candidate %s; the outside commit stays its head and nothing was merged again", r.defaultBranch, r.candidate)
		}
	case ReleasePushRefused:
		if rec.MissingDefaultBranch {
			var present string
			if err := tx.QueryRow("SELECT default_branch FROM projects WHERE id = ?", r.project).Scan(&present); err != nil {
				return fmt.Errorf("read the default branch of project %d: %w", r.project, err)
			}
			settle.reason = missingReleaseDefaultPushText(r, present)
		} else {
			if !c.PushClear {
				return bad("of a refused push has no clear answer")
			}
			if settle.reason == "" {
				settle.reason = "the push was refused"
			}
		}
	case ReleaseError:
		if settle.reason == "" {
			return bad("of an error has no reason")
		}
	default:
		return bad("has the unknown outcome %q", oneLine(rec.Outcome, 80))
	}
	return e.settleReleaseTx(tx, r.id, settle, now)
}

// markReleasePushLeaseEndedTx remembers that a leased push ended without a
// completion, whether it expires, is released or is cancelled. The job may
// have pushed by then; its requeue or the sweep's settlement keeps the flag.
func markReleasePushLeaseEndedTx(tx *sql.Tx, job int64) error {
	if _, err := tx.Exec("UPDATE releases SET push_unclear = 1 WHERE state = ? AND push_job = ?", releaseStatePushing, job); err != nil {
		return fmt.Errorf("remember the leased push of job %d: %w", job, err)
	}
	return nil
}

// recordPushAnswerTx remembers what an attempt established. Only a clear
// answer clears the flag; a started push without one sets it. An error
// before the push changes neither.
func recordPushAnswerTx(tx *sql.Tx, release int64, c Completion, missingDefault bool) error {
	if missingDefault {
		return nil
	}
	if !c.PushClear && !c.PushStarted {
		return nil
	}
	if _, err := tx.Exec("UPDATE releases SET push_unclear = ? WHERE id = ?", !c.PushClear, release); err != nil {
		return fmt.Errorf("record the push answer of release %d: %w", release, err)
	}
	return nil
}

// releasePushSucceededTx records the move and its event together. With no
// after_release command the release is released; with one it goes on to
// its last phase.
func (e *Engine) releasePushSucceededTx(tx *sql.Tx, job *jobRow, r *releaseRow, now time.Time) error {
	if _, err := appendEventTx(tx, evReleaseMerged, r.project, 0, job.ID, eventPayload{
		Release: r.id, SHA: r.resolved, Commit: r.candidate, DefaultBranch: r.defaultBranch, OldDefaultHead: r.oldHead,
	}, now); err != nil {
		return err
	}
	s, err := projectApprovalTx(tx, r.project)
	if err != nil {
		return err
	}
	if s.AfterRelease != "" {
		return e.startAfterReleaseTx(tx, r, now)
	}
	return e.settleReleaseTx(tx, r.id, releaseSettlement{outcome: ReleaseReleased, job: job.ID, reason: releasedText(r)}, now)
}

// missingReleaseDefaultPushText words the terminal answer that the branch
// recorded at the request is gone. After an earlier push without an answer
// it speaks for this attempt alone. The project may record another branch
// already, so the init hint belongs only to the case where it does not.
func missingReleaseDefaultPushText(r *releaseRow, present string) string {
	pushed := "nothing was pushed"
	if r.pushUnclear {
		pushed = fmt.Sprintf("this attempt pushed nothing, but an earlier push may have reached %s with the candidate %s", r.defaultBranch, r.candidate)
	}
	text := fmt.Sprintf("the default branch %s is not on the remote; %s; a new request uses the project's present branches", r.defaultBranch, pushed)
	if present == r.defaultBranch {
		text += "; the project still records " + r.defaultBranch + " as its default branch: run `brigada init` in the repository first, which corrects it"
	}
	return text
}

// pushUnclearText is appended to every error settling while a push's
// answer is unknown, the project's removal and the sweep's own included,
// and to a rejection.
func pushUnclearText(r *releaseRow) string {
	return fmt.Sprintf("the default branch %s may already hold the candidate %s; check that branch before a new request", r.defaultBranch, r.candidate)
}
