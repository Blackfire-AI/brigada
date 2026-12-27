package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// jobRun is one leased job in the runner's hands (§5.1): the workspace,
// the worker, the heartbeats, and the completion the engine hears. It
// runs at most one worker at a time; the runner's loop is sequential.
type jobRun struct {
	cfg    *Config
	client *api.Client
	grant  *api.JobGrant

	// staleDropped names the target whose stale waiting ref a land job
	// deleted; every completion of the job carries it.
	staleDropped string
	// landGate is the land_ready gate's evidence (§7.1 "The checked head
	// and suspects") from this job's one run of the command, nil when it
	// ran none; every land record of the job carries it.
	landGate *landGateJSON
	// landPub is the batch's publication to the target, nil until its
	// push moved the target.
	landPub *landPublicationJSON

	mu           sync.Mutex
	events       []adapter.Event
	transcript   []byte
	lastProgress time.Time
	lastActivity time.Time
	toolOpenedAt time.Time
	sessionID    string
	cliError     *adapter.Event
	// outputLimit is the last model step's cut-off at the output limit,
	// nil when that step ended otherwise. It is not a cliError: a run
	// that still ended with a result block stands.
	outputLimit *adapter.OutputLimit
	// turnStarted is set when the stdout stream shows its turn.started
	// (adapter.TurnMarker): errors the adapter marks Notice are warnings
	// until then.
	turnStarted bool
	// stderrError is the first error the adapter sorted from stderr,
	// kept apart from the stream's own cliError: stderr also carries
	// the CLI's warnings, so finish weighs it against the exit, not
	// against the run.
	stderrError  *adapter.Event
	toolInFlight int
	startedAt    time.Time
	workerLive   bool
	dropped      bool
	stopped      *stop
	// The loop watch (§5.6) beside the activity clock: what the tool
	// calls were, so a busy loop is told from progress. loopTrip holds
	// the repeated call's line once the watch trips, and rides every
	// heartbeat from then on; the run itself is not stopped — the
	// foreman decides.
	loop     loopWatch
	loopTrip string

	// extraEnv names the job's extra checkouts (§5.8), one
	// BRIGADA_REPO_<NAME>=<path> each; extraCommits is the commit each
	// resolved to, by name. extraReadDirs holds the same checkouts'
	// absolute paths, in the grant's order, for the adapter's read grant
	// (adapter.Job.ReadDirs); extraPrompt is the fixed paragraph that
	// names them in the job's prompt, so a worker with no shell learns
	// the paths. All are set once, before the setup runs.
	extraEnv      []string
	extraCommits  map[string]string
	extraReadDirs []string
	extraPrompt   string
	// turnReadDirs are the read dirs a session turn adds beside the
	// extra checkouts. Set once, before the worker starts.
	turnReadDirs []string

	// transcriptCap bounds the transcript bytes kept in memory and
	// uploaded; 0 keeps the 64 MiB default — the engine's upload cap's
	// own default (§9). A field, not the constant, so a test can
	// shrink it without writing 64 MiB first.
	transcriptCap int

	// killWorker kills the worker's process group without ending the
	// run: the stall and cap paths use it, because a stopped worker's
	// job still completes — with an outcome — instead of being dropped.
	// It is assigned once, in execute, before the goroutines that may
	// call it start, so it needs no lock.
	killWorker func()

	// mcpConfig is the harness's MCP config for the run (§12.2), set
	// once — on the session turn's path, by sessionMCPConfig — before
	// the worker starts, and cleared by cleanupMCPConfig once the worker
	// is dead, so that cleanup is idempotent however often it runs.
	// Every task job keeps the field empty. Read by runWorker alone,
	// between the two, like killWorker.
	mcpConfig string
	// noResume starts the session fresh whatever the grant says: the
	// session turn sets it when the CLI rejected the resume as unknown.
	noResume bool
	// noEffort runs the worker at its model's default effort, whatever
	// the grant asks: the CLI refused the asked effort on this model.
	noEffort bool
	// commandNote is the last built worker command's non-fatal note from
	// an adapter.CommandNoter, appended to the result's summary. Guarded
	// by mu.
	commandNote string

	// The delivery clock (§12.3), what the completion retries are
	// bounded by: confirmedUntil is the lease expiry the engine last
	// confirmed — the grant's at the run's start, a heartbeat answer's
	// from then on — and leaseTTL the lease lifetime measured from it.
	// delivering marks a complete retry loop in flight; while one runs,
	// the engine's first answer since the first try — a 5xx to the
	// completion or a heartbeat's — opens the window (windowOpen through
	// windowEnds), one lease lifetime wide, and a later answer never
	// moves an open window, so answered heartbeats cannot hold a
	// delivery retrying past it. beatSilent remembers the heartbeat
	// channel's last attempt hearing nothing: silence on both channels
	// lifts the window until the engine's next answer.
	delivering     bool
	windowOpen     bool
	windowEnds     time.Time
	beatSilent     bool
	confirmedUntil time.Time
	leaseTTL       time.Duration
	// firstTriedAt is when the completion's first try went out: a
	// draining restart caps the tries one lease lifetime past it.
	firstTriedAt time.Time
}

// execute runs the job end to end. Every failure is delivered to the
// engine — a completion, an error completion or a release — never into
// the runner's loop; the only silent ends are the ones the engine
// itself ordered (lost, gone, cancelled, fenced out), where the result
// is dropped and nothing is completed (§12.3), and the runner's own
// shutdown, where the lease lapses and the job is re-dispatched.
//
// The heartbeats span the whole job — worker, push, check, deliver —
// not just the worker: a check can run for minutes, and a lease held
// through it without beats would lapse and turn finished work into a
// lost answer. Everything after the worker runs under runCtx, so a bad
// answer mid-check kills the check's process group too.
func (r *jobRun) execute(ctx context.Context) {
	log := r.cfg.Log
	log.InfoContext(ctx, "job leased", "job_id", r.grant.JobID, "kind", r.grant.Kind, "key", r.grant.Key)
	r.startedAt = r.now() // the class time cap measures the whole run, from the lease

	// A foreman turn has no task worktree, push or check (§4). It reads
	// a checkout under the project's scratch directory, where its
	// harness session keeps running under the same machinery.
	if isForemanTurn(r.grant) {
		r.runForemanTurn(ctx)
		return
	}

	// A land job has no worker, no worktree and no setup (§7.1): the
	// runner's own git, in a clone of the target branch under its state
	// directory.
	if isLandJob(r.grant) {
		r.runLandJob(ctx)
		return
	}

	// A branch sweep likewise needs no worker or checkout (§13.2): only the
	// runner's credentialed git talks to the remote.
	if isSweepJob(r.grant) {
		r.runSweepJob(ctx)
		return
	}

	// The land-target sync (§7.1) needs no worker or checkout either: the
	// runner's credentialed git keeps the target current with the default
	// branch.
	if isSyncJob(r.grant) {
		r.runSyncJob(ctx)
		return
	}

	// A release's phase (§7.1) is git alone too, in a clone of its own.
	if isReleaseJob(r.grant) {
		r.runReleaseJob(ctx)
		return
	}

	// The worker's kill switch exists before any goroutine that may
	// fire it: the heartbeat loop (a stall) closes the channel, the
	// worker's killer goroutine receives it — the field is written once,
	// here, ahead of both.
	kill := make(chan struct{})
	r.killWorker = sync.OnceFunc(func() { close(kill) })

	// The lease is kept from the moment it is taken, set-up included: a
	// job that waits behind another's clone of the shared mirror, or for
	// an author's worktree to come down, would otherwise lapse and be
	// leased again while this run still meant to build its worktree. An
	// answer that ends the hold aborts runCtx, and with it the set-up.
	runCtx, abort := context.WithCancel(ctx)
	beatsDone := make(chan struct{})
	go r.heartbeats(runCtx, abort, beatsDone)

	ws, err := prepareWorkspace(runCtx, r.cfg, r.grant)
	if err != nil {
		if r.takeDropped() || runCtx.Err() != nil {
			// The hold ended (or the runner is shutting down) during the
			// set-up: nothing is delivered, as for a run that ends later.
			r.cfg.Log.WarnContext(context.WithoutCancel(ctx), "job set-up ended before the worktree was ready; nothing delivered",
				"job_id", r.grant.JobID, "err", err)
		} else {
			// The environment failed before the worker started — the
			// mirror's fetch or clone, the worktree, the branch it builds
			// on — never the agent (issue #39): the job fails as an
			// infrastructure error, so the engine retries it, capped, and
			// charges no health.
			r.finishWithInfraError(runCtx, err.Error())
		}
		abort()
		<-beatsDone
		return
	}
	r.runJob(runCtx, ws, kill)
	r.cleanupSetup()
	r.cleanupExtras()
	abort()
	<-beatsDone

	// The worktree comes down whatever happened, on a context of its
	// own: at shutdown the runner's ctx is already dead, but a dead
	// worktree left on disk would wedge the next attempt of the job.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	ws.remove(cleanupCtx)
}

