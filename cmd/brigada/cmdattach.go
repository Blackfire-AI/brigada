package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/codex"
	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/adapter/qwencode"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runner"
)

// runAttach is the client's attach (§4.2 item 1): the user's own chat
// with the foreman, and what a bare `brigada` runs. The project is the
// one the working directory's chosen git remote names — the way every caller
// names a project by its repo URL (§12.1) — the attach takes the
// foreman's key (waiting out a live turn, or cancelling it with
// --force), and the attached session runs on the terminal until the
// harness exits, when the hold is released with the session id the
// chat ended on.
func runAttach(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("attach",
		"brigada attach [--force] [--no-start] [--model <model>] [--effort <level>]",
		"Attach to this repository’s foreman and chat.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	force := fs.Bool("force", false, "cancel a live foreman turn rather than wait for it to finish")
	noStart := fs.Bool("no-start", false, "do not start the engine on demand; fail when none is running")
	model := fs.String("model", "", "model for this chat only, instead of the project's foreman model")
	effort := fs.String("effort", "", "reasoning effort for this chat only, instead of the project's foreman effort; opencode may not keep it")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "attach takes no positional arguments, got %q", extra)
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(stderr, fmt.Errorf("find the working directory: %w", err))
	}
	repo, err := gitOriginURL(dir)
	if err != nil {
		// The directory maps to no project: say which projects there are,
		// when a running engine can be asked (it is never started for this).
		if rt, code := resolveRuntime(common, io.Discard); code == 0 {
			if client, code := connect(ctx, rt, "client", true, io.Discard); code == 0 {
				if hint := knownProjectsHint(ctx, client); hint != "" {
					err = fmt.Errorf("%w; %s", err, hint)
				}
			}
		}
		return fail(stderr, err)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	client, code := connect(ctx, rt, "client", *noStart, stderr)
	if code != 0 {
		return code
	}
	// The project and its foreman, resolved before the key is taken: a
	// directory that is no project's repo, or a project with no foreman,
	// is the caller's own situation, named plainly before anything is
	// held (§4.1).
	setting, err := client.ProjectForeman(ctx, repo)
	if err != nil {
		if isNotFound(err) {
			msg := fmt.Sprintf(
				"no project for repo %s (the origin of %s); choose its foreman first: brigada project foreman --repo %s --harness <harness> --model <model>",
				repo, dir, repo)
			if hint := knownProjectsHint(ctx, client); hint != "" {
				msg += "; " + hint
			}
			return fail(stderr, errors.New(msg))
		}
		return fail(stderr, err)
	}
	if setting.Harness == "" || setting.Model == "" {
		return fail(stderr, fmt.Errorf(
			"the project of %s has no foreman; choose one: brigada project foreman --repo %s --harness <harness> --model <model>",
			repo, repo))
	}
	// The overrides are this chat's alone: the session is the same, and
	// the next headless turn runs on the project's own setting again,
	// except on opencode when the foreman names no model, where the
	// session stays on the chat's model.
	if err := adapter.ValidateEffort(setting.Harness, *effort); err != nil {
		return usagef(stderr, "%v", err)
	}
	res, code := attachWithWait(ctx, client, repo, *force, stdout, stderr)
	if code != 0 {
		return code
	}
	if *model != "" {
		res.Model = *model
	}
	if *effort != "" {
		res.Effort = *effort
	}
	return runAttachedSession(ctx, rt, client, setting.ProjectID, res, stdout, stderr)
}

// attachBusyRetry is how long the client waits between attach attempts
// while the foreman runs a headless turn (§4.2 item 1): often enough to
// notice a finished turn without pestering the engine. A var so the
// tests can shorten it.
var attachBusyRetry = 3 * time.Second

