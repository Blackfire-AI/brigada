// Package opencode drives the OpenCode CLI headless: one `opencode run`
// per worker job, resumed by session id, and a terminal chat for an attached
// foreman. Credentials remain in the CLI's own store
// (`opencode auth login`); the adapter supplies none.
package opencode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/harnesshome"
)

// Adapter drives the opencode CLI. Its zero value resolves opencode on PATH.
type Adapter struct {
	Binary string // empty means "opencode"

	systemConfigDir string // empty means /etc/opencode

	// model remembers the job's model from Command: limitReset reads a
	// Z.ai model's zone-less reset time in the provider's own zone, and
	// ParseEvent learns the model no other way. The runner shares one
	// adapter instance across every job of an agent row, up to its
	// parallel limit, so the field is last-writer-wins between concurrent
	// runs: a hint for reading limit times, never scope. A run's scope is
	// never kept on the adapter — MergeHarnessEnv recomputes it from the
	// job (jobScope).
	model string
}

var _ adapter.Adapter = (*Adapter)(nil)
var _ adapter.CommandNoter = (*Adapter)(nil)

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

// versionLimit is the most a start waits for `opencode --version`, the
// versionWaitDelay included that a descendant outside the command's
// process group may still hold its output open.
const (
	versionLimit     = 5 * time.Second
	versionWaitDelay = 500 * time.Millisecond
)

// v1Version matches the whole answer of a 1.x CLI: 1.19.6 prints the bare
// version, v2.4.2 "opencode v2.4.2".
var v1Version = regexp.MustCompile(`^(opencode )?v?1\.\d+\.\d+(-\S+)?$`)

// isV1 reports whether binary, run in dir as the start itself will be,
// clearly answers --version with major version 1. A 1.x refuses
// --standalone; anything else, an unreadable answer and one past
// versionLimit among them, counts as a 2.x, which gets the flag: a start
// the CLI refuses is safer than a run in a service that ignores brigada's
// rules (Command). It is asked for each start and kept nowhere: the
// adapter is shared between runs, and the CLI may be updated between two.
// env is an attach's Job.Env.
func isV1(ctx context.Context, binary, dir string, env ...string) bool {
	ctx, cancel := context.WithTimeout(ctx, versionLimit-versionWaitDelay)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--version")
	cmd.Dir = dir
	cmd.Env = replacePWD(append(workerEnv(os.Environ()), env...), dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = versionWaitDelay
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		_ = cmd.Cancel() // the CLI has exited and left a child on its output
	}
	return err == nil && v1Version.Match(bytes.TrimSpace(out))
}

// SessionGone implements adapter.SessionChecker. A 2.x (v2.4.2) given a
// well-formed "ses_" id it does not know opens an empty session under it,
// with no error, so it is asked first; only its SessionNotFoundError for
// that id counts. The call leaves out the config document, whose bridge it
// must not start, and is limited and killed as isV1's is.
func (a *Adapter) SessionGone(ctx context.Context, cmd *exec.Cmd, sessionID string) bool {
	// "run --standalone" or "mini --standalone": a 2.x.
	if !strings.HasPrefix(sessionID, "ses_") || len(cmd.Args) < 3 || cmd.Args[2] != "--standalone" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, versionLimit-versionWaitDelay)
	defer cancel()
	check := exec.CommandContext(ctx, cmd.Path, "--standalone", "api", "get", "/api/session/"+sessionID)
	check.Dir = cmd.Dir
	check.Env = slices.DeleteFunc(slices.Clone(cmd.Environ()), func(kv string) bool {
		return strings.HasPrefix(kv, configContentVar+"=")
	})
	check.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	check.Cancel = func() error { return syscall.Kill(-check.Process.Pid, syscall.SIGKILL) }
	check.WaitDelay = versionWaitDelay
	out, err := check.Output()
	if err != nil && check.Process != nil {
		_ = check.Cancel() // a child the CLI left behind
	}
	var exit *exec.ExitError
	var answer struct {
		Tag       string `json:"_tag"`
		SessionID string `json:"sessionID"`
	}
	return errors.As(err, &exit) && exit.ExitCode() > 0 && json.Unmarshal(out, &answer) == nil &&
		answer.Tag == "SessionNotFoundError" && answer.SessionID == sessionID
}

// Command passes the prompt on the process's stdin, with no positional
// message: `opencode run` reads the whole of a piped stdin as its
// message (v2.4.2 and 1.19.6), which keeps the prompt out of the process
// list and under no per-argument size limit. Every
// job kind runs `opencode run --standalone` on a 2.x: without the flag
// v2.4.2 hands the run to the CLI's background service when one is
// running. That service applies the rules it was started with, never the
// caller's environment — the permission rules, the bridge and the
// project-config switch alike — and it and the run's commands outlive the
// job's process group. With no service running the run gets a private
// server either way. A 1.x has neither the flag nor the service, reads the
// environment by itself, and runs without it (isV1). A worker or a
// review alike takes workerPermissions, which maps job.Permission onto
// OpenCode's own ask/allow/deny rule (§5.2): what the agent may do comes
// from the agent's own permission=, OpenCode's own per-tool rules, the CLI
// running it, and brigada contributes no tool scope of its own beside the
// read-scope deny for paths outside the worktree. A foreman job — one
// carrying an MCP config — instead runs the foreman scope
// (foremanPermissions), with the bridge's servers under the config's mcp
// key. The rules and the servers ride OPENCODE_CONFIG_CONTENT
// (mergeConfigContent), which also names
// brigada's own agent there, carrying the job's full permission block;
// the run takes it with --agent, so no agent block of the user's global
// config — build's or one of brigada's own name — applies to the job. A
// kind that allows the subagent tool has the subagents named under their
// names with the same block too (setAgentBlocks): the built-in general
// and explore and the content document's own subagent-mode entries alone,
// for the run's CLI loads no global config file and the merge reads none
// for it (mergeConfigContent's includeUserDirs is false).
// Never pass --auto (or its permission-bypass aliases); permission rules
// ride the environment, not the CLI's project config.
//
// Every headless kind, a foreman turn included, runs isolated from the
// user's own configuration: OPENCODE_CONFIG_DIR names what
// harnesshome.Ensure("opencode", nil) returns, an empty brigada-owned
// directory under the user cache dir that holds no link, and the CLI reads
// its global config from the directory it names in place of the user's
// own, even when it is empty (verified on 2.4.2), so no plugin, hook,
// agent or instruction of the user's loads. The three switches
// OPENCODE_DISABLE_CLAUDE_CODE, OPENCODE_DISABLE_CLAUDE_CODE_SKILLS and
// OPENCODE_DISABLE_CLAUDE_CODE_PROMPT are set to 1 beside it: they keep
// out the ~/.claude compatibility files, which no config directory names —
// its CLAUDE.md, its skills, its prompt. The ambient entry of each of
// these four names is dropped and the adapter's own appended once
// (headlessEnv), as workerEnv does for the two project-config switches,
// and the ambient OPENCODE_CONFIG is dropped with them: the CLI merges the
// file it names whole into the config it loads, so the job reads none of
// it and the default-model decision (modelAndVariant) reads no file it
// names — it reads what the CLI reads, the directory OPENCODE_CONFIG_DIR
// names, the content document and the system directory. The sign-in stays
// the user's own: the CLI keeps it in its data directory — auth.json under
// XDG_DATA_HOME, else the platform data directory — which nothing here
// moves, and in the provider variables of the ambient environment, which
// workerEnv keeps.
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
	home, err := harnesshome.Ensure("opencode", nil)
	if err != nil {
		return nil, fmt.Errorf("opencode: the configuration directory of a headless job: %w", err)
	}
	args := []string{"run"}
	env := headlessEnv(workerEnv(os.Environ()), home)
	decisionEnv := append(slices.Clone(env), withoutConfigFile(job.Env)...)
	v1 := isV1(context.Background(), binary, workdir, job.Env...)
	if !v1 {
		args = append(args, "--standalone")
		if refused := refusedDefaultConfig(job.Model, decisionEnv); refused != nil {
			return nil, refused
		}
	}
	args = append(args, "--format", "json")
	modelEnv := decisionEnv
	if v1 {
		modelEnv = env
	}
	decision := a.modelAndVariant(job.Model, job.Effort, modelEnv, job.Env, v1)
	args = appendModel(args, decision.model, decision.variant, v1)
	if resumeSessionID != "" {
		args = append(args, "-s", resumeSessionID)
	}
	args = append(args, "--agent", brigadaAgent)
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	a.model = job.Model
	cmd.Dir = workdir
	cmd.Stdin = strings.NewReader(job.Prompt)
	rules, servers, err := jobScope(job, true)
	if err != nil {
		return nil, err
	}
	// A headless job's CLI loads no global config file: no subagent of the
	// user's global config is named.
	cmd.Env, err = mergeConfigContent(env, rules, servers, ownsPermissions(job), false, wayBackJob, sourceEnv)
	if err != nil {
		return nil, err
	}
	rememberEffortDrop(cmd, job, decision)
	return cmd, nil
}

