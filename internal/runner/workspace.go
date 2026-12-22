package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/landing"
	"github.com/Blackfire-AI/brigada/internal/projecturl"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// A runner's workspace (§5.1, product rule 6): a per-repo mirror cache
// under the runner's state directory, and one git worktree per task,
// on the branch the job's grant names, built from the job's base ref —
// or, for a fix round, from the head of the branch it continues. The
// mirror is cloned once and fetched afterwards; the worktree is removed
// after the job completes. The runner pushes result branches to the
// repo's remote itself, with its own credentials (config or
// environment), which never reach the worker's argv or prompt.

// taskBranch is the runner's own fallback naming for a result branch
// (§5.1): brigada/task-<id>, with an attempt suffix once a job was
// re-leased. It names the branch only when the grant carries none — an
// engine that does not name branches itself.
func taskBranch(taskID, attempt int64) string {
	if attempt <= 1 {
		return fmt.Sprintf("brigada/task-%d", taskID)
	}
	return fmt.Sprintf("brigada/task-%d-a%d", taskID, attempt)
}

// grantBranch is the branch the job's grant names it to work on: the
// engine's choice, made once at the job's first lease and kept by its
// later leases. A grant without one — an older engine — falls back to
// the runner's own naming above.
func grantBranch(grant *api.JobGrant) string {
	if grant.Branch != "" {
		return grant.Branch
	}
	return taskBranch(grant.TaskID, grant.Attempt)
}

// isFixJob reports whether the grant is a fix round (§3): the round
// that continues the task's existing branch — after a failed check, a
// changes verdict, or as the answer that resumes the author's session —
// instead of starting one from the base ref.
func isFixJob(grant *api.JobGrant) bool {
	return engine.Kind(grant.Kind) == engine.KindFix
}

// workspace is one task's materialized checkout.
type workspace struct {
	mirror string // the repo's cached bare mirror
	dir    string // the task's worktree
	branch string
	base   string // the commit the worktree was built on
	// holdsBranch is whether branch is registered as checked out by this
	// worktree (see holdBranch); guarded by the mirror's lock.
	holdsBranch bool
	// holdsDir is whether this worktree registered its directory as
	// occupied (see holdWorktreeDir); guarded by the mirror's lock.
	holdsDir bool
	repoURL  string
	gitEnv   []string
	// leased is whether leaseSHA was recorded; leaseSHA is the commit the
	// remote's branch held when the job's worktree was prepared ("" when
	// the remote had no such branch), the lease ensurePushed publishes
	// under (§5.4). A workspace built without it publishes with a plain
	// push.
	leased   bool
	leaseSHA string
	// baseRef is the job's base as resolved in the worktree, and
	// baseCommit the commit it named when the worktree was prepared,
	// pinned: the mirror's refs move under later jobs' fetches. The
	// branch guard (§5.2) holds HEAD to the base's history; "" when the
	// base could not be read, and the guard does not ask.
	baseRef    string
	baseCommit string
	// conflictHead is the head of the grant's conflict ref the runner
	// merged into the worktree before the worker (§7.1 conflict rounds);
	// "" when the job is no conflict round. conflictClean is whether that
	// merge left no unmerged path: the runner committed the two-parent
	// merge itself and no worker runs.
	conflictHead  string
	conflictClean bool
	// conflictPaths are the paths the pre-worker merge left unmerged for
	// the worker to resolve (§7.1): the merge's own set, which the review
	// after the round names. Empty for a clean merge or no conflict round.
	conflictPaths []string
	// run is the Brigada-Run stamp of a work job (runStampOf), put on the
	// head of every push of its result and read back to recognise a remote
	// head an earlier lease or job of the same task run pushed (§5.4); nil
	// for any other job, which stamps and recognises nothing.
	run *runStamp
	// ownStart is whether the worktree started at such a head: the run's
	// earlier work, which a stopped run still holds and reports (§5.6).
	ownStart bool
}

// runTrailer is the trailer the runner's commit on a work job's task
// branch carries (§5.4): Brigada-Run: <task id>/<run>/<job id>/<attempt>,
// the run being the grant's session generation — the task's restarts so
// far, kept by a re-lease of the job and by the publish retry of the
// same run — and the job and attempt the lease that pushed it.
const runTrailer = "Brigada-Run"

// runStamp is one Brigada-Run value.
type runStamp struct{ task, run, job, attempt int64 }

func (s runStamp) String() string {
	return fmt.Sprintf("%d/%d/%d/%d", s.task, s.run, s.job, s.attempt)
}

// parseRunStamp reads a Brigada-Run value; false for one that is not
// four numbers.
func parseRunStamp(v string) (runStamp, bool) {
	var s runStamp
	parts := strings.Split(strings.TrimSpace(v), "/")
	if len(parts) != 4 {
		return s, false
	}
	nums := []*int64{&s.task, &s.run, &s.job, &s.attempt}
	for i, part := range parts {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return runStamp{}, false
		}
		*nums[i] = n
	}
	return s, true
}

// ownedBy reports whether a head stamped s is the work of stamp own's
// task run from a lease no later than own's: the same task and run, and
// an earlier job — the one a publish retry follows — or the same job at
// an earlier or the same attempt. A later lease's or job's head is not
// own: a stale attempt that outlived its lease never replaces what the
// newer one published.
func (s runStamp) ownedBy(own runStamp) bool {
	if s.task != own.task || s.run != own.run {
		return false
	}
	return s.job < own.job || (s.job == own.job && s.attempt <= own.attempt)
}

// runStampOf is a work job's Brigada-Run stamp; nil for any other kind.
func runStampOf(grant *api.JobGrant) *runStamp {
	if engine.Kind(grant.Kind) != engine.KindWork {
		return nil
	}
	return &runStamp{task: grant.TaskID, run: grant.SessionGen, job: grant.JobID, attempt: grant.Attempt}
}

