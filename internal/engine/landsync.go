package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// The land-target sync (§7.1): a land target set off the default branch
// falls behind it whenever commits reach the default branch outside
// brigada. The sync keeps it current — a land job of its own, no task
// and no result branch, one per project at a time, leased by a runner
// like any landing. It runs at the two moments the target is consumed
// (before a landing's squash, before a task leases the target as a
// base); the engine holds those leases behind the one pending sync, and
// the mirror rule holds every landing and base lease while a sync is
// running, conflicting or waiting at the gate. The standing record lives
// in land_syncs (migration 0084); the job itself is task-less, on the
// key sync:<project>, so it belongs to no plan and never holds one open.

// syncKey is the one-live-job-per-key queue of a project's sync (§7.1).
func syncKey(project int64) string { return fmt.Sprintf("sync:%d", project) }

// The sync's outcomes (§7.1): current — the target holds every default
// commit, nothing merged or pushed; merged — a true merge commit was
// made and its push state recorded; conflict — the merge conflicts and
// the gate holds until the user resolves it by hand; behind stack — a
// waiting push stack blocks the merge, so the sync queues behind it.
const (
	syncOutcomeCurrent = "current"
	syncOutcomeMerged  = "merged"
	// syncOutcomeFastForwarded: the target's head was in the default
	// branch, so the sync took the default head itself, no merge commit;
	// its push state is recorded as a merge's is.
	syncOutcomeFastForwarded = "fast_forwarded"
	syncOutcomeConflict      = "conflict"
	syncOutcomeBehindStack   = "behind stack"
)

// The land_syncs states (§7.1): current opens the gate; waiting and
// conflict hold it (a merge at the push gate, or a conflicting one);
// behind_stack is the one exception — the sync merges nothing while a
// stack of landings waits, so landings and waves lease on the standing
// record. A sync whose own merge is what waits on the ref stays waiting.
const (
	syncStateCurrent     = "current"
	syncStateWaiting     = "waiting"
	syncStateConflict    = "conflict"
	syncStateBehindStack = "behind_stack"
)

// syncRecord is the payload a sync job's completion carries (§7.1): the
// outcome, both branches and the heads the attempt read, the count of
// default commits the target lacks, and — for a merge — the commit, its
// push state and the hand push under gate_push never, or the conflicting
// files. The engine fills the branches from the project's own setting;
// the runner reports the heads, the count and the merge.
type syncRecord struct {
	Outcome       string   `json:"outcome"`
	DefaultHead   string   `json:"default_head,omitempty"`
	TargetHead    string   `json:"target_head,omitempty"`
	Behind        int      `json:"behind,omitempty"`
	MergeCommit   string   `json:"merge_commit,omitempty"`
	Pushed        string   `json:"pushed,omitempty"` // 'pushed', 'waiting' or 'local' for a merge
	PushCmd       string   `json:"push_cmd,omitempty"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	// WaitingHead names the waiting ref's head on a behind-stack report.
	WaitingHead string `json:"waiting_head,omitempty"`
}

// syncUnwantedReason ends a queued sync whose project has no land target
// off its default branch any more (§7.1).
const syncUnwantedReason = "the project has no land target off its default branch"

// syncPayload is the stored form of a sync job's push-phase mark and
// branch names. The job has no task row; its prompt field carries this
// internal record instead of a worker prompt, as a sweep job carries its
// deletable set. Push marks the job `brigada push approve` queues to push
// a recorded merge — no new merge (§7.1). Target and Default are the land
// target and the default branch the job's last lease named, empty before
// the first lease and on a job an earlier version leased.
type syncPayload struct {
	Push    bool   `json:"push,omitempty"`
	Target  string `json:"target,omitempty"`
	Default string `json:"default,omitempty"`
}

// landSyncRow is one land_syncs row as the engine reads it (§7.1): the
// sync's standing record, the gate the mirror rule and the needs-you
// queue read.
type landSyncRow struct {
	ProjectID     int64
	State         string
	Behind        int
	DefaultBranch string
	TargetBranch  string
	DefaultHead   string
	TargetHead    string
	MergeCommit   string
	Pushed        string
	PushCmd       string
	ConflictFiles []string
}

// landSyncTx reads the project's sync record; nil, nil when it has none.
func landSyncTx(tx *sql.Tx, project int64) (*landSyncRow, error) {
	r := &landSyncRow{ProjectID: project}
	var files string
	err := tx.QueryRow(`SELECT state, behind, default_branch, target_branch, default_head, target_head,
		merge_commit, pushed, push_cmd, conflict_files FROM land_syncs WHERE project_id = ?`, project).
		Scan(&r.State, &r.Behind, &r.DefaultBranch, &r.TargetBranch, &r.DefaultHead, &r.TargetHead,
			&r.MergeCommit, &r.Pushed, &r.PushCmd, &files)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the sync of project %d: %w", project, err)
	}
	if files != "" {
		_ = json.Unmarshal([]byte(files), &r.ConflictFiles)
	}
	return r, nil
}

// writeLandSyncTx records the project's sync outcome, replacing any
// earlier record (§7.1).
func writeLandSyncTx(tx *sql.Tx, r *landSyncRow, now time.Time) error {
	files := r.ConflictFiles
	if files == nil {
		files = []string{}
	}
	b, err := json.Marshal(files)
	if err != nil {
		return fmt.Errorf("encode the sync conflict files of project %d: %w", r.ProjectID, err)
	}
	if _, err := tx.Exec(`INSERT INTO land_syncs (project_id, state, behind, default_branch, target_branch,
		default_head, target_head, merge_commit, pushed, push_cmd, conflict_files, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id) DO UPDATE SET state = excluded.state, behind = excluded.behind,
			default_branch = excluded.default_branch, target_branch = excluded.target_branch,
			default_head = excluded.default_head, target_head = excluded.target_head,
			merge_commit = excluded.merge_commit, pushed = excluded.pushed, push_cmd = excluded.push_cmd,
			conflict_files = excluded.conflict_files, updated_at = excluded.updated_at`,
		r.ProjectID, r.State, r.Behind, r.DefaultBranch, r.TargetBranch, r.DefaultHead, r.TargetHead,
		r.MergeCommit, r.Pushed, r.PushCmd, string(b), fmtTime(now)); err != nil {
		return fmt.Errorf("record the sync of project %d: %w", r.ProjectID, err)
	}
	return nil
}

// forgetSyncMergeTx drops the project's sync record (§7.1): a waiting
// merge whose ref went stale, or whose push the target can no longer
// fast-forward to, is forgotten and the re-queued sync settles the
// target anew. No task parks, for the sync has none.
func forgetSyncMergeTx(tx *sql.Tx, project int64) error {
	if _, err := tx.Exec("DELETE FROM land_syncs WHERE project_id = ?", project); err != nil {
		return fmt.Errorf("forget the sync of project %d: %w", project, err)
	}
	return nil
}

// dropSyncForCorrectionTx ends the sync a corrected default branch leaves
// behind (§7.1): the live sync job is cancelled and the sync's record
// goes. The cancel is the fence: whatever an attempt leased before the
// correction ends with, completeTx answers it cancelled before it reads
// the completion, so it never touches the record or the sync that follow.
// The target's waiting ref may hold a merge of the old branch, and then
// it is marked stale, so the next job of the target drops it before it
// stacks: the ref of a recorded merge that waits, and the one a leased
// attempt may have pushed, or still be pushing, whose report the fence
// refuses. Unmarked, that second one would hold the next sync behind a
// stack no landing is on. A leased attempt pushes no merge while landings
// wait on the ref, so there the ref is theirs and keeps its mark as it is.
func (e *Engine) dropSyncForCorrectionTx(tx *sql.Tx, project int64, now time.Time) error {
	rec, err := landSyncTx(tx, project)
	if err != nil {
		return err
	}
	if rec != nil && rec.State == syncStateWaiting {
		if err := e.markStaleLandRefTx(tx, project, rec.TargetBranch, rec.MergeCommit, now); err != nil {
			return err
		}
	}
	live, err := liveJobTx(tx, syncKey(project))
	if err != nil {
		return err
	}
	if live != nil {
		wanted, target, _, err := syncTargetTx(tx, project)
		if err != nil {
			return err
		}
		// An expired lease is back in the queue with its lease id, and its
		// runner may still be at work.
		if wanted && live.LeaseID != "" {
			stack, err := waitingStackTx(tx, project, target)
			if err != nil {
				return err
			}
			if !stack {
				if err := e.markStaleLandRefTx(tx, project, target, "", now); err != nil {
					return err
				}
			}
		}
		if _, err := e.cancelTx(tx, live, "the project's default branch was corrected", now); err != nil {
			return err
		}
	}
	return forgetSyncMergeTx(tx, project)
}

// syncTargetTx reads the project's land target and default branch, and
// reports whether a sync applies (§7.1): only a land target set off the
// default branch can fall behind it. With no land target, or one equal
// to the default branch, the target is the default branch itself and
// nothing syncs.
func syncTargetTx(tx *sql.Tx, project int64) (wanted bool, target, defaultBranch string, err error) {
	if err := tx.QueryRow("SELECT default_branch FROM projects WHERE id = ?", project).Scan(&defaultBranch); err != nil {
		return false, "", "", fmt.Errorf("read the default branch of project %d: %w", project, err)
	}
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return false, "", "", err
	}
	target = s.LandTarget
	if target == "" || target == defaultBranch {
		return false, target, defaultBranch, nil
	}
	return true, target, defaultBranch, nil
}

// syncRecordCountsTx reports whether a sync record of the two recorded
// branches counts (§7.1): only while they are the project's land target and
// default branch, with the target off the default. A record of other branches
// stays as it is, and counts again once the project names them again.
func syncRecordCountsTx(tx *sql.Tx, project int64, recordedTarget, recordedDefault string) (bool, error) {
	wanted, target, defaultBranch, err := syncTargetTx(tx, project)
	return wanted && target == recordedTarget && defaultBranch == recordedDefault, err
}

// maybeQueueSyncTx queues the project's sync (§7.1) when a land target
// off the default is set and no sync is live: the one-live-job-per-key
// rule coalesces a repeat behind the running sync, so a plan's first
// wave, concurrent leases and an amendment's added tasks all wait on
// one sync. A live sync — queued, leased or running — is left alone.
func (e *Engine) maybeQueueSyncTx(tx *sql.Tx, project int64, now time.Time) error {
	wanted, _, _, err := syncTargetTx(tx, project)
	if err != nil || !wanted {
		return err
	}
	if live, err := liveJobTx(tx, syncKey(project)); err != nil {
		return err
	} else if live != nil {
		return nil
	}
	_, err = e.submitTx(tx, SubmitParams{
		Key:       syncKey(project),
		ProjectID: project,
		Kind:      KindSync,
		Mode:      ModeFresh,
		Prompt:    "", // no worker: nothing is composed (§1.4)
		Labels:    []string{"git"},
	}, now)
	return err
}

// maybeQueueSyncForBaseTx queues the project's sync when the task's
// resolved base is the land target (§7.1): the work-queue moment of the
// "before any task leases the target as a base" trigger. A task stacked
// on a dependency's branch consumes no target and queues nothing.
func (e *Engine) maybeQueueSyncForBaseTx(tx *sql.Tx, project, taskID int64, now time.Time) error {
	wanted, target, _, err := syncTargetTx(tx, project)
	if err != nil || !wanted {
		return err
	}
	var base string
	if err := tx.QueryRow("SELECT base_ref FROM tasks WHERE id = ?", taskID).Scan(&base); err != nil {
		return fmt.Errorf("read the base of task %d: %w", taskID, err)
	}
	if base != target {
		return nil
	}
	return e.maybeQueueSyncTx(tx, project, now)
}

// waitingStackTx reports whether any landing of the target waits at the
// push gate (§7.1) — ask (waiting) or never (local): the stack a sync
// must not merge under, and the behind-stack exception's condition.
func waitingStackTx(tx *sql.Tx, project int64, target string) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM landings WHERE project_id = ? AND target_branch = ?
		AND pushed IN ('waiting', 'local')`, project, target).Scan(&n); err != nil {
		return false, fmt.Errorf("read the waiting stack of %s: %w", target, err)
	}
	return n > 0, nil
}

