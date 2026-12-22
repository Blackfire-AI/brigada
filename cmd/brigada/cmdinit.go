package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/caps"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/term"
)

// initBinary is empty in production (this executable); integration tests for
// init and start use the built CLI for real detached engine and runner startup.
var initBinary string

var initCPUCount = goruntime.NumCPU

// Per-harness account defaults, displayed in initHarnesses order.
// Every cap is clamped to tasks at once.
var initAccountDefaults = map[string]int{
	"claude": 3, "codex": 2, "kimi": 1, "opencode": 2, "dsh": 1, "qwen-code": 1,
}

// runInit is brigada init's orchestration: each phase on the flow does one
// step of the setup and returns init's exit code when it stops init there.
func runInit(ctx context.Context, args []string, stdout, stderr io.Writer) (code int) {
	fs := newFlagSet("init",
		"brigada init [--probe | --yes] [--verbose] [--now] [options] (inside one repository, or in a folder holding several: then --all selects them)",
		"Probe and confirm setup of one repository or a folder of repositories.")
	stderr = commandStderr(stderr, fs.Name())
	f := &initFlow{
		fs:           fs,
		args:         args,
		stdout:       stdout,
		stderr:       stderr,
		reader:       bufio.NewReader(projectStdin),
		askedHarness: map[string]bool{},
		shown:        map[string]bool{},
	}
	registerInitFlags(fs, &f.flags)
	if code, stop := parseInitFlags(f); stop {
		return code
	}
	if *f.flags.takeDefault != "" {
		// Resets one generated file; no probe, plan or engine (§5.9).
		return runTakeDefault(stdout, stderr, *f.flags.takeDefault)
	}
	// Setup refusals retain init’s exit code 1; flag and argument errors above use 2.
	defer func() {
		if code != 0 {
			code = 1
		}
	}()
	if code, stop := validateInitFlags(f); stop {
		return code
	}
	if code, stop := f.selectRepository(ctx); stop {
		return code
	}
	f.printHeader()
	rt, exit := f.loadRuntime()
	if exit != 0 {
		return exit
	}
	repeatedSetup, exit := f.loadForemanDefaults(ctx, rt)
	if exit != 0 {
		return exit
	}
	if exit := f.loadSavedAgents(rt); exit != 0 {
		return exit
	}
	f.printIntro(repeatedSetup)
	f.detectTerminal()
	f.detectModels(ctx)
	if exit := f.selectWorkers(rt); exit != 0 {
		return exit
	}
	if exit := f.selectAgents(rt); exit != 0 {
		return exit
	}
	if exit := f.keepSavedAgents(rt); exit != 0 {
		return exit
	}
	if exit := f.selectParallel(); exit != 0 {
		return exit
	}
	f.planCaps(rt)
	if exit := f.readProjectConfig(); exit != 0 {
		return exit
	}
	if exit := f.selectCheck(); exit != 0 {
		return exit
	}
	if exit := f.proposeConfig(); exit != 0 {
		return exit
	}
	if exit := f.selectPermissions(rt); exit != 0 {
		return exit
	}
	f.printSelection(ctx, rt, f.origin, f.root)
	f.planFiles()
	f.printPlan(rt)
	if code, stop := f.confirmPlan(rt); stop {
		return code
	}
	if exit := f.probePush(ctx); exit != 0 {
		return exit
	}
	if exit := f.writePlan(ctx, rt); exit != 0 {
		return exit
	}
	if exit := f.registerProject(ctx, rt); exit != 0 {
		return exit
	}
	if exit := f.startRunner(ctx, rt); exit != 0 {
		return exit
	}
	f.printSummary()
	return 0
}

func initPickRange(size int) string {
	if size == 0 {
		return ""
	}
	if size == 1 {
		return "1"
	}
	return fmt.Sprintf("1-%d", size)
}

func initMenuModelName(entry initModelEntry) string {
	if entry.name != "" {
		return entry.name
	}
	return initModelName(entry.value)
}

