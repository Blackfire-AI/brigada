package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// taskNoteTx reads the task's pending note (§6.2); ” when none.
func taskNoteTx(tx *sql.Tx, taskID int64) (string, error) {
	var note sql.NullString
	if err := tx.QueryRow(`SELECT note FROM tasks WHERE id = ?`, taskID).Scan(&note); err != nil {
		return "", fmt.Errorf("read the note of task %d: %w", taskID, err)
	}
	return note.String, nil
}

// setTaskNoteTx stores a task's pending note (§6.2), replacing the one
// before it; an empty note clears it and withdraws the notes already given
// to the task's earlier jobs, so they stay out of later prompts — a
// question and its answer are never withdrawn. A live queued work or fix
// job of the task is the next job to lease, so its stored prompt is
// rewritten to carry the given notes that still count and the pending note
// too (prompt.InsertTaskNotes; the job's prompt_meta does not hold the
// notes and stays). The set records one task_note_set event with the note
// verbatim and the caller.
func setTaskNoteTx(tx *sql.Tx, project, taskID int64, note, caller string, now time.Time) error {
	nowStr := fmtTime(now)
	if _, err := tx.Exec(`UPDATE tasks SET note = NULLIF(?, ''), updated_at = ? WHERE id = ?`, note, nowStr, taskID); err != nil {
		return fmt.Errorf("set the note of task %d: %w", taskID, err)
	}
	if note == "" {
		if _, err := tx.Exec(`UPDATE task_given_notes SET source = 'withdrawn' WHERE task_id = ? AND source = 'note'`, taskID); err != nil {
			return fmt.Errorf("withdraw the given notes of task %d: %w", taskID, err)
		}
	}
	j, err := liveJobTx(tx, fmt.Sprintf("task:%d", taskID))
	if err != nil {
		return err
	}
	if j != nil && j.Status == "queued" && (j.Kind == KindWork || j.Kind == KindFix) {
		given, err := givenNotesTx(tx, taskID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET prompt = ?, updated_at = ? WHERE id = ?`,
			prompt.InsertTaskNotes(j.Prompt, given, note), nowStr, j.ID); err != nil {
			return fmt.Errorf("carry the note of task %d into job %d: %w", taskID, j.ID, err)
		}
	}
	if _, err := appendEventTx(tx, evTaskNoteSet, project, taskID, 0, eventPayload{Note: note, Caller: caller}, now); err != nil {
		return err
	}
	return nil
}

// clearDeliveredNoteTx ends a note's wait (§6.2) when a work or fix job is
// leased, and records what the lease really delivered as given notes, so
// an automatic restart repeats them. The pending note is delivered only
// when the job's prompt holds it — a re-queued prompt that lost it, or a
// note set while the job ran, leaves it pending for the next job. An
// automatic restart's own reason rides the feedback and is recorded after
// the pending note; a foreman restart's note was recorded at its queue. An
// answer job delivers the worker's question and the foreman's answer
// together, one given entry. A review job delivers no note; its prompt
// carries the given notes alone (§7), never the still-pending one.
func clearDeliveredNoteTx(tx *sql.Tx, j *jobRow, firstLease bool, now time.Time) error {
	if j.TaskID == 0 || (j.Kind != KindWork && j.Kind != KindFix) {
		return nil
	}
	// A foreman restart records its own note at queue time, so a given row
	// for this job already exists; an automatic restart has none yet.
	hadGiven, err := givenRowForJobTx(tx, j.TaskID, j.ID)
	if err != nil {
		return err
	}
	note, err := taskNoteTx(tx, j.TaskID)
	if err != nil {
		return err
	}
	if note != "" && prompt.HasTaskNote(j.Prompt, note) {
		if err := recordGivenNoteTx(tx, j.TaskID, j.ID, note, "note", now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET note = NULL WHERE id = ?`, j.TaskID); err != nil {
			return fmt.Errorf("clear the note of task %d: %w", j.TaskID, err)
		}
	}
	if j.Restart && !hadGiven {
		if fb := prompt.WorkerFeedback(j.Prompt); fb != "" {
			if err := recordGivenNoteTx(tx, j.TaskID, j.ID, fb, "note", now); err != nil {
				return err
			}
		}
	}
	if firstLease {
		qid, err := answerQuestionIDTx(tx, j.ID)
		if err != nil {
			return err
		}
		if qid != 0 {
			if err := recordGivenNoteTx(tx, j.TaskID, j.ID, strconv.FormatInt(qid, 10), "question", now); err != nil {
				return err
			}
		}
	}
	return nil
}

