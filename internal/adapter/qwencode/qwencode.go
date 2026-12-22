// Package qwencode drives the Qwen Code CLI (`qwen`) headless (design
// §5.2): one run per job, `qwen -p` with stream-json output, resumed by
// session id when the job carries one. The CLI's own login state — its
// tokens — is the ambient environment's business; its configuration is
// not: a headless job loads no settings file, the user's included, and
// takes from the user's directory only the value the sign-in needs
// (Command says which). brigada adds nothing of its own to the login
// state and takes the runner's share back out of the environment. It can
// be the foreman's harness (design §4.1): a foreman turn carries the
// `brigada mcp` bridge through --mcp-config with --strict-mcp-config,
// resumes the project's session headless with --resume, and the attach
// (AttachCommand) runs the TUI forked onto the client's session id: the
// user's own session, which loads what any session of theirs loads. Its
// limits: no effort control, and a foreman turn keeps
// --dangerously-skip-permissions, so the foreman's read-only confinement
// is not enforced.
package qwencode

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
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// Adapter drives the qwen CLI (1.0.0-preview.2 and its line) in headless
// prompt mode. The zero value runs `qwen` from PATH; the fields carry what
// the agent's configuration passes through.
type Adapter struct {
	// Binary is the CLI to run; "qwen" when empty.
	Binary string
}

var _ adapter.Adapter = (*Adapter)(nil)

// The qwen CLI carries the attach too (§4.2 item 1): its TUI resumes a
// session forked onto the client's --session-id, so no SessionWriteback.
var _ adapter.Interactive = (*Adapter)(nil)

// DefaultModel is the agent's name for the CLI's own default model: the
// one the CLI picks when no -m names another. The adapter's answer to it
// is no -m flag at all.
const DefaultModel = "default"

// autoApproveFlag lets a headless run edit files and run commands without
// asking. `qwen --help` (1.0.0-preview.2) lists no --yolo; this is the
// auto-approve flag it does list.
const autoApproveFlag = "--dangerously-skip-permissions"

// permissionModeFlag names the permission mode a worker runs in; its values
// are the five modes `qwen --help` lists (1.0.0-preview.2). The CLI's own
// check is wider than help: startup rejects an unknown value by naming its
// choices, which include plan, and yolo passes, though help lists neither,
// and a subcommand run (probed with mcp list) never checks the flag. The
// adapter keeps the documented five and refuses plan and yolo on purpose.
// A worker whose agent sets no permission= keeps autoApproveFlag instead,
// because a headless run cannot answer an ask; a named mode replaces that
// flag.
const permissionModeFlag = "--permission-mode"

var permissionModes = map[string]bool{"default": true, "accept_edits": true, "bypass_permissions": true, "dont_ask": true, "auto": true}

// approvalArgs maps a worker's permission= onto qwen's permission flags. A
// value the CLI does not list (a preview.1 approval-mode name, or a
// deprecated tools= alias naming a tool scope qwen has no flag for, among
// them) is refused with the value and the accepted list named, never
// dropped and never remapped onto a close mode.
func approvalArgs(permission string) ([]string, error) {
	if permission == "" {
		return []string{autoApproveFlag}, nil
	}
	if !permissionModes[permission] {
		return nil, fmt.Errorf("qwen-code: permission %q is not one of qwen's permission modes (default, accept_edits, bypass_permissions, dont_ask, auto)", permission)
	}
	return []string{permissionModeFlag, permission}, nil
}

// settingSourcesFlag is qwen's own filter on the settings files a run
// loads (1.0.0-preview.2 loads the user's, the project's and the local one
// by default).
const settingSourcesFlag = "--setting-sources"

const (
	// settingSourcesValue is what a headless job passes with the flag: the
	// empty list. No settings file loads, the user's and the repository's
	// alike, and the hooks a --settings object carries are skipped too.
	settingSourcesValue = ""

	// attachSettingSourcesValue is what the attach passes: the user's
	// settings, which the attach reads as any session of the user's does.
	attachSettingSourcesValue = "user"
)

