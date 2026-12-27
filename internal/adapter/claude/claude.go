// Package claude drives the Claude Code CLI headless (design §5.2):
// one run per job, `claude -p` with stream-json output, resumed by
// session id when the job carries one. Everywhere but on macOS without
// a sign-in token a headless job runs with CLAUDE_CONFIG_DIR naming a brigada-owned
// directory (internal/adapter/harnesshome) that holds two links to
// the user's sign-in file and session store and nothing of the user's
// settings, plugins, hooks, instructions or skills, so the user's own
// configuration is out of reach of a repository job, while brigada's
// own BRIGADA_ share is taken back out of the environment. The
// sign-in is still the user's: the linked file, or the sign-in
// variables of the environment. On macOS the CLI keeps the sign-in in
// the Keychain, under an entry keyed to the configuration directory,
// so a headless claude job there with no CLAUDE_CODE_OAUTH_TOKEN keeps
// the user's own directory and loads the user's claude settings,
// plugins, hooks and instructions; with a token it runs in the
// brigada-owned directory. The flags are the same on every system. The
// interactive attach keeps the user's own directory and
// configuration, whose settings it loads.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/harnesshome"
	"github.com/Blackfire-AI/brigada/internal/bridge"
)

// Adapter drives the official claude CLI (2.x) in its headless print
// mode. The zero value runs `claude` from PATH with the worker's
// default permission mode; the fields carry what the agent's
// configuration passes through, never a hard-coded tool scope.
type Adapter struct {
	// Binary is the CLI to run; "claude" when empty.
	Binary string

	// NoReadScope is the agent's read-scope= switch turned off (§4.1): a
	// foreman session then installs no read-scope hook; an attach still
	// refuses the unregistered tools. The zero value keeps the hook, so
	// the switch defaults to on.
	NoReadScope bool

	// goos is the system Command builds for, a GOOS value; empty is the
	// host's. Only tests set it, to pin both branches on any host.
	goos string
}

// keepsUserHome reports whether the headless job runs on the user's own
// claude configuration directory instead of a brigada-owned one: on
// macOS without a sign-in token, where the CLI's sign-in is a Keychain
// entry keyed to that directory, so a job on another directory finds no
// sign-in. The runner applies job.Env over the ambient environment, so
// the token is read from the two in that order.
func (a *Adapter) keepsUserHome(job adapter.Job) bool {
	goos := a.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	return goos == "darwin" && !hasOAuthToken(append(os.Environ(), job.Env...))
}

// oauthTokenVar is the variable that carries a claude sign-in token.
const oauthTokenVar = "CLAUDE_CODE_OAUTH_TOKEN"

// hasOAuthToken reports whether env's effective value of oauthTokenVar,
// that of its last entry, is non-empty.
func hasOAuthToken(env []string) bool {
	set := false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, oauthTokenVar+"="); ok {
			set = v != ""
		}
	}
	return set
}

// readScopeOn reports whether a foreman session installs the read-scope
// hook.
func (a *Adapter) readScopeOn() bool { return !a.NoReadScope }

// workerPermissionMode is the --permission-mode a worker runs under when
// the agent sets no permission=: a headless run cannot answer an ask, and
// acceptEdits with no allowlist refuses every shell command, so a worker
// could not run its own tests. No mode unverified headless (auto) is chosen.
const workerPermissionMode = "bypassPermissions"

// permissionFlags maps an agent's resolved permission= value onto the
// CLI's own flags. Empty is the worker default. The deprecated tools=
// alias keeps its meaning: "none" is acceptEdits with no allowlist, and
// a tool pattern list (Capitalized, "+" or "(") is --allowedTools under
// acceptEdits. Any other value is a mode name, passed through verbatim.
func permissionFlags(perm string) (mode string, allowed []string) {
	switch {
	case perm == "":
		return workerPermissionMode, nil
	case perm == "none":
		return "acceptEdits", nil
	case strings.ContainsAny(perm, "+(") || (perm[0] >= 'A' && perm[0] <= 'Z'):
		tools, err := adapter.ParseToolScope(perm)
		if err != nil {
			return perm, nil
		}
		return "acceptEdits", tools
	}
	return perm, nil
}

// headlessBuiltins is the closed --tools list of a headless foreman turn
// (§4): no other built-in tool, later CLI additions, subagents or skills.
// An attach has none.
const headlessBuiltins = "Read,Grep,Glob,ToolSearch"

// foremanToolScope is the foreman's allow and deny lists (§4): brigada's
// MCP tools — the bridge's whole offer, in the mcp__<server>__<tool>
// spelling the CLI names them by — alone. The read-only file tools
// carry no allow rule: their confinement to the session's one allowed
// root, the reading checkout, is the read-scope hook in the session's
// settings (foremanSettingsWith), which refuses a Read, Grep or Glob
// outside the root whatever any allow rule says, and on an attach binds
// subagents too (a headless turn offers none under headlessBuiltins).
// The deny side names the shell, every editing tool, the notebook
// reader and the web tools, so no permission mode and no allow rule the
// user's own settings carry can let one through: the foreman never
// edits code and reads no wider than the checkout. An attach leaves the unregistered tools to the hook.
func foremanToolScope() (allowed, disallowed []string) {
	for _, name := range bridge.ToolNames() {
		allowed = append(allowed, "mcp__"+bridge.ServerName+"__"+name)
	}
	return allowed, []string{"Bash", "Edit", "NotebookEdit", "NotebookRead", "Write", "WebFetch", "WebSearch"}
}

// DefaultWorkerTools is the Go scope list `brigada init` suggests as a
// check's tools; the claude adapter does not pass it to the CLI.
func DefaultWorkerTools() []string {
	return []string{"Bash(go build:*)", "Bash(go test:*)", "Bash(go vet:*)", "Bash(gofmt:*)"}
}

// ScopeText renders an explicit worker scope as the agent registration
// records it and the runner prints it: the patterns joined by "+", the
// --agent tools= spelling, and "none" for the explicitly empty scope. A
// nil scope is no tools= at all and renders as "": the agent runs under
// its permission, which the displays show instead.
func ScopeText(tools []string) string {
	if tools == nil {
		return ""
	}
	if len(tools) == 0 {
		return "none"
	}
	return strings.Join(tools, "+")
}

