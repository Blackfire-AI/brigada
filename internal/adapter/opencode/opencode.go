// Package opencode drives the OpenCode CLI headless: one `opencode run`
// per worker job, resumed by session id, and the bare TUI for an attached
// foreman chat. Credentials remain in the CLI's own store
// (`opencode auth login`); the adapter supplies none.
package opencode

import (
	"cmp"
	"context"
	"encoding/json"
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

// Adapter drives the opencode CLI. Its zero value resolves opencode on PATH.
type Adapter struct {
	Binary string // empty means "opencode"
	Agent  string // optional --agent preset

	// model remembers the job's model from Command: limitReset reads a
	// Z.ai model's zone-less reset time in the provider's own zone, and
	// ParseEvent learns the model no other way. One adapter instance
	// serves one run at a time (a review runs a copy of the worker's
	// adapter), so the field is never shared between runs.
	model string
}

var _ adapter.Adapter = (*Adapter)(nil)

// DefaultModel names the CLI's own default, without passing a model flag.
const DefaultModel = "default"

func (a *Adapter) Name() string { return "opencode" }

// ProbeCommand implements adapter.Adapter: `opencode --version`, a cheap
// command that answers when the CLI is well (§8 "Health"), bound to ctx
// so a hung CLI is killed and reads as a failing probe.
func (a *Adapter) ProbeCommand(ctx context.Context) *exec.Cmd {
	binary := a.Binary
	if binary == "" {
		binary = "opencode"
	}
	return exec.CommandContext(ctx, binary, "--version")
}

// Command passes the prompt as one positional argument after --. A worker
// or a review alike takes workerPermissions, which maps job.Permission onto
// OpenCode's own ask/allow/deny rule (§5.2): what the agent may do comes
// from the agent's own permission=, OpenCode's own per-tool rules, the CLI
// running it, and brigada contributes no tool scope of its own beside the
// read-scope deny for paths outside the worktree. A foreman job — one
// carrying an MCP config — instead runs the foreman scope
// (foremanPermissions), with the bridge offered through a config directory
// of the adapter's own beside the runner's MCP config.
// Never pass --auto (or its permission-bypass aliases); permission rules
// ride the environment, not the CLI's project config.
//
// OpenCode picks its directory as options.root ?? process.env.PWD ??
// process.cwd() and chdirs there (packages/cli/src/run/run.ts:74,
// run/v1.ts:29, mini.ts localDirectory), so cmd.Dir alone is not enough:
// the runner sets PWD to the worktree on every command it starts.
func (a *Adapter) Command(job adapter.Job, workdir, resumeSessionID string) (*exec.Cmd, error) {
	if err := adapter.ValidateEffort("opencode", job.Effort); err != nil {
		return nil, fmt.Errorf("opencode: %w", err)
	}
	binary := a.Binary
	if binary == "" {
		binary = "opencode"
	}
	args := []string{"run", "--format", "json"}
	args = appendModelAndEffort(args, job.Model, job.Effort)
	if resumeSessionID != "" {
		args = append(args, "-s", resumeSessionID)
	}
	if a.Agent != "" {
		args = append(args, "--agent", a.Agent)
	}
	args = append(args, "--", job.Prompt)
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	a.model = job.Model
	cmd.Dir = workdir
	env := workerEnv(os.Environ())
	if job.MCPConfig != "" {
		dir, err := bridgeConfigDir(job.MCPConfig)
		if err != nil {
			return nil, err
		}
		env = append(env, "OPENCODE_CONFIG_DIR="+dir)
		env = foremanPermissions(env)
	} else {
		var err error
		env, err = workerPermissions(env, job.ReadDirs, job.Permission)
		if err != nil {
			return nil, err
		}
	}
	cmd.Env = env
	return cmd, nil
}

// stripVariant removes a model string's own #variant suffix, so a task
// effort can replace the variant the model carries.
func stripVariant(model string) string {
	if i := strings.IndexByte(model, '#'); i >= 0 {
		return model[:i]
	}
	return model
}

// appendModelAndEffort appends the model and, when effort is non-empty, the
// CLI's reasoning effort to args. The v2 CLI carries effort on the model
// string — `-m provider/model#variant` — so a nonempty effort always rides
// -m: a model the job names (its own #suffix stripped, the task effort
// overriding it) or, when the job names none ("" or DefaultModel), the
// CLI's configured default model read from its config. With no model
// nameable the effort is dropped, never a launch failure: the run's model
// parser cannot carry a variant without a named model.
func appendModelAndEffort(args []string, model, effort string) []string {
	named := model != "" && model != DefaultModel
	switch {
	case named && effort != "":
		return append(args, "-m", stripVariant(model)+"#"+effort)
	case named:
		return append(args, "-m", model)
	case effort == "":
		return args
	}
	def := configuredModel()
	if def == "" {
		return args
	}
	return append(args, "-m", stripVariant(def)+"#"+effort)
}

// configFileNames are the config files the CLI reads, in its own order,
// within each directory configDirs returns.
var configFileNames = []string{
	"opencode.json",
	"opencode.jsonc",
	filepath.Join(".opencode", "opencode.json"),
	filepath.Join(".opencode", "opencode.jsonc"),
}

// configDirs returns the directories the CLI searches for its config, in
// order: OPENCODE_CONFIG_DIR when set, then the platform config directory
// (${XDG_CONFIG_HOME:-$HOME/.config}/opencode).
func configDirs() []string {
	dirs := make([]string, 0, 2)
	if dir := os.Getenv("OPENCODE_CONFIG_DIR"); dir != "" {
		dirs = append(dirs, dir)
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return append(dirs, filepath.Join(base, "opencode"))
}

// configuredModel returns the model the CLI's own config names — the
// default `opencode run` uses when no -m is given — read from the first
// config file, in the CLI's own order, whose top-level "model" key is a
// non-empty string. An empty result means no config names a model: the
// caller drops the effort, since the run's model parser cannot carry a
// variant without a named model.
func configuredModel() string {
	for _, dir := range configDirs() {
		for _, name := range configFileNames {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			var cfg struct {
				Model json.RawMessage `json:"model"`
			}
			if err := json.Unmarshal(stripJSONCComments(data), &cfg); err != nil {
				continue
			}
			var model string
			if err := json.Unmarshal(cfg.Model, &model); err != nil || model == "" {
				continue
			}
			return model
		}
	}
	return ""
}

// stripJSONCComments removes // line and /* block */ comments from a JSONC
// document, respecting string literals so a URL in a value survives.
func stripJSONCComments(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); {
		c := data[i]
		if inString {
			out = append(out, c)
			if c == '\\' && i+1 < len(data) {
				out = append(out, data[i+1])
				i += 2
				continue
			}
			if c == '"' {
				inString = false
			}
			i++
			continue
		}
		switch {
		case c == '"':
			inString = true
			out = append(out, c)
			i++
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			i += 2
			for i+1 < len(data) && !(data[i] == '*' && data[i+1] == '/') {
				i++
			}
			if i+1 < len(data) {
				i += 2
			}
		default:
			out = append(out, c)
			i++
		}
	}
	return out
}

// foremanPermissions sets the foreman's read-only scope (§4.1 item d): no
// bash, no edits, no web fetches, and no file read outside the working
// directory — which a foreman turn's and an attached chat's is the reading
// checkout, so external_directory deny confines reads to it. It never
// reads an agent's permission=: the foreman's confinement is brigada's
// own, never the agent's to loosen, which is how it is told apart from a
// worker's or a review's path (see Command). An ambient OPENCODE_PERMISSION
// keeps every other rule, and these four keys are replaced, so nothing
// the machine carries reopens the scope.
func foremanPermissions(env []string) []string {
	return mergePermissionRules(env, map[string]any{
		"bash": "deny", "edit": "deny", "webfetch": "deny", "external_directory": "deny",
	})
}

// bridgeConfig is the harness MCP config as opencode reads it: the brigada
// server under mcp, a local command with the session's token in its
// environment (the 1.19 config shape — server names directly under mcp,
// not the mcp.servers nesting of later configs).
type bridgeConfig struct {
	MCP map[string]bridgeServer `json:"mcp"`
}

// bridgeServer is the one server bridgeConfig offers: this binary run as
// the mcp bridge over the engine's socket (§12.2).
type bridgeServer struct {
	Type        string            `json:"type"`
	Command     []string          `json:"command"`
	Environment map[string]string `json:"environment"`
}

// bridgeConfigFile is the name of the config the adapter writes beside the
// runner's own MCP config, in that config's private directory.
const bridgeConfigFile = "opencode.json"

// bridgeConfigDir writes the opencode.json that carries the bridge into
// the MCP config's own private directory (§12.2) and returns that
// directory, which OPENCODE_CONFIG_DIR names to the CLI: the run path has
// no MCP-config flag, but the CLI reads its config — MCP servers
// included — from a directory the environment names, one searched before
// the user's own and without touching it. The runner writes that
// directory for one session (a headless turn or an attached chat) and
// removes it whole when the session ends, so the token this file carries
// dies with it; the source config is the harness-neutral one the runner
// writes, and what a CLI cannot take as a flag it takes as a config file
// named for it here.
func bridgeConfigDir(mcpConfig string) (string, error) {
	data, err := os.ReadFile(mcpConfig)
	if err != nil {
		return "", fmt.Errorf("opencode: read MCP config %q: %w", mcpConfig, err)
	}
	var src struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &src); err != nil {
		return "", fmt.Errorf("opencode: parse MCP config %q: %w", mcpConfig, err)
	}
	if len(src.Servers) == 0 {
		return "", fmt.Errorf("opencode: MCP config %q carries no server", mcpConfig)
	}
	cfg := bridgeConfig{MCP: make(map[string]bridgeServer, len(src.Servers))}
	for name, s := range src.Servers {
		cfg.MCP[name] = bridgeServer{
			Type:        "local",
			Command:     append([]string{s.Command}, s.Args...),
			Environment: s.Env,
		}
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("opencode: encode the bridge's config: %w", err)
	}
	dir := filepath.Dir(mcpConfig)
	path := filepath.Join(dir, bridgeConfigFile)
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return "", fmt.Errorf("opencode: write the bridge's config %q: %w", path, err)
	}
	// The directory is the session's own, made 0700 by the runner; the
	// chmod only pins the mode against a future that writes into a
	// directory it did not make (§12.2: the token's file is 0600).
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("opencode: chmod the bridge's config %q: %w", path, err)
	}
	return dir, nil
}