// prepareWorkspace materializes the workspace for a leased job (§5.1):
// the repo's mirror is cloned or fetched, then the worktree is added on
// the grant's branch — a work job's from the base ref, or from the head
// an earlier lease or job of its own task run pushed (§5.4), a fix
// round's from the head of the task's branch as the remote holds it, so
// the round builds on the work before it. A repo without a URL is refused
// outright (product §5 rule 4: repos are addressed by URL): no clone,
// no worktree, no worker. A review job takes the other worktree (§7):
// the task's result branch, read-only.
func prepareWorkspace(ctx context.Context, cfg *Config, grant *api.JobGrant) (*workspace, error) {
	if isReviewJob(grant) {
		return prepareReviewWorkspace(ctx, cfg, grant)
	}
	if grant.RepoURL == "" {
		return nil, fmt.Errorf("task %d: no repo URL; a task must name a repo to work in", grant.TaskID)
	}
	if grant.BaseRef == "" {
		return nil, fmt.Errorf("task %d: no base ref to build the worktree on", grant.TaskID)
	}
	w := &workspace{
		mirror:  mirrorPath(cfg.StateDir, grant.RepoURL),
		dir:     worktreeDir(cfg.StateDir, grant),
		branch:  grantBranch(grant),
		repoURL: grant.RepoURL,
		gitEnv:  cfg.GitEnv,
		run:     runStampOf(grant),
	}
	// The mirror is shared by every job of the repo, and a concurrent
	// runner has several in flight: its clone, fetches and worktree
	// records are changed under the mirror's lock, held through the
	// worktree add and released before the job runs.
	//
	// A follow-up of a task waits first for the author's worktree to come
	// down: the branches it fetches or checks out (its own result
	// branch, the one it continues, a brigada/ base) cannot move while a
	// live worktree holds them. The wait gives up when the job's ctx ends.
	// The worktree's own directory is waited for the same way: the path
	// is the task's, not the job's (§5.1), so a run whose predecessor on
	// the path is still winding down — a lost lease re-taken, a follow-up
	// leased before the last worktree came down — waits for it.
	unlock, err := lockMirrorHolding(ctx, w.mirror, []string{w.branch, grant.Branch, grant.SeedBranch, brigadaRef(landTargetOf(grant.BaseRef))}, []string{w.dir})
	if err != nil {
		return nil, err
	}
	defer unlock()
	baseRef, err := w.materializeWithBase(ctx, cfg, grant)
	if err != nil {
		return nil, err
	}
	start := baseRef
	// leaseFromStart is whether the worktree starts at the remote head of
	// its own branch, which then is the lease; otherwise the worktree did
	// not start from the remote's branch, and the lease stays empty: only
	// a branch that does not exist yet is created, and one that exists is
	// refused rather than overwritten. A work job whose remote branch tip its
	// own task run pushed from an earlier lease (its Brigada-Run trailer)
	// starts there instead. An answer starting from a salvage branch still
	// leases against the task branch's head, not the salvage's.
	leaseFromStart := false
	answerSeed := false
	seedLeaseSHA := ""
	editState := prompt.WorkerEditsUnknown
	if isFixJob(grant) && grant.Branch != "" {
		// The round continues the task's branch (§3): the worktree
		// starts at the branch's head as the remote holds it, fetched by
		// name — the mirror's own fetch skips the runners' brigada/
		// namespace — so the round's work builds on the work before it
		// and its push is the lease push of §5.4. A remote that answers cleanly that it holds no such branch —
		// nothing was ever pushed — leaves the round on the base ref,
		// where the work itself starts. A remote that cannot be asked at
		// all fails the job instead: reading that as absence would
		// silently rebuild the round from the base and throw away the
		// work it was sent to continue.
		taskSHA, taskExists, err := w.remoteBranch(ctx, grant.Branch)
		if err != nil {
			return nil, err
		}
		taskFetched := false
		if grant.IsAnswer && grant.SeedBranch != "" {
			// An answer carries on the asking run's salvage. It may do so
			// only while that history contains the task branch's current
			// head: otherwise the branch moved after the question, and the
			// ordinary fix-round start keeps the newer work instead.
			if _, holds, err := w.remoteBranch(ctx, grant.SeedBranch); err != nil {
				return nil, err
			} else if !holds {
				editState = prompt.WorkerEditsMissing
			} else {
				if err := w.fetchBranch(ctx, grant.SeedBranch); err != nil {
					return nil, err
				}
				answerSeed = true
				seedLeaseSHA = taskSHA
				editState = prompt.WorkerEditsPresent
				if grant.AnswerMergeAborted {
					editState = prompt.WorkerEditsMergeAborted
				}
				if taskExists {
					if err := w.fetchBranch(ctx, grant.Branch); err != nil {
						return nil, err
					}
					taskFetched = true
					if out, err := w.git(ctx, "--git-dir", w.mirror, "merge-base", "--is-ancestor", taskSHA, grant.SeedBranch); err != nil {
						var exit *exec.ExitError
						if !errors.As(err, &exit) || exit.ExitCode() != 1 {
							return nil, fmt.Errorf("check the answer's salvage contains the task branch: %w", trimCmdError(out, err))
						}
						answerSeed = false
						editState = prompt.WorkerEditsMoved
					}
				}
				if answerSeed {
					start = grant.SeedBranch
					leaseFromStart = true
				}
			}
		}
		if !answerSeed && taskExists {
			if !taskFetched {
				if err := w.fetchBranch(ctx, grant.Branch); err != nil {
					return nil, err
				}
			}
			start = grant.Branch
			leaseFromStart = true
		}
	} else if own, err := w.remoteBranchIsOwn(ctx, grant.Branch); err != nil {
		return nil, err
	} else if own {
		// A work job re-leased after its earlier attempt pushed (issue
		// #307), or the publish retry of the same task run: the remote's
		// branch tip carries this task run's Brigada-Run trailer from an
		// earlier lease or job (runStamp.ownedBy), so the head is the
		// run's own. The worktree starts there, as a seeded attempt's
		// does, and leases on it; a tip anyone else moved, or a later
		// lease of the run pushed, is not own, and the job starts from
		// the base with the empty lease.
		start = grant.Branch
		leaseFromStart = true
		w.ownStart = true
	} else if grant.SeedBranch != "" {
		// A stop-running restart's fresh attempt (§5.6) carries on the
		// stopped run's work: the worktree starts at the head of the
		// branch it pushed, fetched by name like a fix round's, while the
		// base ref stays the task's base for the diff and the landing. A
		// remote that holds no such branch leaves the attempt on the
		// base; one that cannot be asked fails the job, as for a round.
		if _, holds, err := w.remoteBranch(ctx, grant.SeedBranch); err != nil {
			return nil, err
		} else if holds {
			if err := w.fetchBranch(ctx, grant.SeedBranch); err != nil {
				return nil, err
			}
			start = grant.SeedBranch
		}
	}
	w.leased = true
	// A worktree left behind by a crashed run of the same job would make
	// the add below fail on the path; the path is the task's and one
	// live job holds its key (§12.1), so what sits at this path now is
	// dead or winding down — and the winding-down was waited out above.
	w.discardLocked(ctx)
	if out, err := w.git(ctx, "--git-dir", w.mirror, "worktree", "add", "-B", w.branch, w.dir, start); err != nil {
		w.discardLocked(ctx)
		return nil, fmt.Errorf("add the worktree for %s from %s: %w", w.branch, start, trimCmdError(out, err))
	}
	// The branch is checked out here from now until the worktree comes
	// down; the hold is taken under the mirror's lock, with no gap. So
	// is the directory's: the path outlives this job (§5.1), and the
	// next job on it waits for this worktree to come down first.
	holdBranch(w.mirror, w.branch)
	w.holdsBranch = true
	holdWorktreeDir(w.dir)
	w.holdsDir = true
	// The commit the worktree starts from: what holdsWork compares the
	// worker's HEAD against — a branch with no work on it is not a
	// result (§5.6).
	out, err := w.git(ctx, "-C", w.dir, "rev-parse", "HEAD")
	if err != nil {
		w.discardLocked(ctx)
		return nil, fmt.Errorf("read the worktree's base commit: %w", trimCmdError(out, err))
	}
	w.base = strings.TrimSpace(string(out))
	w.baseRef = baseRef
	if out, err := w.git(ctx, "-C", w.dir, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}"); err == nil {
		w.baseCommit = strings.TrimSpace(string(out))
	}
	if leaseFromStart {
		w.leaseSHA = w.base // the head the worktree really started from
		if answerSeed {
			w.leaseSHA = seedLeaseSHA // the task branch's head, empty when never pushed
		}
	}
	// A conflict round (§7.1) merges the published ref its landing
	// conflicted on into the worktree before the worker starts, leaving
	// the conflicts in place for the worker to resolve and stage. A clean
	// merge is committed here and runs no worker at all.
	if isFixJob(grant) && grant.ConflictRef != "" {
		if err := w.mergeConflictRef(ctx, cfg, grant); err != nil {
			w.discardLocked(ctx)
			return nil, err
		}
		// An answer job runs its worker even on a clean merge, so it is
		// told what the merge actually left — in progress, or committed.
		if grant.IsAnswer {
			grant.Prompt = prompt.WithAnswerConflictMerge(grant.Prompt, grant.ConflictRef, w.conflictClean)
		}
	}
	named := baseRef
	if (grant.SeedBranch != "" && start == grant.SeedBranch) || w.ownStart {
		named = start // the seeded or own-head attempt is told the branch it carries on
	}
	// Absolute, as the worker is told it: the CLI is started in w.dir.
	dir, err := filepath.Abs(w.dir)
	if err != nil {
		w.discardLocked(ctx)
		return nil, fmt.Errorf("resolve the worktree path %s: %w", w.dir, err)
	}
	grant.Prompt = prompt.WithWorkerBase(grant.Prompt, named, w.base, dir, editState)
	return w, nil
}

// materializeWithBase materializes the mirror and returns the ref the
// job's worktree (or review diff) is based on: grant.BaseRef, which the
// engine sets to the project's land target when one is set (§6.1), fresh
// after the mirror's fetch. The land target may not exist on the remote
// yet — the runner creates it at land time (§7.1) — and then neither the
// by-name fetch of a brigada/ branch nor the worktree add could resolve
// it. Such a base falls back to the remote's default branch (the mirror's
// HEAD), the branch the land job creates the target from, and the
// fallback is logged. A remote that cannot be asked at all fails the job
// as an infrastructure error instead of reading as absence.
//
// A standalone review whose base is a land target off the default branch
// (strictReviewBase) never falls back: a remote that does not hold the
// target fails the job with missingLandTargetError, for a review against
// another base would read other commits as the branch's own.
//
// A base may also be a target's waiting ref (refs/brigada/land/<target>,
// §6.1): the task was restarted onto a dependency whose landing waits at
// the push gate or sits local. The mirror's general fetch takes only
// refs/heads, so the ref is fetched by name, forced, and is the base —
// never checked out, so it takes no brigada/ branch hold. Once the waiting
// landings were pushed the remote no longer holds the ref; the base is then
// the target branch the ref names, with the usual fallback to the default
// branch when that is missing too (a warning is logged at each step).
func (w *workspace) materializeWithBase(ctx context.Context, cfg *Config, grant *api.JobGrant) (string, error) {
	base := grant.BaseRef
	waitRef := ""
	if strings.HasPrefix(base, landWaitPrefix) {
		holds, err := w.remoteRefHeld(ctx, base)
		if err != nil {
			return "", &infraError{err}
		}
		if holds {
			waitRef = base
		} else {
			target := landTargetOf(base)
			if cfg != nil && cfg.Log != nil {
				cfg.Log.WarnContext(ctx, "waiting ref is gone from the remote (its landings were pushed?); building on the land target branch",
					"job_id", grant.JobID, "task_id", grant.TaskID, "base_ref", base, "target_branch", target)
			}
			base = target
		}
	}
	strict := strictReviewBase(grant)
	fetchBase := base
	if waitRef != "" {
		fetchBase = waitRef
	} else if strict || brigadaRef(base) != "" {
		// The remote is asked, never the mirror: it may hold a stale ref,
		// for its fetch neither updates nor prunes a brigada/ branch.
		if _, holds, err := w.remoteBranch(ctx, base); err != nil {
			return "", &infraError{err}
		} else if !holds {
			if strict {
				return "", &missingLandTargetError{repoURL: w.repoURL, branch: base}
			}
			fetchBase = "" // nothing to fetch by name; judged below
		}
	}
	if err := w.materializeMirror(ctx, cfg, grant.JobID, fetchBase); err != nil {
		return "", err
	}
	if waitRef != "" {
		return waitRef, nil
	}
	// A strict base is that branch alone: not a tag of the same name.
	if w.refExists(ctx, "refs/heads/"+base) || (!strict && brigadaRef(base) == "" && w.refExists(ctx, base)) {
		return base, nil
	}
	if strict { // removed from the remote since it was asked above
		return "", &missingLandTargetError{repoURL: w.repoURL, branch: base}
	}
	out, err := w.git(ctx, "--git-dir", w.mirror, "symbolic-ref", "--short", "HEAD")
	def := strings.TrimSpace(string(out))
	if err != nil || def == "" {
		return "", fmt.Errorf("base %s is not on %s and its default branch is unknown: %w",
			base, redactURL(w.repoURL), trimCmdError(out, err))
	}
	if cfg != nil && cfg.Log != nil {
		cfg.Log.WarnContext(ctx, "base ref is not on the remote yet (an unlanded land target?); building on the default branch",
			"job_id", grant.JobID, "task_id", grant.TaskID, "base_ref", base, "default_branch", def)
	}
	return def, nil
}