// runJob is the job after the workspace exists: the worker, then the
// push, the check and the completion — everything the heartbeats cover.
func (r *jobRun) runJob(ctx context.Context, ws *workspace, kill <-chan struct{}) {
	// A conflict round's clean merge (§7.1) runs no worker: the runner
	// committed the two-parent merge before the worker would start, and
	// the job goes straight to its check. An answer job is the exception:
	// the foreman's answer must reach its worker even when the merge turned
	// clean between the question and the answer.
	if ws.conflictClean && !r.grant.IsAnswer {
		r.finishCleanMerge(ctx, ws)
		return
	}
	ad, model, err := r.cfg.agentFor(r.grant)
	if err != nil {
		// The lease named an agent this runner does not offer — a stale
		// advertisement, or an engine that knows another set. The job
		// fails with the reason rather than running on a wrong CLI.
		r.finishWithError(ctx, err.Error())
		return
	}
	// The extra repositories (§5.8) come first: setup, the worker and the
	// check all see them. One the runner cannot fetch is an infrastructure
	// failure, delivered like a failed setup.
	if why := r.prepareExtras(ctx); why != "" {
		if r.gone(ctx, "checking out the extra repositories") {
			return
		}
		r.finishWithSetupError(ctx, why)
		return
	}
	if r.gone(ctx, "checking out the extra repositories") {
		return
	}
	// The environment step (§5.7) runs before the worker, as the runner:
	// the worker never sees it or chooses its command. The stall clock
	// has not started, so only the setup's own timeout bounds it. A review
	// job gets the same environment in its worktree.
	if why := r.runSetup(ctx, ws.dir, true); why != "" {
		if r.gone(ctx, "running the setup") {
			return
		}
		r.finishWithSetupError(ctx, why)
		return
	}
	if r.gone(ctx, "running the setup") {
		return
	}
	exitErr := r.runWorker(ctx, ad, model, ws.dir, kill)
	if r.effortRejected(ctx, exitErr) {
		r.rerunWithoutEffort(ctx)
		exitErr = r.runWorker(ctx, ad, model, ws.dir, kill)
	}
	if r.takeDropped() {
		r.cfg.Log.WarnContext(ctx, "job no longer ours; worker killed and result dropped",
			"job_id", r.grant.JobID, "worktree", ws.dir)
		return
	}
	if ctx.Err() != nil {
		// The runner is shutting down: no push, check or completion on a
		// dead context — the lease is given back and the job runs again.
		r.releaseCut(ctx, "job")
		return
	}
	if why := r.takeStopped(); why != nil {
		r.finishStopped(ctx, ws, why)
		return
	}
	if isReviewJob(r.grant) {
		r.finishReview(ctx, ad, exitErr)
		return
	}
	r.finish(ctx, ad, ws, exitErr)
}

// releaseCutWait bounds the give-back of a cut job's lease: the runner
// is on its way out, and `brigada stop` waits only so long for it.
const releaseCutWait = 5 * time.Second

// releaseCut gives back the lease of a job the runner's own shutdown
// cut (§5.1), so it is queued again at once, with no exclusion window,
// for the runner that starts next — rather than held until the lease
// lapses, a whole lease lifetime later. It runs on a context of its
// own, ctx being dead by now; an engine that is gone or does not answer
// leaves the lease to lapse, as a crash does. what names the job's sort
// for the log.
func (r *jobRun) releaseCut(ctx context.Context, what string) {
	log := context.WithoutCancel(ctx)
	rctx, cancel := context.WithTimeout(log, releaseCutWait)
	defer cancel()
	ans, err := r.client.ReleaseCut(rctx, r.grant.JobID, r.grant.LeaseID, "runner shutting down")
	if err != nil {
		r.cfg.Log.WarnContext(log, "runner shutting down mid-"+what+"; the lease will lapse",
			"job_id", r.grant.JobID, "err", err)
		return
	}
	r.cfg.Log.WarnContext(log, "runner shutting down mid-"+what+"; lease given back",
		"job_id", r.grant.JobID, "answer", ans)
}

// runWorker starts the worker CLI in workdir and reads it to the end:
// the event stream is parsed and recorded, and the process group is
// killed the moment the run is aborted — the engine's answer turned
// bad, the runner's own ctx ending, or a stall — while a clean exit is
// waited out and what it left in its group terminated after. It
// returns the command's wait error; what became of the run is in the
// jobRun's fields.
func (r *jobRun) runWorker(ctx context.Context, ad adapter.Adapter, model, workdir string, kill <-chan struct{}) error {
	resume := ""
	if r.grant.Mode == string(engine.ModeSession) && !r.noResume {
		resume = r.grant.ResumeSessionID
	}
	// The extra checkouts (§5.8) are named in the prompt — the worker
	// may have no shell to read their variables with — and granted as
	// read-only dirs to the adapter, whatever its CLI offers for one.
	// The grant's resolved permission value goes to the adapter as it is,
	// for a review as for a worker: brigada sets no scope of its own.
	job := adapter.Job{
		Prompt:     r.grant.Prompt + r.extraPromptOf(),
		Model:      model,
		Review:     isReviewJob(r.grant),
		Effort:     r.effort(),
		MCPConfig:  r.mcpConfig,
		ReadDirs:   r.readDirs(),
		Permission: r.grant.Permission,
		ToolGrants: r.grant.ToolGrants,
		Env:        r.cfg.HarnessEnv[r.grant.Agent],
	}
	// A foreman turn keeps its adapter kind; task jobs use the zero JobTask.
	if isForemanTurn(r.grant) {
		job.Kind = adapter.JobForeman
	}
	// An adapter whose model choice depends on configured variables sees
	// them here; MergeHarnessEnv still applies them to the finished command.
	cmd, err := ad.Command(job, workdir, resume)
	if err != nil {
		return &noWorkerError{err}
	}
	commandNote := ""
	if noter, ok := ad.(adapter.CommandNoter); ok {
		commandNote = noter.CommandNote(cmd, job)
	}
	r.mu.Lock()
	r.commandNote = commandNote
	r.mu.Unlock()
	// The worker never sees the runner's own git credentials (§5.1) or
	// the user's ambient ones (§5.8): whatever variables GitEnv names and
	// the credential set of scrubWorkerEnv names are stripped from the
	// command's environment, whatever the adapter put there. An unset Env
	// means inherit, so it is materialized first for the same scrub.
	cmd.Env = scrubWorkerEnv(cmd.Env, r.cfg.GitEnv)
	// And its git never prompts for a credential: a push or fetch that
	// wants a login fails at once.
	cmd.Env = withEnv(cmd.Env, []string{"GIT_TERMINAL_PROMPT=0"})
	// The CLI's working directory is its worktree, and so is its PWD:
	// the runner's own PWD points at the state directory, and a Node CLI
	// that reads PWD before the cwd would work there.
	if cmd.Dir == "" {
		cmd.Dir = workdir
	}
	cmd.Env = withPWD(cmd.Env, cmd.Dir)
	// The extra checkouts' paths (§5.8) ride along, after the scrub.
	cmd.Env = withEnv(cmd.Env, r.extraEnvVars())
	// The harness's own configured variables (§5.1) ride last, over any
	// ambient value; another harness's job never gets them. An adapter
	// whose own env a configured variable must merge into, not replace,
	// sets them itself.
	if m, ok := ad.(adapter.HarnessEnvMerger); ok {
		if cmd.Env, err = m.MergeHarnessEnv(job, cmd.Env, r.cfg.HarnessEnv[r.grant.Agent]); err != nil {
			return &noWorkerError{err}
		}
	} else {
		cmd.Env = withEnv(cmd.Env, r.cfg.HarnessEnv[r.grant.Agent])
	}
	// The job guard's mark (§5.8) comes last, so no configured variable
	// replaces it.
	cmd.Env = r.cfg.withJobMark(cmd.Env)
	cmd.SysProcAttr = processGroup()
	// The command is finished: one the system would refuse for an
	// argument's size is not started at all (§5.2).
	if err := CheckArgs(cmd.Args); err != nil {
		return &noWorkerError{err}
	}
	if r.sessionLost(ctx, ad, cmd, resume) {
		return nil
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return &noWorkerError{err}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return &noWorkerError{err}
	}
	// Wall-clock time, not the run's clock: it is compared with the
	// times the CLI writes in its own files.
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return &noWorkerError{StartError(cmd, err)}
	}

	// The activity clock starts at the worker's start — before the
	// worker counts as watched, or a beat landing between the two would
	// read a clock that never started: a worker that never reports
	// anything is measured from its start (§5.6).
	r.markActivity(r.now())
	r.setWorkerUp(true)
	defer r.setWorkerUp(false)
	// The killer turns an abort, a stall or a cap into the worker's
	// death: the CLI is not context-aware, so the group is signalled
	// directly — a term first, the kill on its own schedule (§5.6). A
	// worker that exits on its own has its group terminated the same
	// way: what it left running in the background (a test run, a
	// server, a watcher) ends with the run instead of outliving it.
	workerDone := make(chan struct{})
	killerDone := make(chan struct{})
	go func() {
		defer close(killerDone)
		select {
		case <-ctx.Done():
		case <-kill:
		case <-workerDone:
		}
		terminateGroup(cmd, r.cfg.KillGrace)
	}()

	// Stderr rides the same pipeline as stdout (§5.2): the CLI prints
	// some failures only there — a resume-not-found before any JSON, a
	// limit or an auth message — and the adapter turns them into error
	// events like any other. Both readers finish before the wait, as
	// the pipes need draining when Wait closes them; a scanner that
	// gave up on an over-long line stops reading, so the rest of the
	// stream is drained to Discard — a worker that keeps writing into a
	// full pipe would otherwise block on it until the policy kills it.
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			r.recordEvent(ad, sc.Bytes(), true)
		}
		if err := sc.Err(); err != nil {
			r.cfg.Log.WarnContext(ctx, "reading the worker's stderr failed", "job_id", r.grant.JobID, "err", err)
			io.Copy(io.Discard, stderr)
		}
	}()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		r.recordEvent(ad, scanner.Bytes(), false)
	}
	if err := scanner.Err(); err != nil {
		// An unreadably long line ends the record's view of the stream
		// early; the worker runs on, with its output drained.
		r.cfg.Log.WarnContext(ctx, "reading the worker's stream failed", "job_id", r.grant.JobID, "err", err)
		io.Copy(io.Discard, stdout)
	}
	<-stderrDone
	waitErr := cmd.Wait()
	close(workerDone)
	<-killerDone
	r.explainFailure(ctx, ad, adapter.FailedRun{WorkDir: cmd.Dir, ResumeSessionID: resume, Started: started, Env: cmd.Env})
	return waitErr
}