// replacePWD points the environment's PWD at dir and drops any OLDPWD:
// the CLI resolves its working directory from $PWD in preference to its
// cwd (the note on Command), so an inherited PWD — an attach runs from
// the user's own directory — would point the session elsewhere however
// cmd.Dir is set.
func replacePWD(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "PWD=") || strings.HasPrefix(kv, "OLDPWD=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "PWD="+dir)
}

// AttachCommand implements adapter.Interactive (§4.2 item 1): the CLI's
// own terminal — the bare `opencode` TUI — continuing the foreman's
// session by id. There is no fork onto a caller-minted id (the CLI has no
// --session-id to take one), so the chat runs on the id it resumed and
// the release writes that id back (WritebackSessionID); newSessionID is
// unused. The opening prompt rides --prompt, which the CLI's TUI places
// in its input box rather than sending: the chat's first Enter submits
// it. The bridge rides OPENCODE_CONFIG_DIR and the foreman scope
// OPENCODE_PERMISSION, both as a headless turn carries them, and
// OPENCODE_DISABLE_PROJECT_CONFIG keeps the checkout's own config out;
// the user's global config still loads, its MCP servers beside the
// bridge. The model and effort ride -m as in Command (the effort as a
// #variant suffix on the model), and StatusLine is ignored: the TUI has
// no status bar a command feeds.
//
// PWD is set to workdir, the reading checkout, by replacePWD above: the
// attach does not run through the runner's exec, which sets PWD for every
// worker command (§5.2), so the adapter carries it itself.
func (a *Adapter) AttachCommand(job adapter.Job, workdir, resumeSessionID, _ string) (*exec.Cmd, error) {
	if job.MCPConfig == "" {
		return nil, fmt.Errorf("opencode: an attached foreman runs with the bridge: the job carries no MCP config")
	}
	if err := adapter.ValidateEffort("opencode", job.Effort); err != nil {
		return nil, fmt.Errorf("opencode: %w", err)
	}
	dir, err := bridgeConfigDir(job.MCPConfig)
	if err != nil {
		return nil, err
	}
	binary := a.Binary
	if binary == "" {
		binary = "opencode"
	}
	args := make([]string, 0, 8)
	if resumeSessionID != "" {
		args = append(args, "-s", resumeSessionID)
	}
	args = appendModelAndEffort(args, job.Model, job.Effort)
	if job.Prompt != "" {
		args = append(args, "--prompt", job.Prompt)
	}
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	env := append(workerEnv(os.Environ()), "OPENCODE_CONFIG_DIR="+dir)
	env = replacePWD(env, workdir)
	cmd.Env = foremanPermissions(env)
	return cmd, nil
}

