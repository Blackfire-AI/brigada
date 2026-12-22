package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/codex"
	"github.com/Blackfire-AI/brigada/internal/adapter/dsh"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/adapter/qwencode"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runner"
)

// runRunner is the runner role (§5.1): it advertises one or several
// agents — each a harness and a model on this machine, with the task
// classes it takes — and long-polls the engine for jobs, one at a
// time: workspace, worker, result contract, check, push. The engine
// starts on demand here too (§13); before it is up the runner waits
// and retries, which is also how it survives an engine's restart.
func runRunner(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("runner",
		"brigada runner [--agent SPEC]... [--harness HARNESS] [--model MODEL] [--classes CLASSES] [--agent-file PATH] [--worker-script PATH] [--labels LABELS] [--max-parallel N] [--no-start]",
		"Run a runner that leases jobs, runs workers and checks, and pushes task branches; --agent once per harness and model.")
	stderr = commandStderr(stderr, fs.Name())
	common := addCommon(fs)
	var (
		harness      string
		model        string
		workerScript string
		agentFile    string
		classes      string
		labels       string
		maxParallel  int
		noStart      bool
	)
	fs.StringVar(&harness, "harness", "claude", "the harness this runner offers: claude, kimi, codex, opencode, dsh (experimental; every dsh job is refused until a verified isolation exists), qwen-code (experimental), or fake with --worker-script")
	fs.StringVar(&model, "model", "", "the model to run (claude default: sonnet; kimi, codex, opencode and qwen-code default: the CLI's own; opencode model: provider/model; dsh default: deepseek-flash (every dsh job is refused until a verified isolation exists); fake default: fake-1)")
	fs.StringVar(&workerScript, "worker-script", "", "with --harness fake: the scripted worker the fake adapter drives (tests)")
	fs.StringVar(&agentFile, "agent-file", "", "with --harness kimi: the agent definition file the CLI session starts under")
	fs.StringVar(&classes, "classes", defaultClasses, "the task classes this runner takes, comma-separated, or none")
	fs.StringVar(&labels, "labels", "", "labels this runner offers on every lease poll, comma-separated")
	fs.IntVar(&maxParallel, "max-parallel", 0, "how many concurrent jobs this runner runs, advertised at register (0 = unset, one at a time)")
	fs.BoolVar(&noStart, "no-start", false, "do not start the engine on demand; fail when none is running")
	agents := &agentSpecs{}
	fs.Var(agents, "agent", "one offered agent, --agent once per harness and model: harness=<h>[,model=<m>][,classes=<c1>+<c2>|none][,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,tools=<p1>+<p2>|none][,permission=<mode>][,read-scope=true|false]; permission= is the mode the harness runs in (claude default: bypassPermissions) and tools= its deprecated alias; read-scope= turns the read-scope hook off (default on); account defaults to the harness name; quota_scope defaults to opencode/<provider> for opencode and the account label elsewhere; effort is validated per harness (claude, codex, opencode, dsh; kimi and qwen-code have none; every dsh job is refused until a verified isolation exists); tools= (claude only) takes Claude Code tool patterns under acceptEdits, none = file tools only; replaces --harness/--model/--classes/--agent-file")
	if code, stop := common.parse(stdout, stderr, args); stop {
		return code
	}
	if extra := fs.Args(); len(extra) > 0 {
		return usagef(stderr, "runner takes no arguments, got %q", extra)
	}
	rt, code := resolveRuntime(common, stderr)
	if code != 0 {
		return code
	}
	// Absolute before moveToStateDir changes the working directory, or a
	// relative --config would resolve to the wrong place.
	jobConfig, err := absJobConfig(rt.configPath)
	if err != nil {
		return fail(stderr, err)
	}
	if code := moveToStateDir(rt, stderr); code != 0 {
		return code
	}

	// The shorthand flags describe one agent; --agent describes every
	// one itself. Mixing the two forms is a usage error, so an argument
	// cannot be read as overriding half of another.
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case len(agents.specs) > 0:
		for _, name := range []string{"harness", "model", "classes", "agent-file"} {
			if set[name] {
				return usagef(stderr, "--agent and --%s cannot be mixed: --agent describes every agent itself", name)
			}
		}
	default:
		if !set["classes"] {
			classes = strings.Join(harnessDefaultClasses(harness), ",")
		}
		// none is a foreman-only agent, as classes=none is in --agent.
		list := []string{}
		if classes != "none" {
			if list = splitList(classes); len(list) == 0 {
				return usagef(stderr, "the agent for harness %q takes no classes: --classes must name at least one, or none", harness)
			}
		}
		for _, class := range list {
			if err := engine.ValidateClass(class); err != nil {
				return usagef(stderr, "--classes: %v", err)
			}
		}
		agents.specs = append(agents.specs, agentSpec{
			harness: harness, model: model, classes: list, agentFile: agentFile,
		})
	}

	for _, w := range rt.file.Warnings {
		fmt.Fprintf(stderr, "brigada: warning: config: %s\n", w)
	}
	for _, spec := range agents.specs {
		for _, w := range spec.warnings() {
			fmt.Fprintf(stderr, "brigada: warning: %s\n", w)
		}
	}
	ads, adverts, err := resolveRunnerAgents(rt, agents.specs, workerScript)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return fail(stderr, err)
		}
		return usagef(stderr, "%v", err)
	}

	if code := ensureEngine(ctx, rt, noStart, stderr); code != 0 {
		return code
	}
	name, secret, err := lifecycle.TokenForRole(rt.paths.Tokens, "runner")
	if err != nil {
		return fail(stderr, err)
	}
	parts := make([]string, len(adverts))
	for i, a := range adverts {
		model := a.Model
		if a.Effort != "" {
			model += "@" + a.Effort
		}
		classes := strings.Join(a.Classes, ",")
		if len(a.Classes) == 0 {
			classes = "none"
		}
		parts[i] = fmt.Sprintf("%s (model %s, tier %s, classes %s)", a.Harness, model, rt.file.Caps.TierOf(a.Harness, a.Model), classes)
		// An explicit tools= scope is shown as the alias still changes what
		// claude runs; otherwise the resolved permission is the scope.
		switch {
		case a.Tools != "":
			parts[i] += " tools " + a.Tools
		case a.Permission != "":
			parts[i] += " permission " + a.Permission
		}
	}
	// The configured env.<harness>.<VAR> references resolve here, at every
	// runner start, whoever started it; a refused reference stops the start.
	harnessEnv, err := resolveRunnerHarnessEnv(rt.file.Env, adverts, nil)
	if err != nil {
		return fail(stderr, err)
	}
	// The startup line prints from inside Run, once the runner holds its
	// state directory's lock: printed here, a second process on the same
	// state directory would announce itself up and then be refused.
	if err := runner.Run(ctx, runner.Config{
		Socket:      rt.paths.Socket,
		Token:       secret,
		StateDir:    runnerStateDir(rt),
		JobStateDir: rt.stateDir, // absolute since moveToStateDir
		JobConfig:   jobConfig,
		Agents:      adverts,
		AgentSpecs:  runnerSpecStrings(agents.specs),
		Adapters:    ads,
		Labels:      splitList(labels),
		MaxParallel: maxParallel,
		HarnessEnv:  harnessEnv,
		ClassCaps:   rt.file.TimeCaps.RunnerCaps(),
		Ready: func() {
			fmt.Fprintf(stdout, "runner %s up on %s offering %s\n", name, rt.paths.Socket, strings.Join(parts, "; "))
			for _, a := range adverts {
				if a.Family == "" {
					fmt.Fprintf(stdout, "%s/%s: model family unknown; it takes no review that needs another family (give provider/model to fix)\n", a.Harness, a.Model)
				}
			}
		},
	}); err != nil {
		return fail(stderr, fmt.Errorf("runner: %w", err))
	}
	return 0
}

