package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
)

// changedNeverLandsKeep is how long the needs-you line of a task that
// never lands but changed files stays after the task ended done (§6.2,
// §10). It is a constant of the rule, not a setting.
const changedNeverLandsKeep = 7 * 24 * time.Hour

// ChangedNeverLandsText is the one line a task_changed_never_lands event
// reads as (§6.2, §10): the task, its stored class, how many paths its
// done result changed and the branch they sit on. The needs-you queue,
// the foreman's wake line and the history all word it here.
func ChangedNeverLandsText(task int64, class string, paths int64, branch string) string {
	return fmt.Sprintf("task %d (class %s) changed %s on branch %s; %s never lands",
		task, class, history.PathCount(paths), branch, class)
}

// warnChangedNeverLandsTx records that a task of a class that never
// lands ends done with changed files (§6.2): one task_changed_never_lands
// event naming the task, its class, its branch and the number of paths,
// in the foreman's inbox. paths is this completion's own changed_paths
// and nothing else: the tasks.changed_paths column keeps an earlier
// attempt's set when a later result carries none, and the head against
// the base always differs by the runner's stamp commit. The caller
// finishes the task and then evaluates the wake.
func warnChangedNeverLandsTx(tx *sql.Tx, job *jobRow, class string, paths []string, now time.Time) error {
	var branch string
	if err := tx.QueryRow("SELECT COALESCE(branch, '') FROM tasks WHERE id = ?", job.TaskID).Scan(&branch); err != nil {
		return fmt.Errorf("read the branch of task %d: %w", job.TaskID, err)
	}
	if branch == "" {
		branch = job.Branch
	}
	return inboxEventTx(tx, evTaskChangedNeverLands, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Class: class, Branch: branch, Count: int64(len(paths))}, now)
}

// changedNeverLands is one standing warning of a done task that never
// lands but changed files.
type changedNeverLands struct {
	task, plan int64
	title      string
	class      string
	branch     string
	paths      int64
}

func (w changedNeverLands) text() string {
	return ChangedNeverLandsText(w.task, w.class, w.paths, w.branch)
}

// changedNeverLandsTx lists the standing warnings (§6.2, §10), computed
// from the log at read time with no stored state of their own: the tasks
// now done whose latest task_done is the done that warned — the
// task_changed_never_lands event and that task_done share the job — and
// which ended done less than changedNeverLandsKeep ago; a zero now turns
// that cut off, for the plan's done report, which names the task however
// long ago it ended done. A task that ran
// again and ended done with no warning, a retired or cancelled task and a
// task parked or running again are therefore not listed. project scopes
// the list to one project and task to one task; 0 names all.
func changedNeverLandsTx(tx *sql.Tx, project, task int64, now time.Time) ([]changedNeverLands, error) {
	query := `SELECT t.id, t.plan_id, COALESCE(t.title, ''), w.payload, d.created_at
		FROM events w
		JOIN tasks t ON t.id = w.task_id
		JOIN plans p ON p.id = t.plan_id
		JOIN events d ON d.id = (
			SELECT MAX(d2.id) FROM events d2 WHERE d2.task_id = t.id AND d2.kind = ?)
		WHERE w.kind = ? AND t.state = ? AND d.job_id = w.job_id
			AND p.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)`
	args := []any{evTaskDone, evTaskChangedNeverLands, taskDone}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	if task != 0 {
		query += " AND t.id = ?"
		args = append(args, task)
	}
	rows, err := tx.Query(query+" ORDER BY t.id, w.id", args...)
	if err != nil {
		return nil, fmt.Errorf("list the tasks that changed files but never land: %w", err)
	}
	defer rows.Close()
	var out []changedNeverLands
	for rows.Next() {
		var w changedNeverLands
		var payload, doneAt string
		if err := rows.Scan(&w.task, &w.plan, &w.title, &payload, &doneAt); err != nil {
			return nil, fmt.Errorf("list the tasks that changed files but never land: %w", err)
		}
		done, err := parseTime(doneAt)
		if err != nil {
			return nil, fmt.Errorf("read the done time of task %d: %w", w.task, err)
		}
		if !now.IsZero() && !now.Before(done.Add(changedNeverLandsKeep)) {
			continue
		}
		var p eventPayload
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			return nil, fmt.Errorf("read the %s event of task %d: %w", evTaskChangedNeverLands, w.task, err)
		}
		w.class, w.branch, w.paths = p.Class, p.Branch, p.Count
		if n := len(out); n > 0 && out[n-1].task == w.task {
			continue
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the tasks that changed files but never land: %w", err)
	}
	return out, nil
}

// statusChangedNeverLandsTx lists the needs-you entries of the standing
// warnings (§10): one line per done task, which stays after its plan
// closed.
func statusChangedNeverLandsTx(tx *sql.Tx, project int64, now time.Time) ([]NeedsYouItem, error) {
	warned, err := changedNeverLandsTx(tx, project, 0, now)
	if err != nil {
		return nil, err
	}
	items := make([]NeedsYouItem, 0, len(warned))
	for _, w := range warned {
		items = append(items, NeedsYouItem{
			Kind:   "task",
			ID:     w.task,
			State:  taskDone,
			Title:  w.title,
			PlanID: w.plan,
			Reason: oneLine(w.text(), needsYouReasonLimit),
		})
	}
	return items, nil
}