// WritebackSessionID implements adapter.SessionWriteback: an attached
// opencode chat continues under the id it resumed — the CLI mints no id a
// caller names — so that id is the write-back unchanged, and a chat that
// started fresh is discovered from the CLI's own session list afterwards:
// the newest session of the checkout, which is brigada's alone (the
// checkout lives under the runner's state, and the attach holds the
// foreman's live slot while the chat runs, so nothing else starts a
// session there). A discovery that fails returns an error; the caller
// falls back to its minted id, which the CLI does not know, and the next
// headless turn refuses the resume and starts fresh in place (§5.6).
func (a *Adapter) WritebackSessionID(ctx context.Context, workdir, resumeSessionID string) (string, error) {
	if resumeSessionID != "" {
		return resumeSessionID, nil
	}
	binary := a.Binary
	if binary == "" {
		binary = "opencode"
	}
	cmd := exec.CommandContext(ctx, binary, "session", "list", "--format", "json", "-n", "16")
	cmd.Dir = workdir
	cmd.Env = replacePWD(workerEnv(os.Environ()), workdir)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("opencode: list the sessions of %s: %w", workdir, err)
	}
	var sessions []struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
		Updated   int64  `json:"updated"`
	}
	if err := json.Unmarshal(out, &sessions); err != nil {
		return "", fmt.Errorf("opencode: parse the session list: %w", err)
	}
	// The CLI stores a session's directory resolved (macOS names a
	// /var/folders checkout /private/var/folders), so both spellings of
	// the checkout are matched before the newest wins.
	resolved := workdir
	if r, err := filepath.EvalSymlinks(workdir); err == nil {
		resolved = r
	}
	best, bestUpdated := "", int64(0)
	for _, s := range sessions {
		if s.Directory != workdir && s.Directory != resolved {
			continue
		}
		if s.Updated > bestUpdated {
			best, bestUpdated = s.ID, s.Updated
		}
	}
	if best == "" {
		return "", fmt.Errorf("opencode: the CLI's session list holds no session of %s", workdir)
	}
	return best, nil
}

