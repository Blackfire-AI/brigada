package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// The retro's selection (§14.1): which settled tasks are flagged, the
// offer a closing plan makes the foreman, its lapse, and the cursor that
// moves when a retro task binds the offer. The engine selects; the
// foreman decides whether a retro runs.

// The engine's own retirements of a retro (§14.1, §14.2, §6.2): the
// caller recorded on task_retired, and its reasons.
const (
	RetireByEngine    = "engine"
	RetroNoChange     = "retro_no_change"     // the retro ended done with no diff
	RetroEvidenceLost = "retro_evidence_lost" // restored from a plan file alone, not yet approved
)

// retroOfferMax bounds one offer (§14.1): the newest flagged tasks after
// the cursor, at most this many; answering the offer passes the older
// ones over.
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
	flagLandFailed   = "land_failed"   // a spent conflict round or a failed landing
	flagMarked       = "marked"        // a mark the foreman set (retro_marked)
)

var flagOrder = []string{
	flagFixRounds, flagOutOfRounds, flagTierBumped, flagEffortBumped,
	flagRestarted, flagNeedsHelp, flagLandFailed, flagMarked,
}

// retroOfferOpenSQL is the condition of an open offer (§14.1, §11): one
// neither bound to a retro task, nor lapsed, nor declined.
const retroOfferOpenSQL = `retro_task_id IS NULL AND lapsed_at IS NULL AND declined_at IS NULL`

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
	// The class compare below is kept on purpose: the class table
	// (class.go) has no retro column; only implement tasks are flagged.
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
// the retries they cause, a check that could not run (§5.5), an escalation step a failed run or a missing
// result caused, an automatic or the user's restart, and a landing the
// environment failed. Discoveries flag nothing: tasks that went well
// report them too. A mark the foreman set (retro_marked) flags the task
// marked, whatever its run did.
func taskFlagsTx(tx *sql.Tx, taskID int64) ([]string, error) {
	rows, err := tx.Query(`SELECT kind, payload FROM events WHERE task_id = ? AND kind IN (?, ?, ?, ?, ?, ?, ?, ?) ORDER BY id`,
		taskID, evTaskFixRound, evTaskRestarted, evTaskOutOfRounds, evTaskTierBumped,
		evTaskEffortBumped, evTaskNeedsHelp, evTaskLandFailed, evRetroMarked)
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
		case evTaskLandFailed:
			if p.Cause == "" {
				has[flagLandFailed] = true
			}
		case evRetroMarked:
			has[flagMarked] = true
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
		WHERE project_id = ? AND `+retroOfferOpenSQL, project).Scan(&id, &raw)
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
// retro task open, or a foreman that cannot be woken — limited or held by
// a prompt too big (§4.4), or with the day's wake budget spent (§4.3) —
// no offer is made and the cursor stays, so the next close counts again. Otherwise, when the
// flagged tasks after the cursor reach retro_min_tasks, the newest of
// them, at most retroOfferMax, become the offer, in the order they
// settled, and retro_offered lands in the inbox, counting them all; the
// caller's wake carries it. While the project's newest offer is lapsed —
// the one this close lapsed included — an offer is made only once
// retro_min_tasks flagged tasks have settled after that offer's last
// task, so the foreman is woken once per batch of new evidence, never
// once per plan for the same tasks; the offer then holds the newest
// flagged tasks after the cursor as any does. The cursor never moves
// here: a retro task bound to the offer, or a decline, moves it
// (bindRetroOfferTx, DeclineRetroOffer).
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
	var offerTasks []settledTask // the offered tasks' rows, index for index
	for _, t := range settled {
		flags, err := taskFlagsTx(tx, t.id)
		if err != nil {
			return err
		}
		if len(flags) == 0 {
			continue
		}
		offer = append(offer, retroOfferTask{TaskID: t.id, Flags: flags})
		offerTasks = append(offerTasks, t)
	}
	flagged := len(offer)
	if flagged < need {
		return nil
	}
	after, gated, err := lapsedOfferEndTx(tx, project)
	if err != nil {
		return err
	}
	if gated {
		fresh := 0
		for _, t := range offerTasks {
			if t.settledAt > after.settledAt || (t.settledAt == after.settledAt && t.id > after.id) {
				fresh++
			}
		}
		if fresh < need {
			return nil
		}
	}
	older := max(flagged-retroOfferMax, 0)
	offer, offerTasks = offer[older:], offerTasks[older:]
	lines := make([]string, 0, len(offer))
	for i, t := range offerTasks {
		skills := strings.Join(taskSkillNames(t.skills), ", ")
		if skills == "" {
			skills = "none"
		}
		lines = append(lines, fmt.Sprintf("task %d %q; skills: %s; flags: %s",
			t.id, oneLine(t.title, 80), skills, strings.Join(offer[i].Flags, ", ")))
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

// lapsedOfferEndTx reads where the project's newest offer ends in the
// order tasks settled when that offer lapsed (§14.1): its last task and
// the moment it settled. gated is false when the newest offer did not
// lapse — it is open, bound or declined — or the project has none.
func lapsedOfferEndTx(tx *sql.Tx, project int64) (end settledTask, gated bool, err error) {
	var raw string
	var lapsed sql.NullString
	err = tx.QueryRow(`SELECT tasks, lapsed_at FROM retro_offers WHERE project_id = ? ORDER BY id DESC LIMIT 1`, project).Scan(&raw, &lapsed)
	if errors.Is(err, sql.ErrNoRows) {
		return settledTask{}, false, nil
	}
	if err != nil {
		return settledTask{}, false, fmt.Errorf("read the newest retro offer of project %d: %w", project, err)
	}
	if !lapsed.Valid {
		return settledTask{}, false, nil
	}
	var offered []retroOfferTask
	if err := json.Unmarshal([]byte(raw), &offered); err != nil || len(offered) == 0 {
		return settledTask{}, false, nil
	}
	end.id = offered[len(offered)-1].TaskID
	at, err := settledMomentTx(tx, end.id)
	if err != nil || !at.Valid {
		return settledTask{}, false, err
	}
	end.settledAt = at.String
	return end, true, nil
}

// settledMomentTx reads a task's place in the order tasks settled
// (settledMomentSQL); NULL when it has not settled.
func settledMomentTx(tx *sql.Tx, task int64) (sql.NullString, error) {
	var at sql.NullString
	err := tx.QueryRow(`SELECT `+settledMomentSQL+` FROM tasks t
		LEFT JOIN landings l ON l.task_id = t.id WHERE t.id = ?`, task).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullString{}, nil
	}
	if err != nil {
		return sql.NullString{}, fmt.Errorf("read when task %d settled: %w", task, err)
	}
	return at, nil
}

// foremanWakeableTx reports whether a judgment event would reach the
// foreman (§4.3, §4.4): it is not limited, no prompt too big holds it and
// the day's wake budget has room.
func (e *Engine) foremanWakeableTx(tx *sql.Tx, project int64, now time.Time) (bool, error) {
	limited, _, err := foremanLimitedTx(tx, project, now)
	if err != nil || limited {
		return false, err
	}
	if held, err := foremanPromptHoldsTx(tx, project); err != nil || len(held) > 0 {
		return false, err
	}
	dayStart, _ := wakeDayBounds(now)
	wakes, err := countedForemanTurnsTx(tx, project, dayStart)
	if err != nil {
		return false, err
	}
	budget, _, err := e.foremanWakeBudgetTx(tx, project)
	if err != nil {
		return false, err
	}
	return wakes < budget, nil
}

// bindRetroOfferTx binds a retro task to the project's open offer and
// moves the cursor to the offer's last task (§14.1), whatever becomes of
// the retro: those tasks, and the older flagged ones the offer left out,
// are never offered again. It refuses when no
// offer is open; an offer that already has a task is not open.
func bindRetroOfferTx(tx *sql.Tx, project, retroTask int64, now time.Time) error {
	id, offered, err := openRetroOfferTx(tx, project)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE retro_offers SET retro_task_id = ? WHERE id = ?`, retroTask, id); err != nil {
		return fmt.Errorf("bind task %d to retro offer %d: %w", retroTask, id, err)
	}
	return moveRetroCursorTx(tx, project, id, offered, now)
}

