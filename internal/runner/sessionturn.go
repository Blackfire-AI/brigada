package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// turnCaller is what the foreman's session turn says of itself (§4.2 item
// 2, §4): the turn's machinery — checkout, MCP config, worker, finish —
// is the same as a task worker's, and the caller supplies only what is its
// own.
type turnCaller struct {
	// label names the caller in the turn's error and log texts: "the
	// <label>'s scratch directory", "<label> CLI failed", "<label> turn".
	label string
	// scratchDir makes, on demand, the directory under the runner's
	// state that holds the caller's reading checkout (§4).
	scratchDir func() (string, error)
	// prepareCheckout refreshes the reading checkout under the scratch
	// directory and returns it; the harness runs in its Path. An error
	// wrapping *infraError fails the turn as infrastructure.
	prepareCheckout func(ctx context.Context, scratch string) (foreman.Checkout, error)
	// afterCheckout runs once the checkout is fresh, before the prompt is
	// composed. It cannot fail the turn: what goes wrong is its own to
	// warn about. Nil when the caller has nothing to do there.
	afterCheckout func(ctx context.Context, checkout foreman.Checkout)
	// checkoutNote adds the checkout's note to the turn's prompt.
	checkoutNote func(prompt string, checkout foreman.Checkout) string
	// token is the lease-scoped foreman token the turn's MCP config
	// carries (§12.2).
	token string
	// noMCP says the caller has no MCP server: the turn writes no MCP
	// config, so no token reaches a file and the adapter is handed no
	// config. A turn of such a caller runs without brigada's tools.
	noMCP bool
}

