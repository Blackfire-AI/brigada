package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// layerNoPair is the hold layer of a foreman turn waiting for a runner
// agent that offers its harness/model pair (§4.1, §8.1). Like the cooling
// layer it is not a cap layer, but it holds like one: cap_held_at keeps
// the queue TTL from failing the turn, and the status lists it as held.
const layerNoPair = "no_pair"

// layerBroken is the hold layer of a foreman's turn whose agents are all
// broken (§8.1); it holds as layerNoPair does.
const layerBroken = "broken"

// foremanPair is the harness/model a foreman turn must run on.
type foremanPair struct {
	harness, model string
}

// ok reports whether the pair is whole. A turn whose pair is not is
// unrecoverable (a legacy turn queued on a harness the project has since
// left, with no model recorded): no agent matches it, so it is held, never
// treated as a wildcard model.
func (p foremanPair) ok() bool { return p.harness != "" && p.model != "" }

// String is the pair as the status and the warnings name it.
func (p foremanPair) String() string {
	harness, model := p.harness, p.model
	if harness == "" {
		harness = "?"
	}
	if model == "" {
		model = "?"
	}
	return harness + "/" + model
}

// foremanPairTx resolves the harness/model pair a job must run on. It is
// the one resolution every placement decision reads — the agent filter,
// the poll's harness check, the busy-runner rule, the no-pair hold — so
// they cannot disagree. For a foreman turn the pair is the one recorded on
// the job; a turn submitted without a harness (the admin job submit) takes
// the project's chosen harness, and one without a model takes the
// project's model whenever the harness is the project's own. A turn queued
// on another harness with no model recorded stays unresolved. Any other
// kind of job has no pair: its harness constraint alone stands.
func foremanPairTx(tx *sql.Tx, j *jobRow) (foremanPair, error) {
	pair := foremanPair{harness: j.Harness, model: j.Model}
	if j.Kind != KindForeman {
		return pair, nil
	}
	var projectHarness, projectModel string
	err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", j.ProjectID).
		Scan(&projectHarness, &projectModel)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return foremanPair{}, fmt.Errorf("read the foreman of project %d: %w", j.ProjectID, err)
	}
	switch {
	case pair.harness == "":
		pair.harness = projectHarness
		if pair.model == "" {
			pair.model = projectModel
		}
	case pair.model == "" && pair.harness == projectHarness:
		pair.model = projectModel
	}
	return pair, nil
}

// pairRegisteredTx reports whether any agent of the foreman's pair is
// registered, on any runner and in any health. The pair is the constraint:
// foreman turns are exempt from the advertised-class filter. An agent that
// is busy, cooling or broken is a different wait from no agent at all.
func pairRegisteredTx(tx *sql.Tx, harness, model string) (bool, error) {
	var registered bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM agents WHERE harness = ? AND model = ?)", harness, model).Scan(&registered); err != nil {
		return false, fmt.Errorf("look up the agents of %s/%s: %w", harness, model, err)
	}
	return registered, nil
}

// foremanTurnMove is a queued turn and the pair it resolved to before the
// project's foreman changed.
type foremanTurnMove struct {
	job  *jobRow
	from foremanPair
}

// queuedForemanTurnMovesTx lists the turns a foreman switch carries. A
// queued turn without a recorded model keeps its own resolution: notably,
// one on another harness stays unresolved.
func queuedForemanTurnMovesTx(tx *sql.Tx, project int64) ([]foremanTurnMove, error) {
	rows, err := tx.Query(`SELECT `+jobColumns+` FROM jobs
		WHERE project_id = ? AND status = 'queued' AND kind = ? AND model <> '' ORDER BY id`, project, string(KindForeman))
	if err != nil {
		return nil, fmt.Errorf("list queued foreman turns to move: %w", err)
	}
	var moves []foremanTurnMove
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("list queued foreman turns to move: %w", err)
		}
		from, err := foremanPairTx(tx, j)
		if err != nil {
			rows.Close()
			return nil, err
		}
		moves = append(moves, foremanTurnMove{job: j, from: from})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list queued foreman turns to move: %w", err)
	}
	rows.Close()
	return moves, nil
}