// syncHoldsLeasesTx is the mirror rule (§7.1): while a sync is pending —
// running, conflicting or waiting at the gate — no landing is leased and
// no task leases the target as a base. A live sync job holds the gate;
// the one exception is a sync queued behind a waiting stack (its record
// behind_stack while the stack stands), which merges nothing, so
// landings and waves lease on the standing record.
func syncHoldsLeasesTx(tx *sql.Tx, project int64) (bool, error) {
	wanted, target, _, err := syncTargetTx(tx, project)
	if err != nil || !wanted {
		return false, err
	}
	live, err := liveJobTx(tx, syncKey(project))
	if err != nil || live == nil {
		return false, err
	}
	rec, err := landSyncTx(tx, project)
	if err != nil {
		return false, err
	}
	if rec != nil && rec.State == syncStateBehindStack {
		stack, err := waitingStackTx(tx, project, target)
		if err != nil {
			return false, err
		}
		if stack {
			return false, nil // the behind-stack exception
		}
	}
	return true, nil
}

// syncLeasableTx reports whether the project's sync may lease (§7.1): a
// landing already in flight finishes first, so the sync leases only once
// no land job of the project is leased or running. A waiting landing (a
// record at the push gate, no live push job) is not in flight: the sync
// still leases, reads the stack and completes behind it.
func syncLeasableTx(tx *sql.Tx, project int64) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM jobs WHERE project_id = ? AND kind = 'land'
		AND status IN ('leased', 'running')`, project).Scan(&n); err != nil {
		return false, fmt.Errorf("read the in-flight landings of project %d: %w", project, err)
	}
	return n == 0, nil
}

// holdForSyncTx stamps the queue-TTL hold on a job the sync holds (§7.1,
// §8.1): the job waits queued behind the sync, and the hold keeps the
// TTL clock counting from now so a sync that conflicts or waits at the
// gate never times out the leases queued behind it. The stamp is the
// cooling hold's own — cap_held_at with no cap layer. A cooling hold
// alone keeps its layer and agent: blanking it would make the next sweep
// read the hold as new and restart the cooling-wait bound's clock.
func holdForSyncTx(tx *sql.Tx, j *jobRow, now time.Time) error {
	if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?,
		cap_held_layer = CASE WHEN cap_held_layer = '`+layerCooling+`' THEN cap_held_layer END,
		cap_held_key = CASE WHEN cap_held_layer = '`+layerCooling+`' THEN cap_held_key END,
		slot_hold = 0, updated_at = ?
		WHERE id = ?`, fmtTime(now), fmtTime(now), j.ID); err != nil {
		return fmt.Errorf("hold job %d behind the sync: %w", j.ID, err)
	}
	return nil
}

// landLeaseHeldTx reports whether a land job's lease is held behind the
// project's sync (§7.1): the mirror rule holds every landing while a sync
// is pending. The sync itself is queued when the land job is queued
// (queueLandJobTx), not per lease poll, so a current target leases freely.
func (e *Engine) landLeaseHeldTx(tx *sql.Tx, j *jobRow, now time.Time) (bool, error) {
	wanted, _, _, err := syncTargetTx(tx, j.ProjectID)
	if err != nil || !wanted {
		return false, err
	}
	held, err := syncHoldsLeasesTx(tx, j.ProjectID)
	if err != nil {
		return false, err
	}
	if held {
		if err := holdForSyncTx(tx, j, now); err != nil {
			return false, err
		}
	}
	return held, nil
}