// strictReviewBase reports whether the job's diff base must be the very
// branch the grant names: a standalone review (§7) whose grant carries a
// land target off the project's default branch.
func strictReviewBase(grant *api.JobGrant) bool {
	return engine.Kind(grant.Kind) == engine.KindReview && grant.TaskID == 0 &&
		grant.DefaultBranch != "" && grant.BaseRef != grant.DefaultBranch
}

// missingLandTargetError is the report of a standalone review whose land
// target the remote answered cleanly that it does not hold.
type missingLandTargetError struct {
	repoURL string
	branch  string
}

// Error stays under 500 bytes, where the engine cuts an event's reason:
// a long branch name or repository URL is shortened in the middle, so
// the advice at the end survives.
func (e *missingLandTargetError) Error() string {
	return fmt.Sprintf("the project's land target \"%s\" is not on %s, and a review uses no other base: "+
		"create that branch there, or change or clear `land_target` (`brigada project set land_target=` clears it), "+
		"then run `brigada review` again",
		elideMiddle(e.branch, 100), elideMiddle(engine.RedactRepoURL(e.repoURL), 150))
}

// elideMiddle shortens s to at most max bytes, keeping both ends around
// an ellipsis and cutting no rune in two. max is at least the ellipsis.
func elideMiddle(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const gap = "..."
	head := (max - len(gap)) / 2
	tail := len(s) - (max - len(gap) - head)
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + gap + s[tail:]
}

// landWaitPrefix starts every target's waiting ref (see landWaitRef).
const landWaitPrefix = "refs/brigada/land/"

// landTargetOf is the land target branch a waiting ref names, and ref
// itself when it is not a waiting ref.
func landTargetOf(ref string) string {
	return strings.TrimPrefix(ref, landWaitPrefix)
}

// mergeConflictRef performs a conflict round's pre-worker merge (§7.1):
// it fetches the published ref the landing's squash conflicted on — a
// waiting ref, or the branch by name, so the head the remote holds is
// the one merged and never the mirror's older copy — and merges its
// head into the worktree's branch, no commit, honouring the
// worktree's committed .gitattributes as the squash does — a merge=union
// file takes both sides' additions instead of conflicting. Conflicts are
// left in place, unstaged, for the worker to resolve and stage; the
// runner stages nothing. A merge that leaves no unmerged path is
// committed here as the two-parent merge git records, and the job runs
// no worker (conflictClean): it goes straight to its check. The merged
// head is kept for the job's result.
func (w *workspace) mergeConflictRef(ctx context.Context, cfg *Config, grant *api.JobGrant) error {
	ref := grant.ConflictRef
	if strings.HasPrefix(ref, landWaitPrefix) {
		holds, err := w.remoteRefHeld(ctx, ref)
		if err != nil {
			return &infraError{err}
		}
		if holds {
			if out, err := w.git(ctx, "--git-dir", w.mirror, "fetch", "origin", "+"+ref+":"+ref); err != nil {
				return &infraError{fmt.Errorf("fetch the ref %s from %s: %w", ref, redactURL(w.repoURL), trimCmdError(out, err))}
			}
		} else {
			// The waiting landings were pushed: the target holds them now,
			// and it is what the landing will squash onto (§7.1), as a
			// waiting base falls back to the target.
			target := landTargetOf(ref)
			if cfg != nil && cfg.Log != nil {
				cfg.Log.WarnContext(ctx, "conflict ref is gone from the remote (its landings were pushed?); merging the land target branch",
					"job_id", grant.JobID, "task_id", grant.TaskID, "conflict_ref", ref, "target_branch", target)
			}
			if err := w.fetchBranch(ctx, target); err != nil {
				return err
			}
			ref = "refs/heads/" + target
		}
	} else {
		// The mirror keeps no brigada/ branch current (materializeMirror
		// excludes them), so the head the remote holds is fetched by name.
		if err := w.fetchBranch(ctx, ref); err != nil {
			return err
		}
		ref = "refs/heads/" + ref
	}
	out, err := w.git(ctx, "-C", w.dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return fmt.Errorf("read the conflict ref %s: %w", grant.ConflictRef, trimCmdError(out, err))
	}
	head := strings.TrimSpace(string(out))
	w.conflictHead = head
	// A branch that continues a landed task's branch merges from that
	// task's recorded tip (§7.1), the base its landing diffs from, so a
	// conflict shows the task's own lines alone and never the landed
	// task's changes, which the conflict ref holds as a squash.
	base, err := w.recordedMergeBase(ctx, "HEAD", head)
	if err != nil {
		return err
	}
	merge := func() ([]byte, error) {
		return w.git(ctx, "-C", w.dir, "merge", "--no-commit", "--no-ff", head)
	}
	if base != "" {
		merge = func() ([]byte, error) { return w.mergeFromBase(ctx, base, head, grant.ConflictRef) }
	}
	if out, err := merge(); err != nil {
		unmerged, uerr := w.unmergedPaths(ctx)
		if uerr != nil {
			return uerr
		}
		if len(unmerged) > 0 {
			w.conflictPaths = unmerged
			return nil // the conflicts are the worker's to resolve (§7.1)
		}
		return fmt.Errorf("merge %s (%s) into %s: %w", grant.ConflictRef, head, w.branch, trimCmdError(out, err))
	}
	// A clean merge is committed and published with no worker run (§7.1).
	// An already-up-to-date branch merges nothing and commits nothing; the
	// job still goes straight to its check.
	merging, err := w.merging(ctx)
	if err != nil {
		return err
	}
	if merging {
		msg := fmt.Sprintf("brigada runner: merge %s into %s", grant.ConflictRef, w.branch)
		if out, err := w.git(ctx, "-C", w.dir, "commit", "-m", msg); err != nil {
			return fmt.Errorf("commit the clean merge of %s: %w", grant.ConflictRef, trimCmdError(out, err))
		}
		if out, err := w.git(ctx, "-C", w.dir, "rev-parse", "HEAD"); err == nil {
			w.base = strings.TrimSpace(string(out)) // the merge is the job's start head
		}
	}
	w.conflictClean = true
	return nil
}

// recordedMergeBase is the merge base a conflict round merges theirs
// into ours from (§7.1): the recorded tip landing.LandedTip finds for
// ours on theirs' history, when it sits past the merge-base git would
// pick — the same base the landing's diff starts from. "" leaves git's
// own merge-base.
func (w *workspace) recordedMergeBase(ctx context.Context, ours, theirs string) (string, error) {
	tip, err := landing.LandedTip(ctx, w.dir, theirs, ours)
	if err != nil {
		return "", fmt.Errorf("read the landed tips on %s: %w", theirs, err)
	}
	if tip == "" {
		return "", nil
	}
	out, err := w.git(ctx, "-C", w.dir, "merge-base", ours, theirs)
	if err != nil {
		return tip, nil // no common history: the tip is the only base
	}
	mb := strings.TrimSpace(string(out))
	if mb == tip {
		return "", nil
	}
	if _, err := w.git(ctx, "-C", w.dir, "merge-base", "--is-ancestor", mb, tip); err != nil {
		return "", nil // git's own merge-base already sits past the tip
	}
	return tip, nil
}