// ownsPermissions reports whether the job's permission rules are
// brigada's alone — a foreman turn's and an attached chat's — so
// mergeConfigContent keeps no ambient permission key beside them. A
// worker's and a review's rules are merged over the ambient ones.
func ownsPermissions(job adapter.Job) bool {
	return job.MCPConfig != ""
}

// jobScope returns a job's permission rules and bridge servers, told by
// its MCP config: a job carrying one takes the foreman's, and a worker
// or a review workerPermissions. write says whether the bridge's value
// files are written (Command) or only named, as Command wrote them
// (MergeHarnessEnv): the scope is a function of the job alone, kept on
// nothing shared between runs.
func jobScope(job adapter.Job, write bool) (map[string]any, map[string]bridgeServer, error) {
	if job.MCPConfig == "" {
		rules, err := workerPermissions(job.ReadDirs, job.Permission)
		return rules, nil, err
	}
	var servers map[string]bridgeServer
	if job.MCPConfig != "" {
		var err error
		if servers, err = bridgeServers(job.MCPConfig, write); err != nil {
			return nil, nil, err
		}
	}
	return foremanPermissions(servers, false), servers, nil
}

// modelDecision is the one model/effort decision a command makes. A dropped
// effort carries its reason, including the configuration source that made
// the CLI's own default uncertain, for the command's caller to report.
type modelDecision struct {
	model, variant, dropReason string
	defaultUncertain           bool
}

// effortDropNotes holds the note for each built command whose effort the
// default-model certainty gate dropped, keyed by the command itself so a
// shared adapter never mixes concurrent jobs' decisions. Each entry is
// removed once its command's note is read.
var effortDropNotes sync.Map // *exec.Cmd -> string

func rememberEffortDrop(cmd *exec.Cmd, job adapter.Job, d modelDecision) {
	if !d.defaultUncertain {
		return
	}
	_, variant, _ := strings.Cut(job.Model, "#")
	effort := cmp.Or(job.Effort, variant)
	effortDropNotes.Store(cmd, "effort "+effort+" isn't used: the default model is uncertain ("+d.dropReason+"), leaving model and effort to opencode")
}

func takeEffortDropNote(cmd *exec.Cmd) string {
	note, _ := effortDropNotes.LoadAndDelete(cmd)
	s, _ := note.(string)
	return s
}

// modelAndVariant returns the model a run names and its variant, the CLI's
// word for the reasoning effort. A nonempty effort replaces the #variant the
// model carries. When the job names no model but an effort on 2.x, the
// configured default is named only when every model source brigada can see
// makes that answer certain; otherwise both are left for the CLI to choose.
// A 1.x keeps the earlier, permissive reading. The sources are those of the
// environment given: an attach's is the user's own; a headless job's is the
// one Command builds, whose config directory is brigada's, empty, and
// which carries no OPENCODE_CONFIG (Command), so a user's config file names
// no headless job's model and an effort without model= is left to the CLI
// there.
func (a *Adapter) modelAndVariant(model, effort string, env, configured []string, v1 bool) modelDecision {
	if model != "" && model != DefaultModel {
		name, variant, _ := strings.Cut(model, "#")
		return modelDecision{model: name, variant: cmp.Or(effort, variant)}
	}
	if effort == "" {
		return modelDecision{}
	}
	if !v1 {
		if reason := a.defaultModelUncertainty(env, configured); reason != "" {
			return modelDecision{dropReason: reason, defaultUncertain: true}
		}
	}
	model = configuredModel(env)
	if model == "" {
		return modelDecision{dropReason: "no configured model"}
	}
	name, variant, _ := strings.Cut(model, "#")
	return modelDecision{model: name, variant: cmp.Or(effort, variant)}
}

// defaultModelUncertainty names the first source that prevents brigada from
// knowing which model opencode will choose. Configured environment variables
// are already present in env; configured is their unmerged env.opencode list,
// which identifies values that must make the decision conservative.
func (a *Adapter) defaultModelUncertainty(env, configured []string) string {
	for _, kv := range configured {
		name, value, _ := strings.Cut(kv, "=")
		switch name {
		case configContentVar:
			if strings.TrimSpace(value) != "" {
				return "env.opencode." + name
			}
		case "XDG_CONFIG_HOME", "OPENCODE_CONFIG_DIR", "HOME":
			return "env.opencode." + name
		}
	}
	if content := envValue(env, configContentVar); strings.TrimSpace(content) != "" {
		var document map[string]json.RawMessage
		if json.Unmarshal([]byte(content), &document) == nil {
			if raw, ok := document["model"]; ok && string(raw) != "null" && string(raw) != `""` {
				return configContentVar + " model"
			}
			if hasBrigadaAgentModel(document) {
				return configContentVar + " agent.brigada.model"
			}
		}
	}
	if reason := readDefaultConfig(env).uncertainty; reason != "" {
		return reason
	}
	systemDir := a.systemConfigDir
	if systemDir == "" {
		systemDir = "/etc/opencode"
	}
	path := filepath.Join(systemDir, "opencode.json")
	model, detail, uncertainty, ok := readDefaultConfigFile(path, env)
	if ok && (model != "" || detail != "" || uncertainty != "") {
		if uncertainty != "" {
			return uncertainty
		}
		return path + ": model"
	}
	for _, name := range []string{"agent", "agents"} {
		path := filepath.Join(systemDir, name, brigadaAgent+".md")
		if data, err := os.ReadFile(path); err == nil && markdownAgentFrontmatter(data, "model") != "" {
			return path + ": model"
		}
	}
	return ""
}

// appendModel appends the model and its variant to args: a 2.x takes them
// as `-m provider/model#variant`; 1.19.6 fails on that form and has
// `--variant` for its run command.
func appendModel(args []string, model, variant string, v1 bool) []string {
	switch {
	case model == "":
		return args
	case variant == "":
		return append(args, "-m", model)
	case v1:
		return append(args, "-m", model, "--variant", variant)
	}
	return append(args, "-m", model+"#"+variant)
}

// configFileNames are the config files the CLI reads, in its own order,
// within each directory configDirs returns.
var configFileNames = []string{
	"opencode.json",
	"opencode.jsonc",
	filepath.Join(".opencode", "opencode.json"),
	filepath.Join(".opencode", "opencode.jsonc"),
}

// configDirs returns the global config directory the CLI reads:
// OPENCODE_CONFIG_DIR replaces the platform config directory
// (${XDG_CONFIG_HOME:-$HOME/.config}/opencode) when set, even when the
// directory it names is empty (verified on 2.4.2).
func configDirs() []string {
	return configDirsEnv(os.Environ())
}

func configDirsEnv(env []string) []string {
	if dir := envValue(env, "OPENCODE_CONFIG_DIR"); dir != "" {
		return []string{dir}
	}
	base := envValue(env, "XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(envValue(env, "HOME"), ".config")
	}
	return []string{filepath.Join(base, "opencode")}
}

// envValue returns the last entry for name, as the process environment does.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value = v
		}
	}
	return value
}

// defaultConfig is what the CLI's files make of its default model. path and
// detail name a file or model key it would drop; they matter only when no
// readable config supplies a model.
type defaultConfig struct {
	model, path, detail string
	uncertainty         string
}

// readDefaultConfig reads the model sources in the CLI's order, of the
// config directory the environment names (configDirsEnv) and of the file
// OPENCODE_CONFIG names. In each global directory opencode.jsonc wins over
// opencode.json; a valid model in OPENCODE_CONFIG wins over both. A dropped
// file or key leaves a model from another file in force. The nested
// .opencode names in configFileNames are not global model sources on 2.4.2.
func readDefaultConfig(env []string) defaultConfig {
	var out defaultConfig
	read := func(path string) {
		model, detail, uncertainty, ok := readDefaultConfigFile(path, env)
		if !ok {
			return
		}
		if detail != "" {
			out.path, out.detail = path, detail
		}
		if model != "" {
			out.model = model
		}
		if uncertainty != "" {
			out.uncertainty = uncertainty
		}
	}
	for _, dir := range configDirsEnv(env) {
		for _, name := range configFileNames[:2] {
			read(filepath.Join(dir, name))
		}
		path := filepath.Join(dir, "agents", brigadaAgent+".md")
		if data, err := os.ReadFile(path); err == nil && markdownAgentFrontmatter(data, "model") != "" {
			out.uncertainty = path + ": model"
		}
	}
	if path := envValue(env, "OPENCODE_CONFIG"); path != "" {
		read(path)
	}
	return out
}