// baseLeaseHeldTx reports whether a work or fix job leases the land
// target as its base (§6.1, §7.1) and is held behind the project's sync.
// A task stacked on a dependency's branch is not held: its base is not
// the target. The sync is queued when the work is queued
// (maybeQueueSyncForBaseTx), not per lease poll.
func (e *Engine) baseLeaseHeldTx(tx *sql.Tx, j *jobRow, now time.Time) (bool, error) {
	if j.TaskID == 0 {
		return false, nil
	}
	wanted, target, _, err := syncTargetTx(tx, j.ProjectID)
	if err != nil || !wanted {
		return false, err
	}
	var base string
	if err := tx.QueryRow("SELECT base_ref FROM tasks WHERE id = ?", j.TaskID).Scan(&base); err != nil {
		return false, fmt.Errorf("read the base of task %d: %w", j.TaskID, err)
	}
	if base != target {
		return false, nil // stacked on a dependency's branch, not the target
	}
	held, err := syncHoldsLeasesTx(tx, j.ProjectID)
	if err != nil {
		return false, err
	}
	if held {
		if err := holdForSyncTx(tx, j, now); err != nil {
			return false, err
		}
	}
	return held, nil
}

// syncLeaseGrantTx builds the grant a sync job's lease hands the runner
// (§7.1): the repo, the land target and the default branch, and the push
// gate the runner obeys. No worker, no agent, no prompt, no check, no
// after_land and no land_ready — the sync lands no task's work. A push
// phase (the job `brigada push approve` queues) carries the recorded
// merge commit alone, pushing it with no new merge; when land_target or the
// default branch changed since the approval, the record does not count and
// the job is a full attempt for the present branches. A full attempt whose
// target's waiting ref is marked stale says so, as a land job's does. Every
// lease keeps the branches it named on the job, for its completion
// (syncBranches).
func (e *Engine) syncLeaseGrantTx(tx *sql.Tx, j *jobRow, owner int64, leaseID string, expires time.Time) (*LeaseGrant, error) {
	wanted, target, defaultBranch, err := syncTargetTx(tx, j.ProjectID)
	if err != nil {
		return nil, err
	}
	if !wanted {
		return nil, fmt.Errorf("sync job %d: project %d has no land target off its default branch", j.ID, j.ProjectID)
	}
	var repo string
	if err := tx.QueryRow(`SELECT COALESCE(NULLIF(transport_url, ''), repo_url) FROM projects WHERE id = ?`, j.ProjectID).Scan(&repo); err != nil {
		return nil, fmt.Errorf("read the repo of sync job %d: %w", j.ID, err)
	}
	s, err := projectApprovalTx(tx, j.ProjectID)
	if err != nil {
		return nil, err
	}
	gatePush := s.GatePush
	if gatePush == "" {
		gatePush = GateAuto
	}
	var payload syncPayload
	_ = json.Unmarshal([]byte(j.Prompt), &payload)
	rec, err := landSyncTx(tx, j.ProjectID)
	if err != nil {
		return nil, err
	}
	payload.Push = payload.Push && rec != nil && rec.TargetBranch == target && rec.DefaultBranch == defaultBranch && rec.MergeCommit != ""
	payload.Target, payload.Default = target, defaultBranch
	stored, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode the lease of sync job %d: %w", j.ID, err)
	}
	if _, err := tx.Exec("UPDATE jobs SET prompt = ? WHERE id = ?", string(stored), j.ID); err != nil {
		return nil, fmt.Errorf("record the branches of sync job %d: %w", j.ID, err)
	}
	if payload.Push {
		// The push phase: push the recorded merge, no new merge. A switch
		// of the gate to auto since the merge waited pushes it unasked
		// never — the approval is the user's yes (§7.1).
		return &LeaseGrant{
			JobID:          j.ID,
			LeaseOwner:     owner,
			ProjectID:      j.ProjectID,
			Kind:           j.Kind,
			Mode:           j.Mode,
			Key:            j.Key,
			LeaseID:        leaseID,
			LeaseExpiresAt: expires,
			RepoURL:        repo,
			LandTarget:     target,
			DefaultBranch:  defaultBranch,
			LandCommit:     rec.MergeCommit,
			Push:           true,
			GatePush:       gatePush,
			Attempt:        j.Attempts + 1,
		}, nil
	}
	if gatePush == GateAuto {
		// A sync re-made after its waiting ref went stale waits at ask
		// anew rather than pushing under the new auto (§7.1), as a
		// re-made landing does (heldPushTx).
		held, err := syncHeldPushTx(tx, j.ProjectID, target)
		if err != nil {
			return nil, err
		}
		if held {
			gatePush = GateAsk
		}
	}
	staleRef, staleCommit, err := staleLandRefTx(tx, j.ProjectID, target)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec("UPDATE jobs SET drop_waiting_ref = ?, drop_waiting_commit = ? WHERE id = ?", boolInt(staleRef), staleCommit, j.ID); err != nil {
		return nil, fmt.Errorf("record the stale-ref mark on sync job %d: %w", j.ID, err)
	}
	return &LeaseGrant{
		JobID:             j.ID,
		LeaseOwner:        owner,
		ProjectID:         j.ProjectID,
		Kind:              j.Kind,
		Mode:              j.Mode,
		Key:               j.Key,
		LeaseID:           leaseID,
		LeaseExpiresAt:    expires,
		RepoURL:           repo,
		LandTarget:        target,
		DefaultBranch:     defaultBranch,
		GatePush:          gatePush,
		DropWaitingRef:    staleRef,
		DropWaitingCommit: staleCommit,
		Attempt:           j.Attempts + 1,
	}, nil
}

// syncHeldPushTx reports whether the target's last sync, since
// forgotten, recorded a merge waiting at the push gate or local under
// never, with no push after (§7.1): a sync re-made after its waiting ref
// went stale waits at ask again, as a re-made landing does (heldPushTx).
func syncHeldPushTx(tx *sql.Tx, project int64, target string) (bool, error) {
	var kind, payload string
	err := tx.QueryRow(`SELECT kind, payload FROM events WHERE project_id = ? AND kind IN (?, ?)
		AND json_extract(payload, '$.branch') = ? ORDER BY id DESC LIMIT 1`, project, evSyncLanded, evSyncPushed, target).Scan(&kind, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the last sync landing of %s: %w", target, err)
	}
	if kind != evSyncLanded {
		return false, nil
	}
	var p eventPayload
	if json.Unmarshal([]byte(payload), &p) != nil {
		return false, nil
	}
	return p.Pushed == "waiting" || p.Pushed == "local", nil
}

// syncCompletedTx applies a sync job's completion (§7.1): the record the
// runner reported moves the project's standing record and the gate, and
// a merge that waits, conflicts or queues behind a stack re-queues the
// sync on the not-before backoff, and an error on the infra backoff. No
// task parks, for the sync has none.
func (e *Engine) syncCompletedTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	if c.Error != "" {
		return e.syncErrorTx(tx, job, c, now)
	}
	var rec syncRecord
	if err := json.Unmarshal([]byte(c.Result), &rec); err != nil {
		return e.syncErrorTx(tx, job, Completion{Error: "unreadable sync record"}, now)
	}
	// A push phase pushes the recorded merge, no new merge (§7.1); its
	// completion updates the record the waiting merge left and marks the
	// push, where a full attempt's pushed merge is just the target made
	// current.
	if isSyncPushJob(job) {
		return e.syncPushCompletedTx(tx, job, rec, now)
	}
	switch rec.Outcome {
	case syncOutcomeCurrent:
		return e.syncCurrentTx(tx, job, rec, now)
	case syncOutcomeMerged, syncOutcomeFastForwarded:
		return e.syncMergedTx(tx, job, rec, now)
	case syncOutcomeConflict:
		return e.syncConflictTx(tx, job, rec, now)
	case syncOutcomeBehindStack:
		return e.syncBehindStackTx(tx, job, rec, now)
	default:
		return e.syncErrorTx(tx, job, Completion{Error: fmt.Sprintf("unknown sync outcome %q", rec.Outcome)}, now)
	}
}