// mergeFromBase merges head into the worktree's branch, no commit, with
// base as the merge base (§7.1), leaving the worktree, the index and the
// merge state as `git merge --no-commit --no-ff` leaves them: git's
// merge-recursive merges with the base given, honouring the committed
// .gitattributes, and MERGE_HEAD, MERGE_MODE and MERGE_MSG are written
// so the merge is in progress for the worker to resolve and the runner
// to commit as the two-parent merge. A merge that failed with no path
// left unmerged writes no merge state; its error is git's own.
func (w *workspace) mergeFromBase(ctx context.Context, base, head, ref string) ([]byte, error) {
	if out, err := w.git(ctx, "-C", w.dir, "update-ref", "ORIG_HEAD", "HEAD"); err != nil {
		return out, err
	}
	out, mergeErr := w.git(ctx, "-C", w.dir, "merge-recursive", base, "--", "HEAD", head)
	unmerged, err := w.unmergedPaths(ctx)
	if mergeErr != nil && (err != nil || len(unmerged) == 0) {
		return out, mergeErr
	}
	if err != nil {
		return nil, err
	}
	// The paths this merge left unmerged are recorded now, before the
	// worker stages any, for the commit's marker check (mergeConflictPaths).
	if err := w.recordMergeConflicts(ctx, head, unmerged); err != nil {
		return nil, err
	}
	state := map[string]string{
		"MERGE_HEAD": head + "\n",
		"MERGE_MODE": "no-ff",
		"MERGE_MSG":  fmt.Sprintf("Merge %s into %s\n", ref, w.branch),
	}
	for _, name := range []string{"MERGE_MSG", "MERGE_MODE", "MERGE_HEAD"} {
		p, err := w.git(ctx, "-C", w.dir, "rev-parse", "--path-format=absolute", "--git-path", name)
		if err != nil {
			return p, fmt.Errorf("locate %s: %w", name, trimCmdError(p, err))
		}
		if err := os.WriteFile(strings.TrimSpace(string(p)), []byte(state[name]), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", name, err)
		}
	}
	return out, mergeErr
}

// remoteRefHeld reports whether the remote holds exactly ref: false when
// it answers cleanly that it does not, an error when it could not be
// asked.
func (w *workspace) remoteRefHeld(ctx context.Context, ref string) (bool, error) {
	out, err := w.git(ctx, "ls-remote", w.repoURL, ref)
	if err != nil {
		return false, fmt.Errorf("ask %s for the ref %s: %w", redactURL(w.repoURL), ref, trimCmdError(out, err))
	}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[1] == ref {
			return true, nil
		}
	}
	return false, nil
}

