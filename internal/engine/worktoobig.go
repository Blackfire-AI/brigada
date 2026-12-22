package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// retryPromptTooBigTx asks a work or fix job's unchanged question of another
// agent (§5.2). The refused agent joins this job's exclusions alone: the next
// round or restart may have a smaller prompt. A pin or session was only a
// placement preference, so its retry is fresh and carries a fresh run's full
// prompt. No round, restart, tier step, backoff or agent health is spent.
func (e *Engine) retryPromptTooBigTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) (bool, error) {
	switch job.Kind {
	case KindWork, KindFix:
	default:
		return false, nil
	}
	excluded := appendExcluded(job.ExcludeAgents, job.AgentID)
	placement := &jobRow{
		ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: job.Kind, Mode: ModeFresh,
		ExcludeFamily: job.ExcludeFamily, ExcludeAgents: excluded,
	}
	agents, _, err := qualifyingAgentsTx(tx, &e.cfg, nil, 0, placement, classImplement, fmtTime(now), true)
	if err != nil {
		return false, err
	}
	agents, err = agentsOnLabelledRunnersTx(tx, agents, jobLabels(job))
	if err != nil {
		return false, err
	}
	if len(agents) == 0 {
		refusals, err := sizeRefusalsTx(tx, job, excluded)
		if err != nil {
			return false, err
		}
		reason := fmt.Sprintf("no agent can take the %s retry", job.Kind)
		if text := refusals.text(); text != "" {
			reason += ": " + text
		} else {
			reason += ": " + c.Error
		}
		return true, e.needsForemanTx(tx, job, evTaskFailed, eventPayload{Reason: boundNote(reason)}, now)
	}
	workerPrompt, meta, err := freshWorkerRetryPromptTx(tx, job)
	if err != nil {
		return false, err
	}
	p := SubmitParams{
		Key: job.Key, ProjectID: job.ProjectID, TaskID: job.TaskID, Kind: job.Kind,
		Mode: ModeFresh, Prompt: workerPrompt, PromptMeta: meta, Labels: jobLabels(job),
		ExcludeFamily: job.ExcludeFamily, ExcludeAgents: excluded,
		SeedBranch: job.SeedBranch, ConflictRef: job.ConflictRef,
		IsAnswer: job.IsAnswer, AnswerMergeAborted: job.AnswerMergeAborted,
	}
	if job.Kind == KindFix {
		p.Round = roundNone
	}
	sr, err := e.submitTx(tx, p, now)
	if err != nil {
		return false, err
	}
	if sr.Answer != AnsCreated {
		return false, fmt.Errorf("queue the size retry of task %d: submit %s answered %s", job.TaskID, job.Key, sr.Answer)
	}
	_, err = appendEventTx(tx, evTaskSizeRetry, job.ProjectID, job.TaskID, sr.JobID,
		eventPayload{Run: int64(sr.Run), Reason: boundNote(c.Error)}, now)
	return err == nil, err
}

// freshWorkerRetryPromptTx keeps the stored, complete worker prompt except
// for a continued work job: its follow-up speaks to the dependency author's
// session, which a fresh agent does not have. Compose that one as a first run.
func freshWorkerRetryPromptTx(tx *sql.Tx, job *jobRow) (string, string, error) {
	if job.Kind != KindWork || job.Mode != ModeSession {
		p, err := retryPromptWithNoteTx(tx, job)
		if err != nil {
			return "", "", err
		}
		return p, job.PromptMeta, nil
	}
	spec, err := taskSpecTx(tx, job.TaskID)
	if err != nil {
		return "", "", err
	}
	check, err := taskCheckTx(tx, job.TaskID)
	if err != nil {
		return "", "", err
	}
	guidance, meta, err := taskWorkerGuidanceTx(tx, job.TaskID)
	if err != nil {
		return "", "", err
	}
	return prompt.ComposeWorkerPrompt(spec, check, "", guidance...), meta, nil
}

// agentsOnLabelledRunnersTx applies the runner-label constraint the shared
// agent lookup leaves to the lease poll, so a retry on another runner waits
// only for an agent whose runner can actually take the job.
func agentsOnLabelledRunnersTx(tx *sql.Tx, agents []agentCand, required []string) ([]agentCand, error) {
	if len(required) == 0 {
		return agents, nil
	}
	kept := make([]agentCand, 0, len(agents))
	for _, agent := range agents {
		var raw string
		if err := tx.QueryRow("SELECT COALESCE(NULLIF(labels, ''), '[]') FROM runners WHERE id = ?", agent.runner).Scan(&raw); err != nil {
			return nil, fmt.Errorf("read the labels of runner %d: %w", agent.runner, err)
		}
		var offered []string
		if err := json.Unmarshal([]byte(raw), &offered); err != nil {
			return nil, fmt.Errorf("read the labels of runner %d: %w", agent.runner, err)
		}
		if labelsCover(offered, required) {
			kept = append(kept, agent)
		}
	}
	return kept, nil
}