// moveForemanTurnTx puts a turn on its new pair without touching its prompt,
// events or queue position, and records both pairs when they differ.
func moveForemanTurnTx(tx *sql.Tx, job *jobRow, from, to foremanPair, now time.Time) (bool, error) {
	if from == to {
		return false, nil
	}
	if _, err := tx.Exec("UPDATE jobs SET harness = ?, model = ?, updated_at = ? WHERE id = ?",
		to.harness, to.model, fmtTime(now), job.ID); err != nil {
		return false, fmt.Errorf("move foreman turn %d to %s: %w", job.ID, to, err)
	}
	if _, err := appendEventTx(tx, evForemanTurnMoved, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Harness: to.harness, Model: to.model, FromHarness: from.harness, FromModel: from.model}, now); err != nil {
		return false, err
	}
	return true, nil
}

// requeueForemanTurnTx gives a returning leased turn the pair the project
// holds now. Its old pair is the one recorded on the job, or the leased
// agent's for an older turn that did not record a complete pair.
func requeueForemanTurnTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	if job.Kind != KindForeman {
		return nil
	}
	from := foremanPair{harness: job.Harness, model: job.Model}
	if !from.ok() && job.AgentID != 0 {
		err := tx.QueryRow("SELECT harness, model FROM agents WHERE id = ?", job.AgentID).Scan(&from.harness, &from.model)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read the pair foreman turn %d leased: %w", job.ID, err)
		}
	}
	if !from.ok() {
		var err error
		if from, err = foremanPairTx(tx, job); err != nil {
			return err
		}
	}
	var to foremanPair
	if err := tx.QueryRow("SELECT foreman_harness, foreman_model FROM projects WHERE id = ?", job.ProjectID).
		Scan(&to.harness, &to.model); err != nil {
		return fmt.Errorf("read the current foreman of project %d: %w", job.ProjectID, err)
	}
	_, err := moveForemanTurnTx(tx, job, from, to, now)
	return err
}

// queuedWakeTurnsTx lists the queued foreman turns and legacy queued role
// rows in job order.
func queuedWakeTurnsTx(tx *sql.Tx) ([]*jobRow, error) {
	rows, err := tx.Query(`SELECT `+jobColumns+` FROM jobs WHERE status = 'queued' AND kind IN (?, ?) ORDER BY id`, string(KindForeman), string(KindRole))
	if err != nil {
		return nil, fmt.Errorf("list queued foreman turns: %w", err)
	}
	var queued []*jobRow
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("list queued foreman turns: %w", err)
		}
		queued = append(queued, j)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list queued foreman turns: %w", err)
	}
	rows.Close()
	return queued, nil
}