// refExists reports whether ref resolves to a commit in the mirror.
func (w *workspace) refExists(ctx context.Context, ref string) bool {
	_, err := w.git(ctx, "--git-dir", w.mirror, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// prepareReviewWorkspace materializes the reviewer's checkout (§7): the
// worktree sits at the task's result branch exactly as the remote holds
// it, on a detached HEAD — no branch is created, moved or pushed, for
// the review only reads. The branch is fetched by name: the mirror's
// general fetch skips the runners' brigada/ namespace, and the runner
// that reviews the work may never have run it.
func prepareReviewWorkspace(ctx context.Context, cfg *Config, grant *api.JobGrant) (*workspace, error) {
	if isPlanReviewJob(grant) {
		return preparePlanReviewWorkspace(ctx, cfg, grant)
	}
	if grant.RepoURL == "" {
		return nil, fmt.Errorf("task %d: no repo URL; a review must name a repo to read", grant.TaskID)
	}
	if grant.ReviewBranch == "" {
		return nil, fmt.Errorf("task %d: no result branch to review; the work round left none", grant.TaskID)
	}
	w := &workspace{
		mirror:  mirrorPath(cfg.StateDir, grant.RepoURL),
		dir:     worktreeDir(cfg.StateDir, grant),
		branch:  grant.ReviewBranch,
		repoURL: grant.RepoURL,
		gitEnv:  cfg.GitEnv,
	}
	// See prepareWorkspace: the result branch is the author's, possibly
	// still checked out in a worktree that is on its way down. The
	// directory is waited for the same way — the review path is the
	// task's too (§5.1), shared with the re-review that resumes this
	// one's session.
	unlock, err := lockMirrorHolding(ctx, w.mirror, []string{grant.ReviewBranch, brigadaRef(landTargetOf(grant.BaseRef))}, []string{w.dir})
	if err != nil {
		return nil, err
	}
	defer unlock()
	baseRef, err := w.materializeWithBase(ctx, cfg, grant)
	if err != nil {
		return nil, err
	}
	if err := w.fetchBranch(ctx, grant.ReviewBranch); err != nil {
		return nil, err
	}
	w.discardLocked(ctx)
	if out, err := w.git(ctx, "--git-dir", w.mirror, "worktree", "add", "--detach", w.dir, w.branch); err != nil {
		w.discardLocked(ctx)
		return nil, fmt.Errorf("add the review worktree at %s: %w", w.branch, trimCmdError(out, err))
	}
	// The directory hold, taken under the mirror's lock like a work
	// worktree's branch hold: a detached review moves no branch, but
	// its path is shared with the reviews of the same attempt.
	holdWorktreeDir(w.dir)
	w.holdsDir = true
	// The commit under review, kept for the record like a work
	// worktree's base; the review path itself never pushes, so nothing
	// compares against it.
	out, err := w.git(ctx, "-C", w.dir, "rev-parse", "HEAD")
	if err != nil {
		w.discardLocked(ctx)
		return nil, fmt.Errorf("read the review worktree's commit: %w", trimCmdError(out, err))
	}
	w.base = strings.TrimSpace(string(out))
	if err := w.writeReviewDiffSince(ctx, baseRef, grant.ReviewSince); err != nil {
		w.discardLocked(ctx)
		return nil, err
	}
	return w, nil
}

// infraError marks a failure of the job's own plumbing: a fetch or
// clone of the repository's remote that could not be done — the
// network not up yet in the seconds after a wake (issue #46: `Could
// not resolve host`), a remote that will not answer. The job completes
// with it as an infrastructure error, engine.ErrorKindInfra, the class
// a failed setup completes under (§5.7): the engine retries the job,
// capped, and the task is never parked on it while retries remain.
type infraError struct{ err error }

func (e *infraError) Error() string { return e.err.Error() }

func (e *infraError) Unwrap() error { return e.err }

// materializeMirror clones or fetches the repo's cached mirror (§5.1)
// and pins its fallback identity, fetching baseRef by name when it
// lives in the runners' own brigada/ namespace, or is a target's waiting
// ref (refs/brigada/land/...), which no general fetch brings: that one is
// fetched forced into the same name on a fresh clone as well as an
// existing mirror, and the caller has checked the remote holds it. It
// ends by deleting the mirror's refs/remotes/ (dropRemoteRefs). The
// caller holds the mirror's lock.
func (w *workspace) materializeMirror(ctx context.Context, cfg *Config, jobID int64, baseRef string) error {
	if _, err := os.Stat(w.mirror); err == nil {
		// The fetch takes every branch but the runners' own result
		// branches: those sit in this mirror checked out by live
		// worktrees, and git refuses to move a ref under a checkout.
		// The mirror never needs them from the remote — the runner
		// pushes them, and the worktrees create them here — and the
		// negative refspec keeps them out of pruning too.
		if out, err := w.git(ctx, "--git-dir", w.mirror, "fetch", "--prune", "origin",
			"+refs/heads/*:refs/heads/*", "^refs/heads/brigada/*"); err != nil {
			return &infraError{fmt.Errorf("fetch the mirror of %s: %w", redactURL(w.repoURL), trimCmdError(out, err))}
		}
		// A follow-up job may build on an earlier attempt's result
		// branch (§5.3: feedback rounds resume the work). The fetch
		// above skips the brigada/ namespace wholesale, and a runner
		// that never ran the earlier attempt — or re-cloned its mirror —
		// would not have the ref. So the base branch is fetched by name
		// when it lives there: this runner holds at most one brigada/
		// ref checked out at a time, its own, and it is not this job's
		// base.
		if strings.HasPrefix(baseRef, "brigada/") {
			if err := w.fetchBranch(ctx, baseRef); err != nil {
				return err
			}
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(w.mirror), 0o755); err != nil {
			return fmt.Errorf("create the mirror directory: %w", err)
		}
		if out, err := w.git(ctx, "clone", "--mirror", w.repoURL, w.mirror); err != nil {
			// A clone cut short (the job's lease lost, the runner stopping)
			// must not leave a half mirror the next job would fetch into.
			_ = os.RemoveAll(w.mirror)
			return &infraError{fmt.Errorf("clone %s: %w", redactURL(w.repoURL), trimCmdError(out, err))}
		}
	}
	if strings.HasPrefix(baseRef, landWaitPrefix) {
		if out, err := w.git(ctx, "--git-dir", w.mirror, "fetch", "origin", "+"+baseRef+":"+baseRef); err != nil {
			return &infraError{fmt.Errorf("fetch the ref %s from %s: %w", baseRef, redactURL(w.repoURL), trimCmdError(out, err))}
		}
	}
	w.dropRemoteRefs(ctx, cfg, jobID)
	// A fallback identity and no signing, so a fresh worktree can commit
	// whatever the host's global git config says; a signed-in CLI sets
	// its own identity per commit. Mirror mode is unset because it
	// refuses every refspec push while the fetches above pass explicit
	// refspecs and never needed it.
	//
	// The push URL is disabled: the task, review and plan-review
	// worktrees are linked worktrees of this mirror and share its
	// config, so a worker's `git push origin HEAD` is refused in all of
	// them and the runner is the only push path (§5.7). The fetch side
	// is untouched. No runner push goes through the mirror's origin: it
	// pushes by explicit repository URL (ensurePushed, the salvage
	// push), the landing from its own clone and the plan file from its
	// own scratch repository, and the mirror itself only fetches.
	for _, kv := range append(append([][2]string(nil), fallbackIdentity[:]...), [][2]string{
		{"commit.gpgsign", "false"},
		{"remote.origin.mirror", "false"},
		{"remote.origin.pushurl", "disabled://worker-push-refused"},
	}...) {
		if out, err := w.git(ctx, "--git-dir", w.mirror, "config", kv[0], kv[1]); err != nil {
			return fmt.Errorf("set %s on the mirror: %w", kv[0], trimCmdError(out, err))
		}
	}
	return nil
}

// dropRemoteRefs deletes every ref under refs/remotes/ of the shared
// mirror. The runner keeps none of them current, so one that a worktree's
// fetch with an explicit refspec left there would answer origin/<branch>
// with an old commit in every worktree of the repository (§5.1). A
// symbolic ref is deleted itself, never what it points to, and before the
// direct refs. A failure is logged and never fails the job.
func (w *workspace) dropRemoteRefs(ctx context.Context, cfg *Config, jobID int64) {
	warn := func(msg, ref string, out []byte, err error) {
		if cfg != nil && cfg.Log != nil {
			cfg.Log.WarnContext(ctx, msg, "job_id", jobID, "ref", ref, "err", trimCmdError(out, err))
		}
	}
	var symbolic, direct []string
	// The listing can leave out a symbolic ref whose target is gone, so
	// origin/HEAD is asked for by name.
	const originHead = "refs/remotes/origin/HEAD"
	if _, err := w.git(ctx, "--git-dir", w.mirror, "symbolic-ref", "--quiet", originHead); err == nil {
		symbolic = append(symbolic, originHead)
	}
	out, err := w.git(ctx, "--git-dir", w.mirror, "for-each-ref", "--format=%(refname) %(symref)", "refs/remotes/")
	if err != nil {
		warn("list the mirror's remote-tracking refs", "refs/remotes/", out, err)
	} else {
		for _, line := range strings.Split(string(out), "\n") {
			// The output carries git's warnings too.
			f := strings.Fields(line)
			switch {
			case len(f) == 0 || !strings.HasPrefix(f[0], "refs/remotes/"):
			case len(f) == 1:
				direct = append(direct, f[0])
			case !slices.Contains(symbolic, f[0]):
				symbolic = append(symbolic, f[0])
			}
		}
	}
	for _, ref := range symbolic {
		if out, err := w.git(ctx, "--git-dir", w.mirror, "symbolic-ref", "--delete", ref); err != nil {
			warn("delete a remote-tracking ref of the mirror", ref, out, err)
		}
	}
	for _, ref := range direct {
		if out, err := w.git(ctx, "--git-dir", w.mirror, "update-ref", "--no-deref", "-d", ref); err != nil {
			warn("delete a remote-tracking ref of the mirror", ref, out, err)
		}
	}
}

// fallbackIdentity is the git identity the runner commits under where no
// other is configured: the mirror's, and the landing clone's when the
// host has none.
var fallbackIdentity = [2][2]string{
	{"user.name", "brigada runner"},
	{"user.email", "runner@brigada.invalid"},
}

// fetchBranch fetches one branch by name into the mirror (§5.1): a ref
// the general fetch skips — a base that lives in the runners' brigada/
// namespace, or a review's result branch — fetched for the job that
// names it, from a remote that holds it.
func (w *workspace) fetchBranch(ctx context.Context, branch string) error {
	if out, err := w.git(ctx, "--git-dir", w.mirror, "fetch", "origin",
		"+refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return &infraError{fmt.Errorf("fetch the branch %s from %s: %w", branch, redactURL(w.repoURL), trimCmdError(out, err))}
	}
	return nil
}

// remoteBranchIsOwn reports whether the remote holds branch with a tip
// whose Brigada-Run trailer names this work job's task run from a lease
// no later than its own (runStamp.ownedBy, §5.4),
// fetching it into the mirror by name to read it. A job that stamps no
// trailer, or no branch, recognises nothing; a remote that cannot be
// asked fails the job, as for a fix round.
func (w *workspace) remoteBranchIsOwn(ctx context.Context, branch string) (bool, error) {
	if w.run == nil || branch == "" {
		return false, nil
	}
	_, holds, err := w.remoteBranch(ctx, branch)
	if err != nil || !holds {
		return false, err
	}
	if err := w.fetchBranch(ctx, branch); err != nil {
		return false, err
	}
	return w.carriesRun(ctx, "--git-dir", w.mirror, "refs/heads/"+branch, runStamp.ownedBy), nil
}

// carriesRun reports whether the commit rev, read in the repository the
// git location arguments name, carries a Brigada-Run trailer that match
// accepts against this job's stamp. A commit that cannot be read
// carries none.
func (w *workspace) carriesRun(ctx context.Context, where, repo, rev string, match func(s, own runStamp) bool) bool {
	if w.run == nil {
		return false
	}
	out, err := w.git(ctx, where, repo, "log", "-1", "--format=%(trailers:key="+runTrailer+",valueonly)", rev, "--")
	if err != nil {
		return false
	}
	for _, v := range strings.Split(string(out), "\n") {
		if s, ok := parseRunStamp(v); ok && match(s, *w.run) {
			return true
		}
	}
	return false
}

// sameStamp is the match of a head stamped by this very lease.
func sameStamp(s, own runStamp) bool { return s == own }

// stampRun makes sure the worktree's head carries this work job's
// Brigada-Run trailer before its result is pushed (§5.4): the runner's
// commit of the leftovers carries it, and a head without it gets an
// empty commit that does. A job with no trailer stamps nothing.
func (w *workspace) stampRun(ctx context.Context) error {
	if w.run == nil || w.carriesRun(ctx, "-C", w.dir, "HEAD", sameStamp) {
		return nil
	}
	msg := "brigada runner: publish the run's result\n\n" + runTrailer + ": " + w.run.String()
	if out, err := w.git(ctx, "-C", w.dir, "commit", "--allow-empty", "-m", msg); err != nil {
		return fmt.Errorf("commit the run's trailer: %w", trimCmdError(out, err))
	}
	return nil
}

// holdsWork reports whether the worktree holds anything beyond the base
// it was built on: a commit the worker made, or edits it left behind. A
// run the runner stopped early pushes only when it does (§5.6) — the
// work is not lost, but an empty result branch is noise, not a result.
// A worktree started at its own task run's pushed head holds that work
// already, against the task's base.
func (w *workspace) holdsWork(ctx context.Context) bool {
	if w.ownStart {
		return true
	}
	if out, err := w.git(ctx, "-C", w.dir, "status", "--porcelain"); err == nil && strings.TrimSpace(string(out)) != "" {
		return true
	}
	head, err := w.worktreeHead(ctx)
	return err == nil && head != w.base
}

// remove takes the worktree down (§5.1: removed after complete), with
// the mirror left cached for the next task of the repo.
func (w *workspace) remove(ctx context.Context) {
	if w == nil {
		return
	}
	w.discardWorktree(ctx)
}

// discardWorktree removes the worktree and prunes the mirror's records.
// A worktree that is already gone is success here.
func (w *workspace) discardWorktree(ctx context.Context) {
	// The teardown must happen whatever ended the job, so it waits for
	// the lock on a context that cannot be cancelled.
	unlock, err := lockMirror(context.WithoutCancel(ctx), w.mirror)
	if err != nil {
		return
	}
	defer unlock()
	w.discardLocked(ctx)
}

// discardLocked is discardWorktree for a caller that already holds the
// mirror's lock. It runs on a context of its own: the set-up that fails
// because its job was aborted must still take back what it made.
func (w *workspace) discardLocked(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _ = w.git(ctx, "--git-dir", w.mirror, "worktree", "remove", "--force", w.dir)
	_, _ = w.git(ctx, "--git-dir", w.mirror, "worktree", "prune")
	_ = os.RemoveAll(w.dir)
	if w.holdsBranch {
		w.holdsBranch = false
		releaseBranch(w.mirror, w.branch)
	}
	if w.holdsDir {
		w.holdsDir = false
		releaseWorktreeDir(w.dir)
	}
}

// worktreeDir names the job's worktree path (§5.1). A task job's path
// is the task's, its role's and its session generation's: a harness
// session belongs to the directory it started in — some CLIs work only
// there when resumed, while Claude Code tolerates the move, which is why
// it alone continues another task's session (§6.1) — so the jobs of a
// task that share a session run at one directory: a work job and the fix rounds
// that resume it, a review and the re-review that resumes it. The
// generation is the attempt the engine counts in the task's restarts,
// so a restart's fresh session never reuses the directory of the one it
// does not resume. At most one live job holds the task's key (§12.1), so
// two runs never share the path at once on one runner: a re-leased job
// whose lost predecessor is still winding down is waited out by the
// branch and directory holds, and what a crashed run left at the path
// is discarded before the worktree is added (see prepareWorkspace). A
// job without a task — a standalone review, which never resumes (§7: a
// review writes no session back) — keeps the per-job path of job id
// and attempt: nothing it runs shares the directory.
func worktreeDir(stateDir string, grant *api.JobGrant) string {
	if grant.TaskID != 0 {
		role := "author"
		if isReviewJob(grant) {
			role = "review"
		}
		return filepath.Join(stateDir, "worktrees", fmt.Sprintf("task-%d-%s-s%d", grant.TaskID, role, grant.SessionGen))
	}
	return filepath.Join(stateDir, "worktrees", fmt.Sprintf("job-%d-a%d", grant.JobID, grant.Attempt))
}

// brigadaRef is ref when it lives in the runners' own brigada/ namespace
// — the one the mirror's general fetch skips, so a job fetches it by
// name — and "" otherwise.
func brigadaRef(ref string) string {
	if strings.HasPrefix(ref, "brigada/") {
		return ref
	}
	return ""
}

// leaseRefusedError is a publish the remote refused because the branch
// no longer holds the commit the job started from (§5.4): someone else
// moved it, and the runner's rewrite would have discarded their work.
type leaseRefusedError struct{ err error }

func (e *leaseRefusedError) Error() string {
	return "the branch moved on the remote since the job started: " + e.err.Error()
}

func (e *leaseRefusedError) Unwrap() error { return e.err }

// isLeaseRefused reports whether err is a refused lease push, as against
// any other failure to publish.
func isLeaseRefused(err error) bool {
	var l *leaseRefusedError
	return errors.As(err, &l)
}

// leaseRejected reads git's push output for the lease's refusal: a
// rejected ref whose stale info is the lease's own words. A hook's or a
// protected branch's "[remote rejected]" is another failure.
func leaseRejected(out []byte) bool {
	s := string(out)
	return strings.Contains(s, "(stale info)") ||
		(strings.Contains(s, "[rejected]") && !strings.Contains(s, "[remote rejected]"))
}

// ensurePushed verifies the branch on the remote holds exactly the
// worktree's commit, and makes it so when it does not (§5.4). The
// template tells the worker to leave the commit and the push to the
// runner (§5.3), but a worker may push anyway — a run that ignored it,
// or a prompt from an older template — so ensurePushed verifies rather
// than trusts: a branch that merely exists is not enough, since an
// early push followed by more work, or edits the worker never
// committed, would leave the remote holding something other than what
// the runner is about to vouch for. So: leftovers the
// worker left uncommitted are committed, then the remote's SHA is
// compared with the worktree's HEAD, and a mismatch is pushed. A
// ls-remote that still disagrees after the push was no push.
//
// The push is a lease push: it replaces the remote branch only while
// the branch still holds the commit the job started from (or still does
// not exist, when it did not), so a worker that rewrote its own pushed
// branch — an amend, a rebuild on a new base — publishes, and a branch
// someone else moved meanwhile is refused with a *leaseRefusedError. A
// work job's head is stamped with its Brigada-Run trailer first
// (stampRun), and a remote head whose trailer names the same task run
// from an earlier lease or job — the run's own push — is leased on
// rather than refused (issue #307); a later lease's head is refused.
func (w *workspace) ensurePushed(ctx context.Context) error {
	if _, err := w.commitLeftovers(ctx, false); err != nil {
		return err
	}
	if err := w.stampRun(ctx); err != nil {
		return err
	}
	head, err := w.worktreeHead(ctx)
	if err != nil {
		return err
	}
	remote, remoteOK := w.remoteBranchSHA(ctx)
	if remoteOK && remote == head {
		w.leaseSHA = head
		return nil // the worker pushed exactly what sits in the worktree
	}
	lease := w.leaseSHA
	if remoteOK && remote != lease {
		// A remote head the worktree's own history holds — the worker's
		// early push, followed by more work — is a plain fast-forward:
		// nothing of anyone's is lost, so it is the lease. A head the
		// worktree lacks is another writer's, and the job's start stays
		// the lease.
		if _, err := w.git(ctx, "-C", w.dir, "merge-base", "--is-ancestor", remote, head); err == nil {
			lease = remote
		} else if w.remoteHeadIsOwn(ctx, remote) {
			// A head this job's own task run pushed — its Brigada-Run
			// trailer names the same task and run, and an earlier lease
			// of the job or the job a publish retry follows (issue
			// #307) — is the run's own work, and the lease.
			lease = remote
		}
	}
	args := []string{"-C", w.dir, "push"}
	if w.leased {
		args = append(args, "--force-with-lease=refs/heads/"+w.branch+":"+lease)
	}
	args = append(args, w.repoURL, "HEAD:refs/heads/"+w.branch)
	if out, err := w.git(ctx, args...); err != nil {
		err = fmt.Errorf("push %s to %s: %w", w.branch, redactURL(w.repoURL), trimCmdError(out, err))
		if w.leased && leaseRejected(out) {
			return &leaseRefusedError{err}
		}
		return err
	}
	remote, ok := w.remoteBranchSHA(ctx)
	if !ok || remote != head {
		return fmt.Errorf("branch %s on %s does not hold the worktree's commit after pushing it",
			w.branch, redactURL(w.repoURL))
	}
	w.leaseSHA = head // a later push of this workspace leases on what this one published
	return nil
}

// remoteHeadIsOwn reports whether the remote's head sha of the task
// branch carries a Brigada-Run trailer of this job's task run from a
// lease no later than its own (runStamp.ownedBy), fetching the branch
// into the worktree's object store, without moving any ref, to read it.
// A branch that moved again between the two asks is not recognised.
func (w *workspace) remoteHeadIsOwn(ctx context.Context, sha string) bool {
	if w.run == nil {
		return false
	}
	if _, err := w.git(ctx, "-C", w.dir, "fetch", "--no-tags", "--no-write-fetch-head", w.repoURL, "refs/heads/"+w.branch); err != nil {
		return false
	}
	return w.carriesRun(ctx, "-C", w.dir, sha, runStamp.ownedBy)
}

// branchGuardError is a worktree the branch guard refused (§5.2): the
// worker left the task branch, left the job's base, or — on a task whose
// lease carries tool grants — committed on its own. The runner commits
// and publishes nothing for it.
type branchGuardError struct{ what string }

func (e *branchGuardError) Error() string { return "branch guard: " + e.what }

// guardBranch checks the worktree before the runner commits a work or
// fix job's result (§5.2): HEAD is still the task branch — not detached,
// not another branch — and descends from the job's base's history: it
// shares a commit with the base as the job started. Sharing, not
// descending from the base's head: a dependent whose base is its
// dependency's branch may be rebuilt on the land target that dependency
// landed on as a squash (§7.1), and a fix round's base may have moved on
// since its branch left it. With noWorkerCommits, for a task whose
// lease carries tool grants, HEAD also descends from the job's start
// head, and the worker made no commit of its own since it: committing
// is the runner's, and its commit of the leftovers comes after this
// check. Without it the worker may commit,
// amend or rebase its own branch (§5.4). A violation is a
// *branchGuardError naming what was wrong; a git that cannot be asked is
// an error of its own.
func (w *workspace) guardBranch(ctx context.Context, noWorkerCommits bool) error {
	head, err := w.worktreeHead(ctx)
	if err != nil {
		return err
	}
	out, err := w.git(ctx, "-C", w.dir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return &branchGuardError{fmt.Sprintf("the worktree's HEAD is detached at %s, not on the task branch %s", head, w.branch)}
		}
		return fmt.Errorf("read the worktree's branch: %w", trimCmdError(out, err))
	}
	if ref := strings.TrimSpace(string(out)); ref != "refs/heads/"+w.branch {
		return &branchGuardError{fmt.Sprintf("the worktree is on branch %s, not the task branch %s",
			strings.TrimPrefix(ref, "refs/heads/"), w.branch)}
	}
	if w.baseCommit != "" {
		// merge-base exits 1, printing nothing, for two histories that
		// share no commit.
		if out, err := w.git(ctx, "-C", w.dir, "merge-base", w.baseCommit, head); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return &branchGuardError{fmt.Sprintf("HEAD %s no longer descends from the job's base %s (%s): the two share no history",
					head, w.baseRef, w.baseCommit)}
			}
			return fmt.Errorf("check HEAD descends from the job's base: %w", trimCmdError(out, err))
		}
	}
	if !noWorkerCommits {
		return nil
	}
	// A granted task's history only grows: the job's start head stays
	// under HEAD. The shared-history check above passes for almost any
	// two commits of a repository — a branch reset to an older commit
	// included — so this one holds a granted task to its start.
	if out, err := w.git(ctx, "-C", w.dir, "merge-base", "--is-ancestor", w.base, head); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return &branchGuardError{fmt.Sprintf("HEAD %s does not descend from the job's start head %s, which a task with tool grants keeps under its branch",
				head, w.base)}
		}
		return fmt.Errorf("check HEAD descends from the job's start head: %w", trimCmdError(out, err))
	}
	out, err = w.git(ctx, "-C", w.dir, "rev-list", "--reverse", w.base+"..HEAD")
	if err != nil {
		return fmt.Errorf("read the worker's commits: %w", trimCmdError(out, err))
	}
	if shas := strings.Fields(string(out)); len(shas) > 0 {
		return &branchGuardError{fmt.Sprintf("the worker made commits of its own, which a task with tool grants leaves to the runner: %s",
			listPaths(shas, maxListedPaths))}
	}
	return nil
}