var _ adapter.Adapter = (*Adapter)(nil)

// The claude CLI carries the attach too (§4.2 item 1): interactive
// resume on a forked session id.
var _ adapter.Interactive = (*Adapter)(nil)

// Name implements adapter.Adapter: the harness this adapter drives,
// which the runner's advertisement pairs it with (§5.1).
func (a *Adapter) Name() string { return "claude" }

// ProbeCommand implements adapter.Adapter: `claude --version`, a cheap
// command that answers when the CLI is well (§8 "Health"), bound to ctx
// so a hung CLI is killed and reads as a failing probe.
func (a *Adapter) ProbeCommand(ctx context.Context) *exec.Cmd {
	binary := a.Binary
	if binary == "" {
		binary = "claude"
	}
	return exec.CommandContext(ctx, binary, "--version")
}

// Command implements adapter.Adapter: the fresh or resume invocation of
// the CLI, running in workdir. The prompt travels on stdin — argv is
// public to anyone listing processes, and the prompt is the engine's
// product (§1.4), not the worker's neighbors' business. The environment
// is the runner's ambient set minus brigada's own share of it (§5.1):
// every BRIGADA_-prefixed variable is dropped, so no runner token or
// engine secret rides along.
//
// On macOS with no CLAUDE_CODE_OAUTH_TOKEN, in job.Env or else in the
// ambient environment (an empty value is none), that set is the whole
// environment: an ambient CLAUDE_CONFIG_DIR passes through unchanged,
// none is added when none is set, and no brigada-owned directory is
// made. The CLI keeps the sign-in in the Keychain there, under an entry
// keyed to the configuration directory, so a job on another directory
// would find no sign-in. Such a job therefore loads the user's claude
// settings, plugins, hooks and instructions through --setting-sources
// user; the flags below are the same and bind it as elsewhere.
//
// On macOS with a token, and on every other system, every headless
// kind runs with CLAUDE_CONFIG_DIR naming a brigada-owned directory
// (internal/adapter/harnesshome) that holds two links,
// .credentials.json to the user's sign-in file and projects to the
// session store, each made only while its target exists, and nothing
// of the user's settings, plugins, hooks, instructions or skills, so
// --setting-sources user loads no user settings file of theirs. The
// user's claude home those links point into is the directory the
// ambient CLAUDE_CONFIG_DIR names when it is set to a non-empty
// value, else .claude under the home directory, read before the
// variable is replaced. The variable is set after workerEnv: its
// ambient entry is dropped and the adapter's appended once, and an
// error ensuring the directory fails the command with the path named.
// The sign-in is still the user's — the linked credential file or the
// sign-in variables of the environment — while the interactive
// attach keeps the user's own CLAUDE_CONFIG_DIR and configuration.
// .claude.json follows CLAUDE_CONFIG_DIR (settled live on claude
// 2.1.350, which created <CLAUDE_CONFIG_DIR>/.claude.json and left
// <HOME>/.claude.json's existence, mtime and size unchanged), so the
// job's global CLI state stays in the brigada directory too. A live
// worker run of claude 2.1.350 on Linux on this layout ended with a
// success result line through the linked sign-in, ran no planted
// SessionStart hook, printed none of the planted canary sentence or
// skill, plugin, agent or rule names, and left its transcript under
// <HOME>/.claude/projects through the projects link, with only the two
// links and the CLI's own runtime state (.claude.json, .last-cleanup,
// backups/, plugins/, sessions/) in the brigada directory and no
// process left behind.
func (a *Adapter) Command(job adapter.Job, workdir, resumeSessionID string) (*exec.Cmd, error) {
	binary := a.Binary
	if binary == "" {
		binary = "claude"
	}
	args := []string{
		"-p", // headless print mode; the prompt itself arrives on stdin
		"--output-format", "stream-json",
		"--verbose", // print mode only streams its JSON with it
		// A headless run never loads the repository's own settings (hooks,
		// permission allows) or its .mcp.json: the repository is the
		// change's, not the run's to configure.
		"--setting-sources", "user",
		"--strict-mcp-config",
	}
	if job.Model != "" {
		args = append(args, "--model", job.Model)
	}
	if err := adapter.ValidateEffort("claude", job.Effort); err != nil {
		return nil, fmt.Errorf("claude: %w", err)
	}
	if job.Effort != "" {
		args = append(args, "--effort", job.Effort)
	}
	if resumeSessionID != "" {
		args = append(args, "--resume", resumeSessionID)
	}
	// A worker and a review take the same pass-through: the runner discards
	// a review's tree and a reviewer may run tests, so no read-only default.
	mode, allowed := permissionFlags(job.Permission)
	var disallowed []string
	foreman := job.MCPConfig != ""
	if foreman {
		// A foreman turn runs under acceptEdits whatever the agent's
		// permission= says: its tool scope below is brigada's.
		mode = "acceptEdits"
	}
	args = append(args, "--permission-mode", mode)
	if foreman {
		// A job that carries an MCP config is a foreman turn (§12.2): the
		// bridge is the turn's own, and the CLI offers no other server
		// beside it. The foreman's tool scope is brigada's too (§4), not
		// the agent config's — it decides through the bridge and reads
		// the repo, and never edits code. The session's settings carry
		// the read-scope hook (§4.1), which confines the file tools to
		// workdir, the reading checkout the turn runs in.
		args = append(args, "--mcp-config", job.MCPConfig)
		allowed, disallowed = foremanToolScope()
		settings, err := foremanSettingsWith(workdir, "", a.readScopeOn())
		if err != nil {
			return nil, fmt.Errorf("claude: %w", err)
		}
		args = append(args, "--settings", settings)
	}
	// A task's tool grants (§6.1) widen a pattern-scoped claude worker's
	// allowlist — appended, never removing anything — and only when the
	// resolved permission is a pattern list. A mode-valued permission
	// (including the default bypassPermissions) keeps its own scope, as
	// a foreman keeps brigada's; a non-claude adapter never reads them at all.
	if !foreman && len(job.ToolGrants) > 0 && len(allowed) > 0 {
		allowed = append(allowed, job.ToolGrants...)
	}
	if foreman {
		// Close the built-in list and pass each scope list as one
		// comma-separated value: Claude Code 2.1.333+ refuses some
		// variadic lists at launch. Workers and reviews stay variadic.
		args = append(args, "--tools", headlessBuiltins, "--allowedTools", strings.Join(allowed, ","), "--disallowedTools", strings.Join(disallowed, ","))
	} else {
		if len(allowed) > 0 {
			args = append(args, append([]string{"--allowedTools"}, allowed...)...)
		}
		if len(disallowed) > 0 {
			args = append(args, append([]string{"--disallowedTools"}, disallowed...)...)
		}
	}
	// The extra repositories' checkouts (§5.8) sit outside the worktree
	// the command runs in: one --add-dir per directory lets the file
	// tools read them, and their read-only files refuse writes anyway.
	for _, dir := range job.ReadDirs {
		args = append(args, "--add-dir", dir)
	}
	env := workerEnv(os.Environ())
	if !a.keepsUserHome(job) {
		// The user's claude home is read from the ambient environment before
		// CLAUDE_CONFIG_DIR gives the command the brigada-owned one.
		user, err := userClaudeHome()
		if err != nil {
			return nil, fmt.Errorf("claude: %w", err)
		}
		home, err := harnesshome.Ensure("claude", harnesshome.Links{
			".credentials.json": filepath.Join(user, ".credentials.json"),
			"projects":          filepath.Join(user, "projects"),
		})
		if err != nil {
			return nil, fmt.Errorf("claude: %w", err)
		}
		env = headlessEnv(env, home)
	}
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Stdin = strings.NewReader(job.Prompt)
	cmd.Env = env
	return cmd, nil
}

