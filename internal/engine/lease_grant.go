package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// leaseGrantTx builds the grant after the shared lease write. The four
// kinds with their own builders keep those builders and their call order.
func (p *leasePass) leaseGrantTx(j *jobRow, choice *leaseChoice, write *leaseWrite) (*LeaseGrant, error) {
	e, tx := p.e, p.tx
	if j.Kind == KindLand {
		// A land grant carries no worker, agent or session; the target
		// branch, the task's result branch and the project's default
		// check are all the runner needs (§7.1).
		return e.landLeaseGrantTx(tx, j, p.owner, write.leaseID, write.expires)
	}
	if j.Kind == KindSweep {
		return e.sweepLeaseGrantTx(tx, j, p.owner, write.leaseID, write.expires)
	}
	if j.Kind == KindSync {
		return e.syncLeaseGrantTx(tx, j, p.owner, write.leaseID, write.expires)
	}
	if j.Kind == KindRelease {
		return e.releaseLeaseGrantTx(tx, j, p.owner, write.leaseID, write.expires)
	}
	return p.workerLeaseGrantTx(j, choice, write)
}

// workerLeaseGrantTx reads the workspace, cap, permission and session
// fields of a grant without a kind-specific builder.
func (p *leasePass) workerLeaseGrantTx(j *jobRow, choice *leaseChoice, write *leaseWrite) (*LeaseGrant, error) {
	e, tx := p.e, p.tx
	agent := choice.chosen.id
	agentHarness := choice.chosen.harness
	repo, baseRef, checkCmd, branch, err := taskInfoTx(tx, j)
	if err != nil {
		return nil, err
	}
	// A foreman turn and a plan review read the land target, not the
	// default branch (issue #122): what landed there is what they
	// must see. The grant carries the default branch too, so the
	// prompt can name both.
	defaultBranch := ""
	if j.TaskID == 0 && (j.Kind == KindForeman || j.Kind == KindPlanReview) {
		defaultBranch = baseRef
		if baseRef, err = effectiveLandTargetTx(tx, j.ProjectID, defaultBranch); err != nil {
			return nil, err
		}
	}
	reviewBranch := ""
	if j.Kind == KindReview {
		// The review reads the task's result branch (§7) and runs no
		// check: the task's check already spoke, at the work round
		// this review judges, so the grant carries the branch alone.
		reviewBranch = branch
		checkCmd = ""
		if j.TaskID == 0 {
			// A standalone review has no task to hold any of it: the
			// project gives the repo and the default branch, the job
			// itself the branch it reads. Its diff base is the
			// effective land target (§6.3), the base ReviewBranch read
			// the trailers against and composed the prompt with; the
			// default branch rides beside it as a foreman turn's does.
			repo, defaultBranch, err = standaloneReviewInfoTx(tx, j)
			if err != nil {
				return nil, err
			}
			if baseRef, err = effectiveLandTargetTx(tx, j.ProjectID, defaultBranch); err != nil {
				return nil, err
			}
			reviewBranch = j.Branch
		}
		// A review names no branch of its own: it reads one.
		write.jobBranch = ""
	}
	// The environment step (§5.7): the task's recorded setup, for a
	// work, fix or review job alike; a task-less review has no
	// record, so the project's setting stands. A foreman turn has
	// none.
	var setup *SetupSpec
	var extraRepos []ExtraRepo
	switch {
	case j.TaskID != 0:
		if setup, err = taskSetupTx(tx, j.TaskID); err != nil {
			return nil, err
		}
		if extraRepos, err = taskExtraReposTx(tx, j.TaskID); err != nil {
			return nil, err
		}
	case j.Kind == KindReview || j.Kind == KindPlanReview:
		if setup, err = projectSetupTx(tx, j.ProjectID); err != nil {
			return nil, err
		}
		def, err := projectExtraReposTx(tx, j.ProjectID)
		if err != nil {
			return nil, err
		}
		extraRepos = def.repos
	}
	checkTimeout := 0
	if checkTimeout, err = projectCheckTimeoutTx(tx, j.ProjectID); err != nil {
		return nil, err
	}
	checkMaxParallel := 0
	if checkMaxParallel, err = projectCheckMaxParallelTx(tx, j.ProjectID); err != nil {
		return nil, err
	}
	timeCap := e.classCap(j.Kind)
	if carriesCapParts(j.Kind) {
		// The job's hard cap is fixed here (§5.6), from the very values
		// the grant hands the runner, so a later change of the settings
		// leaves this lease's alone. Every lease writes it, NULL too: the
		// lease before may have carried what this one does not.
		parts, err := e.leaseCapParts(j.Kind, timeCap, setup, checkCmd, checkTimeout)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec("UPDATE jobs SET hard_cap_parts = ? WHERE id = ?", parts, j.ID); err != nil {
			return nil, fmt.Errorf("fix the hard cap of job %d: %w", j.ID, err)
		}
	}
	permission := ""
	if agent != 0 && j.Kind != KindForeman {
		if err := tx.QueryRow("SELECT permission FROM agents WHERE id = ?", agent).Scan(&permission); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read the permission of agent %d: %w", agent, err)
		}
	}
	if agentHarness == "claude" && (j.Kind == KindWork || j.Kind == KindFix) {
		// worker_tools, the project's deprecated alias of permission=
		// (§5.2), still scopes the project's claude code workers: set,
		// it stands in for the agent's own value, as it replaced the
		// worker's default scope before permission= existed.
		workerTools, err := projectWorkerToolsTx(tx, j.ProjectID)
		if err != nil {
			return nil, err
		}
		if workerTools != "" {
			permission = workerTools
		}
	}
	resume, reviewSince, freshPrompt := "", "", ""
	var freshErr error
	if j.Kind == KindReview && j.Mode == ModeSession && j.TaskID != 0 {
		// A re-review (§7) resumes the session of the review it answers,
		// not the key's, which is the author's; the runner shows it the
		// fix round alone, since the head that review judged.
		if resume, reviewSince, err = reReviewLeaseTx(tx, j); err != nil {
			return nil, err
		}
	} else if j.Mode == ModeSession {
		// What the key's last run ended on, if it left a session id
		// behind (§4.2); empty for the key's first session job.
		var sid sql.NullString
		if err := tx.QueryRow("SELECT harness_session_id FROM sessions WHERE key = ?", j.Key).Scan(&sid); err == nil && sid.Valid {
			resume = sid.String
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read the session of %s: %w", j.Key, err)
		}
		// A session id belongs to one harness's CLI: a foreman turn
		// that runs on another harness than the project's current one
		// (a turn queued before a switch) starts fresh, never resuming
		// the session of the harness the project now runs.
		if resume != "" && j.Kind == KindForeman {
			var projectHarness string
			if err := tx.QueryRow("SELECT foreman_harness FROM projects WHERE id = ?", j.ProjectID).Scan(&projectHarness); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("read the foreman of project %d: %w", j.ProjectID, err)
			}
			if projectHarness != agentHarness {
				resume = ""
			}
		}
		if resume != "" && j.Kind == KindForeman {
			var inbox ForemanInbox
			if inbox, freshErr = deliveredForemanInboxTx(tx, j.ProjectID, j.ID); freshErr == nil && !inbox.Empty() {
				if freshPrompt, freshErr = e.freshForemanPromptTx(tx, j.ProjectID, inbox, p.now); freshErr == nil {
					freshPrompt = prompt.WithPlacement(freshPrompt, write.placement)
				}
			}
		}
	}
	agentAdapter, agentModel := "", ""
	if agent != 0 {
		agentAdapter, agentModel = choice.chosen.adapter, choice.chosen.model
	}
	return &LeaseGrant{
		JobID:          j.ID,
		LeaseOwner:     p.owner,
		ProjectID:      j.ProjectID,
		TaskID:         j.TaskID,
		Kind:           j.Kind,
		Mode:           j.Mode,
		Key:            j.Key,
		Prompt:         prompt.WithPlacement(j.Prompt, write.placement),
		LeaseID:        write.leaseID,
		LeaseExpiresAt: write.expires,
		ForemanToken:   write.foremanToken,
		TimeCap:        timeCap,

		Effort:              write.effort,
		ForemanEffort:       write.foremanEffort,
		Harness:             j.Harness,
		Agent:               agentHarness,
		AgentAdapter:        agentAdapter,
		AgentModel:          agentModel,
		RepoURL:             repo,
		BaseRef:             baseRef,
		DefaultBranch:       defaultBranch,
		CheckCmd:            checkCmd,
		Permission:          permission,
		ToolGrants:          write.toolGrants,
		RetroFiles:          write.retroFiles,
		Setup:               setup,
		CheckTimeoutMinutes: checkTimeout,
		CheckMaxParallel:    checkMaxParallel,
		ExtraRepos:          extraRepos,
		ReviewBranch:        reviewBranch,
		ReviewSince:         reviewSince,
		SeedBranch:          j.SeedBranch,
		ConflictRef:         j.ConflictRef,
		IsAnswer:            j.IsAnswer,
		AnswerMergeAborted:  j.AnswerMergeAborted,
		Branch:              write.jobBranch,
		Attempt:             j.Attempts + 1,
		ResumeSessionID:     resume,
		FreshPrompt:         freshPrompt,
		FreshErr:            freshErr,
		SessionGen:          write.sessionGen,
	}, nil
}
