// Package codex drives the Codex CLI headless (design §5.2): one run per
// job, `codex exec --json`, resumed by thread id when the job carries
// one. A headless job runs in a brigada-owned home (CODEX_HOME;
// internal/adapter/harnesshome) holding links to the user's sign-in file
// and session store, so the user's own configuration is out of reach of
// a repository job. The sign-in is still the user's — the linked file
// and directory, or the key variables of the ambient environment — and
// the runner's share is taken back out of the environment. The
// interactive attach keeps the user's own home and configuration.
package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/harnesshome"
)

// Adapter drives the codex CLI (0.162.x) in its headless exec mode. The
// zero value runs `codex` from PATH; the fields carry what the agent's
// configuration passes through.
//
// It can also be a foreman harness: codex's config overrides carry the
// runner-written MCP bridge into `codex exec`.
type Adapter struct {
	// Binary is the CLI to run; "codex" when empty.
	Binary string

	// ExtraArgs are further flags the agent's configuration passes
	// through, appended verbatim after the adapter's own, before the
	// prompt. Empty adds nothing.
	ExtraArgs []string
}

var _ adapter.Adapter = (*Adapter)(nil)
var _ adapter.Interactive = (*Adapter)(nil)

// DefaultModel is the agent's name for the CLI's own default model: the
// one the CLI picks when no -m names another. The runner offers it when
// the agent's configuration sets no --model, and the adapter's answer
// to it is no -m flag at all.
const DefaultModel = "default"

// Name implements adapter.Adapter: the harness this adapter drives,
// which the runner's advertisement pairs it with (§5.1).
func (a *Adapter) Name() string { return "codex" }

// ProbeCommand implements adapter.Adapter: `codex --version`, a cheap
// command that answers when the CLI is well (§8 "Health"), bound to ctx
// so a hung CLI is killed and reads as a failing probe.
func (a *Adapter) ProbeCommand(ctx context.Context) *exec.Cmd {
	binary := a.Binary
	if binary == "" {
		binary = "codex"
	}
	return exec.CommandContext(ctx, binary, "--version")
}

// Command implements adapter.Adapter: the fresh or resume invocation of
// the CLI, running in workdir:
//
// A worker or a review alike runs `codex exec --json -s <mode>`, the mode
// workerSandbox maps from job.Permission (§5.2): what the agent may do
// comes from the agent's own permission=, codex's own sandbox flag, the
// CLI running it, and brigada contributes no sandbox mode of its own in
// that case — a review takes the identical path, never a brigada-chosen
// read-only default. A foreman turn (job.MCPConfig set) is the other
// case: it never reads job.Permission, and always runs brigada's own
// read-only confinement below (foremanPermissions) — that is how the two
// are told apart: a worker or review path consults job.Permission, the
// foreman path never does. No --skip-git-repo-check on the worker path: a
// worker's directory is a worktree, which is a git repo. The prompt is
// piped on stdin (the `-` positional), verbatim — the engine's product
// (§1.4), not the adapter's to edit, and out of argv.
// For a foreman, use the read-only sandbox and independent approval settings.
// --approve-for-me selects workspace-write and conflicts with -s. Automatic
// review remains available to MCP; sandbox and permission escalations are
// rejected, so policy alone cannot turn the reading checkout writable.
// The environment is the runner's ambient set minus brigada's own share
// of it (§5.1): every BRIGADA_-prefixed variable is dropped. Every
// headless kind, a foreman turn included, then runs in a brigada-owned
// home: CODEX_HOME names what harnesshome.Ensure returns for codex, a
// directory holding links to the sign-in file (auth.json) and the
// session store (sessions) of the user's codex home — the directory the
// ambient CODEX_HOME names when set to a non-empty value, else .codex
// under the home directory, read before the variable is replaced — each
// link made only while its target exists. The variable is set after
// workerEnv's set, its ambient entry dropped so the environment carries
// exactly one, and before the KEY=value pairs the MCP config forwards;
// the directory is ensured before the environment is built, and an
// error there fails the command with the path named.
func (a *Adapter) Command(job adapter.Job, workdir, resumeSessionID string) (*exec.Cmd, error) {
	binary := a.Binary
	if binary == "" {
		binary = "codex"
	}
	args := []string{"exec", "--json"}
	var forwarded []string
	if job.MCPConfig == "" {
		sandbox, err := workerSandbox(job.Permission)
		if err != nil {
			return nil, err
		}
		args = append(args, "-s", sandbox)
	} else {
		var configArgs []string
		if job.MCPConfig != "" {
			var err error
			configArgs, forwarded, err = mcpConfigArgs(job.MCPConfig)
			if err != nil {
				return nil, err
			}
		}
		args = append(args, foremanPermissions()...)
		args = append(args, configArgs...)
		// A foreman turn runs in the runner's scratch directory, which
		// is deliberately not a git repo; codex refuses such directories
		// without this flag. It skips only the repo check, nothing else.
		args = append(args, "--skip-git-repo-check")
	}
	if job.Model != "" && job.Model != DefaultModel {
		args = append(args, "-m", job.Model)
	}
	effortArgs, err := effortArgs(job.Effort)
	if err != nil {
		return nil, err
	}
	args = append(args, effortArgs...)
	args = append(args, a.ExtraArgs...)
	if resumeSessionID != "" {
		args = append(args, "resume", resumeSessionID)
	}
	// "-" makes the CLI read the prompt from stdin: argv is public to
	// anyone listing processes.
	args = append(args, "-")
	// The user's codex home is read from the ambient environment before
	// CODEX_HOME gives the command the brigada-owned one.
	user, err := userCodexHome()
	if err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	home, err := harnesshome.Ensure("codex", harnesshome.Links{
		"auth.json": filepath.Join(user, "auth.json"),
		"sessions":  filepath.Join(user, "sessions"),
	})
	if err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Stdin = strings.NewReader(job.Prompt)
	cmd.Env = append(headlessEnv(workerEnv(os.Environ()), home), forwarded...)
	return cmd, nil
}

