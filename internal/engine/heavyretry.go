package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// heavyRetryTx queues the one extra fresh attempt at the ladder's heavy
// endpoint. The durable marker bounds it; Restart and Retry together keep it
// outside the restart budget. Both events are plain log records: the queued
// job is the completion's whole answer, with no inbox row or foreman wake.
func (e *Engine) heavyRetryTx(tx *sql.Tx, job *jobRow, effort, reason, note string, now time.Time) (bool, error) {
	// The review-round caller passes the reviewer, but the failed attempt's
	// agent is the latest author, as recordTaskOutcomeTx reads it.
	var failedAgent int64
	err := tx.QueryRow(`SELECT COALESCE(agent_id, 0) FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix')
		ORDER BY id DESC LIMIT 1`, job.TaskID).Scan(&failedAgent)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && failedAgent == 0) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the failed author of task %d: %w", job.TaskID, err)
	}
	var spent int
	var class string
	if err := tx.QueryRow("SELECT heavy_retry_spent, class FROM tasks WHERE id = ?", job.TaskID).Scan(&spent, &class); err != nil {
		return false, fmt.Errorf("read the heavy retry marker of task %d: %w", job.TaskID, err)
	}
	if spent != 0 {
		return false, nil
	}

	cands, _, err := eligibleAgentsTx(tx, &e.cfg, nil, 0, &jobRow{
		ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: KindWork, ExcludeAgents: []int64{failedAgent},
	}, classOf(class).Name, fmtTime(now))
	if err != nil {
		return false, err
	}
	heavy := cands[:0:0]
	for _, c := range cands {
		if e.cfg.Caps.TierOf(c.harness, c.model) == adapter.TierHeavy {
			heavy = append(heavy, c)
		}
	}
	if len(heavy) == 0 {
		return false, nil
	}

	rows, err := tx.Query(`SELECT DISTINCT agent_id FROM jobs
		WHERE task_id = ? AND kind IN (?, ?) AND agent_id IS NOT NULL AND agent_id <> 0 AND agent_id <> ?
		ORDER BY agent_id`, job.TaskID, KindWork, KindFix, failedAgent)
	if err != nil {
		return false, fmt.Errorf("read the tried agents of task %d: %w", job.TaskID, err)
	}
	var tried []int64
	seen := map[int64]bool{}
	for rows.Next() {
		var agent int64
		if err := rows.Scan(&agent); err != nil {
			rows.Close()
			return false, fmt.Errorf("read the tried agents of task %d: %w", job.TaskID, err)
		}
		tried = append(tried, agent)
		seen[agent] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("read the tried agents of task %d: %w", job.TaskID, err)
	}
	rows.Close()

	exclude := []int64{failedAgent}
	untried := heavy[:0:0]
	for _, c := range heavy {
		if !seen[c.id] {
			untried = append(untried, c)
		}
	}
	if len(untried) != 0 {
		heavy = untried
		exclude = append(exclude, tried...)
	}
	sort.Slice(heavy, func(i, j int) bool { return heavyRetryBefore(heavy[i], heavy[j]) })
	chosen := heavy[0]

	var fromHarness, fromModel string
	if err := tx.QueryRow("SELECT harness, model FROM agents WHERE id = ?", failedAgent).Scan(&fromHarness, &fromModel); err != nil {
		return false, fmt.Errorf("read the failed agent %d: %w", failedAgent, err)
	}
	if err := recordTaskOutcomeTx(tx, job, false, now); err != nil {
		return false, err
	}
	note = boundNote(fmt.Sprintf("previous attempt (tier %s, effort %s) %s: %s", adapter.TierHeavy, effort, reason, note))
	r, err := e.queueSeededRestartTx(tx, job.ProjectID, job.TaskID, note, RestartAuto, chosen.id, exclude, true, time.Time{}, "", now)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec("UPDATE tasks SET heavy_retry_spent = 1 WHERE id = ?", job.TaskID); err != nil {
		return false, fmt.Errorf("mark the heavy retry of task %d spent: %w", job.TaskID, err)
	}
	weight := chosen.weight
	if _, err := appendEventTx(tx, evTaskHeavyRetry, job.ProjectID, job.TaskID, r.JobID, eventPayload{
		Agent: chosen.id, Harness: chosen.harness, Model: chosen.model,
		FailedAgent: failedAgent, FromHarness: fromHarness, FromModel: fromModel,
		ExcludeAgents: exclude, Score: chosen.score, Weight: &weight, Reason: reason, Run: int64(r.Run),
	}, now); err != nil {
		return false, err
	}
	_, err = appendEventTx(tx, evTaskRestarted, job.ProjectID, job.TaskID, r.JobID, eventPayload{
		Status: taskReady, Run: int64(r.Run), Reason: reason, Caller: RestartAuto, Agent: chosen.id, RestartClass: restartHeavyRetry,
	}, now)
	return err == nil, err
}

// heavyRetryBefore orders the extra attempt's candidates deterministically:
// the exact Score comparison first, then the higher cost weight and lower id.
func heavyRetryBefore(a, b agentCand) bool {
	aScore := (2*a.success + 1) * (b.attempts + 1)
	bScore := (2*b.success + 1) * (a.attempts + 1)
	if aScore != bScore {
		return aScore > bScore
	}
	if a.weight != b.weight {
		return a.weight > b.weight
	}
	return a.id < b.id
}
