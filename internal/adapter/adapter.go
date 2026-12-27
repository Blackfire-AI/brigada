package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Adapter is what one CLI adapter provides (design §5.2): it builds the
// headless command for a job, parses the CLI's event stream into
// progress events, and finds the final message and the session id in
// what the CLI printed. An adapter never modifies the CLI and never
// holds credentials itself.
type Adapter interface {
	// Name is the adapter's identifier, one per CLI ("claude", "kimi",
	// "fake"): the name a runner's advertisement pairs it with (§5.1)
	// and the agents table keys on (§11). Production names are listed in
	// HarnessNames.
	Name() string

	// Command builds the headless command for job, to run in workdir.
	// resumeSessionID is empty for a fresh run; otherwise the command
	// resumes that harness session with its context kept (§5.3).
	//
	// The environment is the adapter's to build, under one policy: a
	// headless command runs on what brigada gives the job plus the
	// user's sign-in. The user's personal configuration — plugins,
	// hooks, instruction and memory files, settings — must not reach
	// it, so the adapter points the CLI's configuration-directory
	// variable at a directory brigada owns (internal/adapter/harnesshome)
	// or passes the CLI's own switches so that none of it loads (§5.2).
	// An adapter whose CLI it cannot isolate that way refuses every job
	// with a *SettingError before any process starts, because an
	// unisolated job never runs (the dsh adapter, until a verified
	// mechanism exists). The one exception is claude on macOS with no
	// CLAUDE_CODE_OAUTH_TOKEN: its Keychain sign-in is keyed to the
	// configuration directory, so such a headless claude job keeps the
	// user's own directory and loads the user's claude settings, plugins,
	// hooks and instructions, under the same flags as elsewhere. The
	// adapter must not add brigada's own secrets to the environment. The
	// runner enforces the line from its side:
	// whatever variables its git credentials ride (Config.GitEnv) are
	// stripped from the command's environment before it starts, whether
	// the adapter put them there or they came from the ambient set.
	Command(job Job, workdir, resumeSessionID string) (*exec.Cmd, error)

	// ParseEvent parses one line of the CLI's JSON event stream. false
	// means the line is not an event the runner tracks — a banner, a
	// blank line, anything the CLI prints that is not one of its
	// events. Only the CLI's own error event is an error: a stray line
	// on its stdout must not fail an otherwise good run.
	ParseEvent(line []byte) (Event, bool)

	// ParseErrEvent parses one line of the CLI's stderr, which rides
	// the same event pipeline as stdout: some failures print only there
	// — a resume-not-found before any JSON, a limit or an auth message
	// — and must become error events all the same. false means the line
	// carries nothing to act on, like a progress note or a warning.
	ParseErrEvent(line []byte) (Event, bool)

	// ResultText returns the worker's final message from the events it
	// parsed: the text the result contract (§5.4) is read from.
	ResultText(events []Event) string

	// ProbeCommand builds the cheap probe of the CLI for the
	// broken-agent recovery (§8 "Health"): a command bound to ctx — a
	// version or status check — that exits 0 when the CLI answers. The
	// runner runs it against an agent broken by repeated failures with a
	// short deadline; a passing probe clears the agent, a failing one
	// backs the next probe off. The command is built with ctx so the
	// deadline kills it: a hung CLI reads as a failing probe, never a
	// stuck runner.
	ProbeCommand(ctx context.Context) *exec.Cmd
}

// SettingError is Command's or MergeHarnessEnv's refusal of a setting of
// the user's that the harness cannot use, or of a harness brigada cannot
// run as it must: no process is started, and the runner reports the kind
// ErrSetting. Var names the setting the harness cannot use: the
// environment variable whose value it is, or harness=<name> when the
// harness itself is one brigada cannot run as it must. Text is the words
// for the user: the way back first — correcting the value can take a
// restart of the reading process — then what is wrong with it. Text never
// holds the variable's value, which may contain a key.
type SettingError struct{ Var, Text string }

func (e *SettingError) Error() string { return "unusable setting " + e.Var + ": " + e.Text }

