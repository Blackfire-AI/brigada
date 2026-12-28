package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// The land rule (§7.1, decided 2026-10-20): when a task is done — class
// implement, an approve verdict on its last review — and every dependency
// is landed, the engine creates one job of kind land for the batch its
// landing opens (landbatch.go), which a runner with git for the
// project's repo leases and completes with the landing record. A land-gate rule (§6.3) holds the task in the needs-you
// queue instead, naming the rule; only its dependents' landings wait on
// it. The foreman has no tool for any of this: the hold is the user's to
// release (LandApprove and LandReject below), and the
// job is the engine's own.

// landRecord is the landing record a land job's completion carries
// (§7.1): the target branch, the resulting commit, whether the check on
// the landed result passed, the push state, and — when the landing
// failed — the conflicting files or the check log. For gate_push never
// it also carries the exact push command, printed for the user; for a
// run whose after_land failed it carries that failure, reported and
// never undone (§6.3).
type landRecord struct {
	TargetBranch  string   `json:"target_branch"`
	Commit        string   `json:"commit"`
	CheckPassed   bool     `json:"check_passed"`
	Pushed        string   `json:"pushed"` // 'pushed', 'waiting' or 'local'
	PushCmd       string   `json:"push_cmd,omitempty"`
	AfterLandErr  string   `json:"after_land_error,omitempty"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	// ConflictRef is the published ref the squash was attempted on (§7.1
	// conflict rounds): the land target, or the waiting ref under the ask
	// and never gates. Decoded beside ConflictFiles; the conflict round's
	// fix grant names it.
	ConflictRef string `json:"conflict_ref,omitempty"`
	CheckLog    string `json:"check_log,omitempty"`
	// CheckFailures are the failing tests of the failed land check's
	// whole output (§5.5), absent from an older runner.
	CheckFailures *CheckFailures `json:"check_failures,omitempty"`
	// Predecessor is the target head the landing's push moved from (§7.1),
	// set when it pushed to the target; Gate the land_ready evidence.
	Predecessor string            `json:"predecessor,omitempty"`
	Gate        *landGateEvidence `json:"gate,omitempty"`
	// RetroTexts are, for a landed retro, the role files and skills its
	// squashed commit changed, read by the runner from that commit
	// (§12.3, §14.4); kept with the landing until the commit is published.
	RetroTexts []RetroText `json:"retro_texts,omitempty"`
	// CheckReusedJob is the job whose passing check the landing reused
	// (§7.1 "An identical tree is not checked again"): the squashed
	// result had the approved head's tree and the job's recorded command
	// and setup were the ones the land job would run, so no check ran
	// here. 0 when the landing ran its check, or had none to run.
	CheckReusedJob int64 `json:"check_reused_job,omitempty"`
	// CheckRan is the runner's word that this landing's own check ran and
	// passed; false when it was reused, when there was none, on a landing
	// recognized by its trailers, and from a runner that does not say. Only
	// it clears the cause of a check that could not run.
	CheckRan bool `json:"check_ran,omitempty"`
}

// pushRecord is a push phase's completion (§7.1): the land job, reused
// for the push after `brigada push approve`, reports the push's outcome
// on the landing record that already exists — the commit was squashed
// once and is not re-made. AfterLandErr carries the after_land failure
// that follows the push, reported and never undone (§6.3).
type pushRecord struct {
	TargetBranch string `json:"target_branch"`
	Commit       string `json:"commit"`
	Pushed       string `json:"pushed"` // 'pushed' on success
	AfterLandErr string `json:"after_land_error,omitempty"`
	// Predecessor is the target head the push moved from (§7.1), empty
	// when the target already held the commit; Gate the land_ready
	// evidence.
	Predecessor string            `json:"predecessor,omitempty"`
	Gate        *landGateEvidence `json:"gate,omitempty"`
}

// landHeldRecord is the payload a land job's held outcome carries
// (issue #87): the land_ready command's own hold — exit 1 — with its
// first output line as the reason.
type landHeldRecord struct {
	Outcome string `json:"outcome"` // 'held'
	Line    string `json:"line"`    // the command's first output line
	// Suspects is the suspect line the gate evidence words (§7.1 "Gate
	// evidence and batch holds"), "suspects unknown" among its answers;
	// empty when the runner reports none. The hold's reason carries it
	// after the line, verbatim.
	Suspects string `json:"suspects,omitempty"`
	// Gate is the run's evidence; the engine words the suspect line from
	// it when the runner reports none (§7.1).
	Gate *landGateEvidence `json:"gate,omitempty"`
}

// landNotReadyRecord is the payload a land job's not-ready outcome
// carries (issue #87): the command's last exit and a short reason — a
// timeout, a spawn failure — empty when the exit alone speaks.
type landNotReadyRecord struct {
	Outcome string `json:"outcome"` // 'not ready'
	Exit    int    `json:"exit"`    // the command's last exit
	Reason  string `json:"reason,omitempty"`
}

// maybeLandTaskTx runs the land rule for one task (§7.1). A task that is
// done, implement, approved and whose dependencies are all landed gets
// its land job queued; a land-gate rule that trips holds it instead. The
// rule is idempotent: a task already landed, already held, or with a live
// job on its key is left alone, so the callers that re-evaluate it — a
// dependency landing, a hold release — never queue a second job.
func (e *Engine) maybeLandTaskTx(tx *sql.Tx, taskID int64, now time.Time) error {
	_, err := e.landRuleTx(tx, taskID, now)
	return err
}

// landRuleResult is what one run of the land rule did (§7.1): queued the
// land job (JobID names it), held the task at the land gate (Reason
// names the rule), refused the landing on a stale base — the task parked
// again, Reason naming both refs (issue #124) — or nothing, the empty
// outcome, when the rule leaves the task alone.
type landRuleResult struct {
	Outcome string // LandRetryQueued, LandRetryHeld, LandRetryStaleBase or ""
	JobID   int64
	Reason  string
}

// landRuleTx is the land rule maybeLandTaskTx runs, reporting what it
// did: RetryLanding (#133) answers with it, every other caller drops it.
func (e *Engine) landRuleTx(tx *sql.Tx, taskID int64, now time.Time) (landRuleResult, error) {
	var plan int64
	if err := tx.QueryRow("SELECT plan_id FROM tasks WHERE id = ?", taskID).Scan(&plan); err != nil {
		return landRuleResult{}, fmt.Errorf("read task %d: %w", taskID, err)
	}
	landable, err := landableDoneTx(tx, taskID)
	if err != nil {
		return landRuleResult{}, err
	}
	if !landable {
		return landRuleResult{}, nil
	}
	landed, err := depsLandedTx(tx, taskID)
	if err != nil {
		return landRuleResult{}, err
	}
	if !landed {
		return landRuleResult{}, nil
	}
	project, err := PlanProjectIDTx(tx, plan)
	if err != nil {
		return landRuleResult{}, fmt.Errorf("read the project of task %d: %w", taskID, err)
	}
	var have int
	if err := tx.QueryRow("SELECT COUNT(*) FROM landings WHERE task_id = ?", taskID).Scan(&have); err != nil {
		return landRuleResult{}, fmt.Errorf("read the landing of task %d: %w", taskID, err)
	}
	if have > 0 {
		return landRuleResult{}, nil
	}
	// A land_holds row of any state — held at the gate, or rejected — means
	// the landing is already decided for this task: the rule never re-holds
	// or re-queues it. The user's release deletes the row and queues the
	// land job directly (§6.3), so a released task does not re-trip the
	// gate here.
	var held int
	if err := tx.QueryRow("SELECT COUNT(*) FROM land_holds WHERE task_id = ?", taskID).Scan(&held); err != nil {
		return landRuleResult{}, fmt.Errorf("read the land hold of task %d: %w", taskID, err)
	}
	if held > 0 {
		return landRuleResult{}, nil
	}
	if live, err := liveTaskOwnerTx(tx, taskID); err != nil {
		return landRuleResult{}, err
	} else if live != nil {
		// The land job, another of the task's jobs, or the live batch that
		// reserves the task (§12.3) already holds the key.
		return landRuleResult{}, nil
	}
	reason, err := landHoldReasonTx(tx, project, taskID)
	if err != nil {
		return landRuleResult{}, err
	}
	if reason != "" {
		if err := e.holdLandTx(tx, project, taskID, reason, now); err != nil {
			return landRuleResult{}, err
		}
		return landRuleResult{Outcome: LandRetryHeld, Reason: reason}, nil
	}
	sr, err := e.queueLandJobTx(tx, project, taskID, false, now)
	if err != nil {
		return landRuleResult{}, err
	}
	switch sr.Answer {
	case AnsCreated:
		return landRuleResult{Outcome: LandRetryQueued, JobID: sr.JobID}, nil
	case AnsPending:
		// A live batch holds the target's key, or this landing fell past
		// land_batch_max (§7.1): it waits for the next batch, which the
		// running batch's outcome forms.
		return landRuleResult{Outcome: LandRetryQueued,
			Reason: fmt.Sprintf("waits for the next land batch, behind job %d", sr.JobID)}, nil
	case "":
		// The landing record and the live key were read above, so the zero
		// answer is a refusal: queueLandJobTx parked the task, on a stale
		// base or for its commit message.
		var kind, payload string
		if err := tx.QueryRow(`SELECT kind, payload FROM events WHERE task_id = ? AND kind IN (?, ?)
			ORDER BY id DESC LIMIT 1`, taskID, evTaskBaseStale, evTaskNoCommitMessage).Scan(&kind, &payload); err != nil {
			return landRuleResult{}, fmt.Errorf("read the landing refusal of task %d: %w", taskID, err)
		}
		if kind == evTaskNoCommitMessage {
			// RetryLanding refuses such a task before it runs the rule, and
			// every other caller drops the result.
			return landRuleResult{}, nil
		}
		var p eventPayload
		_ = json.Unmarshal([]byte(payload), &p)
		return landRuleResult{Outcome: LandRetryStaleBase, Reason: p.Reason}, nil
	}
	return landRuleResult{}, nil
}

// taskApprovedTx reports whether the task's last review, after its last
// author job, was a substantive approve (§7) — the verdict that lets an
// implement task land.
func taskApprovedTx(tx *sql.Tx, taskID int64) (bool, error) {
	authorID, err := lastAuthorJobTx(tx, taskID)
	if err != nil {
		return false, err
	}
	if authorID == 0 {
		return false, nil
	}
	var reviewResult string
	err = tx.QueryRow(`SELECT COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind = 'review' AND status = 'done' AND id > ?
		ORDER BY id DESC LIMIT 1`, taskID, authorID).Scan(&reviewResult)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the last review of task %d: %w", taskID, err)
	}
	var v verdictBlock
	if json.Unmarshal([]byte(jobResultText(reviewResult)), &v) != nil {
		return false, nil
	}
	return v.Verdict == verdictApprove && len(v.Findings) >= minSubstantiveFindings, nil
}

// lastAuthorJobTx returns the task's last done work or fix job, 0 when it
// has none: the boundary of one approved head, for a restart or a fix
// that finishes moves it past everything recorded of the head before.
func lastAuthorJobTx(tx *sql.Tx, taskID int64) (int64, error) {
	var authorID int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done'`, taskID).Scan(&authorID); err != nil {
		return 0, fmt.Errorf("read the last author job of task %d: %w", taskID, err)
	}
	return authorID, nil
}

// landableDoneTx reports whether the task is one the land rule queues a
// landing for (§7.1): done, of the implement class — the one class that
// lands — and approved by its last review. The plan-closing rule's
// unlanded live work (#133) and the blocked-plan rule's stranded tasks
// (§6.2) read the same eligibility here, so the two can never disagree:
// a done task of a class that never lands never holds its plan open.
func landableDoneTx(tx *sql.Tx, taskID int64) (bool, error) {
	var state, class string
	if err := tx.QueryRow("SELECT state, class FROM tasks WHERE id = ?", taskID).Scan(&state, &class); err != nil {
		return false, fmt.Errorf("read task %d: %w", taskID, err)
	}
	if state != taskDone || !classOf(class).Lands {
		return false, nil
	}
	return taskApprovedTx(tx, taskID)
}

// depsLandedTx reports whether every dependency of taskID is landed
// (§7.1): a dependency with a landing record, or a dependency of a class
// that never lands — only implement tasks are landable, so another
// class's dependency has nothing to wait for. A landing whose push
// reached the target counts, and so does one whose push was released —
// the push job the user's approval queued is on its way. A landing
// still waiting at the push gate counts only where the dependent's own
// landing stacks onto the remote's waiting ref, on top of the
// dependency's commit, so the stack keeps its order (§7.1): the ask and
// never gates. Under auto the dependent would squash onto the target
// without the dependency's work, so it waits for the dependency's push.
func depsLandedTx(tx *sql.Tx, taskID int64) (bool, error) {
	rows, err := tx.Query("SELECT depends_on_task_id FROM task_deps WHERE task_id = ?", taskID)
	if err != nil {
		return false, fmt.Errorf("read the dependencies of task %d: %w", taskID, err)
	}
	defer rows.Close()
	var deps []int64
	for rows.Next() {
		var dep int64
		if err := rows.Scan(&dep); err != nil {
			return false, fmt.Errorf("read the dependencies of task %d: %w", taskID, err)
		}
		deps = append(deps, dep)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read the dependencies of task %d: %w", taskID, err)
	}
	for _, dep := range deps {
		landed, err := depLandedForTx(tx, taskID, dep)
		if err != nil {
			return false, err
		}
		if !landed {
			return false, nil
		}
	}
	return true, nil
}