// Name implements adapter.Adapter: the harness this adapter drives.
func (a *Adapter) Name() string { return "qwen-code" }

func (a *Adapter) binary() string {
	if a.Binary == "" {
		return "qwen"
	}
	return a.Binary
}

// ProbeCommand implements adapter.Adapter: `qwen --version`, bound to ctx
// so a hung CLI is killed and reads as a failing probe.
func (a *Adapter) ProbeCommand(ctx context.Context) *exec.Cmd {
	return exec.CommandContext(ctx, a.binary(), "--version")
}

// Command implements adapter.Adapter: the fresh or resume invocation of
// the CLI, running in workdir. The prompt rides the process's stdin with
// no positional query: `qwen -p` reads a piped stdin whole as the prompt
// (1.0.0-preview.2), keeping it out of the process list and under no
// per-argument size limit. The environment is the runner's ambient set
// minus every BRIGADA_-prefixed variable (§5.1), plus the harness's
// configured variables (job.Env), which the runner sets again.
//
// No settings file loads: --setting-sources with the empty list keeps out
// the repository's own .qwen/settings.json and the user's alike, so no
// hook, permission rule, model default or MCP server of theirs reaches a
// job, whatever its kind. A worker, a fix, a review and a foreman turn run
// on what brigada gives them and the user's sign-in. What the sign-in
// needs from the user's file, the auth type (security.auth.selectedType),
// rides --settings as a JSON object of brigada's own, with the job's
// model; its values merge last and no hook of theirs runs. The sign-in
// itself stays in the user's directory: the adapter moves nothing (it
// sets no QWEN_CONFIG_DIR) and reads that one value where the CLI reads
// the file (userSettingsPath). A user whose settings carried a model
// default or a permission entry configures model= or permission= instead.
//
// Two reads of the user's directory lie outside the source filter. The
// CLI's auto-mode classifier reads the user's settings file itself,
// whatever the sources: its autoMode block names which classifier judges
// an action and carries its allow, soft-deny and hard-deny rules, and the
// judgment block beside it the judge's model, base URL and the name of
// the variable holding its key. The .env beside that file, or the
// worktree's own .qwen/.env when it has one (the CLI takes that first),
// is read into the process environment the same way, so every variable
// it names that the environment lacks reaches the session and its tools.
//
// A job that carries an MCP config is a foreman turn (§12.2): the bridge
// rides --mcp-config, and --strict-mcp-config keeps every other server
// out, as claude's headless turn does. The turn keeps auto-approve: qwen
// offers no read-only scope brigada maps the foreman's onto, so the
// foreman's confinement (§4) is not enforced by the harness.
//
// A worker or a review alike takes job.Permission as qwen's own
// --permission-mode (default, accept_edits, bypass_permissions, dont_ask,
// auto); with none set it keeps --dangerously-skip-permissions. A foreman
// turn never reads job.Permission.
// job.ReadDirs is ignored: qwen gets no brigada-authored read allowlist.
func (a *Adapter) Command(job adapter.Job, workdir, resumeSessionID string) (*exec.Cmd, error) {
	if err := adapter.ValidateEffort("qwen-code", job.Effort); err != nil {
		return nil, fmt.Errorf("qwen-code: %w", err)
	}
	approval := []string{autoApproveFlag}
	if job.MCPConfig == "" {
		var err error
		if approval, err = approvalArgs(job.Permission); err != nil {
			return nil, err
		}
	}
	env := append(workerEnv(os.Environ()), job.Env...)
	settings, err := jobSettings(job, env, workdir)
	if err != nil {
		return nil, fmt.Errorf("qwen-code: %w", err)
	}
	args := []string{"-p", "-o", "stream-json"}
	if job.Model != "" && job.Model != DefaultModel {
		args = append(args, "-m", job.Model)
	}
	args = append(args, approval...)
	args = append(args, settingSourcesFlag, settingSourcesValue)
	if settings != "" {
		args = append(args, settingsFlag, settings)
	}
	if job.MCPConfig != "" {
		args = append(args, "--mcp-config", job.MCPConfig, "--strict-mcp-config")
	}
	if resumeSessionID != "" {
		args = append(args, "--resume", resumeSessionID)
	}
	cmd := exec.Command(a.binary(), args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Stdin = strings.NewReader(job.Prompt)
	cmd.Env = env
	return cmd, nil
}

// AttachCommand implements adapter.Interactive (§4.2 item 1): the CLI's
// TUI — no -p, no stream to parse — with the opening prompt through -i,
// which runs it and stays interactive. The session flags are the
// write-back made possible: a resume forks the key's session onto the
// client's --session-id (--resume <old> --fork-session --session-id
// <new>), and a first session starts under the client's id alone, so
// nobody reads the CLI's own session files. The fork combination is
// checked headlessly against 1.0.0-preview.1 (TestLiveForkSession, behind
// the qwenlive tag): the init event names the minted id and the fork
// remembers the session it resumed. The TUI attach itself is not driven
// by any test.
//
// The session runs in workdir, the foreman's reading checkout. The
// bridge is added with --mcp-config but without --strict-mcp-config, so
// the user's own MCP servers load as in any session of theirs (as
// claude's attach does); the headless turn alone is strict. No
// auto-approve flag: the TUI asks the user at the terminal. The status
// bar rides --settings as inline JSON, for this session alone.
//
// The streams are the caller's to wire.
func (a *Adapter) AttachCommand(job adapter.Job, workdir, resumeSessionID, newSessionID string) (*exec.Cmd, error) {
	if newSessionID == "" {
		return nil, errors.New("qwen-code: the attach generates the new session id; an empty one cannot be named to the CLI")
	}
	if job.MCPConfig == "" {
		return nil, errors.New("qwen-code: an attached foreman runs with the bridge: the job carries no MCP config")
	}
	if err := adapter.ValidateEffort("qwen-code", job.Effort); err != nil {
		return nil, fmt.Errorf("qwen-code: %w", err)
	}
	var args []string
	if job.Prompt != "" {
		args = append(args, "-i", job.Prompt)
	}
	if resumeSessionID != "" {
		args = append(args, "--resume", resumeSessionID, "--fork-session")
	}
	args = append(args, "--session-id", newSessionID)
	if job.Model != "" && job.Model != DefaultModel {
		args = append(args, "-m", job.Model)
	}
	args = append(args, settingSourcesFlag, attachSettingSourcesValue, "--mcp-config", job.MCPConfig)
	if job.StatusLine != "" {
		settings, err := statusLineSettings(job.StatusLine)
		if err != nil {
			return nil, fmt.Errorf("qwen-code: %w", err)
		}
		args = append(args, "--settings", settings)
	}
	cmd := exec.Command(a.binary(), args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Env = append(workerEnv(os.Environ()), job.Env...)
	return cmd, nil
}

// statusLineSettings renders the attach's --settings: the claude-compatible
// statusLine entry qwen renders as the bottom line, inline JSON.
func statusLineSettings(command string) (string, error) {
	type statusLine struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	data, err := json.Marshal(struct {
		StatusLine statusLine `json:"statusLine"`
	}{statusLine{Type: "command", Command: command}})
	if err != nil {
		return "", fmt.Errorf("render the status-line settings: %w", err)
	}
	return string(data), nil
}

// envPrefix marks brigada's own variables, none of which is the worker's
// to see.
const envPrefix = "BRIGADA_"

// workerEnv is the ambient environment minus everything brigada-prefixed.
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

// settingsFlag carries a settings object of brigada's own as inline JSON.
// Its values merge after every settings file, and its hooks never run.
const settingsFlag = "--settings"

// jobSettings renders the --settings object of a headless job, with the
// keys the settings files use: security.auth.selectedType, the auth type
// the user's own file names, which with no settings file loaded the CLI
// would not know and the subscription login needs, and model.name, when
// the job names a model (-m stays beside it). Each is written only when it
// has a value; with neither there is nothing to carry and it returns "".
func jobSettings(job adapter.Job, env []string, workdir string) (string, error) {
	type auth struct {
		SelectedType string `json:"selectedType"`
	}
	type security struct {
		Auth auth `json:"auth"`
	}
	type model struct {
		Name string `json:"name"`
	}
	settings := struct {
		Security *security `json:"security,omitempty"`
		Model    *model    `json:"model,omitempty"`
	}{}
	if selected := userAuthType(userSettingsPath(env, workdir)); selected != "" {
		settings.Security = &security{Auth: auth{SelectedType: selected}}
	}
	if job.Model != "" && job.Model != DefaultModel {
		settings.Model = &model{Name: job.Model}
	}
	if settings.Security == nil && settings.Model == nil {
		return "", nil
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("render the job's settings: %w", err)
	}
	return string(data), nil
}

// The CLI resolves its user directory, where the login and the settings
// file live, through these (1.0.0-preview.2): QWEN_CONFIG_DIR names it
// outright; else it is QWEN_CLI_HOME or the home directory under the name
// QWEN_CONFIG_DIR_NAME gives, .qwen by default.
const (
	configDirVar     = "QWEN_CONFIG_DIR"
	cliHomeVar       = "QWEN_CLI_HOME"
	homeVar          = "HOME"
	configDirNameVar = "QWEN_CONFIG_DIR_NAME"
	defaultDirName   = ".qwen"
	settingsFile     = "settings.json"
)

// userSettingsPath is the user's settings file, resolved from the
// environment the CLI runs with as the CLI resolves it: QWEN_CONFIG_DIR
// when it names a directory, a relative one joined to workdir, the CLI's
// cwd; else QWEN_CLI_HOME, else HOME, under the directory's name, which
// must be a plain name. With no directory named it is "".
func userSettingsPath(env []string, workdir string) string {
	dir := envValue(env, configDirVar)
	if dir == "" {
		name := defaultDirName
		if n := envValue(env, configDirNameVar); n != "" && n != "." && n != ".." && !strings.ContainsAny(n, `/\`) {
			name = n
		}
		if dir = envValue(env, cliHomeVar); dir == "" {
			if dir = envValue(env, homeVar); dir == "" {
				return ""
			}
		}
		dir = filepath.Join(dir, name)
	}
	return filepath.Join(resolveIn(workdir, dir), settingsFile)
}

// resolveIn makes path absolute the way the CLI's cwd does: an absolute
// path is cleaned, a relative one is joined to base.
func resolveIn(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

// envValue is the last value env gives name, the one a process keeps: ""
// when it is unset or empty.
func envValue(env []string, name string) string {
	prefix := name + "="
	value := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			value = strings.TrimPrefix(kv, prefix)
		}
	}
	return value
}

// userAuthType reads security.auth.selectedType from the user's settings
// file, the one value of it a headless job needs: it names the login. An
// absent file, one that does not parse, or one without the key reads as "",
// and the CLI then takes its default auth type. Nothing else of the file
// is read.
func userAuthType(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	data = bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	var file struct {
		Security struct {
			Auth struct {
				SelectedType string `json:"selectedType"`
			} `json:"auth"`
		} `json:"security"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		// The CLI strips a file's comments before it parses one
		// (strip-json-comments, then JSON.parse).
		if json.Unmarshal(stripJSONComments(data), &file) != nil {
			return ""
		}
	}
	return file.Security.Auth.SelectedType
}

// stripJSONComments drops the // and /* */ comments outside strings and
// leaves every other byte where it is, as the CLI's own strip-json-comments
// does; text it cannot close (a string, a comment) is left for the parser
// to refuse.
func stripJSONComments(src []byte) []byte {
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '"':
			j := i + 1
			for j < len(src) && src[j] != '"' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(src) {
				return append(out, src[i:]...)
			}
			out = append(out, src[i:j+1]...)
			i = j + 1
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			for i += 2; i+1 < len(src) && (src[i] != '*' || src[i+1] != '/'); i++ {
			}
			out = append(out, ' ')
			i = min(i+2, len(src))
		default:
			out = append(out, c)
			i++
		}
	}
	return out
}

// The stream's shape lives here and nowhere else. It is qwen's Claude
// Code-compatible stream-json, checked against a live run of 1.0.0-preview.1
// (testdata/normal.jsonl is that run, redacted): types, subtypes, block
// types and usage keys below are the ones that run printed.
const (
	typeSystem    = "system"
	typeAssistant = "assistant"
	typeUser      = "user"
	typeResult    = "result"
	typeError     = "error"

	subtypeInit = "init"

	blockText       = "text"
	blockToolUse    = "tool_use"
	blockToolResult = "tool_result"

	usageInput  = "input_tokens"
	usageOutput = "output_tokens"
	usageCached = "cache_read_input_tokens"
)

// lineJSON is one line of the stream: one JSON object per line, whose
// type says what it carries. Only the fields the adapter reads are
// declared.
type lineJSON struct {
	Usage     json.RawMessage `json:"usage"`
	NumTurns  json.RawMessage `json:"num_turns"`
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	IsError   bool            `json:"is_error"`
	Result    string          `json:"result"`
	SessionID string          `json:"session_id"`
	Message   messageJSON     `json:"message"`
	Errors    []string        `json:"errors"`
	ErrorCode string          `json:"error_code"`
}

type messageJSON struct {
	Content    []blockJSON     `json:"content"`
	StopReason json.RawMessage `json:"stop_reason"`
	Usage      json.RawMessage `json:"usage"`
}

// complete reports whether the message is a finished one: partial lines
// carry a null stop_reason and zeroed usage.
func (m messageJSON) complete() bool {
	s := bytes.TrimSpace(m.StopReason)
	return len(s) > 0 && !bytes.Equal(s, []byte("null"))
}

type blockJSON struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
}