// Job is what an adapter needs to build one headless run (§5.2): the
// composed prompt and the model to run on. The prompt is the engine's
// product — a fixed, versioned template plus verbatim data (§1.4) — and
// the adapter passes it through untouched.
type Job struct {
	Prompt string
	Model  string
	// Review marks a review job. It takes the same permission= pass-through
	// as a worker, and no adapter varies its command by it.
	Review bool
	// Effort is the reasoning-effort level for the run, one of the harness's
	// accepted levels (ValidateEffort); empty adds nothing. An adapter whose
	// CLI has no effort control refuses a non-empty one.
	Effort string
	// MCPConfig names the harness's MCP config for the run: a config
	// file's path, offered to the CLI through its own flag. It is where
	// the `brigada mcp` bridge (§12.2) will hand the foreman's harness
	// brigada's tool server; empty — every job today — adds nothing.
	MCPConfig string
	// ReadDirs names absolute directories outside the worktree the
	// worker must be able to read but never write: the extra
	// repositories' checkouts (§5.8). The adapter opens them to the
	// worker as its CLI allows, and the checkouts' read-only files
	// refuse writes all the same; codex's and dsh's sandboxes already
	// allow reads outside the workspace, and kimi has no directory
	// flag, so those adapters ignore it. Empty adds nothing.
	ReadDirs []string
	// Permission is the agent's resolved permission= value (§5.2), the
	// harness's own permission mode, handed over as the grant carried it
	// for a worker and a reviewer alike, brigada setting no scope of its
	// own; a foreman turn carries none. The adapter passes it to its CLI as that
	// CLI's permission flag or argument; empty adds nothing.
	Permission string
	// ToolGrants are the task's per-task tool grants (§6.1), the Claude
	// Code permission patterns its worker is granted; empty when the task
	// grants none. A claude adapter whose permission is a pattern list
	// appends them to its allowlist; every other scope and harness leaves
	// them inert.
	ToolGrants []string
	// Kind tells the session turns apart: JobForeman for a foreman turn
	// and the zero JobTask for a task's worker or review.
	Kind JobKind
	// StatusLine is a shell command whose one line of output an
	// interactive session shows in its status bar, re-run every few
	// seconds (§10): the attach sets it to `brigada status --line`, so
	// the user sees what the workers are doing while they chat with the
	// foreman. Only AttachCommand reads it, and an adapter whose CLI has
	// no status bar ignores it; empty adds nothing.
	StatusLine string
	// Env holds the machine config's env.<harness>.<VAR> settings of the
	// job's harness, resolved to "VAR=value" entries, which win over the
	// terminal's variables (§5.1). AttachCommand reads it, as for StatusLine;
	// a headless adapter that needs the final environment for a command-line
	// decision reads it too, and the runner applies it again afterwards.
	Env []string
}

// JobKind is what kind of run a Job is: a task's worker or review (the
// zero value) or a foreman turn.
type JobKind string

const (
	// JobTask is a task's worker or review job: the zero value.
	JobTask JobKind = ""
	// JobForeman is a foreman turn (§4).
	JobForeman JobKind = "foreman"
)

// Interactive is the optional adapter interface for the attach (§4.2
// item 1): an adapter whose CLI can carry an interactive terminal
// session — the user's own chat with the foreman, not a headless run —
// implements it beside Adapter. The client asserts it when it attaches
// and builds the command through it; a harness whose adapter does not
// implement it cannot be attached to, and the client says so rather
// than falling back to a headless run, which is no chat at all.
type Interactive interface {
	// AttachCommand builds the interactive command for job, to run in
	// workdir on the caller's terminal: the adapter wires none of the
	// process's streams — stdin is the user's, and the caller connects
	// it. The opening prompt (job.Prompt) reaches the CLI the way it
	// takes one interactively; the MCP config and the model ride as in
	// Command. resumeSessionID is the key's current harness session,
	// empty when the foreman has never run; newSessionID is the id the
	// client generated for the session this chat forks into — the CLI
	// names it itself, so the client knows what to write back on detach
	// (§4.2) without reading the CLI's own files.
	AttachCommand(job Job, workdir, resumeSessionID, newSessionID string) (*exec.Cmd, error)
}

// ChatProof says what proves that an attached chat took place; the engine
// gives each value its rule, and an empty or unknown one has none.
type ChatProof string