// depLandedForTx reports whether the dependency dep of the task taskID
// is settled for that task's landing (§7.1), the one predicate
// depsLandedTx walks: a dependency of a class other than implement
// never lands, so it never blocks; an implement dependency counts with
// a landing pushed, released, or — waiting or local — while the
// dependent's own landing stacks onto the waiting ref. The blocked-plan
// rule (§6.2) reads it too, so a dependency the landing rule skips can
// never strand a dependent either.
func depLandedForTx(tx *sql.Tx, taskID, dep int64) (bool, error) {
	var class string
	if err := tx.QueryRow("SELECT class FROM tasks WHERE id = ?", dep).Scan(&class); err != nil {
		return false, fmt.Errorf("read the class of dependency %d: %w", dep, err)
	}
	if !classOf(class).Lands {
		return true, nil // never lands, so nothing waits on it
	}
	var pushed string
	err := tx.QueryRow("SELECT pushed FROM landings WHERE task_id = ?", dep).Scan(&pushed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the landing of dependency %d: %w", dep, err)
	}
	switch pushed {
	case "pushed":
		// The dependency's work is on the target.
		return true, nil
	case "waiting", "local":
		released, err := depPushReleasedTx(tx, dep)
		if err != nil {
			return false, err
		}
		if released {
			return true, nil
		}
		return dependentStacksTx(tx, taskID)
	default:
		return false, nil
	}
}

// crossPlanDepTx checks a dependency ref that names no task of the plan
// (§6.1): the id of a task of another plan counts when its work is on
// the project's land target — the task done, with a landing pushed to
// the branch land_target names, or the default branch when none is set —
// because a task of this plan builds on that branch and so starts from
// the dep's work. Such a dep is already satisfied: no edge row is
// written for it, so the plan file and recovery stay within the plan
// (§6.4). ok says it counts; why, with ok false, says why a ref that
// names a task still does not; ok false with an empty why says the ref
// is no id of any task, and the caller refuses it as it refuses a name.
func crossPlanDepTx(tx *sql.Tx, project int64, ref string) (ok bool, why string, err error) {
	id, perr := strconv.ParseInt(ref, 10, 64)
	if perr != nil || id <= 0 {
		return false, "", nil
	}
	var owner int64
	var state string
	var target, pushed sql.NullString
	qerr := tx.QueryRow(`SELECT p.project_id, t.state, l.target_branch, l.pushed
		FROM tasks t JOIN plans p ON p.id = t.plan_id
		LEFT JOIN landings l ON l.task_id = t.id
		WHERE t.id = ?`, id).Scan(&owner, &state, &target, &pushed)
	if errors.Is(qerr, sql.ErrNoRows) {
		return false, "", nil
	}
	if qerr != nil {
		return false, "", fmt.Errorf("read task %d as a dependency: %w", id, qerr)
	}
	if owner != project {
		return false, fmt.Sprintf("task %d belongs to another project", id), nil
	}
	if state != taskDone {
		return false, fmt.Sprintf("task %d is %s, not landed", id, state), nil
	}
	if !pushed.Valid {
		return false, fmt.Sprintf("task %d has not landed", id), nil
	}
	if pushed.String != "pushed" {
		return false, fmt.Sprintf("task %d has not pushed to the target yet", id), nil
	}
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return false, "", err
	}
	want := s.LandTarget
	if want == "" {
		if err := tx.QueryRow("SELECT default_branch FROM projects WHERE id = ?", project).Scan(&want); err != nil {
			return false, "", fmt.Errorf("read the default branch of project %d: %w", project, err)
		}
	}
	if target.String != want {
		return false, fmt.Sprintf("task %d landed on %s, not the project's land target %s", id, target.String, want), nil
	}
	return true, "", nil
}

// depPushReleasedTx reports whether a dependency's push was released
// (§6.3): a live land job on its key, which a task with a landing
// record holds only as the push phase brigada push approve queued, or a
// live batch that reserves the dependency beside its landing record — a
// batch's push phase (§12.3). A squash-phase reservation alone is no
// release: it holds a task with no record, and the record's write ends
// it in the same transaction. The
// engine's re-check of a push-phase land_ready hold (issue #142) is the
// one exception: a live land job that answers to a held hold re-checks
// a push still waiting, it does not release it, so a dependent under
// gate_push auto keeps waiting for the dependency's work as it always
// did.
func depPushReleasedTx(tx *sql.Tx, dep int64) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT CASE WHEN EXISTS (SELECT 1 FROM land_holds WHERE task_id = ? AND state = 'held') THEN 0
		ELSE (SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'
			AND status IN ('queued', 'leased', 'running'))
		+ (SELECT COUNT(*) FROM tasks t WHERE t.id = ?
			AND EXISTS (SELECT 1 FROM landings l WHERE l.task_id = t.id) AND `+reservedLiveBatch("t.id")+`) END`,
		dep, dep, dep).Scan(&n); err != nil {
		return false, fmt.Errorf("read the land jobs of dependency %d: %w", dep, err)
	}
	return n > 0, nil
}

// dependentStacksTx reports whether the task's own landing would stack
// onto the waiting ref (§7.1): its project's push gate is ask or never,
// the gates whose landings wait on the ref — the dependent's squash
// then lands on top of a waiting dependency's commit.
func dependentStacksTx(tx *sql.Tx, taskID int64) (bool, error) {
	project, err := TaskProjectIDTx(tx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the project of task %d: %w", taskID, err)
	}
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return false, err
	}
	gate := s.GatePush
	if gate == "" {
		gate = GateAuto // the design's default (§6.3)
	}
	return gate == GateAsk || gate == GateNever, nil
}

// landHoldAsksTx names the rules that hold a task at the land gate
// (§6.3) as hold asks (approval_stop.go), empty when the landing runs
// on: gate_land is ask; the task's tier among approval_tiers; a
// protected path the task changed; or approval_restarted with a task
// that spent a restart or a tier bump.
func landHoldAsksTx(tx *sql.Tx, project, taskID int64) ([]holdAsk, error) {
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return nil, err
	}
	var asks []holdAsk
	if s.GateLand == GateAsk {
		asks = append(asks, holdAsk{kind: holdGateLand})
	}
	// The protected-path rule matches the paths the task changed. The
	// engine works in no checkout of the task's code (product §5 rule 6),
	// so the runner records the task's real changed paths (`git diff
	// --name-only base...branch`) with the work job's result and they are
	// what the rule matches;
	// the spec and check text stand in only when no paths are recorded
	// — an older runner, or a task whose work predates the recording —
	// the same proxy the plan gate uses (§6.3).
	var spec, check, tier, changed string
	if err := tx.QueryRow("SELECT spec, COALESCE(check_cmd, ''), effective_tier, COALESCE(changed_paths, '') FROM tasks WHERE id = ?", taskID).
		Scan(&spec, &check, &tier, &changed); err != nil {
		return nil, fmt.Errorf("read task %d: %w", taskID, err)
	}
	// The effective tier counts: the escalation ladder may have moved the
	// task off the tier it was planned at.
	if slices.Contains(s.ApprovalTiers, tier) {
		asks = append(asks, holdAsk{kind: holdTier, item: tier})
	}
	paths := spec + "\n" + check
	if changed != "" {
		var real []string
		if json.Unmarshal([]byte(changed), &real) == nil {
			paths = strings.Join(real, "\n")
		}
	}
	seen := map[string]bool{}
	for _, p := range matchProtected(s.ProtectedPaths, paths) {
		if !seen[p] {
			seen[p] = true
			asks = append(asks, holdAsk{kind: holdPath, item: p})
		}
	}
	if s.ApprovalRestarted {
		restarted, err := taskSpentRestartTx(tx, taskID)
		if err != nil {
			return nil, err
		}
		if restarted {
			asks = append(asks, holdAsk{kind: holdRestart})
		}
	}
	return asks, nil
}

// landHoldReasonTx words the land-gate rules that hold a task (§6.3),
// empty when none does: the settings that hold it, then the reasons in
// the needs-you line's order, tier before paths — "held by rule
// approval_tiers, approval_protected_paths: heavy; protected paths: infra/**".
// The paths read as one item, as a plan's do.
func landHoldReasonTx(tx *sql.Tx, project, taskID int64) (string, error) {
	asks, err := landHoldAsksTx(tx, project, taskID)
	if err != nil || len(asks) == 0 {
		return "", err
	}
	var keys, words, paths []string
	pathsAt := 0
	for _, a := range asks {
		if k := holdSettingOf[a.kind]; !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
		if a.kind == holdPath {
			if len(paths) == 0 {
				pathsAt = len(words)
				words = append(words, "")
			}
			paths = append(paths, a.item)
			continue
		}
		words = append(words, a.word())
	}
	if len(paths) > 0 {
		words[pathsAt] = protectedPathsReason(paths)
	}
	return "held by rule " + strings.Join(keys, ", ") + ": " + strings.Join(words, "; "), nil
}

// taskSpentRestartTx reports whether the task spent a restart or a tier
// bump (§6.3): any restart job — an explicit restart, an escalation's
// effort step or tier step all queue one (§5.6, §8) — or a
// task_tier_bumped event.
func taskSpentRestartTx(tx *sql.Tx, taskID int64) (bool, error) {
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1", taskID).Scan(&n); err != nil {
		return false, fmt.Errorf("count the restarts of task %d: %w", taskID, err)
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRow("SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?", taskID, evTaskTierBumped).Scan(&n); err != nil {
		return false, fmt.Errorf("count the tier bumps of task %d: %w", taskID, err)
	}
	return n > 0, nil
}

// holdLandTx holds a task at the land gate (§6.3): the land_holds row is
// the hold — the task stays done, since its work is finished and only its
// dependents' landings wait on it — and the event names the rule for the
// history and the needs-you queue. The foreman has no tool to release or
// pass the gate; the user's release deletes the row (next to this).
func (e *Engine) holdLandTx(tx *sql.Tx, project, taskID int64, reason string, now time.Time) error {
	if _, err := tx.Exec(`INSERT INTO land_holds (task_id, reason, created_at) VALUES (?, ?, ?)`,
		taskID, reason, fmtTime(now)); err != nil {
		return fmt.Errorf("hold task %d at the land gate: %w", taskID, err)
	}
	_, err := appendEventTx(tx, evTaskLandHeld, project, taskID, 0,
		eventPayload{Status: taskDone, Reason: boundNote(reason)}, now)
	return err
}

// clearLandHoldTx drops a held land-gate hold of the task once its landing
// is settled, by trailer or by the land job (§6.3): the landing is done,
// so the needs-you line that waited on it goes too. A land_ready hold the
// engine releases here is the re-check's own release (issue #142): the
// gate passed on the re-check the hold queued, or the landing settled
// beside the hold — a trailer landed the task under it — and the event
// that records it is distinct from the user's release. That event's
// re-check, when one is still live under the hold, is cancelled with the
// hold: its landing is settled. A rejected row stays, as LandReject
// leaves it, so the rule never re-holds the task.
func (e *Engine) clearLandHoldTx(tx *sql.Tx, project, taskID int64, now time.Time) error {
	reason, held, err := heldLandHoldTx(tx, taskID)
	if err != nil {
		return err
	}
	if !held {
		return nil
	}
	if _, err := tx.Exec(`DELETE FROM land_holds WHERE task_id = ? AND state = 'held'`, taskID); err != nil {
		return fmt.Errorf("clear the land hold of task %d: %w", taskID, err)
	}
	if !landReadyHold(reason) {
		return nil
	}
	if _, err := appendEventTx(tx, evTaskLandRecheckReleased, project, taskID, 0,
		eventPayload{Status: taskDone, Reason: boundNote("land_ready passed; the engine released the hold")}, now); err != nil {
		return err
	}
	// A landing that settled beside the hold — most often a detected
	// trailer — leaves the hold's re-check live with nothing left to
	// check; a re-check whose own landing just recorded is already done
	// and reads as no live job here.
	if live, err := liveJobTx(tx, fmt.Sprintf("task:%d", taskID)); err != nil {
		return err
	} else if live != nil && live.Kind == KindLand {
		if _, err := e.cancelTx(tx, live, "the landing settled beside the land_ready hold", now); err != nil {
			return err
		}
	}
	return nil
}

// landReadyHold reports whether a land-gate hold's reason is the
// land_ready rule's (issue #87): the gate's exit 1, whose release by an
// approval re-queues the landing with the gate skipped rather than
// re-running the command. Every other hold releases as it always has.
func landReadyHold(reason string) bool {
	return strings.HasPrefix(reason, "held by rule land_ready")
}

// queueLandJobTx queues the task's landing (§7.1): the batch formation
// (formLandBatchTx) on the project's land-batch key, so the
// one-live-job-per-key rule makes a repeat coalesce and the batch takes
// every other landing ready for the target. No worker and no agent; the
// git label is what a runner offers to take it. A task that already has
// a landing record — its own land job landed it, or a detected trailer
// did — has nothing left to squash, so no land job is queued for it; a
// task a live batch reserves (§12.3) coalesces behind that batch.
// skipLandReady marks the landing an approval of the land_ready gate's
// hold, or the engine's passing re-check of it, releases (issue #87, §7.1
// "Deciding a batch hold"): the task's land_skip_ready is set and the
// landing joins one next batch, whose grant exempts this member from the
// command — the other members stay subject to it. The submit's answer says what happened: created with the new
// job, pending behind the live job or batch that holds the key, or the
// zero answer for a task already landed. A task whose
// recorded base is a superseded round of its stacked dependency is
// refused here (issue #124): never landed on the old round — the task
// parks at needs_foreman with an event naming both refs, whichever path
// queued the landing, the rule's own or an approval's release — and the
// zero answer says no job. A task with no commit message is refused the
// same way (§7.1).
func (e *Engine) queueLandJobTx(tx *sql.Tx, project, taskID int64, skipLandReady bool, now time.Time) (SubmitResult, error) {
	var have int
	if err := tx.QueryRow("SELECT COUNT(*) FROM landings WHERE task_id = ?", taskID).Scan(&have); err != nil {
		return SubmitResult{}, fmt.Errorf("read the landing of task %d: %w", taskID, err)
	}
	if have > 0 {
		return SubmitResult{}, nil
	}
	if b, err := reservedBatchTx(tx, taskID); err != nil {
		return SubmitResult{}, err
	} else if b != nil {
		return SubmitResult{Answer: AnsPending, JobID: b.ID}, nil
	}
	if park, _, err := e.landRefusalTx(tx, project, taskID, now); err != nil {
		return SubmitResult{}, err
	} else if park != nil {
		return SubmitResult{}, park()
	}
	if skipLandReady {
		if err := markLandSkipReadyTx(tx, taskID, now); err != nil {
			return SubmitResult{}, err
		}
	}
	return e.formLandBatchTx(tx, project, taskID, now)
}