// ParseEvent implements adapter.Adapter: one line of stream-json turned
// into one progress event.
//
//	tool_use    → tool-call start (the name)
//	tool_result → tool-call end (the id of the call it ends)
//	text block  → assistant message
//	init, result session_id → session id; the result's carries the final text
//	error result, or a plain line naming a known failure → an error event
//
// An assistant line that both speaks and calls a tool is its tool call.
// Tokens are counted from finished assistant messages (stop_reason set;
// partial lines carry zeroed usage) and never from the result line, whose
// usage is zeroed, so a run is not counted twice. Unknown and malformed
// lines are ignored, never fatal.
func (a *Adapter) ParseEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err != nil {
		return textEvent(string(trimmed))
	}
	switch lj.Type {
	case typeSystem:
		if lj.Subtype != subtypeInit || lj.SessionID == "" {
			return adapter.Event{}, false
		}
		return adapter.Event{Kind: adapter.EvSession, SessionID: lj.SessionID}, true
	case typeAssistant:
		ev, ok := assistantEvent(lj.Message.Content)
		if lj.Message.complete() {
			if u := messageUsage(lj.Message.Usage); u != nil {
				ev.Usage = u
				if !ok {
					ev.Kind, ok = adapter.EvUsage, true
				}
			}
		}
		return ev, ok
	case typeUser:
		return toolEnd(lj.Message.Content)
	case typeResult:
		ev, ok := resultEvent(lj)
		ev.Usage = resultUsage(lj)
		if !ok && ev.Usage != nil {
			ev.Kind, ok = adapter.EvUsage, true
		}
		return ev, ok
	default:
		return adapter.Event{}, false
	}
}