// holdNoPairTx stamps the no-pair hold on every queued foreman turn — and
// every legacy queued role row, placed on its recorded pair the same way
// — whose harness/model pair no registered agent offers, renews it on
// every sweep while that stays so, and lifts it — restarting the TTL clock
// — once the pair is registered. It runs from the sweep alone: no poll can
// stamp it (no agent is eligible, so the lease never reaches the cap gate),
// and no poll of an unrelated runner can lift it.
func (e *Engine) holdNoPairTx(tx *sql.Tx, now time.Time) error {
	queued, err := queuedWakeTurnsTx(tx)
	if err != nil {
		return err
	}
	nowStr := fmtTime(now)
	for _, j := range queued {
		pair, err := foremanPairTx(tx, j)
		if err != nil {
			return err
		}
		registered := false
		if pair.ok() {
			if registered, err = pairRegisteredTx(tx, pair.harness, pair.model); err != nil {
				return err
			}
		}
		if registered {
			if j.CapHeldLayer == layerNoPair {
				if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?, cap_held_layer = NULL, cap_held_key = NULL, slot_hold = 0, updated_at = ?
					WHERE id = ?`, nowStr, nowStr, j.ID); err != nil {
					return fmt.Errorf("lift the no-pair hold of job %d: %w", j.ID, err)
				}
			}
			continue
		}
		// Stamped on every sweep so the TTL clock never runs. No
		// job_cap_held event is appended: the status names the wait, and
		// the event is for cap layers, which this is not.
		if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?, cap_held_layer = ?, cap_held_key = ?, slot_hold = 0, updated_at = ?
			WHERE id = ?`, nowStr, layerNoPair, pair.String(), nowStr, j.ID); err != nil {
			return fmt.Errorf("hold job %d for the pair %s: %w", j.ID, pair, err)
		}
	}
	return nil
}

// holdBrokenTx stamps the broken hold on every queued foreman turn or
// legacy queued role row that has agents, none of them ready on a present
// runner (a cooling one is), and lifts it, restarting the TTL clock, once
// that is no longer so.
// Like the no-pair hold, which it leaves alone, it appends no event.
// cap_held_key is the agent the status names: one with repeated failures,
// the earliest probe first, then one whose runner is away, then one that
// needs a reset.
func (e *Engine) holdBrokenTx(tx *sql.Tx, now time.Time) error {
	queued, err := queuedWakeTurnsTx(tx)
	if err != nil {
		return err
	}
	nowStr := fmtTime(now)
	for _, j := range queued {
		av, err := e.agentAvailabilityTx(tx, j, 0, now, true)
		if err != nil {
			return err
		}
		ids, present, ready := "0", "0", false
		for _, a := range av.agents {
			ids += fmt.Sprintf(",%d", a.id)
		}
		for _, a := range av.available {
			present += fmt.Sprintf(",%d", a.id)
			ready = ready || a.health == "ready"
		}
		var layer, key any // NULL lifts the hold
		if len(av.agents) > 0 && !ready {
			layer = layerBroken
			if err := tx.QueryRow(`SELECT CAST(id AS TEXT) FROM agents WHERE id IN (`+ids+`)
				ORDER BY CASE health_reason WHEN ? THEN 0 WHEN ? THEN 1 ELSE 2 END,
				probe_at = '', probe_at, CASE WHEN id IN (`+present+`) THEN 1 ELSE 0 END, id LIMIT 1`,
				brokenFailures, brokenStale).Scan(&key); err != nil {
				return fmt.Errorf("pick the broken agent job %d waits for: %w", j.ID, err)
			}
		} else if j.CapHeldLayer != layerBroken {
			continue
		}
		if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?, cap_held_layer = ?, cap_held_key = ?, slot_hold = 0, updated_at = ?
			WHERE id = ?`, nowStr, layer, key, nowStr, j.ID); err != nil {
			return fmt.Errorf("set the broken hold of job %d: %w", j.ID, err)
		}
	}
	return nil
}

// foremanSessionStaleTx reports whether a foreman turn's session id must
// not become the key's resume target: the project has since switched to
// another harness than the one the turn's lease ran on, and a session id
// belongs to one harness's CLI. The lease is bound to the session
// generation it was stamped with — every harness change moves the
// project's on, so a turn that outlived a switch away and back is stale
// too — and to the harness of the agent it ran on, the lease's own
// record, not whatever the project says now.
func foremanSessionStaleTx(tx *sql.Tx, job *jobRow) (bool, error) {
	if job.Kind != KindForeman {
		return false, nil
	}
	var leasedGen, currentGen int64
	if err := tx.QueryRow("SELECT session_gen FROM jobs WHERE id = ?", job.ID).Scan(&leasedGen); err != nil {
		return false, fmt.Errorf("read the session generation of job %d: %w", job.ID, err)
	}
	if err := tx.QueryRow("SELECT foreman_session_gen FROM projects WHERE id = ?", job.ProjectID).Scan(&currentGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read the session generation of project %d: %w", job.ProjectID, err)
	}
	if leasedGen != currentGen {
		return true, nil
	}
	ranOn := ""
	if job.AgentID != 0 {
		err := tx.QueryRow("SELECT harness FROM agents WHERE id = ?", job.AgentID).Scan(&ranOn)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("read the agent of job %d: %w", job.ID, err)
		}
	}
	if ranOn == "" {
		pair, err := foremanPairTx(tx, job)
		if err != nil {
			return false, err
		}
		ranOn = pair.harness
	}
	var current string
	if err := tx.QueryRow("SELECT foreman_harness FROM projects WHERE id = ?", job.ProjectID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read the foreman of project %d: %w", job.ProjectID, err)
	}
	return ranOn != current, nil
}

// refreshQueuedForemanTurnsTx recomposes the prompt of every queued
// foreman turn of the project that will open a fresh session (§4.2): the
// key holds no session id, or the turn runs on another harness than the
// project's, so its lease resumes nothing. A prompt is composed when the
// turn is queued, so a harness switch, or a turn requeued after one,
// would otherwise open the session without the digest. The turn keeps
// the inbox rows it carries.
func (e *Engine) refreshQueuedForemanTurnsTx(tx *sql.Tx, project int64, now time.Time) error {
	fresh, err := foremanDigestDueTx(tx, project)
	if err != nil {
		return err
	}
	var harness string
	if err := tx.QueryRow("SELECT foreman_harness FROM projects WHERE id = ?", project).Scan(&harness); err != nil {
		return fmt.Errorf("read the foreman of project %d: %w", project, err)
	}
	rows, err := tx.Query(`SELECT id, harness FROM jobs WHERE project_id = ? AND status = 'queued' AND kind = ? ORDER BY id`,
		project, string(KindForeman))
	if err != nil {
		return fmt.Errorf("list the queued foreman turns of project %d: %w", project, err)
	}
	var jobs []int64
	for rows.Next() {
		var id int64
		var on string
		if err := rows.Scan(&id, &on); err != nil {
			rows.Close()
			return fmt.Errorf("list the queued foreman turns of project %d: %w", project, err)
		}
		if fresh || (on != "" && on != harness) {
			jobs = append(jobs, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("list the queued foreman turns of project %d: %w", project, err)
	}
	rows.Close()
	for _, id := range jobs {
		inbox, err := deliveredForemanInboxTx(tx, project, id)
		if err != nil {
			return err
		}
		prompt, err := e.freshForemanPromptTx(tx, project, inbox, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE jobs SET prompt = ?, updated_at = ? WHERE id = ? AND status = 'queued'", prompt, fmtTime(now), id); err != nil {
			return fmt.Errorf("recompose foreman turn %d: %w", id, err)
		}
	}
	return nil
}

// RefreshQueuedForemanTurns recomposes, at the engine's start, the queued
// foreman turns that will open a fresh session (§4.2): a migration can drop
// a session after a turn was composed for it. Each project has its own
// transaction, so one that fails keeps its prompts and stops no other.
func (e *Engine) RefreshQueuedForemanTurns(ctx context.Context) error {
	var projects []int64
	if err := e.store.View(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT DISTINCT project_id FROM jobs WHERE status = 'queued' AND kind = ? ORDER BY project_id`, string(KindForeman))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			projects = append(projects, id)
		}
		return rows.Err()
	}); err != nil {
		return fmt.Errorf("list the projects with queued foreman turns: %w", err)
	}
	var failed []error
	for _, project := range projects {
		if err := e.store.Update(ctx, func(tx *sql.Tx) error {
			return e.refreshQueuedForemanTurnsTx(tx, project, e.cfg.Now())
		}); err != nil {
			failed = append(failed, fmt.Errorf("refresh the queued foreman turns of project %d: %w", project, err))
		}
	}
	return errors.Join(failed...)
}