// queuePushJobTx creates the push phase's land job (§7.1): the land job
// reused for a landing already recorded — the squash happened once, so
// the grant carries the recorded commit and pushes, no new squash.
// skipLandReady marks the job an approval of the push-phase land_ready
// hold queues (issue #87): the runner runs no command and pushes.
func (e *Engine) queuePushJobTx(tx *sql.Tx, project, taskID int64, skipLandReady bool, now time.Time) (SubmitResult, error) {
	return e.submitTx(tx, SubmitParams{
		Key:           fmt.Sprintf("task:%d", taskID),
		ProjectID:     project,
		TaskID:        taskID,
		Kind:          KindLand,
		Mode:          ModeFresh,
		Prompt:        "", // no worker
		Labels:        []string{"git"},
		SkipLandReady: skipLandReady,
	}, now)
}

// releaseDependentLandsTx re-runs the land rule for the tasks that depend
// on a task that just landed (§7.1): a dependent that waited on this
// dependency now has it landed, so its own landing may proceed. A task
// parked with a link to it gets its wait_over first (§6.1).
func (e *Engine) releaseDependentLandsTx(tx *sql.Tx, landed int64, now time.Time) error {
	// A parked task that waits for this one (§6.1) learns it landed: one
	// wait_over per link, each waking the foreman.
	if err := e.waitOverTx(tx, landed, now); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT d.task_id FROM task_deps d JOIN tasks t ON t.id = d.task_id
		WHERE d.depends_on_task_id = ? AND t.state = ? ORDER BY d.task_id`, landed, taskDone)
	if err != nil {
		return fmt.Errorf("read the dependents of task %d: %w", landed, err)
	}
	defer rows.Close()
	var deps []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("read the dependents of task %d: %w", landed, err)
		}
		deps = append(deps, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the dependents of task %d: %w", landed, err)
	}
	rows.Close()
	for _, id := range deps {
		if err := e.maybeLandTaskTx(tx, id, now); err != nil {
			return err
		}
	}
	return nil
}

// statusLandHoldsTx is the needs-you entries of the tasks held at the
// land gate (§6.3, §10): the task stays done — only its landing waits —
// so the entry names the hold's rule beside the task's done state.
func statusLandHoldsTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	query := `SELECT h.task_id, t.title, t.plan_id, t.state, h.reason
		FROM land_holds h JOIN tasks t ON t.id = h.task_id JOIN plans p ON p.id = t.plan_id
		WHERE h.state = 'held' AND NOT EXISTS (SELECT 1 FROM landings l WHERE l.task_id = h.task_id AND l.pushed IN ('pushed', 'local'))
			AND p.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)`
	args := []any{}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY h.task_id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the land-gate holds: %w", err)
	}
	defer rows.Close()
	var items []NeedsYouItem
	for rows.Next() {
		var it NeedsYouItem
		var state, reason string
		if err := rows.Scan(&it.ID, &it.Title, &it.PlanID, &state, &reason); err != nil {
			return nil, fmt.Errorf("list the land-gate holds: %w", err)
		}
		it.Kind = "task"
		it.State = state
		it.Reason = fmt.Sprintf("%s; release: brigada land approve %d; change the rule: brigada land approve --and-stop-asking %d",
			reason, it.ID, it.ID)
		items = append(items, it)
	}
	return items, rows.Err()
}

// validate reports a landing record the engine will not store as a
// success: an empty target branch or commit, or a push state outside the
// landings table's vocabulary. A malformed record parks the task instead
// of failing the completion's transaction and leaving the runner to
// retry forever.
func (r landRecord) validate() error {
	switch {
	case r.TargetBranch == "":
		return errors.New("the landing record names no target branch")
	case r.Commit == "":
		return errors.New("the landing record names no commit")
	case r.Pushed != "" && r.Pushed != "pushed" && r.Pushed != "waiting" && r.Pushed != "local":
		return fmt.Errorf("the landing record's push state %q is not pushed, waiting or local", r.Pushed)
	}
	return nil
}

// landCompletedTx applies a land job's completion (§7.1): the landing
// record the runner reported, or — when the task already has a landing
// waiting at the push gate — the push phase's completion, which updates
// that same record in place. A conflict sends the task back to its author
// for a conflict round while it has one left, and parks it at
// needs_foreman with the files once they are spent; a failed check on the
// landed result parks it with the check log. Nothing is pushed either way.
// Success keeps the task done and marks it landed.
func (e *Engine) landCompletedTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	// A batch job settles every member it owns (§7.1 "Running a batch"),
	// its reservations standing until each member's outcome is written so
	// no formation in this transaction reserves a member twice; then
	// every member is released once, and the batch's outcome re-runs the
	// rule, forming the next batch from whatever is still ready.
	if isLandBatchKey(job.Key) {
		members, _, err := landBatchMembersTx(tx, job.ID)
		if err != nil {
			return err
		}
		if len(members) > 0 {
			if err := e.landBatchCompletedTx(tx, job, members, c, now); err != nil {
				return err
			}
			return e.endLandBatchTx(tx, job, now)
		}
	}
	if err := releaseLandBatchTx(tx, job.ID); err != nil {
		return err
	}
	if err := e.landOutcomeTx(tx, job, c, now); err != nil {
		return err
	}
	return e.endLandBatchTx(tx, job, now)
}

// landOutcomeTx applies one land job's outcome to its task (§7.1), the
// body of landCompletedTx.
func (e *Engine) landOutcomeTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	switch c.Outcome {
	case OutcomeLandHeld:
		return e.landHeldTx(tx, job, c, now)
	case OutcomeLandNotReady:
		return e.landNotReadyTx(tx, job, c, now)
	case OutcomeLandReady:
		return e.landRecheckPassedTx(tx, job, c, now)
	}
	if c.Error != "" {
		return e.landErrorTx(tx, job, c, now)
	}
	return e.landRecordTx(tx, job, c, now)
}

// landErrorTx applies a land job's error to its task (§7.1): the runner
// could not attempt the landing, or lost it partway. A batch applies it
// to every member it leaves unsettled.
func (e *Engine) landErrorTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	// A push rejected because the target moved, for a task whose
	// landing is already recorded as pushed — by its trailer on the
	// default branch — leaves nothing for the foreman.
	if existing, err := landingTx(tx, job.TaskID); err != nil {
		return err
	} else if existing != nil && existing.Pushed == "pushed" && pushRejected(c.Error) {
		// The trailer scan may have settled the task while this job
		// was live, leaving the plan open; the job's end closes it.
		return e.finishLandPlanTx(tx, job, now)
	}
	// The runner could not attempt the landing at all (git failed):
	// an environment failure — a fetch that cannot reach the remote,
	// refused credentials, a check that could not run, a lost runner —
	// parks under its cause key
	// and wakes once per cause (issue #116); anything else waits for
	// the foreman like any failure, one wake per task.
	key, words, env, err := landEnvCauseTx(tx, job, c)
	if err != nil {
		return err
	}
	if env {
		return e.landEnvFailedTx(tx, job, key, words, c.Error, now)
	}
	return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: boundNote(c.Error)}, now)
}

// landRecordTx applies a one-task land job's record (§7.1): the push
// phase's, or the landing's own.
func (e *Engine) landRecordTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	// The push phase reuses the land job (§7.1): the landing record
	// already exists — pushed = waiting — and this completion is the
	// push's, decoded and applied to that record, never re-squashed.
	if existing, err := landingTx(tx, job.TaskID); err != nil {
		return err
	} else if existing != nil {
		var pr pushRecord
		if err := json.Unmarshal([]byte(c.Result), &pr); err != nil {
			return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: "unreadable push record"}, now)
		}
		return e.pushCompletedTx(tx, job, existing, pr, now)
	}
	var rec landRecord
	if err := json.Unmarshal([]byte(c.Result), &rec); err != nil {
		return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: "unreadable landing record"}, now)
	}
	switch {
	case len(rec.ConflictFiles) > 0:
		return e.landConflictTx(tx, job, rec, now)
	case !rec.CheckPassed:
		return e.landCheckFailedTx(tx, job, rec, now)
	default:
		if err := rec.validate(); err != nil {
			return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: boundNote(err.Error())}, now)
		}
		// The gate's pass may verify a baseline (§7.1), judged before the
		// landing's own publication leaves the checked head.
		if err := noteLandBaselineTx(tx, job.ProjectID, rec.TargetBranch, rec.Gate, now); err != nil {
			return err
		}
		if err := e.landSucceededTx(tx, job, rec, now); err != nil {
			return err
		}
		if rec.Pushed != "pushed" {
			return nil
		}
		return recordLandPublicationTx(tx, job.ProjectID, rec.TargetBranch, job.ID, landPublication{
			Predecessor: rec.Predecessor, Final: rec.Commit,
			Members: []landPublicationMember{{TaskID: job.TaskID, Commit: rec.Commit}}}, now)
	}
}

// landingRow is one landings row as the engine reads it (§7.1): the
// landing record the land job wrote, and the push phase updates.
type landingRow struct {
	TaskID         int64
	TargetBranch   string
	Commit         string
	Pushed         string
	PushCmd        string
	AfterLandError string
}

// landingTx reads the task's landing record; nil, nil when it has none.
func landingTx(tx *sql.Tx, taskID int64) (*landingRow, error) {
	l := &landingRow{TaskID: taskID}
	err := tx.QueryRow(`SELECT target_branch, commit_sha, pushed, push_cmd, after_land_error
		FROM landings WHERE task_id = ?`, taskID).
		Scan(&l.TargetBranch, &l.Commit, &l.Pushed, &l.PushCmd, &l.AfterLandError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the landing of task %d: %w", taskID, err)
	}
	return l, nil
}

// relandStaleWaitingTx forgets the other landings of the target that
// sat on a waiting ref the runner has just deleted as stale (§7.1) —
// waiting at the push gate, or left to the user under gate_push never
// with a push command that fetches that ref: their commits are gone
// from the remote, so they stop showing "waits to push" or "push by
// hand" and the land rule queues each task again. The landing that
// follows never pushes without the user's yes: its grant keeps the push
// gate at ask while the gate is auto (heldPushTx). A landing with a live
// land job — its push already released — is left for that job, as the
// push approval leaves it. The drop itself settles the engine's stale
// mark of the ref (issue #205): the ref is gone, so the next land job of
// the target stacks on whatever it finds.
func (e *Engine) relandStaleWaitingTx(tx *sql.Tx, job *jobRow, target string, now time.Time) error {
	if err := e.clearStaleLandRefTx(tx, job.ProjectID, target); err != nil {
		return err
	}
	if err := endLostLandLeasesTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	return e.forgetWaitingLandingsTx(tx, job.ProjectID, target, job.TaskID, now)
}

// forgetWaitingLandingsTx forgets the waiting and local landings of one
// target (§7.1) — the ones that sat on a waiting ref now known stale —
// and re-runs the land rule for each task, so every forgotten landing is
// queued again and waits at the push gate for the user's yes (heldPushTx
// keeps it there under auto). except, when not 0, names a task whose
// landing the caller has already settled. A landing with a live land
// job — its push already released — is left for that job, as the push
// approval leaves it.
func (e *Engine) forgetWaitingLandingsTx(tx *sql.Tx, project int64, target string, except int64, now time.Time) error {
	rows, err := tx.Query(`SELECT l.task_id FROM landings l WHERE l.project_id = ? AND l.target_branch = ?
		AND l.pushed IN ('waiting', 'local') AND l.task_id <> ?
		AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.task_id = l.task_id AND j.kind = 'land'
			AND j.status IN ('queued', 'leased', 'running'))
		AND NOT `+reservedLiveBatch("l.task_id")+`
		ORDER BY l.task_id`, project, target, except)
	if err != nil {
		return fmt.Errorf("list the landings on the stale waiting ref: %w", err)
	}
	var tasks []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("list the landings on the stale waiting ref: %w", err)
		}
		tasks = append(tasks, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("list the landings on the stale waiting ref: %w", err)
	}
	for _, id := range tasks {
		if _, err := tx.Exec("DELETE FROM landings WHERE task_id = ?", id); err != nil {
			return fmt.Errorf("forget the stale landing of task %d: %w", id, err)
		}
		// A forgotten retro landing's outside findings no longer stand
		// (§14.2); its landing written again records them anew.
		if err := withdrawRetroOutsideTx(tx, project, id, now); err != nil {
			return err
		}
		if err := e.maybeLandTaskTx(tx, id, now); err != nil {
			return err
		}
	}
	// Forgetting the stack may leave a behind-stack sync with nothing to
	// wait for (§7.1): wake it to merge at once.
	return e.wakeBehindStackSyncTx(tx, project, now)
}

// forgetRestartedLandingTx drops the landing a restart leaves behind
// (issue #205): a task whose landing waited at the push gate, or sat
// local under gate_push never, kept its landings row through the
// restart, and the row refused the reworked head its own landing — the
// rule reads one record per task — while push approve still released the
// pre-restart commit. The row goes, and its land_holds rows go with it:
// a hold — a push-phase land_ready hold whose rejected re-check parked
// the task under it — decided the forgotten landing, and read as the
// new head's decision it would refuse the new head a landing while
// offering LandApprove a task that is no longer done and approved. A
// pushed record is history and stays, and a local one under a gate no
// longer never stays too — its hand push command is still exact. The
// waiting ref still holds the forgotten commit beneath every landing
// stacked above it, so the ref is stale as a whole: the target's other
// waiting and local landings are forgotten with it — exactly as
// relandStaleWaitingTx forgets them after a runner dropped a stale ref
// — and the target is marked, so the next land job of it deletes the
// ref before stacking (stale_land_refs). A landing whose push was
// already released — a live land job on the task — is left to that job,
// as the push approval leaves it.
func (e *Engine) forgetRestartedLandingTx(tx *sql.Tx, taskID int64, now time.Time) error {
	var project int64
	var target, pushed, commit string
	err := tx.QueryRow("SELECT project_id, target_branch, pushed, commit_sha FROM landings WHERE task_id = ?", taskID).
		Scan(&project, &target, &pushed, &commit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the landing of task %d: %w", taskID, err)
	}
	if pushed == "pushed" {
		return nil // history: the work is on the target
	}
	if pushed == "local" {
		s, err := projectApprovalTx(tx, project)
		if err != nil {
			return err
		}
		if s.GatePush != GateNever {
			return nil // the gate moved on; the recorded hand push stands
		}
	}
	if live, err := liveLandJobTx(tx, taskID); err != nil {
		return err
	} else if live {
		return nil // the push is already released; its job finishes it
	}
	if _, err := tx.Exec("DELETE FROM landings WHERE task_id = ?", taskID); err != nil {
		return fmt.Errorf("forget the restarted landing of task %d: %w", taskID, err)
	}
	// The restarted retro's findings followed the forgotten landing
	// (§14.2): they no longer stand.
	if err := withdrawRetroOutsideTx(tx, project, taskID, now); err != nil {
		return err
	}
	// The holds decided the landing that is gone; the new head's landing
	// is a new question for the gate, held anew if a rule still trips.
	if _, err := tx.Exec("DELETE FROM land_holds WHERE task_id = ?", taskID); err != nil {
		return fmt.Errorf("drop the land holds of task %d with its forgotten landing: %w", taskID, err)
	}
	if err := e.markStaleLandRefTx(tx, project, target, commit, now); err != nil {
		return err
	}
	return e.forgetWaitingLandingsTx(tx, project, target, taskID, now)
}

// markStaleLandRefTx records that the target's waiting ref is stale. A
// non-empty commit bounds the drop to a ref that still contains that commit
// while the target lacks it. Marks never narrow: an unconditional mark stays
// unconditional, and different commits widen the mark to unconditional.
func (e *Engine) markStaleLandRefTx(tx *sql.Tx, project int64, target, commit string, now time.Time) error {
	var value any
	if commit != "" {
		value = commit
	}
	if _, err := tx.Exec(`INSERT INTO stale_land_refs (project_id, target_branch, commit_sha, created_at)
		VALUES (?, ?, ?, ?) ON CONFLICT (project_id, target_branch) DO UPDATE SET
		created_at = excluded.created_at,
		commit_sha = CASE
			WHEN stale_land_refs.commit_sha IS NULL OR excluded.commit_sha IS NULL THEN NULL
			WHEN stale_land_refs.commit_sha = excluded.commit_sha THEN stale_land_refs.commit_sha
			ELSE NULL END`,
		project, target, value, fmtTime(now)); err != nil {
		return fmt.Errorf("mark the waiting ref of %s stale: %w", target, err)
	}
	return nil
}

// clearStaleLandRefTx drops the stale-ref mark once the ref is settled
// (issue #205): a landing of the target re-made the ref, so the next
// land job stacks on it as it lies, or a runner reports it deleted the
// ref itself.
func (e *Engine) clearStaleLandRefTx(tx *sql.Tx, project int64, target string) error {
	if _, err := tx.Exec("DELETE FROM stale_land_refs WHERE project_id = ? AND target_branch = ?",
		project, target); err != nil {
		return fmt.Errorf("clear the stale waiting ref of %s: %w", target, err)
	}
	return nil
}

// staleLandRefTx reads the target's stale-ref mark and its optional commit.
func staleLandRefTx(tx *sql.Tx, project int64, target string) (bool, string, error) {
	var commit sql.NullString
	err := tx.QueryRow("SELECT commit_sha FROM stale_land_refs WHERE project_id = ? AND target_branch = ?",
		project, target).Scan(&commit)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("read the stale waiting ref of %s: %w", target, err)
	}
	return true, commit.String, nil
}

// pushRejected reports whether a land job's error is git rejecting a push
// because the target moved.
func pushRejected(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "rejected") || strings.Contains(msg, "non-fast-forward")
}

// landEnvCheck is the environment class of a land check that could not run
// on any of its runs (§5.5).
const landEnvCheck = "check"

// landEnvClass names the environment class of a failed landing's error
// (issue #116). A check that could not run (§5.5) is read from its kind
// before any word of the message. Then come the message's words: a remote
// that cleanly lacks the recorded default branch,
// the auth markers git prints for refused credentials, the network's own
// words for a host that will not resolve or answer, the remote's
// operations — clone, fetch, the look-before-fetch — and, when
// the message names none, the kinds the completing side already sorted:
// an infra failure is the network, a failed setup is the setup, a lost
// runner is the runner. "" when nothing marks the error as the
// environment's: the failure is then the landing's own — a conflict, a
// moved head — and keeps waking per task. The markers carry their
// trailing space where a word alone could match another's part ("clone"
// in "the landing clone").
func landEnvClass(kind, msg string) string {
	if kind == ErrorKindCheckEnv {
		return landEnvCheck
	}
	if _, ok := MissingDefaultBranchName(msg); ok {
		return "remote"
	}
	m := strings.ToLower(msg)
	for _, s := range []string{
		"authentication failed", "could not read username", "invalid username or password",
		"permission denied", "credentials", "terminal prompts disabled",
	} {
		if strings.Contains(m, s) {
			return "auth"
		}
	}
	for _, s := range []string{
		"could not resolve host", "name or service not known", "network is unreachable",
		"connection timed out", "connection refused", "connection reset", "couldn't connect",
		"timed out", "temporary failure in name resolution", "ssl", "tls",
	} {
		if strings.Contains(m, s) {
			return "network"
		}
	}
	// A rejected push is the target moving under the landing, the
	// landing's own failure: git's "(fetch first)" hint must not read as
	// the remote's fetch failing.
	if pushRejected(m) {
		return ""
	}
	for _, s := range []string{"clone ", "fetch ", "ls-remote", "look for ", "could not read from remote repository"} {
		if strings.Contains(m, s) {
			return "remote"
		}
	}
	switch kind {
	case ErrorKindInfra:
		return "network"
	case ErrorKindSetup:
		return "setup"
	case "runner_lost":
		return "runner"
	}
	return ""
}

// landEnvCauseTx is the one helper that classifies a failed landing as
// environmental and derives its cause key (issue #116): the error class
// plus the shared resource it fails on — the project's remote, every
// task of a project landing on the one repo — so the same environment
// failing task after task yields the same key. ok is false when the
// failure is the landing's own content; words names the class and the
// resource for the wake's line and the needs-you queue, and for a check
// that could not run the land job whose log check_log reads.
func landEnvCauseTx(tx *sql.Tx, job *jobRow, c Completion) (key, words string, ok bool, err error) {
	class := landEnvClass(c.ErrorKind, c.Error)
	if class == "" {
		return "", "", false, nil
	}
	var repo string
	if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", job.ProjectID).Scan(&repo); err != nil {
		return "", "", false, fmt.Errorf("read the repo of project %d: %w", job.ProjectID, err)
	}
	what := ""
	switch class {
	case "auth":
		what = fmt.Sprintf("the remote %s refused the landing's credentials", RedactRepoURL(repo))
	case "network":
		what = fmt.Sprintf("the landing cannot reach the remote %s", RedactRepoURL(repo))
	case "remote":
		what = fmt.Sprintf("the remote %s failed the landing", RedactRepoURL(repo))
	case "setup":
		what = fmt.Sprintf("the landing's setup failed on %s", RedactRepoURL(repo))
	case landEnvCheck:
		what = fmt.Sprintf("something the landing check needs is missing or exhausted (land job %d)", job.ID)
	case "runner":
		what = "the landing kept losing its runner"
	}
	return class + ":" + RedactRepoURL(repo), what + ": " + boundNote(c.Error), true, nil
}

// landEnvEpisodeOpenTx reports whether the cause key's wake episode is
// still active (issue #116): the latest of its land_env_failed and
// land_env_recovered events is the failure, and a task it parked — other
// than except, the task parking now — is still parked at needs_foreman.
// An episode whose every task was restarted or landed has ended, however
// the tasks left: a failure after that opens a new episode and wakes
// anew.
func landEnvEpisodeOpenTx(tx *sql.Tx, key string, except int64) (bool, error) {
	var kind string
	err := tx.QueryRow(`SELECT kind FROM events
		WHERE kind IN (?, ?) AND json_extract(payload, '$.cause') = ?
		ORDER BY id DESC LIMIT 1`, evLandEnvFailed, evLandEnvRecovered, key).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the cause events of %s: %w", key, err)
	}
	if kind != evLandEnvFailed {
		return false, nil
	}
	var parked int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tasks
		WHERE land_env_cause = ? AND state = ? AND id <> ?`, key, taskNeedsForeman, except).Scan(&parked); err != nil {
		return false, fmt.Errorf("read the tasks parked on the land cause %s: %w", key, err)
	}
	return parked > 0, nil
}