// sessionLost asks a CLI that would open an empty session under an unknown
// id (adapter.SessionChecker) whether it still has resume, before a
// foreman turn starts; other jobs carry their whole spec. A lost one is
// recorded as a refused resume is, so resumeRejected takes it on.
func (r *jobRun) sessionLost(ctx context.Context, ad adapter.Adapter, cmd *exec.Cmd, resume string) bool {
	c, ok := ad.(adapter.SessionChecker)
	if !ok || resume == "" || !isForemanTurn(r.grant) || !c.SessionGone(ctx, cmd, resume) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Time: r.now(),
		Text: "the " + ad.Name() + " CLI does not know session " + resume}
	r.events = append(r.events, ev)
	r.cliError = &ev
	return true
}

// explainFailure lets an adapter that can (adapter.FailureExplainer) sort
// the run's errors better, from stdout and stderr alike, before anything
// judges them. A run the runner itself stopped or dropped is not asked
// about.
func (r *jobRun) explainFailure(ctx context.Context, ad adapter.Adapter, run adapter.FailedRun) {
	x, ok := ad.(adapter.FailureExplainer)
	if !ok || ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	var errs []*adapter.Event
	if !r.dropped && r.stopped == nil {
		for _, e := range []*adapter.Event{r.cliError, r.stderrError} {
			if e != nil {
				errs = append(errs, e)
			}
		}
	}
	r.mu.Unlock()
	// The files are read unlocked; the worker is dead, so nothing else
	// writes these events.
	for _, e := range errs {
		ev, err := x.ExplainFailure(run, *e)
		if err != nil {
			r.cfg.Log.WarnContext(ctx, "the CLI's failure could not be read from its own files",
				"job_id", r.grant.JobID, "err", err)
		}
		r.mu.Lock()
		*e = ev
		r.mu.Unlock()
	}
}

// heartbeats reports the runner's hold on the job for as long as the
// run lasts — the worker, the push, the check, the delivery — with the
// worker's progress (§5.6). While the worker runs, every beat first
// consults the stall policy: stalled, or past the class time cap, the
// worker's tree is killed and the run completes with that outcome —
// and the beats go on, because the completion still needs the lease.
// The engine's stop_running answer stops the worker the same way, the
// run completing stalled with the reason stop_running.
// An engine answer that ends the hold — lost, gone, cancelled, fenced
// out — aborts the run: the worker's (or the check's) process group is
// killed and whatever the run produced is dropped, never completed
// (§12.3). A transport failure is not an answer: the beat is logged
// and the next one tried, and if the lease lapses in the meantime a
// later beat answers lost. Every answer and every transport failure
// also feeds the delivery window the completion's retries are bounded
// by (see complete).
func (r *jobRun) heartbeats(ctx context.Context, abort context.CancelFunc, done chan<- struct{}) {
	defer close(done)
	ticker := r.cfg.Clock.NewTicker(r.cfg.HeartbeatEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
			if r.workerUp() {
				if why := r.stallPolicy().check(r.now(), r.timing()); why != nil {
					// The policy stop kills the worker alone: the run
					// itself goes on to complete the job with the
					// outcome (§5.6), so the run's context stays alive.
					// killWorker was set before this goroutine started;
					// it is never nil here.
					r.markStopped(why)
					r.killWorker()
				}
			}
			ans, expires, err := r.client.Heartbeat(ctx, r.grant.JobID, r.grant.LeaseID, r.progress())
			if err != nil {
				r.noteBeatSilence()
				if ctx.Err() == nil {
					r.cfg.Log.WarnContext(ctx, "heartbeat failed", "job_id", r.grant.JobID, "err", err)
				}
				continue
			}
			r.noteBeatAnswer(ans, expires)
			switch ans {
			case engine.AnsOK:
			case engine.AnsStopRunning:
				// The foreman's stop-running restart (§5.6): not an end
				// of the hold but a stop, exactly as the policy's — the
				// worker alone is killed and the run completes stalled
				// through finishStopped, its branch pushed. A beat that
				// finds no worker up does nothing: one not started yet
				// is stopped by a later beat, which answers the same,
				// and one that already exited completes as it ended.
				if r.workerUp() {
					r.markStopped(&stop{Outcome: statusStalled, Reason: engine.StopRunningReason})
					r.killWorker()
				}
			case engine.AnsLost, engine.AnsGone, engine.AnsCancelled, engine.AnsStaleEpoch:
				r.markDropped()
				r.cfg.Log.WarnContext(ctx, "the engine ended our hold; killing the run's processes",
					"job_id", r.grant.JobID, "answer", ans)
				abort()
				return
			default:
				r.cfg.Log.WarnContext(ctx, "heartbeat answer", "job_id", r.grant.JobID, "answer", ans)
			}
		}
	}
}

