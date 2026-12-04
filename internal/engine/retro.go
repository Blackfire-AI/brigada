package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The retro's selection (§14.1): which settled tasks are flagged, the
// offer a closing plan makes the foreman, its lapse, and the cursor that
// moves when a retro task binds the offer. The engine selects; the
// foreman decides whether a retro runs.

// retroOfferMax bounds one offer (§14.1): the oldest flagged tasks after
// the cursor, at most this many; the rest wait for the next offer.
const retroOfferMax = 12

// The flags a settled task's record can carry (§14.1), in the order an
// offer lists them.
const (
	flagFixRounds    = "fix_rounds"    // two or more fix rounds in one attempt
	flagOutOfRounds  = "out_of_rounds" // task_out_of_rounds
	flagTierBumped   = "tier_bumped"   // a tier step the work's own failure caused
	flagEffortBumped = "effort_bumped" // an effort step the work's own failure caused
	flagRestarted    = "restarted"     // a restart the foreman asked for
	flagNeedsHelp    = "needs_help"    // task_needs_help
	flagDiscoveries  = "discoveries"   // task_discoveries
	flagLandFailed   = "land_failed"   // a spent conflict round or a failed landing
)

var flagOrder = []string{
	flagFixRounds, flagOutOfRounds, flagTierBumped, flagEffortBumped,
	flagRestarted, flagNeedsHelp, flagDiscoveries, flagLandFailed,
}

// retroOfferTask is one offered task as retro_offers.tasks keeps it.
type retroOfferTask struct {
	TaskID int64    `json:"task_id"`
	Flags  []string `json:"flags"`
}

// settledTask is a settled implement task in the order tasks settled.
type settledTask struct {
	id        int64
	title     string
	skills    string
	settledAt string
}

// settledMomentSQL is a task's place in the order tasks settled (§14.1):
// the landing record's time for a landed task, settled_at for one
// cancelled or retired. The query it sits in joins tasks as t and its
// landing as l.
const settledMomentSQL = `COALESCE(l.created_at, CASE WHEN t.state IN ('cancelled', 'retired') THEN t.settled_at END)`

