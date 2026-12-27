package claude

// The foreman's read scope (§4.1): the session's file tools — Read,
// Grep and Glob — read exactly one root, the reading checkout the
// session runs in, and are refused everywhere else. Permission rules
// cannot say that: their patterns are single paths with no negation,
// and a deny broad enough to cover the directories around the root
// covers the root too. The confinement is therefore a PreToolUse hook
// the session's settings carry: the hook runs before every call of the
// three tools — every agent's call, a subagent's included — and its
// exit-2 refusal is a block no allow rule lifts, not one the user's own
// settings, which an attach loads, can widen. The hook command is
// brigada itself, the readscope subcommand, with the allowed root as
// its one argument; cmd/brigada dispatches it.
//
// An attach also refuses the unregistered tools through a second group, even with the switch off.
//
// The hook fails closed: the CLI treats any PreToolUse exit other
// than 2 as non-blocking, so an unreadable payload, one that cannot
// be parsed, or a matched tool call with no path argument to judge is
// refused, never waved through. The settings also pin disableAllHooks
// to false. Except on macOS without a sign-in token, a headless job runs with
// CLAUDE_CONFIG_DIR naming a brigada-owned directory
// (internal/adapter/harnesshome) that holds two links to the user's
// sign-in file and session store and nothing of the user's settings,
// plugins, hooks, instructions or skills, so the user's own
// configuration is out of reach of a repository job and no settings
// file of theirs can switch every hook off (the sign-in is still the
// user's: the linked file or the ambient key variables). A headless
// job on macOS with no sign-in token, where the sign-in is keyed to the
// configuration directory, and an interactive attach keep the user's own directory
// and load the user's own settings, which could switch every hook
// off, and the flag's settings outrank them.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ReadScopeSubcommand is the brigada subcommand the read-scope hook
// runs. The session's settings name it; cmd/brigada dispatches it
// beside the command table, because no one calls it by hand.
const ReadScopeSubcommand = "readscope"

// readScopeMatcherPattern is the hook's tool matcher: the three file
// tools, anchored, so NotebookRead — which ends in Read and is denied
// outright headless and by hook in an attach — does not match.
const readScopeMatcherPattern = "^(Read|Grep|Glob)$"

// unregisteredTools are the names Claude Code 2.1.350 no longer registers:
// an attach leaves them off the deny list and refuses them by hook instead.
var unregisteredTools = []string{"NotebookRead", "MultiEdit"}

var unregisteredToolsMatcherPattern = "^(" + strings.Join(unregisteredTools, "|") + ")$"

// foremanSettingsWith renders the settings a foreman session runs
// under (§4.1), with the agent's read-scope switch (the per-agent
// read-scope= key, on by default): the read-scope hook on the file
// tools (an attach adds the unregistered-tools group in
// attachSettingsWith), with the status line beside it when one is
// set, and disableAllHooks pinned to false: a headless turn still
// passes --setting-sources user, but except on macOS without a sign-in
// token its
// CLAUDE_CONFIG_DIR names a brigada-owned directory
// (internal/adapter/harnesshome) holding two links to the user's
// sign-in file and session store and keeping the user's settings,
// plugins, hooks, instructions and skills out, so the user source
// there loads no settings file of the user's that could switch the
// hook off (the sign-in is still the user's: the linked file or the
// ambient key variables). A headless turn on macOS with no token and an
// attach keep
// the user's own directory and load their own settings, which could
// switch the hook off with a single key, and the flag's settings
// outrank theirs. Off installs no hook, and the settings keep only
// the status line and disableAllHooks. root is the session's allowed
// root, its working directory: the project's reading checkout, never
// brigada's own state, whose tokens and per-turn configs are not the
// foreman's to read.
func foremanSettingsWith(root, statusLine string, readScope bool) (string, error) {
	var readRoots []string
	if readScope {
		readRoots = []string{root}
	}
	return sessionSettingsJSON(readRoots, statusLine, "")
}

// attachSettingsWith adds the group refusing the unregistered tools
// against root to the foreman's settings, even when readScope is off.
func attachSettingsWith(root, statusLine string, readScope bool) (string, error) {
	var readRoots []string
	if readScope {
		readRoots = []string{root}
	}
	return sessionSettingsJSON(readRoots, statusLine, root)
}