// resolveRunnerHarnessEnv resolves the env references of the harnesses the
// runner offers, each harness once however many models it offers.
func resolveRunnerHarnessEnv(refs map[string]map[string]string, adverts []api.Agent, run lifecycle.SecretCommand) (map[string][]string, error) {
	var offered []string
	for _, a := range adverts {
		if !slices.Contains(offered, a.Harness) {
			offered = append(offered, a.Harness)
		}
	}
	return lifecycle.ResolveHarnessEnv(refs, offered, run)
}

// agentSpec is one offered agent as the --agent flag describes it.
type agentSpec struct {
	harness string
	model   string
	classes []string
	account string
	// quotaScope is the explicit quota_scope= value (§8): "" when unset,
	// which derives the default (see quotaScopeLabel).
	quotaScope string
	agentFile  string
	effort     string
	// tools is the explicit tools= scope: nil when unset, an empty
	// non-nil list for none. toolsText is the claude agent's effective
	// scope as registered, filled once the runner resolves it.
	tools     []string
	toolsText string
	// permission is the explicit permission= mode (§5.2): "" when unset.
	// tools= is its deprecated alias; resolve gives the effective value.
	permission string
	// readScope is the explicit read-scope= switch (#131): nil when unset,
	// which is on.
	readScope *bool
}