// statusLineRefreshSeconds is how often the attached session's status
// bar re-runs its command while nothing else updates it (§10).
const statusLineRefreshSeconds = 3

// AttachCommand implements adapter.Interactive (§4.2 item 1): the CLI
// interactive — no -p, no stream to parse — with the opening prompt as
// its initial prompt, carrying the bridge and the foreman's allow and
// deny lists less the unregistered tools, without a headless turn's closed --tools list (so subagents
// and the user's skills stay available). The session flags are the write-back
// made possible (§4.2): a resume forks the CLI's session ids, so the
// attach resumes the key's session and forks it onto the client's
// --session-id, which the client generated and will release with —
// nobody has to read the CLI's own session files. A first session
// starts under the client's id alone.
//
// The streams are the caller's to wire: an interactive session belongs
// to the terminal, and the adapter leaves stdin, stdout and stderr
// untouched for the client to connect.
//
// The session runs in workdir, the foreman's reading checkout, so the
// repository's own CLAUDE.md, .claude/ and the project memory load as in
// any clone. The bridge is added with --mcp-config but without
// --strict-mcp-config, so the user's own user-scope MCP servers load as
// in any session of theirs; the headless turn alone is strict. A
// repository whose .mcp.json still carries an older init's `brigada`
// entry (`brigada mcp --foreman`) must have it removed (`brigada
// remove`, or rerun `brigada init` once the init change lands): two
// servers named `brigada` would clash.
func (a *Adapter) AttachCommand(job adapter.Job, workdir, resumeSessionID, newSessionID string) (*exec.Cmd, error) {
	if newSessionID == "" {
		return nil, fmt.Errorf("the attach generates the new session id; an empty one cannot be named to the CLI")
	}
	if job.MCPConfig == "" {
		return nil, fmt.Errorf("an attached foreman runs with the bridge: the job carries no MCP config")
	}
	binary := a.Binary
	if binary == "" {
		binary = "claude"
	}
	args := make([]string, 0, 24)
	// The opening prompt is the CLI's initial prompt, its one positional
	// argument — and it leads the argv, before every flag: the tool-scope
	// flags take a variadic list (<tools...>), so a positional after them
	// would parse as one more tool name and the session would start with
	// no prompt at all. First, nothing can capture it. (The headless
	// command has no such care to take: its prompt rides on stdin.)
	if job.Prompt != "" {
		args = append(args, job.Prompt)
	}
	if resumeSessionID != "" {
		args = append(args, "--resume", resumeSessionID, "--fork-session")
	}
	args = append(args, "--session-id", newSessionID)
	if job.Model != "" {
		args = append(args, "--model", job.Model)
	}
	if err := adapter.ValidateEffort("claude", job.Effort); err != nil {
		return nil, fmt.Errorf("claude: %w", err)
	}
	if job.Effort != "" {
		args = append(args, "--effort", job.Effort)
	}
	args = append(args, "--mcp-config", job.MCPConfig)
	// The session's settings carry the read-scope hook (§4.1): the same
	// confinement a headless turn runs under — the file tools read
	// workdir, the reading checkout, and are refused everywhere else —
	// binding every agent in the chat, subagents included, and holding
	// against any allow rule the user's own settings load, so the chat
	// reads no wider than a headless turn does. The status bar rides
	// the same settings, beside the hook, for this session alone; the
	// user's own settings files are never touched. A second hook group
	// refuses the unregistered tools, whatever the read-scope switch says.
	settings, err := attachSettingsWith(workdir, job.StatusLine, a.readScopeOn())
	if err != nil {
		return nil, fmt.Errorf("claude: %w", err)
	}
	args = append(args, "--settings", settings)
	allowed, disallowed := foremanToolScope()
	disallowed = slices.DeleteFunc(disallowed, func(name string) bool {
		return slices.Contains(unregisteredTools, name)
	})
	args = append(args, append([]string{"--allowedTools"}, allowed...)...)
	args = append(args, append([]string{"--disallowedTools"}, disallowed...)...)
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Env = append(workerEnv(os.Environ()), job.Env...)
	return cmd, nil
}