// stallPolicy is the run's watch (§5.6): the configured silence window,
// and the caps of the class the job's kind belongs to.
func (r *jobRun) stallPolicy() stallPolicy {
	caps := r.cfg.ClassCaps[stallClass(r.cfg.ClassCaps, r.grant.Kind)]
	timeCap := caps.TimeCap
	// The grant's cap is the engine's authoritative value (§5.6); a grant
	// that names none keeps the runner's own class cap.
	if r.grant.TimeCap != 0 {
		timeCap = r.grant.TimeCap
	}
	return stallPolicy{
		StallAfter: r.cfg.StallAfter,
		ToolCap:    caps.ToolCap,
		TimeCap:    timeCap,
		StartedAt:  r.startedAt,
	}
}

// now is the run's clock — real time in production, the injected one in
// tests (§5.6).
func (r *jobRun) now() time.Time { return r.cfg.Clock.Now() }

// recordEvent parses one line of the worker's output — stdout's event
// stream, or stderr riding the same pipeline (§5.2) — and folds it into
// the run's record: the event list (for the final message and the
// resume id), the transcript (verbatim, for the artifact; stderr lines
// tagged as such), the activity clock and the in-flight tool count
// (§5.6). The transcript stays bounded: past twice the cap it is
// compacted to its head and tail, so a runaway stream neither outgrows
// memory nor prices itself out of the upload.
func (r *jobRun) recordEvent(ad adapter.Adapter, line []byte, fromStderr bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fromStderr {
		r.transcript = append(r.transcript, "stderr: "...)
	}
	r.transcript = append(r.transcript, line...)
	r.transcript = append(r.transcript, '\n')
	if len(r.transcript) > 2*r.uploadCap() {
		r.transcript = compactTranscript(r.transcript, r.uploadCap())
	}
	if tm, isTM := ad.(adapter.TurnMarker); isTM && !fromStderr && !r.turnStarted && tm.StartsTurn(line) {
		r.turnStarted = true
	}
	var ev adapter.Event
	var ok bool
	if fromStderr {
		ev, ok = ad.ParseErrEvent(line)
	} else {
		ev, ok = ad.ParseEvent(line)
	}
	if !ok {
		return
	}
	ev.Time = r.now()
	if ev.Kind == adapter.EvError && ev.Notice && !fromStderr && !r.turnStarted {
		// A startup notice, not the run's error (see Event.Notice).
		ev.Kind = adapter.EvWarning
	}
	r.events = append(r.events, ev)
	if ev.SessionID != "" {
		r.sessionID = ev.SessionID
	}
	switch ev.Kind {
	case adapter.EvUsage:
		r.outputLimit = ev.OutputLimit
	case adapter.EvError:
		// A stderr-sorted error is kept apart from the stream's own
		// (see stderrError): stderr carries warnings beside failures.
		if fromStderr {
			if r.stderrError == nil {
				e := ev
				r.stderrError = &e
			}
		} else if r.cliError == nil || (ev.Final && !r.cliError.Final) {
			e := ev
			r.cliError = &e
		}
	case adapter.EvToolStart:
		if r.toolInFlight == 0 {
			r.toolOpenedAt = ev.Time // the outermost open call bounds the suspension
		}
		r.toolInFlight++
		r.lastProgress = ev.Time
		r.lastActivity = ev.Time
		// The loop watch counts the call (§5.6); a start with no
		// arguments to identify it counts nothing, and the first key to
		// trip the watch is the loop the signal names, whatever follows.
		if key := loopKey(ev); key != "" {
			if n := r.loop.record(loopKeyHash(key), ev.Time); n >= loopCalls && r.loopTrip == "" {
				r.loopTrip = loopCallText(ev)
			}
		}
	case adapter.EvToolEnd:
		if r.toolInFlight > 0 {
			r.toolInFlight--
		}
		r.lastProgress = ev.Time
		r.lastActivity = ev.Time
	case adapter.EvMessage:
		r.lastProgress = ev.Time
		r.lastActivity = ev.Time
	}
}

// progress is the heartbeat's payload (§5.6): when the worker last made
// progress, when it was last active — the worker's start, until its
// first progress event — the last few progress events, and the loop
// signal with the repeated call once the watch has tripped. Times the
// run has not reached yet stay zero, and the client leaves them out: a
// beat before any activity reports a hold, not a fake timestamp.
func (r *jobRun) progress() api.Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	const keep = 5
	var recent []adapter.Event
	for i := len(r.events) - 1; i >= 0 && len(recent) < keep; i-- {
		if r.events[i].IsProgress() {
			recent = append(recent, r.events[i])
		}
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	return api.Progress{
		LastProgressAt: r.lastProgress,
		LastActivityAt: r.lastActivity,
		Events:         adapter.ProgressEvents(recent),
		Loop:           r.loopTrip != "",
		LoopCall:       r.loopTrip,
	}
}

// snapshotEvents copies the events for reading off the run's mutex.
func (r *jobRun) snapshotEvents() []adapter.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]adapter.Event(nil), r.events...)
}

// recentProgress renders the last n progress events (§5.6) — what a
// stopped run's completion attaches, so the record names what the
// worker was doing, not just that it stopped.
func (r *jobRun) recentProgress(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var recent []adapter.Event
	for i := len(r.events) - 1; i >= 0 && len(recent) < n; i-- {
		if r.events[i].IsProgress() {
			recent = append(recent, r.events[i])
		}
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	return adapter.ProgressEvents(recent)
}

// timing snapshots what the stall policy reads (§5.6): the activity
// clock, and whether — and since when — a tool call is in flight.
func (r *jobRun) timing() runTiming {
	r.mu.Lock()
	defer r.mu.Unlock()
	return runTiming{
		LastActivity: r.lastActivity,
		ToolOpenedAt: r.toolOpenedAt,
		ToolInFlight: r.toolInFlight > 0,
	}
}

// markActivity sets the activity clock, at the worker's start.
func (r *jobRun) markActivity(t time.Time) {
	r.mu.Lock()
	r.lastActivity = t
	r.mu.Unlock()
}

func (r *jobRun) setWorkerUp(up bool) {
	r.mu.Lock()
	r.workerLive = up
	r.mu.Unlock()
}

// workerUp reports whether the worker's process is the run's current
// phase: the stall policy watches the worker (§5.6), not the runner's
// own push and check, which make progress of their own.
func (r *jobRun) workerUp() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workerLive
}

func (r *jobRun) markDropped() {
	r.mu.Lock()
	r.dropped = true
	r.mu.Unlock()
}

func (r *jobRun) takeDropped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// gone reports whether the run stopped being ours while doing what —
// the engine ended the hold, or the runner is shutting down — and logs
// it. The phases behind the worker (push, check, delivery) consult it
// instead of reporting their own cancellation as their failure.
func (r *jobRun) gone(ctx context.Context, what string) bool {
	if !r.takeDropped() && ctx.Err() == nil {
		return false
	}
	r.cfg.Log.WarnContext(context.WithoutCancel(ctx),
		"run no longer ours; killing it and dropping the result",
		"job_id", r.grant.JobID, "phase", what)
	return true
}

// markStopped records why the runner's policy cut the run short; the
// first verdict stands — a check on a later beat cannot rename a stop
// already delivered to the kill switch.
func (r *jobRun) markStopped(why *stop) {
	r.mu.Lock()
	if r.stopped == nil {
		r.stopped = why
	}
	r.mu.Unlock()
}