// salvage saves a failed or questioning worker's work on a separate
// branch, leaving the task's remote branch alone. A clean checkout still at
// its start saves nothing; nor does one whose work the task's remote already
// holds. aborted says an unfinished merge was aborted before the other edits
// were committed.
func (w *workspace) salvage(ctx context.Context, branch string) (saved, aborted bool, err error) {
	aborted, err = w.commitLeftovers(ctx, true)
	if err != nil {
		return false, aborted, err
	}
	head, err := w.worktreeHead(ctx)
	if err != nil {
		return false, aborted, err
	}
	if head == w.base {
		return false, aborted, nil
	}
	remote, exists, err := w.remoteBranch(ctx, w.branch)
	if err != nil {
		return false, aborted, err
	}
	if exists {
		if head == remote {
			return false, aborted, nil
		}
		// The remote may have advanced since this checkout was built.
		// Fetch its commit without moving any branch in the shared mirror.
		if out, err := w.git(ctx, "-C", w.dir, "fetch", "--no-tags", "--no-write-fetch-head", w.repoURL, remote); err != nil {
			return false, aborted, fmt.Errorf("fetch the task branch for salvage: %w", trimCmdError(out, err))
		}
		out, err := w.git(ctx, "-C", w.dir, "rev-list", "--max-count=1", "HEAD", "--not", remote)
		if err != nil {
			return false, aborted, fmt.Errorf("read the worker's unpushed commits: %w", trimCmdError(out, err))
		}
		if strings.TrimSpace(string(out)) == "" {
			return false, aborted, nil
		}
	}
	if out, err := w.git(ctx, "-C", w.dir, "push", w.repoURL, "HEAD:refs/heads/"+branch); err != nil {
		return false, aborted, fmt.Errorf("push %s to %s: %w", branch, redactURL(w.repoURL), trimCmdError(out, err))
	}
	if remote, exists, err := w.remoteBranch(ctx, branch); err != nil {
		return false, aborted, err
	} else if !exists || remote != head {
		return false, aborted, fmt.Errorf("salvage branch %s does not hold the worktree's commit after pushing it", branch)
	}
	return true, aborted, nil
}