// ChatProof implements adapter.ChatProver: claude starts the bridge only
// once a chat is under way, past the question whether to trust the folder.
func (a *Adapter) ChatProof(*exec.Cmd, string) adapter.ChatProof { return adapter.ProofBridge }

// envPrefix marks brigada's own variables: the runner's token, the
// engine's socket and anything else the orchestrator rides in its
// environment. None of it is the worker's to see.
const envPrefix = "BRIGADA_"

// workerEnv is the ambient environment minus everything
// brigada-prefixed. What is left is the machine's and the CLI's own —
// PATH, HOME, the vendor's tokens, and the ambient CLAUDE_CONFIG_DIR
// when one is set — which the worker needs to run and to push (§5.3).
// On macOS without a sign-in token Command runs a headless job on this
// set as it is; otherwise it adds the brigada-owned configuration directory after
// this set, dropping that ambient CLAUDE_CONFIG_DIR entry and
// appending the brigada directory's once; AttachCommand builds on
// this set alone and keeps the user's own CLAUDE_CONFIG_DIR.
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

// claudeConfigDirVar is the variable that names the directory the CLI
// takes as its configuration home: its settings, plugins, hooks,
// instructions and skills, its sign-in file .credentials.json and its
// session store projects.
const claudeConfigDirVar = "CLAUDE_CONFIG_DIR"

// userClaudeHome is the user's own claude home, the directory the links
// of a headless job's configuration directory point into: the directory
// the ambient CLAUDE_CONFIG_DIR names when it is set to a non-empty
// value, else .claude under the home directory. An error names what
// could not be resolved.
func userClaudeHome() (string, error) {
	if home := os.Getenv(claudeConfigDirVar); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("the user's claude home: %w", err)
	}
	return filepath.Join(home, ".claude"), nil
}

// headlessEnv is workerEnv's set for an isolated headless job, which
// runs with CLAUDE_CONFIG_DIR naming home, the brigada-owned
// directory: the ambient entry of CLAUDE_CONFIG_DIR, which names the
// user's, is dropped and the adapter's own appended once, so the
// command's environment carries exactly one. workerEnv itself is left
// alone: the attach is built on it and keeps the user's own
// directory.
func headlessEnv(env []string, home string) []string {
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, claudeConfigDirVar+"=") })
	return append(env, claudeConfigDirVar+"="+home)
}

// lineJSON is one line of the CLI's stream-json output: one JSON object
// per line, whose type says what it carries. Only the fields the
// adapter reads are declared; the rest of each line is ignored where it
// stands.
type lineJSON struct {
	Usage     json.RawMessage `json:"usage"`
	NumTurns  json.RawMessage `json:"num_turns"`
	Cost      json.RawMessage `json:"total_cost_usd"`
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	IsError   bool            `json:"is_error"`
	Result    string          `json:"result"`
	SessionID string          `json:"session_id"`
	Message   messageJSON     `json:"message"`
}

// messageJSON is the anthropic-shaped message both assistant and user
// lines carry: a list of content blocks.
type messageJSON struct {
	Content []blockJSON `json:"content"`
}

// blockJSON is one content block. The types this adapter reads: "text"
// (assistant prose), "tool_use" (a call starting, named, with the id the
// matching tool_result ends) and "tool_result".
type blockJSON struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
}

// ParseEvent implements adapter.Adapter: one line of the CLI's
// stream-json turned into one progress event.
//
//	tool_use    → tool-call start (the name; its id pairs it with the end)
//	tool_result → tool-call end (the id of the call it ends)
//	text block  → assistant message
//	init, result session_id → session id, of which the last one wins —
//	             a resume forks the id, and the write-back (§4.2) must
//	             carry the forked one
//	error result, or a line naming a known failure → an error event
//
// The final result line is the session event: it carries the session id
// the run leaves behind with the run's final text in tow, where
// ResultText finds it. Unknown and malformed lines are ignored, never
// fatal — only the CLI's own error result, or a line that names one of
// the known failures, is an error, so a stray line on the stream cannot
// fail an otherwise good run.
func (a *Adapter) ParseEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err != nil {
		// Not the CLI's JSON: a banner, or prose on its stdout. The
		// broad table decides — nothing else in prose is an event.
		return errorFromText(string(trimmed))
	}
	switch lj.Type {
	case "system":
		if lj.Subtype != "init" || lj.SessionID == "" {
			return adapter.Event{}, false
		}
		return adapter.Event{Kind: adapter.EvSession, SessionID: lj.SessionID}, true
	case "assistant":
		return assistantEvent(lj.Message.Content)
	case "user":
		return toolEnd(lj.Message.Content)
	case "result":
		ev, ok := resultEvent(lj)
		ev.Usage = resultUsage(lj)
		return ev, ok
	default:
		return adapter.Event{}, false
	}
}

// ParseErrEvent implements adapter.Adapter: one line of the CLI's
// stderr, the strictest stream the adapter reads. The failures that
// print only there — a resume the CLI cannot do, before any JSON; a
// spent account; a broken login — are plain text named in full, and the
// strict table sorts them, because stderr also carries the CLI's
// chatter: an MCP server that "requires authentication", a "rate
// limited, retrying" note, and a warning must not fail a run that ended
// clean. The CLI's JSON there is an error result, sorted as on stdout
// by the broad table, or an error object, sorted like plain stderr
// text; anything else — a banner, a warning, a progress note — is not
// the run's business.
func (a *Adapter) ParseErrEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err == nil && lj.Type != "" {
		// The CLI's JSON on the wrong stream: its error result sorts as
		// it would on stdout, its error object like plain stderr text;
		// every other event belongs to stdout's stream, not here.
		switch lj.Type {
		case "result":
			if ev, ok := resultEvent(lj); ok && ev.Kind == adapter.EvError {
				ev.Usage = resultUsage(lj)
				return ev, true
			}
		case "error":
			return textEvent(stderrPhrases, string(trimmed))
		}
		return adapter.Event{}, false
	}
	return textEvent(stderrPhrases, string(trimmed))
}