// openRetroOfferTx reads the project's open offer: its id and its tasks
// in the order they settled. With none open it says why, as
// noOpenRetroOfferTx words it.
func openRetroOfferTx(tx *sql.Tx, project int64) (int64, []retroOfferTask, error) {
	var id int64
	var raw string
	err := tx.QueryRow(`SELECT id, tasks FROM retro_offers
		WHERE project_id = ? AND `+retroOfferOpenSQL, project).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, noOpenRetroOfferTx(tx, project)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("read the open retro offer of project %d: %w", project, err)
	}
	var offered []retroOfferTask
	if err := json.Unmarshal([]byte(raw), &offered); err != nil || len(offered) == 0 {
		return 0, nil, fmt.Errorf("retro offer %d names no tasks", id)
	}
	return id, offered, nil
}

// noOpenRetroOfferTx is the refusal of an answer to an offer when none is
// open (§14.1): it names the retro task when the newest offer already has
// one, and otherwise says no offer is open.
func noOpenRetroOfferTx(tx *sql.Tx, project int64) error {
	var bound sql.NullInt64
	err := tx.QueryRow(`SELECT retro_task_id FROM retro_offers WHERE project_id = ? ORDER BY id DESC LIMIT 1`, project).Scan(&bound)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read the last retro offer of project %d: %w", project, err)
	}
	if bound.Valid {
		return fmt.Errorf("the retro offer already has task %d: a retro answers an open offer, and this one is taken (§14.1)", bound.Int64)
	}
	return fmt.Errorf("no retro offer is open: a retro task or a decline answers the open offer a retro_offered event made (§14.1)")
}