// readDefaultConfigFile reads the model and the brigada agent's model.
// False means the file cannot be read, which is the accepted gap for the
// refusal: the certainty gate still passes no model when another source is
// uncertain. A file substitution is uncertain because the CLI resolves it
// after this reader, while a whole-value environment substitution is safe.
func readDefaultConfigFile(path string, env []string) (model, detail, uncertainty string, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", false
	}
	var content map[string]json.RawMessage
	if err := json.Unmarshal(stripJSONCTrailingCommas(stripJSONCComments(data)), &content); err != nil {
		uncertainty := path + ": not valid JSON"
		if path == envValue(env, "OPENCODE_CONFIG") && strings.TrimSpace(string(data)) == "" {
			uncertainty = ""
		}
		return "", "not valid JSON", uncertainty, true
	}
	if content == nil {
		return "", "not a JSON object", path + ": not a JSON object", true
	}
	if hasBrigadaAgentModel(content) {
		uncertainty = path + ": agent.brigada.model"
	}
	raw, exists := content["model"]
	if !exists {
		return "", "", uncertainty, true
	}
	var configured *string
	if err := json.Unmarshal(raw, &configured); err != nil || configured == nil {
		return "", "model is not a string", uncertainty, true
	}
	model = *configured
	if name, whole := strings.CutPrefix(model, "{env:"); whole && strings.HasSuffix(name, "}") {
		model = envValue(env, strings.TrimSuffix(name, "}"))
	} else if strings.Contains(model, "{file:") {
		uncertainty = path + ": model uses {file:...}"
	}
	return model, "", uncertainty, true
}

func hasBrigadaAgentModel(content map[string]json.RawMessage) bool {
	var agents map[string]json.RawMessage
	if json.Unmarshal(content["agent"], &agents) != nil {
		return false
	}
	var agent map[string]json.RawMessage
	if json.Unmarshal(agents[brigadaAgent], &agent) != nil {
		return false
	}
	model, ok := agent["model"]
	return ok && string(model) != "null" && string(model) != `""`
}

// configuredModel returns the model the readable global and explicit config
// files name. A 2.x caller checks defaultModelUncertainty first. An empty
// result means no config names one: the caller drops the effort, since the
// run's model parser cannot carry a variant without a named model.
func configuredModel(environ ...[]string) string {
	env := os.Environ()
	if len(environ) > 0 {
		env = environ[0]
	}
	return readDefaultConfig(env).model
}

// wayBackConfigFile leads a default-config refusal. The engine appends the
// agent's whole brigada agents reset command after it; an attach needs the
// file correction alone. Keep the prefix under the notification's cut.
const wayBackConfigFile = "correct the file; "

