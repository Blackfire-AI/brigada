package engine

import (
	"fmt"
	"slices"

	"github.com/Blackfire-AI/brigada/internal/caps"
)

// leasePlacement is one candidate's placement before its capacity gate.
type leasePlacement struct {
	cands   []agentCand
	removed []Removed
}

// leaseChoice is the one candidate and agent a poll leases. chosen points
// into cands, whose records the agent-picked event reads.
type leaseChoice struct {
	cands   []agentCand
	removed []Removed
	chosen  *agentCand
	cjob    caps.Job
}

// evaluateCandidateTx returns the candidate to lease, a skip, or the error
// that ends the whole call. A skip is never an error and an SQL error is
// never a skip.
func (p *leasePass) evaluateCandidateTx(j *jobRow) (*leaseChoice, bool, error) {
	skip, err := p.candidateGatesTx(j)
	if err != nil || skip {
		return nil, skip, err
	}
	placement, skip, err := p.candidatePlacementTx(j)
	if err != nil || skip {
		return nil, skip, err
	}
	return p.capGateTx(j, placement)
}

// candidateGatesTx applies the job gates that precede harness and agent
// placement, including their failures, cancellations and holds.
func (p *leasePass) candidateGatesTx(j *jobRow) (bool, error) {
	e, tx, now := p.e, p.tx, p.now
	if err := activeProjectTx(tx, j.ProjectID); err != nil {
		return false, err
	}
	// The pause's one exception (§8.3): a foreman turn a user message
	// waits on still leases — delivered to it, or pending behind the
	// turn the pause holds queued, which would otherwise trap the
	// message behind a turn that never runs. The user asking in
	// person is not what a pause holds: this turn goes, and its
	// completion wakes the turn that carries the message.
	if p.pausedEngine || p.pausedProjects[j.ProjectID] {
		if j.Kind != KindForeman {
			return true, nil
		}
		carries, err := foremanTurnCarriesUserTx(tx, j)
		if err != nil {
			return false, err
		}
		if !carries {
			return true, nil
		}
	}
	// A job that lost its runner MaxAttempts times fails here rather
	// than being offered again — at lease time, not in the sweep, so
	// a heartbeat can still revive a healthy third lease (§3). This
	// only fires when some runner asks for work; until then the job
	// simply sits queued, and the queue TTL — not this rule — is
	// what frees its key.
	if e.cfg.MaxAttempts > 0 && j.Attempts >= int64(e.cfg.MaxAttempts) {
		if err := p.failAttemptsTx(j); err != nil {
			return false, err
		}
		return true, nil
	}
	// A release job whose release moved on without it (§7.1) is ended
	// here and the walk goes on: its grant could only fail, and an error
	// would fail the poll for every project.
	if j.Kind == KindRelease {
		skip, err := p.releaseCandidateTx(j)
		if err != nil || skip {
			return skip, err
		}
	}
	// A task's pre-squash landing never leases on a stale base (issue
	// #124, #205): a dependency rebuilt while the land job sat queued —
	// a land_ready re-check, a not-ready retry, any landing the sweep
	// found live — leaves the job naming the old round, so the lease
	// refuses it and parks the task, as the land rule would.
	if j.Kind == KindLand {
		refused, err := e.refuseStaleLandTx(tx, j, now)
		if err != nil {
			return false, err
		}
		if refused {
			return true, nil
		}
	}
	// The land-target sync (§7.1): a sync leases only once no landing
	// of the project is in flight; a landing or a task leasing the
	// target as a base queues behind the one pending sync (the mirror
	// rule), and the hold keeps the queue TTL from timing out the
	// leases waiting on it.
	if j.Kind == KindSync {
		skip, err := p.syncCandidateTx(j)
		if err != nil || skip {
			return skip, err
		}
	}
	if j.Kind == KindLand {
		held, err := e.landLeaseHeldTx(tx, j, now)
		if err != nil {
			return false, err
		}
		if held {
			return true, nil
		}
	}
	if j.Kind == KindWork || j.Kind == KindFix {
		held, err := e.baseLeaseHeldTx(tx, j, now)
		if err != nil {
			return false, err
		}
		if held {
			return true, nil
		}
	}
	return false, nil
}