// retryPromptWithNoteTx is the stored prompt a retry re-queues, carrying a
// pending note set while the job ran (§6.2): setTaskNoteTx writes such a
// note to tasks.note alone, so the re-queued prompt would lose it. A note
// the prompt already carries, or none pending, leaves the prompt as it is.
func retryPromptWithNoteTx(tx *sql.Tx, job *jobRow) (string, error) {
	note, err := taskNoteTx(tx, job.TaskID)
	if err != nil {
		return "", err
	}
	if note == "" || prompt.HasTaskNote(job.Prompt, note) {
		return job.Prompt, nil
	}
	return prompt.InsertTaskNote(job.Prompt, note), nil
}

// recordGivenNoteTx keeps one note a job was leased with (§6.2): the note
// verbatim for source 'note', or the questions row's id for source
// 'question', the question and answer being kept whole in questions.
func recordGivenNoteTx(tx *sql.Tx, taskID, jobID int64, text, source string, now time.Time) error {
	if _, err := tx.Exec(`INSERT INTO task_given_notes (task_id, job_id, text, source, created_at)
		VALUES (?, ?, ?, ?, ?)`, taskID, jobID, text, source, fmtTime(now)); err != nil {
		return fmt.Errorf("record a given note of task %d: %w", taskID, err)
	}
	return nil
}

// wipeGivenNotesTx starts a task's given-note list anew (§6.2): a foreman
// or user task_restart drops every entry, answers too.
func wipeGivenNotesTx(tx *sql.Tx, taskID int64) error {
	if _, err := tx.Exec(`DELETE FROM task_given_notes WHERE task_id = ?`, taskID); err != nil {
		return fmt.Errorf("clear the given notes of task %d: %w", taskID, err)
	}
	return nil
}

// givenRowForJobTx reports whether a job already has a given note recorded,
// the mark of a foreman restart's note kept at its queue.
func givenRowForJobTx(tx *sql.Tx, taskID, jobID int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_given_notes WHERE task_id = ? AND job_id = ?)`,
		taskID, jobID).Scan(&exists); err != nil {
		return false, fmt.Errorf("read the given notes of job %d: %w", jobID, err)
	}
	return exists, nil
}

// answerQuestionIDTx reads the questions row an answer job carries: the
// task_answered event names it, 0 when the job is no answer.
func answerQuestionIDTx(tx *sql.Tx, jobID int64) (int64, error) {
	var qid int64
	err := tx.QueryRow(`SELECT COALESCE(json_extract(payload, '$.question_id'), 0) FROM events
		WHERE kind = ? AND job_id = ? ORDER BY id DESC LIMIT 1`, evTaskAnswered, jobID).Scan(&qid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the answer of job %d: %w", jobID, err)
	}
	return qid, nil
}

// givenNotesTx reads the notes a task's jobs were leased with (§6.2),
// oldest first, that still count: a withdrawn note is left out, a question
// and its answer are read whole from questions and carried as one entry.
func givenNotesTx(tx *sql.Tx, taskID int64) ([]prompt.GivenNote, error) {
	rows, err := tx.Query(`SELECT text, source FROM task_given_notes
		WHERE task_id = ? AND source IN ('note', 'question') ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the given notes of task %d: %w", taskID, err)
	}
	type entry struct{ text, source string }
	var entries []entry
	for rows.Next() {
		var en entry
		if err := rows.Scan(&en.text, &en.source); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the given notes of task %d: %w", taskID, err)
		}
		entries = append(entries, en)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the given notes of task %d: %w", taskID, err)
	}
	var out []prompt.GivenNote
	for _, en := range entries {
		if en.source != "question" {
			out = append(out, prompt.GivenNote{Text: en.text})
			continue
		}
		qid, err := strconv.ParseInt(en.text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read the question of a given note of task %d: %w", taskID, err)
		}
		var q, a string
		err = tx.QueryRow(`SELECT question, COALESCE(answer, '') FROM questions WHERE id = ?`, qid).Scan(&q, &a)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the question and answer of task %d: %w", taskID, err)
		}
		out = append(out, prompt.GivenNote{QA: true, Question: q, Answer: a})
	}
	return out, nil
}