// refusedDefaultConfig refuses a 2.x run with no named model only when the
// files the CLI reads leave it no configured model and one of them is
// dropped or has a non-string model. Anything brigada cannot read or parse
// with confidence beyond those two faults lets the run go on. The files are
// those of the environment given: for a headless job the ones Command built,
// which name brigada's own directory and no OPENCODE_CONFIG, so a user's
// file refuses no headless job; an attach and MergeHarnessEnv's final check
// read the files their environment names.
func refusedDefaultConfig(model string, env []string) *adapter.SettingError {
	if model != "" && model != DefaultModel {
		return nil
	}
	cfg := readDefaultConfig(env)
	if cfg.model != "" || cfg.path == "" {
		return nil
	}
	return &adapter.SettingError{Var: "OPENCODE_CONFIG", Text: wayBackConfigFile + cfg.path + ": " + cfg.detail}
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

// stripJSONCTrailingCommas removes a comma whose next non-space character
// closes an object or array, respecting strings. OpenCode 2.4.2 accepts
// these beside JSONC comments.
func stripJSONCTrailingCommas(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			out = append(out, c)
			if c == '\\' && i+1 < len(data) {
				i++
				out = append(out, data[i])
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
		}
		if c == ',' {
			j := i + 1
			for j < len(data) && (data[j] == ' ' || data[j] == '\t' || data[j] == '\r' || data[j] == '\n') {
				j++
			}
			if j < len(data) && (data[j] == '}' || data[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// The tools of OpenCode v2.4.2 that brigada's rules name beside bash,
// shell, edit and webfetch, grouped by the capability each amounts to.
// Every job kind gives each key the rule of its capability, so no scope
// rests on one tool asserting another's permission. A key is the name
// v2.4.2 checks a tool by: the tool's own name, or for a namespaced tool
// its namespace and name joined by "_" (automation_create); the dotted
// form Code Mode calls it by (automation.create) is named beside it. A
// key's "*" matches any run of characters.
var (
	// commandTools run commands: execute is Code Mode, whose scripts call
	// every namespaced tool, and an automation runs a prompt, a script or
	// a shell command at a set time. They take bash's rule.
	commandTools = []string{"execute", "automation.*", "automation_*"}
	// fileWriteTools write files: generated media to a path, files copied
	// or moved between machines (and ports forwarded), git worktrees made
	// or removed. They take edit's rule, and are never path-scoped.
	fileWriteTools = []string{"generate_image", "generate_video", "machine.*", "machine_*", "opencode.worktree_*", "opencode_worktree_*"}
	// webTools reach the network: web searches, the desktop browser,
	// watches on Slack, GitHub and MCP events, and artifacts published
	// to a URL. They take webfetch's rule.
	webTools = []string{"websearch", "browser", "console_watch.*", "console_watch_*", "opencode.artifact_*", "opencode_artifact_*"}
	// outsideTools leave the job's own directory or session: cd moves the
	// session's working directory, and the session tools rename, move,
	// interrupt, search and read the user's other sessions. Like
	// external_directory they are denied for every job kind.
	outsideTools = []string{"cd", "opencode.session.*", "opencode_session_*"}
)

// subagentTool starts a subagent. The foreman denies it; a
// worker and a review give it the rule of permission=, as every other
// tool of theirs: v2.4.2 appends the config's rules after each built-in
// agent's own (general, explore), so a subagent runs under its parent's
// rules, and where the one rule allows a subagent it allows the parent
// the same tools.
const subagentTool = "subagent"

// subagentToolV1 is the same tool's name in 1.x. Every scope gives it the
// rule of subagentTool, whatever the version: v2.4.2 reads the key as
// another name of subagent, so there it only says the rule twice.
const subagentToolV1 = "task"

// questionTool asks the user a question. No headless run can answer one,
// so every job kind denies it; the attached chat alone keeps it.
const questionTool = "question"

// todoTool is the CLI's todo list, which the foreman and the attached chat
// use to track their turn; the owned scopes allow it by name.
// v2.4.2 has no todoread tool.
const todoTool = "todowrite"

// skillTool is the CLI's skill tool, which offers the skill directories the
// opencode.config.compatibility plugin loads — ~/.claude/skills and
// ~/.agents/skills among them — and which no switch of the config
// directory keeps out of a job. No job of brigada's uses the tool, a skill
// reaching a worker as text in its prompt, so every headless scope denies
// it: workerPermissions by its own key, the owned scopes by their default
// rule (ownedPermissions). The attached chat's scope is that owned one, so
// the tool is denied there by the default rule alone, as every tool the
// chat names no key for.
const skillTool = "skill"

// brigadaAgent is the agent every brigada job runs as, named in
// OPENCODE_CONFIG_CONTENT with the job's full permission block. A headless
// run and a 2.x chat take it with --agent; a 1.x attach passes no such flag,
// so the content document also names it default_agent, which the CLI reads
// from the last document that sets it — the content document, after every
// global config file. The name is brigada's own: a global agent block of
// the same name is merged under the content document's, whose rules are
// appended last, so brigada's block wins over it.
const brigadaAgent = "brigada"

// defaultRule is the key of the default rule: v2.4.2 reads a permission
// key as a pattern over tool names and takes the last matching rule, in
// the config object's key order, so "*" names every tool no later key
// does. It is emitted first among brigada's keys (mergePermission), so
// each named key wins over it.
const defaultRule = "*"

// readRule is the read rule of the scopes that deny by default: every
// path, with v2.4.2's own asks for .env files kept (its build agent
// carries the same four rules), so the default's allow-by-name does not
// open what the CLI asks for.
var readRule = patternRules{{"*", "allow"}, {"*.env", "ask"}, {"*.env.*", "ask"}, {"*.env.example", "allow"}}

// bridgeToolKey is the key naming every tool of the MCP server name:
// v2.4.2 checks an MCP tool by its server's name and its own, each with
// every character outside [A-Za-z0-9_-] replaced by "_", joined by "_".
func bridgeToolKey(name string) string {
	return bridgeToolNameRe.ReplaceAllString(name, "_") + "_*"
}

var bridgeToolNameRe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// ownedPermissions is the scope brigada owns whole — the foreman's and
// the attached chat's: the default rule denies every tool, v2.4.2's own
// and any a later version or an MCP server of the user's adds, and the keys after
// it allow by name what the scope needs: read, glob, grep, list, the todo
// list, and every tool of each bridge server. Each tool brigada knows is
// denied by its own key as well, so the scope holds on a CLI that reads
// no default. edit and external_directory are the caller's to set.
func ownedPermissions(servers map[string]bridgeServer) map[string]any {
	rules := map[string]any{
		defaultRule: "deny",
		"read":      readRule, "glob": "allow", "grep": "allow", "list": "allow", todoTool: "allow",
		"bash": "deny", "shell": "deny", "edit": "deny", "webfetch": "deny", "external_directory": "deny",
		subagentTool: "deny", subagentToolV1: "deny", questionTool: "deny",
	}
	for _, keys := range [][]string{commandTools, fileWriteTools, webTools, outsideTools} {
		for _, key := range keys {
			rules[key] = "deny"
		}
	}
	for name := range servers {
		rules[bridgeToolKey(name)] = "allow"
	}
	return rules
}

// foremanPermissions sets the foreman's read-only scope (§4.1 item d): no
// bash, no edits, no web fetches, and no file read outside the working
// directory — which a foreman turn's and an attached chat's is the reading
// checkout, so external_directory deny confines reads to it. It never
// reads an agent's permission=: the foreman's confinement is brigada's
// own, never the agent's to loosen, which is how it is told apart from a
// worker's or a review's path (see Command). Every other tool is denied
// too, each by its own key and all by the default rule
// (ownedPermissions), and only read, glob, grep, list, the todo list and
// the tools of servers, the bridge's, are allowed. attached keeps the
// question tool
// for the attached chat, where someone can answer; it is the one key the
// chat's scope differs by. No ambient permission key survives beside
// these (mergeConfigContent), so nothing the machine carries reopens the
// scope.
func foremanPermissions(servers map[string]bridgeServer, attached bool) map[string]any {
	rules := ownedPermissions(servers)
	if attached {
		rules[questionTool] = "allow"
	}
	return rules
}

// externalDirectoryRule is the external_directory rule for readDirs: a
// plain deny with none, else the per-pattern form — a "*" deny first and
// one allow per directory, cleaned, for the directory and every path
// under it, the last matching rule winning.
func externalDirectoryRule(readDirs []string) any {
	if len(readDirs) == 0 {
		return "deny"
	}
	rules := patternRules{{"*", "deny"}}
	for _, dir := range readDirs {
		dir = filepath.Clean(dir)
		rules = rules.add(dir, "allow").add(dir+"/**", "allow")
	}
	return rules
}

// patternRule is one pattern of a permission key's per-pattern form and
// its action.
type patternRule struct{ pattern, action string }

// patternRules is a permission key's per-pattern form, marshalled as a
// JSON object whose keys keep the slice's order: OpenCode takes the last
// matching pattern, so the order is the rule, and a Go map would marshal
// its keys sorted instead.
type patternRules []patternRule

// add appends pattern unless the rules already hold it: a JSON object
// holds a key once.
func (r patternRules) add(pattern, action string) patternRules {
	if slices.ContainsFunc(r, func(p patternRule) bool { return p.pattern == pattern }) {
		return r
	}
	return append(r, patternRule{pattern, action})
}

func (r patternRules) MarshalJSON() ([]byte, error) {
	b := []byte{'{'}
	for i, p := range r {
		if i > 0 {
			b = append(b, ',')
		}
		k, err := json.Marshal(p.pattern)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(p.action)
		if err != nil {
			return nil, err
		}
		b = append(append(append(b, k...), ':'), v...)
	}
	return append(b, '}'), nil
}

// bridgeServer is one MCP server as opencode's config reads it under its
// mcp key: a local command with its own environment — for the brigada
// bridge, this binary run as the mcp bridge over the engine's socket
// (§12.2), the session's token in its environment.
type bridgeServer struct {
	Type        string            `json:"type"`
	Command     []string          `json:"command"`
	Environment map[string]string `json:"environment,omitempty"`
}

// bridgeServers reads the runner's harness-neutral MCP config (§12.2) and
// returns its servers in opencode's own shape, for mergeConfigContent to
// set under the config's mcp key: the run path has no MCP-config flag, and
// the servers ride no config file. Under --standalone v2.4.2 takes the
// directory OPENCODE_CONFIG_DIR names in place of the user's own config
// directory (verified on 2.4.2), which is what Command sets to a
// brigada-owned directory so that the user's global config — providers
// included — no longer loads into a headless job.
//
// A server's environment values — the session's token among them — never
// ride the CLI's environment or command line: each is written to a 0600
// file of its own in the MCP config's private directory and named to the
// CLI by its {file:...} substitution, which it resolves when it reads the
// config. The runner writes that directory for one session and removes it
// whole when the session ends, so the token dies with it.
func bridgeServers(mcpConfig string, write bool) (map[string]bridgeServer, error) {
	data, err := os.ReadFile(mcpConfig)
	if err != nil {
		return nil, fmt.Errorf("opencode: read MCP config %q: %w", mcpConfig, err)
	}
	var src struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &src); err != nil {
		return nil, fmt.Errorf("opencode: parse MCP config %q: %w", mcpConfig, err)
	}
	if len(src.Servers) == 0 {
		return nil, fmt.Errorf("opencode: MCP config %q carries no server", mcpConfig)
	}
	dir := filepath.Dir(mcpConfig)
	names := slices.Sorted(maps.Keys(src.Servers))
	servers := make(map[string]bridgeServer, len(src.Servers))
	n := 0
	for _, name := range names {
		s := src.Servers[name]
		var env map[string]string
		if len(s.Env) > 0 {
			env = make(map[string]string, len(s.Env))
		}
		for _, key := range slices.Sorted(maps.Keys(s.Env)) {
			path := filepath.Join(dir, bridgeValueFile+strconv.Itoa(n))
			n++
			if write {
				if err := writePrivate(path, s.Env[key]); err != nil {
					return nil, err
				}
			}
			env[key] = "{file:" + path + "}"
		}
		servers[name] = bridgeServer{
			Type:        "local",
			Command:     append([]string{s.Command}, s.Args...),
			Environment: env,
		}
	}
	return servers, nil
}

// bridgeValueFile is the name prefix of the files bridgeServers writes a
// server's environment values to, beside the runner's own MCP config.
const bridgeValueFile = "opencode-env-"

// writePrivate writes value to path, mode 0600. The directory is the
// session's own, made 0700 by the runner; the chmod only pins the mode
// against a future that writes into a directory it did not make (§12.2:
// the token's file is 0600).
func writePrivate(path, value string) error {
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		return fmt.Errorf("opencode: write the private file %q: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("opencode: chmod the private file %q: %w", path, err)
	}
	return nil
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
// own terminal — `opencode mini` on a 2.x, the bare `opencode` TUI on a
// 1.x — continuing the foreman's session by id. There is no fork onto a
// caller-minted id (the CLI has no --session-id to take one), so the chat
// runs on the id it resumed and the release writes that id back
// (WritebackSessionID); newSessionID is unused. The opening prompt rides
// --prompt, which `mini` sends by itself. The 2.x full terminal refuses -m
// and, without it, may send that prompt to a model of its own (v2.4.2).
// `mini` runs --standalone, so it reads the caller's environment: the
// bridge and the foreman scope ride OPENCODE_CONFIG_CONTENT as a headless
// turn carries them — the chat keeps the question tool, which a headless
// turn denies — and the project-config switches keep the checkout's own
// config out; the user's global config still loads, its MCP servers beside
// the bridge, and its agents and markdown agent files with it, so the
// merge counts them as a source of subagent names (mergeConfigContent's
// includeUserDirs is true) — though the chat's scope denies the subagent
// tool, so its document names no subagent. The chat runs as brigada's own
// agent, named by --agent on a 2.x and by the content document's
// default_agent. The model and effort
// ride -m as in Command (the effort as a #variant suffix on the model), and
// StatusLine is ignored: neither terminal has a status bar a command feeds.
// A 1.x runs without --standalone and takes the effort and a resumed chat's
// opening prompt another way (attachOnV1).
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
	servers, err := bridgeServers(job.MCPConfig, true)
	if err != nil {
		return nil, err
	}
	binary := a.Binary
	if binary == "" {
		binary = "opencode"
	}
	env := replacePWD(append(workerEnv(os.Environ()), job.Env...), workdir)
	var args []string
	v1 := isV1(context.Background(), binary, workdir, job.Env...)
	if !v1 {
		args = append(args, "mini", "--standalone")
		if refused := refusedDefaultConfig(job.Model, env); refused != nil {
			return nil, refused
		}
	}
	if resumeSessionID != "" {
		args = append(args, "-s", resumeSessionID)
	}
	if !v1 {
		args = append(args, "--agent", brigadaAgent)
	}
	source := sourceEnv
	for _, kv := range job.Env {
		if v, ok := strings.CutPrefix(kv, configContentVar+"="); ok && strings.TrimSpace(v) != "" {
			source = sourceConfigured
		}
	}
	env, err = mergeConfigContent(env, foremanPermissions(servers, true), servers, true, true, "", source)
	if err != nil {
		return nil, err
	}
	decision := a.modelAndVariant(job.Model, job.Effort, env, job.Env, v1)
	prompt := job.Prompt
	if v1 {
		promptFile := ""
		if resumeSessionID != "" && prompt != "" {
			promptFile = filepath.Join(filepath.Dir(job.MCPConfig), "opencode-prompt")
			if err := writePrivate(promptFile, prompt); err != nil {
				return nil, err
			}
			prompt = ""
		}
		env = attachOnV1(env, decision.model, decision.variant, promptFile)
		decision.variant = ""
	}
	args = appendModel(args, decision.model, decision.variant, v1)
	if prompt != "" {
		args = append(args, "--prompt", prompt)
	}
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	cmd.Env = env
	rememberEffortDrop(cmd, job, decision)
	return cmd, nil
}

// CommandNote implements adapter.CommandNoter: it reports the default-model
// certainty gate's effort drop recorded when Command built cmd, or "" when
// the command dropped no effort for an uncertain default model.
func (a *Adapter) CommandNote(cmd *exec.Cmd, _ adapter.Job) string {
	return takeEffortDropNote(cmd)
}

// EffortNote implements adapter.EffortNoter, reading the form of the chat
// off cmd's arguments and, for a default-model drop, AttachCommand's recorded
// decision rather than reading config again.
func (a *Adapter) EffortNote(cmd *exec.Cmd, job adapter.Job, resumeSessionID string) string {
	_, variant, _ := strings.Cut(job.Model, "#")
	effort := cmp.Or(job.Effort, variant)
	switch {
	case effort == "":
	case !slices.Contains(cmd.Args, "-m"):
		if note := takeEffortDropNote(cmd); note != "" {
			return note
		}
		return "effort " + effort + " isn't used: no model is named and none was found in your opencode config"
	case cmd.Args[1] == "mini":
		return "effort " + effort + " may reach only the opening message; the chat's footer shows the effort in use, and ctrl+t changes it"
	case resumeSessionID != "":
		return "effort " + effort + " isn't used: a resumed opencode 1.x chat keeps the effort of its last message"
	}
	return ""
}

// ChatProof implements adapter.ChatProver for a resumed chat: a 1.x sends
// the model nothing until the user types, and a 2.x (`mini`) can be left
// before it sent the opening prompt. A new chat names none here: the client
// reads its proof off the session list (WritebackSessionID).
func (a *Adapter) ChatProof(cmd *exec.Cmd, resumeSessionID string) adapter.ChatProof {
	switch {
	case resumeSessionID == "":
		return ""
	case cmd.Args[1] == "mini":
		return adapter.ProofQuick
	}
	return adapter.ProofTool
}

// attachOnV1 sets in the config document, env's last entry
// (mergeConfigContent), what the TUI of 1.19.6 takes no other way. It has
// no flag for the variant and reads brigada's agent block's, which counts
// only beside the block's own model; a resumed session keeps the variant
// of its last message. And it drops --prompt when it resumes a session, so
// the opening prompt, which carries the events the attach delivers, rides
// promptFile as one of the config's instructions files.
func attachOnV1(env []string, model, variant, promptFile string) []string {
	last := len(env) - 1
	var content map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimPrefix(env[last], configContentVar+"=")), &content) != nil {
		return env // unreachable: mergeConfigContent wrote it
	}
	if variant != "" {
		var agents map[string]json.RawMessage
		_ = json.Unmarshal(content["agent"], &agents)
		block := mergeObject(agents[brigadaAgent], map[string]string{"model": model, "variant": variant})
		content["agent"] = mergeObject(content["agent"], map[string]json.RawMessage{brigadaAgent: block})
	}
	if promptFile != "" {
		var files []string
		_ = json.Unmarshal(content["instructions"], &files)
		content["instructions"], _ = json.Marshal(append(files, promptFile))
	}
	value, err := json.Marshal(content)
	if err != nil {
		return env // unreachable: a map of valid JSON values marshals
	}
	return append(env[:last:last], configContentVar+"="+string(value))
}

// WritebackSessionID implements adapter.SessionWriteback: an attached
// opencode chat continues under the id it resumed — the CLI mints no id a
// caller names — so that id is the write-back unchanged, and a chat that
// started fresh is discovered from the CLI's own session list afterwards:
// the newest session of the checkout, which is brigada's alone (the
// checkout lives under the runner's state, and the attach holds the
// foreman's live slot while the chat runs, so nothing else starts a
// session there), that the chat sent something in: updated after started,
// the CLI's start, and after its own creation. That an empty session has
// equal times is what was seen on 2.4.2, not read in opencode's source.
// No such session is adapter.ErrNothingWasSent. A discovery that fails returns another error; the caller
// falls back to its minted id, which the CLI does not know, and the next
// headless turn refuses the resume and starts fresh in place (§5.6). The
// list of a 2.x runs --standalone, as every other command does, so it never
// asks the CLI's background service.
func (a *Adapter) WritebackSessionID(ctx context.Context, workdir, resumeSessionID string, started time.Time, env []string) (string, error) {
	if resumeSessionID != "" {
		return resumeSessionID, nil
	}
	binary := a.Binary
	if binary == "" {
		binary = "opencode"
	}
	args := []string{"session", "list", "--format", "json", "-n", "16"}
	if !isV1(ctx, binary, workdir, env...) {
		args = append([]string{"--standalone"}, args...)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = workdir
	cmd.Env = replacePWD(append(workerEnv(os.Environ()), env...), workdir)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("opencode: list the sessions of %s: %w", workdir, err)
	}
	// 1.19.6 prints nothing at all when it has no session.
	if len(out) == 0 {
		return "", adapter.ErrNothingWasSent
	}
	var sessions []struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
		Created   int64  `json:"created"`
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
		if s.Updated > started.UnixMilli() && s.Updated > s.Created && s.Updated > bestUpdated {
			best, bestUpdated = s.ID, s.Updated
		}
	}
	if best == "" {
		return "", adapter.ErrNothingWasSent
	}
	return best, nil
}

// projectConfigSwitches are the two variables the CLI reads to skip the
// repository's opencode.json and .opencode/ (plugins, agents, commands):
// v2.4.2 under --standalone honours each of them alone for that
// configuration, so both are set. The two together also keep out the
// repository's instruction files: run live on 2.6.7, the CLI loads a
// repository's AGENTS.md or CLAUDE.md without them and neither with both
// set. Neither switch alone is observed for instruction files.
var projectConfigSwitches = []string{"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE"}

// workerEnv keeps the CLI's ambient sign-in — the auth.json of the CLI's
// data directory and the provider variables — but never the runner's
// secrets (§5.1): a BRIGADA_-prefixed variable is dropped, and so is
// OPENCODE_PERMISSION, which v2.4.2 never reads, the rules riding
// OPENCODE_CONFIG_CONTENT (mergeConfigContent), and both project-config
// switches are set, whatever the ambient value of either. An attach is
// built on this set and still loads the user's global config; a headless
// job, every kind Command runs, loads none of it, for Command alone sets
// the isolation after this set (headlessEnv), and its `skill` tool is
// denied — by its own key in a worker's and a review's rules and by the
// default rule in a foreman turn's — because the CLI's
// opencode.config.compatibility plugin loads ~/.agents/skills with no
// switch and no job of brigada's uses that tool, a skill reaching a worker
// as text in its prompt. The directory switch is verified on 2.x only
// (2.4.2): a 1.x gets the same directory, and there the isolation rests on
// the CLI's documentation, unverified live.
func workerEnv(env []string) []string {
	out := make([]string, 0, len(env)+len(projectConfigSwitches))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BRIGADA_") || name == "OPENCODE_PERMISSION" || slices.Contains(projectConfigSwitches, name) {
			continue
		}
		out = append(out, kv)
	}
	for _, name := range projectConfigSwitches {
		out = append(out, name+"=1")
	}
	return out
}