// ParseErrEvent implements adapter.Adapter: one line of stderr. Plain
// text sorts by the phrase table; the CLI's JSON there is an error result
// or an error object. Anything else — a banner, a warning, a progress
// note — is not the run's business.
func (a *Adapter) ParseErrEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err == nil && lj.Type != "" {
		switch lj.Type {
		case typeResult:
			if ev, ok := resultEvent(lj); ok && ev.Kind == adapter.EvError {
				ev.Usage = resultUsage(lj)
				return ev, true
			}
		case typeError:
			return textEvent(string(trimmed))
		}
		return adapter.Event{}, false
	}
	return textEvent(string(trimmed))
}

func assistantEvent(blocks []blockJSON) (adapter.Event, bool) {
	for _, b := range blocks {
		if b.Type == blockToolUse {
			return adapter.Event{Kind: adapter.EvToolStart, Text: b.Name, Args: adapter.ToolArgs(b.Input)}, true
		}
	}
	for _, b := range blocks {
		if b.Type == blockText && b.Text != "" {
			return adapter.Event{Kind: adapter.EvMessage, Text: b.Text}, true
		}
	}
	return adapter.Event{}, false
}

func toolEnd(blocks []blockJSON) (adapter.Event, bool) {
	for _, b := range blocks {
		if b.Type == blockToolResult {
			return adapter.Event{Kind: adapter.EvToolEnd, Text: b.ToolUseID}, true
		}
	}
	return adapter.Event{}, false
}