// resolve gives the agent's effective permission and read-scope switch:
// the flag over the config file over the harness default, with tools= read
// as the deprecated alias of permission=. This is the one resolved value
// the job grant takes; nothing here interprets the permission string.
func (s agentSpec) resolve(file lifecycle.FileConfig) (permission string, readScope bool) {
	model := s.model
	if model == "" {
		model = runnerDefaultModel(s.harness)
	}
	permission = lifecycle.ResolvePermission(s.harness, s.permission, s.tools, file.AgentPermission(s.harness, model))
	readScope = file.AgentReadScope(s.harness, model)
	if s.readScope != nil {
		readScope = *s.readScope
	}
	return permission, readScope
}

// warnings are the deprecation notices of the agent's own flags.
func (s agentSpec) warnings() []string {
	if s.tools != nil {
		return []string{"--agent tools=: " + adapter.DeprecatedKeyWarning("tools")}
	}
	return nil
}

// accountLabel is the account the agent's quota is shared under (§8): the
// explicit account= label, else the harness name — one login per CLI on
// a runner is the common shape, so the account is the harness's login.
func (s agentSpec) accountLabel() string {
	if s.account != "" {
		return s.account
	}
	return s.harness
}

// quotaScopeLabel is the quota scope the agent cools under (§8): the
// explicit quota_scope= value, else the derived default — opencode
// agents share one scope per provider, "opencode/" plus the model's
// first path segment (opencode/zai-coding-plan, opencode/deepseek,
// opencode/default), and every other harness uses its account label, so
// single-provider behaviour is unchanged. The derivation must match the
// quota_scope migration's backfill: a re-register that derives a
// different scope flips the agent's cooling group.
func (s agentSpec) quotaScopeLabel() string {
	if s.quotaScope != "" {
		return s.quotaScope
	}
	if s.harness == "opencode" {
		model := s.model
		if model == "" {
			model = runnerDefaultModel(s.harness)
		}
		if before, _, ok := strings.Cut(model, "/"); ok {
			model = before
		}
		return "opencode/" + model
	}
	return s.accountLabel()
}

// defaultClasses is what an agent takes when nothing narrows it, in every
// harness — the shorthand --classes default and the --agent form's own,
// kept one constant so the two forms cannot drift. A review runs under the
// agent's permission= like any job.
var defaultClasses = func() string {
	var names []string
	for _, c := range engine.TaskClasses() {
		names = append(names, c.Name)
	}
	return strings.Join(names, ",")
}()

// harnessDefaultClasses is what an agent of the harness takes when no
// classes were given: the same for every harness.
func harnessDefaultClasses(harness string) []string {
	return splitList(defaultClasses)
}

// agentSpecs is the repeatable --agent flag: one agentSpec per value.
type agentSpecs struct {
	specs []agentSpec
}

func (s *agentSpecs) String() string {
	if len(s.specs) == 0 {
		return ""
	}
	out := make([]string, len(s.specs))
	for i, spec := range s.specs {
		out[i] = spec.String()
	}
	return strings.Join(out, " ")
}

