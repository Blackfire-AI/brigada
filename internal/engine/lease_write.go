package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// leaseWrite is the per-lease state the shared write and the grant build
// hand between phases.
type leaseWrite struct {
	leaseID       string
	expires       time.Time
	jobBranch     string
	foremanEffort string
	effort        string
	jobEffort     string
	foremanToken  string
	sessionGen    int64
	toolGrants    []string
	retroFiles    []string
	placement     string
}

// leaseChosenTx performs the one lease its candidate evaluation chose.
func (p *leasePass) leaseChosenTx(j *jobRow, choice *leaseChoice) (*LeaseGrant, error) {
	write, err := p.startLeaseTx(j, choice)
	if err != nil {
		return nil, err
	}
	if err := p.recordLeaseTx(j, choice, write); err != nil {
		return nil, err
	}
	return p.leaseGrantTx(j, choice, write)
}

// startLeaseTx names the lease and branch and resolves its efforts before
// the job's lease update.
func (p *leasePass) startLeaseTx(j *jobRow, choice *leaseChoice) (*leaseWrite, error) {
	e, tx := p.e, p.tx
	agent, agentHarness := choice.chosen.id, choice.chosen.harness
	leaseID, err := e.cfg.NewLeaseID(p.owner)
	if err != nil {
		return nil, err
	}
	// The branch a job works on is the engine's to name (§5.1), and
	// it is named once: the first lease computes it and the column
	// keeps it, so a re-lease after a lost lease works on the same
	// branch as the lease before it.
	jobBranch := j.Branch
	if jobBranch == "" {
		jobBranch, err = jobBranchTx(tx, j)
		if err != nil {
			return nil, err
		}
	}
	foremanEffort := ""
	if j.Kind == KindForeman {
		// The project's chosen foreman effort rides a foreman turn's
		// grant, and overrides the runner agent's own for the turn. The
		// level was validated for the project's harness, so it rides only
		// when that is the harness the turn runs on: a turn queued before
		// a switch to another harness keeps its agent's own effort.
		var projectHarness, projectEffort string
		if err := tx.QueryRow("SELECT foreman_harness, foreman_effort FROM projects WHERE id = ?", j.ProjectID).Scan(&projectHarness, &projectEffort); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read the foreman effort of project %d: %w", j.ProjectID, err)
		}
		runsOn := agentHarness
		if runsOn == "" {
			runsOn = j.Harness // no agent recorded: the job's own constraint
		}
		if projectHarness == runsOn {
			foremanEffort = projectEffort
		}
	}
	jobEffort := ""
	if agent != 0 {
		if err := tx.QueryRow("SELECT effort FROM agents WHERE id = ?", agent).Scan(&jobEffort); err != nil {
			return nil, fmt.Errorf("read the effort of agent %d: %w", agent, err)
		}
	}
	effort := ""
	if j.TaskID != 0 && j.Kind != KindLand {
		taskEffort, err := jobEffortTx(tx, e.cfg.Review, j)
		if err != nil {
			return nil, err
		}
		// The task's effective effort (its own, or the escalation
		// ladder's step, §8; a review's own, §7), then the agent's own (already in its
		// harness's vocabulary), then medium: the default is resolved
		// in brigada's levels before the harness maps them, so a
		// harness without that control gets nothing.
		effort = adapter.EffortForHarness(agentHarness, taskEffort)
		if effort == "" {
			effort = jobEffort
		}
		if effort == "" && taskEffort == "" {
			effort = adapter.EffortForHarness(agentHarness, defaultTaskEffort)
		}
		jobEffort = effort
	} else if j.Kind == KindPlanReview {
		// A plan review (§6.2) runs at the project's
		// plan_review.effort, mapped for the harness as any task
		// effort is; medium when the project set none.
		if settings, serr := projectApprovalTx(tx, j.ProjectID); serr != nil {
			return nil, serr
		} else if effort = adapter.EffortForHarness(agentHarness, planReviewOf(&e.cfg, settings).Effort); effort != "" {
			jobEffort = effort
		}
	} else if j.Kind == KindForeman && foremanEffort != "" {
		jobEffort = foremanEffort
	}
	return &leaseWrite{
		leaseID:       leaseID,
		expires:       p.now.Add(e.cfg.LeaseTTL),
		jobBranch:     jobBranch,
		foremanEffort: foremanEffort,
		effort:        effort,
		jobEffort:     jobEffort,
	}, nil
}