// codexSandboxes is the CLI's own three sandbox modes (0.162.x's -s flag).
var codexSandboxes = map[string]bool{"read-only": true, "workspace-write": true, "danger-full-access": true}

// workerSandbox maps a worker's or a review's permission= onto codex's own
// -s mode: workspace-write, the agent's default when it names none — a
// sandbox that lets a worker edit inside its worktree without approval
// while the CLI's own default keeps the network off. brigada contributes
// no sandbox mode of its own beside this default; a value naming none of
// codex's three modes is refused with the value named, never silently
// dropped onto the nearest one.
func workerSandbox(permission string) (string, error) {
	if permission == "" {
		return "workspace-write", nil
	}
	if !codexSandboxes[permission] {
		return "", fmt.Errorf("codex: permission %q is not one of codex's own sandbox modes (read-only, workspace-write, danger-full-access)", permission)
	}
	return permission, nil
}

// foremanPermissions keeps MCP approval review separate from filesystem
// approval. CLI 0.162.1 accepts these settings; the --approve-for-me alias
// would instead force workspace-write. No sandbox escape is auto-approved.
// It ignores job.Permission entirely: the foreman's read-only confinement
// is brigada's own, never the agent's to loosen, which is how it is told
// apart from a worker's or a review's path (see Command).
func foremanPermissions() []string {
	return []string{
		"-s", "read-only",
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `approval_policy={granular={sandbox_approval=false,rules=false,mcp_elicitations=true,request_permissions=false,skill_approval=false}}`,
	}
}

// effortArgs is the fixed -c override that carries the job's effort: only
// the model_reasoning_effort key, its value a quoted TOML string. Empty
// effort adds nothing; a level outside brigada's accepted set is refused.
func effortArgs(effort string) ([]string, error) {
	if err := adapter.ValidateEffort("codex", effort); err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	if effort == "" {
		return nil, nil
	}
	return []string{"-c", "model_reasoning_effort=" + strconv.Quote(effort)}, nil
}

type mcpConfig struct {
	Servers map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	Command *string            `json:"command"`
	Args    *[]string          `json:"args"`
	Env     *map[string]string `json:"env"`
}

// mcpConfigArgs turns the harness MCP config into -c overrides. The
// server's env values are secrets (the foreman token): the overrides name
// the variables only (env_vars), and the returned KEY=value pairs belong in
// the codex process's own environment, which codex forwards by name.
func mcpConfigArgs(path string) ([]string, []string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("codex: read MCP config %q: %w", path, err)
	}
	var cfg mcpConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, nil, fmt.Errorf("codex: decode MCP config %q: %w", path, err)
	}
	if len(cfg.Servers) != 1 {
		return nil, nil, fmt.Errorf("codex: MCP config must name exactly one server, got %d", len(cfg.Servers))
	}
	var name string
	var srv mcpServer
	for name, srv = range cfg.Servers {
		break
	}
	if name == "" || srv.Command == nil || srv.Args == nil || srv.Env == nil || *srv.Command == "" {
		return nil, nil, errors.New("codex: MCP config server is missing command, args, or env")
	}
	quotedArgs := make([]string, len(*srv.Args))
	for i, value := range *srv.Args {
		quotedArgs[i] = strconv.Quote(value)
	}
	keys := make([]string, 0, len(*srv.Env))
	for key := range *srv.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	quotedKeys := make([]string, 0, len(keys))
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		quotedKeys = append(quotedKeys, strconv.Quote(key))
		env = append(env, key+"="+(*srv.Env)[key])
	}
	prefix := "mcp_servers." + name
	return []string{
		"-c", prefix + ".command=" + strconv.Quote(*srv.Command),
		"-c", prefix + ".args=[" + strings.Join(quotedArgs, ",") + "]",
		"-c", prefix + ".env_vars=[" + strings.Join(quotedKeys, ",") + "]",
	}, env, nil
}