// landEnvParkedTask is one task an environmental land cause holds parked
// (issue #116), for the listings the wake's line and the needs-you queue
// render.
type landEnvParkedTask struct {
	id    int64
	title string
}

// landEnvParkedTx lists the tasks parked at needs_foreman on a cause key
// (issue #116), in id order — the listing the one wake carries, so every
// task the same environment failed is named in it.
func landEnvParkedTx(tx *sql.Tx, key string) ([]landEnvParkedTask, error) {
	rows, err := tx.Query(`SELECT id, COALESCE(title, '') FROM tasks
		WHERE land_env_cause = ? AND state = ? ORDER BY id`, key, taskNeedsForeman)
	if err != nil {
		return nil, fmt.Errorf("list the tasks parked on the land cause %s: %w", key, err)
	}
	defer rows.Close()
	var tasks []landEnvParkedTask
	for rows.Next() {
		var t landEnvParkedTask
		if err := rows.Scan(&t.id, &t.title); err != nil {
			return nil, fmt.Errorf("list the tasks parked on the land cause %s: %w", key, err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// landEnvList words the parked tasks of a cause (issue #116) for the
// wake's event line: "task 12 (fix the auth), task 14 (add the test)".
func landEnvList(tasks []landEnvParkedTask) string {
	parts := make([]string, 0, len(tasks))
	for _, t := range tasks {
		parts = append(parts, fmt.Sprintf("task %d (%s)", t.id, oneLine(t.title, 60)))
	}
	return cutRune(strings.Join(parts, ", "), 600)
}

// landEnvFailedTx parks a task an environment failure defeated and wakes
// the foreman once per cause (issue #116): the task parks at
// needs_foreman under the cause key, its task_land_failed event keeps
// the log's per-task record, and the cause's first failure — an episode
// no live task holds — appends the land_env_failed event to the inbox
// and wakes a turn with it, the line listing every task the cause parks.
// A failure on an active cause attaches to that wake: no second event,
// no second turn, the task joined the listing the wake already carries.
func (e *Engine) landEnvFailedTx(tx *sql.Tx, job *jobRow, key, words, failure string, now time.Time) error {
	open, err := landEnvEpisodeOpenTx(tx, key, job.TaskID)
	if err != nil {
		return err
	}
	failed := eventPayload{Status: taskNeedsForeman, Reason: boundNote(failure), Cause: key}
	if err := e.parkTaskTx(tx, job.TaskID, &key, evTaskLandFailed, failed, now); err != nil {
		return fmt.Errorf("park task %d on the land cause: %w", job.TaskID, err)
	}
	if _, err := appendEventTx(tx, evTaskLandFailed, job.ProjectID, job.TaskID, job.ID, failed, now); err != nil {
		return err
	}
	if open {
		// Attached to the wake the episode already emitted: the listing
		// the turn carries grows by this task while the turn still
		// waits to be leased.
		return e.attachLandEnvWakeTx(tx, key, now)
	}
	if err := inboxEventTx(tx, evLandEnvFailed, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Status: taskNeedsForeman, Cause: key, Reason: boundNote(words)}, now); err != nil {
		return err
	}
	return e.wakeForemanTx(tx, job.ProjectID, now)
}

// attachLandEnvWakeTx grows the one wake an active land cause already
// emitted (issue #116): a task that joined the cause is listed in the
// turn that carries the cause's event, so long as that turn still waits
// to be leased — a turn already running keeps the prompt its runner
// took, and the queue's cause line lists the late tasks either way.
func (e *Engine) attachLandEnvWakeTx(tx *sql.Tx, key string, now time.Time) error {
	var job int64
	err := tx.QueryRow(`SELECT i.job_id FROM foreman_inbox i JOIN events ev ON ev.id = i.event_id
		WHERE i.state = ? AND ev.kind = ? AND json_extract(ev.payload, '$.cause') = ?
		ORDER BY i.event_id DESC LIMIT 1`, inboxDelivered, evLandEnvFailed, key).Scan(&job)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the wake of the land cause %s: %w", key, err)
	}
	var project int64
	var status string
	if err := tx.QueryRow("SELECT project_id, status FROM jobs WHERE id = ?", job).Scan(&project, &status); err != nil {
		return fmt.Errorf("read the wake job %d of the land cause %s: %w", job, key, err)
	}
	if status != "queued" {
		return nil
	}
	inbox, err := inboxRowsTx(tx, project, inboxDelivered, job)
	if err != nil {
		return err
	}
	prompt, err := foremanPromptTx(tx, e.cfg.Review.Family, project, inbox, now)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE jobs SET prompt = ? WHERE id = ? AND status = 'queued'", prompt, job); err != nil {
		return fmt.Errorf("grow the wake %d of the land cause %s: %w", job, key, err)
	}
	return nil
}

// recoverLandEnvCausesTx ends the wake episodes a landing's success
// settles (issue #116): a landing that succeeded — by the land job, its
// push, or a trailer the runner detected — proved the environment the
// failed landings blamed, so every cause of the project whose episode is
// still open gets its land_env_recovered event, log only, and a
// recurrence after it wakes anew. The cause of a check that could not run
// ends only when checkRan says that the landing's own check ran and passed:
// a push, a trailer or a reused check says nothing of what the check needs.
func (e *Engine) recoverLandEnvCausesTx(tx *sql.Tx, project int64, checkRan bool, now time.Time) error {
	rows, err := tx.Query(`SELECT cause FROM (
			SELECT json_extract(payload, '$.cause') AS cause, MAX(id) AS last
			FROM events WHERE project_id = ? AND kind IN (?, ?) GROUP BY cause)
		JOIN events e ON e.id = last WHERE e.kind = ?`,
		project, evLandEnvFailed, evLandEnvRecovered, evLandEnvFailed)
	if err != nil {
		return fmt.Errorf("list the open land causes of project %d: %w", project, err)
	}
	var causes []string
	for rows.Next() {
		var cause sql.NullString
		if err := rows.Scan(&cause); err != nil {
			rows.Close()
			return fmt.Errorf("list the open land causes of project %d: %w", project, err)
		}
		if strings.HasPrefix(cause.String, landEnvCheck+":") && !checkRan {
			continue
		}
		if cause.Valid && cause.String != "" {
			causes = append(causes, cause.String)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("list the open land causes of project %d: %w", project, err)
	}
	rows.Close()
	for _, cause := range causes {
		if _, err := appendEventTx(tx, evLandEnvRecovered, project, 0, 0,
			eventPayload{Cause: cause, Reason: "a landing of the project succeeded again"}, now); err != nil {
			return err
		}
	}
	return nil
}

// landSucceededTx marks the task landed (§7.1): the landing record is
// written — the engine's "landed" mark, carrying the push state the
// gate made (pushed, waiting at the push gate, or local with the exact
// push command) and any after_land failure — and the dependents'
// landings are re-evaluated. The task stays done.
func (e *Engine) landSucceededTx(tx *sql.Tx, job *jobRow, rec landRecord, now time.Time) error {
	pushed := rec.Pushed
	if pushed == "" {
		pushed = "waiting"
	}
	if _, err := tx.Exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, push_cmd, after_land_error,
		check_reused_job, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.TaskID, job.ProjectID, rec.TargetBranch, rec.Commit, pushed, rec.PushCmd, rec.AfterLandErr,
		rec.CheckReusedJob, fmtTime(now)); err != nil {
		return fmt.Errorf("record the landing of task %d: %w", job.TaskID, err)
	}
	// A retro's texts wait with its landing for the commit's publication
	// (§14.4), which may be this landing's own push, applied below.
	if err := keepRetroTextsTx(tx, job.TaskID, rec.RetroTexts); err != nil {
		return err
	}
	// A landing whose job carried the stale-ref mark spends it (issue
	// #205): this job deleted the ref before it stacked, so the next
	// land job of the target stacks on the ref as it lies. A job leased
	// before the mark was set carries none and leaves the mark standing.
	if job.DropWaitingRef {
		if err := e.clearStaleLandRefTx(tx, job.ProjectID, rec.TargetBranch); err != nil {
			return err
		}
	}
	if err := e.clearLandHoldTx(tx, job.ProjectID, job.TaskID, now); err != nil {
		return err
	}
	if _, err := appendEventTx(tx, evTaskLanded, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Status: taskDone, Branch: rec.TargetBranch, Commit: rec.Commit, Pushed: pushed,
			PushCmd: rec.PushCmd, AfterLandError: rec.AfterLandErr, CheckReusedJob: rec.CheckReusedJob}, now); err != nil {
		return err
	}
	// A landed retro settles here: its outside findings are recorded
	// from the result behind its approved head (§14.2).
	if err := recordLandedRetroOutsideTx(tx, job.ProjectID, job.TaskID, now); err != nil {
		return err
	}
	if err := e.releaseDependentLandsTx(tx, job.TaskID, now); err != nil {
		return err
	}
	// A landing pushed to the target releases a wait_landed dependent's
	// barrier (§6.1); one still waiting or local does not, so the release
	// runs only on the pushed case.
	if pushed == "pushed" {
		if err := e.releaseDependentsTx(tx, job.ProjectID, job.TaskID, now); err != nil {
			return err
		}
	}
	// The landing proved the environment the failed landings blamed
	// (issue #116): their causes end, so a recurrence wakes anew.
	if err := e.recoverLandEnvCausesTx(tx, job.ProjectID, rec.CheckRan, now); err != nil {
		return err
	}
	// A landing pushed to the target may settle the last waiting landing
	// of a behind-stack sync (§7.1): wake it to merge at once.
	if err := e.wakeBehindStackSyncTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	// A retro this landing pushed is published: its texts apply (§14.4).
	if err := e.applyPublishedRetrosTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	return e.finishLandPlanTx(tx, job, now)
}