// resultEvent reads the final line. An error result is an error event
// sorted by its text (unknown text stays ErrOther); a success result is
// the session event with the final text in tow. A quota result has no
// result field: its errors[] and error_code carry the failure, so they are
// read before the result and subtype fallbacks. An HTTP 402 billing_error
// carrying a future quota.reset_at is the subscription's weekly window and
// sorts as a limit until that reset; a 402 with no usable reset_at stays a
// spent balance.
func resultEvent(lj lineJSON) (adapter.Event, bool) {
	if lj.IsError || strings.HasPrefix(lj.Subtype, "error") {
		text := lj.Result
		if errs := strings.Join(lj.Errors, "; "); errs != "" {
			text = errs
		}
		if text == "" {
			text = lj.Subtype
		}
		classify := text
		if lj.ErrorCode != "" {
			classify += " " + lj.ErrorCode
		}
		ev, ok := textEvent(classify)
		if !ok {
			ev = adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther}
		}
		ev.Text = text
		switch ev.ErrorKind {
		case adapter.ErrBalance:
			if until := resetAt(lj.Errors); until != "" {
				if t, err := time.Parse(time.RFC3339, until); err == nil && t.After(now()) {
					ev.ErrorKind = adapter.ErrLimit
					ev.LimitUntil = until
				}
			}
		case adapter.ErrLimit:
			if until := resetAt(lj.Errors); until != "" {
				ev.LimitUntil = until
			}
		}
		return ev, true
	}
	if lj.SessionID != "" {
		return adapter.Event{Kind: adapter.EvSession, SessionID: lj.SessionID, Text: lj.Result}, true
	}
	if lj.Result != "" {
		return adapter.Event{Kind: adapter.EvMessage, Text: lj.Result}, true
	}
	return adapter.Event{}, false
}