// syncBranches reads the land target and the default branch a sync's
// completion is recorded under (§7.1): the ones its lease named, whatever
// the project's settings say by now and whatever the runner reported. A
// job an earlier version leased carries no names and takes the project's
// present ones, even when they want no sync.
func syncBranches(tx *sql.Tx, job *jobRow) (target, defaultBranch string, err error) {
	var payload syncPayload
	if json.Unmarshal([]byte(job.Prompt), &payload) == nil && payload.Target != "" {
		return payload.Target, payload.Default, nil
	}
	_, target, defaultBranch, err = syncTargetTx(tx, job.ProjectID)
	return target, defaultBranch, err
}

// syncRetargetTx runs behind a sync's completion (§7.1): when the project
// lands on another target, or syncs from another default branch, than the
// lease named, one full attempt for the present ones is due at once. The
// outcome may have queued that attempt already, on a backoff that belongs
// to the old target; then only its not-before clears.
func (e *Engine) syncRetargetTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	wanted, target, defaultBranch, err := syncTargetTx(tx, job.ProjectID)
	if err != nil || !wanted {
		return err
	}
	leasedTarget, leasedDefault, err := syncBranches(tx, job)
	if err != nil || (leasedTarget == target && leasedDefault == defaultBranch) {
		return err
	}
	if err := e.maybeQueueSyncTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE jobs SET not_before = NULL, updated_at = ? WHERE key = ? AND status = 'queued'",
		fmtTime(now), job.Key); err != nil {
		return fmt.Errorf("make the sync of project %d due for its new target: %w", job.ProjectID, err)
	}
	return nil
}

// syncCurrentTx records the target current (§7.1): nothing merged, or
// the merge pushed under auto. The gate opens — the leases queued behind
// the sync go on the next poll — and the behind count is zero.
func (e *Engine) syncCurrentTx(tx *sql.Tx, job *jobRow, rec syncRecord, now time.Time) error {
	target, defaultBranch, err := syncBranches(tx, job)
	if err != nil {
		return err
	}
	// A current target that a waiting merge or fast-forward was held for
	// reached it without the engine's push (a hand push, which a
	// fast-forward cannot show by a trailer): the wait is over, and the
	// push mark keeps a later sync from waiting at ask anew (syncHeldPushTx).
	// A merge that waits for another target or default branch was not pushed
	// by any of this.
	prior, err := landSyncTx(tx, job.ProjectID)
	if err != nil {
		return err
	}
	if prior != nil && prior.State == syncStateWaiting && prior.TargetBranch == target && prior.DefaultBranch == defaultBranch && rec.Outcome == syncOutcomeCurrent {
		if _, err := appendEventTx(tx, evSyncPushed, job.ProjectID, 0, job.ID,
			eventPayload{Branch: target, Commit: prior.MergeCommit, Pushed: "pushed"}, now); err != nil {
			return err
		}
	}
	if job.DropWaitingRef {
		if err := e.clearStaleLandRefTx(tx, job.ProjectID, target); err != nil {
			return err
		}
	}
	if err := writeLandSyncTx(tx, &landSyncRow{
		ProjectID: job.ProjectID, State: syncStateCurrent, Behind: 0,
		DefaultBranch: defaultBranch, TargetBranch: target,
		DefaultHead: rec.DefaultHead, TargetHead: rec.TargetHead,
		MergeCommit: rec.MergeCommit, Pushed: rec.Pushed,
	}, now); err != nil {
		return err
	}
	_, err = appendEventTx(tx, evSyncCurrent, job.ProjectID, 0, job.ID,
		eventPayload{Branch: target, Commit: rec.MergeCommit, Count: 0}, now)
	return err
}

// syncMergedTx records a merge the sync made (§7.1): pushed under auto,
// the target is current; waiting at the ask gate or local under never,
// the merge waits on the waiting ref and the sync re-queues itself on
// the backoff, the gate held until the push settles.
func (e *Engine) syncMergedTx(tx *sql.Tx, job *jobRow, rec syncRecord, now time.Time) error {
	target, defaultBranch, err := syncBranches(tx, job)
	if err != nil {
		return err
	}
	if rec.MergeCommit == "" {
		return e.syncErrorTx(tx, job, Completion{Error: "the sync record names no merge commit"}, now)
	}
	switch rec.Pushed {
	case "pushed":
		return e.syncCurrentTx(tx, job, rec, now)
	case "waiting", "local":
		if err := writeLandSyncTx(tx, &landSyncRow{
			ProjectID: job.ProjectID, State: syncStateWaiting, Behind: rec.Behind,
			DefaultBranch: defaultBranch, TargetBranch: target,
			DefaultHead: rec.DefaultHead, TargetHead: rec.TargetHead,
			MergeCommit: rec.MergeCommit, Pushed: rec.Pushed, PushCmd: rec.PushCmd,
		}, now); err != nil {
			return err
		}
		if _, err := appendEventTx(tx, evSyncLanded, job.ProjectID, 0, job.ID,
			eventPayload{Branch: target, Commit: rec.MergeCommit, Pushed: rec.Pushed, PushCmd: rec.PushCmd, Count: int64(rec.Behind), Outcome: rec.Outcome}, now); err != nil {
			return err
		}
		// A merge whose job carried the stale-ref mark spends it, as a
		// landing does: the ref is this merge's own now, and a mark left
		// standing would have the next attempt drop it.
		if job.DropWaitingRef {
			if err := e.clearStaleLandRefTx(tx, job.ProjectID, target); err != nil {
				return err
			}
		}
		return e.requeueHeldSyncTx(tx, job, now)
	default:
		return e.syncErrorTx(tx, job, Completion{Error: fmt.Sprintf("the sync merge's push state %q is not pushed, waiting or local", rec.Pushed)}, now)
	}
}

// isSyncPushJob reports whether the sync job is the push phase (§7.1) —
// the job `brigada push approve` queues, whose prompt carries the
// syncPayload push mark instead of a worker prompt.
func isSyncPushJob(job *jobRow) bool {
	var payload syncPayload
	return json.Unmarshal([]byte(job.Prompt), &payload) == nil && payload.Push
}

// syncPushCompletedTx applies the sync push phase's completion (§7.1):
// the recorded merge was pushed, no new merge. The record moves to
// current — the target now holds the merge, so it holds every default
// commit — and the push is marked, so a sync re-made after its waiting
// ref went stale does not wait at ask again for a merge that already
// landed (syncHeldPushTx reads the push mark).
func (e *Engine) syncPushCompletedTx(tx *sql.Tx, job *jobRow, rec syncRecord, now time.Time) error {
	if (rec.Outcome != syncOutcomeMerged && rec.Outcome != syncOutcomeFastForwarded) || rec.Pushed != "pushed" || rec.MergeCommit == "" {
		return e.syncErrorTx(tx, job, Completion{Error: "the sync push did not push a recorded merge"}, now)
	}
	existing, err := landSyncTx(tx, job.ProjectID)
	if err != nil {
		return err
	}
	if existing == nil || existing.MergeCommit == "" || rec.MergeCommit != existing.MergeCommit {
		return e.syncErrorTx(tx, job, Completion{Error: "the sync push names a merge other than the recorded one"}, now)
	}
	if err := writeLandSyncTx(tx, &landSyncRow{
		ProjectID: job.ProjectID, State: syncStateCurrent, Behind: 0,
		DefaultBranch: existing.DefaultBranch, TargetBranch: existing.TargetBranch,
		DefaultHead: existing.DefaultHead, TargetHead: existing.TargetHead,
		MergeCommit: rec.MergeCommit, Pushed: "pushed",
	}, now); err != nil {
		return err
	}
	_, err = appendEventTx(tx, evSyncPushed, job.ProjectID, 0, job.ID,
		eventPayload{Branch: existing.TargetBranch, Commit: rec.MergeCommit, Pushed: "pushed"}, now)
	return err
}