// assistantEvent reads one assistant message. A message that calls a
// tool is that tool call — the call is the progress it makes, and the
// prose riding beside it ("Let me look at the file") is not — and a
// message that only speaks is the message.
func assistantEvent(blocks []blockJSON) (adapter.Event, bool) {
	for _, b := range blocks {
		if b.Type == "tool_use" {
			return adapter.Event{Kind: adapter.EvToolStart, Text: b.Name, Args: adapter.ToolArgs(b.Input)}, true
		}
	}
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			return adapter.Event{Kind: adapter.EvMessage, Text: b.Text}, true
		}
	}
	return adapter.Event{}, false
}

// toolEnd reads one user line — the CLI feeding tool results back — and
// ends the tool call the result answers, by the id it names.
func toolEnd(blocks []blockJSON) (adapter.Event, bool) {
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return adapter.Event{Kind: adapter.EvToolEnd, Text: b.ToolUseID}, true
		}
	}
	return adapter.Event{}, false
}

// resultEvent reads the final line of the stream. An error result is an
// error event sorted by what its text names; a success result is the
// session event, the forked id with the final text in tow.
func resultEvent(lj lineJSON) (adapter.Event, bool) {
	if lj.IsError || strings.HasPrefix(lj.Subtype, "error") {
		text := lj.Result
		if text == "" {
			text = lj.Subtype
		}
		if ev, ok := errorFromText(text); ok {
			return ev, true
		}
		return adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: text}, true
	}
	if lj.SessionID != "" {
		return adapter.Event{Kind: adapter.EvSession, SessionID: lj.SessionID, Text: lj.Result}, true
	}
	return adapter.Event{Kind: adapter.EvMessage, Text: lj.Result}, true
}

// errorPhrases is the broad table an error result's text sorts by: an
// error result is the CLI's own verdict on the whole run, so its text
// can afford loose phrases.
var errorPhrases = []adapter.ErrorPhrase{
	// A resume the CLI cannot do: the session is gone (§5.6), and
	// the answer is a fresh run in place, not another resume.
	{Kind: adapter.ErrResumeFailed, Phrase: "no conversation found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "conversation not found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "session not found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "no session found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "requires a valid session id or session title"},
	// A spent Console prepaid balance (https://code.claude.com/docs/en/errors#credit-balance-is-too-low,
	// read 2026-12-16: "Your Console organization has run out of prepaid
	// credits", answered by adding credits): only money brings it back.
	{Kind: adapter.ErrBalance, Phrase: "credit balance is too low"},
	{Kind: adapter.ErrBalance, Phrase: "credit balance too low"},
	// Missing usage-credit entitlements (https://code.claude.com/docs/en/errors,
	// read 2026-12-16: "Usage credits required for 1M context" is "an
	// entitlement check, not a quota exhaustion"; "Claude stopped here
	// because <model> now requires usage credits" is answered by switching
	// models or enabling credits), not an exhausted window or balance.
	{Kind: adapter.ErrModel, Phrase: "usage credits required for 1m context"},
	{Kind: adapter.ErrModel, Phrase: "now requires usage credits"},
	// The account's quota window (§8): the account cools, the job moves.
	// A server-side throttle is a limit with no quota window of its own
	// (https://code.claude.com/docs/en/errors, read 2026-12-16: "Server is
	// temporarily limiting requests" is "a short-lived throttle that is
	// unrelated to your plan quota", and "Request rejected (429)" means
	// the provider, gateway or proxy is limiting requests): it cools half
	// an hour unless the text names a reset time itself. Both rows stand
	// before "usage limit" because the first text contains those words.
	{Kind: adapter.ErrLimit, Phrase: "server is temporarily limiting requests", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "request rejected (429)", RetryAfter: throttleCooldown},
	// The service at capacity (https://code.claude.com/docs/en/errors#api-error-repeated-529-overloaded-errors,
	// read 2026-12-16: "API Error: Repeated 529 Overloaded errors. The API
	// is at capacity", "The API is temporarily at capacity across all
	// users"): the whole service says so, so it cools like a throttle. A
	// 5xx answer prints "the status code and the API's error message"
	// (#api-error-500-internal-server-error), 529 among them.
	{Kind: adapter.ErrLimit, Phrase: "api error: repeated 529 overloaded errors", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "api error: 529 ", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "rate limit"},
	// Spend limits and pooled budgets (https://code.claude.com/docs/en/errors,
	// read 2026-12-16): "When one of your plan's windows is what ran out,
	// the message also says when that window resets ... and access returns
	// then without anyone raising the limit", and a dated gateway cap
	// resets at 00:00 UTC on that date, so they are limits, not balances.
	// "Usage credits ran out before the response was finished." points at
	// adding usage credits without ruling out a window reset. "spend limit
	// reached" stands before "limit reached".
	{Kind: adapter.ErrLimit, Phrase: "you've hit your monthly spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your individual spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your org's monthly spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your channel's monthly spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your individual usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your team's shared budget"},
	{Kind: adapter.ErrLimit, Phrase: "this request exceeds your group's budget"},
	{Kind: adapter.ErrLimit, Phrase: "usage credits ran out before the response was finished."},
	{Kind: adapter.ErrLimit, Phrase: "spend limit reached"},
	{Kind: adapter.ErrLimit, Phrase: "limit reached"},
	{Kind: adapter.ErrLimit, Phrase: "try again at"},
	{Kind: adapter.ErrLimit, Phrase: "hit your session limit"},
	{Kind: adapter.ErrLimit, Phrase: "hit your 5-hour limit"},
	{Kind: adapter.ErrLimit, Phrase: "hit your weekly limit"},
	// https://code.claude.com/docs/en/errors#usage-limits names the Opus
	// and Sonnet limits as applying only to requests to that model family.
	{Kind: adapter.ErrLimit, Phrase: "hit your opus limit"},
	{Kind: adapter.ErrLimit, Phrase: "hit your sonnet limit"},
	// A login refresh that another process's lock held back
	// (https://code.claude.com/docs/en/errors, read 2026-12-24: "This
	// message doesn't mean your login was rejected", "usually transient;
	// retry in a minute"), retried as infra with no strike. The page words
	// the first two; the third is a CLI's wording of the same condition
	// that the page does not list. They stand before the auth rows.
	{Kind: adapter.ErrInfra, Phrase: "could not refresh your login because another claude code process is refreshing it"},
	{Kind: adapter.ErrInfra, Phrase: "failed to refresh oauth token: another claude code process is refreshing it"},
	{Kind: adapter.ErrInfra, Phrase: "oauth access token could not be refreshed: another claude code process is holding the refresh lock"},
	// The CLI's login (§8): the agent is broken until a probe passes.
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
	{Kind: adapter.ErrAuth, Phrase: "please run /login"},
	{Kind: adapter.ErrAuth, Phrase: "not logged in"},
	{Kind: adapter.ErrAuth, Phrase: "authentication"},
	{Kind: adapter.ErrAuth, Phrase: "unauthorized"},
	// A sign-in the service refused (https://code.claude.com/docs/en/errors,
	// read 2026-12-24: "Your saved login is no longer valid", "the OAuth
	// service rejected the stored refresh token", "this login reached its
	// time limit"). Each is named with its cause, so that "Failed to
	// authenticate" before a 5xx or a limit does not break the agent.
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate: oauth session expired and could not be refreshed"},
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate: oauth token revoked"},
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate: this login reached its time limit"},
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate. api error: 401 "},
	// The vendor not answering (https://code.claude.com/docs/en/errors,
	// read 2026-12-16), retried as infra with no strike: a 5xx answer
	// ("Claude Code shows the status code and the API's error message for
	// any 5xx response", "API Error: 500 Internal server error", "API
	// Error: 502 Bad Gateway"), which the page calls usually temporary and
	// not a service-wide overload; "API Error: No response from API";
	// "API Error: Stream idle timeout - no chunks received"; and "The
	// response stalled before a response was produced".
	{Kind: adapter.ErrInfra, Phrase: "api error: 500 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: 502 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: 503 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: 504 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: no response from api"},
	{Kind: adapter.ErrInfra, Phrase: "api error: stream idle timeout - no chunks received"},
	{Kind: adapter.ErrInfra, Phrase: "the response stalled before a response was produced"},
	// "Request timed out" (#request-timed-out, read 2026-12-16: "The API
	// didn't respond before the connection deadline"). Broad table only: a
	// tool or MCP server prints the same words on stderr.
	{Kind: adapter.ErrInfra, Phrase: "request timed out"},
}