// A typed resolved default name has the same metadata as its menu entry.
func initPickedModel(harness, model string, sources map[string]initModelSource) initModelEntry {
	for _, entry := range sources[harness].entries {
		if entry.value == model || entry.name == model {
			return entry
		}
	}
	entry := initModelEntry{value: model, name: initModelName(model)}
	if harness == "claude" {
		entry.effortLevels = adapter.EffortLevels(harness)
	}
	return entry
}

// initMarkSaved marks the source's models that the agents file registers, of
// any harness, so the superseded filter of initEligibleEntries keeps them and a
// rerun does not drop their lines.
func initMarkSaved(source initModelSource, saved []agentSpec) initModelSource {
	source.entries = slices.Clone(source.entries)
	for i := range source.entries {
		if slices.ContainsFunc(saved, func(spec agentSpec) bool { return spec.model == source.entries[i].value }) {
			source.entries[i].saved = true
		}
	}
	return source
}

// readInitProjectForeman asks the engine which foreman the project already
// has, starting a stopped engine on demand when its state directory holds a
// store. A repo with no project or no foreman is not an error: known is false.
func readInitProjectForeman(ctx context.Context, rt *runtime, origin string) (spec agentSpec, known bool, err error) {
	paths := rt.paths
	if !lifecycle.EngineRunning(ctx, paths.Socket) {
		if _, err := os.Stat(paths.Store); err != nil {
			if os.IsNotExist(err) {
				return agentSpec{}, false, nil
			}
			return agentSpec{}, false, err
		}
		if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{
			Socket: paths.Socket, StateDir: rt.stateDir,
			ConfigPath: rt.configForStart(), Binary: initBinary,
		}); err != nil {
			return agentSpec{}, false, err
		}
	}
	_, secret, err := lifecycle.TokenForRole(paths.Tokens, "client")
	if err != nil {
		return agentSpec{}, false, err
	}
	client := api.NewClient(paths.Socket, secret)
	defer client.CloseIdleConnections()
	setting, err := client.ProjectForeman(ctx, origin)
	if err != nil {
		var statusErr *api.StatusError
		if errors.As(err, &statusErr) && statusErr.Status == http.StatusNotFound {
			return agentSpec{}, false, nil
		}
		return agentSpec{}, false, err
	}
	if setting.Harness == "" || setting.Model == "" {
		return agentSpec{}, false, nil
	}
	return agentSpec{harness: setting.Harness, model: setting.Model, effort: setting.Effort}, true, nil
}

// initForemanModel keeps the foreman's model in the menu when the CLI's list
// no longer shows it (a typed model, or one superseded since). It leaves the
// worker picks alone: the foreman menu marks current from the project.
func initForemanModel(source initModelSource, spec agentSpec) initModelSource {
	if spec.model == "" || slices.ContainsFunc(source.entries, func(e initModelEntry) bool {
		return e.value == spec.model || (e.name != "" && e.name == spec.model)
	}) {
		return source
	}
	entry := initPickedModel(spec.harness, spec.model,
		map[string]initModelSource{spec.harness: source})
	entry.value = spec.model
	entry.id = len(source.entries) + 1
	entry.saved = true
	source.entries = append(slices.Clone(source.entries), entry)
	return source
}

// Use the numbered menu's defaultID for saved models, including models no
// longer returned by the CLI's catalog.
func initCurrentModel(source initModelSource, spec agentSpec) initModelSource {
	source.entries = slices.Clone(source.entries)
	index := slices.IndexFunc(source.entries, func(entry initModelEntry) bool {
		return entry.value == spec.model
	})
	if index < 0 {
		entry := initPickedModel(spec.harness, spec.model,
			map[string]initModelSource{spec.harness: source})
		entry.value = spec.model
		entry.id = len(source.entries) + 1
		source.entries = append(source.entries, entry)
		index = len(source.entries) - 1
	}
	entry := &source.entries[index]
	entry.isCurrent = true
	source.defaultID = entry.id
	return source
}