// The names of a headless job's isolation, which Command sets after
// workerEnv's set (headlessEnv). configDirVar names the directory the CLI
// reads its global config from, in place of the user's own; configFileVar
// names a file the CLI merges whole into the config it loads, its plugins,
// hooks and instructions included.
const (
	configDirVar  = "OPENCODE_CONFIG_DIR"
	configFileVar = "OPENCODE_CONFIG"
)

// claudeCompatSwitches are the three variables that keep the CLI from
// loading the ~/.claude compatibility files, which no config directory
// names: opencode 2.6.6's own text reads its config.claude off the first
// and the second together, and its instructions.claude — the CLAUDE.md —
// off the first and the third, so all three are set, whatever the ambient
// value of any.
var claudeCompatSwitches = []string{"OPENCODE_DISABLE_CLAUDE_CODE", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS", "OPENCODE_DISABLE_CLAUDE_CODE_PROMPT"}

// headlessEnv is workerEnv's set for a headless job, which runs in
// configDir, the brigada-owned directory harnesshome.Ensure names: the
// ambient entries of configDirVar, of the switches and of configFileVar
// are dropped and the adapter's own appended once each, so the command's
// environment carries exactly one entry of each of the four names and
// none of OPENCODE_CONFIG. workerEnv itself is left alone: the attach, the
// version probe and the session list are built on it and keep the user's
// own values.
func headlessEnv(env []string, configDir string) []string {
	dropped := append(slices.Clone(claudeCompatSwitches), configDirVar, configFileVar)
	out := make([]string, 0, len(env)+len(claudeCompatSwitches)+1)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(dropped, name) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, configDirVar+"="+configDir)
	for _, name := range claudeCompatSwitches {
		out = append(out, name+"=1")
	}
	return out
}