// liveLandJobTx reports whether the task has a land job queued, leased
// or running (§7.1), or a live batch reserves it (§12.3): a landing, or
// its push, still under way.
func liveLandJobTx(tx *sql.Tx, taskID int64) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'
		AND status IN ('queued', 'leased', 'running'))
		+ (SELECT COUNT(*) FROM tasks t WHERE t.id = ? AND `+reservedLiveBatch("t.id")+`)`, taskID, taskID).Scan(&n); err != nil {
		return false, fmt.Errorf("read the land jobs of task %d: %w", taskID, err)
	}
	return n > 0, nil
}

// finishTaskPlanTx closes the task's plan once whatever kept it open is
// settled (§6.2, §7.1, #133) — its land job's outcome, the hold the
// user released or rejected — so the plan's done report is written
// here. job is 0 when no job settled it.
func (e *Engine) finishTaskPlanTx(tx *sql.Tx, project, task, job int64, now time.Time) error {
	var plan int64
	if err := tx.QueryRow("SELECT plan_id FROM tasks WHERE id = ?", task).Scan(&plan); err != nil {
		return fmt.Errorf("read the plan of task %d: %w", task, err)
	}
	_, err := e.finishPlanIfClosedTx(tx, project, plan, task, job, now)
	return err
}

// finishLandPlanTx closes the task's plan once its land job has an
// outcome (§6.2, §7.1): a live land job kept the plan open, so the
// landing's completion is where the plan's done report is written.
func (e *Engine) finishLandPlanTx(tx *sql.Tx, job *jobRow, now time.Time) error {
	return e.finishTaskPlanTx(tx, job.ProjectID, job.TaskID, job.ID, now)
}

// pushCompletedTx applies a push phase's completion (§7.1): the landing
// record's push state moves from waiting to pushed — the squash is never
// re-made — and the after_land failure that followed the push is reported
// in the record and the history, never undone, never changing the task's
// state. A malformed or failed push leaves the record waiting.
func (e *Engine) pushCompletedTx(tx *sql.Tx, job *jobRow, existing *landingRow, pr pushRecord, now time.Time) error {
	if pr.TargetBranch == "" {
		pr.TargetBranch = existing.TargetBranch
	}
	if pr.Commit == "" {
		pr.Commit = existing.Commit
	}
	if pr.TargetBranch != existing.TargetBranch || pr.Commit != existing.Commit {
		return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: "the push names a landing other than the recorded one"}, now)
	}
	if pr.Pushed != "pushed" {
		return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: "the push did not push"}, now)
	}
	// The gate's pass may verify a baseline (§7.1), judged before this
	// push's publication; the publication records the members it actually
	// released — the waiting landings beneath the commit, then its own.
	if err := noteLandBaselineTx(tx, job.ProjectID, existing.TargetBranch, pr.Gate, now); err != nil {
		return err
	}
	released := landPublication{Predecessor: pr.Predecessor, Final: pr.Commit}
	if pr.Predecessor != "" {
		covered, err := coveredWaitingTx(tx, job.TaskID)
		if err != nil {
			return err
		}
		for _, id := range covered {
			l, err := landingTx(tx, id)
			if err != nil {
				return err
			}
			released.Members = append(released.Members, landPublicationMember{TaskID: id, Commit: l.Commit})
		}
		released.Members = append(released.Members, landPublicationMember{TaskID: job.TaskID, Commit: pr.Commit})
	}
	if _, err := tx.Exec(`UPDATE landings SET pushed = 'pushed', after_land_error = ? WHERE task_id = ?`,
		pr.AfterLandErr, job.TaskID); err != nil {
		return fmt.Errorf("record the push of task %d: %w", job.TaskID, err)
	}
	// The push a land_ready hold held is released by its own re-check
	// (issue #142): the gate passed and the push went through, so the
	// hold goes with the engine's release event, exactly as the landing
	// itself clears its hold.
	if err := e.clearLandHoldTx(tx, job.ProjectID, job.TaskID, now); err != nil {
		return err
	}
	if _, err := appendEventTx(tx, evTaskPushed, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Status: taskDone, Branch: pr.TargetBranch, Commit: pr.Commit, Pushed: "pushed",
			AfterLandError: pr.AfterLandErr}, now); err != nil {
		return err
	}
	// The push carried every waiting commit beneath this one (§7.1): the
	// recorded prefix lands with it, and no later commit.
	if err := e.carryCoveredPushesTx(tx, job, pr.TargetBranch, now); err != nil {
		return err
	}
	if err := recordLandPublicationTx(tx, job.ProjectID, existing.TargetBranch, job.ID, released, now); err != nil {
		return err
	}
	// The push moved a waiting landing to the target, which releases a
	// wait_landed dependent's barrier with no foreman action (§6.1).
	if err := e.releaseDependentsTx(tx, job.ProjectID, job.TaskID, now); err != nil {
		return err
	}
	// The push proved the remote reachable (issue #116): the causes of
	// failed landings end with it. It ran no check.
	if err := e.recoverLandEnvCausesTx(tx, job.ProjectID, false, now); err != nil {
		return err
	}
	// The push settled a waiting landing (§7.1): it may be the last of a
	// behind-stack sync's stack, which wakes to merge at once.
	if err := e.wakeBehindStackSyncTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	// The push published every retro it carried: their texts apply
	// (§14.4).
	if err := e.applyPublishedRetrosTx(tx, job.ProjectID, now); err != nil {
		return err
	}
	return e.finishLandPlanTx(tx, job, now)
}

// landConflictTx answers a task whose diff no longer applies to the
// target (§7.1): nothing is pushed, and the task goes back to its author
// for a conflict round while it has one left. Once its conflict rounds
// are spent — or when the round cannot start: no published ref reported,
// a task no longer done — it parks at needs_foreman with the conflicting
// files as the reason the foreman reads, with no escalation step: a
// stronger model does not unmove the target.
func (e *Engine) landConflictTx(tx *sql.Tx, job *jobRow, rec landRecord, now time.Time) error {
	if started, err := e.queueConflictRoundTx(tx, job, rec, now); err != nil || started {
		return err
	}
	files := strings.Join(rec.ConflictFiles, ", ")
	if files == "" {
		files = "the task's diff no longer applies"
	}
	reason := "land conflict: " + files
	return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{Reason: boundNote(reason)}, now)
}

// queueConflictRoundTx starts a conflict round (§7.1) for a landing that
// conflicted on rec.ConflictRef: the task leaves done for running — the
// one edge from done back into the work cycle (§6.1) — keeping its
// attempt, branch and history; its batch reservation ends, if a batch
// held it; and a fix job of round conflict_rounds is queued on the
// task's own key in session mode, resuming the author's session on the
// task's result branch, its grant naming the conflict ref the runner
// merges before the worker starts. The round records task_conflict_round
// with the files and the ref, and wakes no one. started is false, with
// nothing changed, when the round cannot start: the task is not done, the
// report named no ref, or the attempt's conflict rounds are spent.
func (e *Engine) queueConflictRoundTx(tx *sql.Tx, job *jobRow, rec landRecord, now time.Time) (started bool, err error) {
	if rec.ConflictRef == "" {
		return false, nil // no ref to merge: the round has nothing to resolve against
	}
	var state string
	if err := tx.QueryRow("SELECT state FROM tasks WHERE id = ?", job.TaskID).Scan(&state); err != nil {
		return false, fmt.Errorf("read task %d: %w", job.TaskID, err)
	}
	if state != taskDone {
		return false, nil
	}
	if _, capped, err := e.roundCapReached(tx, SubmitParams{TaskID: job.TaskID, Round: roundConflict}); err != nil || capped {
		return false, err
	}
	// The member's reservation ends with its conflict outcome, so the
	// round's fix job takes the task's key in this same transaction.
	if err := releaseLandMemberTx(tx, job.TaskID); err != nil {
		return false, err
	}
	spec, err := taskSpecTx(tx, job.TaskID)
	if err != nil {
		return false, err
	}
	check, err := taskCheckTx(tx, job.TaskID)
	if err != nil {
		return false, err
	}
	guidance, meta, err := taskWorkerGuidanceTx(tx, job.TaskID)
	if err != nil {
		return false, err
	}
	harness, agent, err := authorPlacementTx(tx, job.TaskID)
	if err != nil {
		return false, err
	}
	sr, err := e.submitTx(tx, SubmitParams{
		Key:          fmt.Sprintf("task:%d", job.TaskID),
		ProjectID:    job.ProjectID,
		TaskID:       job.TaskID,
		Kind:         KindFix,
		Mode:         ModeSession,
		Prompt:       prompt.ComposeConflictRoundPrompt(spec, check, rec.ConflictRef, rec.ConflictFiles, guidance...),
		PromptMeta:   meta,
		Harness:      harness,
		RequireAgent: agent,
		Round:        roundConflict,
		ConflictRef:  rec.ConflictRef,
	}, now)
	if err != nil {
		return false, err
	}
	if sr.Answer != AnsCreated {
		// Capped by a race the count above cannot see, or a live job on
		// the key: no round starts, and the conflict parks as it would.
		return false, nil
	}
	if err := taskConflictRoundTx(tx, job.TaskID, now); err != nil {
		return false, err
	}
	if _, err := appendEventTx(tx, evTaskConflictRound, job.ProjectID, job.TaskID, job.ID,
		eventPayload{Run: int64(sr.Run), Reason: roundConflict, Paths: rec.ConflictFiles, Ref: rec.ConflictRef}, now); err != nil {
		return false, err
	}
	return true, nil
}

// landCheckFailedReason opens the reason of every failed land check. The
// log's tail follows it in the reason, so the land retry reads this prefix
// before any other word of the reason: isLandCheckFailure.
const landCheckFailedReason = "the check failed on the landed result"

// isLandCheckFailure reports whether a task_land_failed reason is a check
// that failed on the landed result.
func isLandCheckFailure(reason string) bool {
	return strings.HasPrefix(reason, landCheckFailedReason)
}

// landCheckFailedTx parks a task whose check failed on the landed result
// (§7.1): nothing is pushed, and the check log names the failure.
func (e *Engine) landCheckFailedTx(tx *sql.Tx, job *jobRow, rec landRecord, now time.Time) error {
	// The check log is a tail already; the event keeps the end of it, where
	// the failure is, and names the land job whose log check_log reads.
	// The failing tests go first, ahead of the log's end: the reason
	// still begins with landCheckFailedReason.
	reason := fmt.Sprintf("%s (land job %d)", landCheckFailedReason, job.ID)
	names := rec.CheckFailures.line(checkFailureLineBytes)
	output := tailNote(rec.CheckLog, noteBound)
	if names != "" {
		reason += ": " + names
		output = names + "\n" + tailNote(rec.CheckLog, noteBound-len(names)-1)
	}
	if rec.CheckLog != "" {
		reason += ": "
		reason += tailNote(rec.CheckLog, noteBound-len(reason))
	}
	return e.needsForemanTx(tx, job, evTaskLandFailed, eventPayload{
		Reason:      reason,
		CheckOutput: output,
	}, now)
}

// landReadyRecheckDelay is how long the engine waits before it re-checks
// a land_ready hold (issue #142): the gate's exit 1 is a red CI run, and
// the run stays rerunnable for weeks, so a hold is never final — a rerun
// that goes green should release the landing by itself, not wait for the
// user. Ten minutes is slow enough that a rerun has time to start and go
// green, quick enough that a landing does not sit held all day.
const landReadyRecheckDelay = 10 * time.Minute

// landHeldTx answers the land_ready gate's hold (issue #87): the command
// refused the landing with its own words — exit 1 — so nothing is
// squashed, pushed or recorded, and the task holds at the land gate with
// the command's first output line as the reason, exactly as a land-gate
// rule holds it (§6.3). The hold is the user's to release — `brigada
// land approve` — which re-queues the landing with the gate skipped. In
// the push phase the landing is already recorded waiting; the same hold
// then sits on the push, and the approval re-queues the push instead.
// The plan-close check that follows reads the two holds apart (§7.1,
// #133): one with no landing record is a landing still to come, which
// keeps the plan open until the release settles it, and one beside a
// recorded waiting push is a waiting push, which may close the plan,
// named under "waits to push".
//
// The engine also re-checks the hold itself (issue #142): it queues the
// landing's next land job, not before landReadyRecheckDelay, running the
// command again exactly as this job ran it. The re-check's exit 0 lands —
// every other gate applying, the hold released with the landing and its
// own history event — and its exit 1 lands back here, the hold kept, its
// reason moved to the command's new first line, the next re-check
// queued; any other exit keeps the hold and requeues the landing on the
// not-ready backoff, as the gate always has. Until the re-check passes,
// the hold is everything it always was: the needs-you line, the
// notification, `brigada land approve` and `reject`, which cancel a
// pending re-check. A task the landing has left behind — retired,
// cancelled — is held and re-checked never.
func (e *Engine) landHeldTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	reason := "held by rule land_ready"
	var rec landHeldRecord
	if json.Unmarshal([]byte(c.Result), &rec) == nil && rec.Line != "" {
		reason += ": " + boundNote(rec.Line)
	}
	// The hold always carries the suspect line after the command's line
	// (§7.1): tasks named only from a known baseline and a complete
	// recorded chain, "suspects unknown" otherwise.
	suspects := rec.Suspects
	if suspects == "" {
		target, err := landJobTargetTx(tx, job.ProjectID, job.TaskID)
		if err != nil {
			return err
		}
		if suspects, err = landSuspectsTx(tx, job.ProjectID, target, rec.Gate); err != nil {
			return err
		}
	}
	reason += "; " + boundNote(suspects)
	var state string
	if err := tx.QueryRow("SELECT state FROM tasks WHERE id = ?", job.TaskID).Scan(&state); err != nil {
		return fmt.Errorf("read task %d: %w", job.TaskID, err)
	}
	if state == taskRetired || state == taskCancelled {
		// The task settled another way while its landing ran (§6.2): no
		// hold of ours lands on it, and nothing is re-checked.
		return e.finishLandPlanTx(tx, job, now)
	}
	recheck := false
	prev, held, err := heldLandHoldTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	switch {
	case held:
		// A re-check's exit 1 again: the hold stands, and only its reason
		// may move to the command's new first line. An unchanged line
		// records nothing — no event, no new needs-you words — so the
		// history moves only when the user can see it move.
		recheck = true
		if prev != reason {
			if _, err := tx.Exec(`UPDATE land_holds SET reason = ? WHERE task_id = ? AND state = 'held'`,
				reason, job.TaskID); err != nil {
				return fmt.Errorf("re-word the land hold of task %d: %w", job.TaskID, err)
			}
			if _, err := appendEventTx(tx, evTaskLandHeld, job.ProjectID, job.TaskID, 0,
				eventPayload{Status: taskDone, Reason: boundNote(reason)}, now); err != nil {
				return err
			}
		}
	default:
		// No held row: the gate's first refusal — or a landing decided
		// another way, its hold rejected or released with a job of its
		// own, which no completion of this job may hold again.
		var decided int
		if err := tx.QueryRow("SELECT COUNT(*) FROM land_holds WHERE task_id = ?", job.TaskID).Scan(&decided); err != nil {
			return fmt.Errorf("read the land hold of task %d: %w", job.TaskID, err)
		}
		if decided == 0 {
			if err := e.holdLandTx(tx, job.ProjectID, job.TaskID, reason, now); err != nil {
				return err
			}
			recheck = true
		}
	}
	if recheck {
		// A push-phase hold holds the one push (§7.1 "Deciding a batch
		// hold"): every waiting landing beneath the held commit is covered
		// by that push, and waits with the same reason on its own line.
		if err := e.holdCoveredPushesTx(tx, job.ProjectID, job.TaskID, reason, now); err != nil {
			return err
		}
	}
	if recheck {
		// The re-check is a land job like the landing's own — same
		// command, nothing skipped — on the member's own task:<id> key:
		// its exit 0 lands through every gate and its other answers feed
		// back into this path. The completing job freed that key, or held
		// the batch key instead and formation skipped the task's, so the
		// submit cannot sit behind a live job; an answer but a created job
		// is an error, not a silent loss of the re-check.
		key := fmt.Sprintf("task:%d", job.TaskID)
		sr, err := e.submitTx(tx, SubmitParams{
			Key:       key,
			ProjectID: job.ProjectID,
			TaskID:    job.TaskID,
			Kind:      KindLand,
			Mode:      ModeFresh,
			Prompt:    "", // no worker: nothing is composed (§1.4)
			Labels:    []string{"git"},
			NotBefore: now.Add(landReadyRecheckDelay),
		}, now)
		if err != nil {
			return err
		}
		if sr.Answer != AnsCreated {
			return fmt.Errorf("queue the land_ready re-check of task %d: submit %s answered %s", job.TaskID, key, sr.Answer)
		}
	}
	return e.finishLandPlanTx(tx, job, now)
}

