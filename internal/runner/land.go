package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/landing"
)

// A land job's execution (§7.1): no worker, no worktree — the runner's
// own git, in a clone of the target branch under its state directory;
// the task's setup and extra checkouts serve the check alone. In order:
// the land_ready gate, when the project has one, runs first and decides
// whether anything lands at all (issue #87); then fetch the target
// (cut from the default branch when the remote has
// none yet) and the task's result
// branch by exact name; squash the task's own diff (base...branch,
// three-way) as one commit through internal/landing, with the message
// the hand-driven land builds; run the project's default check on the
// result; then by the push gate push, record waiting, or record the
// push command; after_land after the push, or after the landing when
// the gate is never. Once the landing's commit is on the target, the
// task's whole branch family is deleted from the remote (§13.2): the
// work is contained in the target, and the matcher alone picks the refs
// — never a force-push, never another branch touched.
// Under the ask gate a landing waits on the remote, not in the clone:
// its commit is pushed, fast-forward only, to the target's waiting ref
// (landWaitRef), and the next landing squashes onto that ref while it
// is ahead of the target, so the waiting landings form one stack — a
// dependent on top of its dependency — that any runner can push. Under
// the never gate the commit waits on the same ref, so the recorded push
// command runs from the user's own repository. A push phase — the land
// job reused once the gate is released — pushes the recorded commit, no
// new squash.