func (r *jobRun) takeStopped() *stop {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// stoppedRunEventsKept is how many progress events a stopped run's
// completion attaches (§5.6): enough to see what the worker was doing
// when it went quiet, bounded so a runaway stream cannot swamp the
// record.
const stoppedRunEventsKept = 20

// finishStopped completes a run the runner's own policy cut short
// (§5.6): stalled, or past the class time cap. The outcome ends the
// job as stalled — the engine's answer to "always goes to the foreman"
// — and the result block carries the reason and the last progress
// events, so the record names what the worker was doing when it
// stopped; and the worker's work is not lost — whatever it committed,
// or left uncommitted, goes to the result branch before the worktree
// comes down, exactly as a done run's would, and the block names the
// pushed branch and its size against the task's base. A review is the exception
// (§7): it holds nothing of its own to save, and its branch is the
// work round's, so nothing is pushed for one.
func (r *jobRun) finishStopped(ctx context.Context, ws *workspace, why *stop) {
	res := WorkerResult{
		Status:         why.Outcome,
		Reason:         why.Reason,
		Progress:       r.recentProgress(stoppedRunEventsKept),
		MergedHead:     ws.conflictHead,
		MergeConflicts: ws.conflictPaths,
	}
	if !isReviewJob(r.grant) && ws.holdsWork(ctx) {
		if err := r.guardBranch(ctx, ws); err != nil {
			r.finishWithBranchGuardError(ctx, ws, fmt.Errorf("%w; "+engine.StoppedRunText+"%s", err, why.Reason))
			return
		}
		if err := ws.ensurePushed(ctx); err != nil {
			if r.gone(ctx, "pushing the stopped run's branch") {
				return
			}
			r.cfg.Log.WarnContext(ctx, "push the stopped run's branch",
				"job_id", r.grant.JobID, "err", err)
			res.Summary = "the branch could not be pushed: " + err.Error()
		} else {
			res.Branch = ws.branch
			// The size is a note for the foreman, never the job's: a
			// failure to read it is logged and the block goes without.
			if ds, err := ws.diffstat(ctx, r.grant.BaseRef); err != nil {
				r.cfg.Log.WarnContext(ctx, "read the stopped run's diffstat", "job_id", r.grant.JobID, "err", err)
			} else {
				res.Diffstat = &ds
			}
		}
	}
	comp := api.Completion{SessionID: r.sessionIDOf(), Outcome: why.Outcome}
	if err := r.saveTranscript(ctx); err != nil {
		r.cfg.Log.WarnContext(ctx, "save transcript", "job_id", r.grant.JobID, "err", err)
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		r.finishWithError(ctx, "encode the result block: "+err.Error())
		return
	}
	comp.Result = string(encoded)
	r.deliver(ctx, comp)
}

// finish turns the dead worker's record into the engine's completion
// (§5.4, §5.5): the result block, the branch push it reported, the
// check the runner ran, and the artifacts. The stream's own error beats
// everything the worker said — a CLI that failed produced no result
// worth reading. An error sorted from stderr counts only against a run
// that did not end clean: stderr carries the CLI's warnings — an MCP
// server that wants attention, a rate-limited retry — and a warning
// beside a good result must not fail the run.
func (r *jobRun) finish(ctx context.Context, ad adapter.Adapter, ws *workspace, exitErr error) {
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
		r.finishWithCLIError(ctx, fmt.Sprintf("worker CLI failed (%s): %s", cliErr.ErrorKind, cliErr.Text), cliErr)
		return
	}
	if nw := (&noWorkerError{}); errors.As(exitErr, &nw) {
		r.finishNotStarted(ctx, "start the worker", nw.err, "")
		return
	}

	result := parseResult(ad.ResultText(r.snapshotEvents()))
	r.mu.Lock()
	cut := r.outputLimit
	commandNote := r.commandNote
	r.mu.Unlock()
	if cut != nil && result.Reason == reasonNoResult {
		text := outputLimitText(cut)
		r.finishWithCLIError(ctx, text, &adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOutputLimit, Text: text})
		return
	}
	if result.Reason == reasonNoResult && exitErr != nil {
		result.Summary = fmt.Sprintf("worker exited with %v; %s", exitErr, result.Summary)
	}
	if result.Reason == reasonNoResult {
		if note := r.lastRetryNote(false); note != "" {
			if result.Summary != "" {
				result.Summary += "; "
			}
			result.Summary += note
		}
	}
	if commandNote != "" {
		if result.Summary != "" {
			result.Summary += "; "
		}
		result.Summary += commandNote
	}

	comp := api.Completion{SessionID: r.sessionIDOf()}
	if err := r.saveTranscript(ctx); err != nil {
		r.cfg.Log.WarnContext(ctx, "save transcript", "job_id", r.grant.JobID, "err", err)
	}

	result.Head = "" // the runner's to say, as the extra repositories' commits are
	result.ChangedPaths = nil
	result.Unchanged = false
	result.SalvageBranch = ""
	result.SalvageGuardRefused = false
	result.SalvageFailed = false
	result.MergeAborted = false
	if result.Status == statusDone {
		if !r.finishDone(ctx, ws, &result, &comp) {
			return
		}
	} else if result.Status == statusFailed {
		note, gone := r.salvageRun(ctx, ws, false)
		if gone {
			return
		}
		if note != "" {
			if result.Summary != "" {
				result.Summary += "; "
			}
			result.Summary += note
		}
	} else if result.Status == statusNeedsHelp {
		note, gone := r.salvageQuestion(ctx, ws, &result)
		if gone {
			return
		}
		if note != "" {
			if result.Summary != "" {
				result.Summary += "; "
			}
			result.Summary += note
		}
	}
	// The commit each extra repository resolved to is the runner's to say
	// (§5.8); a worker's own claim is replaced. The conflict round's merged
	// head (§7.1) is the runner's to say too.
	result.ExtraRepos = r.extraCommits
	result.MergedHead = ws.conflictHead
	result.MergeConflicts = ws.conflictPaths
	encoded, err := json.Marshal(result)
	if err != nil {
		r.finishWithError(ctx, "encode the result block: "+err.Error())
		return
	}
	comp.Result = string(encoded)
	r.deliver(ctx, comp)
}

// finishDone publishes a done run's worktree and runs its check (§5.4,
// §5.5): the branch guard, the lease push, the head and changed paths the
// runner records, then the setup and the check. It is the done path of a
// worker's finish and of a conflict round's clean merge alike. ok is false
// when the job was completed with an error or the run stopped being ours —
// the caller then delivers nothing more.
func (r *jobRun) finishDone(ctx context.Context, ws *workspace, result *WorkerResult, comp *api.Completion) bool {
	if err := r.guardBranch(ctx, ws); err != nil {
		r.finishWithBranchGuardError(ctx, ws, err)
		return false
	}
	if err := ws.ensurePushed(ctx); err != nil {
		if r.gone(ctx, "pushing the branch") {
			return false
		}
		r.finishWithPublishError(ctx, err)
		return false
	}
	if head, err := ws.worktreeHead(ctx); err == nil {
		result.Head = head
	}
	// The task's changed paths (§6.3, §7.1) are the runner's to say
	// too: recorded so the land gate's protected-path rule matches
	// what the work really touched. A failure to read them is a
	// warning, never the job's — the gate falls back to its proxy.
	if paths, err := ws.changedPaths(ctx, r.grant.BaseRef); err != nil {
		r.cfg.Log.WarnContext(ctx, "record the task's changed paths", "job_id", r.grant.JobID, "err", err)
	} else {
		recordChangedPaths(result, paths)
	}
	if result.Branch == "" {
		result.Branch = ws.branch
	}
	// A retro's scope check runs before the project's check (§14.3): a
	// path outside its listed files is a failed check naming the paths
	// and the rule, the project's check does not run, and the job takes
	// the ordinary fix round. A pass rides ahead of the project's check
	// result, which the reviewer gets (§14.2).
	var scope *CheckResult
	if len(r.grant.RetroFiles) > 0 {
		res, err := r.retroScopeCheck(ctx, ws)
		if err != nil {
			r.finishWithError(ctx, "the retro's scope check could not list the branch's paths: "+err.Error())
			return false
		}
		if res.Failed() {
			comp.CheckResult = res.JSON()
			if err := r.saveRecord(ctx, "check_log", fmt.Sprintf("job-%d-check.log", r.grant.JobID), []byte(res.Log)); err != nil {
				r.cfg.Log.WarnContext(ctx, "save check log", "job_id", r.grant.JobID, "err", err)
			}
			result.Status = statusCheckFail
			return true
		}
		scope = &res
		if r.grant.CheckCmd == "" {
			comp.CheckResult = res.JSON()
		}
	}
	if r.grant.CheckCmd != "" {
		// The worker may have changed a lock file or a script the
		// setup calls, so it runs again before the check (§5.7); it
		// never replaces the shared cache entry now.
		if why := r.runSetup(ctx, ws.dir, false); why != "" {
			if r.gone(ctx, "running the setup before the check") {
				return false
			}
			r.finishWithSetupError(ctx, why)
			return false
		}
		if r.gone(ctx, "running the setup before the check") {
			return false
		}
		// The check waits here for one of the project's check slots
		// (check_max_parallel), after the setup and under the run's
		// context: its bound starts only once the slot is held. One that
		// could not run is run again after a wait (§5.5).
		check, runs, ran := r.checkWithReruns(ctx, ws.dir)
		if !ran {
			// The wait for a slot or for a rerun ended because the run
			// did: there is no check result to report.
			r.gone(ctx, "waiting to run the check")
			return false
		}
		if r.gone(ctx, "running the check") {
			// The check was cut short by the run ending, not by the
			// check: a killed check's exit code says nothing.
			return false
		}
		if scope != nil {
			check = withScope(*scope, check)
		}
		if err := r.saveRecord(ctx, "check_log", fmt.Sprintf("job-%d-check.log", r.grant.JobID), []byte(check.Log)); err != nil {
			r.cfg.Log.WarnContext(ctx, "save check log", "job_id", r.grant.JobID, "err", err)
		}
		if check.couldNotRun() {
			// §5.5: neither a pass nor a failed check. The branch is
			// published; the foreman gets it with the reason.
			r.finishCheckEnv(ctx, ws, runs)
			return false
		}
		comp.CheckResult = check.JSON()
		if check.Failed() {
			// §5.5: a failed check is the job's outcome, not a footnote.
			result.Status = statusCheckFail
		} else {
			// A passing check records what it ran (§7.1): a landing of
			// this head on an identical tree reuses it.
			comp.CheckRecord = checkRecord(r.grant.CheckCmd, r.grant.Setup)
		}
	}
	return true
}