// moveRetroCursorTx moves the project's retro cursor to the last task of
// the answered offer (§14.1), at the moment it settled.
func moveRetroCursorTx(tx *sql.Tx, project, id int64, offered []retroOfferTask, now time.Time) error {
	last := offered[len(offered)-1].TaskID
	at, err := settledMomentTx(tx, last)
	if err != nil {
		return err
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

// DeclineRetroOffer is the foreman's retro_decline (§14.1): it ends the
// project's open offer with the reason, records retro_declined with the
// reason and the offer's tasks, and moves the cursor to the offer's last
// task as a bound retro does, so the declined tasks, and the older ones
// the offer left out, are never offered again and the next offer waits
// for retro_min_tasks flagged tasks that settle after it. It refuses an
// empty reason, no open offer, and an offer that already has a retro
// task. It returns the declined offer's tasks in the order they settled.
func (e *Engine) DeclineRetroOffer(ctx context.Context, project int64, reason string) ([]int64, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, fmt.Errorf("reason is required: say why the retro offer is declined")
	}
	var ids []int64
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		id, offered, err := openRetroOfferTx(tx, project)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE retro_offers SET declined_at = ?, decline_reason = ? WHERE id = ?`,
			fmtTime(now), reason, id); err != nil {
			return fmt.Errorf("decline retro offer %d: %w", id, err)
		}
		if err := moveRetroCursorTx(tx, project, id, offered, now); err != nil {
			return err
		}
		ids = make([]int64, 0, len(offered))
		for _, t := range offered {
			ids = append(ids, t.TaskID)
		}
		_, err = appendEventTx(tx, evRetroDeclined, project, 0, 0, eventPayload{Tasks: ids, Reason: reason}, now)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("decline the retro offer: %w", err)
	}
	return ids, nil
}

// The bounds of the foreman's mark (§14.1): its reason in bytes, and
// the marks one task holds.
const (
	retroMarkReasonMax = 512
	retroMarksMax      = 3
)

// RetroMark is the foreman's retro_mark (§14.1): it records
// retro_marked on the task with the reason, a plain log record that
// wakes nobody, so the task counts as flagged (marked) once it settles
// and the reason joins its evidence (§14.2). A task may be marked before
// it settles. It refuses an empty reason or one over 512 bytes, a fourth
// mark, a task of another project, one that is no implement task, a
// retro task, and a settled task at or before the cursor, which no offer
// would hold.
func (e *Engine) RetroMark(ctx context.Context, project, task int64, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("reason is required: say what the retro should read in task %d", task)
	}
	if len(reason) > retroMarkReasonMax {
		return fmt.Errorf("the reason is %d bytes, over the %d-byte bound of a mark (§14.1)", len(reason), retroMarkReasonMax)
	}
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		if err := refuseRetroMarkTx(tx, project, task); err != nil {
			return err
		}
		_, err := appendEventTx(tx, evRetroMarked, project, task, 0, eventPayload{Reason: reason}, e.cfg.Now())
		return err
	})
	if err != nil {
		return fmt.Errorf("mark task %d for a retro: %w", task, err)
	}
	return nil
}

// refuseRetroMarkTx checks a mark's task (§14.1): one of the project's
// implement tasks, no retro, holding fewer than three marks, and not
// settled at or before the project's retro cursor.
func refuseRetroMarkTx(tx *sql.Tx, project, task int64) error {
	var owner int64
	var class string
	var retro bool
	err := tx.QueryRow(`SELECT p.project_id, t.class, t.retro FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, task).
		Scan(&owner, &class, &retro)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %d not found", task)
	}
	if err != nil {
		return fmt.Errorf("read task %d: %w", task, err)
	}
	if owner != project {
		return fmt.Errorf("task %d belongs to another project: a mark is for the project's own tasks (§14.1)", task)
	}
	if retro {
		return fmt.Errorf("task %d is a retro: a retro task is never flagged, so it takes no mark (§14.1)", task)
	}
	// A string compare kept on purpose: the class table (class.go) has
	// no retro column, and only an implement task is flagged.
	if class != classImplement {
		return fmt.Errorf("task %d is a %s task: only an implement task is flagged for a retro (§14.1)", task, class)
	}
	var marks int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?`, task, evRetroMarked).Scan(&marks); err != nil {
		return fmt.Errorf("count the marks of task %d: %w", task, err)
	}
	if marks >= retroMarksMax {
		return fmt.Errorf("task %d holds %d marks already, the most a task holds (§14.1)", task, retroMarksMax)
	}
	at, err := settledMomentTx(tx, task)
	if err != nil || !at.Valid {
		return err
	}
	var curTask int64
	var curAt string
	err = tx.QueryRow(`SELECT task_id, settled_at FROM retro_cursors WHERE project_id = ?`, project).Scan(&curTask, &curAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the retro cursor of project %d: %w", project, err)
	}
	if at.String < curAt || (at.String == curAt && task <= curTask) {
		return fmt.Errorf("task %d settled at or before the retro cursor: a retro has read, passed or declined it, and no offer would hold it (§14.1)", task)
	}
	return nil
}

// retroNamesError is the retro refusal (§14.1, §14.3): the retro task
// names fields it takes none of. A respec giving a pending retro closes
// is refused with it too.
func retroNamesError(named []string) error {
	return fmt.Errorf("the retro task names %s: a retro takes none of them — its check is the project's default_check, and the engine lists the files it may change; its issues go in refs or commit_lines, never closes (§14.1, §14.3)", strings.Join(named, ", "))
}

// refuseRetroPlanTx checks a plan that holds a retro task (§14.1): the
// task is the plan's only one, an implement task naming no check, deps,
// skills, extra repositories, tool grants or closes (refs and
// commit_lines are allowed), and the project has an open offer for it
// to bind. A plan with no retro task passes.
func refuseRetroPlanTx(tx *sql.Tx, project int64, tasks []PlanTask) error {
	retro := -1
	for i, t := range tasks {
		if t.Retro {
			retro = i
			break
		}
	}
	if retro < 0 {
		return nil
	}
	if len(tasks) != 1 {
		return fmt.Errorf("task %d is a retro, which shares its plan with no other task: a retro plan holds the retro alone (§14.1)", retro+1)
	}
	t := tasks[0]
	// A string compare kept on purpose: the class table (class.go) has
	// no retro column; a retro is an implement task.
	if classOrDefault(t.Class) != classImplement {
		return fmt.Errorf("the retro task has class %q: a retro is an implement task (§14)", t.Class)
	}
	var named []string
	if t.Check != "" {
		named = append(named, "a check")
	}
	if len(t.Deps) > 0 || t.Base != "" || t.Continue != "" {
		named = append(named, "deps")
	}
	if len(t.Skills) > 0 {
		named = append(named, "skills")
	}
	if t.ExtraRepos != nil {
		named = append(named, "extra repositories")
	}
	if len(t.ToolGrants) > 0 {
		named = append(named, "tool grants")
	}
	if len(t.Closes) > 0 {
		named = append(named, "closes")
	}
	if len(named) > 0 {
		return retroNamesError(named)
	}
	var open int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM retro_offers
		WHERE project_id = ? AND `+retroOfferOpenSQL, project).Scan(&open); err != nil {
		return fmt.Errorf("read the open retro offer of project %d: %w", project, err)
	}
	if open > 0 {
		return nil
	}
	return noOpenRetroOfferTx(tx, project)
}

