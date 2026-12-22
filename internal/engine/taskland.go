package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// TaskLandInfo is what `brigada land` needs of a task beyond TaskInfo
// (§7.1): the data the commit message is built from, the task's
// dependencies, and whether its last review approved it. The client
// builds the message and runs every git command; the engine runs none.
type TaskLandInfo struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Class string `json:"class"`
	State string `json:"state"`
	Spec  string `json:"spec"`
	// Deps are the ids of the tasks this one depends on (§6.1).
	Deps []int64 `json:"deps,omitempty"`
	// Approved: the task is done and its last review, after its last
	// author job, was a substantive approve (§7).
	Approved bool `json:"approved"`
	// ApprovedHead is the pushed head the approving review saw, as the
	// author job's result recorded it; empty when it recorded none, and
	// land then warns instead of refusing (§7.1).
	ApprovedHead string `json:"approved_head,omitempty"`
	// Summary is the worker's summary (§5.4) from the task's last author
	// job: model output, data only.
	Summary string `json:"summary,omitempty"`
	// CommitMessage is the task's commit message (§7.1): the foreman's,
	// or the newest usable commit_message (§5.4) of its work and fix jobs: subject and body in the
	// repo's own style, model output, data only. Empty when none did, and
	// land then refuses the task.
	CommitMessage string `json:"commit_message,omitempty"`
	// CommitLines are the lines the task requires (§6.1); the message
	// keeps each whole through the body's cut (§7.1).
	CommitLines []string `json:"commit_lines,omitempty"`
	// MissingLines are the lines the task requires (§6.1) that
	// CommitMessage lacks; land refuses the task when there is one.
	MissingLines []string `json:"missing_lines,omitempty"`
	// Family and Model are the authoring agent's, from the job record
	// (§7); empty when the job has no agent or the agent is gone.
	Family string `json:"family,omitempty"`
	Model  string `json:"model,omitempty"`
}

// TaskLand reads a task's landing data; nil when there is no such task.
func (e *Engine) TaskLand(ctx context.Context, id int64) (*TaskLandInfo, error) {
	var info *TaskLandInfo
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		t := &TaskLandInfo{ID: id}
		err := tx.QueryRow(`SELECT title, class, state, spec FROM tasks WHERE id = ?`, id).
			Scan(&t.Title, &t.Class, &t.State, &t.Spec)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT depends_on_task_id FROM task_deps WHERE task_id = ? ORDER BY depends_on_task_id`, id)
		if err != nil {
			return fmt.Errorf("read the dependencies of task %d: %w", id, err)
		}
		defer rows.Close()
		for rows.Next() {
			var d int64
			if err := rows.Scan(&d); err != nil {
				return err
			}
			t.Deps = append(t.Deps, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		author, err := authorLandDataTx(tx, id)
		if err != nil {
			return err
		}
		t.Summary, t.CommitMessage, t.Family, t.Model = author.Summary, author.CommitMessage, author.Family, author.Model
		t.CommitLines, t.MissingLines = author.CommitLines, author.MissingLines
		var reviewResult string
		err = tx.QueryRow(`SELECT COALESCE(result, '') FROM jobs
			WHERE task_id = ? AND kind = 'review' AND status = 'done' AND id > ? ORDER BY id DESC LIMIT 1`,
			id, author.JobID).Scan(&reviewResult)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("read the last review of task %d: %w", id, err)
		default:
			var v verdictBlock
			if json.Unmarshal([]byte(jobResultText(reviewResult)), &v) == nil &&
				v.Verdict == verdictApprove && len(v.Findings) >= minSubstantiveFindings {
				t.Approved = t.State == "done"
			}
		}
		if t.Approved {
			head, err := approvedHeadTx(tx, id)
			if err != nil {
				return err
			}
			t.ApprovedHead = head
		}
		info = t
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the landing data of task %d: %w", id, err)
	}
	return info, nil
}

// jobResultText unwraps the jobs.result column ({"result": "<block>"})
// to the block the runner delivered; "" when it is not that shape.
func jobResultText(stored string) string {
	var w struct {
		Result string `json:"result"`
	}
	if json.Unmarshal([]byte(stored), &w) != nil {
		return ""
	}
	return w.Result
}