// recordLeaseTx writes the lease, its session and token state, and the
// lease and agent events in their original order.
func (p *leasePass) recordLeaseTx(j *jobRow, choice *leaseChoice, write *leaseWrite) error {
	e, tx, now := p.e, p.tx, p.now
	agent := choice.chosen.id
	_, err := tx.Exec(`UPDATE jobs SET status = 'leased', lease_id = ?, lease_owner = ?, lease_expires_at = ?,
		lease_epoch = ?, fence_token = attempts + 1, attempts = attempts + 1, agent_id = ?, effort = ?,
		branch = COALESCE(branch, NULLIF(?, '')),
		first_leased = COALESCE(first_leased, ?), last_leased = ?, queued_at = NULL, last_event = NULL,
		cap_held_at = NULL, cap_held_layer = NULL, cap_held_key = NULL, slot_hold = 0,
		released_by = NULL, released_until = NULL, released_lease = NULL, updated_at = ?
		WHERE id = ?`,
		write.leaseID, p.owner, fmtTime(write.expires), p.epoch, nullIfZero(agent), write.jobEffort, write.jobBranch, p.nowStr, p.nowStr, p.nowStr, j.ID)
	if err != nil {
		return fmt.Errorf("lease job %d: %w", j.ID, err)
	}
	// A work or fix job's lease delivers the task's pending note (§6.2)
	// and records what it really carried as given notes.
	if err := clearDeliveredNoteTx(tx, j, j.FirstLeased == "", now); err != nil {
		return err
	}
	p.usage.Add(choice.cjob.Runner, choice.cjob.Account, choice.cjob.Model, choice.cjob.Plan)
	if usesKeySession(j) {
		// The session now sits on this runner: later session jobs on
		// the key are invisible to the others (§8).
		if err := upsertSessionTx(tx, j.Key, p.owner, "", now); err != nil {
			return err
		}
	}
	// A foreman turn's lease mints its scoped token (§12.1): the
	// secret rides the grant, and only its hash the store.
	if j.Kind == KindForeman {
		// The session generation this lease runs under: the completion
		// writes its session id back only while it is still current.
		if _, err := tx.Exec("UPDATE jobs SET session_gen = COALESCE((SELECT foreman_session_gen FROM projects WHERE id = ?), 0) WHERE id = ?",
			j.ProjectID, j.ID); err != nil {
			return fmt.Errorf("stamp the session generation of job %d: %w", j.ID, err)
		}
		secret, err := e.mintLeaseTokenTx(tx, j, write.leaseID, write.expires, now)
		if err != nil {
			return err
		}
		write.foremanToken = secret
	}
	// A task job's lease stamps the task's session generation (§5.1):
	// its restarts so far, the same count that names the attempt's
	// branch (jobBranchTx), so every job of one attempt — the work
	// job, the fix rounds resuming its session, its reviews — runs
	// under one generation and a restart moves it. Stamped at lease,
	// never at submit: the generation is a property of the attempt
	// the lease joins, and a queued job of the old attempt that a
	// restart replaced never leases again.
	if j.TaskID != 0 {
		if err := tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1", j.TaskID).
			Scan(&write.sessionGen); err != nil {
			return fmt.Errorf("count the restarts of task %d: %w", j.TaskID, err)
		}
		if _, err := tx.Exec("UPDATE jobs SET session_gen = ? WHERE id = ?", write.sessionGen, j.ID); err != nil {
			return fmt.Errorf("stamp the session generation of job %d: %w", j.ID, err)
		}
	}
	leased := eventPayload{Lease: leasePrefix(write.leaseID), Owner: p.owner, Attempt: j.Attempts + 1}
	if j.TaskID != 0 {
		var grants string
		if err := tx.QueryRow("SELECT tool_grants FROM tasks WHERE id = ?", j.TaskID).Scan(&grants); err != nil {
			return fmt.Errorf("read the tool grants of task %d: %w", j.TaskID, err)
		}
		leased.ToolGrants = parseTaskToolGrants(grants)
	}
	if j.PromptMeta != "" {
		var meta promptMeta
		if err := json.Unmarshal([]byte(j.PromptMeta), &meta); err == nil {
			leased.Prompt = &meta
		}
	}
	// A worker job's lease grant carries the permission patterns the
	// task grants its worker (§6.1), the same list the lease event
	// records. A review runs under the reviewer's own scope and a
	// landing under the runner's, so neither grant carries them.
	if j.Kind == KindWork || j.Kind == KindFix {
		write.toolGrants = leased.ToolGrants
		// A retro's work and fix grants carry its listed files (§14.3).
		if write.retroFiles, err = retroFilesTx(tx, j.TaskID); err != nil {
			return err
		}
	}
	if _, err := appendEventTx(tx, evJobLeased, j.ProjectID, j.TaskID, j.ID, leased, now); err != nil {
		return err
	}
	// The placement kind (issue #126), computed at the pick and never
	// earlier: how the chosen reviewer relates to the review's author.
	// The pick event records it and the grant's prompt states it. An
	// agent-less lease names no reviewer, so nothing is placed.
	if agent != 0 && (j.Kind == KindReview || j.Kind == KindPlanReview) {
		if write.placement, err = reviewPlacementKindTx(tx, j, agent); err != nil {
			return err
		}
	}
	if err := p.recordAgentPickedTx(j, choice, write.placement); err != nil {
		return err
	}
	// The task leaves ready while one of its jobs is leased (§6.1);
	// a task already past ready keeps the state it reached.
	if j.TaskID != 0 {
		if err := taskRunningTx(tx, j, now); err != nil {
			return err
		}
	}
	return nil
}