// attachWithWait takes the foreman's key (§4.2 item 1), waiting out a
// live turn: the client says the foreman is busy and retries until the
// turn frees the key. A second live attach is not waited out — another
// terminal holds the session, and only its user ends that.
func attachWithWait(ctx context.Context, client *api.Client, repo string, force bool, stdout, stderr io.Writer) (api.AttachResult, int) {
	for {
		res, err := client.Attach(ctx, repo, force)
		if err != nil {
			return res, fail(stderr, err)
		}
		if res.Answer != engine.AnsBusy {
			return res, 0
		}
		if res.JobID != 0 {
			fmt.Fprintf(stdout, "the foreman is busy with a turn (job %d); waiting…\n", res.JobID)
			select {
			case <-ctx.Done():
				return res, fail(stderr, fmt.Errorf("attach interrupted while job %d held the foreman; retry when it ends, or --force", res.JobID))
			case <-time.After(attachBusyRetry):
			}
			continue
		}
		return res, fail(stderr, fmt.Errorf(
			"the foreman is already attached elsewhere (attach hold %d is live); one attached chat at a time",
			res.HoldID))
	}
}

// adapterForAttach names the adapter that drives a foreman harness's
// CLI for an attached chat (§4.2 item 1). A var so the tests can offer
// the fake adapter; the shipped set is the harnesses whose CLIs
// brigada drives.
var adapterForAttach = defaultAdapterForAttach

// defaultAdapterForAttach is the shipped set: the harnesses the client
// can drive, each of which still has to implement adapter.Interactive
// to carry an attached chat.
func defaultAdapterForAttach(harness string) (adapter.Adapter, bool) {
	switch harness {
	case "claude":
		return &claude.Adapter{}, true
	case "codex":
		// Codex drives an interactive attach and is in
		// ResumeCapableHarnesses: its exec path carries the foreman's §12.2
		// MCP bridge through -c.
		return &codex.Adapter{}, true
	case "kimi":
		return &kimi.Adapter{}, true
	case "opencode":
		// The foreman's turn carries the bridge and its scope through
		// OPENCODE_CONFIG_CONTENT, merged after the user's own config
		// content, and the chat continues the session by id; the
		// write-back rides the adapter's SessionWriteback.
		return &opencode.Adapter{}, true
	case "qwen-code":
		// The foreman's turn carries the bridge through --mcp-config, and
		// the TUI forks the resumed session onto the client's minted id,
		// as claude's does: no write-back to settle.
		return &qwencode.Adapter{}, true
	}
	return nil, false
}

// attachSession is what one attached foreman chat needs beyond the
// machinery every chat shares (§4.2 item 1): where the harness runs,
// whose token the MCP config carries and which routes heartbeat and
// release the hold.
type attachSession struct {
	harness, model, effort, prompt string
	// freshPrompt is the opening prompt with the digest, used when the CLI
	// refuses the resume; "" keeps the first prompt on the fresh fallback.
	freshPrompt string
	sessionID   string // the session to resume; "" starts fresh
	holdID      int64
	token       string
	// subject names who the user is attached to, for the errors.
	subject string
	// banner is the line printed when the chat starts.
	banner func(sessionID string) string
	// switchHint says how to change the harness when it cannot be attached to.
	switchHint string
	// prepare makes the directory the harness runs in — the one rule its
	// headless turns share, so the chat is the same session — and returns
	// the prompt the chat opens with.
	prepare func(ctx context.Context, stateDir string) (workdir, prompt string, err error)
	beat    func(ctx context.Context, hold int64) (engine.Answer, error)
	release func(ctx context.Context, hold int64, sessionID string, end engine.ChatEnd) (engine.Released, error)
	// releaseUnstarted ends a hold whose CLI never started a chat, so the
	// events it took return to pending and the session row stays put.
	releaseUnstarted func(ctx context.Context, hold int64) (engine.Answer, error)
}