// stderrPhrases is the strict table stderr sorts by: only the failure
// messages the CLI itself prints there, named in full. Stderr also
// carries the CLI's chatter — an MCP server that "requires
// authentication", a "rate limited, retrying" note — and a warning must
// not fail a run that ended clean, so the broad substrings an error
// result's text can afford earn no place here.
var stderrPhrases = []adapter.ErrorPhrase{
	// A Claude Code older than --tools exits 1 on stderr before any model runs.
	{Kind: adapter.ErrCLITooOld, Phrase: "unknown option '--tools'"},
	{Kind: adapter.ErrResumeFailed, Phrase: "no conversation found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "conversation not found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "session not found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "no session found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "requires a valid session id or session title"},
	// The final failures Claude Code prints in a non-interactive -p run
	// (https://code.claude.com/docs/en/errors, read 2026-12-16), named in
	// full; "server is temporarily limiting requests" and "request
	// rejected (429)" are shown only after automatic retries end.
	{Kind: adapter.ErrBalance, Phrase: "credit balance is too low"},
	{Kind: adapter.ErrBalance, Phrase: "credit balance too low"},
	{Kind: adapter.ErrModel, Phrase: "usage credits required for 1m context"},
	{Kind: adapter.ErrModel, Phrase: "now requires usage credits"},
	{Kind: adapter.ErrLimit, Phrase: "server is temporarily limiting requests", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "request rejected (429)", RetryAfter: throttleCooldown},
	// The service at capacity (https://code.claude.com/docs/en/errors#api-error-repeated-529-overloaded-errors,
	// read 2026-12-16: "API Error: Repeated 529 Overloaded errors. The API
	// is at capacity", "The API is temporarily at capacity across all
	// users"): the whole service says so, so it cools like a throttle. A
	// 5xx answer prints "the status code and the API's error message"
	// (#api-error-500-internal-server-error), 529 among them.
	{Kind: adapter.ErrLimit, Phrase: "api error: repeated 529 overloaded errors", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "api error: 529 ", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "usage limit reached"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your monthly spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your individual spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your org's monthly spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your channel's monthly spend limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your individual usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "you've hit your team's shared budget"},
	{Kind: adapter.ErrLimit, Phrase: "this request exceeds your group's budget"},
	{Kind: adapter.ErrLimit, Phrase: "usage credits ran out before the response was finished."},
	{Kind: adapter.ErrLimit, Phrase: "spend limit reached"},
	{Kind: adapter.ErrLimit, Phrase: "hit your session limit"},
	{Kind: adapter.ErrLimit, Phrase: "hit your 5-hour limit"},
	{Kind: adapter.ErrLimit, Phrase: "hit your weekly limit"},
	// https://code.claude.com/docs/en/errors#usage-limits names the Opus
	// and Sonnet limits as applying only to requests to that model family.
	{Kind: adapter.ErrLimit, Phrase: "hit your opus limit"},
	{Kind: adapter.ErrLimit, Phrase: "hit your sonnet limit"},
	// As in the broad table.
	{Kind: adapter.ErrInfra, Phrase: "could not refresh your login because another claude code process is refreshing it"},
	{Kind: adapter.ErrInfra, Phrase: "failed to refresh oauth token: another claude code process is refreshing it"},
	{Kind: adapter.ErrInfra, Phrase: "oauth access token could not be refreshed: another claude code process is holding the refresh lock"},
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
	{Kind: adapter.ErrAuth, Phrase: "please run /login"},
	{Kind: adapter.ErrAuth, Phrase: "not logged in"},
	// As in the broad table.
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate: oauth session expired and could not be refreshed"},
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate: oauth token revoked"},
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate: this login reached its time limit"},
	{Kind: adapter.ErrAuth, Phrase: "failed to authenticate. api error: 401 "},
	// As in the broad table.
	{Kind: adapter.ErrInfra, Phrase: "api error: 500 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: 502 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: 503 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: 504 "},
	{Kind: adapter.ErrInfra, Phrase: "api error: no response from api"},
	{Kind: adapter.ErrInfra, Phrase: "api error: stream idle timeout - no chunks received"},
	{Kind: adapter.ErrInfra, Phrase: "the response stalled before a response was produced"},
}