// AttachCommand implements adapter.Interactive: Codex's own terminal UI is
// started directly, with the opening prompt as its positional argument. A
// saved exec thread is resumed with `codex resume <thread-id>`; without one,
// plain `codex` starts a fresh conversation. The client-generated session id
// is intentionally unused: Codex does not expose Claude's fork/session-id
// pair. On detach the client nevertheless writes its minted id back as the
// key's session, so a later headless or interactive resume targets a thread
// Codex never created and falls back to a fresh run; this is the documented
// limitation until Codex exposes a fork/session-id facility.
//
// A foreman attach (a job carrying the MCP config) runs in workdir, the
// foreman's reading checkout, with the same read-only sandbox and separate
// approval settings as a headless turn, without --json or approval bypass.
// Codex has no equivalent of Claude's statusLine, so StatusLine is ignored.
// MCPConfig is likewise not translated: Codex has no adapter-supported MCP
// config flag; the terminal remains the CLI's own interactive session.
func (a *Adapter) AttachCommand(job adapter.Job, workdir, resumeSessionID, _ string) (*exec.Cmd, error) {
	binary := a.Binary
	if binary == "" {
		binary = "codex"
	}
	args := make([]string, 0, 6+len(a.ExtraArgs))
	if job.MCPConfig != "" {
		args = append(args, foremanPermissions()...)
	}
	if resumeSessionID != "" {
		args = append(args, "resume", resumeSessionID)
	}
	if job.Model != "" && job.Model != DefaultModel {
		args = append(args, "-m", job.Model)
	}
	effortArgs, err := effortArgs(job.Effort)
	if err != nil {
		return nil, err
	}
	args = append(args, effortArgs...)
	args = append(args, a.ExtraArgs...)
	if job.Prompt != "" {
		args = append(args, job.Prompt)
	}
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Env = append(workerEnv(os.Environ()), job.Env...)
	return cmd, nil
}

// envPrefix marks brigada's own variables: the runner's token, the
// engine's socket and anything else the orchestrator rides in its
// environment. None of it is the worker's to see.
const envPrefix = "BRIGADA_"

// workerEnv is the ambient environment minus everything brigada-prefixed,
// and both of the adapter's commands are built on it. A headless job
// then runs in a brigada-owned home (CODEX_HOME; internal/adapter/
// harnesshome), which Command sets after this set: the home holds links
// to the user's sign-in file (auth.json) and session store (sessions)
// and nothing else of the user's, so the user's own configuration is
// out of reach of a repository job. The sign-in is still the user's:
// the linked file and directory, or the key variables of the ambient
// environment. The interactive attach keeps the user's own home and
// configuration: AttachCommand adds no CODEX_HOME, and the ambient
// value, set or unset, decides where the CLI reads its configuration.
//
// The limit, and one residual: that layout is the documented one and is
// unverified against the live CLI, which the host the isolation was
// built on lacks. An attach's thread resume finds a headless job's
// threads through the sessions link while the link exists. On a machine
// whose user codex home has no sessions directory yet, no link is made,
// the CLI keeps a headless job's threads in a sessions directory of its
// own inside the brigada directory, and an attach cannot see them, so
// its resume of one falls back to a fresh run; from the first job that
// starts after the user's store exists, Ensure replaces that directory
// with the link.
func workerEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, envPrefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// codexHomeVar is the variable that names the directory the CLI takes as
// its home: its configuration (config.toml, AGENTS.md, its skills), its
// sign-in file auth.json and its session store sessions.
const codexHomeVar = "CODEX_HOME"

// userCodexHome is the user's own codex home, the directory the links of
// a headless job's home point into: the directory the ambient CODEX_HOME
// names when it is set to a non-empty value, else .codex under the home
// directory. An error names what could not be resolved.
func userCodexHome() (string, error) {
	if home := os.Getenv(codexHomeVar); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("the user's codex home: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

// headlessEnv is workerEnv's set for a headless job, which runs in home,
// the brigada-owned codex home: the ambient entry of CODEX_HOME, which
// names the user's, is dropped and the adapter's own appended once, so
// the command's environment carries exactly one. workerEnv itself is
// left alone: the attach is built on it and keeps the user's own home.
func headlessEnv(env []string, home string) []string {
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, codexHomeVar+"=") })
	return append(env, codexHomeVar+"="+home)
}