// runAttachedSession runs the attached chat with the foreman (§4.2 item
// 1): see runAttachSession.
func runAttachedSession(ctx context.Context, rt *runtime, client *api.Client, project int64, res api.AttachResult, stdout, stderr io.Writer) int {
	return runAttachSession(ctx, attachSession{
		harness: res.Harness, model: res.Model, effort: res.Effort, prompt: res.Prompt,
		sessionID: res.SessionID, holdID: res.HoldID, token: res.ForemanToken,
		freshPrompt: res.FreshPrompt,
		subject:     "the foreman",
		switchHint:  "switch the foreman to a harness that does (brigada project foreman)",
		banner: func(sid string) string {
			return fmt.Sprintf("attached to the foreman of project %d (hold %d, session %s)", project, res.HoldID, sid)
		},
		prepare: func(ctx context.Context, stateDir string) (string, string, error) {
			// The same reading checkout the runner's foreman turns use (§4):
			// the harness keys its sessions by working directory, so the attach
			// must run exactly there to be the same session — the one rule
			// ForemanScratchDir and PrepareForemanCheckout share. The checkout
			// is also what makes the chat feel like the user's own: the repo's
			// CLAUDE.md, .claude/ and project memory load as in any clone
			// (opencode's adapter keeps them out).
			scratch, err := runner.ForemanScratchDir(stateDir, project)
			if err != nil {
				return "", "", fmt.Errorf("make the foreman's scratch directory: %w", err)
			}
			checkout, err := runner.PrepareForemanCheckout(ctx, scratch, res.RepoURL, res.LandTarget, res.DefaultBranch, nil)
			if err != nil {
				return "", "", fmt.Errorf("prepare the foreman checkout: %w", err)
			}
			// The checkout just fetched the default branch: report tasks landed
			// outside the land job (§7.1) before the foreman reads status, so it
			// can tell "already merged" from "waiting to merge". A failed report
			// is a warning, never an attach failure.
			if err := runner.ReportLanded(ctx, client, res.RepoURL, checkout.Branch, checkout); err != nil {
				fmt.Fprintf(stderr, "brigada: warning: report landed tasks: %v\n", err)
			}
			return checkout.Path, foreman.WithCheckout(res.Prompt, checkout), nil
		},
		beat:             client.AttachHeartbeat,
		release:          client.ReleaseAttach,
		releaseUnstarted: client.ReleaseUnstartedAttach,
	}, rt, stdout, stderr)
}