// landNotReadyTx answers the land_ready gate's not ready (issue #87):
// the command could not say yes — exit 2, another exit, a spawn failure,
// a timeout — so the landing did not happen and tries again. The job
// completes without failure, no restart is spent, and a fresh land job
// is queued under the not-before backoff (retryDelayFor, §3), its delay
// grown by the run of consecutive not-ready answers. The next try time
// and the last exit land on the task for the status to read.
func (e *Engine) landNotReadyTx(tx *sql.Tx, job *jobRow, c Completion, now time.Time) error {
	var rec landNotReadyRecord
	if err := json.Unmarshal([]byte(c.Result), &rec); err != nil {
		return e.needsForemanTx(tx, job, evTaskLandFailed,
			eventPayload{Reason: "unreadable not-ready record"}, now)
	}
	streak, err := landNotReadyStreakTx(tx, job.TaskID)
	if err != nil {
		return err
	}
	notBefore := now.Add(retryDelayFor(streak))
	// The retry waits on the member's own task:<id> key under the
	// backoff, so the backoff neither holds the project's land-batch key
	// nor merges the member into another's batch: formation skips a task
	// whose key is held. The completing job freed that key, or held the
	// batch key instead, so the submit cannot sit behind a live job; an
	// answer but a created job is an error, not a silent loss of the
	// retry.
	key := fmt.Sprintf("task:%d", job.TaskID)
	sr, err := e.submitTx(tx, SubmitParams{
		Key:       key,
		ProjectID: job.ProjectID,
		TaskID:    job.TaskID,
		Kind:      KindLand,
		Mode:      ModeFresh,
		Prompt:    "", // no worker: nothing is composed (§1.4)
		Labels:    []string{"git"},
		NotBefore: notBefore,
	}, now)
	if err != nil {
		return err
	}
	if sr.Answer != AnsCreated {
		return fmt.Errorf("queue the land retry of task %d: submit %s answered %s", job.TaskID, key, sr.Answer)
	}
	if _, err := tx.Exec(`UPDATE tasks SET land_retry_at = ?, land_ready_exit = ?, updated_at = ? WHERE id = ?`,
		fmtTime(notBefore), rec.Exit, fmtTime(now), job.TaskID); err != nil {
		return fmt.Errorf("record the land retry of task %d: %w", job.TaskID, err)
	}
	_, err = appendEventTx(tx, evTaskLandNotReady, job.ProjectID, job.TaskID, sr.JobID,
		eventPayload{ExitCode: rec.Exit, Reason: boundNote(rec.Reason), Until: fmtTime(notBefore)}, now)
	return err
}

// landNotReadyStreakTx measures a member's current run of consecutive
// not-ready land outcomes (issue #87, §12.3), newest first — the
// completing job included, for its result is already written — so the
// backoff grows with each retry the gate refuses again. It reads the
// member's own ordered outcomes across every land job that carried its
// landing, its task:<id> retries and the batches it led alike, never the
// shared land-batch key: another member's outcomes neither reset nor
// lengthen it. Zero when the member's latest land outcome was anything
// else.
func landNotReadyStreakTx(tx *sql.Tx, taskID int64) (int, error) {
	key := fmt.Sprintf("task %d", taskID)
	rows, err := tx.Query(`SELECT COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind = 'land' ORDER BY id DESC`, taskID)
	if err != nil {
		return 0, fmt.Errorf("read the land jobs of %s: %w", key, err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return 0, fmt.Errorf("read the land jobs of %s: %w", key, err)
		}
		var rec landNotReadyRecord
		if json.Unmarshal([]byte(jobResultText(stored)), &rec) != nil || rec.Outcome != OutcomeLandNotReady {
			break
		}
		n++
	}
	return n, rows.Err()
}

// LandMessage is the task data a land job's squash commit message is
// built from (§7.1): the fields of internal/landing's Task the engine
// knows without running git — what the hand-driven land reads through
// the API, read here from the task and its author jobs
// (authorLandDataTx). The runner adds the branch and its fetched head.
type LandMessage struct {
	Title         string `json:"title"`
	Spec          string `json:"spec"`
	Summary       string `json:"summary"`
	CommitMessage string `json:"commit_message,omitempty"`
	Family        string `json:"family"`
	Model         string `json:"model"`
	// Closes and Refs are the task's issue numbers (§6.1), which the
	// message writes as its issue lines (§7.1).
	Closes []int64 `json:"closes,omitempty"`
	Refs   []int64 `json:"refs,omitempty"`
	// CommitLines are the lines the task requires (§6.1), which the
	// message keeps whole through the body's cut (§7.1).
	CommitLines []string `json:"commit_lines,omitempty"`
}

// landMessageTx reads a task's squash-message data (§7.1): the title,
// spec and issue numbers from the task, the rest from its author jobs.
func landMessageTx(tx *sql.Tx, taskID int64) (*LandMessage, error) {
	m := &LandMessage{}
	var closes, refs string
	if err := tx.QueryRow("SELECT title, spec, closes, refs FROM tasks WHERE id = ?", taskID).
		Scan(&m.Title, &m.Spec, &closes, &refs); err != nil {
		return nil, fmt.Errorf("read task %d: %w", taskID, err)
	}
	m.Closes, m.Refs = parseIssueLines(closes), parseIssueLines(refs)
	d, err := authorLandDataTx(tx, taskID)
	if err != nil {
		return nil, err
	}
	m.Summary, m.CommitMessage, m.Family, m.Model = d.Summary, d.CommitMessage, d.Family, d.Model
	m.CommitLines = d.CommitLines
	return m, nil
}