// runSessionTurn runs one headless session turn for its caller (§4.2
// item 2, §4): a worker on the same machinery as a task's — the same
// adapters, the same session resume on the key, the same stall watch
// and class caps, the same transcript — without the task worker's
// material side. No task workspace is made: a reading checkout, no
// branch to push, no check to run. The turn runs in the reading
// checkout and is exempt from the result contract (§5.4): a clean exit
// completes the job as done, with the turn's final message as its
// summary.
func (r *jobRun) runSessionTurn(ctx context.Context, c turnCaller) {
	dir, err := c.scratchDir()
	if err != nil {
		r.finishWithError(ctx, "make the "+c.label+"'s scratch directory: "+err.Error())
		return
	}
	checkout, err := c.prepareCheckout(ctx, dir)
	if err != nil {
		// A fetch that could not be done is the turn's own plumbing
		// (issue #46): an infrastructure failure the engine keeps for
		// the record, while the next wake tries the checkout again.
		var infra *infraError
		if errors.As(err, &infra) {
			r.finishWithInfraError(ctx, "prepare the "+c.label+" checkout: "+err.Error())
		} else {
			r.finishWithError(ctx, "prepare the "+c.label+" checkout: "+err.Error())
		}
		return
	}
	if c.afterCheckout != nil {
		c.afterCheckout(ctx, checkout)
	}
	r.grant.Prompt = c.checkoutNote(r.grant.Prompt, checkout)
	if r.grant.FreshPrompt != "" {
		r.grant.FreshPrompt = c.checkoutNote(r.grant.FreshPrompt, checkout)
	}
	workdir := checkout.Path
	r.cfg.Log.InfoContext(ctx, c.label+" turn", "job_id", r.grant.JobID, "key", r.grant.Key, "dir", workdir)
	// The MCP config is decided before the worker starts, where the
	// bridge's file would reach the adapter's command. A turn whose
	// config cannot be written is a turn without brigada's tools — it
	// cannot do its work, and the engine hears why; the hook leaves no
	// debris of its own behind.
	// A caller with no MCP server gets no config at all.
	if !c.noMCP {
		r.mcpConfig, err = r.sessionMCPConfig(c)
		if err != nil {
			r.finishWithError(ctx, "write the "+c.label+"'s MCP config: "+err.Error())
			return
		}
	}
	// Whatever ends the turn from here — an early return added tomorrow,
	// a panic in the worker's reading, the runner's own shutdown — the
	// token's file dies with it: the deferred cleanup always runs, and
	// runs idempotently beside the early one below.
	defer r.cleanupMCPConfig(c)

	kill := make(chan struct{})
	r.killWorker = sync.OnceFunc(func() { close(kill) })
	runCtx, abort := context.WithCancel(ctx)
	beatsDone := make(chan struct{})
	go r.heartbeats(runCtx, abort, beatsDone)
	ad, model, err := r.cfg.agentFor(r.grant)
	if err != nil {
		r.finishWithError(ctx, err.Error())
		return
	}
	exitErr := r.runWorker(runCtx, ad, model, workdir, kill)
	if r.resumeRejected(runCtx, exitErr) {
		// The harness no longer knows the session the key recorded (a
		// session lost with its CLI's own files, or made in another
		// working directory): the resume was a saving, not a
		// requirement, so the turn starts fresh — with the grant's second
		// prompt (carrying the digest) when it has one — and writes the
		// new id back as usual.
		r.cfg.Log.WarnContext(ctx, c.label+" session not known to the CLI; starting a fresh one",
			"job_id", r.grant.JobID, "key", r.grant.Key, "session", r.grant.ResumeSessionID)
		r.noResume = true
		if r.grant.FreshPrompt != "" {
			r.grant.Prompt = r.grant.FreshPrompt
		}
		r.resetRunRecord()
		exitErr = r.runWorker(runCtx, ad, model, workdir, kill)
	}
	if r.effortRejected(runCtx, exitErr) {
		r.rerunWithoutEffort(ctx)
		exitErr = r.runWorker(runCtx, ad, model, workdir, kill)
	}
	abort()
	<-beatsDone
	// The turn is over for the worker's side whatever comes next —
	// dropped, stopped or completed — so the file goes now, before any
	// completion can land: it must not outlive the turn. The deferred
	// cleanup above finds nothing left to do.
	r.cleanupMCPConfig(c)

	if r.takeDropped() {
		r.cfg.Log.WarnContext(context.WithoutCancel(ctx),
			c.label+" turn no longer ours; worker killed and result dropped",
			"job_id", r.grant.JobID)
		return
	}
	if ctx.Err() != nil {
		// As with a task job: no completion on a dead context — the
		// lease is given back and the turn runs again.
		r.releaseCut(ctx, "turn")
		return
	}
	if why := r.takeStopped(); why != nil {
		r.finishSessionStopped(ctx, why)
		return
	}
	r.finishSessionTurn(ctx, c, ad, exitErr)
}

// resumeRejected reports whether the worker just run was asked to
// resume a session and the CLI refused it as unknown (the resume_failed
// class of error, as the adapter sorts it): the turn then runs again
// fresh, with the grant's second prompt when the engine sent one. A turn
// the runner itself cut short is never rerun.
func (r *jobRun) resumeRejected(ctx context.Context, exitErr error) bool {
	if r.noResume || r.grant.Mode != string(engine.ModeSession) || r.grant.ResumeSessionID == "" {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dropped || r.stopped != nil {
		return false
	}
	if r.cliError != nil && r.cliError.ErrorKind == adapter.ErrResumeFailed {
		return true
	}
	return r.stderrError != nil && r.stderrError.ErrorKind == adapter.ErrResumeFailed && exitErr != nil
}

// resetRunRecord forgets what the rejected attempt reported — its
// events, errors and session id — so the fresh run is judged alone. The
// transcript keeps both attempts.
func (r *jobRun) resetRunRecord() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = nil
	r.cliError = nil
	r.stderrError = nil
	r.sessionID = ""
	r.turnStarted = false
	r.toolInFlight = 0
}

// sessionMCPConfig writes the turn's own MCP config (§12.2): the
// shared write under the runner's state, carrying the caller's
// lease-scoped token.
func (r *jobRun) sessionMCPConfig(c turnCaller) (string, error) {
	return WriteMCPConfig(r.cfg.StateDir, r.cfg.Socket, c.token)
}

