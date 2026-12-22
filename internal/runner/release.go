package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// A release job's execution (§7.1 "The release job"): no worker, no
// worktree and no check. The merge phase merges the commit asked for into
// the default branch in a clone of its own and pushes the result, the
// candidate M, to brigada/release/<id>, never to the default branch. It is
// safe to run twice: a repeat replaces this release's own candidate branch
// and no other.

// The refs the phase fetches the two branches to: names of the job's own,
// so no branch of the clone stands in their way, and none of them can be
// taken for a commit id.
const (
	releaseDefaultRef = "refs/brigada/release/default"
	releaseTargetRef  = "refs/brigada/release/target"
)

// isReleaseJob reports whether the grant is one phase of a release (§7.1).
func isReleaseJob(grant *api.JobGrant) bool {
	return engine.Kind(grant.Kind) == engine.KindRelease
}

// runReleaseJob runs a release job under the heartbeat cover a sync has.
func (r *jobRun) runReleaseJob(ctx context.Context) {
	runCtx, abort := context.WithCancel(ctx)
	beatsDone := make(chan struct{})
	go r.heartbeats(runCtx, abort, beatsDone)
	defer func() {
		abort()
		<-beatsDone
	}()
	rel := r.grant.Release
	switch {
	case rel == nil:
		r.finishWithError(runCtx, "the release job names no release")
	case rel.Phase != engine.ReleasePhaseMerge && rel.Phase != engine.ReleasePhasePush && rel.Phase != engine.ReleasePhaseAfter:
		r.finishWithError(runCtx, fmt.Sprintf("this runner does not know the release phase %q", rel.Phase))
	case rel.ID <= 0 || rel.SHA == "" || r.grant.RepoURL == "" || r.grant.LandTarget == "" || r.grant.DefaultBranch == "":
		r.finishWithError(runCtx, fmt.Sprintf("the release job is incomplete: release %d, commit %q, target %q, default %q",
			rel.ID, rel.SHA, r.grant.LandTarget, r.grant.DefaultBranch))
	case rel.Phase == engine.ReleasePhasePush:
		rec, started, clear, err := r.releasePush(runCtx)
		r.finishReleasePush(runCtx, rec, started, clear, err)
	case rel.Phase == engine.ReleasePhaseAfter:
		r.runReleaseAfter(runCtx)
	default:
		rec, err := r.releaseMerge(runCtx)
		if err != nil {
			r.finishWithInfraError(runCtx, err.Error())
			return
		}
		r.finishLand(runCtx, rec)
	}
}

// releaseCloneDir names the project's release clone under the runner's
// state directory: it lives as long as the job (holdLandClone).
func releaseCloneDir(stateDir string, grant *api.JobGrant) string {
	return filepath.Join(stateDir, "lands", fmt.Sprintf("release-%d", grant.ProjectID))
}

