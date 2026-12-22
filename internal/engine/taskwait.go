package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
)

// A park's link (§6.1 "Waiting for another task"): a task parked at
// needs_foreman may name one task it waits for, set by the worker's
// waits_on (§5.4) or the foreman's task_wait (§12.2). It lives in
// tasks.waits_on and ends when the task leaves needs_foreman: the store's
// tasks_waits_on_ends trigger clears it on every path out.

// WaitingText words a park's link as status and history show it (§6.1).
func WaitingText(task int64) string { return history.WaitingText(task) }

// waitRefusalTx reports why the task in project may not wait for
// waitsOn (§5.4, §6.1), or "" when the link stands: the awaited task must
// exist in the same project, must not have ended — landed, cancelled,
// failed or retired — and must not be the task itself.
func waitRefusalTx(tx *sql.Tx, project, taskID, waitsOn int64) (string, error) {
	if waitsOn == taskID {
		return fmt.Sprintf("task %d cannot wait for itself", taskID), nil
	}
	var owner int64
	var state string
	var landed bool
	err := tx.QueryRow(`SELECT p.project_id, t.state, EXISTS (SELECT 1 FROM landings l WHERE l.task_id = t.id)
		FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, waitsOn).Scan(&owner, &state, &landed)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprintf("no such task %d", waitsOn), nil
	}
	if err != nil {
		return "", fmt.Errorf("read task %d: %w", waitsOn, err)
	}
	if owner != project {
		return fmt.Sprintf("task %d belongs to project %d, not %d", waitsOn, owner, project), nil
	}
	if landed {
		return fmt.Sprintf("task %d has ended: it landed", waitsOn), nil
	}
	switch state {
	case taskCancelled, taskFailed, taskRetired:
		return fmt.Sprintf("task %d has ended: it is %s", waitsOn, state), nil
	}
	return waitCycleTx(tx, taskID, waitsOn)
}

// waitCycleTx reports why a link from taskID to waitsOn would make a cycle
// (§6.1), or "" when it would not: following the awaited task's own
// standing links leads back to the parked task, or the awaited task
// depends on the parked one, directly or through other tasks, so it could
// never land while the parked task waits.
func waitCycleTx(tx *sql.Tx, taskID, waitsOn int64) (string, error) {
	seen := map[int64]bool{waitsOn: true}
	for next := waitsOn; ; {
		var link sql.NullInt64
		err := tx.QueryRow(`SELECT waits_on FROM tasks WHERE id = ?`, next).Scan(&link)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !link.Valid) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read the link of task %d: %w", next, err)
		}
		if link.Int64 == taskID {
			return fmt.Sprintf("task %d already waits, through its own link, for task %d: the link would make a cycle", waitsOn, taskID), nil
		}
		if seen[link.Int64] {
			break
		}
		seen[link.Int64] = true
		next = link.Int64
	}
	var depends bool
	err := tx.QueryRow(`WITH RECURSIVE up(id) AS (
			SELECT depends_on_task_id FROM task_deps WHERE task_id = ?
			UNION SELECT d.depends_on_task_id FROM task_deps d JOIN up ON d.task_id = up.id)
		SELECT EXISTS (SELECT 1 FROM up WHERE id = ?)`, waitsOn, taskID).Scan(&depends)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of task %d: %w", waitsOn, err)
	}
	if depends {
		return fmt.Sprintf("task %d depends on task %d, so it could never land while task %d waits for it", waitsOn, taskID, taskID), nil
	}
	return "", nil
}

// waitsOnLinkTx reads a needs_help result's waits_on (§5.4) as the park's
// link: the awaited task when the link stands, or why it was refused. An
// absent, null or 0 field asks for no link.
func waitsOnLinkTx(tx *sql.Tx, project, taskID int64, raw json.RawMessage) (int64, string, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0, "", nil
	}
	var waitsOn int64
	if err := json.Unmarshal(raw, &waitsOn); err != nil {
		return 0, boundNote("waits_on " + text + " is not a task id"), nil
	}
	if waitsOn == 0 {
		return 0, "", nil
	}
	refused, err := waitRefusalTx(tx, project, taskID, waitsOn)
	if err != nil || refused != "" {
		return 0, refused, err
	}
	return waitsOn, "", nil
}

// TaskWaitRefusal is a task_wait SetTaskWait refuses; nothing changed.
type TaskWaitRefusal struct{ Reason string }

func (r TaskWaitRefusal) Error() string { return r.Reason }

// SetTaskWait sets the link of a task parked at needs_foreman to the task
// it waits for, or clears it when waitsOn is 0 (§6.1, §12.2), and records
// one task_wait event. A task of another project, one not parked at
// needs_foreman, and a link §6.1 refuses are refused with a
// TaskWaitRefusal.
func (e *Engine) SetTaskWait(ctx context.Context, project, taskID, waitsOn int64) error {
	var refusal error
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		refusal = nil
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		refuse := func(format string, args ...any) error {
			refusal = TaskWaitRefusal{fmt.Sprintf(format, args...)}
			return nil // the sweep's own changes still commit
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
			return refuse("task %d is %s, not parked at needs_foreman", taskID, state)
		}
		if waitsOn < 0 {
			return refuse("no such task %d", waitsOn)
		}
		if waitsOn != 0 {
			reason, err := waitRefusalTx(tx, project, taskID, waitsOn)
			if err != nil {
				return err
			}
			if reason != "" {
				return refuse("%s", reason)
			}
		}
		var link any
		if waitsOn != 0 {
			link = waitsOn
		}
		if _, err := tx.Exec(`UPDATE tasks SET waits_on = ?, updated_at = ? WHERE id = ?`,
			link, fmtTime(now), taskID); err != nil {
			return fmt.Errorf("link task %d to task %d: %w", taskID, waitsOn, err)
		}
		if _, err := appendEventTx(tx, evTaskWait, project, taskID, 0,
			eventPayload{Status: taskNeedsForeman, WaitsOn: waitsOn}, now); err != nil {
			return err
		}
		// A link on a task that has already ended gets its wait_over at
		// once (§6.1); the check above refuses one, so this is the guard
		// for a race the store's serial writes already rule out.
		return e.waitOverTx(tx, waitsOn, now)
	})
	if err == nil {
		err = refusal
	}
	return err
}

// waitsOnNote words a parking needs_help's link for the foreman's wake
// (§4.2): the task it waits for, or why the worker's waits_on was
// refused; "" when the park carries neither.
func waitsOnNote(p eventPayload) string {
	switch {
	case p.WaitsOn != 0:
		return " (" + WaitingText(p.WaitsOn) + ")"
	case p.WaitsOnRefused != "":
		return " (waits_on refused: " + p.WaitsOnRefused + ")"
	}
	return ""
}

// waitOverTx appends the wait_over events owed (§6.1, §4.2): for every
// task parked at needs_foreman whose standing link names a task that got
// a landing record or ended cancelled, failed or retired, and that has no
// wait_over since its link was set — by the parking task_needs_help or
// the latest task_wait — one wait_over event with its own inbox row,
// naming both tasks and how the awaited one ended. Each link is its own
// cause; the wake that follows batches them as it batches any events.
// awaited narrows the scan to the links naming that task; 0 scans every
// link, as the sweep does.
func (e *Engine) waitOverTx(tx *sql.Tx, awaited int64, now time.Time) error {
	query := `SELECT t.id, a.id, p.project_id, a.state, EXISTS (SELECT 1 FROM landings l WHERE l.task_id = a.id)
		FROM tasks t
		JOIN plans p ON p.id = t.plan_id
		JOIN tasks a ON a.id = t.waits_on
		WHERE t.state = ? AND t.waits_on IS NOT NULL
			AND (a.state IN (?, ?, ?) OR EXISTS (SELECT 1 FROM landings l WHERE l.task_id = a.id))
			AND NOT EXISTS (SELECT 1 FROM events w WHERE w.task_id = t.id AND w.kind = ?
				AND w.id > COALESCE((SELECT MAX(s.id) FROM events s WHERE s.task_id = t.id AND s.kind IN (?, ?)), 0))`
	args := []any{taskNeedsForeman, taskCancelled, taskFailed, taskRetired, evWaitOver, evTaskNeedsHelp, evTaskWait}
	if awaited != 0 {
		query += " AND t.waits_on = ?"
		args = append(args, awaited)
	}
	query += " ORDER BY t.id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return fmt.Errorf("list the links that ended: %w", err)
	}
	type over struct {
		task, awaited, project int64
		ended                  string
	}
	var found []over
	for rows.Next() {
		var o over
		var landed bool
		if err := rows.Scan(&o.task, &o.awaited, &o.project, &o.ended, &landed); err != nil {
			rows.Close()
			return fmt.Errorf("list the links that ended: %w", err)
		}
		if landed {
			o.ended = waitEndedLanded
		}
		found = append(found, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("list the links that ended: %w", err)
	}
	rows.Close()
	woken := map[int64]bool{}
	for _, o := range found {
		if err := inboxEventTx(tx, evWaitOver, o.project, o.task, 0,
			eventPayload{Status: taskNeedsForeman, WaitsOn: o.awaited, Ended: o.ended}, now); err != nil {
			return err
		}
		woken[o.project] = true
	}
	for _, project := range sortedProjects(woken) {
		if err := e.wakeForemanTx(tx, project, now); err != nil {
			return err
		}
	}
	return nil
}

// waitEndedLanded is a wait_over's Ended for an awaited task that got a
// landing record; the other endings are the task's own state.
const waitEndedLanded = "landed"

// sortedProjects is the set's projects in id order, so the wakes run in
// a fixed order.
func sortedProjects(set map[int64]bool) []int64 {
	out := make([]int64, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// waitingTx reports the task a parked task waits for while its link
// stands and the awaited task has not ended (§10): then the task is a
// foreman hold, whatever the turn or limit state. 0 when the task has no
// link or the awaited task got a landing record or ended.
func waitingTx(tx *sql.Tx, task int64) (int64, error) {
	var awaited int64
	err := tx.QueryRow(`SELECT a.id FROM tasks t JOIN tasks a ON a.id = t.waits_on
		WHERE t.id = ? AND t.state = ? AND a.state NOT IN (?, ?, ?)
			AND NOT EXISTS (SELECT 1 FROM landings l WHERE l.task_id = a.id)`,
		task, taskNeedsForeman, taskCancelled, taskFailed, taskRetired).Scan(&awaited)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the link of task %d: %w", task, err)
	}
	return awaited, nil
}

// waitOverReason words a wait_over from its payload alone (§6.1), for the
// lines that already name the parked task: the wake's and the needs-you
// queue's.
func waitOverReason(p eventPayload) string {
	return fmt.Sprintf("task %d, which it waited for, %s", p.WaitsOn, history.EndedWords(p.Ended))
}

// statusWaitOverTx is the wait_over of a parked task's standing link
// (§6.1): the newest one after the event that set the link — the parking
// task_needs_help or the latest task_wait — or nil when there is none.
func statusWaitOverTx(tx *sql.Tx, task int64) (*StatusWaitOver, error) {
	var w StatusWaitOver
	err := tx.QueryRow(`SELECT id, COALESCE(json_extract(payload, '$.ended'), '') FROM events
		WHERE task_id = ? AND kind = ?
			AND id > COALESCE((SELECT MAX(s.id) FROM events s WHERE s.task_id = ? AND s.kind IN (?, ?)), 0)
		ORDER BY id DESC LIMIT 1`, task, evWaitOver, task, evTaskNeedsHelp, evTaskWait).Scan(&w.Event, &w.Ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the wait_over of task %d: %w", task, err)
	}
	return &w, nil
}