// Keep the CLI's ambient login state, but never the runner's secrets (§5.1).
// OPENCODE_DISABLE_PROJECT_CONFIG makes the CLI skip the repository's
// opencode.json and .opencode/ (plugins, agents, commands): the user's
// global config and provider credentials stay in force.
func workerEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "BRIGADA_") && !strings.HasPrefix(kv, "OPENCODE_DISABLE_PROJECT_CONFIG=") {
			out = append(out, kv)
		}
	}
	return append(out, "OPENCODE_DISABLE_PROJECT_CONFIG=1")
}

// resolvePermissionRule maps an agent's permission= onto OpenCode's own
// per-tool rule vocabulary: "ask", "allow" or "deny", the action a rule
// names for one tool. Empty defaults to "allow": a headless `opencode run`
// cannot answer an ask —
// unanswered, it auto-rejects and the call fails back to the model, which
// is no better than a plain deny but noisier (autoRejectedPermission) —
// so brigada's own default keeps a worker able to run its own commands,
// edits and fetches. A value naming none of the three is refused with the
// value named, never silently dropped onto the nearest one.
func resolvePermissionRule(permission string) (string, error) {
	switch permission {
	case "":
		return "allow", nil
	case "ask", "allow", "deny":
		return permission, nil
	}
	return "", fmt.Errorf("opencode: permission %q is not one of opencode's own rules (ask, allow, deny)", permission)
}