// syncConflictTx records a conflicting merge (§7.1): the attempt is
// discarded, nothing pushed, and the gate holds until the user resolves
// the conflict by hand and pushes. The sync re-queues itself on the
// backoff; the first attempt after the user's push reads the target
// current and opens the gate. One needs-you line names the project.
func (e *Engine) syncConflictTx(tx *sql.Tx, job *jobRow, rec syncRecord, now time.Time) error {
	target, defaultBranch, err := syncBranches(tx, job)
	if err != nil {
		return err
	}
	if err := writeLandSyncTx(tx, &landSyncRow{
		ProjectID: job.ProjectID, State: syncStateConflict, Behind: rec.Behind,
		DefaultBranch: defaultBranch, TargetBranch: target,
		DefaultHead: rec.DefaultHead, TargetHead: rec.TargetHead, ConflictFiles: rec.ConflictFiles,
	}, now); err != nil {
		return err
	}
	if _, err := appendEventTx(tx, evSyncConflict, job.ProjectID, 0, job.ID,
		eventPayload{Branch: target, Count: int64(rec.Behind), Reason: boundNote(strings.Join(rec.ConflictFiles, ", "))}, now); err != nil {
		return err
	}
	return e.requeueHeldSyncTx(tx, job, now)
}

// syncBehindStackTx applies an attempt that found the waiting ref ahead
// of the target (§7.1) and so merged nothing. When the ref holds the
// sync's own waiting merge, the waiting record stands, rebuilt if it was
// lost (syncLostWaitTx), and keeps the gate held. A waiting merge of the
// same target but another default branch is not its own: its ref is disposed
// of so the present-default attempt makes its own merge. Otherwise the sync
// is recorded as queued behind a stack of waiting landings: landings and
// waves lease on the standing record, and the sync re-queues at once when
// the last waiting landing settles (wakeBehindStackSyncTx). A ref that
// holds nothing recorded (syncRefUnrecordedTx) would keep it there for
// good, so it is marked stale. Either way the sync re-queues itself on
// the backoff.
func (e *Engine) syncBehindStackTx(tx *sql.Tx, job *jobRow, rec syncRecord, now time.Time) error {
	target, defaultBranch, err := syncBranches(tx, job)
	if err != nil {
		return err
	}
	// The ref ahead of the target may hold the sync's own waiting merge,
	// not a landing: its record stands until the push settles.
	prior, err := landSyncTx(tx, job.ProjectID)
	if err != nil {
		return err
	}
	// Unless the ref is one a corrected default branch left behind: then
	// nothing is rebuilt.
	stale, err := syncRefDisownedTx(tx, job.ProjectID, target)
	if err != nil {
		return err
	}
	if !stale && (prior == nil || prior.State == syncStateBehindStack) {
		if prior, err = syncLostWaitTx(tx, job.ProjectID, target, defaultBranch); err != nil {
			return err
		}
		if prior != nil {
			if err := writeLandSyncTx(tx, prior, now); err != nil {
				return err
			}
		} else if stale, err = syncRefUnrecordedTx(tx, job.ProjectID, target); err != nil {
			return err
		}
	}
	// The waiting ref is per target, shared across defaults. A waiting merge
	// of another default than this attempt's lease is not its own: do not hold
	// the gate for it, and dispose of its ref as for nothing to rebuild.
	if prior != nil && prior.State == syncStateWaiting && prior.MergeCommit != "" && prior.TargetBranch == target && prior.DefaultBranch != defaultBranch {
		prior = nil
		if !stale {
			if stale, err = syncRefUnrecordedTx(tx, job.ProjectID, target); err != nil {
				return err
			}
		}
	}
	// With no land job in flight that may have pushed to it, such a ref is
	// marked stale for the next attempt to drop, and a lost land runner can
	// no longer report a landing that is on it.
	if stale {
		idle, err := syncLeasableTx(tx, job.ProjectID) // no land job in flight
		if err != nil {
			return err
		}
		if idle {
			if err := endLostLandLeasesTx(tx, job.ProjectID, now); err != nil {
				return err
			}
			if err := e.markStaleLandRefTx(tx, job.ProjectID, target, rec.WaitingHead, now); err != nil {
				return err
			}
		}
	}
	if prior != nil && prior.State == syncStateWaiting && prior.MergeCommit != "" && prior.TargetBranch == target && prior.DefaultBranch == defaultBranch {
		return e.requeueHeldSyncTx(tx, job, now)
	}
	if err := writeLandSyncTx(tx, &landSyncRow{
		ProjectID: job.ProjectID, State: syncStateBehindStack, Behind: rec.Behind,
		DefaultBranch: defaultBranch, TargetBranch: target,
		DefaultHead: rec.DefaultHead, TargetHead: rec.TargetHead,
	}, now); err != nil {
		return err
	}
	if _, err := appendEventTx(tx, evSyncBehindStack, job.ProjectID, 0, job.ID,
		eventPayload{Branch: target, Count: int64(rec.Behind)}, now); err != nil {
		return err
	}
	return e.requeueHeldSyncTx(tx, job, now)
}

// syncRefDisownedTx reports whether the engine stands by nothing on the
// target's waiting ref (§7.1): no landing waits there, and the default
// branch was corrected since the last sync event that names the target,
// or with no such event.
func syncRefDisownedTx(tx *sql.Tx, project int64, target string) (bool, error) {
	if stack, err := waitingStackTx(tx, project, target); err != nil || stack {
		return false, err
	}
	var disowned bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM events WHERE project_id = ? AND kind = ?
		AND id > COALESCE((SELECT MAX(id) FROM events WHERE project_id = ? AND kind IN (?, ?, ?)
			AND json_extract(payload, '$.branch') = ?), 0))`, project, evDefaultBranchCorrected,
		project, evSyncLanded, evSyncPushed, evSyncCurrent, target).Scan(&disowned); err != nil {
		return false, fmt.Errorf("read the correction since the last sync of %s: %w", target, err)
	}
	return disowned, nil
}

// endLostLandLeasesTx ends the expired leases that the project's queued
// land jobs still carry (§7.1). Such a job is not leased again while the
// sync holds the landings, so its old runner could still come back and
// complete it, with a squash that was on the waiting ref the sync drops:
// the landing would then wait for a commit the remote no longer holds.
// That runner is answered lost instead, as after a release, and the job's
// next lease makes the landing again.
func endLostLandLeasesTx(tx *sql.Tx, project int64, now time.Time) error {
	if _, err := tx.Exec(`UPDATE jobs SET lease_id = NULL, lease_owner = NULL, updated_at = ?
		WHERE project_id = ? AND kind = 'land' AND status = 'queued' AND lease_id IS NOT NULL`, fmtTime(now), project); err != nil {
		return fmt.Errorf("end the lost land leases of project %d: %w", project, err)
	}
	return nil
}

// syncRefUnrecordedTx reports whether a waiting ref ahead of the target,
// for which syncLostWaitTx had nothing to rebuild, holds nothing recorded
// (§7.1): no landing waits there, so what is on it was pushed by a land
// job or a sync whose runner was lost before its report, and is made
// again. After a recovery (§6.4) the store may hold a done task whose
// landing waits on the ref and neither that landing nor the jobs to make
// it again; so a recovered store answers no until a sync of the target,
// since its latest recovery, has made a merge or a fast-forward. The
// runner does that only when the ref is not ahead of the target. A
// sync_current with no commit does not show it, for a target that lacks
// nothing ends so before the ref is compared, and neither does a
// sync_pushed, which no look at the ref precedes. The latest recovery is
// the later of the last store_recovered, which ends a recover, and the
// project's last plan_recovered: a recover cut short leaves only that one
// beside the tasks it wrote.
func syncRefUnrecordedTx(tx *sql.Tx, project int64, target string) (bool, error) {
	if stack, err := waitingStackTx(tx, project, target); err != nil || stack {
		return false, err
	}
	var recovered int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(id), 0) FROM events WHERE kind = ? OR (kind = ? AND project_id = ?)",
		evStoreRecovered, evPlanRecovered, project).Scan(&recovered); err != nil {
		return false, fmt.Errorf("read the last recovery of project %d: %w", project, err)
	}
	if recovered == 0 {
		return true, nil
	}
	var merged bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM events WHERE project_id = ? AND id > ?
		AND json_extract(payload, '$.branch') = ?
		AND (kind = ? OR (kind = ? AND COALESCE(json_extract(payload, '$.commit'), '') <> '')))`,
		project, recovered, target, evSyncLanded, evSyncCurrent).Scan(&merged); err != nil {
		return false, fmt.Errorf("read the syncs of %s since the recovery: %w", target, err)
	}
	return merged, nil
}

