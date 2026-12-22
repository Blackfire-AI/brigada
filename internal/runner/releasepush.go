package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releaseFullSHA matches a whole object id, SHA-1 or SHA-256. An empty or
// short old head never reaches the push, where it would mean "the branch
// must not exist yet".
var releaseFullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// releasePush runs phase 2. The push and its lease are one operation: M can
// move the recorded default branch only from the old head it was merged
// onto, and an absent old head can never create the branch. started and
// clear are the answer the engine stores with the release.
func (r *jobRun) releasePush(ctx context.Context) (rec *engine.ReleasePushRecord, started, clear bool, err error) {
	grant, rel := r.grant, r.grant.Release
	rec = &engine.ReleasePushRecord{Commit: rel.Commit, DefaultBranch: grant.DefaultBranch, OldDefaultHead: rel.OldDefaultHead}
	dir := releaseCloneDir(r.cfg.StateDir, grant)
	defer r.holdLandClone(ctx, dir)()

	if !releaseFullSHA.MatchString(rel.Commit) || !releaseFullSHA.MatchString(rel.OldDefaultHead) {
		rec.Outcome = engine.ReleaseError
		rec.Reason = fmt.Sprintf("the release has no full old default head and candidate commit; this attempt pushed nothing (old head %q, candidate %q)", rel.OldDefaultHead, rel.Commit)
		return rec, false, false, nil
	}
	if prepareErr := r.prepareLandClone(ctx, dir, grant.RepoURL); prepareErr != nil {
		missing, askErr := r.releaseDefaultMissing(ctx)
		if askErr == nil && missing {
			rec.Outcome, rec.MissingDefaultBranch = engine.ReleasePushRefused, true
			return rec, false, false, nil
		}
		return rec, false, false, prepareErr
	}
	if out, fetchErr := r.landGit(ctx, dir, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/heads/"+grant.DefaultBranch+":"+releaseDefaultRef); fetchErr != nil {
		missing, askErr := r.releaseDefaultMissing(ctx)
		if askErr == nil && missing {
			rec.Outcome, rec.MissingDefaultBranch = engine.ReleasePushRefused, true
			return rec, false, false, nil
		}
		return rec, false, false, fmt.Errorf("fetch %s from %s: %v", grant.DefaultBranch, redactURL(grant.RepoURL), trimCmdError(out, fetchErr))
	}

	// M may already be on the default branch with its candidate branch
	// deleted by an earlier attempt. Fetch the candidate only when the
	// default's objects do not already contain it.
	if _, objectErr := r.releaseText(ctx, dir, "cat-file", "-e", rel.Commit+"^{commit}"); objectErr != nil {
		if out, fetchErr := r.landGit(ctx, dir, "fetch", "--quiet", "--no-tags", "origin",
			"+refs/heads/"+engine.ReleaseBranch(rel.ID)+":"+releaseTargetRef); fetchErr != nil {
			missing, askErr := r.releaseDefaultMissing(ctx)
			if askErr == nil && missing {
				rec.Outcome, rec.MissingDefaultBranch = engine.ReleasePushRefused, true
				return rec, false, false, nil
			}
			return rec, false, false, fmt.Errorf("fetch the candidate %s: %v", rel.Commit, trimCmdError(out, fetchErr))
		}
		if _, objectErr := r.releaseText(ctx, dir, "cat-file", "-e", rel.Commit+"^{commit}"); objectErr != nil {
			return rec, false, false, fmt.Errorf("the candidate branch %s does not hold the candidate %s: %v",
				engine.ReleaseBranch(rel.ID), rel.Commit, objectErr)
		}
	}
	descends, err := r.releaseDescends(ctx, dir, rel.OldDefaultHead, rel.Commit)
	if err != nil {
		return rec, false, false, fmt.Errorf("compare the candidate with the old default head: %v", err)
	}
	if !descends {
		rec.Outcome = engine.ReleaseError
		rec.Reason = fmt.Sprintf("the candidate %s does not descend from the recorded old default head %s; this attempt pushed nothing",
			rel.Commit, rel.OldDefaultHead)
		return rec, false, false, nil
	}

	started = true
	out, pushErr := r.landGit(ctx, dir, "push", "--quiet",
		fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", grant.DefaultBranch, rel.OldDefaultHead),
		"origin", rel.Commit+":refs/heads/"+grant.DefaultBranch)
	if pushErr == nil {
		clear = true
		rec.Outcome = engine.ReleasePushed
		r.deleteReleaseCandidate(ctx, dir)
		return rec, started, clear, nil
	}
	refusal := trimCmdError(out, pushErr)
	if !releasePushRefused(out) {
		return rec, started, false, fmt.Errorf("push the candidate to %s: %v", grant.DefaultBranch, refusal)
	}

	// Git's rejection words do not distinguish a moved branch from one
	// deleted under the lease. Ask the remote first; only a clean answer
	// without the branch is the terminal missing-branch outcome.
	missing, askErr := r.releaseDefaultMissing(ctx)
	if askErr != nil {
		return rec, started, false, fmt.Errorf("push refused (%v), then the remote could not be asked: %v", refusal, askErr)
	}
	if missing {
		clear = true
		rec.Outcome, rec.MissingDefaultBranch = engine.ReleasePushRefused, true
		return rec, started, clear, nil
	}
	if out, fetchErr := r.landGit(ctx, dir, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/heads/"+grant.DefaultBranch+":"+releaseDefaultRef); fetchErr != nil {
		return rec, started, false, fmt.Errorf("push refused (%v), then the default branch could not be fetched: %v", refusal, trimCmdError(out, fetchErr))
	}
	// The answer is clear only once the fetched branch has been read: a
	// comparison that fails says nothing about where M is.
	head, headErr := r.releaseText(ctx, dir, "rev-parse", releaseDefaultRef)
	if headErr != nil {
		return rec, started, false, fmt.Errorf("read the default branch after its refusal: %v", headErr)
	}
	holds, holdsErr := r.landIsAncestor(ctx, dir, rel.Commit, releaseDefaultRef)
	if holdsErr != nil {
		return rec, started, false, fmt.Errorf("compare the candidate with the default branch after its refusal: %v", holdsErr)
	}
	clear = true
	if holds {
		rec.Outcome = engine.ReleasePushed
		r.deleteReleaseCandidate(ctx, dir)
		return rec, started, clear, nil
	}
	if head != rel.OldDefaultHead {
		rec.Outcome = engine.ReleaseDefaultMoved
		rec.Reason = fmt.Sprintf("the default branch %s moved to %s without the candidate %s; the outside commit stays its head and nothing was merged again",
			grant.DefaultBranch, head, rel.Commit)
		return rec, started, clear, nil
	}
	rec.Outcome = engine.ReleasePushRefused
	rec.Reason = refusal.Error()
	return rec, started, clear, nil
}