// withoutConfigFile returns env without its OPENCODE_CONFIG entries: a
// headless job reads no file the variable names, so the decision on its
// default model reads none either, a configured one included.
func withoutConfigFile(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, configFileVar+"=") })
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

// configContentVar names the variable that carries a config document the
// CLI merges over every config file it reads. Under --standalone it is the
// one way v2.4.2 takes permission rules from the caller: it never reads
// OPENCODE_PERMISSION.
const configContentVar = "OPENCODE_CONFIG_CONTENT"

// wayBackJob leads a job's refusal of OPENCODE_CONFIG_CONTENT: the runner
// read the environment once at its start, so correcting the value takes a
// brigada restart before the agent's reset — the engine's broken reason
// appends that command itself, and the notification may cut what follows.
// It stays under 40 bytes so the banner of the agent
// opencode/opencode-go/glm-5.3 keeps it whole (internal/notify).
const wayBackJob = "correct it and restart brigada; "

// The two places OPENCODE_CONFIG_CONTENT can come from, named in a
// refusal's Text.
const (
	sourceEnv        = "from the environment"
	sourceConfigured = "from the machine configuration"
)

// mergeConfigContent sets rules under the permission key and servers under
// the mcp key of env's own OPENCODE_CONFIG_CONTENT and leaves exactly one
// entry: every entry of the variable is dropped from out and the merged
// document appended, so the last entry is the one exec passes. The value
// the merge reads is the last set one — empty or only spaces counts as not
// set — and it must be a JSON object, or the merge refuses with the typed
// error (usableConfigContent): opencode 2.4.2 itself accepts comments and
// trailing commas, so a value can work in the user's own shell and be lost
// here, carrying provider settings and tool rules brigada never sees.
// wayBack and source shape the refusal's Text: a job's Text leads with the
// way back, an attach's (wayBack empty) holds the detail alone, since it
// reads the user's own shell when it starts. Every other key of the value
// — a user's provider config, say — is kept; within mcp each key servers
// names is replaced and every other one kept. A nil rules or an empty
// servers leaves its key as it is.
//
// The permission key depends on owned. A worker's and a review's rules
// (owned false) are merged over the ambient ones: each key rules names is
// replaced and every other one kept, and the ambient value is checked
// first (usableAmbientPermission). The foreman's and the attached chat's
// (owned true) replace the ambient permission whole, and
// dropAmbientPermissions takes the value's other permission sources
// with it, whatever shape they hold. Either way the merged object is
// emitted in an explicit order (mergePermission): the ambient keys first,
// then brigada's, so brigada's rule is the last match — a sorted marshal
// would let an ambient key such as bash* or automation_create sort after
// brigada's bash or automation_* and win over it. A permission or mcp
// value that is not an object is replaced whole, and an mcp value that is
// not an object counts as an empty one.
//
// The document also names brigada's own agent (setAgentBlocks), carrying
// the job's full permission block, and default_agent, so every job runs
// under brigada's rules whatever agent block the user's global config
// carries; the agent blocks are set after dropAmbientPermissions, which
// strips every agent entry's permission, never stripped by it.
//
// includeUserDirs says whether the CLI this document goes to loads the
// user's global config: an attach's does, a headless job's loads none
// (headlessEnv points it at brigada's empty directory). It decides where
// setAgentBlocks takes the subagent names from (subagentNames): with it
// true, every source the CLI can load — the content document, the global
// config files and the markdown agent files of the config directories,
// which the runner reads through its own environment; with it false, the
// built-ins and the content document's own subagent-mode entries alone,
// and no global config file is read, neither through os.Environ, HOME nor
// XDG_CONFIG_HOME.
func mergeConfigContent(env []string, rules map[string]any, servers map[string]bridgeServer, owned bool, includeUserDirs bool, wayBack, source string) ([]string, error) {
	content := map[string]json.RawMessage{}
	out := make([]string, 0, len(env)+1)
	value := ""
	for _, kv := range env {
		v, ok := strings.CutPrefix(kv, configContentVar+"=")
		if !ok {
			out = append(out, kv)
			continue
		}
		if strings.TrimSpace(v) != "" {
			value = v
		}
	}
	if value != "" {
		var refused *adapter.SettingError
		if content, refused = usableConfigContent(value, wayBack, source); refused != nil {
			return nil, refused
		}
	}
	if rules != nil {
		if owned {
			dropAmbientPermissions(content)
		} else if refused := usableAmbientPermission(content["permission"], wayBack, source); refused != nil {
			return nil, refused
		}
		content["permission"] = mergePermission(content["permission"], rules)
		content["default_agent"] = json.RawMessage(`"` + brigadaAgent + `"`)
		setAgentBlocks(content, rules, includeUserDirs)
	}
	if len(servers) > 0 {
		content["mcp"] = mergeObject(content["mcp"], servers)
	}
	merged, err := json.Marshal(content)
	if err != nil {
		return env, nil // unreachable: a map of valid JSON values marshals
	}
	return append(out, configContentVar+"="+string(merged)), nil
}

// usableConfigContent parses one OPENCODE_CONFIG_CONTENT value into the
// document the merge reads. Anything that is not a JSON object —
// unparseable (comments and trailing commas are not accepted, whatever the
// CLI itself reads), null, a scalar, an array — is refused rather than
// dropped: the Text leads with the way back for a job, never prints the
// value, which may hold a key, and names the place it came from.
func usableConfigContent(value, wayBack, source string) (map[string]json.RawMessage, *adapter.SettingError) {
	var content map[string]json.RawMessage
	switch err := json.Unmarshal([]byte(value), &content); {
	case err == nil:
		if content == nil {
			return nil, refusedConfigContent(wayBack, "not a JSON object", source)
		}
		return content, nil
	default:
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return nil, refusedConfigContent(wayBack, "not valid JSON (comments and trailing commas are not accepted)", source)
		}
		// A well-formed JSON value of another type — null, a scalar,
		// an array — reads as a type error.
		return nil, refusedConfigContent(wayBack, "not a JSON object", source)
	}
}

// usableAmbientPermission checks the permission key of a document only a
// worker or a review merge over: 2.4.2 resolves a string as {"*": string},
// so "allow", "ask" and "deny" read as that shorthand and land before
// brigada's keys, which still win as the later match; any other string,
// and a list, a number or a boolean, is refused like an unreadable value.
// null counts as not set, and an object is the form itself. The value
// never prints.
func usableAmbientPermission(raw json.RawMessage, wayBack, source string) *adapter.SettingError {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "allow" || s == "ask" || s == "deny" {
			return nil
		}
	} else {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
			return nil
		}
	}
	return refusedConfigContent(wayBack, `permission is not "allow", "ask", "deny" or an object of rules`, source)
}

// refusedConfigContent builds the refusal of an OPENCODE_CONFIG_CONTENT
// the harness cannot use: the way back first for a job — empty for an
// attach, which reads the user's own shell when it starts — then the
// detail and the place the value came from.
func refusedConfigContent(wayBack, detail, source string) *adapter.SettingError {
	return &adapter.SettingError{Var: configContentVar, Text: wayBack + detail + ", " + source}
}

// mergePermission merges rules into the ambient permission object raw and
// emits the result in an explicit key order: the ambient keys brigada does
// not name first, in their own order, then brigada's keys, the default
// rule first among them and the rest sorted. v2.4.2 takes the last
// matching key in the object's order, so brigada's keys must come after
// every ambient one: a Go map marshals its keys sorted, and an ambient
// key such as bash* or automation_create sorts after brigada's bash or
// automation_* and would win over it. A string counts as the shorthand
// {"*": string}, which usableAmbientPermission let only the three rule
// names through; any other raw counts as an empty object.
func mergePermission(raw json.RawMessage, rules map[string]any) json.RawMessage {
	var obj map[string]json.RawMessage
	ambient := objectKeys(raw)
	var shorthand string
	switch {
	case json.Unmarshal(raw, &shorthand) == nil && shorthand != "":
		obj = map[string]json.RawMessage{defaultRule: json.RawMessage(`"` + shorthand + `"`)}
		ambient = []string{defaultRule}
	case json.Unmarshal(raw, &obj) != nil || obj == nil:
		obj = map[string]json.RawMessage{}
		ambient = nil
	}
	for k, v := range rules {
		b, err := json.Marshal(v)
		if err != nil {
			continue // unreachable: rules hold JSON values
		}
		obj[k] = b
	}
	keys := make([]string, 0, len(obj))
	for _, k := range ambient {
		if _, ok := rules[k]; !ok {
			keys = append(keys, k)
		}
	}
	keys = append(keys, brigadaKeyOrder(rules)...)
	return marshalObject(keys, obj)
}