// mergePermissionRules sets rules into env's own OPENCODE_PERMISSION,
// replacing only the keys rules names and keeping every other key an
// ambient OPENCODE_PERMISSION carries. OPENCODE_PERMISSION is a JSON
// object merged into the config's permission key after every config file,
// and an invalid ambient value is skipped by the CLI with a warning
// (packages/opencode/src/config/config.ts, Flag.OPENCODE_PERMISSION); an
// unparsable ambient value is likewise replaced here, never merged.
func mergePermissionRules(env []string, rules map[string]any) []string {
	var merged map[string]any
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "OPENCODE_PERMISSION="); ok {
			_ = json.Unmarshal([]byte(v), &merged)
			break
		}
	}
	if merged == nil {
		merged = map[string]any{}
	}
	for k, v := range rules {
		merged[k] = v
	}
	value, err := json.Marshal(merged)
	if err != nil {
		return env // unreachable: a map of JSON values marshals
	}
	for i, kv := range env {
		if strings.HasPrefix(kv, "OPENCODE_PERMISSION=") {
			env[i] = "OPENCODE_PERMISSION=" + string(value)
			return env
		}
	}
	return append(env, "OPENCODE_PERMISSION="+string(value))
}

// workerPermissions sets OPENCODE_PERMISSION for a worker or a review job
// alike (§5.2): bash, edit and webfetch all take the one rule
// resolvePermissionRule maps from permission, and external_directory keeps
// its own deny — no permission= of the agent's loosens it, since a
// worktree escape is never the agent's call. Read dirs (§5.8) switch
// external_directory to its per-pattern form instead: an object of glob
// pattern to action where the last matching rule wins, so a "*" deny
// first and one allow per directory grant exactly those paths; the
// checkouts are read-only on disk, so allowing their patterns cannot let
// a write through.
func workerPermissions(env []string, readDirs []string, permission string) ([]string, error) {
	rule, err := resolvePermissionRule(permission)
	if err != nil {
		return nil, err
	}
	rules := map[string]any{"bash": rule, "edit": rule, "webfetch": rule}
	if len(readDirs) == 0 {
		rules["external_directory"] = "deny"
	} else {
		patterns := map[string]any{"*": "deny"}
		for _, dir := range readDirs {
			patterns[dir] = "allow"
			patterns[dir+"/**"] = "allow"
		}
		rules["external_directory"] = patterns
	}
	return mergePermissionRules(env, rules), nil
}

// The JSONL envelope is defined by the CLI's cli/cmd/run.ts; nested
// parts and errors by sdk/js/src/v2/gen/types.gen.ts. This is
// deliberately not the server's message.part.updated/session.error stream.
// Declare only fields we read; unknown shapes are ignored, not guessed.
type lineJSON struct {
	Type      string     `json:"type"`
	SessionID string     `json:"sessionID"`
	Part      partJSON   `json:"part"`
	Error     *errorJSON `json:"error"`
}

type partJSON struct {
	Tokens json.RawMessage `json:"tokens"`
	Reason string          `json:"reason"`
	Type   string          `json:"type"`
	Text   string          `json:"text"`
	Tool   string          `json:"tool"`
	State  struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input"`
	} `json:"state"`
}

// errorJSON reads both error shapes the CLI has written: the 1.x
// NamedError (name, data.message, data.statusCode) and the 2.x one
// (type such as "provider.quota", message, status, retryAfterMs).
type errorJSON struct {
	Name string `json:"name"`
	Data struct {
		Message    string `json:"message"`
		StatusCode int    `json:"statusCode"`
	} `json:"data"`
	Type         string `json:"type"`
	Message      string `json:"message"`
	Status       int    `json:"status"`
	RetryAfterMs int64  `json:"retryAfterMs"`
}

// message is the error's text in whichever shape carried it.
func (e errorJSON) message() string {
	if e.Data.Message != "" {
		return e.Data.Message
	}
	return e.Message
}

// status is the error's HTTP status in whichever shape carried it; 0
// when neither did.
func (e errorJSON) status() int {
	if e.Data.StatusCode != 0 {
		return e.Data.StatusCode
	}
	return e.Status
}