// failAttemptsTx fails a queued job whose runner-loss budget is spent.
func (p *leasePass) failAttemptsTx(j *jobRow) error {
	e, tx, now := p.e, p.tx, p.now
	reason := fmt.Sprintf("runner lost %d times", e.cfg.MaxAttempts)
	if err := failJobTx(tx, j.ID, reason, 0, now, now); err != nil {
		return err
	}
	if _, err := appendEventTx(tx, evJobAttemptsExceeded, j.ProjectID, j.TaskID, j.ID,
		eventPayload{Status: statusFailed, Reason: reason}, now); err != nil {
		return err
	}
	if err := e.foremanFinishedTx(tx, j, statusFailed, now); err != nil {
		return err
	}
	if j.Kind == KindPlanReview {
		// A plan review that kept losing its runner (§6.2) never
		// gives a verdict: the plan proceeds as approve would take
		// it, as a capped or never-taken review does, instead of
		// waiting in reviewing with no live job.
		if err := e.planReviewUnrunnableTx(tx, j.ProjectID, planReviewOfJobTx(j), reason, now); err != nil {
			return err
		}
	}
	if j.TaskID != 0 {
		if err := e.taskAfterCompletionTx(tx, j, Completion{Error: reason, ErrorKind: "runner_lost"}, now); err != nil {
			return err
		}
	}
	return nil
}

// releaseCandidateTx ends an obsolete release and re-reads its gates.
func (p *leasePass) releaseCandidateTx(j *jobRow) (bool, error) {
	e, tx, now := p.e, p.tx, p.now
	dead, err := releaseJobDeadTx(tx, j)
	if err != nil {
		return false, err
	}
	if dead != "" {
		if _, err := e.cancelTx(tx, j, dead, now); err != nil {
			return false, err
		}
		return true, nil
	}
	// The gate is read again before each push attempt (§7.1).
	refused, err := e.refuseReleasePushTx(tx, j, now)
	if err != nil {
		return false, err
	}
	if !refused {
		// So is the after_release command, which the grant carries.
		if refused, err = e.refuseReleaseAfterTx(tx, j, now); err != nil {
			return false, err
		}
	}
	return refused, nil
}