// sessionSettingsJSON renders a session's settings: the read-scope hook
// over readRoots when there are any, the unregistered-tools hook over
// unregisteredRoot when set, the status line when one is given, and
// disableAllHooks pinned to false.
func sessionSettingsJSON(readRoots []string, statusLine, unregisteredRoot string) (string, error) {
	settings := foremanSettings{DisableAllHooks: false}
	var groups []readScopeGroup
	if len(readRoots) > 0 {
		command, err := scopeHookCommand(readRoots)
		if err != nil {
			return "", err
		}
		groups = append(groups, readScopeGroup{
			Matcher: readScopeMatcherPattern,
			Hooks:   []readScopeHook{{Type: "command", Command: command}},
		})
	}
	if unregisteredRoot != "" {
		command, err := scopeHookCommand([]string{unregisteredRoot})
		if err != nil {
			return "", err
		}
		groups = append(groups, readScopeGroup{
			Matcher: unregisteredToolsMatcherPattern,
			Hooks:   []readScopeHook{{Type: "command", Command: command}},
		})
	}
	if len(groups) > 0 {
		settings.Hooks = &foremanHooks{PreToolUse: groups}
	}
	if statusLine != "" {
		settings.StatusLine = &statusLineSettings{
			Type:            "command",
			Command:         statusLine,
			RefreshInterval: statusLineRefreshSeconds,
		}
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("encode the foreman session's settings: %w", err)
	}
	return string(encoded), nil
}

// foremanSettings is the settings JSON a foreman session carries: hooks
// switched on for the session whatever the user's own settings say, the
// hooks above unless switched off, and the status line on an attach.
type foremanSettings struct {
	DisableAllHooks bool                `json:"disableAllHooks"`
	Hooks           *foremanHooks       `json:"hooks,omitempty"`
	StatusLine      *statusLineSettings `json:"statusLine,omitempty"`
}

// foremanHooks is the settings' hooks table; the read scope is a
// PreToolUse hook, run before each matched tool call.
type foremanHooks struct {
	PreToolUse []readScopeGroup `json:"PreToolUse"`
}

// readScopeGroup is one matcher with its one command hook: the file
// tools or the unregistered tools.
type readScopeGroup struct {
	Matcher string          `json:"matcher"`
	Hooks   []readScopeHook `json:"hooks"`
}

// readScopeHook is the one command of the read scope.
type readScopeHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// statusLineSettings is the status bar entry of an attached session's
// settings (§10): the command the bar runs and how often it re-runs
// while the chat is idle.
type statusLineSettings struct {
	Type            string `json:"type"`
	Command         string `json:"command"`
	RefreshInterval int    `json:"refreshInterval"`
}

// scopeHookCommand builds the hook's shell command: brigada's own
// binary as the readscope subcommand, with one --root per allowed root,
// absolute and cleaned. The binary is the process brigada runs in — the
// runner for a headless turn, the attach client for a chat — the same
// one whose settings carry the hook. A binary or root that cannot be
// named is an error, never a session without the hook.
func scopeHookCommand(roots []string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find brigada's own binary for the scope hook: %w", err)
	}
	command := shellQuote(exe) + " " + ReadScopeSubcommand
	for _, root := range roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", fmt.Errorf("make the scope's root absolute: %w", err)
		}
		command += " --root " + shellQuote(filepath.Clean(abs))
	}
	return command, nil
}

// shellQuote quotes s for the shell the CLI runs hook commands with:
// single quotes around it, each single quote inside closed, escaped and
// reopened.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ReadScopeDeny decides one PreToolUse payload for the read scope: it
// reports whether the call's path arguments stay inside root, and the
// reason to refuse the call with when one does not. It fails closed —
// the CLI treats any exit other than 2 as non-blocking, so a payload
// that is not JSON, names no tool, names a tool the matcher does not
// match, or cannot be read into path arguments at all is refused: the
// scope is a boundary, and what cannot be judged does not pass. The
// one exception is a Grep or Glob with no path argument: they search
// the working directory, which is the root itself.
//
// Each path argument is read the way the CLI would read it: absolute,
// or against the payload's own working directory, with symlinks
// evaluated — so a path that reaches outside the root through a link,
// a .. segment or another spelling of the same directory (macOS /var
// against /private/var) is caught all the same.
func ReadScopeDeny(root string, payload []byte) (reason string, deny bool) {
	return ScopeDeny([]string{root}, payload)
}