// landLeaseGrant builds the grant a land job's lease hands the runner
// (§7.1): the repo, the task's result branch to squash and its base for
// the diff, the target branch, the project's default check to rerun on
// the result, the push gate the runner obeys, and the after_land command
// it runs after the push (or after the landing when the gate is never).
// No worker, no agent, no prompt. A land job whose task already has a
// landing record is the push phase (§7.1): the grant carries the target
// and the recorded commit alone, and the runner pushes — no new squash.
// A squash-phase grant whose target's waiting ref is marked stale
// (issue #205) says so: the runner deletes the ref before it stacks.
func (e *Engine) landLeaseGrantTx(tx *sql.Tx, j *jobRow, owner int64, leaseID string, expires time.Time) (*LeaseGrant, error) {
	s, err := projectApprovalTx(tx, j.ProjectID)
	if err != nil {
		return nil, err
	}
	var defaultBranch string
	if err := tx.QueryRow("SELECT default_branch FROM projects WHERE id = ?", j.ProjectID).Scan(&defaultBranch); err != nil {
		return nil, fmt.Errorf("read the default branch of project %d: %w", j.ProjectID, err)
	}
	target := s.LandTarget
	if target == "" {
		target = defaultBranch
	}
	// A batch job is always a squash phase (§12.3): its grant names every
	// member it still owns, in batch order; the push phase of a recorded
	// landing runs on the member's own key.
	var members []LandMember
	if isLandBatchKey(j.Key) {
		if members, err = e.landBatchGrantMembersTx(tx, j, e.cfg.Now()); err != nil {
			return nil, err
		}
	}
	// The push phase reuses the land job: the landing record exists, so
	// the grant is the push's alone — the repo to push to, the target
	// and the recorded commit. No runner affinity: the commit waits on
	// the remote's waiting ref, where any runner fetches it.
	if existing, err := landingTx(tx, j.TaskID); err != nil {
		return nil, err
	} else if existing != nil && !isLandBatchKey(j.Key) {
		repo, _, _, _, err := taskInfoTx(tx, j)
		if err != nil {
			return nil, err
		}
		return &LeaseGrant{
			JobID:          j.ID,
			LeaseOwner:     owner,
			ProjectID:      j.ProjectID,
			TaskID:         j.TaskID,
			Kind:           j.Kind,
			Mode:           j.Mode,
			Key:            j.Key,
			LeaseID:        leaseID,
			LeaseExpiresAt: expires,
			RepoURL:        repo,
			LandTarget:     existing.TargetBranch,
			DefaultBranch:  defaultBranch,
			LandCommit:     existing.Commit,
			Push:           true,
			AfterLand:      s.AfterLand,
			LandReady:      s.LandReady,
			SkipLandReady:  j.SkipLandReady,
			Attempt:        j.Attempts + 1,
			TimeCap:        e.cfg.ClassCaps[j.Kind],
		}, nil
	}
	repo, baseRef, _, branch, err := taskInfoTx(tx, j)
	if err != nil {
		return nil, err
	}
	msg, err := landMessageTx(tx, j.TaskID)
	if err != nil {
		return nil, err
	}
	// The landing check runs as a work's does (§5.7, §5.8): after the
	// task's recorded setup, with its extra checkouts named.
	setup, err := taskSetupTx(tx, j.TaskID)
	if err != nil {
		return nil, err
	}
	checkTimeout, err := projectCheckTimeoutTx(tx, j.ProjectID)
	if err != nil {
		return nil, err
	}
	checkMaxParallel, err := projectCheckMaxParallelTx(tx, j.ProjectID)
	if err != nil {
		return nil, err
	}
	extraRepos, err := taskExtraReposTx(tx, j.TaskID)
	if err != nil {
		return nil, err
	}
	gatePush := s.GatePush
	if gatePush == "" {
		gatePush = GateAuto // the design's default (§6.3), which projectApprovalTx leaves unapplied
	}
	if gatePush == GateAuto {
		// A landing re-made after its waiting ref went stale was waiting
		// for the user's yes, or left to the user under never: a switch
		// of the gate to auto since never pushes it unasked (§6.3).
		held, err := heldPushTx(tx, j.TaskID)
		if err != nil {
			return nil, err
		}
		// One push publishes a batch: a member re-made under the held
		// gate keeps the whole batch waiting for the user's yes.
		for _, m := range members {
			if held {
				break
			}
			if held, err = heldPushTx(tx, m.TaskID); err != nil {
				return nil, err
			}
		}
		if held {
			gatePush = GateAsk
		}
	}
	approvedHead, err := approvedHeadTx(tx, j.TaskID)
	if err != nil {
		return nil, err
	}
	approvedCheck, err := approvedCheckTx(tx, j.TaskID)
	if err != nil {
		return nil, err
	}
	retroFiles, err := retroFilesTx(tx, j.TaskID)
	if err != nil {
		return nil, err
	}
	// A land job on a member's own key under its squash-phase land_ready
	// hold is the engine's re-check (§7.1 "Deciding a batch hold"): the
	// runner runs the command and lands nothing, and a pass releases the
	// member into one next batch. A batch whose every member's gate was
	// released runs no command at all.
	recheck := false
	skipReady := j.SkipLandReady
	if isLandBatchKey(j.Key) {
		all := len(members) > 0
		for _, m := range members {
			all = all && m.SkipLandReady
		}
		skipReady = skipReady || all
	} else if !skipReady {
		if reason, held, err := heldLandHoldTx(tx, j.TaskID); err != nil {
			return nil, err
		} else if held && landReadyHold(reason) {
			recheck = true
		}
	}
	// The target's waiting ref may be stale in the engine's record
	// (issue #205): a restart forgot the landings that sat on it, so
	// their commits must not be stacked on again. The grant says so, and
	// the runner deletes the ref before it stacks. The mark persists on
	// the job with this lease: only the landing of a job whose lease
	// carried it spends the mark, for a job leased before the mark never
	// carries it and stacks on the ref as it finds it.
	staleRef, staleCommit, err := staleLandRefTx(tx, j.ProjectID, target)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec("UPDATE jobs SET drop_waiting_ref = ?, drop_waiting_commit = ? WHERE id = ?", boolInt(staleRef), staleCommit, j.ID); err != nil {
		return nil, fmt.Errorf("record the stale-ref mark on land job %d: %w", j.ID, err)
	}
	return &LeaseGrant{
		JobID:               j.ID,
		LeaseOwner:          owner,
		ProjectID:           j.ProjectID,
		TaskID:              j.TaskID,
		Kind:                j.Kind,
		Mode:                j.Mode,
		Key:                 j.Key,
		LeaseID:             leaseID,
		LeaseExpiresAt:      expires,
		RepoURL:             repo,
		BaseRef:             baseRef,
		CheckCmd:            s.DefaultCheck,
		Setup:               setup,
		CheckTimeoutMinutes: checkTimeout,
		CheckMaxParallel:    checkMaxParallel,
		ExtraRepos:          extraRepos,
		Branch:              branch,
		ApprovedHead:        approvedHead,
		ApprovedCheck:       approvedCheck,
		RetroFiles:          retroFiles,
		LandTarget:          target,
		DefaultBranch:       defaultBranch,
		LandMessage:         msg,
		GatePush:            gatePush,
		DropWaitingRef:      staleRef,
		DropWaitingCommit:   staleCommit,
		AfterLand:           s.AfterLand,
		LandReady:           s.LandReady,
		SkipLandReady:       skipReady,
		LandRecheck:         recheck,
		LandBatch:           isLandBatchKey(j.Key),
		LandMembers:         members,
		Attempt:             j.Attempts + 1,
		TimeCap:             e.cfg.ClassCaps[j.Kind],
	}, nil
}

// heldPushTx reports whether the task's last landing, since forgotten,
// was never pushed by brigada with the user's yes (§6.3, §7.1): its
// latest task_landed event recorded it waiting at the push gate, or
// local under gate_push never, and no task_pushed followed. Such a
// landing is re-made when its waiting ref went stale
// (relandStaleWaitingTx) or its task restarted beneath it
// (forgetRestartedLandingTx), and the re-made landing waits at ask
// again.
func heldPushTx(tx *sql.Tx, taskID int64) (bool, error) {
	var kind, payload string
	err := tx.QueryRow(`SELECT kind, payload FROM events WHERE task_id = ? AND kind IN (?, ?)
		ORDER BY id DESC LIMIT 1`, taskID, evTaskLanded, evTaskPushed).Scan(&kind, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the last landing of task %d: %w", taskID, err)
	}
	if kind != evTaskLanded {
		return false, nil
	}
	var p eventPayload
	if json.Unmarshal([]byte(payload), &p) != nil {
		return false, nil
	}
	return p.Pushed == "waiting" || p.Pushed == "local", nil
}

// approvedHeadTx reads the head the task's approving review judged
// (§7.1): the head its last done author job pushed, as that job's
// result recorded it. "" when the result names none.
func approvedHeadTx(tx *sql.Tx, taskID int64) (string, error) {
	var authored string
	err := tx.QueryRow(`SELECT COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done' ORDER BY id DESC LIMIT 1`, taskID).Scan(&authored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the last author job of task %d: %w", taskID, err)
	}
	var head headField
	_ = json.Unmarshal([]byte(jobResultText(authored)), &head)
	return strings.TrimSpace(head.Head), nil
}

// CheckedBy is the record of the job that pushed a landing's approved
// head (§7.1 "An identical tree is not checked again"): the job's id and
// Record, the digest of the check command and setup its passing check
// ran, as the runner reported it. The land job compares Record with the
// command and setup it would run now; it never infers them from the task.
type CheckedBy struct {
	JobID  int64  `json:"job_id"`
	Record string `json:"record"`
}

// approvedCheckTx reads the record of the job that pushed the task's
// approved head (§7.1): its last done author job — the one
// approvedHeadTx reads the head from, a fix round's when one pushed it.
// nil when that job recorded no passing check — none ran, it did not
// pass, or the job predates the record — and when the task has extra
// repositories, whose heads feed a check without being part of the
// tree: the landing then runs its check as before.
func approvedCheckTx(tx *sql.Tx, taskID int64) (*CheckedBy, error) {
	var c CheckedBy
	var check string
	err := tx.QueryRow(`SELECT id, check_record, COALESCE(check_result, '') FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done' ORDER BY id DESC LIMIT 1`, taskID).
		Scan(&c.JobID, &c.Record, &check)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the check record of task %d: %w", taskID, err)
	}
	if _, ran := parseCheckResult(check); c.Record == "" || !ran || !checkPassed(check) {
		return nil, nil
	}
	extras, err := taskExtraReposTx(tx, taskID)
	if err != nil {
		return nil, err
	}
	if len(extras) > 0 {
		return nil, nil
	}
	return &c, nil
}

// LandDecision is what releasing or cancelling a land-gate hold did
// (§6.3): the task, whether the landing now runs (Released) or is
// cancelled — the branch left alone, the hold row kept as rejected so the
// rule never re-holds a landing the user refused — and the key=value
// pairs an approval that stops asking changed.
//
// For an approval, Queued says whether the land job was queued, with
// its id in JobID; a live job already on the task's key queues nothing,
// and JobID then names that job.
type LandDecision struct {
	TaskID   int64    `json:"task_id"`
	Released bool     `json:"released"` // true for an approval, false for a rejection
	Queued   bool     `json:"queued,omitempty"`
	JobID    int64    `json:"job_id,omitempty"`
	Settings []string `json:"settings_changed,omitempty"`
}

// LandApprove releases a task held at the land gate (§6.3): the hold's
// row is deleted, the event names the release, and the land job is queued
// directly — the user's yes overrides the gate, which would otherwise
// re-hold the task. stopAsking also changes, through the
// `brigada project set` path, the one setting each hold reason maps to
// (§6.3), so the same question is not asked twice. The foreman has no
// tool for it: the gate is the user's.
func (e *Engine) LandApprove(ctx context.Context, project, taskID int64, stopAsking bool) (LandDecision, error) {
	return e.landDecision(ctx, project, taskID, true, stopAsking)
}

// LandReject cancels the landing of a task held at the land gate (§6.3):
// the hold's row is kept, marked rejected, and the event records the
// cancellation. The task stays done and its branch is left alone —
// nothing is squashed, nothing is pushed, and the landing is never
// recorded.
func (e *Engine) LandReject(ctx context.Context, project, taskID int64) (LandDecision, error) {
	return e.landDecision(ctx, project, taskID, false, false)
}

func (e *Engine) landDecision(ctx context.Context, project, taskID int64, approve, stopAsking bool) (LandDecision, error) {
	var res LandDecision
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		r, err := e.landDecisionTx(tx, project, taskID, approve, stopAsking, now)
		if err != nil {
			return fmt.Errorf("decide the landing of task %d: %w", taskID, err)
		}
		res = r
		return nil
	})
	return res, err
}