// commitLeftovers commits whatever the worker left uncommitted, so a
// done run cannot ship a branch that is missing its own edits. A clean
// tree is left alone. A merge the worker left in progress is finished by
// the commit when it is finished — no unmerged index entries, and none of
// the merge's conflicted paths still carrying a conflict marker — and git
// records the two-parent merge. An unfinished merge is handled by the
// caller's mode: on the done path (salvage false) it fails the job,
// naming the files, and nothing is committed; on the salvage path it is
// aborted first, so the original failure is not masked, and the commit
// records the abort.
func (w *workspace) commitLeftovers(ctx context.Context, salvage bool) (aborted bool, err error) {
	// Git's own unmerged index entries are checked whether or not a merge
	// is in progress: a cherry-pick, stash pop, checkout -m or restore
	// --merge conflict leaves them with no MERGE_HEAD, and git add -A
	// would clear them and commit the markers.
	merging, err := w.merging(ctx)
	if err != nil {
		return false, err
	}
	unfinished, err := w.unfinishedMerge(ctx, merging)
	if err != nil {
		return false, err
	}
	if unfinished != "" {
		if !salvage {
			return false, fmt.Errorf("the worker left an unfinished merge (%s); resolve or abort it before the runner commits", unfinished)
		}
		abort := []string{"-C", w.dir, "merge", "--abort"}
		if !merging {
			abort = []string{"-C", w.dir, "reset", "--merge"}
		}
		if out, err := w.git(ctx, abort...); err != nil {
			return false, fmt.Errorf("abort the unfinished merge: %w", trimCmdError(out, err))
		}
		aborted = true
	}
	out, err := w.git(ctx, "-C", w.dir, "status", "--porcelain")
	if err != nil {
		return aborted, fmt.Errorf("read the worktree's status: %w", trimCmdError(out, err))
	}
	if strings.TrimSpace(string(out)) == "" {
		return aborted, nil
	}
	if out, err := w.git(ctx, "-C", w.dir, "status", "--porcelain=v1", "-z", "--untracked-files=all"); err != nil {
		return aborted, fmt.Errorf("read the worktree's status: %w", trimCmdError(out, err))
	} else if bad := suspectLeftovers(string(out)); len(bad) > 0 {
		return aborted, fmt.Errorf("the worker left files that look like credentials or hidden configuration, "+
			"which the runner will not commit and push: %s; remove them or add them to .gitignore",
			listPaths(bad, maxListedPaths))
	}
	if out, err := w.git(ctx, "-C", w.dir, "add", "-A"); err != nil {
		return aborted, fmt.Errorf("stage the worker's uncommitted changes: %w", trimCmdError(out, err))
	}
	msg := "brigada runner: the worker's uncommitted changes"
	if aborted {
		msg = "brigada runner: the worker's uncommitted changes (an unfinished merge was aborted)"
	}
	if !salvage && w.run != nil {
		msg += "\n\n" + runTrailer + ": " + w.run.String() // the result's push carries it (§5.4)
	}
	if out, err := w.git(ctx, "-C", w.dir, "commit", "-m", msg); err != nil {
		return aborted, fmt.Errorf("commit the worker's uncommitted changes: %w", trimCmdError(out, err))
	}
	return aborted, nil
}

// merging reports whether a merge is in progress in the worktree: git
// sets MERGE_HEAD when `git merge` began and has not yet been committed
// or aborted.
func (w *workspace) merging(ctx context.Context) (bool, error) {
	out, err := w.git(ctx, "-C", w.dir, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, nil // no MERGE_HEAD: no merge in progress
		}
		return false, fmt.Errorf("look for a merge in progress: %w", trimCmdError(out, err))
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// unfinishedMerge describes why the merge in progress is unfinished, or
// returns "" when it is finished. The gate is git's own signal: any
// unmerged index entry (unmergedPaths) leaves the merge
// unfinished, whatever its content — a modify/delete, binary or add/add
// conflict carries no marker at all. A path the worker staged clears its
// entry, so a git add of an unresolved file would hide it: for that case
// only the merge's own conflicted paths (mergeConflictPaths) are read for
// a conflict marker, never the whole tree, where a legitimate file may
// hold one.
func (w *workspace) unfinishedMerge(ctx context.Context, merging bool) (string, error) {
	unmerged, err := w.unmergedPaths(ctx)
	if err != nil {
		return "", err
	}
	if len(unmerged) > 0 {
		return "unmerged: " + listPaths(unmerged, maxListedPaths), nil
	}
	if !merging {
		return "", nil
	}
	conflicted, err := w.mergeConflictPaths(ctx)
	if err != nil {
		return "", err
	}
	if marked := pathsWithMarkers(w.dir, conflicted); len(marked) > 0 {
		return "conflict markers staged in: " + listPaths(marked, maxListedPaths), nil
	}
	return "", nil
}

// unmergedPaths names the paths git holds unmerged in the index. A git
// that cannot be asked is an error, never an empty list that would read
// as nothing unmerged. Only stdout is read: stderr's warnings are not
// paths.
func (w *workspace) unmergedPaths(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", w.dir, "diff", "--name-only", "-z", "--diff-filter=U")
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), w.gitEnv...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read the unmerged paths: %w", trimCmdError([]byte(stderr.String()), err))
	}
	var files []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			files = append(files, p)
		}
	}
	return files, nil
}