// releaseMerge is the merge phase: the record it answers with, or the
// error the engine retries.
func (r *jobRun) releaseMerge(ctx context.Context) (*engine.ReleaseMergeRecord, error) {
	grant, rel := r.grant, r.grant.Release
	dir := releaseCloneDir(r.cfg.StateDir, grant)
	defer r.holdLandClone(ctx, dir)()
	if err := r.releaseFetch(ctx, dir); err != nil {
		// Only a remote that answers without the branch ends the release;
		// one that cannot be asked keeps the fetch's error and its retry.
		if missing := r.releaseMissingBranches(ctx); len(missing) > 0 {
			return &engine.ReleaseMergeRecord{Outcome: engine.ReleaseError, MissingBranches: missing}, nil
		}
		return nil, err
	}

	full, why, err := r.resolveReleaseSHA(ctx, dir, rel.SHA)
	if err != nil {
		return nil, err
	}
	if full == "" {
		return &engine.ReleaseMergeRecord{Outcome: engine.ReleaseNotOnTarget, Reason: why}, nil
	}
	rec := &engine.ReleaseMergeRecord{ResolvedSHA: full}
	short := engine.ShortReleaseSHA(full)
	onTarget, err := r.landIsAncestor(ctx, dir, full, releaseTargetRef)
	if err != nil {
		return nil, fmt.Errorf("compare %s with %s: %v", short, grant.LandTarget, err)
	}
	if !onTarget {
		rec.Outcome, rec.Reason = engine.ReleaseNotOnTarget, fmt.Sprintf("commit %s is not in the land target %s", short, grant.LandTarget)
		return rec, nil
	}
	released, err := r.landIsAncestor(ctx, dir, full, releaseDefaultRef)
	if err != nil {
		return nil, fmt.Errorf("compare %s with %s: %v", short, grant.DefaultBranch, err)
	}
	if released {
		rec.Outcome, rec.Reason = engine.ReleaseAlreadyReleased, fmt.Sprintf("commit %s is already in the default branch %s", short, grant.DefaultBranch)
		return rec, nil
	}

	own := engine.ReleaseBranch(rel.ID)
	heads, err := r.releaseBranches(ctx, dir)
	if err != nil {
		return nil, err
	}
	r.dropStaleReleases(ctx, dir, heads, own)

	if rec.OldDefaultHead, err = r.releaseText(ctx, dir, "rev-parse", releaseDefaultRef); err != nil {
		return nil, fmt.Errorf("read the head of %s: %v", grant.DefaultBranch, err)
	}
	if out, err := r.landGit(ctx, dir, "checkout", "--quiet", "--force", "--detach", releaseDefaultRef); err != nil {
		return nil, fmt.Errorf("check out %s: %v", grant.DefaultBranch, trimCmdError(out, err))
	}
	// --no-log: a host's merge.log would add the merged subjects, and with
	// them issue numbers, to the message.
	msg := fmt.Sprintf("Release %s@%s into %s\n\nBrigada-Release: %d", grant.LandTarget, short, grant.DefaultBranch, rel.ID)
	if out, err := r.landGit(ctx, dir, "merge", "--quiet", "--no-ff", "--no-edit", "--no-log", "-m", msg, full); err != nil {
		files := r.syncConflictFiles(ctx, dir)
		r.discardLandAttempt(ctx, dir)
		if len(files) == 0 {
			return nil, fmt.Errorf("merge %s into %s: %v", short, grant.DefaultBranch, trimCmdError(out, err))
		}
		rec.Outcome = engine.ReleaseConflict
		rec.Files, rec.FilesLeftOut = engine.BoundReleaseFiles(files)
		return rec, nil
	}
	if rec.Commit, err = r.releaseText(ctx, dir, "rev-parse", "HEAD"); err != nil {
		return nil, fmt.Errorf("read the candidate commit: %v", err)
	}
	issues, err := r.releaseIssues(ctx, dir, rec.OldDefaultHead, full)
	if err != nil {
		return nil, err
	}
	rec.Issues = &issues
	// The candidate branch is replaced only while it is what this run read:
	// a run that lost its lease never overwrites its successor's candidate.
	if out, err := r.landGit(ctx, dir, "push", "--quiet",
		fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", own, heads[own]),
		"origin", "HEAD:refs/heads/"+own); err != nil {
		return nil, fmt.Errorf("push the candidate to %s: %v", own, trimCmdError(out, err))
	}
	rec.Outcome, rec.Branch = engine.ReleaseMerged, own
	return rec, nil
}

// releaseFetch makes the clone and fetches the release's two branches into
// it by exact name, so a branch the remote lacks fails the fetch.
func (r *jobRun) releaseFetch(ctx context.Context, dir string) error {
	grant := r.grant
	if err := r.prepareLandClone(ctx, dir, grant.RepoURL); err != nil {
		return err
	}
	if out, err := r.landGit(ctx, dir, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/heads/"+grant.DefaultBranch+":"+releaseDefaultRef,
		"+refs/heads/"+grant.LandTarget+":"+releaseTargetRef); err != nil {
		return fmt.Errorf("fetch %s and %s from %s: %v", grant.DefaultBranch, grant.LandTarget, redactURL(grant.RepoURL), trimCmdError(out, err))
	}
	return nil
}

// releaseMissingBranches asks the remote, after a failed fetch, which of
// the release's two branches it does not have. It asks by the URL, for the
// clone itself may be what failed: a remote without its default branch
// cannot be cloned. nil when the remote cannot be asked or has both.
func (r *jobRun) releaseMissingBranches(ctx context.Context) []string {
	grant := r.grant
	heads, err := r.remoteHeads(ctx, r.cfg.StateDir, grant.RepoURL, "refs/heads/"+grant.DefaultBranch, "refs/heads/"+grant.LandTarget)
	if err != nil {
		return nil
	}
	var missing []string
	for _, b := range []string{grant.DefaultBranch, grant.LandTarget} {
		if _, ok := heads[b]; !ok {
			missing = append(missing, b)
		}
	}
	return missing
}