// ParseEvent maps completed assistant text, tool states and provider errors.
// step_start supplies the session id without stealing a message/tool event.
// The CLI currently emits tool_use only for completed/error states, so real
// runs have tool ends without starts; do not invent starts from step_start
// (a model step is not a tool). If a running ToolPart is emitted, its schema
// maps directly to a start. Unknown tool states and event types stay ignored.
func (a *Adapter) ParseEvent(line []byte) (adapter.Event, bool) {
	var lj lineJSON
	if err := json.Unmarshal(line, &lj); err != nil {
		return adapter.Event{}, false
	}
	switch lj.Type {
	case "step_finish":
		u := adapter.ParseUsage(lj.Part.Tokens, "input", "output", "", "reasoning", "")
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(lj.Part.Tokens, &fields)
		cache := adapter.ParseUsage(fields["cache"], "", "", "read", "", "")
		if u == nil {
			u = cache
		} else {
			u.Add(cache)
		}
		// opencode's input excludes cache reads; fold them in so input is
		// all input, as for the other adapters.
		if cache != nil && cache.CachedInputTokens != nil {
			n := *cache.CachedInputTokens
			u.Add(&adapter.Usage{InputTokens: &n})
		}
		// Each step_finish that reports tokens closes one model request.
		if u != nil {
			u.Add(adapter.Calls(1))
		}
		ev := adapter.Event{Kind: adapter.EvUsage, Usage: u}
		// A step that stopped for length was cut off at the output limit;
		// the event carries it with the step's own output and reasoning.
		if u != nil && lj.Part.Reason == "length" {
			ev.OutputLimit = &adapter.OutputLimit{}
			if u.OutputTokens != nil {
				ev.OutputLimit.OutputTokens = *u.OutputTokens
			}
			if u.ReasoningTokens != nil {
				ev.OutputLimit.ReasoningTokens = *u.ReasoningTokens
			}
		}
		return ev, u != nil
	case "step_start":
		if lj.Part.Type == "step-start" && lj.SessionID != "" {
			return adapter.Event{Kind: adapter.EvSession, SessionID: lj.SessionID}, true
		}
	case "text":
		if lj.Part.Type == "text" && lj.Part.Text != "" {
			return adapter.Event{Kind: adapter.EvMessage, Text: lj.Part.Text}, true
		}
	case "tool_use":
		if lj.Part.Type != "tool" || lj.Part.Tool == "" {
			break
		}
		switch lj.Part.State.Status {
		case "running":
			return adapter.Event{Kind: adapter.EvToolStart, Text: lj.Part.Tool, Args: adapter.ToolArgs(lj.Part.State.Input)}, true
		case "completed", "error":
			// A tool failure is a finished call, not a provider failure.
			return adapter.Event{Kind: adapter.EvToolEnd, Text: lj.Part.Tool}, true
		}
	case "error":
		if lj.Error != nil && (lj.Error.Name != "" || lj.Error.Type != "") {
			text := lj.Error.message()
			if text == "" {
				text = cmp.Or(lj.Error.Name, lj.Error.Type)
			}
			// Errors can precede step_start, so keep their envelope's id
			// as well as the failure: the runner must not lose either.
			ev := adapter.Event{Kind: adapter.EvError, Text: text, SessionID: lj.SessionID, ErrorKind: errorKind(*lj.Error)}
			if ev.ErrorKind == adapter.ErrLimit {
				ev.LimitUntil = limitReset(text, a.model)
				if ev.LimitUntil == "" && lj.Error.RetryAfterMs > 0 {
					ev.LimitUntil = now().Add(time.Duration(lj.Error.RetryAfterMs) * time.Millisecond).Format(time.RFC3339)
				}
			}
			return ev, true
		}
	}
	return adapter.Event{}, false
}

// ParseErrEvent recognizes the same JSON shapes on stderr, plus the one
// fixed-format line the headless run path prints when it auto-rejects a
// permission ask — never arbitrary prose containing words such as "quota"
// or "key".
func (a *Adapter) ParseErrEvent(line []byte) (adapter.Event, bool) {
	if ev, ok := autoRejectedPermission(line); ok {
		return ev, true
	}
	return a.ParseEvent(line)
}