// syncLostWaitTx rebuilds the record of a waiting sync merge that was
// overwritten or forgotten while its ref still stands ahead of the target
// (§7.1): the target's last sync event is a landed one, no landing waits,
// and the job that made the merge keeps the runner's whole record. Its lease
// supplies the branch identity; a job an earlier version leased carries no
// names and falls back to the caller's. nil when nothing was lost.
func syncLostWaitTx(tx *sql.Tx, project int64, target, defaultBranch string) (*landSyncRow, error) {
	if stack, err := waitingStackTx(tx, project, target); err != nil || stack {
		return nil, err
	}
	var kind, stored, prompt string
	err := tx.QueryRow(`SELECT e.kind, COALESCE(j.result, ''), COALESCE(j.prompt, '') FROM events e LEFT JOIN jobs j ON j.id = e.job_id
		WHERE e.project_id = ? AND e.kind IN (?, ?, ?) AND json_extract(e.payload, '$.branch') = ?
		ORDER BY e.id DESC LIMIT 1`, project, evSyncLanded, evSyncPushed, evSyncCurrent, target).Scan(&kind, &stored, &prompt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the last sync of %s: %w", target, err)
	}
	var rec syncRecord
	if kind != evSyncLanded || json.Unmarshal([]byte(jobResultText(stored)), &rec) != nil || rec.MergeCommit == "" {
		return nil, nil
	}
	var lease syncPayload
	if json.Unmarshal([]byte(prompt), &lease) == nil && lease.Target != "" {
		target, defaultBranch = lease.Target, lease.Default
	}
	return &landSyncRow{
		ProjectID: project, State: syncStateWaiting, Behind: rec.Behind,
		DefaultBranch: defaultBranch, TargetBranch: target,
		DefaultHead: rec.DefaultHead, TargetHead: rec.TargetHead,
		MergeCommit: rec.MergeCommit, Pushed: rec.Pushed, PushCmd: rec.PushCmd,
	}, nil
}

// syncErrorTx answers a sync that could not run (§7.1): a refused push
// (the target moved past the recorded merge) forgets the waiting merge,
// and any failure re-queues the sync on the infra backoff
// (infraRetryDelays), for what stops a sync — an unreachable remote —
// takes minutes to clear. No task parks, for the sync has none; the gate
// stays held until a later attempt settles the target.
func (e *Engine) syncErrorTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	if pushRejected(c.Error) {
		if err := forgetSyncMergeTx(tx, job.ProjectID); err != nil {
			return err
		}
	}
	if _, err := appendEventTx(tx, evSyncConflict, job.ProjectID, 0, job.ID,
		eventPayload{Reason: boundNote(c.Error)}, now); err != nil {
		return err
	}
	// A record the engine refused is stored as the runner reported it;
	// the error joins it, so the streaks read this attempt as an error.
	if _, err := tx.Exec("UPDATE jobs SET result = json_set(result, '$.error', ?) WHERE id = ?", c.Error, job.ID); err != nil {
		return fmt.Errorf("record the error of sync job %d: %w", job.ID, err)
	}
	streak, err := syncErrorStreakTx(tx, job.Key)
	if err != nil {
		return err
	}
	return e.requeueSyncTx(tx, job, infraDelayFor(streak), now)
}

// requeueHeldSyncTx re-queues a sync that ended waiting, conflicting or
// behind the stack (§7.1), on the backoff grown by the run of consecutive
// attempts that ended so.
func (e *Engine) requeueHeldSyncTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	streak, err := syncRequeueStreakTx(tx, job.Key)
	if err != nil {
		return err
	}
	return e.requeueSyncTx(tx, job, retryDelayFor(streak), now)
}