// landDecisionTx applies the user's decision on a land-gate hold (§6.3).
func (e *Engine) landDecisionTx(tx *sql.Tx, project, taskID int64, approve, stopAsking bool, now time.Time) (LandDecision, error) {
	reason, err := landHoldTaskTx(tx, project, taskID)
	if err != nil {
		return LandDecision{}, err
	}
	// The land_ready gate's hold (issue #87) releases with the gate
	// skipped: the user's yes replaces the command, which already spoke,
	// so the re-queued landing runs no command and lands.
	skip := landReadyHold(reason)
	if skip {
		// The hold may carry the engine's pending re-check (issue #142),
		// a live land job queued to run the command again: the user's
		// decision replaces it — approve lands exactly once, with the
		// gate skipped, and reject declines — so the re-check is
		// cancelled here, and a runner that already began it finds its
		// completion refused. A hold of any other rule keeps today's
		// behavior: a live job on the key is reported below, and nothing
		// is queued behind it.
		if live, err := liveJobTx(tx, fmt.Sprintf("task:%d", taskID)); err != nil {
			return LandDecision{}, err
		} else if live != nil && live.Kind == KindLand {
			if _, err := e.cancelTx(tx, live, "the user decided the land_ready hold", now); err != nil {
				return LandDecision{}, err
			}
		}
	}
	if approve {
		var changed []string
		if stopAsking {
			s, err := projectApprovalTx(tx, project)
			if err != nil {
				return LandDecision{}, err
			}
			asks, err := landHoldAsksTx(tx, project, taskID)
			if err != nil {
				return LandDecision{}, err
			}
			// A land hold has no class, check or growth ask, so no line
			// comes back unchanged.
			changed, _, err = e.stopAskingTx(tx, project, s, asks, nil, false, now)
			if err != nil {
				return LandDecision{}, fmt.Errorf("stop the land gate asking: %w", err)
			}
		}
		if _, err := tx.Exec(`DELETE FROM land_holds WHERE task_id = ?`, taskID); err != nil {
			return LandDecision{}, fmt.Errorf("release the land hold of task %d: %w", taskID, err)
		}
		if _, err := appendEventTx(tx, evTaskLandReleased, project, taskID, 0,
			eventPayload{Status: taskDone, Reason: boundNote(reason)}, now); err != nil {
			return LandDecision{}, err
		}
		// The user passed the gate: queue the land job directly. Running
		// the land rule again would re-hold the same task, since the gate
		// still trips — the user's yes is what overrides it (§6.3). The
		// rule checked the dependencies before it held, so they are still
		// landed. A live job on the task's key queues nothing: the
		// decision names that job instead of a land job it did not queue.
		res := LandDecision{TaskID: taskID, Released: true, Settings: changed}
		existing, err := landingTx(tx, taskID)
		if err != nil {
			return LandDecision{}, err
		}
		if skip && existing == nil {
			// The member is released exactly once, into one next batch with
			// its gate skipped (§7.1 "Deciding a batch hold"): a batch
			// already live over it carries the release when it settles the
			// member again.
			if err := markLandSkipReadyTx(tx, taskID, now); err != nil {
				return LandDecision{}, err
			}
		}
		live, err := liveTaskOwnerTx(tx, taskID)
		if err != nil {
			return LandDecision{}, err
		}
		if live != nil {
			res.JobID = live.ID
			return res, nil
		}
		// A hold beside a landing record is the push phase's (issue #87):
		// the gate refused the push of a commit already squashed and
		// waiting, so the release re-queues the push — not a new squash —
		// with the gate skipped, and its push carries only the waiting
		// commits beneath it, never a later one (§7.1). A hold with no
		// landing is the squash phase's: the member joins one next batch.
		var sr SubmitResult
		if existing != nil {
			sr, err = e.queuePushJobTx(tx, project, taskID, skip, now)
		} else {
			sr, err = e.queueLandJobTx(tx, project, taskID, skip, now)
		}
		if err != nil {
			return LandDecision{}, err
		}
		res.Queued = sr.Answer == AnsCreated
		res.JobID = sr.JobID
		return res, nil
	}
	// Reject keeps the row, marked rejected: the landing is cancelled,
	// the branch stays, and the rule never re-holds what the user refused.
	if _, err := tx.Exec(`UPDATE land_holds SET state = 'rejected' WHERE task_id = ?`, taskID); err != nil {
		return LandDecision{}, fmt.Errorf("reject the landing of task %d: %w", taskID, err)
	}
	if _, err := appendEventTx(tx, evTaskLandRejected, project, taskID, 0,
		eventPayload{Status: taskDone, Reason: boundNote(reason)}, now); err != nil {
		return LandDecision{}, err
	}
	// The rejection settles the hold (#133): a plan the hold kept open
	// closes over the declined landing, the report naming it.
	if err := e.finishTaskPlanTx(tx, project, taskID, 0, now); err != nil {
		return LandDecision{}, err
	}
	return LandDecision{TaskID: taskID, Released: false}, nil
}

// landHoldTaskTx validates the task the land decision acts on (§6.3): a
// task of project with a live land-gate hold. It returns the hold's
// reason. A retired task is refused naming its retirement (§6.2): its
// hold is gone and its landing will never happen, which is a different
// word than the plain "not held" the gateless task reads.
func landHoldTaskTx(tx *sql.Tx, project, taskID int64) (string, error) {
	var reason, state string
	var proj int64
	err := tx.QueryRow(`SELECT COALESCE(h.reason, ''), p.project_id, t.state
		FROM tasks t JOIN plans p ON p.id = t.plan_id
		LEFT JOIN land_holds h ON h.task_id = t.id AND h.state = 'held'
		WHERE t.id = ?`, taskID).Scan(&reason, &proj, &state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project != 0 && proj != project) {
		return "", fmt.Errorf("no such task %d", taskID)
	}
	if err != nil {
		return "", fmt.Errorf("read the land hold of task %d: %w", taskID, err)
	}
	if err := activeProjectTx(tx, proj); err != nil {
		return "", err
	}
	if state == taskRetired {
		why, err := taskRetireReasonTx(tx, taskID)
		if err != nil {
			return "", err
		}
		if why == "" {
			why = "settled aside"
		}
		return "", fmt.Errorf("task %d is retired: %s; a retired task never lands", taskID, why)
	}
	if reason == "" {
		return "", fmt.Errorf("task %d is not held at the land gate", taskID)
	}
	return reason, nil
}

// PushApproveResult is what releasing the push gate did (§6.3): how many
// waiting landings now have a push job queued.
type PushApproveResult struct {
	// Released counts the landings moved from waiting to a queued push.
	Released int `json:"released"`
}

// PushApprove releases the push gate for the project's waiting landings
// (§6.3): each landing recorded as waiting gets a push job — the land job
// reused, its push phase — which a runner leases and completes by
// pushing the recorded commit, no new squash. The foreman has no tool
// for it: the gate is the user's. The waiting landings stack on the
// remote's waiting ref, each on the one before, so their pushes are
// fast-forwards in any order and on any runner: a push whose commit a
// later landing already carried is pushed already. repoURL names the
// project, as every client command does.
func (e *Engine) PushApprove(ctx context.Context, repoURL string) (PushApproveResult, error) {
	if repoURL == "" {
		return PushApproveResult{}, fmt.Errorf("repo URL is required (product §5 rule 4: repos are addressed by URL)")
	}
	var res PushApproveResult
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		var project int64
		err := lookupProjectTx(tx, repoURL, "id", &project)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no project for repo %s", RedactRepoURL(repoURL))
		}
		if err != nil {
			return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
		}
		if err := activeProjectTx(tx, project); err != nil {
			return err
		}
		r, err := e.pushApproveTx(tx, project, now)
		if err != nil {
			return err
		}
		res = r
		return nil
	})
	if err != nil {
		return PushApproveResult{}, fmt.Errorf("approve the push: %w", err)
	}
	return res, nil
}

func (e *Engine) pushApproveTx(tx *sql.Tx, project int64, now time.Time) (PushApproveResult, error) {
	query := `SELECT l.task_id, l.project_id
		FROM landings l JOIN tasks t ON t.id = l.task_id JOIN plans p ON p.id = t.plan_id
		WHERE l.pushed = 'waiting' AND p.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.task_id = l.task_id AND j.kind = 'land' AND j.status IN ('queued', 'leased', 'running'))
		  AND NOT ` + reservedLiveBatch("l.task_id")
	args := []any{}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY l.task_id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return PushApproveResult{}, fmt.Errorf("list the waiting landings: %w", err)
	}
	defer rows.Close()
	type wait struct {
		task, project int64
	}
	var waits []wait
	for rows.Next() {
		var w wait
		if err := rows.Scan(&w.task, &w.project); err != nil {
			return PushApproveResult{}, fmt.Errorf("list the waiting landings: %w", err)
		}
		waits = append(waits, w)
	}
	if err := rows.Err(); err != nil {
		return PushApproveResult{}, fmt.Errorf("list the waiting landings: %w", err)
	}
	rows.Close()
	for _, w := range waits {
		// The push job reuses the land job's key, kind and git label, so
		// a repeat approve coalesces behind a live push (§7.1).
		if _, err := e.submitTx(tx, SubmitParams{
			Key:       fmt.Sprintf("task:%d", w.task),
			ProjectID: w.project,
			TaskID:    w.task,
			Kind:      KindLand,
			Mode:      ModeFresh,
			Prompt:    "", // no worker
			Labels:    []string{"git"},
		}, now); err != nil {
			return PushApproveResult{}, err
		}
		// The release unblocks the landing's dependents under auto
		// (depsLandedTx): their rule runs again here, as a landing runs
		// it for its own dependents (§7.1).
		if err := e.releaseDependentLandsTx(tx, w.task, now); err != nil {
			return PushApproveResult{}, err
		}
	}
	// The sync's waiting merge is released by the same approval (§7.1):
	// a push-phase sync job pushes the recorded merge, no new merge.
	syncReleased, err := e.releaseSyncPushTx(tx, project, now)
	if err != nil {
		return PushApproveResult{}, err
	}
	if len(waits) > 0 || syncReleased {
		if _, err := appendEventTx(tx, evPushApproved, project, 0, 0,
			eventPayload{Count: int64(len(waits))}, now); err != nil {
			return PushApproveResult{}, err
		}
	}
	return PushApproveResult{Released: len(waits)}, nil
}

// statusPushWaitsTx is the needs-you entries of the landings waiting at
// the push gate (§6.3, §10): a landing recorded as waiting, with no live
// push job on the task's key — a queued or running push is on its way,
// not waiting for the user. The task stays done; only its push waits.
func statusPushWaitsTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	query := `SELECT l.task_id, t.title, t.plan_id, t.state, l.target_branch, l.commit_sha
		FROM landings l JOIN tasks t ON t.id = l.task_id JOIN plans p ON p.id = t.plan_id
		WHERE l.pushed = 'waiting' AND p.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.task_id = l.task_id AND j.kind = 'land' AND j.status IN ('queued', 'leased', 'running'))
		  AND NOT ` + reservedLiveBatch("l.task_id") + `
		  AND NOT EXISTS (SELECT 1 FROM land_holds h WHERE h.task_id = l.task_id AND h.state = 'held')`
	args := []any{}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY l.task_id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the push-gate waits: %w", err)
	}
	defer rows.Close()
	var items []NeedsYouItem
	for rows.Next() {
		var it NeedsYouItem
		var state, branch, sha string
		if err := rows.Scan(&it.ID, &it.Title, &it.PlanID, &state, &branch, &sha); err != nil {
			return nil, fmt.Errorf("list the push-gate waits: %w", err)
		}
		it.Kind = "task"
		it.State = state
		it.Reason = "waits to push: " + branch + "@" + sha
		items = append(items, it)
	}
	return items, rows.Err()
}

// statusLandEnvCausesTx is the needs-you entries of the environmental
// land causes (issue #116, §10): one line per cause key while it holds
// tasks parked, naming the environment the wake's land_env_failed event
// worded and listing every task it holds — the tasks are attached to the
// cause's one wake, so none of them is listed alone. The lines are
// derived from the parked tasks, so they appear with the failures and
// leave with the tasks.
func statusLandEnvCausesTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	query := `SELECT t.id, t.title, t.plan_id, t.land_env_cause
		FROM tasks t JOIN plans p ON p.id = t.plan_id
		WHERE t.state = ? AND t.land_env_cause <> ''`
	args := []any{taskNeedsForeman}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY t.id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the tasks parked on land causes: %w", err)
	}
	type parkedTask struct {
		id, plan int64
		title    string
	}
	order := []string{}
	byCause := map[string][]parkedTask{}
	for rows.Next() {
		var t parkedTask
		var cause string
		if err := rows.Scan(&t.id, &t.title, &t.plan, &cause); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the tasks parked on land causes: %w", err)
		}
		if _, seen := byCause[cause]; !seen {
			order = append(order, cause)
		}
		byCause[cause] = append(byCause[cause], t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list the tasks parked on land causes: %w", err)
	}
	rows.Close()
	items := []NeedsYouItem{}
	for _, cause := range order {
		tasks := byCause[cause]
		// The cause's words are its wake event's own (issue #116): the
		// line the foreman read, kept for the queue.
		var payload string
		err := tx.QueryRow(`SELECT payload FROM events
			WHERE kind = ? AND json_extract(payload, '$.cause') = ?
			ORDER BY id DESC LIMIT 1`, evLandEnvFailed, cause).Scan(&payload)
		words := evLandEnvFailed
		var p eventPayload
		if err == nil && json.Unmarshal([]byte(payload), &p) == nil && p.Reason != "" {
			words = p.Reason
		}
		list := make([]string, 0, len(tasks))
		for _, t := range tasks {
			list = append(list, fmt.Sprintf("task %d (%s)", t.id, oneLine(t.title, 60)))
		}
		// The tasks lead the line so the listing survives the line's
		// bound (§10): the cause's words follow, cut first.
		items = append(items, NeedsYouItem{
			Kind:   "task",
			ID:     tasks[0].id,
			Title:  tasks[0].title,
			PlanID: tasks[0].plan,
			State:  taskNeedsForeman,
			Reason: oneLine(strings.Join(list, ", ")+": "+words, needsYouReasonLimit),
		})
	}
	return items, nil
}

// statusLocalLandsTx is the needs-you entries of the landings gate_push
// never recorded as local (§6.3, §10): the push is the user's alone, so
// the entry carries the exact recorded command — fetch the durable ref,
// push it to the target — for the user to run by hand. The task stays
// done; nothing of brigada's waits.
func statusLocalLandsTx(tx *sql.Tx, project int64) ([]NeedsYouItem, error) {
	query := `SELECT l.task_id, t.title, t.plan_id, t.state, l.push_cmd
		FROM landings l JOIN tasks t ON t.id = l.task_id JOIN plans p ON p.id = t.plan_id
		WHERE l.pushed = 'local' AND l.push_cmd != '' AND p.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)`
	args := []any{}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY l.task_id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the local landings: %w", err)
	}
	defer rows.Close()
	var items []NeedsYouItem
	for rows.Next() {
		var it NeedsYouItem
		var state, cmd string
		if err := rows.Scan(&it.ID, &it.Title, &it.PlanID, &state, &cmd); err != nil {
			return nil, fmt.Errorf("list the local landings: %w", err)
		}
		it.Kind = "task"
		it.State = state
		it.Reason = "push by hand: " + cmd
		items = append(items, it)
	}
	return items, rows.Err()
}