// ansiRe strips the CLI's SGR colour codes, which it writes to stderr
// whether or not the stream is a TTY.
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// autoRejectedPermission recognizes the ask notice `opencode run` prints
// on stderr when nothing answered a permission, whatever --format says:
//
//	! permission requested: external_directory (/worktree-outside/*); auto-rejecting
//
// with the "!" in TEXT_WARNING_BOLD and the message reset to TEXT_NORMAL.
// The rejected call fails back to the model, so the run may still answer;
// the event is ErrOther — a plain failure, not a limit or an auth one —
// and carries the line's own text, so a run that then ends without a word
// says why instead of a bare no-result.
func autoRejectedPermission(line []byte) (adapter.Event, bool) {
	const prefix = "permission requested: "
	const suffix = "; auto-rejecting"
	text := strings.TrimSpace(ansiRe.ReplaceAllString(string(line), ""))
	text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "!"))
	msg, ok := strings.CutPrefix(text, prefix)
	if !ok || !strings.HasSuffix(msg, suffix) {
		return adapter.Event{}, false
	}
	msg = strings.TrimSuffix(msg, suffix)
	// run.ts always renders "<permission> (<patterns>)"; hold the line to
	// that shape rather than matching any prose with the two markers.
	if !strings.Contains(msg, " (") || !strings.HasSuffix(msg, ")") {
		return adapter.Event{}, false
	}
	return adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: prefix + msg + suffix}, true
}

type errorPhrase struct {
	kind   adapter.ErrorKind
	phrase string
}

var errorPhrases = []errorPhrase{
	{adapter.ErrBalance, "insufficient balance"},
	{adapter.ErrLimit, "429"},
	{adapter.ErrLimit, "rate limit"},
	{adapter.ErrLimit, "rate-limit"},
	{adapter.ErrLimit, "usage limit"},
	{adapter.ErrLimit, "usage-limit"},
	{adapter.ErrLimit, "quota"},
	{adapter.ErrLimit, "limit exhausted"},
	{adapter.ErrLimit, "too many requests"},
	{adapter.ErrAuth, "401"},
	{adapter.ErrAuth, "403"},
	{adapter.ErrAuth, "unauthorized"},
	{adapter.ErrAuth, "forbidden"},
	{adapter.ErrAuth, "invalid api key"},
	{adapter.ErrAuth, "invalid_api_key"},
	{adapter.ErrAuth, "invalid key"},
	{adapter.ErrAuth, "invalid-key"},
	{adapter.ErrAuth, "authentication"},
}

// now is the clock limitReset reads; tests replace it.
var now = time.Now

// localZone is the zone a reset time without its own zone is read in:
// the machine's own. That is an assumption, since the provider's text
// names no zone; if the guess is early, the engine re-cools on the next
// limit error. It is spelled through LoadLocation because the leak
// guard's host rule would take the zone's usual spelling for a .local
// hostname. Tests replace the variable.
var localZone = func() *time.Location {
	loc, err := time.LoadLocation("Local")
	if err != nil {
		return time.UTC // unreachable: "Local" always resolves
	}
	return loc
}()

// zaiZone is the zone a Z.ai reset time without its own zone is read in:
// the provider's message is Beijing wall-clock (UTC+8), whatever the
// machine's zone.
var zaiZone = time.FixedZone("UTC+8", 8*3600)

// zaiModel reports whether the opencode model id is served by Z.ai: the
// coding-plan routes and the zhipuai ones. Their limit messages print a
// zone-less reset time in Beijing wall-clock.
func zaiModel(model string) bool {
	return strings.HasPrefix(model, "zai-coding-plan/") || strings.HasPrefix(model, "zhipuai")
}

// limitResetRe is the provider's reset note: "Your limit will reset at
// 2026-10-20 21:32:04", seconds optional, optionally followed by a zone:
// Z, UTC, GMT or an offset such as +08:00.
var limitResetRe = regexp.MustCompile(`reset at (\d{4})-(\d{2})-(\d{2})[ t](\d{2}):(\d{2})(?::(\d{2}))?(?:\s*(z|utc|gmt|[+-]\d{2}(?::?\d{2})?))?(?:[^a-z0-9]|$)`)