// cleanupMCPConfig removes the turn's MCP config, whatever ended the
// turn. The token inside is dead with the turn's lease; the file must
// not outlive it. It is idempotent: the path is taken from r.mcpConfig
// and the field cleared, so the call before the completion and the
// deferred one at the turn's end are one cleanup, never a race over a
// file already gone. A removal that fails is warned about and left:
// the file is 0600 in a 0700 directory, and the token it holds is
// revoked already.
func (r *jobRun) cleanupMCPConfig(c turnCaller) {
	path := r.mcpConfig
	if path == "" {
		return
	}
	r.mcpConfig = ""
	if err := RemoveMCPConfig(path); err != nil {
		r.cfg.Log.Warn("remove the "+c.label+"'s MCP config", "job_id", r.grant.JobID, "path", path, "err", err)
	}
}

// finishSessionTurn turns the dead CLI's record into the engine's
// completion (§5.4's exemption): an adapter error or a non-zero exit
// fails the turn as a worker's would, and a clean exit completes the
// job as done with the turn's final message as its summary — no result
// block to parse, no branch to verify, no check to run. The transcript
// is uploaded as for any job (§9).
func (r *jobRun) finishSessionTurn(ctx context.Context, c turnCaller, ad adapter.Adapter, exitErr error) {
	var cliErr *adapter.Event
	r.mu.Lock()
	switch {
	case r.cliError != nil:
		e := *r.cliError
		cliErr = &e
	case r.stderrError != nil && exitErr != nil:
		e := *r.stderrError
		cliErr = &e
	}
	r.mu.Unlock()
	if cliErr != nil {
		msg := fmt.Sprintf("%s CLI failed (%s): %s", c.label, cliErr.ErrorKind, cliErr.Text)
		if cliErr.ErrorKind == adapter.ErrCLITooOld {
			msg = cliErr.Text
		}
		r.finishWithCLIError(ctx, msg, cliErr)
		return
	}
	if nw := (&noWorkerError{}); errors.As(exitErr, &nw) {
		r.finishNotStarted(ctx, "start the "+c.label+" CLI", nw.err, "")
		return
	}
	if exitErr != nil {
		// A non-zero exit failed the turn (§5.4 offers no result block
		// to outweigh it); what the CLI said is in the transcript.
		msg := fmt.Sprintf("%s CLI exited with %v", c.label, exitErr)
		if note := r.lastRetryNote(false); note != "" {
			msg += "; " + note
		}
		r.finishWithError(ctx, msg)
		return
	}
	if note := r.lastRetryNote(true); note != "" {
		r.finishWithError(ctx, fmt.Sprintf("%s CLI ended mid-turn; %s", c.label, note))
		return
	}
	res := WorkerResult{Status: statusDone, Summary: ad.ResultText(r.snapshotEvents())}
	encoded, err := json.Marshal(res)
	if err != nil {
		r.finishWithError(ctx, "encode the turn's result: "+err.Error())
		return
	}
	comp := api.Completion{Result: string(encoded), SessionID: r.sessionIDOf()}
	if err := r.saveTranscript(ctx); err != nil {
		r.cfg.Log.WarnContext(ctx, "save transcript", "job_id", r.grant.JobID, "err", err)
	}
	r.deliver(ctx, comp)
}

// finishSessionStopped completes a session turn the runner's own policy
// cut short (§5.6): the outcome ends the job as stalled with the last
// progress events attached, as for any stopped run — with no branch to
// save, the transcript is all a stopped turn leaves.
func (r *jobRun) finishSessionStopped(ctx context.Context, why *stop) {
	res := WorkerResult{
		Status:   why.Outcome,
		Reason:   why.Reason,
		Progress: r.recentProgress(stoppedRunEventsKept),
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		r.finishWithError(ctx, "encode the result block: "+err.Error())
		return
	}
	comp := api.Completion{SessionID: r.sessionIDOf(), Outcome: why.Outcome, Result: string(encoded)}
	if err := r.saveTranscript(ctx); err != nil {
		r.cfg.Log.WarnContext(ctx, "save transcript", "job_id", r.grant.JobID, "err", err)
	}
	r.deliver(ctx, comp)
}