// finishCleanMerge completes a conflict round whose pre-worker merge was
// clean (§7.1): the runner committed the two-parent merge itself, so no
// worker runs — the job goes straight to its check, and the merge commit
// is the head the result reports and the review then judges. The merged
// head rides the result so the engine still counts the round.
func (r *jobRun) finishCleanMerge(ctx context.Context, ws *workspace) {
	if why := r.prepareExtras(ctx); why != "" {
		if !r.gone(ctx, "checking out the extra repositories") {
			r.finishWithSetupError(ctx, why)
		}
		return
	}
	if r.gone(ctx, "checking out the extra repositories") {
		return
	}
	result := WorkerResult{
		Status:     statusDone,
		Summary:    fmt.Sprintf("merged %s cleanly into %s; no worker run", r.grant.ConflictRef, ws.branch),
		MergedHead: ws.conflictHead,
	}
	comp := api.Completion{SessionID: r.sessionIDOf()}
	if !r.finishDone(ctx, ws, &result, &comp) {
		return
	}
	result.ExtraRepos = r.extraCommits
	encoded, err := json.Marshal(result)
	if err != nil {
		r.finishWithError(ctx, "encode the result block: "+err.Error())
		return
	}
	comp.Result = string(encoded)
	r.deliver(ctx, comp)
}

// producedOutput reports whether the CLI said or did anything before it
// failed: a message or a tool call. A session id or usage counters come
// with the CLI starting up and prove nothing reached the provider.
func (r *jobRun) producedOutput() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ev := range r.events {
		switch ev.Kind {
		case adapter.EvMessage, adapter.EvToolStart, adapter.EvToolEnd:
			return true
		}
	}
	return false
}

// effort is the reasoning effort the worker runs at: the grant's, or
// none once the CLI refused it on this model.
func (r *jobRun) effort() string {
	if r.noEffort {
		return ""
	}
	return r.cfg.effortFor(r.grant)
}

// effortRejected reports whether the worker just run was refused the
// effort it asked for before it did anything (the effort_rejected class
// of error, as the adapter sorts it): the job then runs again at the
// model's default effort. A run the runner itself cut short, or one that
// already ran without an effort, is never rerun.
func (r *jobRun) effortRejected(ctx context.Context, exitErr error) bool {
	if r.noEffort || r.effort() == "" || ctx.Err() != nil || r.producedOutput() {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dropped || r.stopped != nil {
		return false
	}
	if r.cliError != nil && r.cliError.ErrorKind == adapter.ErrEffortRejected {
		return true
	}
	return r.stderrError != nil && r.stderrError.ErrorKind == adapter.ErrEffortRejected && exitErr != nil
}

// rerunWithoutEffort readies the run after a refused effort: it logs
// the refusal and forgets the refused attempt, so the next run goes at
// the model's default effort and is judged alone.
func (r *jobRun) rerunWithoutEffort(ctx context.Context) {
	r.cfg.Log.WarnContext(context.WithoutCancel(ctx), "the CLI refused the effort on this model; running again at its default effort",
		"job_id", r.grant.JobID, "agent", r.grant.Agent, "model", r.grant.AgentModel, "effort", r.effort())
	r.noEffort = true
	r.resetRunRecord()
}

// sessionIDOf reads the session id the worker's stream carried.
func (r *jobRun) sessionIDOf() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionID
}

// finishWithError completes the job with an error: the run cannot
// produce a result, and the reason is the engine's to keep.
func (r *jobRun) finishWithError(ctx context.Context, msg string) {
	r.deliverError(ctx, api.Completion{Error: msg, SessionID: r.sessionIDOf()})
}

// lastRetryNote words the last Reconnecting... n/m note in the run's
// record; with trailing, only a note with no later message, tool call
// or usage counts.
func (r *jobRun) lastRetryNote(trailing bool) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.events) - 1; i >= 0; i-- {
		ev := r.events[i]
		if ev.RetryNote {
			return "last retry note: " + ev.Text
		}
		if trailing && (ev.Kind == adapter.EvMessage || ev.Kind == adapter.EvToolStart ||
			ev.Kind == adapter.EvToolEnd || ev.Kind == adapter.EvUsage) {
			return ""
		}
	}
	return ""
}

// finishWithCLIError is finishWithError for a failure the CLI itself
// reported: the error's kind rides with the completion, and a limit's
// reset time and named model line when the adapter found them (§4.4).
func (r *jobRun) finishWithCLIError(ctx context.Context, msg string, cliErr *adapter.Event) {
	kind := cliErr.ErrorKind
	if kind == adapter.ErrInfra && r.producedOutput() {
		// A connection failure after real output is the run's own
		// failure, not a network that was never up.
		kind = adapter.ErrOther
	}
	if kind == adapter.ErrEffortRejected {
		// Refused again with no effort to drop: the engine knows it as
		// a plain failure.
		kind = adapter.ErrOther
	}
	r.deliverError(ctx, api.Completion{
		Error:      msg,
		SessionID:  r.sessionIDOf(),
		ErrorKind:  string(kind),
		LimitUntil: cliErr.LimitUntil,
		LimitModel: cliErr.LimitModel,
	})
}

// outputLimitText is the error of a run whose last step was cut off at
// its output limit and left no result: the total is output plus
// reasoning tokens.
func outputLimitText(c *adapter.OutputLimit) string {
	return fmt.Sprintf("output limit reached: %s tokens, %s of them reasoning",
		groupThousands(c.OutputTokens+c.ReasoningTokens), groupThousands(c.ReasoningTokens))
}

// groupThousands writes n with a comma between thousands.
func groupThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

// finishWithSetupError completes the job with a failed setup (§5.7): an
// infrastructure failure, sorted as such so the engine retries it as a
// transient error and charges neither a fix round nor the agent. The
// setup's log is already uploaded; the message carries the exit or the
// timeout alone, since the command's output is data, not a message.
func (r *jobRun) finishWithSetupError(ctx context.Context, msg string) {
	r.deliverError(ctx, api.Completion{
		Error:     msg,
		SessionID: r.sessionIDOf(),
		ErrorKind: engine.ErrorKindSetup,
	})
}

// finishWithInfraError completes the job with a failure of its own
// plumbing: a fetch of the repository's remote that could not be done
// (issue #46 — right after a wake the network is not up for a few
// seconds, and the host does not resolve). Sorted as infrastructure, as
// a failed setup is (§5.7), so the engine retries the job as a
// transient error, capped, and neither the agent nor a round is
// charged.
func (r *jobRun) finishWithInfraError(ctx context.Context, msg string) {
	r.deliverError(ctx, api.Completion{
		Error:     msg,
		SessionID: r.sessionIDOf(),
		ErrorKind: engine.ErrorKindInfra,
	})
}