// landRecordJSON is the landing record a land job's completion carries
// (§7.1), the shape the engine keeps: the target branch, the resulting
// commit, whether the check on the landed result passed, the push state
// the gate made, and — when the landing failed — the conflicting files
// or the check log.
type landRecordJSON struct {
	TargetBranch  string   `json:"target_branch"`
	Commit        string   `json:"commit"`
	CheckPassed   bool     `json:"check_passed"`
	Pushed        string   `json:"pushed"` // 'pushed', 'waiting' or 'local'
	PushCmd       string   `json:"push_cmd,omitempty"`
	AfterLandErr  string   `json:"after_land_error,omitempty"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	// ConflictRef is the published ref the squash was attempted on (§7.1
	// conflict rounds): the land target, or the waiting ref under the ask
	// and never gates. Set beside ConflictFiles when the landing conflicted.
	ConflictRef string `json:"conflict_ref,omitempty"`
	CheckLog    string `json:"check_log,omitempty"`
	// Predecessor is the target's head the landing's push moved from,
	// set when it pushed to the target (§7.1: the publication's link).
	Predecessor string `json:"predecessor,omitempty"`
	// Gate is the land_ready gate's evidence, nil when none ran.
	Gate *landGateJSON `json:"gate,omitempty"`
	// RetroTexts are, for a landed retro member, the listed files its
	// squashed commit changed, read from that commit (§12.3, §14.4).
	RetroTexts []engine.RetroText `json:"retro_texts,omitempty"`
	// CheckReusedJob is the job whose passing check the landing reused
	// on an identical tree (§7.1), 0 when the check ran here.
	CheckReusedJob int64 `json:"check_reused_job,omitempty"`
}

// pushRecordJSON is a push phase's completion (§7.1): the landing
// record already exists; this reports the push of the commit it named.
type pushRecordJSON struct {
	TargetBranch string `json:"target_branch"`
	Commit       string `json:"commit"`
	Pushed       string `json:"pushed"` // 'pushed'
	AfterLandErr string `json:"after_land_error,omitempty"`
	// Predecessor is the target's head this push moved from; empty when
	// the target already held the commit and nothing was pushed.
	Predecessor string `json:"predecessor,omitempty"`
	// Gate is the land_ready gate's evidence, nil when none ran.
	Gate *landGateJSON `json:"gate,omitempty"`
}

// landHeldJSON is the record a land job's held outcome carries
// (issue #87): the land_ready command's own hold — exit 1 — with its
// first output line as the reason.
type landHeldJSON struct {
	Outcome string `json:"outcome"` // 'held'
	Line    string `json:"line"`    // the command's first output line
	// Suspects is a suspect line the runner words itself; empty — the
	// engine words it from Gate and its recorded publications (§7.1).
	Suspects string `json:"suspects,omitempty"`
	// Gate is the evidence of the run that held.
	Gate *landGateJSON `json:"gate,omitempty"`
}

// landReadyJSON is the record a re-check's pass carries (§7.1
// "Deciding a batch hold"): the command said yes, and nothing landed.
type landReadyJSON struct {
	Outcome string        `json:"outcome"` // 'ready'
	Gate    *landGateJSON `json:"gate,omitempty"`
}

// landNotReadyJSON is the record a land job's not-ready outcome carries
// (issue #87): the command's last exit and a short reason — a timeout,
// a spawn failure — empty when the exit alone speaks.
type landNotReadyJSON struct {
	Outcome string `json:"outcome"` // 'not ready'
	Exit    int    `json:"exit"`    // the command's last exit
	Reason  string `json:"reason,omitempty"`
	// Gate is the run's evidence: a not-ready answer for moved heads
	// keeps the raw exit here and in Exit.
	Gate *landGateJSON `json:"gate,omitempty"`
}

// isLandJob reports whether the grant is a land job (§7.1): no worker
// and no agent, only the git label's promise.
func isLandJob(grant *api.JobGrant) bool {
	return engine.Kind(grant.Kind) == engine.KindLand
}

// runLandJob runs a land job (§7.1) under the same heartbeat cover as
// a worker's run — a check on the landed result can run for minutes,
// and the lease must survive it — and completes it with the landing
// record or an error, whatever the engine's answers make of it.
func (r *jobRun) runLandJob(ctx context.Context) {
	runCtx, abort := context.WithCancel(ctx)
	beatsDone := make(chan struct{})
	go r.heartbeats(runCtx, abort, beatsDone)
	defer func() {
		abort()
		<-beatsDone
	}()
	if r.grant.Push {
		r.runLandPushPhase(runCtx)
		return
	}
	if isLandBatch(r.grant) {
		r.runLandBatch(runCtx)
		return
	}
	r.runLandSquashPhase(runCtx)
}

// landPushAttempts bounds a landing's push attempts (§7.1, #133): a
// push the target's movement keeps rejecting is retried from a fresh
// fetch and squash, the check rerun on every attempt, up to this many
// attempts in all — so a landing that keeps losing the race to another
// landing's push fails with the rejection instead of parking after one
// retry.
const landPushAttempts = 5

// landRetryPause is the pause before a rejected push's next attempt
// (§7.1): short and growing — 2s, 4s, 8s, capped there — so concurrent
// landings stop colliding while a landing that keeps losing the race
// still ends in seconds, not minutes.
func landRetryPause(attempt int) time.Duration {
	pause := time.Duration(1<<uint(attempt)) * time.Second
	if pause > 8*time.Second {
		pause = 8 * time.Second
	}
	return pause
}

// runLandSquashPhase is the landing itself (§7.1): one attempt, then —
// for as long as the target's movement rejects the push, up to
// landPushAttempts attempts in all — another from a fresh fetch, a
// short growing pause between. A conflict or a failed check on any
// attempt is that attempt's outcome, not the runner's failure: the
// record carries the files or the check log, nothing is pushed, and
// the task parks for the foreman.
func (r *jobRun) runLandSquashPhase(ctx context.Context) {
	grant := r.grant
	switch {
	case grant.RepoURL == "":
		r.finishWithError(ctx, "the land job names no repo; nothing to land from")
		return
	case grant.LandTarget == "" || grant.Branch == "" || grant.BaseRef == "":
		r.finishWithError(ctx, fmt.Sprintf("the land job is incomplete: target %q, branch %q, base %q",
			grant.LandTarget, grant.Branch, grant.BaseRef))
		return
	case grant.LandMessage == nil:
		r.finishWithError(ctx, "the land job carries no message data for the squash commit")
		return
	}
	dir := landCloneDir(r.cfg.StateDir, grant)
	// The clone lives as long as this job (§7.1): held before it is
	// made, removed after everything that runs in it.
	defer r.holdLandClone(ctx, dir)()
	if err := r.prepareLandClone(ctx, dir, grant.RepoURL); err != nil {
		r.finishWithError(ctx, err.Error())
		return
	}
	// The land_ready gate (issue #87) runs before anything lands; its
	// answer completes the job here and the landing never starts.
	if !r.runLandReady(ctx, dir) {
		return
	}
	// The engine's re-check of a held member (§7.1 "Deciding a batch
	// hold") lands nothing: the command's yes releases the member into
	// the next batch, with its gate skipped there.
	if grant.LandRecheck {
		r.finishLandOutcome(ctx, outcomeLandReady, landReadyJSON{Outcome: outcomeLandReady, Gate: r.landGate})
		return
	}
	// The landing check sees what a work's check sees (§5.7, §5.8): the
	// extra checkouts, then the setup, run in the clone before the check.
	defer r.cleanupSetup()
	defer r.cleanupExtras()
	if why := r.prepareExtras(ctx); why != "" {
		if !r.gone(ctx, "checking out the extra repositories") {
			r.finishWithSetupError(ctx, why)
		}
		return
	}
	var out *landOutcome
	for attempt := 1; ; attempt++ {
		var err error
		out, err = r.landAttempt(ctx, dir)
		if err != nil {
			r.finishLandErr(ctx, err)
			return
		}
		if !out.pushRejected {
			break
		}
		// The target — or the waiting ref, under the ask and never
		// gates — moved under the push again (§7.1): after a short,
		// growing pause the landing tries once more from a fresh
		// fetch, squash and check. A conflict or a failed check ends
		// the next attempt as it ends the first; only a push still
		// rejected comes back here, and once the bound is spent the
		// job fails with the rejection — its words still the
		// target's movement, the count beside them — so the engine
		// sorts it as it always did.
		if attempt == landPushAttempts {
			r.finishWithError(ctx, fmt.Sprintf("the push was rejected after %d attempts (the target moved): %s",
				attempt, out.pushErr))
			return
		}
		r.cfg.Log.WarnContext(ctx, "the landing push was rejected; retrying from a fresh fetch",
			"job_id", grant.JobID, "attempt", attempt, "err", out.pushErr)
		select {
		case <-time.After(landRetryPause(attempt)):
		case <-ctx.Done():
			r.gone(ctx, "waiting to retry the landing push")
			r.finishWithError(ctx, "the run was no longer ours while the landing waited to retry its push")
			return
		}
	}
	rec := out.record()
	rec.Gate = r.landGate
	r.finishLand(ctx, rec)
}

// landSetupError is a failed setup before the landing check: an
// infrastructure failure of the job (§5.7), delivered like a work job's.
type landSetupError struct{ why string }

func (e *landSetupError) Error() string { return e.why }

// finishLandErr completes the land job with an attempt's error.
func (r *jobRun) finishLandErr(ctx context.Context, err error) {
	var setup *landSetupError
	if errors.As(err, &setup) {
		r.finishWithSetupError(ctx, setup.why)
		return
	}
	r.finishWithError(ctx, err.Error())
}

// landOutcome is one squash attempt's result (§7.1): the landing
// record's fields — conflict files and check log included, for the two
// outcomes that park the task — plus the push rejection the caller
// retries from a fresh fetch. An error return is an infrastructure
// failure the runner could not turn into any landing at all.
type landOutcome struct {
	target       string
	commit       string
	checkOK      bool
	checkLog     string
	pushed       string
	pushCmd      string
	afterErr     string
	conflict     []string
	conflictRef  string
	pushRejected bool
	pushErr      string
	predecessor  string
	retroTexts   []engine.RetroText
	checkReused  int64
}

func (o *landOutcome) record() landRecordJSON {
	return landRecordJSON{
		TargetBranch:   o.target,
		Commit:         o.commit,
		CheckPassed:    o.checkOK,
		Pushed:         o.pushed,
		PushCmd:        o.pushCmd,
		AfterLandErr:   o.afterErr,
		ConflictFiles:  o.conflict,
		ConflictRef:    o.conflictRef,
		CheckLog:       o.checkLog,
		Predecessor:    o.predecessor,
		RetroTexts:     o.retroTexts,
		CheckReusedJob: o.checkReused,
	}
}

// landAttempt runs one full landing attempt in the clone (§7.1):
// fetch, squash the task's own diff, check, then the push gate. The
// clone is reset clean first, so a rejected attempt never leaks into
// its retry.
func (r *jobRun) landAttempt(ctx context.Context, dir string) (*landOutcome, error) {
	grant := r.grant
	o := &landOutcome{target: grant.LandTarget}
	refs := []string{grant.LandTarget, grant.Branch}
	// A result branch is pruned once its task landed (§13.2), so a
	// dependent's recorded base may be gone from the remote: its task's
	// work is then in the history the squash lands on, and the diff is
	// read from there below instead of from the branch.
	basePruned := false
	if grant.BaseRef != grant.LandTarget && grant.BaseRef != grant.Branch {
		if _, _, family := engine.ParseTaskBranchRef(grant.BaseRef); family {
			holds, err := r.landRemoteHas(ctx, dir, grant.BaseRef)
			if err != nil {
				return nil, err
			}
			basePruned = !holds
		}
		if !basePruned {
			refs = append(refs, grant.BaseRef)
		}
	}
	if err := engine.CheckBaseFetchable(grant.BaseRef); err != nil {
		return nil, err
	}
	if err := r.landFetch(ctx, dir, refs...); err != nil {
		return nil, err
	}
	onto := "refs/heads/" + grant.LandTarget
	stack := grant.GatePush == engine.GateAsk || grant.GatePush == engine.GateNever
	if stack || grant.DropWaitingRef {
		if err := r.landFetchWaiting(ctx, dir); err != nil {
			return nil, err
		}
	}
	// The engine's record may mark the waiting ref stale (issue #205): a
	// restart forgot the landings on it, so it goes before anything
	// stacks, whatever the target makes of it.
	if err := r.landDropMarkedWaiting(ctx, dir); err != nil {
		return nil, err
	}
	if stack {
		// Landings that wait at the push gate — or land under never,
		// whose push is the user's — stack (§7.1): while the waiting
		// ref is ahead of the target — some landing still waits for
		// its push — this one squashes onto it, so it lands after them
		// and on top of any dependency among them. Once the target
		// holds the ref, the target is the base again.
		wait := landWaitRef(grant.LandTarget)
		if err := r.landDropStaleWaiting(ctx, dir, grant.LandTarget); err != nil {
			return nil, err
		}
		if r.landHasCommit(ctx, dir, wait) {
			pushed, err := r.landIsAncestor(ctx, dir, wait, onto)
			if err != nil {
				return nil, fmt.Errorf("compare the waiting landings with %s: %v", grant.LandTarget, err)
			}
			if !pushed {
				onto = wait
			}
		}
	}
	// The landing clone sits detached at the fetched target, or at the
	// waiting ref: no branch of its own is ever checked out, so the
	// fetches move no ref under a checkout and the squash commits ride a
	// detached HEAD.
	if out, err := r.landGit(ctx, dir, "checkout", "--quiet", "--force", "--detach", onto); err != nil {
		return nil, fmt.Errorf("check out %s: %v", onto, trimCmdError(out, err))
	}
	commit, conflict, refusal, err := r.landSquashOnto(ctx, dir, onto, landSquashSpec{
		taskID:       grant.TaskID,
		branch:       grant.Branch,
		baseRef:      grant.BaseRef,
		approvedHead: grant.ApprovedHead,
		msg:          grant.LandMessage,
		basePruned:   basePruned,
		retroFiles:   grant.RetroFiles,
	})
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		return nil, errors.New(refusal)
	}
	o.commit = commit
	if conflict != nil {
		o.conflict = conflict
		// The round names the published ref the squash was attempted on
		// (§7.1): the target, or the waiting stack under ask and never.
		o.conflictRef = grant.LandTarget
		if onto == landWaitRef(grant.LandTarget) {
			o.conflictRef = onto
		}
		return o, nil
	}
	// A retro's texts ride its landing record, read from the squashed
	// commit itself (§14.4).
	if len(grant.RetroFiles) > 0 {
		if o.retroTexts, err = r.retroTexts(ctx, dir, commit, grant.RetroFiles); err != nil {
			return nil, err
		}
	}
	// The result may be the very tree the approved head's own check
	// passed on (§7.1): that check is reused, and none runs here.
	o.checkReused = r.landCheckReuse(ctx, dir, grant.ApprovedHead, grant.ApprovedCheck)
	failed, output := false, ""
	if o.checkReused == 0 {
		if failed, output, err = r.landCheck(ctx, dir, fmt.Sprintf("job-%d-check.log", grant.JobID), ""); err != nil {
			return nil, err
		}
	}
	if failed {
		// §7.1: the check's failure is the landing's outcome; the log is
		// the job's artifact, nothing is pushed, and the attempt is
		// discarded.
		r.discardLandAttempt(ctx, dir)
		o.checkLog = output
		return o, nil
	}
	o.checkOK = true
	switch grant.GatePush {
	case engine.GateAsk:
		// §6.3: the landing waits at the push gate; the push phase,
		// queued by the user's release, pushes the recorded commit and
		// runs after_land. The commit waits on the remote's waiting ref,
		// fast-forward only, so it outlives this clone and any runner can
		// push it; a rejection means another landing moved the ref first,
		// and the caller retries from a fresh fetch and squash.
		if err := r.landPushWaiting(ctx, dir, grant.LandTarget); err != nil {
			r.discardLandAttempt(ctx, dir)
			o.pushRejected = true
			o.pushErr = err.Error()
			return o, nil
		}
		o.pushed = "waiting"
	case engine.GateNever:
		// §6.3: brigada never pushes the target; after_land runs now,
		// after the landing. The commit waits on the remote's waiting
		// ref — brigada's own, no branch of the user's (§7.1) — so the
		// recorded command is exact and runs from the user's own
		// repository: fetch the durable ref, push it to the target.
		if err := r.landPushWaiting(ctx, dir, grant.LandTarget); err != nil {
			r.discardLandAttempt(ctx, dir)
			o.pushRejected = true
			o.pushErr = err.Error()
			return o, nil
		}
		o.pushed = "local"
		o.pushCmd = landPushCmd(grant.LandTarget)
		o.afterErr = r.runAfterLand(ctx, dir)
	default:
		from, _ := r.landText(ctx, dir, "rev-parse", onto)
		if out, err := r.landGit(ctx, dir, "push", "--quiet", "origin", "HEAD:refs/heads/"+grant.LandTarget); err != nil {
			// The target moved (§7.1): the attempt is discarded and
			// the caller retries from a fresh fetch and squash.
			r.discardLandAttempt(ctx, dir)
			o.pushRejected = true
			o.pushErr = trimCmdError(out, err).Error()
			return o, nil
		}
		o.pushed = "pushed"
		o.predecessor = strings.TrimSpace(from)
		r.landPruneFamily(ctx, dir, grant.TaskID)
		o.afterErr = r.runAfterLand(ctx, dir)
	}
	return o, nil
}

// landSquashSpec is one landing's own diff (§7.1): the task, its result
// branch and recorded base, the head its approving review judged, the
// data of its squash message, and whether its base branch was pruned
// after its task landed.
type landSquashSpec struct {
	taskID       int64
	branch       string
	baseRef      string
	approvedHead string
	msg          *engine.LandMessage
	basePruned   bool
	// retroFiles are the member's listed files when it is a retro
	// (§14.3): its squashed commit must change none but them.
	retroFiles []string
}

// landSquashOnto squashes one landing's own diff onto the clone's HEAD,
// which sits at onto — the target, the waiting stack, or a batch's last
// passing member (§7.1). It returns the commit HEAD then names (the
// squash, or onto itself for an empty patch); the conflicting files,
// with the attempt discarded and HEAD left at onto; or a refusal of the
// landing's own — a head moved after its review, a diff git could not
// apply and named no file for — with nothing squashed. err is a failure
// of the runner's git itself.
func (r *jobRun) landSquashOnto(ctx context.Context, dir, onto string, s landSquashSpec) (commit string, conflict []string, refusal string, err error) {
	basePruned := s.basePruned
	head, err := r.landText(ctx, dir, "rev-parse", "refs/heads/"+s.branch)
	if err != nil {
		return "", nil, "", fmt.Errorf("read the fetched head of %s: %v", s.branch, err)
	}
	// The head that lands is the head that was approved (§7.1): a branch
	// that moved after the approving review is refused, nothing squashed
	// or pushed, and the task waits for the foreman.
	if s.approvedHead != "" && strings.TrimSpace(head) != s.approvedHead {
		return "", nil, fmt.Sprintf("%s is at %s, not the approved head %s: the branch moved after its review; nothing landed",
			s.branch, strings.TrimSpace(head), s.approvedHead), nil
	}
	commit, err = r.landText(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, "", err
	}
	commit = strings.TrimSpace(commit)
	// The task's own diff, base...branch (§7.1). The recorded base can
	// be a dependency's branch, and once that dependency landed as a
	// squash — its branch never joining the target's history — or the
	// task's own branch was rebuilt on the target, the base is no longer
	// an ancestor of the branch: diffed against it, the three-dot diff
	// would start at the stale merge-base and carry every change the
	// target made since, conflicting in files the task never touched. A
	// base the branch no longer sits on gives way to the base the squash
	// lands on, whose merge-base with the branch is the task's own point
	// of departure; a branch still stacked on its dependency's keeps it
	// while the base below (the target, or the waiting stack) lacks the
	// dependency's work. A dependency that has landed — its Brigada-Task
	// trailer on the history the squash lands on — makes the branch's
	// own base stale all the same: the branch may descend from the
	// dependency's old lineage while its tree was rebuilt on that
	// history's content, and the three-dot diff from the stale lineage
	// conflicts in the very files the task touched. The patch is then
	// the tree diff against the base the squash lands on — but only
	// while the branch's tree still contains that base's whole content,
	// for a branch that lacks the base's later changes (another task's
	// landing between the dependency's and this one's) would otherwise
	// carry their reverse; such a branch keeps its three-dot diff, which
	// holds its own change alone.
	diffBase := onto
	treePatched := false
	if s.baseRef == r.grant.LandTarget || s.baseRef == s.branch {
		diffBase = "refs/heads/" + s.baseRef
	} else if basePruned {
		// The pruned base's task landed — its work is on the history the
		// squash lands on — and the landing's Brigada-Branch trailer names
		// the tip the branch had when it landed (§7.1, §13.2). While the
		// task's branch still stacks on that tip, the pruned base's rule
		// holds with the tip in the branch's place: the tree diff when
		// the branch's tree holds the squash base's whole content, else
		// the three-dot diff from the tip, which resolves as an ancestor
		// of the branch. A branch rebuilt off the tip diffs against the
		// squash base, as any base the branch no longer descends from
		// does.
		id, _, _ := engine.ParseTaskBranchRef(s.baseRef)
		tip, err := landing.LandedBranchHead(ctx, dir, id)
		if err != nil {
			return "", nil, "", fmt.Errorf("read the landed tip of %s: %v", s.baseRef, err)
		}
		if tip != "" && r.landHasCommit(ctx, dir, tip) {
			if stacked, err := r.landIsAncestor(ctx, dir, tip, "refs/heads/"+s.branch); err != nil {
				return "", nil, "", fmt.Errorf("compare %s with %s: %v", s.baseRef, s.branch, err)
			} else if stacked {
				diffBase = tip
				treePatched = r.landBranchEncodes(ctx, dir, onto, s.branch)
			}
		}
	} else if stacked, err := r.landIsAncestor(ctx, dir, "refs/heads/"+s.baseRef, "refs/heads/"+s.branch); err != nil {
		return "", nil, "", fmt.Errorf("compare %s with %s: %v", s.baseRef, s.branch, err)
	} else if stacked {
		diffBase = "refs/heads/" + s.baseRef
		if id, _, ok := engine.ParseTaskBranchRef(s.baseRef); ok {
			landed, err := landing.Landed(ctx, dir, id)
			if err != nil {
				return "", nil, "", fmt.Errorf("read the landed mark of task %d: %v", id, err)
			}
			treePatched = landed && r.landBranchEncodes(ctx, dir, onto, s.branch)
		}
	}
	var patch []byte
	if treePatched {
		patch, err = landing.TreeDiff(ctx, dir, onto, s.branch, io.Discard)
		if err != nil {
			return "", nil, "", fmt.Errorf("diff %s %s: %v", onto, s.branch, err)
		}
	} else {
		patch, err = landing.Diff(ctx, dir, diffBase, s.branch, io.Discard)
		if err != nil {
			return "", nil, "", fmt.Errorf("diff %s...%s: %v", diffBase, s.branch, err)
		}
	}
	if len(patch) > 0 {
		// The message the hand-driven land builds (§7.1), from the data
		// the grant carries — the worker's own commit_message (§5.4)
		// included, which Message puts in place of the built subject and
		// body when the worker wrote one; the head is the fetched one,
		// the runner's to say.
		msg, _ := landing.Message(landing.Task{
			ID:            s.taskID,
			Title:         s.msg.Title,
			Branch:        s.branch,
			Head:          strings.TrimSpace(head),
			Spec:          s.msg.Spec,
			Summary:       s.msg.Summary,
			CommitMessage: s.msg.CommitMessage,
			Closes:        landing.IssueNumbers(s.msg.Closes),
			Refs:          landing.IssueNumbers(s.msg.Refs),
			Family:        s.msg.Family,
			Model:         s.msg.Model,
		})
		res, err := landing.Squash(ctx, dir, s.taskID, msg, patch, io.Discard)
		if err != nil {
			var conflict *landing.Conflict
			if errors.As(err, &conflict) {
				// §7.1: the attempt is discarded — nothing resolved,
				// nothing pushed — and the conflicting files are the
				// job's record. Git itself named none: its own words
				// carry the failure instead.
				r.discardLandAttempt(ctx, dir)
				if len(conflict.Files) > 0 {
					return commit, conflict.Files, "", nil
				}
				return "", nil, fmt.Sprintf("the task's diff no longer applies onto %s: %v", r.grant.LandTarget, conflict.Err), nil
			}
			return "", nil, "", fmt.Errorf("squash the task's diff onto %s: %v", r.grant.LandTarget, err)
		}
		if !res.Empty {
			tip, err := r.landText(ctx, dir, "rev-parse", "HEAD")
			if err != nil {
				return "", nil, "", err
			}
			commit = strings.TrimSpace(tip)
		}
		// An empty patch made no commit (§7.1): the record names the
		// head it was squashed onto, for the landing is already entirely
		// there.
	}
	// A retro's squashed commit is held to its listed files and to the
	// import's validation of their texts (§14.3): a path outside them or a
	// text that fails refuses the member, its attempt discarded back to
	// onto, and nothing of it lands.
	if len(s.retroFiles) > 0 {
		refusal, err := r.landPathCheck(ctx, dir, onto, commit, s.retroFiles)
		if err != nil {
			return "", nil, "", err
		}
		if refusal == "" {
			if refusal, err = r.landTextCheck(ctx, dir, onto, commit, s.retroFiles); err != nil {
				return "", nil, "", err
			}
		}
		if refusal != "" {
			r.landResetTo(ctx, dir, onto)
			return "", nil, refusal, nil
		}
	}
	return commit, nil, "", nil
}

// landCheck runs the setup and the project's default check on the
// clone's HEAD (§7.1, §5.7): failed with the check's output when it
// fails, its log saved as the job's check_log artifact under name with
// header ahead of it — a batch names the member and commit it checked.
// err is a setup that would not run (a landSetupError) or a run no
// longer the runner's.
func (r *jobRun) landCheck(ctx context.Context, dir, name, header string) (failed bool, output string, err error) {
	grant := r.grant
	if grant.CheckCmd == "" {
		return false, "", nil
	}
	if why := r.runSetup(ctx, dir, false); why != "" {
		if r.gone(ctx, "running the setup before the landing check") {
			return false, "", errors.New("the run was no longer ours while the landing setup ran")
		}
		return false, "", &landSetupError{why}
	}
	if r.gone(ctx, "running the setup before the landing check") {
		return false, "", errors.New("the run was no longer ours while the landing setup ran")
	}
	timeout := r.checkTimeout()
	check := noteTimeout(runCheckIn(ctx, dir, grant.CheckCmd, timeout, r.cfg.commandEnv(r.extraEnvVars()...)), timeout)
	if r.gone(ctx, "running the landing check") {
		return false, "", errors.New("the run was no longer ours while the landing check ran")
	}
	if !check.Failed() {
		return false, "", nil
	}
	if err := r.saveRecord(ctx, "check_log", name, []byte(header+check.Log)); err != nil {
		r.cfg.Log.WarnContext(ctx, "save the landing check log", "job_id", grant.JobID, "err", err)
	}
	return true, check.Output, nil
}

// landCheckReuse names the job whose passing check the landing at the
// clone's HEAD reuses (§7.1 "An identical tree is not checked again"), or
// 0 when the check must run. It reuses one only when the land job has a
// check to run and no extra repositories — whose heads feed a check
// without being part of the tree — the job that pushed approvedHead
// recorded a passing check (checked), that record's command and setup
// are the ones this job would run, and HEAD's tree is approvedHead's. A
// target that moved since the task's base changes the tree, so its
// landing runs the check; anything git cannot answer runs it too.
func (r *jobRun) landCheckReuse(ctx context.Context, dir, approvedHead string, checked *engine.CheckedBy) int64 {
	grant := r.grant
	if grant.CheckCmd == "" || checked == nil || checked.JobID == 0 || approvedHead == "" || len(grant.ExtraRepos) > 0 {
		return 0
	}
	if checked.Record == "" || checked.Record != checkRecord(grant.CheckCmd, grant.Setup) {
		return 0
	}
	head, err := r.landText(ctx, dir, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return 0
	}
	approved, err := r.landText(ctx, dir, "rev-parse", "--verify", approvedHead+"^{tree}")
	if err != nil {
		return 0
	}
	if h := strings.TrimSpace(head); h == "" || h != strings.TrimSpace(approved) {
		return 0
	}
	r.cfg.Log.InfoContext(ctx, "the landing's tree is the approved head's; reusing its check",
		"job_id", grant.JobID, "approved_head", approvedHead, "checked_by", checked.JobID)
	return checked.JobID
}

// runLandPushPhase performs the push phase of an already-recorded
// landing (§7.1): the push gate was released, and the runner pushes
// the recorded commit — no new squash — then runs after_land. The
// commit waits on the remote's waiting ref (landWaitRef), so whichever
// runner leases the phase fetches it there into the fresh clone it makes;
// a commit found on neither is reported, never re-made. The waiting
// landings form one stack, so pushing a later one pushes the earlier
// ones with it: a commit the target already holds is pushed already.
func (r *jobRun) runLandPushPhase(ctx context.Context) {
	grant := r.grant
	switch {
	case grant.RepoURL == "":
		r.finishWithError(ctx, "the push job names no repo; nothing to push to")
		return
	case grant.LandTarget == "" || grant.LandCommit == "":
		r.finishWithError(ctx, "the push job names no landing: no target branch or commit")
		return
	}
	dir := landCloneDir(r.cfg.StateDir, grant)
	// The clone lives as long as this job (§7.1): held before it is
	// made, removed after everything that runs in it.
	defer r.holdLandClone(ctx, dir)()
	if err := r.prepareLandClone(ctx, dir, grant.RepoURL); err != nil {
		r.finishWithError(ctx, err.Error())
		return
	}
	if err := r.landFetch(ctx, dir, grant.LandTarget); err != nil {
		r.finishWithError(ctx, err.Error())
		return
	}
	if err := r.landFetchWaiting(ctx, dir); err != nil {
		r.finishWithError(ctx, err.Error())
		return
	}
	// The recorded commit, exactly (§7.1): verified present, checked
	// out, pushed.
	if out, err := r.landGit(ctx, dir, "cat-file", "-e", grant.LandCommit+"^{commit}"); err != nil {
		r.finishWithError(ctx, fmt.Sprintf("the recorded landing commit %s is not on the target branch %s nor on its waiting ref %s on the remote: %v",
			grant.LandCommit, grant.LandTarget, landWaitRef(grant.LandTarget), trimCmdError(out, err)))
		return
	}
	if out, err := r.landGit(ctx, dir, "checkout", "--quiet", "--force", "--detach", grant.LandCommit); err != nil {
		r.finishWithError(ctx, fmt.Sprintf("check out the recorded commit %s: %v", grant.LandCommit, trimCmdError(out, err)))
		return
	}
	// The land_ready gate (issue #87) guards the push as it guarded the
	// landing: the released commit reaches the target only when the
	// command says yes.
	if !r.runLandReady(ctx, dir) {
		return
	}
	// Two tries: the stack's pushes run at once, so a rejection may be a
	// later landing's push that already carried this commit — the fresh
	// fetch tells, and only a target that still lacks it is a failure.
	predecessor := ""
	for try := 1; ; try++ {
		landed, err := r.landIsAncestor(ctx, dir, grant.LandCommit, "refs/heads/"+grant.LandTarget)
		if err != nil {
			r.finishWithError(ctx, fmt.Sprintf("compare %s with %s: %v", grant.LandCommit, grant.LandTarget, err))
			return
		}
		if landed {
			break
		}
		// The publication's link (§7.1): the head this push moves from.
		from, _ := r.landText(ctx, dir, "rev-parse", "refs/heads/"+grant.LandTarget)
		out, err := r.landGit(ctx, dir, "push", "--quiet", "origin", "HEAD:refs/heads/"+grant.LandTarget)
		if err == nil {
			predecessor = strings.TrimSpace(from)
			break
		}
		if try == 2 {
			r.finishWithError(ctx, fmt.Sprintf("push %s to %s: %v", grant.LandCommit, grant.LandTarget, trimCmdError(out, err)))
			return
		}
		if err := r.landFetch(ctx, dir, grant.LandTarget); err != nil {
			r.finishWithError(ctx, err.Error())
			return
		}
	}
	r.landPruneFamily(ctx, dir, grant.TaskID)
	r.finishLand(ctx, pushRecordJSON{
		TargetBranch: grant.LandTarget,
		Commit:       grant.LandCommit,
		Pushed:       "pushed",
		AfterLandErr: r.runAfterLand(ctx, dir),
		Predecessor:  predecessor,
		Gate:         r.landGate,
	})
}

// runLandReady runs the land_ready gate (issue #87) in the landing
// clone before anything lands or pushes: the repo-relative command the
// grant carries, under the environment of a check (§5.8: credentials
// and brigada's variables scrubbed) and the after_land timeout
// convention (§6.3) — but as a gate, which after_land never is: it runs
// after the landing and reports, this runs before and decides. Its
// answers:
//
//   - exit 0: the landing proceeds;
//   - exit 1: held — the command's own hold; the job completes with the
//     outcome held and the command's first output line;
//   - exit 2, any other exit, a spawn failure or a timeout: not ready —
//     the job completes with the outcome not ready, the command's last
//     exit and a short reason, and the engine requeues the landing on
//     its not-before backoff.
//
// A grant that says SkipLandReady — the engine's mark that an approval
// already released the gate's hold — runs nothing. false when the gate
// completed the job; the caller lands nothing.
func (r *jobRun) runLandReady(ctx context.Context, dir string) bool {
	grant := r.grant
	if grant.LandReady == "" || grant.SkipLandReady {
		return true
	}
	held, notReady := r.landReadyAnswer(ctx, dir)
	switch {
	case held != nil:
		r.finishLandOutcome(ctx, outcomeLandHeld, *held)
		return false
	case notReady != nil:
		r.finishLandOutcome(ctx, outcomeLandNotReady, *notReady)
		return false
	}
	return true
}

// landReadyAnswer runs the land_ready command once and words its answer:
// both nil for exit 0, the held record for exit 1, the not-ready record
// for every other way it could not say yes.
//
// The run is observed (§7.1 "The checked head and suspects"): the remote
// head of the ref it checks immediately before and after, then — when
// that ref is the landing target — the first landing fetch, which must
// agree with the head after. Heads that moved, a lookup that failed or a
// fetch that disagrees make the answer not ready whatever the exit, the
// raw exit kept. The evidence rides every record of the job.
func (r *jobRun) landReadyAnswer(ctx context.Context, dir string) (held *landHeldJSON, notReady *landNotReadyJSON) {
	timeout := r.checkTimeout()
	ev := r.landGateIdentity(dir)
	ev.Before = r.landRemoteHead(ctx, dir, ev.Ref)
	res := runCheckIn(ctx, dir, r.grant.LandReady, timeout, r.cfg.commandEnv())
	ev.After = r.landRemoteHead(ctx, dir, ev.Ref)
	ev.Exit, ev.Line = res.ExitCode, firstLineOf(res.Output)
	r.landGate = &ev
	if res.Failed() && (res.ExitCode != 1 || res.TimedOut) {
		reason := ""
		switch {
		case res.TimedOut:
			reason = "timed out after " + compactDuration(timeout)
		case res.ExitCode < 0:
			reason = "the command did not run"
		}
		return nil, &landNotReadyJSON{Outcome: outcomeLandNotReady, Exit: res.ExitCode, Reason: reason, Gate: &ev}
	}
	if why := landHeadsUnstable(&ev); why != "" {
		return nil, &landNotReadyJSON{Outcome: outcomeLandNotReady, Exit: res.ExitCode, Reason: why, Gate: &ev}
	}
	if ev.Ref == r.grant.LandTarget {
		if ok, why := r.landFetchAgrees(ctx, dir, ev.After); !ok {
			return nil, &landNotReadyJSON{Outcome: outcomeLandNotReady, Exit: res.ExitCode, Reason: why, Gate: &ev}
		}
	}
	ev.Stable = true
	if res.Failed() {
		return &landHeldJSON{Outcome: outcomeLandHeld, Line: ev.Line, Gate: &ev}, nil
	}
	return nil, nil
}

// finishLandOutcome completes the land job with a land_ready gate
// outcome (issue #87) and its record.
func (r *jobRun) finishLandOutcome(ctx context.Context, outcome string, rec any) {
	b, err := json.Marshal(rec)
	if err != nil {
		r.finishWithError(ctx, "encode the land_ready record: "+err.Error())
		return
	}
	r.deliver(ctx, api.Completion{Result: string(b), Outcome: outcome})
}

// firstLineOf returns s's first line, trimmed and bounded, so a held
// record carries the gate's own words without its whole output.
func firstLineOf(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	line = strings.TrimSpace(strings.TrimRight(line, "\r"))
	if len(line) > 400 {
		cut := 400
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = line[:cut]
	}
	return line
}

// runAfterLand runs the after_land command (§6.3) in the landing
// clone, under the environment of a check (credentials and brigada's
// variables scrubbed, §5.8): its failure is reported —
// in the record and the history — and never undone, never a change to
// what landed. "" when none ran or it passed.
func (r *jobRun) runAfterLand(ctx context.Context, dir string) string {
	if r.grant.AfterLand == "" {
		return ""
	}
	timeout := r.checkTimeout()
	res := runCheckIn(ctx, dir, r.grant.AfterLand, timeout, r.cfg.commandEnv())
	if !res.Failed() {
		return ""
	}
	why := fmt.Sprintf("exit %d: %s", res.ExitCode, res.Output)
	if res.TimedOut {
		why = fmt.Sprintf("timed out after %s: %s", compactDuration(timeout), res.Output)
	}
	return tailOf(strings.TrimSpace(why), 2<<10)
}

// finishLand completes the land job with a record's JSON (§7.1): the
// landing record, or the push phase's.
func (r *jobRun) finishLand(ctx context.Context, rec any) {
	b, err := json.Marshal(rec)
	if err != nil {
		r.finishWithError(ctx, "encode the landing record: "+err.Error())
		return
	}
	r.deliver(ctx, api.Completion{Result: string(b)})
}

// landCloneDir names the task's landing clone under the runner's state
// directory (§7.1): one per task, and it lives as long as the job that
// uses it — each land, land-batch or push-phase job creates it and
// removes it when the job ends (holdLandClone), so no later job, push
// phase or retry finds it. Cut from the runner's mirror when there is
// one (prepareLandClone), with origin the real remote. Never the user's
// own worktree.
func landCloneDir(stateDir string, grant *api.JobGrant) string {
	return filepath.Join(stateDir, "lands", fmt.Sprintf("task-%d", grant.TaskID))
}

// landCloneHolds is the registry of the landing clones this process's
// running jobs hold (§7.1): a clone is removed only when no live job
// holds it. The lock covers the decision and the rename of the
// directory aside (removeAside) — so a job that takes a hold never
// clones into a directory on its way out — but not the deletion, which
// runs after the unlock, so a large clone's removal never stalls
// another job's hold.
type landCloneHolds struct {
	mu   sync.Mutex
	held map[string]int
}

// landClones is the process's registry, keyed by the clone's path: the
// state directory is one runner's own (lockStateDir), so a path names
// one runner's clone.
var landClones = &landCloneHolds{held: map[string]int{}}

// hold records one more live job on dir.
func (h *landCloneHolds) hold(dir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held[dir]++
}

// Seams for the tests: the rename that moves a clone aside and the
// deletion of the renamed directory.
var (
	landRenameDir = os.Rename
	landRemoveDir = removeAllWritableErr
)

// landRemovingMark separates a clone's name from the random suffix of
// its aside name: task-<id>.removing-<random>, which still starts with
// task- so the start sweep collects one a crash leaves.
const landRemovingMark = ".removing-"

// removeAside renames dir to a unique sibling and returns its name, ""
// for a dir that is missing. The caller holds h.mu.
func removeAside(dir string) (string, error) {
	aside := fmt.Sprintf("%s%s%016x", dir, landRemovingMark, rand.Uint64())
	if err := landRenameDir(dir, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return aside, nil
}

// removeRenamed deletes the aside dir, outside the lock.
func removeRenamed(aside string) error {
	if aside == "" {
		return nil
	}
	return landRemoveDir(aside)
}

// release drops one job's hold on dir and removes the clone when no
// other live job holds it. removed is false while another job holds it
// (nil error) and when the rename aside fails (that error; the dir stays
// where it was and the hold is dropped); otherwise true — with the
// delete's error when the renamed dir could not be deleted, left for the
// start sweep. A missing dir is true, nil.
func (h *landCloneHolds) release(dir string) (removed bool, err error) {
	h.mu.Lock()
	if h.held[dir] > 1 {
		h.held[dir]--
		h.mu.Unlock()
		return false, nil
	}
	delete(h.held, dir)
	aside, err := removeAside(dir)
	h.mu.Unlock()
	if err != nil {
		return false, err
	}
	return true, removeRenamed(aside)
}

// removeUnheld removes dir unless a live job holds it, with release's
// (removed, err) meaning.
func (h *landCloneHolds) removeUnheld(dir string) (removed bool, err error) {
	h.mu.Lock()
	if h.held[dir] > 0 {
		h.mu.Unlock()
		return false, nil
	}
	aside, err := removeAside(dir)
	h.mu.Unlock()
	if err != nil {
		return false, err
	}
	return true, removeRenamed(aside)
}

// holdLandClone takes the job's hold on its landing clone, before the
// clone is prepared, and returns the job's end: the hold released and
// the clone removed, whatever the job's outcome, unless another live
// job still holds it (§7.1). A removal that fails is logged and is
// never the job's failure; the runner's next start sweeps what is left.
func (r *jobRun) holdLandClone(ctx context.Context, dir string) func() {
	landClones.hold(dir)
	return func() {
		if _, err := landClones.release(dir); err != nil {
			r.cfg.Log.WarnContext(ctx, "remove the landing clone", "job_id", r.grant.JobID, "dir", dir, "err", err)
		}
	}
}

// sweepLandClones removes the task landing clones a dead runner left
// under the state directory (§7.1): every lands/task-* directory no
// live job holds. The sync clones beside them (lands/sync-*) and any
// other name stay.
func sweepLandClones(ctx context.Context, stateDir string, log *slog.Logger) {
	root := filepath.Join(stateDir, "lands")
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.WarnContext(ctx, "sweep the landing clones a dead runner left", "dir", root, "err", err)
		}
		return
	}
	swept := 0
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "task-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		// An aside dir a crash left names no holder: delete it as it is.
		if strings.Contains(e.Name(), landRemovingMark) {
			if err := landRemoveDir(dir); err != nil {
				log.WarnContext(ctx, "sweep a landing clone a dead runner left", "dir", dir, "err", err)
				continue
			}
			swept++
			continue
		}
		removed, err := landClones.removeUnheld(dir)
		if err != nil {
			log.WarnContext(ctx, "sweep a landing clone a dead runner left", "dir", dir, "err", err)
			continue
		}
		if removed {
			swept++
		}
	}
	if swept > 0 {
		log.InfoContext(ctx, "swept the landing clones a dead runner left", "removed", swept)
	}
}

// prepareLandClone creates the task's landing clone (§7.1) — or, when
// another live job of this runner holds it, takes it as it stands — and
// leaves it clean and detached: a hard reset and a clean, so no
// attempt's leftovers — conflict markers, staged files, a check's
// build — reach the next attempt, and no branch checked out, so the
// fetches never move a ref under a checkout. The caller holds the
// clone first (holdLandClone) and removes it when its job ends, so a
// job, a push phase or a retry normally makes a fresh clone: cut from
// the runner's mirror of the repo when it has one (a hardlinked local
// clone, so the job costs about a working tree), otherwise cloned in
// full from the remote. Either way origin is the real remote.
func (r *jobRun) prepareLandClone(ctx context.Context, dir, repoURL string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return fmt.Errorf("create the landing clones directory: %w", err)
		}
		// A clone cut short must not leave a half clone a job would
		// take for a whole one.
		_ = os.RemoveAll(dir)
		fromMirror, err := r.cloneLandDir(ctx, dir, repoURL)
		if err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
		if out, err := r.landGit(ctx, dir, "checkout", "--quiet", "--detach"); err != nil {
			_ = os.RemoveAll(dir)
			return fmt.Errorf("detach the landing clone: %v", trimCmdError(out, err))
		}
		if fromMirror {
			if err := r.dropClonedRefs(ctx, dir); err != nil {
				_ = os.RemoveAll(dir)
				return err
			}
		}
	}
	// The squash commits in this clone: a host with no identity of its
	// own gets the runner's fallback, one with an identity keeps it.
	for _, kv := range fallbackIdentity {
		if _, err := r.landGit(ctx, dir, "config", "--get", kv[0]); err == nil {
			continue
		}
		if out, err := r.landGit(ctx, dir, "config", kv[0], kv[1]); err != nil {
			return fmt.Errorf("set %s on the landing clone: %v", kv[0], trimCmdError(out, err))
		}
	}
	r.discardLandAttempt(ctx, dir)
	return nil
}

// discardLandAttempt wipes an attempt's traces from the landing clone
// (§7.1): a conflict's markers and index, a stopped check's build, a
// rejected push's tree. Nothing is resolved, nothing pushed.
func (r *jobRun) discardLandAttempt(ctx context.Context, dir string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _ = r.landGit(ctx, dir, "reset", "--quiet", "--hard")
	_, _ = r.landGit(ctx, dir, "clean", "--quiet", "-fdx")
}

// landFetch fetches refs into the landing clone by exact name (§7.1),
// as the hand-driven land fetches: no tags, no prune, nothing but the
// named branches, forced only into the clone's own local refs.
//
// A land target the remote does not have yet — a fresh staging branch —
// is created from the default branch on first use: the clone's own ref
// is cut from the default branch, and the landing's push creates it on
// the remote.
func (r *jobRun) landFetch(ctx context.Context, dir string, refs ...string) error {
	target := r.grant.LandTarget
	fresh := false
	for i, ref := range refs {
		if ref != target || target == "" {
			continue
		}
		out, err := r.landGit(ctx, dir, "ls-remote", "--heads", "origin", "refs/heads/"+target)
		if err != nil {
			return fmt.Errorf("look for %s on %s: %v", target, redactURL(r.grant.RepoURL), trimCmdError(out, err))
		}
		if strings.TrimSpace(string(out)) != "" {
			break
		}
		if r.grant.DefaultBranch == "" || r.grant.DefaultBranch == target {
			return fmt.Errorf("%s does not exist on %s and there is no default branch to create it from", target, redactURL(r.grant.RepoURL))
		}
		fresh = true
		refs = append(append([]string(nil), refs[:i]...), refs[i+1:]...)
		refs = append(refs, r.grant.DefaultBranch)
		break
	}
	args := []string{"fetch", "--quiet", "--no-tags", "origin"}
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		args = append(args, fmt.Sprintf("+refs/heads/%s:refs/heads/%s", ref, ref))
	}
	if out, err := r.landGit(ctx, dir, args...); err != nil {
		return fmt.Errorf("fetch %s from %s: %v", strings.Join(refs, ", "), redactURL(r.grant.RepoURL), trimCmdError(out, err))
	}
	if fresh {
		if out, err := r.landGit(ctx, dir, "update-ref", "refs/heads/"+target, "refs/heads/"+r.grant.DefaultBranch); err != nil {
			return fmt.Errorf("create %s from %s: %v", target, r.grant.DefaultBranch, trimCmdError(out, err))
		}
	}
	return nil
}

// landRemoteHas reports whether the remote holds the branch: false when
// it answers cleanly that it does not, an error when it could not be
// asked.
func (r *jobRun) landRemoteHas(ctx context.Context, dir, branch string) (bool, error) {
	out, err := r.landGit(ctx, dir, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return false, fmt.Errorf("look for %s on %s: %v", branch, redactURL(r.grant.RepoURL), trimCmdError(out, err))
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// landPruneFamily deletes the landed task's whole branch family from
// the remote (§13.2), right after the landing's commit is on the
// target: the first attempt's branch, the re-lease and restart
// branches, the salvages — the work they carried is contained in the
// target, so the deletion is unconditionally safe. The grant carries no
// restart-round data, so the exact set is read off the remote itself:
// every head the family's matcher maps to the task's id, never a glob —
// brigada/task-<id>* would catch a task id that merely shares the
// numeric prefix, and the land target, the plans branch and the user's
// branches are never the matcher's. A failure — the remote refusing, a
// network fault — is logged, never the landing's: the push landed the
// task, and the engine-start sweep tries the deletion again.
func (r *jobRun) landPruneFamily(ctx context.Context, dir string, taskID int64) {
	grant := r.grant
	out, err := r.landGit(ctx, dir, "ls-remote", "--heads", "origin")
	if err != nil {
		r.cfg.Log.WarnContext(ctx, "list the remote's branches to prune the landed task's family",
			"job_id", grant.JobID, "task_id", taskID, "err", trimCmdError(out, err))
		return
	}
	var doomed []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name := strings.TrimPrefix(f[1], "refs/heads/")
		if id, _, ok := engine.ParseTaskBranchRef(name); ok && id == taskID {
			doomed = append(doomed, ":"+f[1])
		}
	}
	if len(doomed) == 0 {
		return
	}
	args := append([]string{"push", "--quiet", "origin"}, doomed...)
	if out, err := r.landGit(ctx, dir, args...); err != nil {
		r.cfg.Log.WarnContext(ctx, "prune the landed task's branch family from the remote",
			"job_id", grant.JobID, "task_id", taskID, "err", trimCmdError(out, err))
	}
}

// landWaitRef names the remote ref the target's waiting landings sit on
// (§7.1, §6.3): the newest landing that waits at the push gate, with
// every earlier one beneath it. Outside refs/heads, so it is no branch
// of the user's, and moved only by fast-forward pushes, so no waiting
// commit ever drops off it.
func landWaitRef(target string) string {
	return "refs/brigada/land/" + target
}

// landPushCmd is the exact command a gate_push never landing records for
// the user (§6.3, §7.1): the commit waits on the remote's waiting ref,
// so the command runs from the user's own repository — fetch the
// durable ref, push it to the target — never from the runner's clone.
func landPushCmd(target string) string {
	return "git fetch origin " + landWaitRef(target) + " && git push origin FETCH_HEAD:refs/heads/" + target
}

// landPushWaiting pushes the landing clone's HEAD to the target's
// waiting ref (§7.1), fast-forward only: the commit then outlives the
// clone, for the push phase of any runner — or, under gate_push never,
// the user's own repository.
func (r *jobRun) landPushWaiting(ctx context.Context, dir, target string) error {
	out, err := r.landGit(ctx, dir, "push", "--quiet", "origin", "HEAD:"+landWaitRef(target))
	if err != nil {
		return trimCmdError(out, err)
	}
	return nil
}

// landFetchWaiting fetches the waiting refs into the landing clone
// (§7.1), pruning the ones the remote no longer has. A remote with none
// is no failure: the glob then matches nothing.
func (r *jobRun) landFetchWaiting(ctx context.Context, dir string) error {
	if out, err := r.landGit(ctx, dir, "fetch", "--quiet", "--no-tags", "--prune", "origin",
		"+refs/brigada/land/*:refs/brigada/land/*"); err != nil {
		return fmt.Errorf("fetch the waiting landings from %s: %v", redactURL(r.grant.RepoURL), trimCmdError(out, err))
	}
	return nil
}

// landDropStaleWaiting deletes the target's waiting ref from the remote
// when the target no longer fast-forwards to it (§7.1): the target moved
// past the waiting landings by another route — a hand landing, a
// cherry-pick — so nothing can push them, and stacking on the ref would
// carry a dead history. A ref the target can still fast-forward to is
// left alone. The local copy goes too, so the stack check that follows
// sees none.
func (r *jobRun) landDropStaleWaiting(ctx context.Context, dir, target string) error {
	wait := landWaitRef(target)
	head := "refs/heads/" + target
	if !r.landHasCommit(ctx, dir, wait) || !r.landHasCommit(ctx, dir, head) {
		return nil
	}
	ff, err := r.landIsAncestor(ctx, dir, head, wait)
	if err != nil {
		return fmt.Errorf("compare %s with the waiting landings: %v", target, err)
	}
	if ff {
		return nil
	}
	// A ref the target already holds is not stale: nothing waits on it,
	// and the stack check treats it as pushed.
	held, err := r.landIsAncestor(ctx, dir, wait, head)
	if err != nil {
		return fmt.Errorf("compare the waiting landings with %s: %v", target, err)
	}
	if held {
		return nil
	}
	return r.landDeleteWaiting(ctx, dir, target, "dropped a stale waiting ref the target moved past")
}

// landDropMarkedWaiting deletes the target's waiting ref from the remote,
// and the local copy, when the grant carries the engine's stale-ref mark
// (issue #205): a restart forgot the landing that waited on the ref and
// every landing stacked on it, so their commits must not be stacked on
// again — even though the target may still fast-forward to the ref, which
// the positional check (landDropStaleWaiting) would keep. Every attempt
// acts on it: an attempt that pushed the waiting ref never retries, so a
// ref found again on a retry was pushed by another landing — one leased
// before the mark, its stack still carrying the forgotten commit — and
// goes too. The drop is reported on the job's completion (staleDropped),
// and the engine settles it as it settles a positional drop, forgetting
// the landings that sat on the ref; a ref already gone is no drop, and the
// landing spends the mark.
func (r *jobRun) landDropMarkedWaiting(ctx context.Context, dir string) error {
	if !r.grant.DropWaitingRef {
		return nil
	}
	target := r.grant.LandTarget
	if !r.landHasCommit(ctx, dir, landWaitRef(target)) {
		return nil
	}
	return r.landDeleteWaiting(ctx, dir, target, "dropped the waiting ref a restart made stale")
}

// landDeleteWaiting deletes the target's waiting ref from the remote and
// the landing clone, and records the drop for the job's completion.
func (r *jobRun) landDeleteWaiting(ctx context.Context, dir, target, msg string) error {
	wait := landWaitRef(target)
	if out, err := r.landGit(ctx, dir, "push", "--quiet", "origin", ":"+wait); err != nil {
		return fmt.Errorf("drop the stale waiting ref %s: %v", wait, trimCmdError(out, err))
	}
	// The remote ref is gone: the engine hears so even if the local
	// cleanup fails.
	r.staleDropped = target
	if out, err := r.landGit(ctx, dir, "update-ref", "-d", wait); err != nil {
		return fmt.Errorf("drop the local %s: %v", wait, trimCmdError(out, err))
	}
	r.cfg.Log.WarnContext(ctx, msg, "ref", wait)
	return nil
}

// landHasCommit reports whether ref names a commit in the landing clone.
func (r *jobRun) landHasCommit(ctx context.Context, dir, ref string) bool {
	_, err := r.landGit(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// landIsAncestor reports whether commit is reachable from ref in the
// landing clone: git's own answer, an error only when git could not
// give one.
func (r *jobRun) landIsAncestor(ctx context.Context, dir, commit, ref string) (bool, error) {
	out, err := r.landGit(ctx, dir, "merge-base", "--is-ancestor", commit, ref)
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, trimCmdError(out, err)
}

// landBranchEncodes reports whether branch's tree already holds every
// change base made since their merge-base (§7.1): the base's content is
// contained in the branch — a branch rebuilt on it — so the tree diff
// against the base carries the task's own changes alone and reverses
// nothing. Decided by the trivial three-way merge of the two over their
// merge-base: it must resolve without a conflict and its result must be
// the branch's own tree, so a change of the base the branch lacks —
// another task's landing between the dependency's and this one's, on a
// branch never rebuilt — keeps the three-dot diff from the dependency's
// branch, and so does an edit the trivial merge cannot resolve. The
// index the merge writes is reset; the working tree is never touched.
func (r *jobRun) landBranchEncodes(ctx context.Context, dir, base, branch string) bool {
	mb, err := r.landText(ctx, dir, "merge-base", base, "refs/heads/"+branch)
	if err != nil {
		return false
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = r.landGit(ctx, dir, "reset", "--quiet", "--mixed", "HEAD")
	}()
	if _, err := r.landGit(ctx, dir, "read-tree", "-m",
		strings.TrimSpace(mb), base, "refs/heads/"+branch); err != nil {
		return false
	}
	merged, err := r.landText(ctx, dir, "write-tree")
	if err != nil {
		return false
	}
	tree, err := r.landText(ctx, dir, "rev-parse", "refs/heads/"+branch+"^{tree}")
	if err != nil {
		return false
	}
	return strings.TrimSpace(merged) == strings.TrimSpace(tree)
}

// landGit runs one git command in the landing clone with the runner's
// own environment, where its credentials live (§5.1) — the same rule
// the workspace's git follows. Both streams come back; git names its
// failures on stderr.
func (r *jobRun) landGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, r.cfg.GitEnv...)
	var combined strings.Builder
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	if err := cmd.Run(); err != nil {
		return []byte(combined.String()), err
	}
	return []byte(combined.String()), nil
}

// landText is landGit for a command whose stdout is the answer.
func (r *jobRun) landText(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := r.landGit(ctx, dir, args...)
	if err != nil {
		return "", trimCmdError(out, err)
	}
	return string(out), nil
}

// cloneLandDir makes the landing clone at dir and reports whether it
// was cut from the runner's mirror. With the mirror present it takes
// the mirror's lock for the length of one `git clone --local`, which
// hardlinks the object files (no alternates: a later fetch, gc or
// re-clone of the mirror cannot take away objects the clone uses), then
// points origin at the real remote. With no mirror — a runner that has
// run no work job for this repo — it clones the remote in full; the
// landing never creates a mirror.
func (r *jobRun) cloneLandDir(ctx context.Context, dir, repoURL string) (bool, error) {
	mirror := mirrorPath(r.cfg.StateDir, repoURL)
	release, err := lockMirror(ctx, mirror)
	if err != nil {
		return false, err
	}
	fromMirror := false
	var out []byte
	if _, serr := os.Stat(mirror); serr == nil {
		fromMirror = true
		out, err = r.landGit(ctx, filepath.Dir(dir), "clone", "--quiet", "--local", "--no-checkout", mirror, dir)
		if err != nil {
			// An unreadable or corrupt mirror: the remote is the
			// source, unless the run itself was cut short.
			if ctx.Err() == nil {
				fromMirror = false
				_ = os.RemoveAll(dir)
			}
		} else {
			// The mirror's HEAD can dangle (the remote renamed or
			// deleted its default branch and the pruning fetch dropped
			// it): the clone is then unborn and cannot be detached.
			// Take the full clone from the remote instead.
			if _, perr := r.landGit(ctx, dir, "rev-parse", "--verify", "-q", "HEAD^{commit}"); perr != nil {
				fromMirror = false
				_ = os.RemoveAll(dir)
			}
		}
	}
	release()
	if !fromMirror {
		out, err = r.landGit(ctx, filepath.Dir(dir), "clone", "--quiet", repoURL, dir)
	}
	if err != nil {
		return false, fmt.Errorf("clone %s: %v", redactURL(repoURL), trimCmdError(out, err))
	}
	if fromMirror {
		if out, err := r.landGit(ctx, dir, "remote", "set-url", "origin", repoURL); err != nil {
			return false, fmt.Errorf("point the landing clone at %s: %v", redactURL(repoURL), trimCmdError(out, err))
		}
		// Absent is fine (exit 5): the mirror's own pushurl is not copied.
		_, _ = r.landGit(ctx, dir, "config", "--unset-all", "remote.origin.pushurl")
	}
	return fromMirror, nil
}

// dropClonedRefs deletes every ref the local clone copied from the
// mirror — its branches, tags, refs/brigada/* and remote-tracking refs —
// from the clone (never the mirror), so every ref the landing reads is
// one it fetched from the real remote itself, or an exact SHA. HEAD is
// detached by now. Only the clone's own ref store is touched.
func (r *jobRun) dropClonedRefs(ctx context.Context, dir string) error {
	// The symbolic origin/HEAD goes first: update-ref would otherwise
	// see it and its target as two updates of one ref.
	_, _ = r.landGit(ctx, dir, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	out, err := r.landGit(ctx, dir, "for-each-ref", "--format=delete %(refname)")
	if err != nil {
		return fmt.Errorf("list the landing clone's refs: %v", trimCmdError(out, err))
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "update-ref", "--stdin")
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), r.cfg.GitEnv...)
	cmd.Stdin = strings.NewReader(string(out))
	if o, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("drop the refs the landing clone copied: %v", trimCmdError(o, err))
	}
	return nil
}