const (
	ProofBridge ChatProof = "bridge" // any request with the hold's token
	ProofQuick  ChatProof = "quick"  // more than whoami, or no quick exit
	ProofTool   ChatProof = "tool"   // more than whoami
	ProofNone   ChatProof = "none"   // nothing
)

// ErrNothingWasSent says that a chat which resumed nothing left no session
// it sent anything in.
var ErrNothingWasSent = errors.New("nothing was sent")

// SessionWriteback is the optional adapter interface for a CLI whose
// interactive resume keeps its own session id — one the client cannot
// mint for it the way claude's --session-id takes a caller's id: the
// release of the attach writes back the id this returns instead of the
// id the client minted. resumeSessionID is the id the chat resumed —
// returned unchanged, for the CLI continues under it — and "" means the
// chat started fresh, its id discovered from the CLI's own session list
// in workdir, which is why the caller runs this after the CLI exits, with
// the time the CLI that ran last started; a list with no session that chat
// sent anything in is ErrNothingWasSent. Any other
// error is the caller's to warn about and answer with the minted id,
// which the CLI does not know: its next headless turn then refuses the
// resume and starts fresh in place (§5.6).
type SessionWriteback interface {
	// WritebackSessionID names the session id an ended attach leaves the
	// key on, bound to ctx for the discovery a fresh chat needs. env is the
	// chat's Job.Env, for the calls the discovery makes to the CLI.
	WritebackSessionID(ctx context.Context, workdir, resumeSessionID string, started time.Time, env []string) (string, error)
}

// EffortNoter is the optional adapter interface for a CLI whose attached
// chat may not keep the job's effort.
type EffortNoter interface {
	// EffortNote says so in one line about cmd, as AttachCommand built it
	// for job and resumeSessionID; "" when there is nothing to say.
	EffortNote(cmd *exec.Cmd, job Job, resumeSessionID string) string
}

// CommandNoter is the optional adapter interface for a CLI whose built
// headless command drops something the job asked for without refusing to
// run. The runner only appends the note to result.Summary: it never fails
// the job and never changes the result's statuses or field set.
type CommandNoter interface {
	// CommandNote says so in one line about cmd, as Command built it for
	// job; "" when there is nothing to say. It is read once per command.
	CommandNote(cmd *exec.Cmd, job Job) string
}

// SessionChecker is the optional adapter interface for a CLI that opens an
// empty session under an id it does not know, rather than refuse it.
type SessionChecker interface {
	// SessionGone reports whether the CLI clearly answers that it has no
	// session sessionID, asked with the path, directory and environment of
	// cmd, the finished command that would resume it. False covers every
	// other answer and none: the caller resumes as it would without this.
	SessionGone(ctx context.Context, cmd *exec.Cmd, sessionID string) bool
}

// ChatProver is the optional adapter interface for a CLI that can name what
// proves that its attached chat took place.
type ChatProver interface {
	// ChatProof names it for cmd, as AttachCommand built it, and the
	// session it resumed; "" names none.
	ChatProof(cmd *exec.Cmd, resumeSessionID string) ChatProof
}

// HarnessEnvMerger is the optional adapter interface for a CLI whose
// command env carries a value of brigada's own that a variable the
// harness's configured env (env.<harness>.<VAR>, §5.1) also names must be
// merged into rather than replaced by — opencode's OPENCODE_CONFIG_CONTENT,
// which carries both a user's provider config and brigada's permission
// rules. The runner hands the configured variables to MergeHarnessEnv,
// with the job Command built the command for, in place of appending them;
// an adapter without it gets them appended, each over any earlier value.
// The runner shares one adapter across concurrent jobs, so the merge
// takes the run's scope from job, never from the adapter.
type HarnessEnvMerger interface {
	// MergeHarnessEnv returns env with add's "VAR=value" entries set
	// over it, for job. A nil env means the process environment.
	MergeHarnessEnv(job Job, env, add []string) ([]string, error)
}

// EventKind is the shape of one progress event (§5.6): what the runner
// tracks for heartbeats and, later, stall detection.
type EventKind string