// syncCandidateTx cancels an unwanted sync or holds one behind a landing.
func (p *leasePass) syncCandidateTx(j *jobRow) (bool, error) {
	e, tx, now := p.e, p.tx, p.now
	// A sync nobody wants any more ends here, for its grant would
	// fail the whole poll (§7.1).
	wanted, _, _, err := syncTargetTx(tx, j.ProjectID)
	if err != nil {
		return false, err
	}
	if !wanted {
		if _, err := e.cancelTx(tx, j, syncUnwantedReason, now); err != nil {
			return false, err
		}
		return true, nil
	}
	leasable, err := syncLeasableTx(tx, j.ProjectID)
	if err != nil {
		return false, err
	}
	if !leasable {
		if err := holdForSyncTx(tx, j, now); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// candidatePlacementTx resolves the candidate's harness, offer and agent
// rules. Unmet placement skips it without stamping a capacity hold.
func (p *leasePass) candidatePlacementTx(j *jobRow) (*leasePlacement, bool, error) {
	e, tx := p.e, p.tx
	// The harness the job is placed on: a foreman turn's is resolved
	// from its pair (a turn submitted without a harness runs on the
	// project's), and a turn with no whole pair is held — no poll takes
	// it, and none reserves capacity for it.
	jobHarness := j.Harness
	if j.Kind == KindForeman {
		pair, err := foremanPairTx(tx, j)
		if err != nil {
			return nil, false, err
		}
		if !pair.ok() {
			return nil, true, nil
		}
		jobHarness = pair.harness
	}
	if jobHarness != "" && !slices.Contains(p.harnesses, jobHarness) {
		return nil, true, nil
	}
	if !labelsCover(p.labels, jobLabels(j)) {
		return nil, true, nil
	}
	// A retro's jobs go only to a runner that advertises retro
	// (§14.3); with none registered the sweep holds them
	// (holdNoRetroTx).
	if needs, err := jobNeedsRetroTx(tx, j); err != nil {
		return nil, false, err
	} else if needs {
		if p.ownerRetro == nil {
			ok, err := runnerAdvertisesTx(tx, p.owner, CapabilityRetro)
			if err != nil {
				return nil, false, err
			}
			p.ownerRetro = &ok
		}
		if !*p.ownerRetro {
			return nil, true, nil
		}
	}
	// A release job goes only to a runner that knows the kind (§7.1).
	if j.Kind == KindRelease {
		if ok, err := runnerAdvertisesTx(tx, p.owner, CapabilityRelease); err != nil {
			return nil, false, err
		} else if !ok {
			return nil, true, nil
		}
	}
	// A job this owner released goes to other runners first; the
	// exclusion lapses so a lone runner can retry (§12.3).
	if j.ReleasedBy == p.owner && j.ReleasedUntil != "" && j.ReleasedUntil > p.nowStr {
		return nil, true, nil
	}
	if usesKeySession(j) {
		free, err := affinityFreeTx(tx, j, p.owner)
		if err != nil {
			return nil, false, err
		}
		if !free {
			return nil, true, nil
		}
	}

	var cands []agentCand
	var removed []Removed
	if j.Kind == KindLand || j.Kind == KindSweep || j.Kind == KindSync || j.Kind == KindRelease {
		// Land, sweep, sync and release jobs have no worker and no agent: the
		// label check above is the whole placement, and the runner
		// records no agent.
		cands = []agentCand{{}}
	} else {
		var err error
		cands, removed, err = leaseAgentsTx(tx, &e.cfg, e.cfg.Rand, p.owner, j, p.nowStr)
		if err != nil {
			return nil, false, err
		}
		// The agent rules (§3, §7, §8): a job that excludes a family or
		// an agent needs one of this runner's agents that passes the
		// exclusions, review-capable; a job that requires an agent — a
		// fix round on the author's session — needs that one. The
		// review family rule follows review.family (issue #126):
		// require keeps the cross-family-only rule, and under prefer
		// the family steps may hand the job to this runner's same-family
		// agent or the author's own when no agent of another family is
		// available anywhere. A runner with none — no agents at all,
		// only agents the placement passes over, no agent that
		// takes the job's class, or none ready and out of cooling — does
		// not get the job. That is an unmet placement, not a cap hold:
		// nothing is stamped, and the queue TTL measures the job's wait
		// like any other's. A runner with no agents at all is the
		// exception, and only for a job that carries no placement of its
		// own: it leases with nothing recorded, as before — a class
		// filter over an empty advertisement would leave such a runner
		// nothing ever.
		if len(cands) == 0 {
			// A foreman turn is placed on its pair: a runner with no agent
			// for it, agentless included, does not get it.
			becauseplaced := j.Kind == KindForeman || j.ExcludeFamily != "" || len(j.ExcludeAgents) != 0 || j.RequireAgent != 0
			if !becauseplaced && j.Kind == KindReview {
				author, err := reviewAuthorTx(tx, j)
				if err != nil {
					return nil, false, err
				}
				becauseplaced = author != 0
			}
			if !becauseplaced {
				var has bool
				var err error
				if has, err = runnerHasAgentsTx(tx, p.owner); err != nil {
					return nil, false, err
				}
				becauseplaced = has
			}
			if becauseplaced {
				return nil, true, nil
			}
			cands = []agentCand{{}} // no agent recorded
		}
	}
	return &leasePlacement{cands: cands, removed: removed}, false, nil
}

// capGateTx takes the first agent with room, or stamps the first agent's
// hold and reserves a held foreman turn's layer for the rest of the poll.
func (p *leasePass) capGateTx(j *jobRow, placement *leasePlacement) (*leaseChoice, bool, error) {
	e, tx := p.e, p.tx
	// The rank choice (§8): the candidates come sampled and ordered by
	// leaseAgentsTx, within the served tier, so a weaker record keeps
	// getting picked now and then and a costly agent less often.
	walk := placement.cands
	// The cap gate (§8.1): the job starts only if every layer on its
	// path has room. The walk takes the first agent in rank order
	// whose path has room, so a full account does not hold the job
	// while a lower-ranked agent has room. A full layer on every
	// agent holds the job in place — it stays queued and the loop
	// moves on, so a later job on a layer with room can still be
	// leased — and the hold, stamped on the job from the first agent
	// walked, is what keeps the queue TTL from failing it (§8.1).
	// What a held turn reserved, a task job may not take in the same
	// call (§8.1): it waits like any held job.
	var chosen *agentCand
	var cjob, holdJob caps.Job
	var holdLayer string
	var holdByRoom bool
	for i := range walk {
		c := &walk[i]
		cj, err := capsJobTx(tx, p.owner, c.id, p.advertised, j, e.cfg.Caps)
		if err != nil {
			return nil, false, err
		}
		layer, byRoom := "", false
		if room, l := caps.Room(e.cfg.Caps, p.usage, cj); !room {
			layer, byRoom = l, true
		} else if j.Kind != KindForeman {
			layer, _ = p.reserved.layer(cj)
		}
		if layer == "" {
			chosen, cjob = c, cj
			break
		}
		if i == 0 {
			holdJob, holdLayer, holdByRoom = cj, layer, byRoom
		}
	}
	if chosen == nil {
		if err := holdAtCapTx(tx, j, holdJob, holdLayer, p.now); err != nil {
			return nil, false, err
		}
		// A held turn reserves the layer it waits on for the rest
		// of this call: the next slot that frees there goes to it,
		// not to a task job leasing behind it in the same poll.
		if holdByRoom && j.Kind == KindForeman {
			p.reserved.reserve(holdLayer, holdJob.Account)
		}
		return nil, true, nil
	}
	return &leaseChoice{cands: placement.cands, removed: placement.removed, chosen: chosen, cjob: cjob}, false, nil
}