// now is the clock quota error classification compares a reset time against;
// tests pin it.
var now = time.Now

// resetAt reads quota.reset_at (unix seconds) from the JSON object that
// follows the status prefix in an errors[] string ("HTTP 402: {...}") and
// returns it as RFC3339 UTC; "" when none is there or it is malformed.
func resetAt(errs []string) string {
	for _, e := range errs {
		i := strings.Index(e, "{")
		if i < 0 {
			continue
		}
		var body struct {
			Error struct {
				Quota struct {
					ResetAt float64 `json:"reset_at"`
				} `json:"quota"`
			} `json:"error"`
		}
		if json.NewDecoder(strings.NewReader(e[i:])).Decode(&body) != nil {
			continue
		}
		if at := body.Error.Quota.ResetAt; at > 0 && at < 1<<40 {
			return time.Unix(int64(at), 0).UTC().Format(time.RFC3339)
		}
	}
	return ""
}

var resetInTokenRe = regexp.MustCompile(`(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m)\b`)

var resetInUnits = map[string]time.Duration{
	"d": 24 * time.Hour, "day": 24 * time.Hour, "days": 24 * time.Hour,
	"h": time.Hour, "hr": time.Hour, "hrs": time.Hour,
	"hour": time.Hour, "hours": time.Hour,
	"m": time.Minute, "min": time.Minute, "mins": time.Minute,
	"minute": time.Minute, "minutes": time.Minute,
}