// retroTaskTx reports whether the task is a retro (§14): its jobs are
// kept out of the outcome record (§14.3). A job with no task is none.
func retroTaskTx(tx *sql.Tx, taskID int64) (bool, error) {
	if taskID == 0 {
		return false, nil
	}
	var retro bool
	err := tx.QueryRow("SELECT retro FROM tasks WHERE id = ?", taskID).Scan(&retro)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the retro mark of task %d: %w", taskID, err)
	}
	return retro, nil
}

// StartRetroCursors places each project's retro cursor after a recovery
// that had no snapshot (§14.1): at the newest task the plan files
// restored, the recovery's moment its place in the settled order. Those
// tasks carry no events and so no flags; only what settles afterwards
// is counted. A project that already has a cursor, or no task, is left
// alone.
func (e *Engine) StartRetroCursors(ctx context.Context) error {
	return e.store.Update(ctx, func(tx *sql.Tx) error {
		now := fmtTime(e.cfg.Now())
		_, err := tx.Exec(`INSERT INTO retro_cursors (project_id, task_id, settled_at, updated_at)
			SELECT p.project_id, MAX(t.id), ?, ? FROM tasks t JOIN plans p ON p.id = t.plan_id
			WHERE NOT EXISTS (SELECT 1 FROM retro_cursors c WHERE c.project_id = p.project_id)
			GROUP BY p.project_id`, now, now)
		if err != nil {
			return fmt.Errorf("start the retro cursors: %w", err)
		}
		return nil
	})
}