// releaseDefaultMissing asks the remote by URL, so a broken clone cannot
// turn into a claim that the branch is gone. The error distinguishes an
// unreachable remote from a clean answer without the branch.
func (r *jobRun) releaseDefaultMissing(ctx context.Context) (bool, error) {
	heads, err := r.remoteHeads(ctx, r.cfg.StateDir, r.grant.RepoURL, "refs/heads/"+r.grant.DefaultBranch)
	if err != nil {
		return false, err
	}
	_, there := heads[r.grant.DefaultBranch]
	return !there, nil
}

// releasePushRefused tells git's own rejection of the ref from a transport
// or local failure, by the status line git prints for a refused ref, which
// starts with "!". Hooks and protected branches give [remote rejected], the
// lease and git's own checks [rejected]; [remote failure], a remote that
// never reported, is no refusal. What a remote prints itself comes back on
// lines that start with "remote:", so a hook's text is never taken for one.
func releasePushRefused(out []byte) bool {
	for _, line := range strings.Split(string(out), "\n") {
		if status, ok := strings.CutPrefix(strings.TrimSpace(line), "!"); ok {
			status = strings.TrimSpace(status)
			if strings.HasPrefix(status, "[remote rejected]") || strings.HasPrefix(status, "[rejected]") {
				return true
			}
		}
	}
	return false
}

// releaseDescends reports whether commit, which the clone holds with its
// whole history, descends from old. An old head the clone lacks is no part
// of that history; git's own failure is an error, which is retried.
func (r *jobRun) releaseDescends(ctx context.Context, dir, old, commit string) (bool, error) {
	ok, err := r.landIsAncestor(ctx, dir, old, commit)
	if err == nil || ctx.Err() != nil {
		return ok, err
	}
	if _, objectErr := r.releaseText(ctx, dir, "cat-file", "-e", commit+"^{commit}"); objectErr != nil {
		return false, err
	}
	var exit *exec.ExitError
	if _, objectErr := r.releaseText(ctx, dir, "cat-file", "-e", old+"^{commit}"); errors.As(objectErr, &exit) {
		return false, nil
	}
	return false, err
}

// deleteReleaseCandidate removes the candidate after a clear successful
// push. A refused deletion is logged and never changes the release.
func (r *jobRun) deleteReleaseCandidate(ctx context.Context, dir string) {
	branch := engine.ReleaseBranch(r.grant.Release.ID)
	if out, err := r.landGit(ctx, dir, "push", "--quiet", "origin", ":refs/heads/"+branch); err != nil {
		r.cfg.Log.WarnContext(ctx, "delete the release candidate", "job_id", r.grant.JobID,
			"release", r.grant.Release.ID, "err", trimCmdError(out, err))
	}
}

// finishReleasePush delivers both the record and the facts an error must
// not lose: whether git push began, and whether this attempt answered it.
func (r *jobRun) finishReleasePush(ctx context.Context, rec *engine.ReleasePushRecord, started, clear bool, runErr error) {
	if runErr != nil {
		r.deliverError(ctx, api.Completion{Error: runErr.Error(), ErrorKind: engine.ErrorKindInfra,
			PushStarted: started, PushClear: clear})
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		r.deliverError(ctx, api.Completion{Error: "encode the release push record: " + err.Error(), ErrorKind: engine.ErrorKindInfra,
			PushStarted: started, PushClear: clear})
		return
	}
	r.deliver(ctx, api.Completion{Result: string(b), PushStarted: started, PushClear: clear})
}