// finishWithPublishError completes the job with a failure of the
// publish step after the CLI finished (§5.4): the branch could not be
// pushed. The kind is engine.ErrorKindPublish whatever the cause, and
// the text says whether the lease refused it — the branch moved on the
// remote since the job started — or the push failed otherwise.
func (r *jobRun) finishWithPublishError(ctx context.Context, err error) {
	comp := publishCompletion(err)
	comp.SessionID = r.sessionIDOf()
	r.deliverError(ctx, comp)
}

// guardBranch runs the branch guard (§5.2) on the job's worktree before
// the runner commits its result: the worker's own commits are refused
// only for a task whose lease carries tool grants.
func (r *jobRun) guardBranch(ctx context.Context, ws *workspace) error {
	return ws.guardBranch(ctx, len(r.grant.ToolGrants) > 0)
}

// salvageQuestion saves a needs_help run's work for its answer. The branch
// guard runs first: its refusal never discards the work, but the structured
// outcome keeps the answer from starting from it. Saving and guard failures
// stay beside the question rather than replacing it with a job error.
func (r *jobRun) salvageQuestion(ctx context.Context, ws *workspace, result *WorkerResult) (string, bool) {
	if err := r.guardBranch(ctx, ws); err != nil {
		result.SalvageGuardRefused = true
	}
	branch := engine.SalvageBranch(ws.branch, r.grant.JobID)
	saved, aborted, err := ws.salvage(ctx, branch)
	result.MergeAborted = aborted
	if r.gone(ctx, "saving the question's edits") {
		return "", true
	}
	if err != nil {
		result.SalvageFailed = true
		r.cfg.Log.WarnContext(ctx, "salvage the question's edits",
			"job_id", r.grant.JobID, "branch", branch, "err", err)
		return "edits could not be saved on branch " + branch + ": " + err.Error() + "; the edits were not saved", false
	}
	if saved {
		result.SalvageBranch = branch
		return engine.SalvagedText(branch), false
	}
	return "", false
}

// salvageRun saves the run's work — the edits it left and the commits
// HEAD holds — on the job's salvage branch, <branch>-salvage-<job>,
// leaving the task's remote branch alone, and words what happened for
// the completion: the branch named when something was saved, the
// failure when the save failed (logged too), "" when there was nothing
// to save. With measure, a saved branch is named with its size against
// the task's base (§5.6). gone reports that the run stopped being ours
// meanwhile, and then nothing is to be delivered.
func (r *jobRun) salvageRun(ctx context.Context, ws *workspace, measure bool) (note string, gone bool) {
	branch := engine.SalvageBranch(ws.branch, r.grant.JobID)
	saved, _, err := ws.salvage(ctx, branch)
	if r.gone(ctx, "saving the run's edits") {
		return "", true
	}
	if err != nil {
		r.cfg.Log.WarnContext(ctx, "salvage the run's edits",
			"job_id", r.grant.JobID, "branch", branch, "err", err)
		return "edits could not be saved on branch " + branch + ": " + err.Error(), false
	}
	if saved {
		note := engine.SalvagedText(branch)
		if !measure {
			return note, false
		}
		if ds, err := ws.diffstat(ctx, r.grant.BaseRef); err == nil {
			note += " (" + ds.String() + " against " + r.grant.BaseRef + ")"
		} else {
			r.cfg.Log.WarnContext(ctx, "read the salvaged run's diffstat", "job_id", r.grant.JobID, "err", err)
		}
		return note, false
	}
	return "", false
}

// finishWithBranchGuardError completes the job with the branch guard's
// refusal (§5.2): the kind is engine.ErrorKindBranchGuard, and the text
// names the branch the worktree is on, the base it left, or the
// worker's commits. Nothing goes to the task branch; the run's work —
// its edits and its own commits — is salvaged first to the salvage
// branch the text names, with its size against the task's base, so a
// refused run, a time-capped one above all, loses nothing and the foreman can inspect it and restart from it. A
// salvage that fails is logged and named, and the refusal still goes.
func (r *jobRun) finishWithBranchGuardError(ctx context.Context, ws *workspace, err error) {
	note, gone := r.salvageRun(ctx, ws, true)
	if gone {
		return
	}
	if note != "" {
		err = fmt.Errorf("%w; %s", err, note)
	}
	r.deliverError(ctx, branchGuardCompletion(err, r.sessionIDOf()))
}

// branchGuardCompletion is the completion of a refused worktree.
func branchGuardCompletion(err error, sessionID string) api.Completion {
	msg := err.Error()
	var bg *branchGuardError
	if !errors.As(err, &bg) {
		msg = "branch guard: could not check the worktree: " + msg
	}
	return api.Completion{Error: msg, SessionID: sessionID, ErrorKind: engine.ErrorKindBranchGuard}
}

// publishCompletion is the completion of a failed publish: the publish
// kind and an error text that says whether the lease refused the push.
func publishCompletion(err error) api.Completion {
	msg := "publish the branch, push failed (not a lease refusal): " + err.Error()
	if isLeaseRefused(err) {
		msg = "publish the branch, lease refused: " + err.Error()
	}
	return api.Completion{Error: msg, ErrorKind: engine.ErrorKindPublish}
}

func (r *jobRun) deliverError(ctx context.Context, comp api.Completion) {
	if err := r.saveTranscript(ctx); err != nil {
		r.cfg.Log.WarnContext(ctx, "save transcript", "job_id", r.grant.JobID, "err", err)
	}
	r.deliver(ctx, comp)
}

// deliver completes the job, honouring the engine's answers (§12.3):
// ok and already end the run well; lost, gone, cancelled and
// stale_epoch mean the result is not ours to deliver anymore, and it is
// dropped — never retried into someone else's job.
func (r *jobRun) deliver(ctx context.Context, comp api.Completion) {
	comp.StaleDropped = r.staleDropped
	ans, err := r.complete(ctx, comp)
	if err != nil {
		if errors.Is(err, errDropped) {
			r.cfg.Log.WarnContext(context.WithoutCancel(ctx),
				"completion dropped; the run was taken from us mid-delivery",
				"job_id", r.grant.JobID)
			return
		}
		r.cfg.Log.ErrorContext(ctx, "complete", "job_id", r.grant.JobID, "err", err)
		return
	}
	switch ans {
	case engine.AnsOK, engine.AnsAlready:
		r.cfg.Log.InfoContext(ctx, "job complete", "job_id", r.grant.JobID, "answer", ans)
	case engine.AnsLost, engine.AnsGone, engine.AnsCancelled, engine.AnsStaleEpoch:
		r.cfg.Log.WarnContext(ctx, "completion dropped; the job is no longer ours",
			"job_id", r.grant.JobID, "answer", ans)
	default:
		r.cfg.Log.WarnContext(ctx, "complete answer", "job_id", r.grant.JobID, "answer", ans)
	}
}

// errDropped marks a delivery abandoned mid-retry: a heartbeat
// answered lost, gone, cancelled or fenced-out while the complete was
// between attempts, so the lease is not ours to speak about anymore.
var errDropped = errors.New("run dropped during delivery")

// completeRetryPause is the short pause between delivery tries (§12.3):
// a few seconds at most, so a result that was earned reaches an engine
// that is slow or restarting, without hammering a silent one.
const completeRetryPause = time.Second