func initForemanName(spec agentSpec, sources map[string]initModelSource) string {
	return agentName(spec.harness, initAgentModelName(spec, sources), spec.effort)
}

func initModelName(model string) string {
	if model == "default" {
		return "CLI default"
	}
	return model
}

func initModelFamily(harness, model string) (string, error) {
	if harness == "opencode" && model != "default" && !strings.Contains(model, "/") {
		return "", fmt.Errorf("opencode needs provider/model, e.g. zai-coding-plan/glm-5.3")
	}
	return adapter.AgentFamily(harness, model)
}

// printInitWrapped keeps prose within the terminal width. Continuations either
// align with a table cell or use the paragraph's continuation indent.
func printInitWrapped(w io.Writer, prefix, continuation, text string, maxWidth ...int) {
	var words []initWord
	for _, word := range strings.Fields(text) {
		words = append(words, initWord{" ", word})
	}
	printInitWords(w, prefix, continuation, words, maxWidth...)
}

// initWord is text that is never split at a space, with the separator that
// precedes it unless it starts a line.
type initWord struct{ sep, text string }

func printInitWords(w io.Writer, prefix, continuation string, words []initWord, maxWidth ...int) {
	limit := initPresentation(w).style.Width()
	if len(maxWidth) > 0 {
		limit = min(limit, maxWidth[0])
	}
	if term.VisibleWidth(prefix) >= limit-1 {
		printInitWrapped(w, "    ", "      ", strings.TrimSpace(prefix))
		prefix, continuation = "      ", "      "
	}
	line := prefix
	for _, next := range words {
		word := next.text
		separator := ""
		if line != prefix {
			separator = next.sep
		}
		if term.VisibleWidth(line+separator+word) >= limit && line != prefix {
			fmt.Fprintln(w, line)
			prefix, line, separator = continuation, continuation, ""
		}
		// Long identifiers and paths have no word boundary to wrap at.
		for term.VisibleWidth(line+separator+word) >= limit {
			room := limit - 1 - term.VisibleWidth(line+separator)
			if room <= 0 {
				fmt.Fprintln(w, line)
				prefix, line, separator = continuation, continuation, ""
				continue
			}
			part, rest := initSplitVisible(word, room)
			fmt.Fprintln(w, line+separator+part)
			word = rest
			prefix, line, separator = continuation, continuation, ""
		}
		line += separator + word
	}
	fmt.Fprintln(w, line)
}

func initHomePath(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if path == home {
			return "~"
		}
		if rel, ok := strings.CutPrefix(path, home+string(os.PathSeparator)); ok {
			return filepath.Join("~", rel)
		}
	}
	return path
}

// Describe command scopes without exposing Claude's Bash(...) syntax. Other
// tool patterns retain their names so a custom scope is still visible in full.
func initToolCommands(tools string) string {
	var commands []string
	for _, tool := range strings.Split(tools, "+") {
		if command, ok := strings.CutPrefix(tool, "Bash("); ok {
			command = strings.TrimSuffix(command, ")")
			commands = append(commands, strings.TrimSuffix(command, ":*"))
		} else {
			commands = append(commands, tool)
		}
	}
	return strings.Join(commands, ", ")
}

func initAgentRoles(classes []string) string {
	if len(classes) == 0 {
		return "foreman only"
	}
	if len(classes) == 3 && slices.Contains(classes, "implement") && slices.Contains(classes, "review") && slices.Contains(classes, "answer") {
		return "writes code, reviews"
	}
	var roles []string
	for _, class := range classes {
		switch class {
		case "implement":
			roles = append(roles, "writes code")
		case "review":
			roles = append(roles, "reviews")
		case "answer":
			roles = append(roles, "answers questions")
		default:
			roles = append(roles, "handles "+class+" tasks")
		}
	}
	if len(roles) == 1 {
		return roles[0] + " only"
	}
	return strings.Join(roles, ", ")
}

func initAgentModelName(s agentSpec, sources map[string]initModelSource) string {
	for _, entry := range sources[s.harness].entries {
		if entry.value == s.model {
			return initMenuModelName(entry)
		}
	}
	return initModelName(s.model)
}