// resetIn reads qwen's "reset in 1 day and 9 hours" span as an RFC3339 UTC
// instant. A span with no readable number-unit pair is unknown.
func resetIn(text string, at time.Time) string {
	lower := strings.ToLower(text)
	i := strings.Index(lower, "reset in ")
	if i < 0 {
		return ""
	}
	span := lower[i+len("reset in "):]
	if j := strings.IndexAny(span, ".\n"); j >= 0 {
		span = span[:j]
	}
	var total time.Duration
	for _, m := range resetInTokenRe.FindAllStringSubmatch(span, -1) {
		n, _ := strconv.Atoi(m[1])
		total += time.Duration(n) * resetInUnits[m[2]]
	}
	if total <= 0 {
		return ""
	}
	return at.Add(total).UTC().Format(time.RFC3339)
}

// errorPhrases is conservative on purpose: one table sorts both the CLI's
// verdict and stderr, which also carries chatter ("rate limited,
// retrying"), so only whole failure phrases are here.
// The HTTP 402 billing_error result line (errors[] with error_code
// insufficient_quota) is verified against a real failure by the
// failure-weekly-limit fixture: with quota.reset_at it is the subscription's
// weekly window (the qwen UI showed "week limit reached" with the same reset
// time), so resultEvent sorts it as a limit until that reset. The
// weekly-credits wording and its relative reset come from another live
// failure. The remaining phrases are still UNVERIFIED against the real CLI,
// a best understanding and not seen output.
var errorPhrases = []adapter.ErrorPhrase{
	// The session --resume named is gone (§5.6): a fresh run, not another resume.
	{Kind: adapter.ErrResumeFailed, Phrase: "session not found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "no session found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "no conversation found"},
	{Kind: adapter.ErrResumeFailed, Phrase: "conversation not found"},
	// A 402 sorts as a spent balance (§8) here, ahead of the quota rows
	// since its text also says insufficient_quota and first match wins;
	// textEvent turns one with a usable quota.reset_at into a limit.
	{Kind: adapter.ErrBalance, Phrase: "http 402"},
	{Kind: adapter.ErrBalance, Phrase: "billing_error"},
	{Kind: adapter.ErrBalance, Phrase: "insufficient credits"},
	// The account's quota window (§8).
	{Kind: adapter.ErrLimit, Phrase: "usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "rate limit exceeded"},
	{Kind: adapter.ErrLimit, Phrase: "rate limit reached"},
	{Kind: adapter.ErrLimit, Phrase: "quota exceeded"},
	{Kind: adapter.ErrLimit, Phrase: "exceeded your quota"},
	{Kind: adapter.ErrLimit, Phrase: "insufficient_quota"},
	{Kind: adapter.ErrLimit, Phrase: "weekly credits"},
	{Kind: adapter.ErrLimit, Phrase: "too many requests"},
	// The CLI's login (§8).
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
	{Kind: adapter.ErrAuth, Phrase: "not logged in"},
	{Kind: adapter.ErrAuth, Phrase: "authentication failed"},
	{Kind: adapter.ErrAuth, Phrase: "authentication required"},
	{Kind: adapter.ErrAuth, Phrase: "unauthorized"},
	{Kind: adapter.ErrAuth, Phrase: "token expired"},
	// The vendor not answering, retried as infra with no strike. A 5xx is
	// "[API Error: <message>]"
	// (https://github.com/QwenLM/qwen-code/blob/main/packages/core/src/utils/errorParsing.ts,
	// read 2026-12-16), the message beginning with the status
	// (https://github.com/openai/openai-node/blob/master/src/core/error.ts,
	// read 2026-12-16: `${status} ${msg}`). A time-out is "Request timeout
	// after <n>s. Try reducing input length or increasing timeout in
	// config."
	// (https://github.com/QwenLM/qwen-code/blob/main/packages/core/src/core/openaiContentGenerator/errorHandler.ts,
	// read 2026-12-16). No source says the service as a whole is
	// overloaded, so none cools the account.
	{Kind: adapter.ErrInfra, Phrase: "[api error: 500 "},
	{Kind: adapter.ErrInfra, Phrase: "[api error: 502 "},
	{Kind: adapter.ErrInfra, Phrase: "[api error: 503 "},
	{Kind: adapter.ErrInfra, Phrase: "[api error: 504 "},
	{Kind: adapter.ErrInfra, Phrase: "[api error: 529 "},
	{Kind: adapter.ErrInfra, Phrase: "try reducing input length or increasing timeout in config"},
}

// textEvent sorts one piece of text. Text that names nothing is not an
// event; callers that know the text is a failure fall back to ErrOther. A
// quota error carries its reset whether it arrived in a result's errors[] or
// as a plain error line.
func textEvent(text string) (adapter.Event, bool) {
	ev, ok := adapter.PhraseEvent(errorPhrases, text, now(), limitReset)
	if ev.ErrorKind == adapter.ErrBalance {
		if until := resetAt([]string{text}); until != "" {
			if t, err := time.Parse(time.RFC3339, until); err == nil && t.After(now()) {
				ev.ErrorKind = adapter.ErrLimit
				ev.LimitUntil = until
			}
		}
	}
	return ev, ok
}

// limitReset is a limit text's reset: its quota.reset_at, else its
// "reset in" span.
func limitReset(text string, at time.Time) string {
	if until := resetAt([]string{text}); until != "" {
		return until
	}
	return resetIn(text, at)
}

// messageUsage reads one finished assistant message's usage, the only place
// the stream carries token counts: the result line's usage is zeroed.
// Cached input is a breakdown of input (qwen's input_tokens already
// includes cache_read_input_tokens), so it never exceeds it (the opencode
// fix, a81915b).
func messageUsage(raw json.RawMessage) *adapter.Usage {
	u := adapter.ParseUsage(raw, usageInput, usageOutput, usageCached, "", "")
	if u != nil && u.CachedInputTokens != nil {
		if u.InputTokens == nil {
			u.CachedInputTokens = nil
		} else if *u.CachedInputTokens > *u.InputTokens {
			n := *u.InputTokens
			u.CachedInputTokens = &n
		}
	}
	return u
}

// resultUsage reads the result line: its token counts are zeroed, so only
// the turn count is taken, and the tokens come from the assistant messages.
func resultUsage(lj lineJSON) *adapter.Usage {
	var u *adapter.Usage
	var turns int64
	if len(lj.NumTurns) > 0 && json.Unmarshal(lj.NumTurns, &turns) == nil && turns >= 0 {
		if u == nil {
			u = &adapter.Usage{}
		}
		u.Add(adapter.Calls(turns))
	}
	return u
}

// ResultText implements adapter.Adapter: the final text is the result
// line's, which its session event carries. A stream that never reached a
// result falls back to the last assistant message.
func (a *Adapter) ResultText(events []adapter.Event) string {
	result, lastMessage := "", ""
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