// requeueSyncTx queues the sync's next attempt (§7.1), leasable once
// delay has passed. The completing job freed the key, so
// the submit creates — or coalesces behind a sync another path already
// queued (a stale-ref drop re-ran the land rule), which settles the
// target just the same. A project that wants no sync any more gets no next
// attempt.
func (e *Engine) requeueSyncTx(tx *sql.Tx, job *jobRow, delay time.Duration, now time.Time) error {
	if wanted, _, _, err := syncTargetTx(tx, job.ProjectID); err != nil || !wanted {
		return err
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:       job.Key,
		ProjectID: job.ProjectID,
		Kind:      KindSync,
		Mode:      ModeFresh,
		Prompt:    "", // no worker
		Labels:    []string{"git"},
		NotBefore: now.Add(delay),
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated && sr.Answer != AnsPending {
		return fmt.Errorf("re-queue the sync of project %d: submit %s answered %s", job.ProjectID, job.Key, sr.Answer)
	}
	return nil
}

// syncRequeueStreakTx measures a key's current run of consecutive sync
// attempts that ended waiting, conflicting or behind the stack (§7.1),
// newest first — the completing job included, its result already
// written. An error ends the run: zero when the latest attempt ended in
// one, current or pushed.
func syncRequeueStreakTx(tx *sql.Tx, key string) (int, error) {
	rows, err := tx.Query(`SELECT COALESCE(result, '') FROM jobs WHERE key = ? AND kind = 'sync' ORDER BY id DESC`, key)
	if err != nil {
		return 0, fmt.Errorf("read the sync jobs of key %s: %w", key, err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return 0, fmt.Errorf("read the sync jobs of key %s: %w", key, err)
		}
		var rec syncRecord
		if syncFailed(stored) || json.Unmarshal([]byte(jobResultText(stored)), &rec) != nil || !syncRequeues(rec) {
			break
		}
		n++
	}
	return n, rows.Err()
}

// syncErrorStreakTx counts a key's sync attempts that ended in an error
// since the last one that ended current or pushed (§7.1), the completing
// job included. Attempts that ended waiting, conflicting or behind the
// stack, and cancelled ones, neither count nor reset: none of them shows
// the target made current.
func syncErrorStreakTx(tx *sql.Tx, key string) (int, error) {
	rows, err := tx.Query(`SELECT COALESCE(result, '') FROM jobs WHERE key = ? AND kind = 'sync' ORDER BY id DESC`, key)
	if err != nil {
		return 0, fmt.Errorf("read the sync jobs of key %s: %w", key, err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return 0, fmt.Errorf("read the sync jobs of key %s: %w", key, err)
		}
		if syncFailed(stored) {
			n++
			continue
		}
		var rec syncRecord
		if json.Unmarshal([]byte(jobResultText(stored)), &rec) == nil && syncSettled(rec) {
			break
		}
	}
	return n, rows.Err()
}

// syncFailed reports whether a sync job's stored result carries an error
// (§7.1).
func syncFailed(stored string) bool {
	var w struct {
		Error string `json:"error"`
	}
	return json.Unmarshal([]byte(stored), &w) == nil && w.Error != ""
}

// syncSettled reports whether a sync outcome left the target current
// (§7.1): nothing to merge, or a merge pushed.
func syncSettled(rec syncRecord) bool {
	return rec.Outcome == syncOutcomeCurrent || ((rec.Outcome == syncOutcomeMerged || rec.Outcome == syncOutcomeFastForwarded) && rec.Pushed == "pushed")
}

// syncRequeues reports whether a sync outcome re-queues the sync on the
// backoff (§7.1): a merge waiting at the gate, a conflict, or a queue
// behind the stack. Current and a pushed merge open the gate instead.
func syncRequeues(rec syncRecord) bool {
	switch rec.Outcome {
	case syncOutcomeConflict, syncOutcomeBehindStack:
		return true
	case syncOutcomeMerged, syncOutcomeFastForwarded:
		return rec.Pushed == "waiting" || rec.Pushed == "local"
	}
	return false
}

// wakeBehindStackSyncTx re-queues a behind-stack sync at once when the
// last waiting landing of its target settles (§7.1) — pushed, or
// forgotten with a stale ref: the stack no longer blocks the merge, so
// the queued sync's not-before clears and the next poll leases it.
func (e *Engine) wakeBehindStackSyncTx(tx *sql.Tx, project int64, now time.Time) error {
	rec, err := landSyncTx(tx, project)
	if err != nil || rec == nil || rec.State != syncStateBehindStack {
		return err
	}
	stack, err := waitingStackTx(tx, project, rec.TargetBranch)
	if err != nil || stack {
		return err
	}
	live, err := liveJobTx(tx, syncKey(project))
	if err != nil || live == nil || live.Status != statusQueued {
		return err
	}
	if _, err := tx.Exec("UPDATE jobs SET not_before = NULL, updated_at = ? WHERE id = ?", fmtTime(now), live.ID); err != nil {
		return fmt.Errorf("wake the behind-stack sync of project %d: %w", project, err)
	}
	return nil
}

// syncStaleDroppedTx applies a sync attempt's drop of the target's stale
// waiting ref (§7.1, the landing record's drop): the landings that waited
// on it are forgotten and land again, and the waiting sync's merge is
// dropped the same way — the sync runs again.
func (e *Engine) syncStaleDroppedTx(tx *sql.Tx, job *jobRow, target string, now time.Time) error {
	if err := e.clearStaleLandRefTx(tx, job.ProjectID, target); err != nil {
		return err
	}
	if err := endLostLandLeasesTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	if err := e.forgetWaitingLandingsTx(tx, job.ProjectID, target, 0, now); err != nil {
		return err
	}
	return forgetSyncMergeTx(tx, job.ProjectID)
}

// releaseSyncPushTx releases a waiting sync merge at the push gate
// (§7.1), the sync's share of `brigada push approve`: the pending
// backoff attempt is cancelled and a push-phase sync job queues, pushing
// the recorded merge commit with no new merge. A local merge under never
// is the user's hand push alone, as a local landing is, and a merge whose
// target or default branch is not the project's present one is not released.
// ok reports whether a merge was released.
func (e *Engine) releaseSyncPushTx(tx *sql.Tx, project int64, now time.Time) (bool, error) {
	rec, err := landSyncTx(tx, project)
	if err != nil || rec == nil || rec.State != syncStateWaiting || rec.Pushed != "waiting" || rec.MergeCommit == "" {
		return false, err
	}
	if counts, err := syncRecordCountsTx(tx, project, rec.TargetBranch, rec.DefaultBranch); err != nil || !counts {
		return false, err
	}
	if live, err := liveJobTx(tx, syncKey(project)); err != nil {
		return false, err
	} else if live != nil {
		if _, err := e.cancelTx(tx, live, "the user approved the sync push", now); err != nil {
			return false, err
		}
	}
	payload, err := json.Marshal(syncPayload{Push: true})
	if err != nil {
		return false, fmt.Errorf("encode the sync push of project %d: %w", project, err)
	}
	if _, err := e.submitTx(tx, SubmitParams{
		Key:       syncKey(project),
		ProjectID: project,
		Kind:      KindSync,
		Mode:      ModeFresh,
		Prompt:    string(payload),
		Labels:    []string{"git"},
	}, now); err != nil {
		return false, err
	}
	return true, nil
}

// syncStateDefaultBranchMissing is the needs-you state of a project whose
// land-target sync failed because the remote holds no default branch. It
// is derived from the latest finished sync job, never stored in land_syncs.
const syncStateDefaultBranchMissing = "default_branch_missing"

// statusSyncTx is the needs-you entries of a project's sync (§7.1, §10):
// one line for the project when brigada cannot clear the target alone —
// a merge waiting at the push gate (ask names both branches and the
// waiting commit; never carries the exact hand push), a conflicting
// merge naming the files and the count behind, or a remote that lacks
// the recorded default branch. A current target, or one behind a waiting
// stack the sync will settle, names nothing, and neither does a record whose
// target or default branch is not the project's present one.
func statusSyncTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	items, err := statusSyncMissingDefaultTx(tx, project)
	if err != nil {
		return nil, err
	}
	missing := make(map[int64]bool, len(items))
	for _, it := range items {
		missing[it.ID] = true
	}
	query := `SELECT s.project_id, s.state, s.behind, s.default_branch, s.target_branch, s.merge_commit, s.pushed, s.push_cmd, s.conflict_files, s.default_head, p.repo_url
		FROM land_syncs s JOIN projects p ON p.id = s.project_id
		WHERE p.archived_at IS NULL AND s.state IN ('waiting', 'conflict')`
	args := []any{}
	if project != 0 {
		query += " AND s.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY s.project_id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the sync waits: %w", err)
	}
	defer rows.Close()
	type wait struct {
		item          NeedsYouItem
		target        string
		defaultBranch string
	}
	var waits []wait
	for rows.Next() {
		var it NeedsYouItem
		var state, def, target, merge, pushed, cmd, files, defHead string
		var behind int
		if err := rows.Scan(&it.ID, &state, &behind, &def, &target, &merge, &pushed, &cmd, &files, &defHead, &it.Title); err != nil {
			return nil, fmt.Errorf("list the sync waits: %w", err)
		}
		if missing[it.ID] {
			continue
		}
		it.Kind = "project"
		it.State = state
		it.Title = RedactRepoURL(it.Title)
		switch state {
		case syncStateConflict:
			var paths []string
			_ = json.Unmarshal([]byte(files), &paths)
			it.Reason = fmt.Sprintf("land target is %d commits behind %s and the merge conflicts in %s: merge %s into %s by hand and push, or clear land_target",
				behind, def, strings.Join(paths, ", "), def, target)
		case syncStateWaiting:
			// The count rides on the line (§7.1): the merge waiting at the
			// gate is a lag brigada cannot clear alone.
			lag := ""
			if behind > 0 {
				lag = fmt.Sprintf("land target is %d commits behind %s: ", behind, def)
			}
			if pushed == "local" {
				it.Reason = lag + "push by hand: " + cmd
			} else {
				what := "merge"
				if merge != "" && merge == defHead {
					what = "fast-forward" // the waiting commit is the default head itself
				}
				it.Reason = lag + fmt.Sprintf("waits to push: %s %s into %s at %s; release: brigada push approve", what, def, target, merge)
			}
		}
		it.Reason = oneLine(it.Reason, needsYouReasonLimit)
		waits = append(waits, wait{item: it, target: target, defaultBranch: def})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, w := range waits {
		counts, err := syncRecordCountsTx(tx, w.item.ID, w.target, w.defaultBranch)
		if err != nil {
			return nil, err
		}
		if counts {
			items = append(items, w.item)
		}
	}
	return items, nil
}

// statusSyncMissingDefaultTx derives the needs-you entry of a sync whose
// latest finished attempt found the project's recorded default branch
// missing on the remote (§7.1, §10). It stands however often the sync is
// re-queued on the infra backoff, and goes when a later sync settles,
// when the recorded default branch is another one, or when the project
// no longer has a land target off its default branch. An unreachable
// remote is not this case and lists nothing.
func statusSyncMissingDefaultTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	query := `SELECT p.id, p.default_branch, COALESCE(NULLIF(p.transport_url, ''), p.repo_url),
		COALESCE(json_extract(j.result, '$.error'), '')
		FROM projects p
		JOIN jobs j ON j.id = (
			SELECT j2.id FROM jobs j2
			WHERE j2.key = 'sync:' || p.id AND j2.kind = 'sync' AND j2.status IN ('done', 'failed')
			ORDER BY j2.id DESC LIMIT 1
		)
		WHERE p.archived_at IS NULL`
	args := []any{}
	if project != 0 {
		query += " AND p.id = ?"
		args = append(args, project)
	}
	query += " ORDER BY p.id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the syncs with a missing default branch: %w", err)
	}
	defer rows.Close()
	var items []NeedsYouItem
	for rows.Next() {
		var id int64
		var def, repo, msg string
		if err := rows.Scan(&id, &def, &repo, &msg); err != nil {
			return nil, fmt.Errorf("list the syncs with a missing default branch: %w", err)
		}
		branch, ok := MissingDefaultBranchName(msg)
		if !ok || branch != def || def == "" {
			continue
		}
		wanted, _, _, err := syncTargetTx(tx, id)
		if err != nil {
			return nil, err
		}
		if !wanted {
			continue
		}
		items = append(items, NeedsYouItem{
			Kind: "project", ID: id, State: syncStateDefaultBranchMissing,
			Title: RedactRepoURL(repo), Reason: oneLine(msg, needsYouReasonLimit),
		})
	}
	return items, rows.Err()
}