// runAttachSession runs the attached chat itself (§4.2 item 1): the
// MCP config written for the hold's token, the new session id the
// client generates so it knows what to write back, the harness
// interactive on the terminal's own streams with the terminal's
// interrupts forwarded to it, the hold heartbeated while the chat
// lives, and — whatever ends it — the config deleted and the hold
// released with the id the chat ended on.
func runAttachSession(ctx context.Context, s attachSession, rt *runtime, stdout, stderr io.Writer) int {
	// A failure from here on holds a hold the client cannot use: it is
	// released on the way out as never started — the events it took go
	// back to pending and the session id stays as it was — so the chat's
	// key is not left held by a client that never chatted (§4.2 item 1).
	abandon := func(err error) int {
		releaseUnstartedAttach(ctx, s.releaseUnstarted, s.holdID, stderr)
		return fail(stderr, err)
	}
	// The chat runs in the foreman's checkout, not the caller's
	// directory: make the state directory absolute, as start
	// does, so the scratch, the MCP config and the socket inside it are
	// found from the chat's own directory.
	var err error
	rt.stateDir, err = filepath.Abs(rt.stateDir)
	if err != nil {
		return abandon(err)
	}
	rt.paths = lifecycle.PathsOf(rt.stateDir)
	ad, ok := adapterForAttach(s.harness)
	if !ok {
		return abandon(fmt.Errorf("no adapter on this machine drives the %s CLI %s runs on; %s's harness must be one brigada can run", s.harness, s.subject, s.subject))
	}
	inter, ok := ad.(adapter.Interactive)
	if !ok {
		return abandon(fmt.Errorf("the %s CLI cannot be attached to: it offers no interactive session to resume; %s", s.harness, s.switchHint))
	}
	env, err := configuredEnv(rt, s.harness)
	if err != nil {
		return abandon(err)
	}
	stateDir := runnerStateDir(rt)
	workdir, prompt, err := s.prepare(ctx, stateDir)
	if err != nil {
		return abandon(err)
	}
	// The MCP config for the hold's token (§12.2): the bridge is this
	// own binary, the token reaches the file and the bridge alone, and
	// the file dies with the attach, however the attach ends.
	config, err := runner.WriteMCPConfig(stateDir, rt.paths.Socket, s.token)
	if err != nil {
		return abandon(fmt.Errorf("write the attach's MCP config: %w", err))
	}
	removeConfig := func() {
		if err := runner.RemoveMCPConfig(config); err != nil {
			fmt.Fprintf(stderr, "brigada: warning: remove the attach's MCP config %s: %v (the token it holds dies with the hold)\n", config, err)
		}
	}
	defer removeConfig()
	newSessionID, err := newSessionID()
	if err != nil {
		return abandon(fmt.Errorf("generate the new session id: %w", err))
	}
	job := adapter.Job{
		Prompt: prompt, Model: s.model, Effort: s.effort, MCPConfig: config,
		StatusLine: statusLineCommand(rt), Env: env,
	}
	// The id the release writes back (§4.2 item 1): the client's minted
	// one, unless the adapter's CLI keeps its own session id — opencode
	// continues the id it resumed, and a fresh chat's id is discovered
	// from the CLI's own session list once the chat ends — in which case
	// the chat's own id is what the next headless turn must resume. The
	// settlement runs again after the CLI exits, for a chat that started
	// fresh names its id only then.
	releaseID := newSessionID
	// unnamed is why the chat's own session id could not be had; it is
	// said after the release, which may keep the session instead.
	var unnamed error
	settleWriteback := func(resume string, started time.Time) string {
		wb, ok := ad.(adapter.SessionWriteback)
		if !ok {
			return newSessionID
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		id, err := wb.WritebackSessionID(wctx, workdir, resume, started, env)
		if unnamed = err; err != nil {
			return newSessionID
		}
		return id
	}
	if s.sessionID != "" {
		releaseID = settleWriteback(s.sessionID, time.Time{})
	}
	// build makes the harness command resuming the given session, or
	// starting fresh for "". The terminal's own streams, not the
	// command's writers: the attached session is the user's, and in
	// production the two are the same thing — the attach just never
	// routes the harness through a buffer that could hold its output
	// back. The one exception is a resume's stderr, copied to a small
	// tail as well: it is where the CLI says it does not know the
	// session, which the attach then starts fresh instead.
	resumed := s.sessionID
	chatRan := false
	build := func(resume, prompt string) (*exec.Cmd, *tailBuffer, error) {
		j := job
		j.Prompt = prompt
		cmd, err := inter.AttachCommand(j, workdir, resume, newSessionID)
		if err != nil {
			return nil, nil, err
		}
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		var tail *tailBuffer
		if resume != "" {
			tail = &tailBuffer{}
			cmd.Stderr = io.MultiWriter(os.Stderr, tail)
		}
		return cmd, tail, nil
	}
	cmd, tail, err := build(s.sessionID, prompt)
	if err != nil {
		return abandon(fmt.Errorf("build the %s session: %w", s.harness, err))
	}
	// As the runner does before a headless CLI (§5.2 "The prompt's
	// size"): a command whose prompt argument the system refuses starts
	// nothing — the config dies and the hold is released on the way out.
	if err := runner.CheckArgs(cmd.Args); err != nil {
		return abandon(attachStartError("start the "+s.harness+" session", s.harness, s.model, err))
	}
	// startFresh replaces a resume of a session the CLI does not know,
	// whether it was asked beforehand or refused the resume.
	startFresh := func() (*exec.Cmd, *tailBuffer, error) {
		// The CLI does not know the session the key recorded (its own
		// files lost, or made in another working directory): the
		// resume was a saving, not a requirement, so the chat starts a
		// fresh session, and the release writes its id back as usual.
		fmt.Fprintf(stderr, "brigada: the %s CLI does not know %s's last session (%s); starting a fresh one\n", s.harness, s.subject, s.sessionID)
		resumed = ""
		freshPrompt := prompt
		if s.freshPrompt != "" {
			freshPrompt = s.freshPrompt
			if note, ok := strings.CutPrefix(prompt, s.prompt); ok {
				freshPrompt += note
			}
		}
		return build("", freshPrompt)
	}
	// A CLI that opens an empty session under an unknown id is asked first.
	if c, ok := ad.(adapter.SessionChecker); ok && s.sessionID != "" && c.SessionGone(ctx, cmd, s.sessionID) {
		if cmd, tail, err = startFresh(); err == nil {
			err = runner.CheckArgs(cmd.Args)
		}
		if err != nil {
			return abandon(attachStartError("start a fresh "+s.harness+" session", s.harness, s.model, err))
		}
		releaseID = newSessionID
	}
	// The interrupt trap is armed before the harness starts, so no
	// signal can slip past it: from here to the harness's exit, the
	// terminal's SIGINT and SIGTERM are this session's to forward.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	fmt.Fprintln(stdout, s.banner(releaseID))
	if noter, ok := ad.(adapter.EffortNoter); ok {
		if note := noter.EffortNote(cmd, job, resumed); note != "" {
			fmt.Fprintln(stderr, "brigada: "+note)
		}
	}
	if err := cmd.Start(); err != nil {
		return abandon(attachStartError("start the "+s.harness+" session", s.harness, s.model, runner.StartError(cmd, err)))
	}
	started := time.Now()
	chatRan = true
	var end engine.ChatEnd
	// Whatever ends the session from here — a clean exit, a crash, a
	// signal — the config dies with it and the hold is released with the
	// id the chat ended on: the client's minted one (claude forks the
	// resumed session onto it), or the CLI's own the adapter names
	// (SessionWriteback), settled below before this defer runs. A resume
	// whose fresh fallback never started ran no chat, so its release is
	// the unstarted one.
	defer func() {
		if !chatRan {
			warnUnnamed(s.harness, unnamed, stderr)
			releaseUnstartedAttach(ctx, s.releaseUnstarted, s.holdID, stderr)
			return
		}
		releaseAttach(ctx, s, releaseID, end, unnamed, stderr)
	}()

	// The session's own context is the terminal's with the interrupts
	// taken out (main wraps them in signal.NotifyContext, so a Ctrl-C
	// cancels it): the chat does not end when the terminal interrupts
	// the harness — that is the user speaking to it — so neither the
	// beats nor anything else below rides the canceled context. The
	// release above already stands on its own the same way.
	sessionCtx := context.WithoutCancel(ctx)
	beatCtx, stopBeats := context.WithCancel(sessionCtx)
	beatsDone := make(chan struct{})
	go func() {
		defer close(beatsDone)
		attachHeartbeats(beatCtx, s.beat, s.holdID, stderr)
	}()
	// The terminal's interrupts go to the harness, exactly as received
	// and nothing else: a Ctrl-C is the user speaking to the foreman's
	// CLI (opencode's `mini` exits on an outside SIGINT, but only warns at
	// a first typed Ctrl-C) — and the client stays alive to release the hold,
	// however many interrupts the chat takes. Deriving any part of this from
	// ctx.Done would turn every Ctrl-C into a SIGTERM behind the
	// forwarded SIGINT's back; the goroutine therefore ends with the
	// session alone.
	forwardDone := make(chan struct{})
	stopForward := sync.OnceFunc(func() { close(forwardDone) })
	var current atomic.Pointer[exec.Cmd]
	current.Store(cmd)
	go func() {
		for {
			select {
			case sig := <-sigs:
				if c := current.Load(); c != nil && c.Process != nil {
					_ = c.Process.Signal(sig)
				}
			case <-forwardDone:
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	if waitErr != nil && tail != nil && resumeRejected(ad, tail.String()) {
		// The resume ran no chat: unless the fresh CLI starts below, the
		// release is the unstarted one.
		chatRan = false
		fresh, _, err := startFresh()
		if err == nil {
			// The fresh session's prompt carries the digest when the engine
			// sent one (an attach with a stored session; an older engine's
			// keeps the first prompt), so it is longer than the
			// resume's and measured on its own.
			err = startAttachedCLI(fresh)
		}
		if err != nil {
			waitErr = attachStartError("start a fresh "+s.harness+" session", s.harness, s.model, err)
		} else {
			started = time.Now()
			chatRan = true
			current.Store(fresh)
			waitErr = fresh.Wait()
		}
	}
	// A fresh chat on a CLI that keeps its own session ids names its
	// session only now, after the CLI exited; a resumed one settles the
	// same id again. This is the releaseID the deferred release above
	// writes back, whatever ended the chat.
	if chatRan {
		end = engine.ChatEnd{Failed: cliFailed(waitErr), Ran: time.Since(started)}
		releaseID = settleWriteback(resumed, started)
		if prover, ok := ad.(adapter.ChatProver); ok {
			end.Proof = prover.ChatProof(current.Load(), resumed)
		}
		// A new chat of a CLI that keeps its own session ids is proved by
		// the CLI's session list.
		if _, ok := ad.(adapter.SessionWriteback); ok && resumed == "" {
			switch {
			case errors.Is(unnamed, adapter.ErrNothingWasSent):
				end.Proof = adapter.ProofNone
			case unnamed != nil:
				end.Proof = adapter.ProofTool
			default:
				end.Proof = adapter.ProofQuick
			}
		}
	}
	stopForward()
	stopBeats()
	<-beatsDone
	if waitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) && ee.ExitCode() >= 0 {
		return ee.ExitCode()
	}
	if errors.As(waitErr, &ee) {
		// The harness died of a signal — the forwarding above, or the
		// terminal's own — which is a detach, not a failure to report.
		return 0
	}
	return fail(stderr, waitErr)
}

// configuredEnv resolves the env.<harness>.<VAR> references of the attached
// harness (§5.1) into "VAR=value" entries. A relative file: path is read
// from the state directory, where the runner resolves it.
func configuredEnv(rt *runtime, harness string) ([]string, error) {
	refs := maps.Clone(rt.file.Env[harness])
	for name, ref := range refs {
		if path, ok := strings.CutPrefix(ref, "file:"); ok && !filepath.IsAbs(path) {
			// Not filepath.Join: it would resolve ".." before any symlink.
			refs[name] = "file:" + absPath(rt.stateDir) + string(filepath.Separator) + path
		}
	}
	env, err := lifecycle.ResolveHarnessEnv(map[string]map[string]string{harness: refs}, []string{harness}, nil)
	return env[harness], err
}

// cliFailed reports whether the CLI's Wait tells of an error: a death by
// a signal, and the exits 130 and 143 a CLI that catches SIGINT or
// SIGTERM reports it with, are the user ending the chat.
func cliFailed(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err != nil
	}
	code := ee.ExitCode()
	return code >= 0 && code != 130 && code != 143
}

// startAttachedCLI measures cmd before it starts it, sorting a failed
// start with runner.StartError (§5.2 "The prompt's size").
func startAttachedCLI(cmd *exec.Cmd) error {
	if err := runner.CheckArgs(cmd.Args); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return runner.StartError(cmd, err)
	}
	return nil
}

// attachStartError gives a failed start its text: a command too big for
// the system (checked beforehand or refused with E2BIG) gets the
// prompt-too-big text naming the size, the harness and the model, never
// a piece of the prompt; any other failure keeps its own text.
func attachStartError(start, harness, model string, err error) error {
	var big *runner.CommandTooBigError
	if errors.As(err, &big) {
		return errors.New(runner.PromptTooBigText(start, harness, model, big))
	}
	return fmt.Errorf("%s: %w", start, err)
}

// tailBuffer keeps the last bytes written to it: the end of a resumed
// session's stderr, where a CLI that does not know the session says so.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

// tailKept bounds what a tailBuffer keeps.
const tailKept = 8 << 10

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailKept {
		t.buf = t.buf[len(t.buf)-tailKept:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// resumeRejected reports whether the CLI's stderr says it does not know
// the session it was asked to resume: any line the adapter sorts as a
// resume failure (the claude CLI's "No conversation found" class).
func resumeRejected(ad adapter.Adapter, stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		if ev, ok := ad.ParseErrEvent([]byte(line)); ok && ev.ErrorKind == adapter.ErrResumeFailed {
			return true
		}
	}
	return false
}

// attachBeatEvery is how often the client heartbeats its attach hold
// (§4.2 item 1): a third of the hold's life, so a lost beat never
// lapses it.
var attachBeatEvery = 30 * time.Second

// attachBeatFailuresBeforeWarn is how many consecutive heartbeats may
// fail to reach the engine before the client says so (§4.2 item 1):
// three misses ≈ the hold's whole TTL, which is the moment the hold
// starts lapsing rather than blinking.
const attachBeatFailuresBeforeWarn = 3

// attachHeartbeats extends the attach hold while the chat lives (§4.2
// item 1). A transport failure is retried by the next beat — the socket
// blinks — but a streak of them is the engine being gone, and after
// enough of one the user hears it: the hold is on its own now, and the
// foreman may be woken for a headless turn while the terminal still
// shows the session. A hold the engine no longer has says so at once
// and ends the beats.
func attachHeartbeats(ctx context.Context, beat func(context.Context, int64) (engine.Answer, error), holdID int64, stderr io.Writer) {
	ticker := time.NewTicker(attachBeatEvery)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		ans, err := beat(ctx, holdID)
		if err != nil {
			failures++
			if failures == attachBeatFailuresBeforeWarn {
				fmt.Fprintf(stderr, "brigada: warning: the engine has not answered the last %d heartbeats; the attach hold may lapse while you chat — the foreman could be woken headless under you\n", failures)
			}
			continue
		}
		failures = 0
		switch ans {
		case engine.AnsOK:
		case engine.AnsGone, engine.AnsExpired:
			fmt.Fprintf(stderr, "brigada: warning: the attach hold is gone; the foreman may be woken for a headless turn while you are still attached — detach when you can\n")
			return
		}
	}
}

// releaseAttach ends the attach hold (§4.2 item 1) with the session id
// the chat ended on, whatever ended it. The release outlives the
// canceled context it may ride in on — a Ctrl-C that ended the chat
// must not kill the write-back with it — and a failure is said aloud
// with what to do: the hold expires on its own, but the id it never
// wrote back means the next turn resumes an older conversation. An id
// the engine withheld is said too.
func releaseAttach(ctx context.Context, s attachSession, sessionID string, end engine.ChatEnd, unnamed error, stderr io.Writer) {
	release, holdID := s.release, s.holdID
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	res, err := release(rctx, holdID, sessionID, end)
	if !res.SessionKept {
		warnUnnamed(s.harness, unnamed, stderr)
	}
	sayKept(s, res, sessionID, end, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "brigada: releasing the attach hold %d failed: %v\n"+
			"the hold expires on its own within a few minutes; the session id %s was not written back, so the next turn resumes an older conversation\n",
			holdID, err, sessionID)
	}
	if res.NotStored {
		fmt.Fprintln(stderr, "brigada: this chat's conversation is not continued: the session was started over while the chat was open (a change of harness, or a rotation)")
	}
}