// mergeConflictsFile is the file under the worktree's git dir, never in
// the tree or a commit, where mergeFromBase records the paths its merge
// left unmerged: the merged head, then each path, NUL-terminated.
const mergeConflictsFile = "BRIGADA_MERGE_CONFLICTS"

// recordMergeConflicts records the paths the merge of head left unmerged
// (none for a clean merge) in mergeConflictsFile.
func (w *workspace) recordMergeConflicts(ctx context.Context, head string, paths []string) error {
	p, err := w.git(ctx, "-C", w.dir, "rev-parse", "--path-format=absolute", "--git-path", mergeConflictsFile)
	if err != nil {
		return fmt.Errorf("locate %s: %w", mergeConflictsFile, trimCmdError(p, err))
	}
	var b strings.Builder
	for _, s := range append([]string{head}, paths...) {
		b.WriteString(s)
		b.WriteByte(0)
	}
	if err := os.WriteFile(strings.TrimSpace(string(p)), []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("record the merge's conflicted paths: %w", err)
	}
	return nil
}

// recordedMergeConflicts reads the paths recordMergeConflicts recorded
// for the merge of head; ok is false when no record names head.
func (w *workspace) recordedMergeConflicts(ctx context.Context, head string) (paths []string, ok bool, err error) {
	p, err := w.git(ctx, "-C", w.dir, "rev-parse", "--path-format=absolute", "--git-path", mergeConflictsFile)
	if err != nil {
		return nil, false, fmt.Errorf("locate %s: %w", mergeConflictsFile, trimCmdError(p, err))
	}
	data, err := os.ReadFile(strings.TrimSpace(string(p)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("read the merge's recorded conflicted paths: %w", err)
	}
	fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	if fields[0] != head {
		return nil, false, nil
	}
	for _, f := range fields[1:] {
		if f != "" {
			paths = append(paths, f)
		}
	}
	return paths, true, nil
}

// mergeConflictPaths names the paths the merge in progress conflicted on
// — the paths git held unmerged before the worker staged them. A merge
// the round ran from a landed task's recorded tip (§7.1) recorded them
// itself (recordMergeConflicts), and that record is read. Any other
// merge is replayed, HEAD and MERGE_HEAD from git's own merge base, in
// memory with `git merge-tree --write-tree --name-only`, which touches
// neither the index nor the tree. It exits 1 when the merge conflicts,
// listing the paths after the result tree's line.
func (w *workspace) mergeConflictPaths(ctx context.Context) ([]string, error) {
	out, err := w.git(ctx, "-C", w.dir, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	if err != nil {
		return nil, fmt.Errorf("read the merge's head: %w", trimCmdError(out, err))
	}
	if paths, ok, err := w.recordedMergeConflicts(ctx, strings.TrimSpace(string(out))); err != nil || ok {
		return paths, err
	}
	args := []string{"-C", w.dir, "merge-tree", "--write-tree", "--name-only", "--no-messages"}
	out, err = w.git(ctx, append(args, "HEAD", "MERGE_HEAD")...)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return nil, fmt.Errorf("read the merge's conflicted paths: %w", trimCmdError(out, err))
		}
	} else {
		return nil, nil // the merge is clean: nothing conflicted
	}
	lines := strings.Split(string(out), "\n")
	var files []string
	for _, l := range lines[1:] { // the first line is the result tree
		if l = strings.TrimSpace(l); l != "" {
			files = append(files, l)
		}
	}
	return files, nil
}

// pathsWithMarkers returns the subset of files whose content still
// carries a git conflict marker. A file that is gone (a resolved
// modify/delete) carries none.
func pathsWithMarkers(dir string, files []string) []string {
	var out []string
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		if hasConflictMarkers(data) {
			out = append(out, f)
		}
	}
	return out
}

// hasConflictMarkers reports whether a file's content carries a git
// conflict marker — a line that begins with <<<<<<<.
func hasConflictMarkers(data []byte) bool {
	for _, line := range bytes.Split(data, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("<<<<<<<")) {
			return true
		}
	}
	return false
}

// worktreeHead is the commit the worktree's branch points at.
func (w *workspace) worktreeHead(ctx context.Context) (string, error) {
	out, err := w.git(ctx, "-C", w.dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read the worktree's HEAD: %w", trimCmdError(out, err))
	}
	return strings.TrimSpace(string(out)), nil
}

// changedPaths is the task's own diff's paths, base...HEAD (§6.3,
// §7.1): what the land gate's protected-path rule matches, recorded
// with the work job's result so the rule reads the real paths the work
// touched, not the spec's words.
func (w *workspace) changedPaths(ctx context.Context, base string) ([]string, error) {
	if base == "" {
		return nil, fmt.Errorf("no base ref to diff the task's paths from")
	}
	out, err := w.git(ctx, "-C", w.dir, "diff", "--name-only", base+"...HEAD")
	if err != nil {
		return nil, trimCmdError(out, err)
	}
	var paths []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			paths = append(paths, l)
		}
	}
	return paths, nil
}

// diffstat is the size of the worktree's HEAD against base, base...HEAD
// (§5.6): the files git's numstat lists and the lines they add and
// remove, a binary file counted as changed with no lines.
func (w *workspace) diffstat(ctx context.Context, base string) (Diffstat, error) {
	if base == "" {
		return Diffstat{}, fmt.Errorf("no base ref to measure the branch against")
	}
	out, err := w.git(ctx, "-C", w.dir, "diff", "--numstat", base+"...HEAD")
	if err != nil {
		return Diffstat{}, trimCmdError(out, err)
	}
	var ds Diffstat
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.SplitN(l, "\t", 3)
		if len(f) < 3 {
			continue
		}
		ds.Files++
		if n, err := strconv.Atoi(f[0]); err == nil {
			ds.Added += n
		}
		if n, err := strconv.Atoi(f[1]); err == nil {
			ds.Removed += n
		}
	}
	return ds, nil
}

// remoteBranch is the commit the remote holds for one branch: false
// when the remote answers cleanly that it has no such ref, and an
// error when the question itself failed — the remote could not be
// asked, a network or credentials fault. The two are not the same
// absence, and the fix round's workspace builds on the difference
// (§3): the callers that cannot use it take remoteBranchSHA below.
func (w *workspace) remoteBranch(ctx context.Context, branch string) (string, bool, error) {
	out, err := w.git(ctx, "ls-remote", w.repoURL, "refs/heads/"+branch)
	if err != nil {
		return "", false, fmt.Errorf("ask %s for the branch %s: %w",
			redactURL(w.repoURL), branch, trimCmdError(out, err))
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 || fields[1] != "refs/heads/"+branch {
		return "", false, nil
	}
	return fields[0], true, nil
}

// remoteBranchSHA is the commit the remote holds for the worktree's
// branch; false when the remote does not have it (§5.4). A failure to
// ask reads the same as an absent branch here: the push path that
// uses this pushes first and asks again, so the difference buys it
// nothing.
func (w *workspace) remoteBranchSHA(ctx context.Context) (string, bool) {
	sha, ok, err := w.remoteBranch(ctx, w.branch)
	if err != nil {
		return "", false
	}
	return sha, ok
}

// git runs one git command with the runner's own environment, where its
// credentials live (config or environment — never the worker's argv or
// prompt). Both streams come back: git names its failures on stderr.
func (w *workspace) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	// A remote that wants credentials the runner lacks fails at once
	// instead of waiting on a prompt nobody will answer.
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), w.gitEnv...)
	var combined strings.Builder
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	if err := cmd.Run(); err != nil {
		return []byte(combined.String()), err
	}
	return []byte(combined.String()), nil
}

// mirrorPath names the repo's mirror under state: a hash of the URL,
// because the URL itself is not a filename.
func mirrorPath(stateDir, repoURL string) string {
	sum := sha256.Sum256([]byte(repoURL))
	return filepath.Join(stateDir, "mirrors", hex.EncodeToString(sum[:])[:32]+".git")
}

// trimCmdError folds a command's captured output into its error: git
// writes what went wrong to stdout/stderr, and the error that reaches
// the job record should name it, bounded and with any userinfo the URL
// carried redacted — a URL like https://user:pass@host/repo.git rides
// the runner's git configuration and must not land in job records.
func trimCmdError(out []byte, err error) error {
	detail := redactURL(strings.TrimSpace(string(out)))
	if len(detail) > 400 {
		detail = detail[:400] + "…"
	}
	if detail == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, detail)
}

// redactURL replaces any userinfo in the URLs a text quotes with ***:
// git mostly redacts credentials itself, but the runner quotes URLs and
// git output in its errors, and one leak through a job record is one too
// many. A lone token (https://<token>@host) goes with a user:password
// pair, through the same redaction the engine uses for repo URLs.
func redactURL(s string) string {
	return projecturl.RedactText(s)
}