// ScopeDeny is ReadScopeDeny over any number of roots — a path passes
// when it stays inside one of them. The first root stands in for a
// payload that names no working directory. No roots at all refuses
// every call.
func ScopeDeny(roots []string, payload []byte) (reason string, deny bool) {
	name := "read scope"
	var call hookCall
	if json.Unmarshal(payload, &call) != nil || call.ToolName == "" || len(roots) == 0 {
		return "brigada: the call cannot be read against the " + name + "; refusing it", true
	}
	base := call.Cwd
	if base == "" {
		base = roots[0]
	}
	scopes := make([]string, 0, len(roots))
	for _, root := range roots {
		scopes = append(scopes, resolveScopePath(root, root))
	}
	shown := strings.Join(scopes, ", ")
	paths, ok := readScopePaths(call.ToolName, call.ToolInput)
	if !ok {
		if slices.Contains(unregisteredTools, call.ToolName) {
			return fmt.Sprintf("brigada: this chat does not have the %s tool; refusing the call", call.ToolName), true
		}
		return fmt.Sprintf("brigada: the %s call's paths cannot be read against the %s (%s); refusing it", call.ToolName, name, shown), true
	}
	for _, arg := range paths {
		if arg == "" {
			continue
		}
		resolved := resolveScopePath(base, arg)
		if !insideAny(resolved, scopes) {
			return fmt.Sprintf("brigada: %s is outside the read scope (%s); this session reads only there", resolved, shown), true
		}
	}
	return "", false
}

// insideAny reports whether the resolved path is one of scopes or lies
// under one of them.
func insideAny(resolved string, scopes []string) bool {
	for _, scope := range scopes {
		if resolved == scope || strings.HasPrefix(resolved, scope+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// hookCall is the PreToolUse payload the CLI feeds the hook on stdin:
// the tool's name, the directory the session runs in, and the call's
// own arguments.
type hookCall struct {
	ToolName  string          `json:"tool_name"`
	Cwd       string          `json:"cwd"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// toolPathArgs is the path-carrying arguments of one file tool call:
// Read's file or notebook, Grep's and Glob's search path, and Glob's
// pattern, whose literal head is a path the rest is matched under.
type toolPathArgs struct {
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Path         string `json:"path"`
	Pattern      string `json:"pattern"`
}

// readScopePaths lists the path arguments one file tool call reads, and
// whether the call could be read at all: false refuses it. A tool the
// matcher does not name, an input that is not a JSON object, and a Read
// with no file to name are all unreadable — a Grep or a Glob with no
// path is not, for it searches the working directory, the root itself.
func readScopePaths(tool string, input json.RawMessage) ([]string, bool) {
	if tool != "Read" && tool != "Grep" && tool != "Glob" {
		return nil, false
	}
	var args toolPathArgs
	if len(input) == 0 || json.Unmarshal(input, &args) != nil {
		return nil, false
	}
	switch tool {
	case "Read":
		if args.FilePath == "" && args.NotebookPath == "" {
			return nil, false
		}
		return []string{args.FilePath, args.NotebookPath}, true
	case "Grep":
		return []string{args.Path}, true
	default: // Glob: the pattern's literal head is a path too
		return []string{args.Path, globLiteralHead(args.Pattern)}, true
	}
}

// globLiteralHead cuts a glob pattern at its first metacharacter and
// drops a head that names nothing beyond the working directory: what is
// left is a literal path the pattern's matches live under.
func globLiteralHead(pattern string) string {
	if i := strings.IndexAny(pattern, "*?[{"); i >= 0 {
		pattern = pattern[:i]
	}
	if pattern == "" || pattern == "." || pattern == "./" {
		return ""
	}
	return pattern
}

// resolveScopePath is p as the CLI would read it: absolute — against
// base when it is not — cleaned, and with symlinks evaluated. A path
// that does not exist keeps its missing tail and evaluates the deepest
// directory that does exist, so a missing file is judged where it
// sits, not read as the raw spelling.
func resolveScopePath(base, p string) string {
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, strings.TrimPrefix(p, dir))
		}
		if dir == string(filepath.Separator) || dir == "." || dir == "" {
			return p
		}
	}
}