func initFamilyName(family string) string {
	switch family {
	case "":
		return "unknown family"
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "moonshot":
		return "Moonshot"
	case "zhipu":
		return "Zhipu (GLM)"
	case "google":
		return "Google"
	case "deepseek":
		return "DeepSeek"
	case "alibaba":
		return "Alibaba"
	case "meta":
		return "Meta"
	case "mistral":
		return "Mistral"
	case "xiaomi":
		return "Xiaomi"
	case "meituan":
		return "Meituan"
	case "nvidia":
		return "NVIDIA"
	default:
		return family
	}
}

// printInitAgents is the Plan's foreman and agent table. The tier is what the
// foreman asks for per task; each row names the harness, model, family, tier
// and what the agent may do.
func printInitAgents(w io.Writer, agents []agentSpec, families int, requireFamily bool, foreman agentSpec, sources map[string]initModelSource, tier func(harness, model string) string) {
	out := initPresentation(w)
	style := out.style
	heading := "Plan"
	if out.styled {
		heading = style.Rule() + " Plan"
	}
	fmt.Fprintln(w, style.Bold(heading))
	foremanText := initForemanName(agentSpec{harness: foreman.harness, model: foreman.model}, sources)
	if foreman.effort != "" {
		foremanText += ", effort " + foreman.effort
	}
	printInitWrapped(w, "  "+style.Bold("Foreman:")+" ", "    ", foremanText)
	fmt.Fprintln(w, "  "+style.Bold("Agents (every model of each CLI; the foreman picks the tier per task):"))
	modelWidth, familyWidth, tierWidth := 0, 0, 0
	familyNames := make([]string, len(agents))
	modelCells := make([]string, len(agents))
	tiers := make([]string, len(agents))
	roles := make([]string, len(agents))
	roleWordWidth := 0
	// The phrases the table can print, besides the roles actually present.
	roleNeed := 0
	for _, role := range []string{initAgentRoles(nil), initAgentRoles([]string{"implement", "review", "answer"}), initAgentRoles([]string{"review"})} {
		roleNeed = max(roleNeed, initRoleWidth(role, 2))
	}
	for i, s := range agents {
		family, _ := adapter.AgentFamily(s.harness, s.model)
		family = initFamilyName(family)
		familyNames[i] = family
		modelCells[i] = initAgentModelName(s, sources)
		if s.effort != "" {
			modelCells[i] += style.Dim(" @" + s.effort)
		}
		tiers[i] = tier(s.harness, s.model)
		modelWidth = max(modelWidth, term.VisibleWidth(modelCells[i]))
		familyWidth = max(familyWidth, term.VisibleWidth(family))
		tierWidth = max(tierWidth, term.VisibleWidth(tiers[i]))
		roles[i] = initAgentRoles(s.classes)
		roleNeed = max(roleNeed, initRoleWidth(roles[i], 2))
		for _, word := range strings.Fields(roles[i]) {
			roleWordWidth = max(roleWordWidth, term.VisibleWidth(word))
		}
	}
	// Keep every row in the same layout. Rows stay on one line when the
	// role column can hold every role in at most two lines.
	stacked := 14+modelWidth+2+familyWidth+2+tierWidth+2+roleNeed >= style.Width()
	for i, s := range agents {
		// If the fixed columns leave no room for roles, put family, tier and
		// roles on a second line under the model column for every row. Very
		// long identifiers wrap within that column, with the rest on separate
		// lines.
		if stacked {
			indent := strings.Repeat(" ", 14)
			printInitWrapped(w, fmt.Sprintf("    %-9s ", s.harness), indent, modelCells[i])
			if 14+familyWidth+2+tierWidth+2+roleWordWidth >= style.Width() {
				printInitWrapped(w, indent, indent, style.Dim(familyNames[i]))
				printInitWrapped(w, indent, indent, tiers[i])
				printInitWrapped(w, indent, indent, roles[i])
			} else {
				prefix := indent + initPad(style.Dim(familyNames[i]), familyWidth) + "  " + initPad(tiers[i], tierWidth) + "  "
				printInitWrapped(w, prefix, strings.Repeat(" ", term.VisibleWidth(prefix)), roles[i])
			}
			continue
		}
		prefix := fmt.Sprintf("    %-9s ", s.harness) + initPad(modelCells[i], modelWidth) + "  " + initPad(style.Dim(familyNames[i]), familyWidth) + "  " + initPad(tiers[i], tierWidth) + "  "
		printInitWrapped(w, prefix, strings.Repeat(" ", term.VisibleWidth(prefix)), roles[i])
	}
	printInitWrapped(w, "  "+style.Bold("Reviews:")+" ", "    ", initReviewsLine(families, requireFamily))
	if slices.ContainsFunc(agents, func(s agentSpec) bool { return s.harness == "dsh" }) {
		printInitWrapped(w, "  ", "  ", style.Dim("dsh is experimental and may change in any release; brigada refuses every dsh job until a verified isolation mechanism exists."))
	}
}