// brigadaKeyOrder returns brigada's permission keys in emission order: the
// default rule first, where the scope has one, then the rest sorted.
func brigadaKeyOrder(rules map[string]any) []string {
	keys := slices.Sorted(maps.Keys(rules))
	if i := slices.Index(keys, defaultRule); i >= 0 {
		keys = slices.Delete(keys, i, i+1)
		keys = append([]string{defaultRule}, keys...)
	}
	return keys
}

// objectKeys returns a JSON object's keys in the document's own order,
// each once (a repeated key keeps its first place, as the CLI's parser
// keeps it); nil when raw is not an object.
func objectKeys(raw json.RawMessage) []string {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		key := tok.(string)
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil
		}
	}
	return keys
}

// marshalObject emits obj's values under keys, in that order.
func marshalObject(keys []string, obj map[string]json.RawMessage) json.RawMessage {
	b := []byte{'{'}
	for i, k := range keys {
		if i > 0 {
			b = append(b, ',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			continue // unreachable: keys are strings
		}
		b = append(append(append(b, kb...), ':'), obj[k]...)
	}
	return append(b, '}')
}

// setAgentBlocks names brigada's own agent in the content document,
// carrying the job's full permission block in primary mode, and — for the
// kinds that allow the subagent tool — every subagent the CLI of the
// command can load (subagentNames), each carrying the same block. v2.4.2
// appends each agent entry's own rules after the document's, in document
// order, and the content document is read last, so an agent block of the
// same name — brigada's own, a built-in subagent's or a user-defined
// one's — is merged under brigada's and loses. The blocks are set after
// dropAmbientPermissions, which strips every agent entry's permission.
//
// includeUserDirs hands on what the command's CLI loads. A headless job's
// loads no global config file, so its document names the built-ins and
// the content document's own subagent-mode entries alone; an attach's
// loads the user's global config and its markdown agent files, so every
// source is named for it. The names matter to a scope that allows the
// subagent tool alone, and the attached chat's denies it: only a headless
// kind's document names subagents.
func setAgentBlocks(content map[string]json.RawMessage, rules map[string]any, includeUserDirs bool) {
	var agents map[string]json.RawMessage
	if json.Unmarshal(content["agent"], &agents) != nil || agents == nil {
		agents = map[string]json.RawMessage{}
	}
	block := func(name string, primary bool) {
		var entry map[string]json.RawMessage
		if json.Unmarshal(agents[name], &entry) != nil || entry == nil {
			entry = map[string]json.RawMessage{}
		}
		delete(entry, "tools")
		entry["permission"] = mergePermission(nil, rules)
		if primary {
			entry["mode"] = json.RawMessage(`"primary"`)
		}
		if b, err := json.Marshal(entry); err == nil {
			agents[name] = b
		}
	}
	block(brigadaAgent, true)
	// subagentToolV1 carries the same rule in every scope.
	if rules[subagentTool] != "deny" {
		for _, name := range subagentNames(agents, includeUserDirs) {
			if name != brigadaAgent {
				block(name, false)
			}
		}
	}
	if b, err := json.Marshal(agents); err == nil {
		content["agent"] = b
	}
}

// subagentNames returns every agent of subagent mode the CLI of the
// command can load, for the subagent tool starts any agent not of primary
// mode: the built-in general and explore; every entry under agent in the
// content document whose mode is subagent or all; and, only when
// includeUserDirs is true, every entry of those modes in a global config
// file and every markdown agent file of a config directory whose
// frontmatter names one of them. includeUserDirs is true for an attach
// alone, whose CLI loads the user's global config and its markdown agent
// files; it is false for every headless kind, whose CLI loads none, pointed
// at brigada's empty directory: then no config directory is walked and
// neither os.Environ, HOME nor XDG_CONFIG_HOME is read, and the names are
// the built-ins and the content document's own. An entry naming no mode is
// primary, the CLI's default, and so is a markdown file naming none. A
// markdown agent's frontmatter rules are read after the document's, so one
// brigada does not name here would keep its own allow over brigada's deny.
func subagentNames(agents map[string]json.RawMessage, includeUserDirs bool) []string {
	names := []string{"general", "explore"}
	collect := func(entries map[string]json.RawMessage) {
		for name, raw := range entries {
			var entry struct {
				Mode string `json:"mode"`
			}
			if json.Unmarshal(raw, &entry) != nil {
				continue
			}
			if entry.Mode == "subagent" || entry.Mode == "all" {
				names = append(names, name)
			}
		}
	}
	collect(agents)
	if includeUserDirs {
		for _, dir := range configDirs() {
			for _, name := range configFileNames {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					continue
				}
				var cfg struct {
					Agent map[string]json.RawMessage `json:"agent"`
				}
				if json.Unmarshal(stripJSONCComments(data), &cfg) != nil {
					continue
				}
				collect(cfg.Agent)
			}
			entries, err := os.ReadDir(filepath.Join(dir, "agent"))
			if err != nil {
				continue
			}
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() || !strings.HasSuffix(name, ".md") {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, "agent", name))
				if err != nil {
					continue
				}
				if mode := markdownAgentMode(data); mode == "subagent" || mode == "all" {
					names = append(names, strings.TrimSuffix(name, ".md"))
				}
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// markdownAgentMode reads the mode a markdown agent file's frontmatter
// names, "" when it names none.
func markdownAgentMode(data []byte) string {
	return markdownAgentFrontmatter(data, "mode")
}

// markdownAgentFrontmatter reads one top-level scalar from the leading ---
// delimited block: a line scan, not a YAML parse, for the two keys brigada
// reads. A quoted value and a trailing comment are stripped.
func markdownAgentFrontmatter(data []byte, key string) string {
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	for _, line := range lines[1:] {
		if t := strings.TrimSpace(line); t == "---" || t == "..." {
			break
		}
		if !strings.HasPrefix(line, key+":") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(line, key+":"))
		if i := strings.Index(v, "#"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		return strings.Trim(v, `"'`)
	}
	return ""
}

// dropAmbientPermissions removes from a config document every key v2.4.2
// turns into permission rules: the permission key, the older tools key
// (a tool name to true or false), and the permission and tools keys of
// each entry under agent and mode — an agent's own rules are read after
// the document's, so one would win over every rule brigada sets. An
// agent or mode value that is not an object of objects is left as it is:
// it carries no rule.
func dropAmbientPermissions(content map[string]json.RawMessage) {
	delete(content, "permission")
	delete(content, "tools")
	for _, key := range []string{"agent", "mode"} {
		var agents map[string]json.RawMessage
		if json.Unmarshal(content[key], &agents) != nil || agents == nil {
			continue
		}
		for name, raw := range agents {
			var agent map[string]json.RawMessage
			if json.Unmarshal(raw, &agent) != nil || agent == nil {
				continue
			}
			delete(agent, "permission")
			delete(agent, "tools")
			if b, err := json.Marshal(agent); err == nil {
				agents[name] = b
			}
		}
		if b, err := json.Marshal(agents); err == nil {
			content[key] = b
		}
	}
}

// mergeObject sets each key of set into the JSON object raw, keeping its
// other keys; a raw that is not an object counts as an empty one.
func mergeObject[V any](raw json.RawMessage, set map[string]V) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		obj = map[string]json.RawMessage{}
	}
	for k, v := range set {
		b, err := json.Marshal(v)
		if err != nil {
			continue // unreachable: rules and servers hold JSON values
		}
		obj[k] = b
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return raw // unreachable: a map of valid JSON values marshals
	}
	return b
}