const (
	// EvToolStart is a tool call beginning; one in flight suspends the
	// stall clock (§5.6).
	EvToolStart EventKind = "tool_start"
	// EvUsage reports counters without advancing the progress clock.
	EvUsage EventKind = "usage"
	// EvToolEnd is a tool call finishing.
	EvToolEnd EventKind = "tool_end"
	// EvMessage is an assistant message.
	EvMessage EventKind = "message"
	// EvSession carries the harness's own session id, written back on
	// complete so the next session-mode job resumes it (§4.2).
	EvSession EventKind = "session"
	// EvError is the CLI reporting a failure whose kind sorts what the
	// engine does with it (§8: quota, auth, the rest).
	EvError EventKind = "error"
	// EvWarning is a CLI notice that is not a failure: the run goes on,
	// and the runner does not take it for the run's error.
	EvWarning EventKind = "warning"
)

// ErrorKind sorts an error event: a quota limit hit (the quota scope, or
// one model line in it, cools and the job moves to another agent), an authentication failure (the
// agent is broken until a probe passes), a resume that could not happen
// (the session is gone or forked; §5.6 restarts fresh in place), and
// everything else.
type ErrorKind string

const (
	ErrLimit ErrorKind = "limit"
	ErrAuth  ErrorKind = "auth"
	// ErrBalance is the provider refusing payment — HTTP 402,
	// "Insufficient Balance": the account is out of money, not out of
	// window. No clock resolves it, only a top-up, so it cools like a
	// limit but to the long cap, and the user's agent reset (§8) lifts
	// it once the account is funded again.
	ErrBalance ErrorKind = "balance"
	// ErrResumeFailed is a resume that could not happen: the session the
	// command was told to resume is gone or its conversation cannot be
	// continued. What answers it is not another resume but a fresh run in
	// place, carrying the previous attempt's context in its prompt (§5.6) — a session cannot be rebuilt from its id alone.
	ErrResumeFailed ErrorKind = "resume_failed"
	ErrOther        ErrorKind = "other"
	// ErrInfra is the CLI failing to reach its provider at all: the
	// connection or the name lookup failed before the run produced
	// anything. The environment's failure, never the agent's: the job is
	// retried as a transient error and no health strike is charged.
	ErrInfra ErrorKind = "infra"
	// ErrModel is the provider rejecting the model itself: the account
	// has no access to it, or it does not exist (a 400
	// invalid_request_error). The agent cannot work until the user
	// fixes its model or the account, so it stays out like an auth break
	// and no probe clears it.
	ErrModel ErrorKind = "model"
	// ErrSetting is a setting of the user's that the harness cannot use
	// (SettingError), found before the CLI starts. The agent cannot work
	// until the user corrects it, so it stays out like a rejected model and
	// only the user's reset clears it. No CLI's stream reports it, and a
	// harness refused whole stays out like a refused setting.
	ErrSetting ErrorKind = "setting"
	// ErrCLITooOld is Claude Code refusing --tools: the CLI is older than
	// the flag and exited before a model ran. Like ErrSetting, only the
	// user's reset after updating the CLI clears the broken agent.
	ErrCLITooOld ErrorKind = "cli_too_old"
	// ErrEffortRejected is the CLI refusing the reasoning effort the job
	// asked for on this model — opencode's "Variant unavailable": the
	// model works, only not at that effort. The runner runs the job again
	// at once with no effort, the model's default, so the refusal costs
	// the task nothing; it never reaches the engine as its own kind.
	ErrEffortRejected ErrorKind = "effort_rejected"
	// ErrOutputLimit is a run cut off at its output token limit: the
	// model stopped for length, not for lack of work. It is not a quota
	// limit (ErrLimit) and cools no account; the runner raises it only
	// when the cut-off left the run without a result.
	ErrOutputLimit ErrorKind = "output_limit"
)

// modelRejectedRe matches a provider refusing the model by name: "The
// 'x' model is not supported when using Codex with a ChatGPT account",
// "The model `x` does not exist", "Model not found: x", "There's an
// issue with the selected model". The word "model" must come before the
// refusal on the same sentence, so a session or tool that is "not found"
// is not taken for it.
var modelRejectedRe = regexp.MustCompile(`(?i)\bmodels?\b[^.\n]{0,100}?(not exist|is not supported|not supported|not found|is unsupported|is not available)|invalid model|issue with the selected model`)