// SyncCommit is one sync merge the runner detected (§7.1): a commit on
// the project's landing branch that carries a Brigada-Sync trailer,
// naming the default branch and the head the merge brought in.
type SyncCommit struct {
	Commit  string `json:"commit"`
	Default string `json:"default,omitempty"`
	Head    string `json:"head,omitempty"`
}

// RecordSync records a sync merge the runner detected from the landing
// branch's Brigada-Sync trailer (§7.1): the user's hand push under
// gate_push never, whose merge the land job never made. A waiting merge
// whose commit is now on the target is pushed — the gate opens, the
// needs-you line goes — and the pending backoff attempt is cancelled, for
// the target is current and no sync need run. Each entry is validated
// against the project's recorded merge: its trailer names the default
// branch and the head the merge brought in, and its commit is the
// recorded merge commit. Only a record of the project's present target and
// default branch settles, and only when the scanned branch is that target;
// one of other branches, or a scan of another branch, stands with its live
// sync.
func (e *Engine) RecordSync(ctx context.Context, repoURL, branch string, sync []SyncCommit) error {
	if repoURL == "" {
		return fmt.Errorf("repo URL is required (product §5 rule 4: repos are addressed by URL)")
	}
	if branch == "" {
		return fmt.Errorf("the default branch is required to record a sync merge")
	}
	return e.store.Update(ctx, func(tx *sql.Tx) error {
		return e.recordSyncTx(tx, repoURL, branch, sync, e.cfg.Now())
	})
}

// recordSyncTx applies RecordSync in its caller's transaction.
func (e *Engine) recordSyncTx(tx *sql.Tx, repoURL, branch string, sync []SyncCommit, now time.Time) error {
	var project int64
	err := lookupProjectTx(tx, repoURL, "id", &project)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("no project for repo %s", RedactRepoURL(repoURL))
	}
	if err != nil {
		return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
	}
	rec, err := landSyncTx(tx, project)
	if err != nil || rec == nil || rec.State != syncStateWaiting {
		return err
	}
	if rec.TargetBranch != branch {
		return nil
	}
	if counts, err := syncRecordCountsTx(tx, project, rec.TargetBranch, rec.DefaultBranch); err != nil || !counts {
		return err
	}
	// Candidates arrive newest first; the first that names the project's
	// recorded merge settles it.
	for _, sc := range sync {
		if sc.Commit == "" || sc.Default == "" || sc.Head == "" {
			continue
		}
		if sc.Default != rec.DefaultBranch || sc.Head != rec.DefaultHead {
			continue
		}
		if rec.MergeCommit != "" && sc.Commit != rec.MergeCommit {
			continue
		}
		return e.settleSyncPushTx(tx, project, rec, sc.Commit, now)
	}
	return nil
}

// settleSyncPushTx clears a waiting sync merge whose commit is on the
// target (§7.1): the user pushed it by hand under gate_push never, or it
// landed another way. The record moves to current — the target holds the
// merge, so it holds every default commit — the merge is marked pushed,
// and the needs-you line goes. The pending backoff attempt is cancelled:
// the gate is open, and no sync need run.
func (e *Engine) settleSyncPushTx(tx *sql.Tx, project int64, rec *landSyncRow, commit string, now time.Time) error {
	if live, err := liveJobTx(tx, syncKey(project)); err != nil {
		return err
	} else if live != nil {
		if _, err := e.cancelTx(tx, live, "the sync merge reached the target by hand", now); err != nil {
			return err
		}
	}
	if err := writeLandSyncTx(tx, &landSyncRow{
		ProjectID: project, State: syncStateCurrent, Behind: 0,
		DefaultBranch: rec.DefaultBranch, TargetBranch: rec.TargetBranch,
		DefaultHead: rec.DefaultHead, TargetHead: rec.TargetHead,
		MergeCommit: commit, Pushed: "pushed",
	}, now); err != nil {
		return err
	}
	_, err := appendEventTx(tx, evSyncPushed, project, 0, 0,
		eventPayload{Branch: rec.TargetBranch, Commit: commit, Pushed: "pushed"}, now)
	return err
}

// StatusLandSync is one project's land-target lag as status shows it
// (§7.1): the count of default-branch commits the remote land target does
// not hold, as the last sync kept it, with the heads that sync recorded.
type StatusLandSync struct {
	ProjectID     int64  `json:"project_id"`
	DefaultBranch string `json:"default_branch"`
	TargetBranch  string `json:"target_branch"`
	Behind        int    `json:"behind"`
	DefaultHead   string `json:"default_head,omitempty"`
	TargetHead    string `json:"target_head,omitempty"`
}

// LandSyncLine words the lag line status prints on the project's line
// (§7.1); the CLI and the MCP status tool both render it.
func LandSyncLine(ls StatusLandSync) string {
	return fmt.Sprintf("land target is %d commits behind %s (project #%d)", ls.Behind, ls.DefaultBranch, ls.ProjectID)
}

// statusLandSyncsTx lists the projects with a land target set off the
// default branch whose kept count is above zero (§7.1). A project with no
// land target, or whose record names another target, or default branch,
// than the project has now, lists nothing.
func statusLandSyncsTx(tx *sql.Tx, project int64) ([]StatusLandSync, error) {
	query := `SELECT s.project_id, s.behind, s.default_branch, s.target_branch, s.default_head, s.target_head
		FROM land_syncs s JOIN projects p ON p.id = s.project_id
		WHERE p.archived_at IS NULL AND s.behind > 0`
	args := []any{}
	if project != 0 {
		query += " AND s.project_id = ?"
		args = append(args, project)
	}
	rows, err := tx.Query(query+" ORDER BY s.project_id", args...)
	if err != nil {
		return nil, fmt.Errorf("list the land target lags: %w", err)
	}
	var recs []StatusLandSync
	for rows.Next() {
		var r StatusLandSync
		if err := rows.Scan(&r.ProjectID, &r.Behind, &r.DefaultBranch, &r.TargetBranch, &r.DefaultHead, &r.TargetHead); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the land target lags: %w", err)
		}
		recs = append(recs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	var out []StatusLandSync
	for _, r := range recs {
		wanted, target, def, err := syncTargetTx(tx, r.ProjectID)
		if err != nil {
			return nil, err
		}
		// The record counts only while its branches are the present ones:
		// a record of another target, or default branch, than the project
		// has now lists nothing.
		if !wanted || r.TargetBranch != target || r.DefaultBranch != def {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// landHeadsTx reads the foreman prompt's two heads; nil when no land
// target is set off the default branch. The heads and the count ride on
// the note only while the record's branches are the present ones: a
// record of another target, or default branch, names the present branches
// with no head, as a project with no record yet.
func landHeadsTx(tx *sql.Tx, project int64) (*foreman.LandHeads, error) {
	wanted, target, def, err := syncTargetTx(tx, project)
	if err != nil || !wanted {
		return nil, err
	}
	h := &foreman.LandHeads{Default: def, Target: target}
	if r, err := landSyncTx(tx, project); err != nil {
		return nil, err
	} else if r != nil && r.TargetBranch == target && r.DefaultBranch == def {
		// The heads ride on the note only while the record's branches are
		// the present ones: a record of another target, or default branch,
		// names the present branches with no head, as no record does.
		h.DefaultHead, h.TargetHead, h.Behind = r.DefaultHead, r.TargetHead, r.Behind
	}
	return h, nil
}