// complete delivers the completion, retrying transport failures (§12.3):
// a result that was earned should not die with one dropped connection.
// While the engine is silent on the completion and the heartbeats alike
// — no answer at all, connection refused or timed out — the tries know
// no lease-based limit: the engine takes a late result while nobody has
// leased the job again, so the retries run until the engine answers, a
// heartbeat ends the hold, or the runner stops. From the engine's first
// answer since the first try — a 5xx to the completion or a heartbeat's
// — the tries end at the latest one lease lifetime after that answer,
// the window the delivery clock opens; if the engine goes silent again
// the window lifts until its next answer. An answer ends the tries as
// ever — ok, already, lost, gone, cancelled, stale_epoch — and so does a
// heartbeat that ends the hold (the errDropped path). A refusal a retry
// cannot change (a 4xx) is not repeated, a stop or `--now` ends the
// tries at once, and a draining restart caps them at one lease lifetime
// from the first try, so a drain is never held past it. Giving up
// returns the last error; the run then stops heartbeating, so the lease
// runs out and the sweep requeues the job.
func (r *jobRun) complete(ctx context.Context, comp api.Completion) (engine.Answer, error) {
	comp.Usage = sumUsage(r.snapshotEvents())
	if !r.startedAt.IsZero() {
		seconds := r.now().Sub(r.startedAt).Seconds()
		comp.WallSeconds = &seconds
	}
	r.beginDelivery()
	defer r.endDelivery()
	var lastErr error
	for attempt := 1; ; attempt++ {
		if r.takeDropped() {
			return "", errDropped
		}
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return "", lastErr
			}
			return "", err
		}
		if mode, draining := runnerstate.RestartRequested(r.cfg.StateDir); draining && mode == runnerstate.RestartDrain {
			r.noteDrainingRestart()
		}
		if r.windowDone() {
			r.cfg.Log.WarnContext(ctx, "complete: giving up after a lease lifetime without a usable answer; the lease will run out",
				"job_id", r.grant.JobID, "attempts", attempt-1)
			return "", lastErr
		}
		ans, err := r.client.Complete(ctx, r.grant.JobID, r.grant.LeaseID, comp)
		if err == nil {
			return ans, nil
		}
		if ctx.Err() != nil {
			return "", err
		}
		lastErr = err
		if callerMistake(err) != nil {
			// A 4xx names a mistake in the call itself; no retry
			// changes it.
			return "", err
		}
		var se *api.StatusError
		if errors.As(err, &se) {
			// The engine answered (a 5xx): the one-lease-lifetime
			// window applies from here.
			r.noteEngineAnswer()
		} else {
			// The completion heard nothing. Silence on the heartbeats
			// too lifts the window until the engine's next answer.
			r.noteCompleteSilence()
		}
		r.cfg.Log.WarnContext(ctx, "complete failed; retrying", "job_id", r.grant.JobID, "attempt", attempt, "err", err)
		if !r.waitRetryPause(ctx) {
			return "", lastErr
		}
	}
}

// waitRetryPause waits the short pause between delivery tries on the
// run's clock (§12.3): real seconds in production, a manual clock's
// advance in a test. False means the context ended the wait.
func (r *jobRun) waitRetryPause(ctx context.Context) bool {
	return r.waitOnClock(ctx, completeRetryPause)
}

// waitOnClock waits d on the run's clock. False means the context ended
// the wait.
func (r *jobRun) waitOnClock(ctx context.Context, d time.Duration) bool {
	tk := r.cfg.Clock.NewTicker(d)
	defer tk.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-tk.Chan():
		return true
	}
}

// beginDelivery starts a completion's retry loop: the delivery clock is
// seeded from the grant — the lease expiry it confirmed, and the lease
// lifetime it implies — and the window state is reset.
func (r *jobRun) beginDelivery() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.Clock.fill()
	r.delivering = true
	r.windowOpen = false
	r.windowEnds = time.Time{}
	r.beatSilent = false
	r.firstTriedAt = r.now()
	if r.confirmedUntil.IsZero() && !r.grant.LeaseExpiresAt.IsZero() {
		r.confirmedUntil = r.grant.LeaseExpiresAt
		if ttl := r.grant.LeaseExpiresAt.Sub(r.startedAt); ttl > 0 {
			r.leaseTTL = ttl
		}
	}
}

func (r *jobRun) endDelivery() {
	r.mu.Lock()
	r.delivering = false
	r.mu.Unlock()
}

// openWindowLocked opens the one-lease-lifetime window at an engine
// answer, when it is not open already: an open window is never moved,
// so heartbeat answers that keep the lease alive cannot extend the
// retries past the first answer's lifetime.
func (r *jobRun) openWindowLocked(now time.Time) {
	if r.windowOpen {
		return
	}
	ends := now.Add(r.leaseTTL)
	if r.leaseTTL <= 0 {
		ends = r.confirmedUntil
	}
	if ends.IsZero() {
		return // no lease time known at all: the retries stay unbounded
	}
	r.windowOpen = true
	r.windowEnds = ends
}

// noteEngineAnswer records that the engine answered the completion
// (a 5xx is an answer; only a refusal the call itself caused is not):
// the one-lease-lifetime window applies from the answer.
func (r *jobRun) noteEngineAnswer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.openWindowLocked(r.now())
}

// noteCompleteSilence records that the completion heard nothing: with
// the heartbeat channel silent too, the engine is away outright and the
// window lifts — the retries know no lease-based limit until its next
// answer.
func (r *jobRun) noteCompleteSilence() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.beatSilent {
		r.windowOpen = false
	}
}

// noteBeatAnswer records a heartbeat's answer: it confirms the lease
// until expires, re-measuring the lease lifetime, and — while a
// completion retries — opens the window when it is closed, exactly as
// the completion's own answers do.
func (r *jobRun) noteBeatAnswer(ans engine.Answer, expires time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beatSilent = false
	now := r.now()
	if (ans == engine.AnsOK || ans == engine.AnsStopRunning) && !expires.IsZero() {
		r.confirmedUntil = expires
		if ttl := expires.Sub(now); ttl > 0 {
			r.leaseTTL = ttl
		}
	}
	if r.delivering {
		r.openWindowLocked(now)
	}
}

// noteBeatSilence records that the heartbeat channel's last attempt
// heard nothing, so a silent completion lifts the window.
func (r *jobRun) noteBeatSilence() {
	r.mu.Lock()
	r.beatSilent = true
	r.mu.Unlock()
}

// noteDrainingRestart caps a drain restart's retries at one lease
// lifetime from the first try, even while the engine is silent: a drain
// must never wait out more than that. A window an engine answer opened
// ends no later than this bound already, so only an earlier one is
// kept... an answer never comes before the first try.
func (r *jobRun) noteDrainingRestart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.leaseTTL <= 0 {
		return
	}
	ends := r.firstTriedAt.Add(r.leaseTTL)
	if r.windowOpen && r.windowEnds.Before(ends) {
		return
	}
	r.windowOpen = true
	r.windowEnds = ends
}

// windowDone reports whether the one-lease-lifetime window the engine's
// first answer opened has run out.
func (r *jobRun) windowDone() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.windowOpen && !r.windowEnds.IsZero() && !r.now().Before(r.windowEnds)
}

// saveTranscript uploads the run's whole event stream — stdout's events
// and the stderr that rode the same pipeline — as the job's transcript
// artifact (§9).
func (r *jobRun) saveTranscript(ctx context.Context) error {
	r.mu.Lock()
	data := append([]byte(nil), r.transcript...)
	r.mu.Unlock()
	if len(data) == 0 {
		return nil
	}
	return r.saveRecord(ctx, "transcript", fmt.Sprintf("job-%d-transcript.jsonl", r.grant.JobID), data)
}

// saveRecord uploads one run record to the engine as an artifact (§9)
// and keeps a copy under the runner's state directory, where a run's
// own output stays reachable whatever the engine does. A record over
// the artifact cap is compacted — head and tail, the middle dropped —
// before it is written or uploaded, so a runaway stream costs its
// middle, not its record. The upload is fenced like the completion it
// precedes and idempotent by content, so a retry costs nothing.
func (r *jobRun) saveRecord(ctx context.Context, kind, name string, data []byte) error {
	data = compactTranscript(data, r.uploadCap())
	dir := filepath.Join(r.cfg.StateDir, "records")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll and WriteFile keep the mode of what already exists, so a
	// directory or record an older runner made open is narrowed here.
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	ans, _, err := r.client.UploadArtifact(ctx, r.grant.JobID, r.grant.LeaseID, kind, data)
	if err != nil {
		return err
	}
	switch ans {
	case engine.AnsOK, engine.AnsAlready:
		return nil
	default:
		return fmt.Errorf("the engine answered %s", ans)
	}
}

// noWorkerError marks a failure to build or start the worker command:
// the run never happened, so there is no exit to interpret.
type noWorkerError struct{ err error }

func (e *noWorkerError) Error() string { return e.err.Error() }

func (e *noWorkerError) Unwrap() error { return e.err }

func sumUsage(events []adapter.Event) *adapter.Usage {
	var total *adapter.Usage
	for _, ev := range events {
		if ev.Usage == nil {
			continue
		}
		if total == nil {
			total = &adapter.Usage{}
		}
		total.Add(ev.Usage)
	}
	return total
}