// initRoleWidth is the narrowest column in which text wraps to at most lines
// lines.
func initRoleWidth(text string, lines int) int {
	words := strings.Fields(text)
	width := 0
	for _, word := range words {
		width = max(width, term.VisibleWidth(word))
	}
	for ; ; width++ {
		used, line := 1, 0
		for _, word := range words {
			switch {
			case line == 0:
				line = term.VisibleWidth(word)
			case line+1+term.VisibleWidth(word) <= width:
				line += 1 + term.VisibleWidth(word)
			default:
				used++
				line = term.VisibleWidth(word)
			}
		}
		if used <= lines {
			return width
		}
	}
}

// initPad right-pads text, which may carry escapes, to a visible width.
func initPad(text string, width int) string {
	return text + strings.Repeat(" ", max(0, width-term.VisibleWidth(text)))
}

// initApplyPrompt builds the final confirmation prompt. probe is true when
// applying also runs the push probe, so the prompt names it: a user answering
// yes is told a scratch commit is pushed to and deleted from their remote.
func initApplyPrompt(files int, running, probe bool) string {
	noun := "files"
	if files == 1 {
		noun = "file"
	}
	probeText := ""
	if probe {
		probeText = ", push and delete a scratch commit"
	}
	switch {
	case files > 0 && !running:
		return fmt.Sprintf("Write %d %s%s and start the runner?", files, noun, probeText)
	case files > 0:
		return fmt.Sprintf("Write %d %s%s?", files, noun, probeText)
	case !running:
		return fmt.Sprintf("Start the runner%s?", probeText)
	default:
		return fmt.Sprintf("Register the project%s?", probeText)
	}
}

type initRepoSelection struct {
	transport string
	canon     string
	alias     string
	override  bool
}

func confirmInitSelection(s initRepoSelection, yes, probe bool, reader *bufio.Reader, out io.Writer) (bool, error) {
	if s.alias == "" && !s.override {
		return true, nil
	}
	if s.alias != "" {
		fmt.Fprintf(out, "SSH alias %s resolves to %s; registration transport: %s\n", s.alias, s.canon, engine.RedactRepoURL(s.transport))
	} else {
		fmt.Fprintf(out, "--repo selects %s; registration transport: %s\n", s.canon, engine.RedactRepoURL(s.transport))
	}
	if yes || probe {
		return true, nil
	}
	fmt.Fprint(out, "Use this repository? [y/N]: ")
	answer, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return false, err
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
		fmt.Fprintln(out, "Declined; nothing written or started.")
		return false, nil
	}
	return true, nil
}

// initSSHConfig is replaced in tests; only hostname and port are read.
var initSSHConfig = func(ctx context.Context, alias string) ([]byte, error) {
	return exec.CommandContext(ctx, "ssh", "-G", alias).Output()
}

type gitRemote struct {
	name string
	urls []string
}