// Set parses one --agent value: harness=<h>[,model=<m>][,classes=<c1>+<c2>|none]
// [,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,tools=<p1>+<p2>|none]. The harness
// is required; the
// rest keeps its harness's default. Everything but existence is validated here, so a
// bad agent is a startup failure, never a job's.
func (s *agentSpecs) Set(v string) error {
	var spec agentSpec
	classesNone := false
	classesGiven := false
	for _, field := range strings.Split(v, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			return fmt.Errorf("--agent %q: want harness=<h>[,model=<m>][,classes=<c1>+<c2>|none][,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,tools=<p1>+<p2>|none][,permission=<rule>][,read-scope=<scope>]", v)
		}
		switch key {
		case "harness":
			spec.harness = value
		case "model":
			spec.model = value
		case "classes":
			classesGiven = true
			classesNone = value == "none"
			if value == "none" {
				spec.classes = []string{}
			} else {
				spec.classes = splitPlusList(value)
			}
		case "account":
			spec.account = value
		case "quota_scope":
			spec.quotaScope = value
		case "agent-file":
			spec.agentFile = value
		case "effort":
			spec.effort = value
		case "tools":
			tools, err := lifecycle.ParseTools(value)
			if err != nil {
				return fmt.Errorf("--agent %q: tools: %w", v, err)
			}
			spec.tools = tools
		case "permission":
			if err := adapter.ValidatePermission(value); err != nil {
				return fmt.Errorf("--agent %q: permission: %w", v, err)
			}
			spec.permission = value
		case "read-scope":
			on, err := strconv.ParseBool(value)
			if err != nil {
				return fmt.Errorf("--agent %q: read-scope: want true or false, got %q", v, value)
			}
			spec.readScope = &on
		default:
			return fmt.Errorf("--agent %q: unknown field %q; want harness, model, classes, account, quota_scope, agent-file, effort, tools, permission or read-scope", v, key)
		}
	}
	if spec.permission != "" && spec.tools != nil && adapter.ToolsAliasPermission(spec.tools) != spec.permission {
		return fmt.Errorf("--agent %q: tools= is the deprecated alias of permission= and they disagree; keep permission=", v)
	}
	if spec.harness == "" {
		return fmt.Errorf("--agent %q: harness=<h> is required", v)
	}
	if !classesGiven {
		spec.classes = harnessDefaultClasses(spec.harness)
	}
	if !classesNone && len(spec.classes) == 0 {
		return fmt.Errorf("--agent %q: classes is empty; name at least one, + -separated", v)
	}
	// Last, so an unknownClassError says the line has no other fault.
	for _, class := range spec.classes {
		if engine.ValidateClass(class) != nil {
			return &unknownClassError{line: v, class: class, spec: spec}
		}
	}
	s.specs = append(s.specs, spec)
	return nil
}

func (s agentSpec) String() string {
	fields := []string{"harness=" + s.harness}
	if s.model != "" {
		fields = append(fields, "model="+s.model)
	}
	if len(s.classes) > 0 {
		fields = append(fields, "classes="+strings.Join(s.classes, "+"))
	} else {
		fields = append(fields, "classes=none")
	}
	if s.account != "" {
		fields = append(fields, "account="+s.account)
	}
	if s.quotaScope != "" {
		fields = append(fields, "quota_scope="+s.quotaScope)
	}
	if s.agentFile != "" {
		fields = append(fields, "agent-file="+s.agentFile)
	}
	if s.effort != "" {
		fields = append(fields, "effort="+s.effort)
	}
	if s.tools != nil {
		text := "none"
		if len(s.tools) > 0 {
			text = strings.Join(s.tools, "+")
		}
		fields = append(fields, "tools="+text)
	}
	if s.permission != "" {
		fields = append(fields, "permission="+s.permission)
	}
	if s.readScope != nil {
		fields = append(fields, "read-scope="+strconv.FormatBool(*s.readScope))
	}
	return strings.Join(fields, ",")
}

// splitList splits a comma-separated flag value into a non-nil list,
// dropping empty fields.
func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// splitPlusList splits a plus-separated --agent classes value, dropping
// empty fields.
func splitPlusList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, "+") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// runnerDefaultModel is the model recorded when a harness has no model flag.
func runnerDefaultModel(harness string) string {
	switch harness {
	case "claude":
		return "sonnet"
	case "codex":
		return codex.DefaultModel
	case "kimi":
		return kimi.DefaultModel
	case "opencode":
		return opencode.DefaultModel
	case "dsh":
		return dsh.DefaultModel
	case "qwen-code":
		return qwencode.DefaultModel
	case "fake":
		return "fake-1"
	}
	return ""
}