// remoteHeads lists the remote's branches the patterns match, each by its
// full name with its head: git matches a pattern at the end of a ref name
// too, so the caller looks a name up exactly.
func (r *jobRun) remoteHeads(ctx context.Context, dir, remote string, patterns ...string) (map[string]string, error) {
	out, err := r.releaseText(ctx, dir, append([]string{"ls-remote", "--heads", remote}, patterns...)...)
	if err != nil {
		return nil, fmt.Errorf("list the branches of %s: %v", redactURL(r.grant.RepoURL), err)
	}
	heads := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			if name, ok := strings.CutPrefix(f[1], "refs/heads/"); ok {
				heads[name] = f[0]
			}
		}
	}
	return heads, nil
}

// releaseBranches lists the candidate branches on the remote.
func (r *jobRun) releaseBranches(ctx context.Context, dir string) (map[string]string, error) {
	return r.remoteHeads(ctx, dir, "origin", "refs/heads/"+engine.ReleaseBranchPrefix+"*")
}

// dropStaleReleases deletes the candidate branches of the settled releases
// the grant names, those the remote has and of that prefix alone. A
// refused deletion is logged: the next release tries again.
func (r *jobRun) dropStaleReleases(ctx context.Context, dir string, heads map[string]string, own string) {
	grant := r.grant
	var doomed []string
	for _, b := range grant.Release.StaleBranches {
		if _, there := heads[b]; !there || !strings.HasPrefix(b, engine.ReleaseBranchPrefix) ||
			slices.Contains([]string{own, grant.DefaultBranch, grant.LandTarget}, b) {
			continue
		}
		doomed = append(doomed, ":refs/heads/"+b)
	}
	if len(doomed) == 0 {
		return
	}
	if out, err := r.landGit(ctx, dir, append([]string{"push", "--quiet", "origin"}, doomed...)...); err != nil {
		r.cfg.Log.WarnContext(ctx, "delete the candidate branches of settled releases",
			"job_id", grant.JobID, "release", grant.Release.ID, "err", trimCmdError(out, err))
	}
}

// resolveReleaseSHA finds the one commit whose id begins with sha. It
// reads object ids alone, so a branch or tag of that name is never taken
// for it. full is empty when no commit or more than one answers, and why
// says which; err is git's own failure.
func (r *jobRun) resolveReleaseSHA(ctx context.Context, dir, sha string) (full, why string, err error) {
	out, err := r.releaseText(ctx, dir, "rev-parse", "--disambiguate="+sha)
	if err != nil {
		return "", "", fmt.Errorf("look up the commit %s: %v", sha, err)
	}
	var commits []string
	for _, id := range strings.Fields(out) {
		kind, err := r.releaseText(ctx, dir, "cat-file", "-t", id)
		if err != nil {
			return "", "", fmt.Errorf("look up the commit %s: %v", sha, err)
		}
		if kind == "commit" {
			commits = append(commits, id)
		}
	}
	switch len(commits) {
	case 0:
		return "", fmt.Sprintf("%s names no commit of the repository", sha), nil
	case 1:
		return commits[0], "", nil
	}
	return "", fmt.Sprintf("%s is ambiguous: it names %d commits; ask with more digits", sha, len(commits)), nil
}

// releaseIssues reads the issues the released commits, old..sha, name,
// newest commit first.
func (r *jobRun) releaseIssues(ctx context.Context, dir, old, sha string) (engine.ReleaseIssues, error) {
	out, err := r.releaseText(ctx, dir, "-c", "log.showSignature=false", "log", "--no-color",
		"--format=%H%x00%s%x00%B%x00", old+".."+sha)
	if err != nil {
		return engine.ReleaseIssues{}, fmt.Errorf("read the released commits: %v", err)
	}
	var commits []engine.ReleasedCommit
	for f := strings.Split(out, "\x00"); len(f) >= 3; f = f[3:] {
		commits = append(commits, engine.ReleasedCommit{SHA: strings.TrimSpace(f[0]), Subject: f[1], Message: f[2]})
	}
	return engine.ReleaseIssuesNamed(commits, r.grant.Release.IssueRepo), nil
}

// releaseText is landGit for a command whose stdout alone is the answer,
// trimmed: a warning on stderr is never read as part of it.
func (r *jobRun) releaseText(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), r.cfg.GitEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", trimCmdError(stderr.Bytes(), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}