var (
	errNoGitRemote     = errors.New("no git remote")
	errChooseGitRemote = errors.New("several git remotes without origin")
)

func listGitRemotes(ctx context.Context, root string) ([]gitRemote, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", root, "remote").Output()
	if err != nil {
		return nil, fmt.Errorf("list git remotes: %w", err)
	}
	var remotes []gitRemote
	for _, name := range strings.Fields(string(out)) {
		r := gitRemote{name: name}
		urls, err := exec.CommandContext(ctx, "git", "-C", root, "remote", "get-url", "--all", name).Output()
		if err == nil {
			for _, raw := range strings.Split(strings.TrimSpace(string(urls)), "\n") {
				if raw != "" {
					r.urls = append(r.urls, raw)
				}
			}
		}
		remotes = append(remotes, r)
	}
	return remotes, nil
}

func chooseGitRemote(remotes []gitRemote, requested string) (gitRemote, error) {
	if requested != "" {
		for _, r := range remotes {
			if r.name == requested {
				return r, nil
			}
		}
		return gitRemote{}, fmt.Errorf("--remote %q does not name a git remote", requested)
	}
	for _, r := range remotes {
		if r.name == "origin" {
			return r, nil
		}
	}
	switch len(remotes) {
	case 0:
		return gitRemote{}, errNoGitRemote
	case 1:
		return remotes[0], nil
	default:
		return gitRemote{}, errChooseGitRemote
	}
}

func initOrigin(ctx context.Context, root string) (string, string, error) {
	s, err := selectInitOrigin(ctx, root, "")
	return s.transport, s.canon, err
}

func selectInitOrigin(ctx context.Context, root, override string) (initRepoSelection, error) {
	s, _, err := selectInitOriginWithRemote(ctx, root, override, "", nil)
	return s, err
}

func selectInitOriginWithRemote(ctx context.Context, root, override, requested string, ask func([]gitRemote) (string, error)) (initRepoSelection, string, error) {
	remotes, err := listGitRemotes(ctx, root)
	if err != nil {
		return initRepoSelection{}, "", err
	}
	chosenRemote, err := chooseGitRemote(remotes, requested)
	if errors.Is(err, errChooseGitRemote) && ask != nil {
		answer, askErr := ask(remotes)
		if askErr != nil {
			return initRepoSelection{}, "", askErr
		}
		chosenRemote, err = chooseGitRemote(remotes, answer)
	}
	if err != nil {
		if errors.Is(err, errNoGitRemote) {
			return initRepoSelection{}, "", fmt.Errorf("no remote: configure a git remote before init; a repository without a remote is unsupported")
		}
		if errors.Is(err, errChooseGitRemote) {
			return initRepoSelection{}, "", fmt.Errorf("several git remotes and none named origin; choose one with --remote NAME")
		}
		return initRepoSelection{}, "", err
	}
	if len(chosenRemote.urls) == 0 {
		return initRepoSelection{}, "", fmt.Errorf("git remote %q has no URL; configure it before init", chosenRemote.name)
	}
	raws := chosenRemote.urls
	if override != "" {
		id, err := engine.Canonicalize(override)
		if err != nil {
			return initRepoSelection{}, "", fmt.Errorf("--repo: %w", err)
		}
		transport := override
		if initBareIdentity(override) {
			user, _, _, ok := initSSHOrigin(raws[0])
			if !ok {
				return initRepoSelection{}, "", fmt.Errorf("--repo: a bare identity needs an ssh-like remote; give a full URL")
			}
			if strings.HasSuffix(id, ".git") {
				return initRepoSelection{}, "", fmt.Errorf("--repo: a bare identity ending in .git cannot keep its path in an SSH transport; give a full URL")
			}
			transport = initSSHTransport(user, id)
		}
		if err := checkInitTransport(transport, id); err != nil {
			return initRepoSelection{}, "", fmt.Errorf("--repo: %w", err)
		}
		return initRepoSelection{transport: transport, canon: id, override: true}, chosenRemote.name, nil
	}
	var selected initRepoSelection
	for _, raw := range raws {
		s, err := initOriginURL(ctx, raw)
		if err != nil {
			return initRepoSelection{}, "", fmt.Errorf("remote %q is ambiguous or invalid: %w; use --repo with a full URL or canonical identity", chosenRemote.name, err)
		}
		if selected.canon != "" && selected.canon != s.canon {
			return initRepoSelection{}, "", fmt.Errorf("remote %q has multiple canonical identities; use --repo to select one", chosenRemote.name)
		}
		if selected.canon == "" {
			selected = s
		}
	}
	return selected, chosenRemote.name, nil
}

