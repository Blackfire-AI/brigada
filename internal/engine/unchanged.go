package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// emptyBranchLead is the fixed beginning of the extra try's feedback,
// which tells it from a failed check's (§14.2).
const emptyBranchLead = "The branch changes nothing against its base"

const emptyBranchFeedback = emptyBranchLead + ", so nothing of the work was published. The work has to stand in this job's" +
	" directory, which the base note in this prompt names. Work that stands in another directory is not published: bring" +
	" it over as a diff, and change and delete nothing in the other directory. If no change is needed, report needs_help and say why, not done."

const emptyBranchWaysOn = "Two ways on. If work is missing: task_restart with a note that says what is missing and, if known, the" +
	" directory in which the work stands; with no restart left, first raise caps.restart with plan_amend (retier), then" +
	" restart. If no change is right: re-point its dependents with plan_amend, then retire it with task_retire."

// emptyBranchTx answers a done run that left its branch changing nothing
// against the base: the first time in an attempt, one more fix round; the
// second time, or with no round left, the foreman. The budget is asked
// here because a round queued over a spent one restarts the task.
func (e *Engine) emptyBranchTx(tx *sql.Tx, job *jobRow, wr workerResultFields, now time.Time) error {
	again, err := emptyBeforeTx(tx, job)
	if err != nil {
		return err
	}
	why := "for the second time in this attempt"
	if !again {
		_, capped, err := e.roundCapReached(tx, SubmitParams{TaskID: job.TaskID, Round: roundFix})
		if err != nil {
			return err
		}
		if !capped {
			feedback := emptyBranchFeedback
			// The next fresh reviewer is shown the latest round's
			// feedback alone, so what this job was answering goes along.
			if before := prompt.WorkerFeedback(job.Prompt); before != "" {
				feedback += "\n\nThe feedback of the run before this one:\n" + before
			}
			return e.queueFixRoundTx(tx, job, roundFix, feedback, wr.Summary, nil, now)
		}
		why = "and no fix round is left"
	}
	if err := recordTaskOutcomeTx(tx, job, false, now); err != nil {
		return err
	}
	// The worker's words alone are bounded: the ways on must stand whole.
	reason := "the branch changes nothing against its base, " + why + "." +
		" The worker's last words: " + boundNote(wr.Summary) + "\n" + emptyBranchWaysOn
	return e.needsForemanTx(tx, job, evTaskFailed, eventPayload{Reason: reason}, now)
}

// emptyBeforeTx reports whether an earlier work or fix job of the task's
// latest attempt, the restart that began it included, ended done with an
// unchanged branch. A conflict round does not count.
func emptyBeforeTx(tx *sql.Tx, job *jobRow) (bool, error) {
	rows, err := tx.Query(`SELECT COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind IN (?, ?) AND id < ? AND COALESCE(conflict_ref, '') = ''
		AND id >= COALESCE((SELECT MAX(id) FROM jobs WHERE task_id = ? AND restart = 1), 0)`,
		job.TaskID, KindWork, KindFix, job.ID, job.TaskID)
	if err != nil {
		return false, fmt.Errorf("read the results of task %d: %w", job.TaskID, err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return false, fmt.Errorf("read a result of task %d: %w", job.TaskID, err)
		}
		var stored storedResult
		var block struct {
			Status    string `json:"status"`
			Unchanged bool   `json:"unchanged"`
		}
		if json.Unmarshal([]byte(result), &stored) == nil && json.Unmarshal([]byte(stored.Result), &block) == nil {
			found = found || (block.Status == workerDone && block.Unchanged)
		}
	}
	return found, rows.Err()
}