// StatusRetroOffer is a project's open retro offer as status shows it
// (§14.5): the offer no retro task has been bound to and that has not
// lapsed, with its tasks in the order they settled, so the foreman's
// status tool and the user read that a retro task would be taken.
type StatusRetroOffer struct {
	ProjectID int64                  `json:"project_id"`
	OfferedAt string                 `json:"offered_at"`
	Tasks     []StatusRetroOfferTask `json:"tasks"`
}

// StatusRetroOfferTask is one task of an open offer: its id, title,
// skills by name and flags (§14.1).
type StatusRetroOfferTask struct {
	ID     int64    `json:"id"`
	Title  string   `json:"title"`
	Skills []string `json:"skills,omitempty"`
	Flags  []string `json:"flags"`
}

// statusRetroOffersTx lists the open retro offers of the project, or of
// every live project when project is 0, by project (§14.5).
func statusRetroOffersTx(tx *sql.Tx, project int64) ([]StatusRetroOffer, error) {
	query := `SELECT o.project_id, o.offered_at, o.tasks FROM retro_offers o
		JOIN projects p ON p.id = o.project_id
		WHERE p.archived_at IS NULL AND o.retro_task_id IS NULL AND o.lapsed_at IS NULL AND o.declined_at IS NULL`
	args := []any{}
	if project != 0 {
		query += " AND o.project_id = ?"
		args = append(args, project)
	}
	rows, err := tx.Query(query+" ORDER BY o.project_id", args...)
	if err != nil {
		return nil, fmt.Errorf("list the open retro offers: %w", err)
	}
	type openOffer struct {
		offer StatusRetroOffer
		raw   string
	}
	var open []openOffer
	for rows.Next() {
		var o openOffer
		if err := rows.Scan(&o.offer.ProjectID, &o.offer.OfferedAt, &o.raw); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an open retro offer: %w", err)
		}
		open = append(open, o)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make([]StatusRetroOffer, 0, len(open))
	for _, o := range open {
		var offered []retroOfferTask
		_ = json.Unmarshal([]byte(o.raw), &offered)
		for _, t := range offered {
			st := StatusRetroOfferTask{ID: t.TaskID, Flags: t.Flags}
			var skills string
			err := tx.QueryRow(`SELECT title, skills FROM tasks WHERE id = ?`, t.TaskID).Scan(&st.Title, &skills)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("read offered task %d: %w", t.TaskID, err)
			}
			st.Skills = taskSkillNames(skills)
			o.offer.Tasks = append(o.offer.Tasks, st)
		}
		out = append(out, o.offer)
	}
	return out, nil
}