// recordAgentPickedTx records why the placement picked this agent.
func (p *leasePass) recordAgentPickedTx(j *jobRow, choice *leaseChoice, placement string) error {
	agent := choice.chosen.id
	if agent == 0 || j.Kind == KindForeman {
		return nil
	}
	// Why this agent (§8): plain log, no inbox row and no wake. The
	// agents ranked above the pick were passed over for cap room and
	// are named, every candidate's weight and draw is recorded, and
	// the agents the placement dropped are listed with the reason.
	chosen := choice.chosen
	weight := chosen.weight
	payload := eventPayload{Agent: agent, Score: chosen.score, Pick: pickPinned, Weight: &weight,
		TierAsked: chosen.tierAsked, TierServed: chosen.tierServed,
		Pin: j.RequireAgent, Session: j.Mode == ModeSession,
		ExcludeAgents: j.ExcludeAgents, Removed: choice.removed}
	if j.Kind == KindReview || j.Kind == KindPlanReview {
		payload.FamilyPolicy = p.e.cfg.Review.Family
	}
	if j.Kind == KindReview && j.Mode == ModeSession {
		payload.Pick = pickResumed // a re-review's agent is the previous review's (§7)
	}
	if j.RequireAgent == 0 {
		payload.Pick, payload.Draw = pickSampled, chosen.draw
		payload.Candidates = make([]Ranked, 0, len(choice.cands))
		for _, c := range choice.cands {
			if c.rank < chosen.rank {
				payload.PassedOver = append(payload.PassedOver, c.id)
			}
			payload.Candidates = append(payload.Candidates, Ranked{Agent: c.id, Weight: c.weight, Draw: c.draw})
		}
	}
	payload.Placement = placement
	// The family-preference fallback (§7): under prefer a review
	// that landed on a same-family reviewer or the author's own
	// agent fell back from the preferred cross-family group.
	if (j.Kind == KindReview || j.Kind == KindPlanReview) && familyPrefer(p.e.cfg.Review.Family) &&
		(placement == placeSameFamily || placement == placeSameAgent) {
		payload.Fallback = placement
	}
	if _, err := appendEventTx(p.tx, evJobAgentPicked, j.ProjectID, j.TaskID, j.ID, payload, p.now); err != nil {
		return err
	}
	return nil
}