// IsModelRejectedText reports whether a failure's text says the provider
// rejected the model: unsupported for the account, or nonexistent.
func IsModelRejectedText(text string) bool {
	// "Model metadata for x not found" is a codex notice that the run
	// goes on past, not a refusal.
	if strings.Contains(strings.ToLower(text), "metadata") {
		return false
	}
	return modelRejectedRe.MatchString(text)
}

// infraPhrases are the words a CLI's connection or DNS failure carries,
// lowercase: what a network that is down or not yet up looks like.
var infraPhrases = []string{
	"cannot connect to api",
	"could not resolve host",
	"connection refused",
	"connection reset",
	"getaddrinfo",
}

// IsInfraText reports whether a failure's text names a connection or DNS
// failure. The words alone prove nothing about when they were said: the
// runner keeps the infra kind only for a run that produced no output
// before it.
func IsInfraText(text string) bool {
	lower := strings.ToLower(text)
	for _, p := range infraPhrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// resumesInNewDirHarnesses is the set of harnesses whose CLI works in the
// directory it is started in when it resumes a session that began in
// another one. A task that continues a dep (§6.1) has a directory of its
// own, so only these resume the dep's session. A harness joins after a run
// with the real CLI shows it, not after reading its docs.
var resumesInNewDirHarnesses = map[string]bool{"claude": true}

// ResumesInNewDir reports whether harness may resume a session in a
// directory other than the one the session began in.
func ResumesInNewDir(harness string) bool {
	return resumesInNewDirHarnesses[harness]
}

// ResumeCapableHarnesses is the set of harnesses a foreman may run on
// (design §4.1): the foreman's turns wake headless and resume the
// project's session, so choosing a foreman refuses a harness whose CLI
// cannot resume headless and carry the foreman's MCP bridge. This is
// the one place that set lives; the engine consults it at setup.
var ResumeCapableHarnesses = map[string]bool{
	"claude":   true, // the Claude Code CLI: `claude -p --resume <session>` (§5.2)
	"codex":    true, // Codex CLI: `codex exec resume <id>`; -c carries the foreman's MCP bridge
	"opencode": true, // OpenCode CLI: `opencode run --standalone -s <id>`
	// resumes headless (a 1.x without --standalone); the bridge rides
	// OPENCODE_CONFIG_CONTENT's mcp key, the attach the TUI's own
	// `--standalone -s <id>` (its session-id write-back through
	// SessionWriteback).
	"qwen-code": true, // Qwen Code CLI: `qwen -p --resume <id>` resumes headless;
	// the bridge rides --mcp-config with --strict-mcp-config, the attach the
	// TUI forked onto the client-minted id (--resume --fork-session
	// --session-id).
	"fake": true, // the scripted test adapter
	// kimi is absent although its CLI resumes headless (`kimi --session
	// <id>`): this set gates the foreman's harness, whose turns carry the
	// `brigada mcp` bridge (§12.2), and kimi has no MCP-config flag to
	// offer it — its adapter refuses such jobs outright. A foreman cannot
	// run on kimi until its CLI can carry the bridge.
	// dsh is absent because its adapter refuses every job until a verified
	// isolation mechanism exists, and no MCP-config flag is known to carry
	// the bridge besides.
}

// CredentialEnv names the environment variable a harness's credential
// comes from, or "" when the harness logs in some other way (a stored
// login, an OAuth session). A runner started without the variable cannot
// authenticate that harness, which the needs-you line for an auth break
// says.
func CredentialEnv(harness string) string {
	if harness == "dsh" {
		return "DEEPSEEK_API_KEY"
	}
	return ""
}

// ResumeCapable reports whether harness's CLI can resume a session
// headless (§4.1), which the foreman's harness must.
func ResumeCapable(harness string) bool {
	return ResumeCapableHarnesses[harness]
}

// Event is one parsed line of the CLI's event stream. Which fields
// carry data depends on Kind: tool calls fill Text (the tool name), a
// message fills Text, a session id fills SessionID, an error fills
// ErrorKind and Text.
type Event struct {
	Usage *Usage
	Kind  EventKind
	Time  time.Time // when the adapter parsed it; the runner's clock
	Text  string
	// Args is a tool call's arguments as the CLI's stream carried them,
	// empty for a CLI that prints none (or a kind that has none): with
	// Text it names the call, so the runner's loop watch (§5.6) tells
	// two calls of one tool apart.
	Args string
	// SessionID may accompany any kind when the CLI puts its id in
	// every envelope (including an error before a session-start event).
	SessionID string
	ErrorKind ErrorKind
	// LimitUntil is a limit error's reset time, RFC3339, when the CLI's
	// text carried one machine-readably; empty when unknown (§4.4).
	LimitUntil string
	// LimitModel is the model line named by the limit phrase itself, empty
	// for a session, weekly or general limit and for a spent balance.
	LimitModel string
	// Final marks an error event as the CLI's closing verdict on the run
	// (codex's turn.failed): it names the failure over any earlier error
	// event of the same stream.
	Final bool
	// OutputLimit rides a usage event whose model step ended at the
	// output token limit. A later usage event without it clears it, so
	// only the run's last step counts.
	OutputLimit *OutputLimit
	// Notice marks an error event that is only a warning while the
	// turn has not started (codex's startup notices): the runner, which
	// tracks each job's turn through TurnMarker, downgrades it to a
	// warning until then.
	Notice bool
	// RetryNote marks a mid-turn retry note (codex's "Reconnecting...
	// n/m"): a warning anywhere, kept so a run that dies after it
	// without naming a failure reports the note.
	RetryNote bool
}

// OutputLimit is the spend of a model step cut off at its output limit.
type OutputLimit struct {
	OutputTokens    int64
	ReasoningTokens int64
}

// TurnMarker is the optional adapter interface for a CLI whose stream
// opens the turn with a line of its own. The adapter itself is shared by
// concurrent jobs and keeps no stream state; the runner asks it of each
// stdout line and keeps the job's turn.
type TurnMarker interface {
	// StartsTurn reports whether the stdout line opens the turn.
	StartsTurn(line []byte) bool
}

// FailureExplainer is the optional adapter interface for a CLI that
// prints too little about a failed run and keeps the reason in files of
// its own. The runner asks it once the CLI has exited, of each error
// event parsed from that run, before anything judges the error.
type FailureExplainer interface {
	// ExplainFailure returns ev, or a better sorted one. A non-nil error
	// says why the reason could not be read: ev comes back unchanged and
	// the runner logs the error, so its text quotes nothing from the
	// CLI's files.
	ExplainFailure(run FailedRun, ev Event) (Event, error)
}

// FailedRun is the run a FailureExplainer looks into.
type FailedRun struct {
	// WorkDir is the folder the CLI ran in.
	WorkDir string
	// ResumeSessionID is the session the CLI was told to resume, empty
	// on a fresh run.
	ResumeSessionID string
	// Started is the wall-clock time just before the CLI started.
	Started time.Time
	// Env is the command's final environment.
	Env []string
}

// IsProgress reports whether the event is progress in the sense of
// §5.6: a tool call starting or ending, or a message. Sessions and
// errors are not progress.
func (e Event) IsProgress() bool {
	return e.Kind == EvToolStart || e.Kind == EvToolEnd || e.Kind == EvMessage
}

// ProgressEvents renders the last few progress events for a heartbeat:
// one line each, newest last, so the engine's record of a run names
// what the worker was doing, not just when.
func ProgressEvents(events []Event) []string {
	var out []string
	for _, e := range events {
		if !e.IsProgress() {
			continue
		}
		line := string(e.Kind)
		if e.Text != "" {
			line += " " + e.Text
		}
		out = append(out, line)
	}
	return out
}

// ToolArgs renders a tool call's arguments for an Event's Args: the
// raw JSON the CLI's stream carried, compacted so two identical calls
// read identical whatever whitespace the stream put between them.
// Empty input, or input that is not JSON, renders empty — no arguments
// identifiable, nothing to compare.
func ToolArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return ""
	}
	return buf.String()
}