// retroPlanTextsTx reports whether the plan holds a retro task and the
// paths of the texts its landed commit changed (§14.5), as the land
// job's completion carried them (§14.4), a removed file marked so. A
// retro that changed nothing, or landed with no texts, names none.
func retroPlanTextsTx(tx *sql.Tx, plan int64) (bool, []string, error) {
	rows, err := tx.Query(`SELECT COALESCE(l.retro_texts, '') FROM tasks t
		LEFT JOIN landings l ON l.task_id = t.id
		WHERE t.plan_id = ? AND t.retro = 1 ORDER BY t.id`, plan)
	if err != nil {
		return false, nil, fmt.Errorf("read the retro of plan %d: %w", plan, err)
	}
	defer rows.Close()
	retro := false
	var paths []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, nil, fmt.Errorf("read the retro of plan %d: %w", plan, err)
		}
		retro = true
		var texts []RetroText
		_ = json.Unmarshal([]byte(raw), &texts)
		for _, t := range texts {
			if t.Removed {
				paths = append(paths, t.Path+" (removed)")
			} else {
				paths = append(paths, t.Path)
			}
		}
	}
	return retro, paths, rows.Err()
}

// RetroChangedText words the texts a retro plan changed (§14.5), as its
// done report and its notification name them: "retro changed: <paths>",
// or "retro changed no texts" when it changed none.
func RetroChangedText(paths []string) string {
	if len(paths) == 0 {
		return "retro changed no texts"
	}
	return "retro changed: " + strings.Join(paths, ", ")
}

// retroPlanOutsideTx is the outside findings that stand for the retro
// tasks of a plan (§14.2, §14.5), as its plan_done carries them: the
// kept entries, how many were dropped, and whether no reviewer read
// them. A withdrawn record gives none.
func retroPlanOutsideTx(tx *sql.Tx, plan int64) (kept []prompt.RetroOutside, dropped int64, notReviewed bool, err error) {
	rows, err := tx.Query(`SELECT id FROM tasks WHERE plan_id = ? AND retro = 1 ORDER BY id`, plan)
	if err != nil {
		return nil, 0, false, fmt.Errorf("read the retro of plan %d: %w", plan, err)
	}
	var tasks []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, false, fmt.Errorf("read the retro of plan %d: %w", plan, err)
		}
		tasks = append(tasks, id)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, false, fmt.Errorf("read the retro of plan %d: %w", plan, err)
	}
	for _, id := range tasks {
		p, _, ok, err := standingRetroOutsideTx(tx, id)
		if err != nil {
			return nil, 0, false, err
		}
		if ok && !p.Withdrawn {
			kept = append(kept, p.Outside...)
			dropped += p.Count
			notReviewed = notReviewed || p.NotReviewed
		}
	}
	return kept, dropped, notReviewed, nil
}

// retroOutsideCut marks an outside finding's text the engine cut at its
// bound (§14.2); the cut text and the marker fit the bound together.
const retroOutsideCut = " [cut]"