func initOriginURL(ctx context.Context, raw string) (initRepoSelection, error) {
	user, host, path, sshLike := initSSHOrigin(raw)
	if sshLike && !strings.Contains(host, ".") && host != "localhost" {
		out, err := initSSHConfig(ctx, host)
		if err != nil {
			return initRepoSelection{}, fmt.Errorf("SSH alias %s could not be resolved; give --repo", host)
		}
		hostname, port := "", "22"
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			switch strings.ToLower(fields[0]) {
			case "hostname":
				hostname = fields[1]
			case "port":
				port = fields[1]
			}
		}
		if hostname == "" || !strings.Contains(hostname, ".") {
			return initRepoSelection{}, fmt.Errorf("SSH alias %s did not resolve to a full hostname; give --repo", host)
		}
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return initRepoSelection{}, fmt.Errorf("SSH alias %s has an invalid port; give --repo", host)
		}
		hp := hostname
		if portNumber != 22 {
			hp += ":" + strconv.Itoa(portNumber)
		}
		transport := initSSHTransport(user, hp+"/"+strings.TrimLeft(path, "/"))
		id, err := engine.Canonicalize(transport)
		if err != nil {
			return initRepoSelection{}, fmt.Errorf("SSH alias %s: %w; give --repo", host, err)
		}
		if err := checkInitTransport(transport, id); err != nil {
			return initRepoSelection{}, err
		}
		return initRepoSelection{transport: transport, canon: id, alias: host}, nil
	}
	id, err := engine.Canonicalize(raw)
	if err != nil {
		return initRepoSelection{}, err
	}
	if initBareIdentity(raw) {
		return initRepoSelection{}, fmt.Errorf("origin names an identity without a transport; give --repo with a full URL")
	}
	return initRepoSelection{transport: raw, canon: id}, nil
}