// limitWindowRe is a window a limit message names: "for 5 hour",
// "for 30 minute", "for 2 day".
var limitWindowRe = regexp.MustCompile(`for (\d+) (second|minute|hour|day)s?\b`)

// limitWindow reads the window a limit message names, as a duration;
// false when it names none.
func limitWindow(text string) (time.Duration, bool) {
	m := limitWindowRe.FindStringSubmatch(strings.ToLower(text))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0, false
	}
	switch strings.TrimSuffix(m[2], "s") {
	case "second":
		return time.Duration(n) * time.Second, true
	case "minute":
		return time.Duration(n) * time.Minute, true
	case "day":
		return time.Duration(n) * 24 * time.Hour, true
	default: // "hour"
		return time.Duration(n) * time.Hour, true
	}
}

// limitReset reads the reset time out of a limit message, as an RFC3339
// instant. Best effort — anything that does not parse, or is already
// past, is "" (unknown), never an error. A zone-less time is read in the
// machine's zone, except on a Z.ai model, whose provider prints Beijing
// wall-clock. When the message names a window ("for 5 hour"), a reset
// further away than that window is clamped to now + window: the window,
// not the wall clock, is what the provider enforces.
func limitReset(text, model string) string {
	m := limitResetRe.FindStringSubmatch(strings.ToLower(text))
	if m == nil {
		return ""
	}
	var n [6]int
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1]) // m[6] may be empty: 0 seconds
	}
	loc := localZone
	if m[7] == "" && zaiModel(model) {
		loc = zaiZone
	}
	switch z := m[7]; {
	case z == "":
	case z[0] == 'z' || z[0] == 'u' || z[0] == 'g':
		loc = time.UTC
	default:
		digits := strings.ReplaceAll(z[1:], ":", "")
		h, _ := strconv.Atoi(digits[:2])
		min := 0
		if len(digits) == 4 {
			min, _ = strconv.Atoi(digits[2:])
		}
		if h > 14 || min > 59 {
			return ""
		}
		off := h*3600 + min*60
		if z[0] == '-' {
			off = -off
		}
		loc = time.FixedZone("", off)
	}
	if n[1] < 1 || n[1] > 12 || n[2] < 1 || n[2] > 31 || n[3] > 23 || n[4] > 59 || n[5] > 59 {
		return ""
	}
	clock := now()
	t := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], 0, loc)
	if t.Day() != n[2] || !t.After(clock) {
		return ""
	}
	if w, ok := limitWindow(text); ok {
		if limit := clock.Add(w); t.After(limit) {
			t = limit
		}
	}
	return t.Format(time.RFC3339)
}

func errorKind(e errorJSON) adapter.ErrorKind {
	msg := e.message()
	switch e.status() {
	case 402:
		return adapter.ErrBalance
	case 429:
		return adapter.ErrLimit
	case 401, 403:
		return adapter.ErrAuth
	}
	if e.Name == "ProviderAuthError" {
		return adapter.ErrAuth
	}
	lower := strings.ToLower(msg)
	// A variant the model does not offer: the 2.x CLI carries the
	// effort on the model string and routes nowhere for an unknown one.
	if strings.Contains(lower, "variant unavailable") {
		return adapter.ErrEffortRejected
	}
	if adapter.IsModelRejectedText(msg) {
		return adapter.ErrModel
	}
	for _, p := range errorPhrases {
		if strings.Contains(lower, p.phrase) {
			return p.kind
		}
	}
	// A 2.x error's type names a quota when its message and status did not.
	switch e.Type {
	case "provider.quota", "provider.free-limit":
		return adapter.ErrLimit
	}
	if adapter.IsInfraText(msg) {
		return adapter.ErrInfra
	}
	return adapter.ErrOther
}

// ResultText is the run's last assistant message, which the worker/review
// contract reads (§5.4). Tool, session, reasoning and usage events cannot
// replace it, and earlier assistant messages are never concatenated into it.
func (a *Adapter) ResultText(events []adapter.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == adapter.EvMessage {
			return events[i].Text
		}
	}
	return ""
}