// keepRetroOutside keeps what fits of a retro result's outside findings
// (§14.2): an entry with an unknown about, or naming no offered task, is
// dropped; a text over its bound is cut with the cut marked; entries
// past the fifth of the list are dropped, by their place in the list
// whether or not an earlier one was kept. dropped counts every entry not kept,
// and an outside that is no list counts as one. A task id the entry
// names that the offer does not hold is left out of the kept entry, so
// the record names only offered tasks.
func keepRetroOutside(raw json.RawMessage, offered map[int64]bool) (kept []prompt.RetroOutside, dropped int) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, 0
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, 1
	}
	for i, item := range items {
		if i >= prompt.RetroOutsideMax {
			dropped += len(items) - i
			break
		}
		var in struct {
			About string            `json:"about"`
			Tasks []json.RawMessage `json:"tasks"`
			Text  string            `json:"text"`
		}
		if json.Unmarshal(item, &in) != nil {
			dropped++
			continue
		}
		about := strings.TrimSpace(in.About)
		switch about {
		case prompt.RetroOutsideBrigada, prompt.RetroOutsideProject, prompt.RetroOutsideAgent:
		default:
			dropped++
			continue
		}
		var tasks []int64
		seen := map[int64]bool{}
		for _, t := range in.Tasks {
			id, ok := outsideTaskID(t)
			if ok && offered[id] && !seen[id] {
				seen[id] = true
				tasks = append(tasks, id)
			}
		}
		if len(tasks) == 0 {
			dropped++
			continue
		}
		text := in.Text
		if len(text) > prompt.RetroOutsideTextBound {
			text = cutRune(text, prompt.RetroOutsideTextBound-len(retroOutsideCut)) + retroOutsideCut
		}
		kept = append(kept, prompt.RetroOutside{About: about, Tasks: tasks, Text: text})
	}
	return kept, dropped
}

// outsideTaskID reads one id of an outside finding's tasks: a number,
// or a string holding one, a leading # allowed.
func outsideTaskID(raw json.RawMessage) (int64, bool) {
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(s), "#"), 10, 64)
	return n, err == nil
}

// retroOfferedTx reads the tasks of the offer bound to a retro task
// (§14.1), as a set: the tasks an outside finding may name.
func retroOfferedTx(tx *sql.Tx, retroTask int64) (map[int64]bool, error) {
	var raw string
	err := tx.QueryRow(`SELECT tasks FROM retro_offers WHERE retro_task_id = ?`, retroTask).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the retro offer of task %d: %w", retroTask, err)
	}
	var offered []retroOfferTask
	_ = json.Unmarshal([]byte(raw), &offered)
	set := make(map[int64]bool, len(offered))
	for _, t := range offered {
		set[t.TaskID] = true
	}
	return set, nil
}

// retroOutsideTx keeps what fits of the outside findings a retro's
// result block carries (§14.2), against the offer bound to the retro.
func retroOutsideTx(tx *sql.Tx, retroTask int64, result string) ([]prompt.RetroOutside, int, error) {
	wr, ok := parseWorkerResult(result)
	if !ok {
		return nil, 0, nil
	}
	return keptRetroOutsideTx(tx, retroTask, wr.Outside)
}

// keptRetroOutsideTx keeps what fits of a parsed result's outside field.
func keptRetroOutsideTx(tx *sql.Tx, retroTask int64, raw json.RawMessage) ([]prompt.RetroOutside, int, error) {
	if len(raw) == 0 {
		return nil, 0, nil
	}
	offered, err := retroOfferedTx(tx, retroTask)
	if err != nil {
		return nil, 0, err
	}
	kept, dropped := keepRetroOutside(raw, offered)
	return kept, dropped, nil
}

// lastAuthorResultTx reads the result block of the task's last done work
// or fix job and that job's id: the result behind the head its review
// judges and its landing squashes (approvedHeadTx). 0 and "" for none.
func lastAuthorResultTx(tx *sql.Tx, taskID int64) (int64, string, error) {
	var id int64
	var stored string
	err := tx.QueryRow(`SELECT id, COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done' ORDER BY id DESC LIMIT 1`, taskID).Scan(&id, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("read the last author job of task %d: %w", taskID, err)
	}
	return id, jobResultText(stored), nil
}