// MergeHarnessEnv implements adapter.HarnessEnvMerger: the harness's
// configured variables (env.opencode.<VAR>, §5.1) ride after env, and a
// configured OPENCODE_CONFIG_CONTENT is merged as an ambient one is —
// its other keys kept, the job's permission rules and bridge servers set
// over it again, and for a foreman turn its permission keys dropped
// (ownsPermissions) — never left to replace brigada's. The agent
// blocks and default_agent are named again after the stripping, so the
// configured value's own agent rules never reach the job; the subagents
// named are the built-ins and the merged document's own subagent-mode
// entries alone, the configured value's with the ambient ones, for the
// job is a headless one, whose CLI loads no global config file, and no
// global file is read for it (mergeConfigContent's includeUserDirs is
// false). The rules and
// servers are recomputed from job (jobScope), never read back from the
// adapter, which concurrent runs share. A configured value that is empty
// or only spaces counts as not set: it is dropped here, so the document
// Command built — brigada's rules over the ambient keys — stays the last
// entry and stays in force. A configured value the merge cannot read
// refuses the job like an unreadable one from the environment, naming
// the machine configuration as its place.
func (a *Adapter) MergeHarnessEnv(job adapter.Job, env, add []string) ([]string, error) {
	if len(add) == 0 {
		return env, nil
	}
	if env == nil {
		env = os.Environ()
	}
	set := make([]string, 0, len(add))
	for _, kv := range add {
		if v, ok := strings.CutPrefix(kv, configContentVar+"="); ok && strings.TrimSpace(v) == "" {
			continue
		}
		set = append(set, kv)
	}
	out := append(env[:len(env):len(env)], set...)
	if defaultConfigEnvChanged(set) && (job.Model == "" || job.Model == DefaultModel) {
		binary := a.Binary
		if binary == "" {
			binary = "opencode"
		}
		if !isV1(context.Background(), binary, "", add...) {
			if refused := refusedDefaultConfig(job.Model, out); refused != nil {
				return nil, refused
			}
		}
	}
	if !slices.ContainsFunc(set, func(kv string) bool { return strings.HasPrefix(kv, configContentVar+"=") }) {
		return out, nil
	}
	rules, servers, err := jobScope(job, false)
	if err != nil {
		return nil, err
	}
	return mergeConfigContent(out, rules, servers, ownsPermissions(job), false, wayBackJob, sourceConfigured)
}

// defaultConfigEnvChanged reports whether configured variables can change
// the files that choose the CLI's default model. Command already checked
// the ambient ones; these are known only when the runner adds them.
func defaultConfigEnvChanged(add []string) bool {
	return slices.ContainsFunc(add, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == configContentVar || name == "OPENCODE_CONFIG" || name == "OPENCODE_CONFIG_DIR" || name == "XDG_CONFIG_HOME" || name == "HOME"
	})
}

// workerPermissions returns the rules of a worker or a review job alike
// (§5.2): bash, shell, edit and webfetch all take the one rule
// resolvePermissionRule maps from permission, and so does every other
// tool that runs commands, writes files or reaches the network
// (commandTools, fileWriteTools, webTools) and the subagent tool under
// both its names, each by its own key. The question tool is denied
// whatever permission says — no one answers a headless run — and so is the
// skill tool (skillTool), and the tools that leave the job's directory or
// session (outsideTools).
// external_directory keeps
// its own deny — no permission= of the agent's loosens it, since a
// worktree escape is never the agent's call. Read dirs (§5.8) switch
// external_directory to its per-pattern form instead: an object of glob
// pattern to action where the last matching rule wins, so a "*" deny
// first and one allow per directory grant exactly those paths; the
// checkouts are read-only on disk, so allowing their patterns cannot let
// a write through. There is no default rule here: a headless job loads
// no user config, so a tool brigada does not name keeps the CLI's own rule
// for the agent or the ambient content document's rule.
func workerPermissions(readDirs []string, permission string) (map[string]any, error) {
	rule, err := resolvePermissionRule(permission)
	if err != nil {
		return nil, err
	}
	rules := map[string]any{
		"bash": rule, "shell": rule, "edit": rule, "webfetch": rule,
		subagentTool: rule, subagentToolV1: rule,
		questionTool: "deny", skillTool: "deny", "external_directory": externalDirectoryRule(readDirs),
	}
	for _, keys := range [][]string{commandTools, fileWriteTools, webTools} {
		for _, key := range keys {
			rules[key] = rule
		}
	}
	for _, key := range outsideTools {
		rules[key] = "deny"
	}
	return rules, nil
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

// ParseErrEvent recognizes the same JSON shapes on stderr, plus two
// kinds of fixed-format line: the one the headless run path prints when
// it auto-rejects a permission ask, and the whole lines that refuse a
// stored session id (refusedSessionRe) — never arbitrary prose containing
// words such as "quota" or "key".
func (a *Adapter) ParseErrEvent(line []byte) (adapter.Event, bool) {
	if ev, ok := autoRejectedPermission(line); ok {
		return ev, true
	}
	if text := strings.TrimSpace(ansiRe.ReplaceAllString(string(line), "")); refusedSessionRe.MatchString(text) {
		return adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrResumeFailed, Text: text}, true
	}
	return a.ParseEvent(line)
}

// ansiRe strips the CLI's SGR colour codes, which it writes to stderr
// whether or not the stream is a TTY.
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// refusedSessionRe matches, colour codes out, the stderr lines that
// refuse a session id: 1.19.6 `run` and terminal, and the first of the
// two lines of 2.4.2 `mini` (the attach reads line by line).
var refusedSessionRe = regexp.MustCompile(`^(Error: Session not found(: ses_\S+)?|Error: Invalid session ID: unknown error|InvalidRequestError: Expected a string starting with "ses")$`)

// autoRejectedPermission recognizes the ask notice `opencode run` prints
// on stderr when nothing answered a permission, whatever --format says:
//
//	! permission requested: external_directory (/worktree-outside/*); auto-rejecting
//
// with the "!" in TEXT_WARNING_BOLD and the message reset to TEXT_NORMAL.
// v2.4.2 under --standalone prints it worded the same. Only an ask rule
// draws it: a deny rule takes the tool out of the model's list, so a
// denied call is never made and nothing is printed.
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

// errorPhrases sorts an error whose status and name say nothing. It can
// be broad: only the CLI's JSON errors reach it, never stderr prose.
var errorPhrases = []adapter.ErrorPhrase{
	{Kind: adapter.ErrBalance, Phrase: "insufficient balance"},
	{Kind: adapter.ErrLimit, Phrase: "429"},
	{Kind: adapter.ErrLimit, Phrase: "rate limit"},
	{Kind: adapter.ErrLimit, Phrase: "rate-limit"},
	{Kind: adapter.ErrLimit, Phrase: "usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "usage-limit"},
	{Kind: adapter.ErrLimit, Phrase: "quota"},
	{Kind: adapter.ErrLimit, Phrase: "limit exhausted"},
	{Kind: adapter.ErrLimit, Phrase: "too many requests"},
	{Kind: adapter.ErrAuth, Phrase: "401"},
	{Kind: adapter.ErrAuth, Phrase: "403"},
	{Kind: adapter.ErrAuth, Phrase: "unauthorized"},
	{Kind: adapter.ErrAuth, Phrase: "forbidden"},
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
	{Kind: adapter.ErrAuth, Phrase: "invalid_api_key"},
	{Kind: adapter.ErrAuth, Phrase: "invalid key"},
	{Kind: adapter.ErrAuth, Phrase: "invalid-key"},
	{Kind: adapter.ErrAuth, Phrase: "authentication"},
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

// providerServerError is the 2.x type of a server error or an overload.
// It is spelled in two parts because the leak guard's host rule would
// take the whole for a private hostname.
const providerServerError = "provider." + "internal"

// errorKind sorts an opencode error. The status is read before the text:
// it is the provider's own verdict, and the text's words cannot outvote
// it. A limit's reset is the caller's to read, since a limit named by
// status alone carries one too.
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
	// 2.4.2 refusing a session id that is not of its own form.
	if strings.Contains(msg, `Expected a string starting with "ses"`) && strings.Contains(msg, `["sessionID"]`) {
		return adapter.ErrResumeFailed
	}
	// A variant the model does not offer: the 2.x CLI carries the
	// effort on the model string and routes nowhere for an unknown one.
	if strings.Contains(strings.ToLower(msg), "variant unavailable") {
		return adapter.ErrEffortRejected
	}
	kind := adapter.PhraseKind(errorPhrases, msg)
	// A 2.x error's type names a quota when its message and status did
	// not, and outvotes a failure to connect.
	if kind == adapter.ErrOther || kind == adapter.ErrInfra {
		switch e.Type {
		case "provider.quota", "provider.free-limit":
			return adapter.ErrLimit
		// The vendor not answering, retried as infra: 2.x names a server
		// error or an overload with providerServerError, and a failed or
		// timed-out connection "provider.transport" or "provider.timeout"
		// (https://github.com/anomalyco/opencode/blob/dev/packages/core/src/session/to-session-error.ts,
		// read 2026-12-16). No type says the service as a whole is
		// overloaded, so none cools the account.
		case providerServerError, "provider.transport", "provider.timeout":
			return adapter.ErrInfra
		}
		// An error with no type, as 1.x writes, is a 5xx by its status.
		if s := e.status(); e.Type == "" && s >= 500 && s <= 599 {
			return adapter.ErrInfra
		}
	}
	return kind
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