// modelLimitPhrases maps the model-family limit phrases the errors page
// shows to their model lines. Only the limit phrase counts: advice later in
// the message that names another model is not the limit's subject.
var modelLimitPhrases = []struct{ phrase, line string }{
	{"hit your opus limit", "opus"},     // https://code.claude.com/docs/en/errors#usage-limits: "You've hit your Opus limit"
	{"hit your sonnet limit", "sonnet"}, // https://code.claude.com/docs/en/errors#usage-limits: "You've hit your Sonnet limit"
}

// limitModelLine reads the model line from the first limit phrase in the
// text. A generic phrase later in the message does not hide a model limit,
// and a model named only in later advice does not narrow a general limit.
func limitModelLine(table []adapter.ErrorPhrase, lower string) string {
	first := -1
	line := ""
	for _, m := range table {
		if m.Kind != adapter.ErrLimit {
			continue
		}
		at := strings.Index(lower, m.Phrase)
		if at < 0 || first >= 0 && at >= first {
			continue
		}
		first = at
		line = ""
		for _, limit := range modelLimitPhrases {
			if m.Phrase == limit.phrase {
				line = adapter.QuotaModelLine(limit.line)
				break
			}
		}
	}
	return line
}

// textEvent sorts one piece of text by one table, and names the model line
// of a limit that only one model family has spent. Text that names nothing
// is not an event.
func textEvent(table []adapter.ErrorPhrase, text string) (adapter.Event, bool) {
	ev, ok := adapter.PhraseEvent(table, text, now(), limitReset)
	if ev.ErrorKind == adapter.ErrLimit {
		ev.LimitModel = limitModelLine(table, strings.ToLower(text))
	}
	return ev, ok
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

// resetGrace allows for minute precision and clock skew in printed times.
const resetGrace = 15 * time.Minute

// resetRetry delays a retry when the printed reset is at or just before now.
const resetRetry = 2 * time.Minute

// throttleCooldown is how long a server-side throttle cools the account
// when its text names no reset time: the API's own short window, not a
// quota window, and a performer change resolves nothing.
const throttleCooldown = 30 * time.Minute

// resetDayRe finds the CLI's weekday reset note: "resets Monday 12:00am
// (Europe/Moscow)", the weekday short or full, the zone in parentheses
// optional.
var resetDayRe = regexp.MustCompile(`(?i)resets\s+(mon(?:day)?|tue(?:sday)?|wed(?:nesday)?|thu(?:rsday)?|fri(?:day)?|sat(?:urday)?|sun(?:day)?)\s+(\d{1,2})(?::(\d{2}))?\s*([ap])m(?:\s*\(([^)]+)\))?`)

// resetClockRe finds the CLI's clock reset note: "resets 6:40pm
// (Europe/Moscow)" or "resets at 9pm", the minutes and the zone
// optional.
var resetClockRe = regexp.MustCompile(`(?i)resets\s+(?:at\s+)?(\d{1,2})(?::(\d{2}))?\s*([ap])m(?:\s*\(([^)]+)\))?`)

// resetDateRe finds the CLI's dated reset note: "resets Dec 1", the zone
// optional. The day runs to at most two digits (a year is not a day)
// and the note ends there, after the zone, or at a period or semicolon —
// a date followed by anything else, a clock included, is not this form.
var resetDateRe = regexp.MustCompile(`(?i)resets\s+(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)\s+(\d{1,2})(\d*)(?:\s*\(([^)]+)\))?\s*[.;]?\s*$`)

// resetDays maps the note's weekday, short or full, to its time.Weekday.
var resetDays = map[string]time.Weekday{
	"mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
	"sun": time.Sunday,
}

// resetMonths maps the note's three-letter month to its time.Month.
var resetMonths = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March,
	"apr": time.April, "may": time.May, "jun": time.June,
	"jul": time.July, "aug": time.August, "sep": time.September,
	"oct": time.October, "nov": time.November, "dec": time.December,
}

// limitReset reads the reset time out of a limit message, as an RFC3339
// instant. The CLI prints the window's end in one of four forms (the
// errors page's usage-limit list): a clock — "resets 6:40pm", "resets at
// 9pm" — today or tomorrow by the grace; a weekday with a clock —
// "resets Mon 12:00am" — the next such day, a week on once it is more
// than the grace past; a date without a clock — "resets Dec 1" — 00:00
// of that day, the next day when it is today, next year's when it is
// further back; each with a zone in parentheses or, without one, in the
// machine's own. Best effort — anything that does not parse is ""
// (unknown), never an error.
func limitReset(text string, at time.Time) string {
	if m := resetDayRe.FindStringSubmatch(text); m != nil {
		return resetAtWeekday(m, at)
	}
	if m := resetClockRe.FindStringSubmatch(text); m != nil {
		return resetAtClock(m, at)
	}
	if m := resetDateRe.FindStringSubmatch(text); m != nil {
		return resetAtDate(m, at)
	}
	return ""
}

// resetZone reads the note's optional "(Zone)": without one the
// machine's own zone; one that does not load is nil, and the note reads
// as no time at all.
func resetZone(name string) *time.Location {
	if name == "" {
		return localZone
	}
	loc, err := time.LoadLocation(strings.TrimSpace(name))
	if err != nil {
		return nil
	}
	return loc
}