// retroReviewOutsideTx is the outside findings a retro's review judges
// (§14.2): those of the result behind the head under review. ok is false
// for a task that is no retro.
func retroReviewOutsideTx(tx *sql.Tx, taskID int64) (opt prompt.Option, ok bool, err error) {
	retro, err := retroTaskTx(tx, taskID)
	if err != nil || !retro {
		return nil, false, err
	}
	_, result, err := lastAuthorResultTx(tx, taskID)
	if err != nil {
		return nil, false, err
	}
	kept, dropped, err := retroOutsideTx(tx, taskID, result)
	if err != nil {
		return nil, false, err
	}
	return prompt.WithRetroOutside(kept, dropped), true, nil
}

// recordRetroOutsideTx records retro_outside on a retro task that settled
// by landing or by retro_no_change (§14.2), from the result that settled
// it: job is the author job whose result it is, notReviewed marks the
// findings of a retro that changed nothing, which no reviewer read. A
// task that is no retro, or a result with no outside findings kept or
// dropped, records nothing, and so does a repeat of the record that
// stands: the same job's result, which a landing written again after it
// was forgotten settles once more.
//
// The latest retro_outside of a task is the one that stands (§14.2, §9):
// a landing that is undone withdraws its record (withdrawRetroOutsideTx),
// and the settlement that follows records anew.
func recordRetroOutsideTx(tx *sql.Tx, project, taskID, job int64, result string, notReviewed bool, now time.Time) error {
	retro, err := retroTaskTx(tx, taskID)
	if err != nil || !retro {
		return err
	}
	kept, dropped, err := retroOutsideTx(tx, taskID, result)
	if err != nil {
		return err
	}
	if len(kept) == 0 && dropped == 0 {
		return nil
	}
	standing, standingJob, ok, err := standingRetroOutsideTx(tx, taskID)
	if err != nil {
		return err
	}
	if ok && !standing.Withdrawn && standingJob == job && standing.NotReviewed == notReviewed {
		return nil
	}
	_, err = appendEventTx(tx, evRetroOutside, project, taskID, job,
		eventPayload{Outside: kept, Count: int64(dropped), NotReviewed: notReviewed}, now)
	return err
}

// recordLandedRetroOutsideTx records the outside findings of a retro that
// landed (§14.2): those of the result behind its approved head, the last
// done author job's.
func recordLandedRetroOutsideTx(tx *sql.Tx, project, taskID int64, now time.Time) error {
	retro, err := retroTaskTx(tx, taskID)
	if err != nil || !retro {
		return err
	}
	job, result, err := lastAuthorResultTx(tx, taskID)
	if err != nil {
		return err
	}
	return recordRetroOutsideTx(tx, project, taskID, job, result, false, now)
}

// standingRetroOutsideTx reads the retro_outside that stands for a task
// (§14.2, §9): its latest, with the author job whose result it recorded.
// ok is false when the task has none; a standing record that is
// Withdrawn means the findings it followed no longer stand.
func standingRetroOutsideTx(tx *sql.Tx, taskID int64) (p eventPayload, job int64, ok bool, err error) {
	var raw string
	err = tx.QueryRow(`SELECT COALESCE(job_id, 0), payload FROM events WHERE kind = ? AND task_id = ? ORDER BY id DESC LIMIT 1`,
		evRetroOutside, taskID).Scan(&job, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return eventPayload{}, 0, false, nil
	}
	if err != nil {
		return eventPayload{}, 0, false, fmt.Errorf("read the outside findings of task %d: %w", taskID, err)
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return eventPayload{}, 0, false, fmt.Errorf("read the outside findings of task %d: %w", taskID, err)
	}
	return p, job, true, nil
}

// withdrawRetroOutsideTx withdraws the outside findings a task's landing
// recorded when that landing is forgotten (§14.2, §9): a waiting or local
// landing dropped for a restart or a stale waiting ref, or a false
// trailer landing the repair drops. It records a retro_outside marked
// withdrawn with no findings, which supersedes the one it follows; a
// landing written again records its findings anew. A task with no
// standing findings records nothing.
func withdrawRetroOutsideTx(tx *sql.Tx, project, taskID int64, now time.Time) error {
	standing, _, ok, err := standingRetroOutsideTx(tx, taskID)
	if err != nil || !ok || standing.Withdrawn {
		return err
	}
	_, err = appendEventTx(tx, evRetroOutside, project, taskID, 0, eventPayload{Withdrawn: true}, now)
	return err
}