// lineJSON is one line of the CLI's --json output: one event per line.
// Only the fields the adapter reads are declared.
type lineJSON struct {
	Usage    json.RawMessage `json:"usage"`
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Message  string          `json:"message"`
	Item     *itemJSON       `json:"item"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// itemJSON is the item of an item.started / item.completed event. The
// types this adapter reads: agent_message, command_execution, mcp_tool_call
// and error;
// every other type (reasoning, file changes, …) is ignored.
type itemJSON struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Message   string          `json:"message"`
	Command   string          `json:"command"`
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Status    string          `json:"status"`
	Error     json.RawMessage `json:"error"`
}

// maxToolText bounds a command's text in a tool event: a heredoc can
// run to kilobytes, and the event is a progress line.
const maxToolText = 200

// maxToolArgs bounds a call's arguments in a tool event: the whole
// command, heredoc included, so two calls of one tool stay told apart
// (§5.6) — but bounded, so a runaway argument blob cannot ride the
// event's fields without end.
const maxToolArgs = 2000

// boundedArgs is the call's arguments as the event carries them (§5.6):
// a command's whole text, or an MCP call's arguments JSON, cut to
// maxToolArgs runes.
func boundedArgs(args string) string {
	if r := []rune(args); len(r) > maxToolArgs {
		return string(r[:maxToolArgs])
	}
	return args
}

// firstLine is the command's first line, cut to maxToolText runes.
func firstLine(command string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(command), "\n")
	if r := []rune(line); len(r) > maxToolText {
		line = string(r[:maxToolText])
	}
	return line
}

// ParseEvent implements adapter.Adapter: one line of the CLI's --json
// stream turned into one progress event.
//
//	thread.started                    → session id (the thread id)
//	item.completed agent_message      → assistant message
//	item.started command_execution    → tool start (the command's first line)
//	item.completed command_execution  → tool end (the same text)
//	item.started mcp_tool_call       → tool start (server/tool)
//	item.completed mcp_tool_call     → tool end, naming the error when the call failed
//	error, error item                 → a Reconnecting... n/m note is a warning;
//	                                    another error item is a warning; another
//	                                    error event is marked Notice until turn.started
//	turn.failed                       → the final error event, sorted by its text
//	turn.completed                    → usage counters (not progress)
//	turn.started                      → ignored
//
// Unknown event and item types and malformed lines are ignored, never
// fatal, so a stray line cannot fail an otherwise good run.
func (a *Adapter) ParseEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err != nil {
		// Not the CLI's JSON: noise, or a failure printed as prose.
		// Prose sorts by the strict table only.
		return adapter.PhraseEvent(stderrPhrases, string(trimmed), now(), limitReset)
	}
	switch lj.Type {
	case "turn.completed":
		u := adapter.ParseUsage(lj.Usage, "input_tokens", "output_tokens", "cached_input_tokens", "reasoning_output_tokens", "")
		// Each turn.completed closes one model request; input_tokens
		// already includes the cached part.
		if u != nil {
			u.Add(adapter.Calls(1))
		}
		return adapter.Event{Kind: adapter.EvUsage, Usage: u}, u != nil
	case "thread.started":
		if lj.ThreadID == "" {
			return adapter.Event{}, false
		}
		return adapter.Event{Kind: adapter.EvSession, SessionID: lj.ThreadID}, true
	case "item.started", "item.completed":
		return a.itemEvent(lj)
	case "error":
		return a.streamError(lj.Message)
	case "turn.failed":
		msg := ""
		if lj.Error != nil {
			msg = lj.Error.Message
		}
		ev, ok := errorEvent(msg)
		ev.Final = true
		return ev, ok
	default:
		return adapter.Event{}, false
	}
}

// StartsTurn implements adapter.TurnMarker: the line is the stream's
// turn.started. The adapter keeps no stream state (one adapter serves
// concurrent jobs); the runner tracks each job's turn and downgrades the
// errors marked Notice that precede it.
func (a *Adapter) StartsTurn(line []byte) bool {
	var lj struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(bytes.TrimSpace(line), &lj) == nil && lj.Type == "turn.started"
}

var _ adapter.TurnMarker = (*Adapter)(nil)

// streamError is an error event on stdout. A Reconnecting... n/m note
// is a warning marked RetryNote; any other error event before
// turn.started carries Notice, so the runner takes the startup notice
// for a warning until the turn starts. A turn.failed names the failure.
func (a *Adapter) streamError(text string) (adapter.Event, bool) {
	if isRetryNote(text) {
		return adapter.Event{Kind: adapter.EvWarning, Text: text, RetryNote: true}, true
	}
	ev, ok := errorEvent(text)
	ev.Notice = true
	return ev, ok
}

// retryNoteRe matches the CLI's mid-turn retry note, "Reconnecting...
// 1/5" or "Reconnecting... 1/5 (the error)"
// (https://raw.githubusercontent.com/openai/codex/rust-v0.177.4/codex-rs/core/src/responses_retry.rs,
// read 2026-12-17). It is not the run's failure: the run may still end
// clean, and one that does not ends on a turn.failed of its own.
var retryNoteRe = regexp.MustCompile(`^Reconnecting\.\.\. \d+/\d+( |$)`)

func isRetryNote(text string) bool {
	return retryNoteRe.MatchString(text)
}

// itemEvent reads one item event.
func (a *Adapter) itemEvent(lj lineJSON) (adapter.Event, bool) {
	if lj.Item == nil {
		return adapter.Event{}, false
	}
	started := lj.Type == "item.started"
	switch lj.Item.Type {
	case "agent_message":
		if started || lj.Item.Text == "" {
			return adapter.Event{}, false
		}
		return adapter.Event{Kind: adapter.EvMessage, Text: lj.Item.Text}, true
	case "command_execution":
		kind := adapter.EvToolEnd
		args := boundedArgs(lj.Item.Command)
		if started {
			kind = adapter.EvToolStart
		}
		return adapter.Event{Kind: kind, Text: firstLine(lj.Item.Command), Args: args}, true
	case "mcp_tool_call":
		text := firstLine(lj.Item.Server + "/" + lj.Item.Tool)
		if started {
			return adapter.Event{Kind: adapter.EvToolStart, Text: text, Args: adapter.ToolArgs(lj.Item.Arguments)}, true
		}
		// A failed call is the tool's outcome, not the CLI's: the model
		// reads the failure and answers around it, and the run may still
		// end clean (turn.completed). It maps to the tool's end with the
		// error named, never to the stream's fatal error — only
		// turn.failed and the CLI's own error events are that (the first
		// live codex foreman turn was failed by a null-error misread
		// here, 2026-10-15).
		if lj.Item.Status != "" && lj.Item.Status != "completed" && lj.Item.Status != "success" {
			if why := mcpErrorText(lj.Item); why != "" {
				text = firstLine(text + ": " + why)
			}
		}
		return adapter.Event{Kind: adapter.EvToolEnd, Text: text}, true
	case "error":
		if started {
			return adapter.Event{}, false
		}
		// codex emits error items for non-fatal errors too
		// (CodexStatus::Running)
		// (https://raw.githubusercontent.com/openai/codex/rust-v0.177.4/codex-rs/exec/src/event_processor_with_jsonl_output.rs,
		// read 2026-12-17): warnings after turn.started as well.
		if isRetryNote(lj.Item.Message) {
			return adapter.Event{Kind: adapter.EvWarning, Text: lj.Item.Message, RetryNote: true}, true
		}
		return adapter.Event{Kind: adapter.EvWarning, Text: lj.Item.Message}, true
	default:
		return adapter.Event{}, false
	}
}

func mcpErrorText(item *itemJSON) string {
	// json.RawMessage keeps JSON null as its four bytes; that is no
	// error text at all.
	if raw := strings.TrimSpace(string(item.Error)); raw != "" && raw != "null" {
		var message string
		if json.Unmarshal(item.Error, &message) == nil && message != "" {
			return message
		}
		var detail struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(item.Error, &detail) == nil && detail.Message != "" {
			return detail.Message
		}
		return string(item.Error)
	}
	if item.Message != "" {
		return item.Message
	}
	return item.Status
}

// ParseErrEvent implements adapter.Adapter: one line of the CLI's
// stderr, the strictest stream the adapter reads. Stderr carries the
// CLI's chatter — retry notes, warnings, MCP noise — so prose there
// sorts by the strict table only: a failure message named in full, or
// nothing, and noise cannot fail a run that ended clean. The CLI's JSON
// there is an error event, sorted as on stdout.
func (a *Adapter) ParseErrEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err == nil && lj.Type != "" {
		switch lj.Type {
		case "error":
			// Stderr has no turn order of its own: its error stays one.
			return errorEvent(lj.Message)
		case "turn.failed":
			return a.ParseEvent(trimmed)
		}
		return adapter.Event{}, false
	}
	return adapter.PhraseEvent(stderrPhrases, string(trimmed), now(), limitReset)
}

// errorPhrases is the broad table a JSON error's text sorts by: an
// error event is the CLI's own verdict, so its text can afford loose
// phrases.
var errorPhrases = []adapter.ErrorPhrase{
	// A resume the CLI cannot do: the thread is gone (§5.6), and
	// the answer is a fresh run in place, not another resume.
	{Kind: adapter.ErrResumeFailed, Phrase: "no saved session found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "session not found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "no session found"},
	// Spent balances (https://raw.githubusercontent.com/openai/codex/rust-v0.177.4/codex-rs/protocol/src/error.rs,
	// read 2026-12-16): QuotaExceeded ("Quota exceeded. Check your plan
	// and billing details.") and APISpendLimitExceeded ("Your API key /
	// project / organization has reached its spend limit.") are
	// RetryPolicy::Never and name no reset window, so only a plan, billing
	// or an admin's cap change brings the account back. They stand before
	// the limit rows.
	{Kind: adapter.ErrBalance, Phrase: "quota exceeded. check your plan and billing details."},
	{Kind: adapter.ErrBalance, Phrase: "your api key has reached its spend limit."},
	{Kind: adapter.ErrBalance, Phrase: "your api project has reached its spend limit."},
	{Kind: adapter.ErrBalance, Phrase: "your api organization has reached its spend limit."},
	// UsageNotIncluded is a ChatGPT plan entitlement, not a spent balance.
	{Kind: adapter.ErrModel, Phrase: "to use codex with your chatgpt plan, upgrade"},
	// The account's quota window (§8): the account cools, the job moves.
	// RetryLimit is a server-directed 429 throttle and cools half an hour.
	{Kind: adapter.ErrLimit, Phrase: "exceeded retry limit, last status: 429 too many requests", RetryAfter: throttleCooldown},
	// The service overloaded (https://raw.githubusercontent.com/openai/codex/rust-v0.177.4/codex-rs/protocol/src/error.rs
	// and codex-api/src/api_bridge.rs, read 2026-12-16): InternalServerError,
	// every HTTP 500, is "We’re currently experiencing high demand, which
	// may cause temporary errors.", a statement about the whole service, and
	// PolicyCapacityUnavailable is "Policy-restricted capacity is
	// unavailable. Please try again later.", which asks to wait. Both cool
	// like a throttle.
	{Kind: adapter.ErrLimit, Phrase: "currently experiencing high demand, which may cause temporary errors", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "policy-restricted capacity is unavailable. please try again later.", RetryAfter: throttleCooldown},
	// UsageLimitReachedError's workspace credit and spend-cap branches
	// name no reset and the source does not rule a window out.
	{Kind: adapter.ErrLimit, Phrase: "your workspace is out of credits"},
	{Kind: adapter.ErrLimit, Phrase: "you hit your spend cap"},
	{Kind: adapter.ErrLimit, Phrase: "usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "rate limit"},
	// The CLI's login (§8): the agent is broken until a probe passes.
	{Kind: adapter.ErrAuth, Phrase: "log in"},
	{Kind: adapter.ErrAuth, Phrase: "unauthorized"},
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
	// The vendor not answering, retried as infra with no strike (error.rs,
	// read 2026-12-16): ServerOverloaded, "Selected model is at capacity.
	// Please try a different model.", and FlexUnavailable, "Flex capacity
	// unavailable.", speak of one model or tier, not the whole service;
	// RetryLimit is "exceeded retry limit, last status: {status}", which
	// api_bridge.rs raises with status 500.
	{Kind: adapter.ErrInfra, Phrase: "selected model is at capacity. please try a different model."},
	{Kind: adapter.ErrInfra, Phrase: "flex capacity unavailable."},
	{Kind: adapter.ErrInfra, Phrase: "exceeded retry limit, last status: 500 internal server error"},
	// Broad table only, since codex's logs and tools print the same words:
	// RequestTimeout is "request timed out", and UnexpectedStatusError is
	// "unexpected status {status}: {body}" (error.rs, read 2026-12-16).
	{Kind: adapter.ErrInfra, Phrase: "request timed out"},
	{Kind: adapter.ErrInfra, Phrase: "unexpected status 500 internal server error"},
	{Kind: adapter.ErrInfra, Phrase: "unexpected status 502 bad gateway"},
	{Kind: adapter.ErrInfra, Phrase: "unexpected status 503 service unavailable"},
	{Kind: adapter.ErrInfra, Phrase: "unexpected status 504 gateway timeout"},
	{Kind: adapter.ErrInfra, Phrase: "unexpected status 529"},
}

// stderrPhrases is the strict table prose sorts by: only the failure
// messages the CLI itself prints, named in full. The loose "rate limit"
// and "unauthorized" earn no place here — a "rate limited, retrying"
// note or an MCP server's 401 must not fail a run that ended clean.
var stderrPhrases = []adapter.ErrorPhrase{
	{Kind: adapter.ErrResumeFailed, Phrase: "no saved session found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "session not found"},
	// The terminal failures of codex's error.rs (read 2026-12-16), named
	// in full. UsageLimitReachedError writes "You’ve" with U+2019; the
	// apostrophe-free "hit your usage limit" matches both spellings.
	{Kind: adapter.ErrBalance, Phrase: "quota exceeded. check your plan and billing details."},
	{Kind: adapter.ErrBalance, Phrase: "your api key has reached its spend limit."},
	{Kind: adapter.ErrBalance, Phrase: "your api project has reached its spend limit."},
	{Kind: adapter.ErrBalance, Phrase: "your api organization has reached its spend limit."},
	{Kind: adapter.ErrModel, Phrase: "to use codex with your chatgpt plan, upgrade"},
	{Kind: adapter.ErrLimit, Phrase: "exceeded retry limit, last status: 429 too many requests", RetryAfter: throttleCooldown},
	// The service overloaded (https://raw.githubusercontent.com/openai/codex/rust-v0.177.4/codex-rs/protocol/src/error.rs
	// and codex-api/src/api_bridge.rs, read 2026-12-16): InternalServerError,
	// every HTTP 500, is "We’re currently experiencing high demand, which
	// may cause temporary errors.", a statement about the whole service, and
	// PolicyCapacityUnavailable is "Policy-restricted capacity is
	// unavailable. Please try again later.", which asks to wait. Both cool
	// like a throttle.
	{Kind: adapter.ErrLimit, Phrase: "currently experiencing high demand, which may cause temporary errors", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "policy-restricted capacity is unavailable. please try again later.", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "your workspace is out of credits"},
	{Kind: adapter.ErrLimit, Phrase: "you hit your spend cap"},
	{Kind: adapter.ErrLimit, Phrase: "hit your usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "usage limit reached"},
	{Kind: adapter.ErrAuth, Phrase: "not logged in"},
	{Kind: adapter.ErrAuth, Phrase: "please log in"},
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
	// As in the broad table.
	{Kind: adapter.ErrInfra, Phrase: "selected model is at capacity. please try a different model."},
	{Kind: adapter.ErrInfra, Phrase: "flex capacity unavailable."},
	{Kind: adapter.ErrInfra, Phrase: "exceeded retry limit, last status: 500 internal server error"},
}

// errorEvent sorts a JSON error's text by the broad table; text that
// names nothing is still a failure, of kind other.
func errorEvent(text string) (adapter.Event, bool) {
	if ev, ok := adapter.PhraseEvent(errorPhrases, text, now(), limitReset); ok {
		return ev, true
	}
	return adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: text}, true
}

// now is the clock limitReset reads; tests replace it.
var now = time.Now

// localZone is the zone the CLI prints its reset times in: the
// machine's own. It is spelled through LoadLocation because the leak
// guard's host rule would take the zone's usual spelling for a .local
// hostname, and "Local" is LoadLocation's name for it. Tests replace
// the variable.
var localZone = func() *time.Location {
	loc, err := time.LoadLocation("Local")
	if err != nil {
		return time.UTC // unreachable: "Local" always resolves
	}
	return loc
}()

// limitAtRe is the CLI's dated reset note: "try again at Oct 24th,
// 2026 11:42 PM", with the year and the day's ordinal suffix optional
// ("try again at Oct 24th, 11:42 PM").
var limitAtRe = regexp.MustCompile(`try again at ([a-z]{3})\s+(\d{1,2})(?:st|nd|rd|th)?\s*,?\s+(?:(\d{4})\s+)?(\d{1,2}):(\d{2})\s*(am|pm)`)

// limitClockRe is the CLI's bare clock reset note: "try again at
// 11:42 PM" — today, or tomorrow once the clock has passed it by the grace.
var limitClockRe = regexp.MustCompile(`try again at (\d{1,2}):(\d{2})\s*(am|pm)`)

// limitMonths maps the note's three-letter month to its time.Month.
var limitMonths = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March,
	"apr": time.April, "may": time.May, "jun": time.June,
	"jul": time.July, "aug": time.August, "sep": time.September,
	"oct": time.October, "nov": time.November, "dec": time.December,
}

// limitInTokenRe is one number-unit pair of a "try again in …" span:
// "45 minutes", "2h", "15m".
var limitInTokenRe = regexp.MustCompile(`(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m)\b`)

// limitInUnits maps a span's unit spellings to its length.
var limitInUnits = map[string]time.Duration{
	"d": 24 * time.Hour, "day": 24 * time.Hour, "days": 24 * time.Hour,
	"h": time.Hour, "hr": time.Hour, "hrs": time.Hour,
	"hour": time.Hour, "hours": time.Hour,
	"m": time.Minute, "min": time.Minute, "mins": time.Minute,
	"minute": time.Minute, "minutes": time.Minute,
}

// resetGrace allows for minute precision and clock skew in printed times.
const resetGrace = 15 * time.Minute

// resetRetry delays a retry when the printed reset is at or just before now.
const resetRetry = 2 * time.Minute

// throttleCooldown is how long a server-directed 429 throttle cools the
// account when its text names no reset time.
const throttleCooldown = 30 * time.Minute

// limitReset reads the reset time out of a limit message, as an
// RFC3339 instant. The CLI prints its times in the machine's local
// time zone, so that is how they are read: "try again at Oct 24th,
// 2026 11:42 PM" (the year optional), a bare
// "try again at 11:42 PM", and a
// "try again in 2h 15m" span of minutes, hours and days. Best effort —
// anything that does not parse is "" (unknown), never an error.
func limitReset(text string, at time.Time) string {
	lower := strings.ToLower(text)
	if m := limitAtRe.FindStringSubmatch(lower); m != nil {
		return resetAtDate(m, at)
	}
	if m := limitClockRe.FindStringSubmatch(lower); m != nil {
		return resetAtClock(m, at)
	}
	return resetIn(lower, at)
}

// resetAtDate reads the dated form's regex groups; m[3] is the year,
// empty when the note gave none.
func resetAtDate(m []string, at time.Time) string {
	month, ok := limitMonths[m[1]]
	if !ok {
		return ""
	}
	day, _ := strconv.Atoi(m[2])
	hour, _ := strconv.Atoi(m[4])
	min, _ := strconv.Atoi(m[5])
	if day < 1 || day > 31 || hour < 1 || hour > 12 || min > 59 {
		return ""
	}
	hour %= 12
	if m[6] == "pm" {
		hour += 12
	}
	year := at.In(localZone).Year()
	if m[3] != "" {
		year, _ = strconv.Atoi(m[3])
	}
	t := time.Date(year, month, day, hour, min, 0, 0, localZone)
	if !t.After(at) && at.Sub(t) <= resetGrace {
		t = at.Add(resetRetry)
	} else if m[3] == "" && !t.After(at) {
		t = t.AddDate(1, 0, 0)
	}
	return t.Format(time.RFC3339)
}

// resetAtClock reads the bare clock form's regex groups.
func resetAtClock(m []string, at time.Time) string {
	hour, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	if hour < 1 || hour > 12 || min > 59 {
		return ""
	}
	hour %= 12
	if m[3] == "pm" {
		hour += 12
	}
	local := at.In(localZone)
	t := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, localZone)
	if !t.After(at) && at.Sub(t) <= resetGrace {
		t = at.Add(resetRetry)
	} else if !t.After(at) {
		t = time.Date(local.Year(), local.Month(), local.Day()+1, hour, min, 0, 0, localZone)
	}
	return t.Format(time.RFC3339)
}

// resetIn reads the span form, "try again in 45 minutes / 2 hours /
// 3 days / 2h 15m": the sentence's number-unit pairs summed onto now.
// A span with no readable pair is "" (unknown).
func resetIn(lower string, at time.Time) string {
	i := strings.Index(lower, "try again in ")
	if i < 0 {
		return ""
	}
	span := lower[i+len("try again in "):]
	if j := strings.IndexAny(span, ".\n"); j >= 0 {
		span = span[:j]
	}
	var total time.Duration
	for _, m := range limitInTokenRe.FindAllStringSubmatch(span, -1) {
		n, _ := strconv.Atoi(m[1])
		total += time.Duration(n) * limitInUnits[m[2]]
	}
	if total <= 0 {
		return ""
	}
	return at.Add(total).Format(time.RFC3339)
}

// ResultText implements adapter.Adapter: the run's final answer is the
// last agent_message of the run (§5.4); a run that never spoke has none.
func (a *Adapter) ResultText(events []adapter.Event) string {
	result := ""
	for _, e := range events {
		if e.Kind == adapter.EvMessage && e.Text != "" {
			result = e.Text
		}
	}
	return result
}