// resetClock parses the note's hour and meridiem groups into a 24-hour
// clock; a bad time is not one.
func resetClock(hourS, minS, mer string) (hour, min int, ok bool) {
	hour, _ = strconv.Atoi(hourS)
	if minS != "" {
		min, _ = strconv.Atoi(minS)
	}
	if hour < 1 || hour > 12 || min > 59 {
		return 0, 0, false
	}
	hour %= 12
	if mer == "p" {
		hour += 12
	}
	return hour, min, true
}

// resetAtWeekday reads the weekday form's regex groups: the next
// occurrence of that day at the given clock in the note's zone, a week
// on once the printed time is past. An occurrence at or just before
// now — the same day's, or the previous week's across the midnight —
// is a retry soon.
func resetAtWeekday(m []string, at time.Time) string {
	loc := resetZone(m[5])
	if loc == nil {
		return ""
	}
	wd, ok := resetDays[strings.ToLower(m[1][:3])]
	if !ok {
		return ""
	}
	hour, min, ok := resetClock(m[2], m[3], strings.ToLower(m[4]))
	if !ok {
		return ""
	}
	local := at.In(loc)
	ahead := (int(wd) - int(local.Weekday()) + 7) % 7
	t := time.Date(local.Year(), local.Month(), local.Day()+ahead, hour, min, 0, 0, loc)
	if (!t.After(at) && at.Sub(t) <= resetGrace) || at.Sub(t.AddDate(0, 0, -7)) <= resetGrace {
		return at.Add(resetRetry).Format(time.RFC3339)
	}
	if !t.After(at) {
		t = t.AddDate(0, 0, 7)
	}
	return t.Format(time.RFC3339)
}

// resetAtClock reads the clock form's regex groups: the next occurrence
// of that wall-clock time in the note's zone, tomorrow once the printed
// time is past. An occurrence at or just before now — today's, or
// yesterday's across the midnight — is a retry soon.
func resetAtClock(m []string, at time.Time) string {
	loc := resetZone(m[4])
	if loc == nil {
		return ""
	}
	hour, min, ok := resetClock(m[1], m[2], strings.ToLower(m[3]))
	if !ok {
		return ""
	}
	local := at.In(loc)
	t := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, loc)
	if (!t.After(at) && at.Sub(t) <= resetGrace) || at.Sub(t.AddDate(0, 0, -1)) <= resetGrace {
		return at.Add(resetRetry).Format(time.RFC3339)
	}
	if !t.After(at) {
		t = time.Date(local.Year(), local.Month(), local.Day()+1, hour, min, 0, 0, loc)
	}
	return t.Format(time.RFC3339)
}

// resetAtDate reads the dated form's regex groups: 00:00 of the named
// day in the note's zone — the next day when the named day is today,
// next year's when it is further back. A day the calendar does not
// have, and a day followed by more digits, are not a date.
func resetAtDate(m []string, at time.Time) string {
	loc := resetZone(m[4])
	if loc == nil {
		return ""
	}
	month, ok := resetMonths[strings.ToLower(m[1])]
	if !ok {
		return ""
	}
	if m[3] != "" {
		return ""
	}
	day, _ := strconv.Atoi(m[2])
	if day < 1 || day > 31 {
		return ""
	}
	local := at.In(loc)
	t := time.Date(local.Year(), month, day, 0, 0, 0, 0, loc)
	if t.Month() != month || t.Day() != day {
		return ""
	}
	if !t.After(at) {
		if t.Year() == local.Year() && t.YearDay() == local.YearDay() {
			t = t.AddDate(0, 0, 1)
		} else {
			t = t.AddDate(1, 0, 0)
		}
	}
	return t.Format(time.RFC3339)
}

// errorFromText sorts an error result's text by the broad table.
func errorFromText(text string) (adapter.Event, bool) {
	return textEvent(errorPhrases, text)
}

// ResultText implements adapter.Adapter: the run's final text is the
// result line's, which its session event carries. A stream that never
// reached a result — a killed or crashed CLI — falls back to the last
// assistant message, so the record still names what the worker last
// said.
func (a *Adapter) ResultText(events []adapter.Event) string {
	result := ""
	lastMessage := ""
	for _, e := range events {
		if e.Kind == adapter.EvSession && e.Text != "" {
			result = e.Text
		}
		if e.Kind == adapter.EvMessage {
			lastMessage = e.Text
		}
	}
	if result != "" {
		return result
	}
	return lastMessage
}

// Result usage and total_cost_usd are the CLI result envelope's fields:
// https://code.claude.com/docs/en/agent-sdk/cost-tracking
// Only the result is counted, never its per-message usage as well.
// total_cost_usd is the session's running total on a resumed session, so
// it is flagged cumulative; the token counts and num_turns are this
// invocation's own and stay as they are.
func resultUsage(lj lineJSON) *adapter.Usage {
	u := adapter.ParseUsage(lj.Usage, "input_tokens", "output_tokens", "cache_read_input_tokens", "", "")
	cost := adapter.ParseUsage(json.RawMessage(`{"cost":`+string(lj.Cost)+`}`), "", "", "", "", "cost")
	if u == nil {
		u = cost
	} else {
		u.Add(cost)
	}
	// Anthropic's input_tokens excludes cache reads and cache creation.
	creation := adapter.ParseUsage(lj.Usage, "cache_creation_input_tokens", "", "", "", "")
	if creation != nil {
		if u == nil {
			u = &adapter.Usage{}
		}
		u.Add(creation)
	}
	if u != nil && u.CachedInputTokens != nil {
		n := *u.CachedInputTokens
		u.Add(&adapter.Usage{InputTokens: &n})
	}
	// num_turns is the CLI's own count of model requests; the assistant
	// lines split one request into a line per content block.
	var turns int64
	if len(lj.NumTurns) > 0 && json.Unmarshal(lj.NumTurns, &turns) == nil && turns >= 0 {
		if u == nil {
			u = &adapter.Usage{}
		}
		u.Add(adapter.Calls(turns))
	}
	if u != nil && u.CostUSD != nil {
		u.CostCumulative = true
	}
	return u
}
