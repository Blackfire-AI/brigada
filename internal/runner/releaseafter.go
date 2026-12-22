package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The after phase (§7.1 "The release job"): the project's after_release
// command, run once in a clone at the released commit. The engine never
// hands the job out again, so a run that cannot tell how the command ended
// says so instead of guessing.

// maxAfterReleaseOutput is the most of the command's output a failure's
// words carry.
const maxAfterReleaseOutput = 1 << 10

// runReleaseAfter runs the phase and answers for it. A run the runner's
// shutdown cut gives its lease back, which ends the release's result as
// unknown at once. A command that had ended by then keeps its result.
func (r *jobRun) runReleaseAfter(ctx context.Context) {
	rec, err := r.releaseAfter(ctx)
	if r.takeDropped() {
		return
	}
	if err != nil {
		if ctx.Err() != nil {
			r.releaseCut(ctx, "after_release")
			return
		}
		r.finishWithError(ctx, err.Error())
		return
	}
	if ctx.Err() != nil {
		late, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseCutWait)
		defer cancel()
		ctx = late
	}
	r.finishLand(ctx, rec)
}

// releaseAfter runs the grant's command at the grant's commit, under the
// environment of after_land: credentials and brigada's variables scrubbed
// and no job-guard mark (§5.8), for it may deploy brigada itself. A record
// says that the command ran and how it ended; an error, that there is no
// such answer.
func (r *jobRun) releaseAfter(ctx context.Context) (*engine.ReleaseAfterRecord, error) {
	grant, rel := r.grant, r.grant.Release
	if strings.TrimSpace(rel.AfterRelease) == "" {
		return nil, fmt.Errorf("the release job names no after_release command; nothing ran")
	}
	if !releaseFullSHA.MatchString(rel.Commit) {
		return nil, fmt.Errorf("the release job names no full commit (%q); after_release did not run", rel.Commit)
	}
	dir := releaseCloneDir(r.cfg.StateDir, grant)
	defer r.holdLandClone(ctx, dir)()
	if err := r.prepareLandClone(ctx, dir, grant.RepoURL); err != nil {
		return nil, fmt.Errorf("after_release did not run: %w", err)
	}
	if _, err := r.releaseText(ctx, dir, "cat-file", "-e", rel.Commit+"^{commit}"); err != nil {
		if out, err := r.landGit(ctx, dir, "fetch", "--quiet", "--no-tags", "origin",
			"+refs/heads/"+grant.DefaultBranch+":"+releaseDefaultRef); err != nil {
			return nil, fmt.Errorf("after_release did not run: fetch %s from %s: %v", grant.DefaultBranch, redactURL(grant.RepoURL), trimCmdError(out, err))
		}
	}
	if out, err := r.landGit(ctx, dir, "checkout", "--quiet", "--force", "--detach", rel.Commit); err != nil {
		return nil, fmt.Errorf("after_release did not run: check out %s: %v", rel.Commit, trimCmdError(out, err))
	}

	timeout := r.checkTimeout()
	res := runCheckIn(ctx, dir, rel.AfterRelease, timeout, r.cfg.commandEnv())
	rec := &engine.ReleaseAfterRecord{Ran: true, Ended: engine.ReleaseAfterPassed,
		Commit: rel.Commit, LandTarget: grant.LandTarget, DefaultBranch: grant.DefaultBranch}
	switch {
	case res.notStarted:
		return nil, fmt.Errorf("after_release did not run: its shell could not be started")
	case res.TimedOut:
		rec.Ended, rec.Reason = engine.ReleaseAfterTimedOut, "timed out after "+compactDuration(timeout)
	case res.ExitCode < 0 && ctx.Err() != nil:
		return nil, fmt.Errorf("after_release was cut: %w", ctx.Err())
	case res.Failed():
		rec.Ended, rec.Reason = engine.ReleaseAfterFailed, fmt.Sprintf("exit %d", res.ExitCode)
	default:
		return rec, nil
	}
	if out := tailOf(strings.TrimSpace(res.Output), maxAfterReleaseOutput); out != "" {
		rec.Reason += ": " + out
	}
	return rec, nil
}