func warnUnnamed(harness string, err error, stderr io.Writer) {
	// A chat nothing was sent in has no session to name: sayKept's line
	// says what became of it.
	if err != nil && !errors.Is(err, adapter.ErrNothingWasSent) {
		fmt.Fprintf(stderr, "brigada: warning: the %s chat's session could not be named (%v); the release writes the minted id, which the CLI does not know, and the next turn starts a fresh session in place\n", harness, err)
	}
}

// sayKept says what the engine held back from a chat; an answer that held
// nothing back, or an older engine's, says nothing, and neither does a chat
// without an error that only kept the very session it resumed.
func sayKept(s attachSession, res engine.Released, sessionID string, end engine.ChatEnd, stderr io.Writer) {
	same := !end.Failed && s.sessionID != "" && sessionID == s.sessionID
	if res.Returned == 0 && (!res.SessionKept || same) {
		return
	}
	line := "brigada: the " + s.harness + " chat ended"
	if end.Failed {
		line += " with an error"
	}
	switch {
	case res.SessionKept || !end.Failed && end.Ran < engine.AttachQuickExitUnder:
		line += " before the foreman did anything in it"
	case !end.Failed:
		// A chat this long may have been answered in words alone.
		line += ", and it isn't known whether the foreman read the messages"
	}
	switch {
	case res.Returned == 1:
		line += ": the waiting message or event is kept, and the foreman may now handle it in a turn of its own"
	case res.Returned > 1:
		line += fmt.Sprintf(": the %d waiting messages and events are kept, and the foreman may now handle them in a turn of its own", res.Returned)
	}
	if res.SessionKept {
		line += "; its session stays as it was"
	}
	fmt.Fprintln(stderr, line)
}