// initBareIdentity recognizes the host/path and host:port/path forms,
// including spellings that Canonicalize normalizes.
func initBareIdentity(raw string) bool {
	if strings.Contains(raw, "://") || strings.HasPrefix(raw, "/") || strings.HasPrefix(strings.ToLower(raw), "file:") || strings.Contains(raw, "@") {
		return false
	}
	before, _, slash := strings.Cut(raw, "/")
	if !slash {
		return false
	}
	_, port, colon := strings.Cut(before, ":")
	if !colon {
		return true
	}
	if port == "" {
		return false
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

var initSSHUserRe = regexp.MustCompile(`^[A-Za-z0-9._~%+-]+$`)

func initSSHOrigin(raw string) (user, host, path string, ok bool) {
	if strings.HasPrefix(strings.ToLower(raw), "file:") {
		return "", "", "", false
	}
	if strings.HasPrefix(strings.ToLower(raw), "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
			return "", "", "", false
		}
		if u.User != nil {
			if _, password := u.User.Password(); password {
				return "", "", "", false
			}
			user = u.User.Username()
			if !initSSHUserRe.MatchString(user) {
				return "", "", "", false
			}
		}
		return user, u.Hostname(), u.Path, true
	}
	if strings.Contains(raw, "://") {
		return "", "", "", false
	}
	rest := raw
	if before, after, found := strings.Cut(raw, "@"); found {
		user, rest = before, after
		if !initSSHUserRe.MatchString(user) || strings.Contains(rest, "@") {
			return "", "", "", false
		}
	}
	host, path, ok = strings.Cut(rest, ":")
	return user, host, path, ok && host != "" && !strings.ContainsAny(host, "/[]") && !strings.HasPrefix(path, "/")
}

func initSSHTransport(user, identity string) string {
	if user != "" {
		return "ssh://" + user + "@" + identity
	}
	return "ssh://" + identity
}

func checkInitTransport(transport, identity string) error {
	id, err := engine.Canonicalize(transport)
	if err != nil {
		return err
	}
	if id != identity {
		return fmt.Errorf("transport resolves to %s instead of %s", id, identity)
	}
	return nil
}

// printInitFileLine wraps displayed file contents without normalizing whitespace.
func printInitFileLine(w io.Writer, prefix, line string) {
	printInitWords(w, prefix, strings.Repeat(" ", term.VisibleWidth(prefix)), []initWord{{text: line}})
}

func printInitDiff(w io.Writer, old, next []byte) {
	fmt.Fprintf(w, "      Diff for %s:\n      --- existing\n      +++ proposed\n", engine.ProjectConfigPath)
	if bytes.Equal(old, next) {
		fmt.Fprintln(w, "      (unchanged)")
		return
	}
	// A complete replacement hunk makes every retained comment/setting visible.
	a, b := strings.Split(strings.TrimSuffix(string(old), "\n"), "\n"), strings.Split(strings.TrimSuffix(string(next), "\n"), "\n")
	fmt.Fprintf(w, "      @@ -1,%d +1,%d @@\n", len(a), len(b))
	for _, line := range a {
		printInitFileLine(w, "      -", line)
	}
	for _, line := range b {
		printInitFileLine(w, "      +", line)
	}
}

func initSafeFile(file string) error {
	for _, path := range []string{filepath.Dir(file), file} {
		s, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if s.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink at %s; keep project configuration inside the repository", path)
		}
	}
	return nil
}
func writeInitFile(file string, old, next []byte, existed bool) error {
	if err := initSafeFile(file); err != nil {
		return err
	}
	current, err := os.ReadFile(file)
	if (existed && (err != nil || !bytes.Equal(current, old))) || (!existed && !os.IsNotExist(err)) {
		return fmt.Errorf("%s changed after the plan was printed; rerun init to review it", filepath.Base(file))
	}
	if existed && bytes.Equal(old, next) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		return err
	}
	mode := os.FileMode(0644)
	if existed {
		s, err := os.Stat(file)
		if err != nil {
			return err
		}
		mode = s.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".brigada-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(next); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}
func sameInitAgents(a, b []api.Agent) bool {
	a = slices.Clone(a)
	b = slices.Clone(b)
	sort := func(items []api.Agent) {
		slices.SortFunc(items, func(a, b api.Agent) int { return strings.Compare(a.Harness+"/"+a.Model, b.Harness+"/"+b.Model) })
	}
	sort(a)
	sort(b)
	return reflect.DeepEqual(a, b)
}

func sameInitSpecs(a, b []string) bool {
	a = slices.Clone(a)
	b = slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func initAgentsDiffer(rec runnerstate.Record, agents []api.Agent,
	specs []agentSpec, parallel int) bool {
	if rec.MaxParallel != parallel {
		return true
	}
	if rec.Specs != nil && !sameInitSpecs(rec.Specs, runnerSpecStrings(specs)) {
		return true
	}
	return rec.Agents != nil && !sameInitAgents(rec.Agents, agents)
}

// initExistingCap reads one caps key from the loaded config file; false
// when the file does not name the layer.
func initExistingCap(l caps.Limits, key string) (int, bool) {
	rest, _ := strings.CutPrefix(key, "caps.")
	switch rest {
	case "global":
		if l.Global != nil {
			return *l.Global, true
		}
	case "plan":
		if l.Plan != nil {
			return *l.Plan, true
		}
	}
	if label, ok := strings.CutPrefix(rest, "account."); ok {
		if n, ok := l.Account[label]; ok {
			return n, true
		}
	}
	return 0, false
}