// settledAfterCursorTx lists the project's settled implement tasks after
// its retro cursor, oldest first, that can be flagged: no retro task, and
// one that ran at least one work or fix job (§14.1). A project with no
// cursor counts every settled task.
func settledAfterCursorTx(tx *sql.Tx, project int64) ([]settledTask, error) {
	var curTask int64
	var curAt string
	err := tx.QueryRow(`SELECT task_id, settled_at FROM retro_cursors WHERE project_id = ?`, project).Scan(&curTask, &curAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read the retro cursor of project %d: %w", project, err)
	}
	rows, err := tx.Query(`SELECT id, title, skills, s FROM (
			SELECT t.id, t.title, t.skills, `+settledMomentSQL+` AS s
			FROM tasks t
			JOIN plans p ON p.id = t.plan_id
			LEFT JOIN landings l ON l.task_id = t.id
			WHERE p.project_id = ? AND t.class = 'implement' AND t.retro = 0
				AND EXISTS (SELECT 1 FROM jobs j WHERE j.task_id = t.id
					AND j.kind IN ('work', 'fix') AND j.first_leased IS NOT NULL))
		WHERE s IS NOT NULL AND (s > ? OR (s = ? AND id > ?))
		ORDER BY s, id`, project, curAt, curAt, curTask)
	if err != nil {
		return nil, fmt.Errorf("list the settled tasks of project %d: %w", project, err)
	}
	defer rows.Close()
	var out []settledTask
	for rows.Next() {
		var t settledTask
		if err := rows.Scan(&t.id, &t.title, &t.skills, &t.settledAt); err != nil {
			return nil, fmt.Errorf("read a settled task of project %d: %w", project, err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// taskFlagsTx reads a task's flags from its events (§14.1), in flagOrder;
// none when the record holds only what is not the work's failure: a
// transient error, a quota limit, an infra, setup or publish failure and
// the retries they cause, an escalation step a failed run or a missing
// result caused, an automatic or the user's restart, and a landing the
// environment failed.
func taskFlagsTx(tx *sql.Tx, taskID int64) ([]string, error) {
	rows, err := tx.Query(`SELECT kind, payload FROM events WHERE task_id = ? AND kind IN (?, ?, ?, ?, ?, ?, ?, ?) ORDER BY id`,
		taskID, evTaskFixRound, evTaskRestarted, evTaskOutOfRounds, evTaskTierBumped,
		evTaskEffortBumped, evTaskNeedsHelp, evTaskDiscoveries, evTaskLandFailed)
	if err != nil {
		return nil, fmt.Errorf("read the events of task %d: %w", taskID, err)
	}
	defer rows.Close()
	has := map[string]bool{}
	fixRounds := 0 // in the current attempt: a restart begins a new one
	for rows.Next() {
		var kind, raw string
		if err := rows.Scan(&kind, &raw); err != nil {
			return nil, fmt.Errorf("read an event of task %d: %w", taskID, err)
		}
		var p eventPayload
		_ = json.Unmarshal([]byte(raw), &p)
		switch kind {
		case evTaskFixRound:
			fixRounds++
			if fixRounds >= 2 {
				has[flagFixRounds] = true
			}
		case evTaskRestarted:
			fixRounds = 0
			if p.Caller == RestartByForeman {
				has[flagRestarted] = true
			}
		case evTaskOutOfRounds:
			has[flagOutOfRounds] = true
		case evTaskTierBumped, evTaskEffortBumped:
			// Only spent rounds — a failed check's or a review's
			// changes — are the work's own failure (§8, §14.1).
			if strings.HasSuffix(p.Reason, " spent") {
				if kind == evTaskTierBumped {
					has[flagTierBumped] = true
				} else {
					has[flagEffortBumped] = true
				}
			}
		case evTaskNeedsHelp:
			has[flagNeedsHelp] = true
		case evTaskDiscoveries:
			has[flagDiscoveries] = true
		case evTaskLandFailed:
			if p.Cause == "" {
				has[flagLandFailed] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the events of task %d: %w", taskID, err)
	}
	var flags []string
	for _, f := range flagOrder {
		if has[f] {
			flags = append(flags, f)
		}
	}
	return flags, nil
}

// retroTaskOpenTx reports whether the project has a retro task that has
// not settled: neither landed, nor cancelled, nor retired.
func retroTaskOpenTx(tx *sql.Tx, project int64) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tasks t JOIN plans p ON p.id = t.plan_id
		WHERE p.project_id = ? AND t.retro = 1 AND t.state NOT IN (?, ?)
			AND NOT EXISTS (SELECT 1 FROM landings l WHERE l.task_id = t.id)`,
		project, taskCancelled, taskRetired).Scan(&n); err != nil {
		return false, fmt.Errorf("read the open retro tasks of project %d: %w", project, err)
	}
	return n > 0, nil
}

// lapseRetroOfferTx lapses the project's open offer, the one no retro
// task was bound to, at a plan's close (§14.1): retro_lapsed names its
// tasks, and the cursor stays where it was, so they are counted again.
func lapseRetroOfferTx(tx *sql.Tx, project, plan int64, now time.Time) error {
	var id int64
	var raw string
	err := tx.QueryRow(`SELECT id, tasks FROM retro_offers
		WHERE project_id = ? AND retro_task_id IS NULL AND lapsed_at IS NULL`, project).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the open retro offer of project %d: %w", project, err)
	}
	if _, err := tx.Exec(`UPDATE retro_offers SET lapsed_at = ? WHERE id = ?`, fmtTime(now), id); err != nil {
		return fmt.Errorf("lapse retro offer %d: %w", id, err)
	}
	var offered []retroOfferTask
	_ = json.Unmarshal([]byte(raw), &offered)
	ids := make([]int64, 0, len(offered))
	for _, t := range offered {
		ids = append(ids, t.TaskID)
	}
	_, err = appendEventTx(tx, evRetroLapsed, project, 0, 0, eventPayload{Plan: plan, Tasks: ids}, now)
	return err
}

// retroOfferTx is the offer a closing plan makes (§14.1). An open offer
// lapses first. With retro_min_tasks at 0 nothing is counted. With a
// retro task open, or a foreman that cannot be woken — limited (§4.4) or
// with the day's wake budget spent (§4.3) — no offer is made and the
// cursor stays, so the next close counts again. Otherwise, when the
// flagged tasks after the cursor reach retro_min_tasks, the oldest of
// them, at most retroOfferMax, become the offer and retro_offered lands
// in the inbox; the caller's wake carries it. The cursor never moves
// here: a retro task bound to the offer moves it (bindRetroOfferTx).
func (e *Engine) retroOfferTx(tx *sql.Tx, project, plan int64, now time.Time) error {
	if err := lapseRetroOfferTx(tx, project, plan, now); err != nil {
		return err
	}
	need, err := retroMinTasksTx(tx, project)
	if err != nil || need == 0 {
		return err
	}
	if open, err := retroTaskOpenTx(tx, project); err != nil || open {
		return err
	}
	if wakeable, err := e.foremanWakeableTx(tx, project, now); err != nil || !wakeable {
		return err
	}
	settled, err := settledAfterCursorTx(tx, project)
	if err != nil {
		return err
	}
	var offer []retroOfferTask
	var lines []string
	flagged := 0
	for _, t := range settled {
		flags, err := taskFlagsTx(tx, t.id)
		if err != nil {
			return err
		}
		if len(flags) == 0 {
			continue
		}
		flagged++
		if len(offer) == retroOfferMax {
			continue
		}
		offer = append(offer, retroOfferTask{TaskID: t.id, Flags: flags})
		skills := strings.Join(taskSkillNames(t.skills), ", ")
		if skills == "" {
			skills = "none"
		}
		lines = append(lines, fmt.Sprintf("task %d %q; skills: %s; flags: %s",
			t.id, oneLine(t.title, 80), skills, strings.Join(flags, ", ")))
	}
	if flagged < need {
		return nil
	}
	raw, err := json.Marshal(offer)
	if err != nil {
		return fmt.Errorf("encode the retro offer of project %d: %w", project, err)
	}
	if _, err := tx.Exec(`INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (?, ?, ?)`,
		project, string(raw), fmtTime(now)); err != nil {
		return fmt.Errorf("record the retro offer of project %d: %w", project, err)
	}
	ids := make([]int64, 0, len(offer))
	for _, t := range offer {
		ids = append(ids, t.TaskID)
	}
	return inboxEventTx(tx, evRetroOffered, project, 0, 0, eventPayload{
		Plan: plan, Tasks: ids, Count: int64(flagged), Reason: strings.Join(lines, "\n"),
	}, now)
}

// foremanWakeableTx reports whether a judgment event would reach the
// foreman (§4.3, §4.4): it is not limited and the day's wake budget has
// room.
func (e *Engine) foremanWakeableTx(tx *sql.Tx, project int64, now time.Time) (bool, error) {
	limited, _, err := foremanLimitedTx(tx, project, now)
	if err != nil || limited {
		return false, err
	}
	dayStart, _ := wakeDayBounds(now)
	var wakes int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM jobs WHERE project_id = ? AND kind = ? AND created_at >= ?`,
		project, KindForeman, fmtTime(dayStart)).Scan(&wakes); err != nil {
		return false, fmt.Errorf("count the day's foreman turns of project %d: %w", project, err)
	}
	budget, _, err := e.foremanWakeBudgetTx(tx, project)
	if err != nil {
		return false, err
	}
	return wakes < budget, nil
}

// bindRetroOfferTx binds a retro task to the project's open offer and
// moves the cursor to the offer's last task (§14.1), whatever becomes of
// the retro: those tasks are never offered again. It refuses when no
// offer is open; an offer that already has a task is not open.
func bindRetroOfferTx(tx *sql.Tx, project, retroTask int64, now time.Time) error {
	var id int64
	var raw string
	err := tx.QueryRow(`SELECT id, tasks FROM retro_offers
		WHERE project_id = ? AND retro_task_id IS NULL AND lapsed_at IS NULL`, project).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("project %d has no open retro offer", project)
	}
	if err != nil {
		return fmt.Errorf("read the open retro offer of project %d: %w", project, err)
	}
	var offered []retroOfferTask
	if err := json.Unmarshal([]byte(raw), &offered); err != nil || len(offered) == 0 {
		return fmt.Errorf("retro offer %d names no tasks", id)
	}
	if _, err := tx.Exec(`UPDATE retro_offers SET retro_task_id = ? WHERE id = ?`, retroTask, id); err != nil {
		return fmt.Errorf("bind task %d to retro offer %d: %w", retroTask, id, err)
	}
	last := offered[len(offered)-1].TaskID
	var at sql.NullString
	if err := tx.QueryRow(`SELECT `+settledMomentSQL+` FROM tasks t
		LEFT JOIN landings l ON l.task_id = t.id WHERE t.id = ?`, last).Scan(&at); err != nil {
		return fmt.Errorf("read when task %d settled: %w", last, err)
	}
	if !at.Valid {
		return fmt.Errorf("retro offer %d's last task %d has not settled", id, last)
	}
	if _, err := tx.Exec(`INSERT INTO retro_cursors (project_id, task_id, settled_at, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET task_id = excluded.task_id, settled_at = excluded.settled_at, updated_at = excluded.updated_at`,
		project, last, at.String, fmtTime(now)); err != nil {
		return fmt.Errorf("move the retro cursor of project %d: %w", project, err)
	}
	return nil
}