// releaseUnstartedAttach ends the hold of an attach whose CLI never
// started a chat, on the same outliving timeout as releaseAttach.
func releaseUnstartedAttach(ctx context.Context, release func(context.Context, int64) (engine.Answer, error), holdID int64, stderr io.Writer) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if _, err := release(rctx, holdID); err != nil {
		fmt.Fprintf(stderr, "brigada: releasing the unstarted attach hold %d failed: %v\n"+
			"the hold expires on its own within a few minutes; the events it took stay delivered until then\n",
			holdID, err)
	}
}

// gitOriginURL reads the project's remote URL: origin when present, or
// the only remote otherwise. All client commands use this default.
func gitOriginURL(dir string) (string, error) {
	remotes, err := listGitRemotes(context.Background(), dir)
	if err != nil {
		return "", fmt.Errorf("the working directory %s has no origin URL to name its project by (%v); attach runs inside a project's repository", dir, err)
	}
	chosen, err := chooseGitRemote(remotes, "")
	if err != nil {
		if errors.Is(err, errChooseGitRemote) {
			return "", fmt.Errorf("the working directory %s has several remotes and none named origin; pass --repo to name its project", dir)
		}
		return "", fmt.Errorf("the working directory %s has no remote and no origin URL to name its project by; attach runs inside a project's repository", dir)
	}
	if len(chosen.urls) == 0 {
		if chosen.name == "origin" {
			return "", fmt.Errorf("the origin remote of %s carries no URL; attach names the project by the repo's origin URL", dir)
		}
		return "", fmt.Errorf("git remote %q of %s carries no URL", chosen.name, dir)
	}
	raw := chosen.urls[0]
	if selection, err := initOriginURL(context.Background(), raw); err == nil && selection.alias != "" {
		return selection.transport, nil
	}
	return raw, nil
}