// resolveRunnerAgents is shared by runner and init: validation, defaults and
// effective advertisements must agree before init starts a detached runner.
func resolveRunnerAgents(rt *runtime, specs []agentSpec, workerScript string) ([]adapter.Adapter, []api.Agent, error) {
	var ads []adapter.Adapter
	var adverts []api.Agent
	seen := map[string]bool{}
	for _, spec := range specs {
		if spec.model == "" {
			spec.model = runnerDefaultModel(spec.harness)
		}
		pair := spec.harness + "/" + spec.model
		if seen[pair] {
			return nil, nil, fmt.Errorf("agent %s is offered twice: one agent per harness and model per runner", pair)
		}
		seen[pair] = true
		var ad adapter.Adapter
		// The agent's resolved permission= value rides its advertisement to
		// the job grant; the read-scope switch goes to the code that
		// installs the hook.
		permission, readScope := spec.resolve(rt.file)
		if spec.tools != nil && spec.harness != "claude" {
			return nil, nil, fmt.Errorf("--agent tools=: %s", lifecycle.ToolsRefusal(spec.harness))
		}
		switch spec.harness {
		case "claude":
			if spec.agentFile != "" {
				return nil, nil, fmt.Errorf("--agent-file is a --harness kimi flag; the claude harness takes none")
			}
			// The flag wins over the config key. Neither set is nil: no
			// scope to register, the permission shows instead; none is empty.
			tools := spec.tools
			if tools == nil {
				tools = rt.file.Tools["claude/"+spec.model]
			}
			ad = &claude.Adapter{NoReadScope: !readScope}
			spec.toolsText = claude.ScopeText(tools)
		case "kimi":
			// The agent file is resolved and checked here, not at the
			// first job: a typo in the path is a startup failure, never
			// a job's.
			if spec.agentFile != "" {
				abs, err := filepath.Abs(spec.agentFile)
				if err != nil {
					return nil, nil, fmt.Errorf("agent-file: %w", err)
				}
				if _, err := os.Stat(abs); err != nil {
					return nil, nil, fmt.Errorf("agent-file: %w", err)
				}
				spec.agentFile = abs
			}
			ad = &kimi.Adapter{AgentFile: spec.agentFile}
		case "codex":
			if spec.agentFile != "" {
				return nil, nil, fmt.Errorf("--agent-file is a --harness kimi flag; the codex harness takes none")
			}
			ad = &codex.Adapter{}
		case "opencode":
			if spec.agentFile != "" {
				return nil, nil, fmt.Errorf("--agent-file is a --harness kimi flag; the opencode harness takes none")
			}
			ad = &opencode.Adapter{}
		case "dsh":
			if spec.agentFile != "" {
				return nil, nil, fmt.Errorf("--agent-file is a --harness kimi flag; the dsh harness takes none")
			}
			ad = &dsh.Adapter{}
		case "qwen-code":
			if spec.agentFile != "" {
				return nil, nil, fmt.Errorf("--agent-file is a --harness kimi flag; the qwen-code harness takes none")
			}
			ad = &qwencode.Adapter{}
		case "fake":
			if spec.agentFile != "" {
				return nil, nil, fmt.Errorf("--agent-file is a --harness kimi flag; the fake harness takes none")
			}
			if workerScript == "" {
				return nil, nil, fmt.Errorf("--harness fake needs --worker-script: the scripted worker the fake adapter drives")
			}
			ad = &fake.Adapter{Script: workerScript}
		default:
			return nil, nil, fmt.Errorf("unknown harness %q; want claude, kimi, codex, opencode, dsh, qwen-code or fake", spec.harness)
		}
		if err := adapter.ValidateEffort(spec.harness, spec.effort); err != nil {
			return nil, nil, fmt.Errorf("--agent harness=%s: %v", spec.harness, err)
		}
		ads = append(ads, ad)
		// Unknown custom aliases retain AgentFamily's harness fallback;
		// OpenCode's CLI default stays empty because its provider is unknown.
		family, _ := adapter.AgentFamily(spec.harness, spec.model)
		adverts = append(adverts, api.Agent{
			Effort:  spec.effort,
			Adapter: ad.Name(),
			Harness: spec.harness,
			Model:   spec.model,
			Family:  family,
			Account: spec.accountLabel(),
			Classes: spec.classes,
			Tools:   spec.toolsText,

			Permission: permission,
			QuotaScope: spec.quotaScopeLabel(),
		})
	}

	return ads, adverts, nil
}

func runnerSpecStrings(specs []agentSpec) []string {
	out := make([]string, len(specs))
	for i, spec := range specs {
		out[i] = spec.String()
	}
	return out
}