// projectRemote names the git remote of dir that stands for the project
// with the given canonical identity: the remotes whose URL (after the
// SSH alias resolution gitOriginURL applies) canonicalizes to it, origin
// preferred among several. When none matches (the --repo escape for a
// mirror or a fork) it falls back to origin, else the only remote, else
// an error naming --repo.
func projectRemote(ctx context.Context, dir, identity string) (string, error) {
	remotes, err := listGitRemotes(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("find the project's git remote in %s: %w", dir, err)
	}
	if len(remotes) == 0 {
		return "", fmt.Errorf("%s has no git remote; pass --repo to name its project", dir)
	}
	matched := ""
	hasOrigin := false
	for _, r := range remotes {
		if r.name == "origin" {
			hasOrigin = true
		}
		for _, raw := range r.urls {
			if sel, err := initOriginURL(ctx, raw); err == nil && sel.alias != "" {
				raw = sel.transport
			}
			if c, err := engine.Canonicalize(raw); err == nil && c == identity {
				if matched == "" || r.name == "origin" {
					matched = r.name
				}
				break
			}
		}
	}
	switch {
	case matched != "":
		return matched, nil
	case hasOrigin:
		return "origin", nil
	case len(remotes) == 1:
		return remotes[0].name, nil
	}
	return "", fmt.Errorf("%s has several remotes, none named origin and none matching %s; pass --repo to name its project", dir, identity)
}

// newSessionID generates the harness session id for an attached chat
// (§4.2 item 1): a random UUID, minted by the client so it knows the
// id the chat forks onto — the CLI names it --session-id, and the
// release writes it back — without reading the CLI's own session
// files.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4, random
	b[8] = (b[8] & 0x3f) | 0x80 // the RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// statusLineCommand is the shell command the attached session's status
// bar runs (§10): this very binary's `status --line` on the attach's own
// state directory and config, so the bar reads the engine the foreman
// works with. The paths are made absolute first: the bar runs in the
// session's working directory, the foreman's checkout, not where the
// attach was started. Empty — no status bar — when the binary cannot
// name its own path.
func statusLineCommand(rt *runtime) string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	parts := []string{shellQuote(exe), "status", "--line", "--state-dir", shellQuote(absPath(rt.stateDir))}
	if rt.configPath != "" {
		parts = append(parts, "--config", shellQuote(absPath(rt.configPath)))
	}
	return strings.Join(parts, " ")
}

// absPath is p made absolute against the current directory, or p itself
// when the current directory cannot be read.
func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// shellQuote quotes s for a POSIX shell: single quotes around it, each
// single quote inside closed, escaped and reopened.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
