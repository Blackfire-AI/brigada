package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// pickForeman is step 1: the foreman's model among those of the signed-in
// claude, codex, opencode and qwen-code CLIs, then its effort. The foreman is a model, so it is
// chosen before the workers.
func (f *initFlow) pickForeman() int {
	initStep(f.stdout, 1, "the foreman", "  The foreman plans the work and decides what happens when a task needs\n  judgment. It runs whenever work finishes, so it uses that agent's quota.\n  Only claude, codex, opencode and qwen-code can be the foreman.\n")
	candidates := initForemanCandidates(f.sources, f.confirmedCLI)
	if len(candidates) == 0 {
		return fail(f.stderr, fmt.Errorf("no foreman: only a signed-in claude, codex, opencode or qwen-code can plan; sign in to one and confirm it with --signed-in; nothing written or started"))
	}
	foremanMissing := f.projectHasForeman && !slices.ContainsFunc(candidates, func(c initForemanChoice) bool {
		return c.matches(f.projectForeman.harness, f.projectForeman.model)
	})
	if foremanMissing {
		printInitWrapped(f.stdout, "", "  ", initDim(f.stdout, fmt.Sprintf(
			"The project's foreman (%s) is not among the candidates; the choice below replaces it.",
			agentName(f.projectForeman.harness, f.projectForeman.model, f.projectForeman.effort))))
	}
	defaultChoice := 1
	for i, c := range candidates {
		if f.defaultForeman.harness != "" && c.matches(f.defaultForeman.harness, f.defaultForeman.model) {
			defaultChoice = i + 1
		}
	}
	resolve := func(answer string) (initForemanChoice, error) {
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(candidates) {
			return candidates[n-1], nil
		}
		harness, model, ok := strings.Cut(answer, "/")
		if !ok {
			return initForemanChoice{}, fmt.Errorf("%q is neither a number from the menu nor harness/model", answer)
		}
		return initResolveForeman(candidates, f.sources, harness, model)
	}
	var choice initForemanChoice
	switch {
	case *f.flags.foreman != "":
		c, err := initResolveForeman(candidates, f.sources, f.foremanWant.harness, f.foremanWant.model)
		if err != nil {
			return usagef(f.stderr, "--foreman must name a usable agent that resumes headless (claude/model, codex/model, opencode/model or qwen-code/model); none matched")
		}
		choice = c
	case len(candidates) == 1:
		choice = candidates[0]
		if foremanMissing {
			ok, err := f.confirm("    Use "+choice.name()+" as the foreman instead?", "--foreman HARNESS/MODEL")
			if err != nil {
				return fail(f.stderr, err)
			}
			if !ok {
				fmt.Fprintln(f.stdout, "Declined; nothing written or started.")
				return 1
			}
		} else {
			fmt.Fprintf(f.stdout, "  Foreman: %s (the only model that can plan)\n", choice.name())
		}
	default:
		fmt.Fprintln(f.stdout, initDim(f.stdout, "    Which model should the foreman run?"))
		currentForeman := agentSpec{}
		if f.projectHasForeman {
			currentForeman = f.projectForeman
		}
		printInitForemanMenu(f.stdout, candidates, defaultChoice, currentForeman)
		for attempt := 0; ; attempt++ {
			answer, err := f.ask(fmt.Sprintf("    Pick %s, or type harness/model [%d]: ", initPickRange(len(candidates)), defaultChoice), "--foreman HARNESS/MODEL")
			if err != nil {
				return fail(f.stderr, err)
			}
			if answer == "" {
				answer = strconv.Itoa(defaultChoice)
			}
			c, err := resolve(answer)
			if err == nil {
				choice = c
				break
			}
			if attempt == 2 {
				return usagef(f.stderr, "--foreman HARNESS/MODEL: %v; pick %s, or type harness/model", err, initPickRange(len(candidates)))
			}
			fmt.Fprintf(f.stdout, "  %v; try again.\n", err)
			fmt.Fprintln(f.stdout, "  pick a numbered entry, or type harness/model")
		}
	}
	effort := f.foremanWant.effort
	if !f.foremanHasEffort {
		var savedEffort []string
		if f.defaultForeman.harness != "" && choice.matches(f.defaultForeman.harness, f.defaultForeman.model) {
			savedEffort = []string{f.defaultForeman.effort}
		}
		var err error
		effort, err = initPickEffortWithCurrent(f.stdout, choice.harness, choice.entry, f.ask, f.projectHasForeman, savedEffort...)
		if err != nil {
			return fail(f.stderr, err)
		}
	}
	initChangeLater(f.stdout, "brigada project foreman --harness H --model M --effort E, or run brigada init again")
	f.foremanSpec = agentSpec{harness: choice.harness, model: choice.entry.value}
	f.foremanEffort = effort
	f.foremanPicked = true
	return 0
}

func (f *initFlow) selectWorkers(rt *runtime) int {
	if len(f.flags.agents.specs) != 0 || !f.canAsk {
		return 0
	}
	agents := f.flags.agents
	signedIn := f.flags.signedIn
	style := initPresentation(f.stdout).style
	asked := false
	for _, h := range []string{"claude", "codex"} {
		if !f.probes[h].installed || f.confirmedCLI(h) {
			continue
		}
		asked = true
		f.askedHarness[h] = true
		if f.probes[h].checked {
			printInitWrapped(f.stdout, "", "  ", h+": "+f.probes[h].status+".")
		}
		ok, err := f.confirm("    Are you signed in to "+h+"?", "--signed-in "+h)
		if err != nil {
			return fail(f.stderr, err)
		}
		signedIn[h] = ok
	}
	if asked {
		fmt.Fprintln(f.stdout)
	}
	if exit := f.pickForeman(); exit != 0 {
		return exit
	}
	fmt.Fprintln(f.stdout)
	initStep(f.stdout, 2, "workers", "  Each agent CLI below can run tasks. brigada offers every model the CLI\n  knows: for each task the foreman says how heavy a model it needs (light,\n  standard, heavy) and how hard it should think, and brigada picks the\n  model of that tier with the best record on this repo."+initReviewWorkers(f.requireFamily))
	for _, h := range initHarnesses {
		if !f.probes[h].installed || ((h == "claude" || h == "codex") && !f.confirmedCLI(h)) {
			continue
		}
		authenticated, err := f.authenticate(agentSpec{harness: h}, len(f.saved[h]) > 0)
		if err != nil {
			return fail(f.stderr, err)
		}
		f.askedHarness[h] = true
		if !authenticated {
			continue
		}
		signedIn[h] = true
		entries := initEligibleEntries(h, f.sources[h])
		if len(entries) == 0 && h != "opencode" {
			continue
		}
		var models []string
		var classes []string
		if h == "qwen-code" {
			// qwen-code runs with auto-approve, so it gets the warning and no
			// question about writing; its classes are the default ones.
			warning := "qwen-code runs with auto-approve: when it writes code it can run any command on this machine without asking."
			if f.styled {
				printInitWrapped(f.stdout, "    ", "    ", style.Warn(style.Warning()+" "+warning))
			} else {
				printInitWrapped(f.stdout, "    ", "    ", warning)
			}
			for _, entry := range entries {
				models = append(models, entry.value)
			}
		}
		switch h {
		case "claude", "codex":
			names := initUseNames(h, entries, rt.file.Caps.TierOf)
			def := !f.rerun || len(f.saved[h]) > 0
			hint := "[Y/n]"
			if !def {
				hint = "[y/N]"
			}
			answer, err := f.ask(fmt.Sprintf("    Use %s's models for tasks (%s)? %s: ", h, names, hint), "--agent harness="+h+",model=MODEL")
			if err != nil {
				return fail(f.stderr, err)
			}
			use := def
			switch strings.ToLower(answer) {
			case "y", "yes":
				use = true
			case "n", "no":
				use = false
			}
			if !use {
				continue
			}
			for _, entry := range entries {
				models = append(models, entry.value)
			}
		case "kimi":
			if f.styled {
				printInitWrapped(f.stdout, "    ", "    ", style.Warn(style.Warning()+" kimi has no sandbox: when it writes code it can run any command on this machine without asking. Its reviews are not read-only either."))
			} else {
				fmt.Fprint(f.stdout, "    kimi has no sandbox: when it writes code it can run any command on this\n    machine without asking. Its reviews are not read-only either.\n")
			}
			writes := len(f.saved[h]) > 0 && slices.Contains(f.saved[h][0].classes, "implement")
			hint := "y/N"
			if writes {
				hint = "Y/n"
			}
			answer, err := f.ask("    Let kimi write code too, not only review? ["+hint+"]: ", "--agent harness=kimi,classes=review (or implement+review+answer to allow writing)")
			if err != nil {
				return fail(f.stderr, err)
			}
			classes = []string{"review"}
			if answer == "" && len(f.saved[h]) > 0 {
				classes = slices.Clone(f.saved[h][0].classes)
			} else if strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
				classes = splitList(defaultClasses)
			}
			for _, entry := range entries {
				models = append(models, entry.value)
			}
		case "dsh":
			for _, entry := range entries {
				models = append(models, entry.value)
			}
		case "opencode":
			printInitOpenCodeMenu(f.stdout, entries, f.sources[h].unknownCount, len(f.saved[h]) > 0)
			defaultAnswer := "-"
			if ids := initCurrentIDs(entries); ids != "" {
				defaultAnswer = ids
			}
			prompt := fmt.Sprintf("    Pick numbers (1,3) or -, or type provider/model [%s]: ", defaultAnswer)
			for attempt := 0; attempt < 3; attempt++ {
				answer, err := f.askLine(prompt, "--agent harness=opencode,model=PROVIDER/MODEL")
				if err != nil {
					return fail(f.stderr, err)
				}
				if strings.TrimSpace(answer) == "" {
					answer = defaultAnswer
				}
				picks, err := parseInitOpenCodePicks(entries, answer)
				if err == nil {
					models = picks
					break
				}
				if attempt == 2 {
					return usagef(f.stderr, "--agent %s: %v; pick a numbered entry, or type a model whose name says its family", h, err)
				}
				fmt.Fprintf(f.stdout, "  %v; try again.\n", err)
				fmt.Fprintln(f.stdout, "  pick a numbered entry, or type a model whose name says its family")
			}
		}
		for _, model := range models {
			spec := agentSpec{harness: h, model: model, classes: splitList(defaultClasses)}
			if i := slices.IndexFunc(f.saved[h], func(s agentSpec) bool { return s.model == model }); i >= 0 {
				spec = f.saved[h][i]
			}
			if classes != nil {
				spec.classes = slices.Clone(classes)
			}
			agents.specs = append(agents.specs, spec)
		}
	}
	initChangeLater(f.stdout, initAgentChangeLater(f.sources))
	return 0
}

func (f *initFlow) selectAgents(rt *runtime) int {
	var usable []agentSpec
	var available []agentSpec
	seen := map[string]bool{}
	families := map[string]bool{}
	for _, spec := range f.flags.agents.specs {
		if !slices.Contains(initHarnesses, spec.harness) {
			return usagef(f.stderr, "unsupported init harness %q", spec.harness)
		}
		if spec.model == "" {
			spec.model = runnerDefaultModel(spec.harness)
		}
		pair := spec.harness + "/" + spec.model
		if seen[pair] {
			return usagef(f.stderr, "agent %s is offered twice: one agent per harness and model per runner", pair)
		}
		seen[pair] = true
		_, err := initModelFamily(spec.harness, spec.model)
		if err != nil {
			return usagef(f.stderr, "--agent %s: %v", spec.harness, err)
		}
		for _, class := range spec.classes {
			if err := engine.ValidateClass(class); err != nil {
				return usagef(f.stderr, "agent classes: %v", err)
			}
		}
		if spec.agentFile != "" {
			spec.agentFile, err = filepath.Abs(spec.agentFile)
			if err != nil {
				return fail(f.stderr, err)
			}
		}
		// Validate even agents that turn out to be unavailable, before any writes.
		if _, _, err := resolveRunnerAgents(rt, []agentSpec{spec}, ""); err != nil {
			return usagef(f.stderr, "%v", err)
		}
		p := f.probes[spec.harness]
		if !p.installed {
			fmt.Fprintf(f.stdout, "  skipping %s: not on PATH\n", spec.harness)
			continue
		}
		available = append(available, spec)
	}
	// Keep all questions in CLI order, even when --agent flags use another order.
	for _, h := range initHarnesses {
		for _, spec := range available {
			if spec.harness != h {
				continue
			}
			authenticated, err := f.authenticate(spec)
			if err != nil {
				return fail(f.stderr, err)
			}
			f.flags.signedIn[h] = authenticated
		}
	}
	for _, spec := range available {
		if !f.flags.signedIn[spec.harness] {
			fmt.Fprintf(f.stdout, "  skipping %s: authentication unconfirmed; sign in and pass --signed-in %s or confirm interactively\n", spec.harness, spec.harness)
			continue
		}
		usable = append(usable, spec)
		if slices.Contains(spec.classes, "review") {
			family, _ := adapter.AgentFamily(spec.harness, spec.model)
			if family != "" {
				families[family] = true
			}
		}
	}
	if len(usable) == 0 {
		return fail(f.stderr, fmt.Errorf("zero usable agents; install and sign in to a supported harness, then name it with --agent and confirm authentication with --signed-in; nothing written or started"))
	}
	// Fewer than two review families stops setup only under review.family=require;
	// under prefer reviews fall back to the same family or the author's agent.
	f.isLimited = len(families) < 2 && f.requireFamily
	if len(families) < 2 {
		if f.requireFamily {
			printInitWrapped(f.stdout, "LIMITED SETUP: ", "  ", "fewer than two distinct review-capable model families, and review.family=require. Sign in to a harness of another family, or add a model of another family with classes=review. Reviews that cannot be served by another family will wait; inspect brigada status.")
			if !*f.flags.limited {
				return fail(f.stderr, fmt.Errorf("setup stopped; add a second review family or explicitly acknowledge with --accept-limited (review.family=require); nothing written or started"))
			}
		} else {
			printInitWrapped(f.stdout, "WARNING: ", "  ", "fewer than two distinct review-capable model families. review.family=prefer (the default): reviews prefer another family and fall back to the same family or the author's own agent, labelled in history. Add a model of another family with classes=review for cross-family reviews, or set review.family=require in the engine config to insist on them.")
		}
	}
	// The foreman is the model picked above, picked now when --agent skipped
	// the worker questions, or the first agent that resumes when nothing is asked.
	foremanIndex := -1
	if !f.canAsk {
		for i := range usable {
			s := &usable[i]
			if adapter.ResumeCapable(s.harness) && (*f.flags.foreman == "" || f.foremanWant.harness+"/"+f.foremanWant.model == s.harness+"/"+s.model) {
				foremanIndex = i
				break
			}
		}
		if foremanIndex < 0 {
			return usagef(f.stderr, "--foreman must name a usable agent that resumes headless (claude/model, codex/model, opencode/model or qwen-code/model); none matched")
		}
		f.foremanEffort = usable[foremanIndex].effort
		if f.foremanHasEffort {
			f.foremanEffort = f.foremanWant.effort
		}
	} else {
		if !f.foremanPicked {
			fmt.Fprintln(f.stdout)
			if exit := f.pickForeman(); exit != 0 {
				return exit
			}
			fmt.Fprintln(f.stdout)
			initStep(f.stdout, 2, "workers", "  Set by your --agent flags.\n")
		}
		foremanIndex = slices.IndexFunc(usable, func(s agentSpec) bool {
			return s.harness == f.foremanSpec.harness && s.model == f.foremanSpec.model
		})
		if foremanIndex < 0 {
			// The foreman's CLI is not used for tasks: it plans and nothing else.
			usable = append(usable, agentSpec{harness: f.foremanSpec.harness, model: f.foremanSpec.model, classes: []string{}})
			foremanIndex = len(usable) - 1
		}
	}
	f.usable = usable
	f.families = families
	f.chosen = &f.usable[foremanIndex]
	if *f.flags.yes && *f.flags.foreman == "" && f.projectHasForeman &&
		(f.chosen.harness != f.projectForeman.harness || f.chosen.model != f.projectForeman.model) {
		return fail(f.stderr, fmt.Errorf(
			"the project's foreman is %s, but --yes would set %s without asking; pass --foreman %s to change it",
			agentName(f.projectForeman.harness, f.projectForeman.model, f.projectForeman.effort),
			agentName(f.chosen.harness, f.chosen.model, f.foremanEffort),
			agentName(f.chosen.harness, f.chosen.model, "")))
	}
	return 0
}

// A saved agent line stays unless this run's answers replace it: an
// interactive answer about a CLI replaces every saved line of that
// harness (declining drops it), and anywhere a chosen harness and
// model pair replaces its line. Kept lines stay in the runner's
// agents file and the runner serves them; --overwrite-config replaces
// the whole file with this run's choices.
func (f *initFlow) keepSavedAgents(rt *runtime) int {
	if *f.flags.overwrite {
		return 0
	}
	lines, err := runnerstate.LoadAgents(runnerStateDir(rt))
	if err != nil {
		return fail(f.stderr, err)
	}
	chosenPairs := map[string]bool{}
	for _, spec := range f.usable {
		chosenPairs[spec.harness+"/"+spec.model] = true
	}
	for _, line := range lines {
		var one agentSpecs
		err := one.Set(line)
		var unknown *unknownClassError
		switch {
		case errors.As(err, &unknown):
			// A line this run replaces goes; one it would keep stops
			// init before anything is written.
			if f.askedHarness[unknown.spec.harness] || chosenPairs[unknown.pair()] {
				continue
			}
			return fail(f.stderr, checkBadClassLines(lines))
		case err == nil:
			spec := one.specs[0]
			if f.askedHarness[spec.harness] || chosenPairs[spec.harness+"/"+spec.model] {
				continue
			}
			f.keptSpecs = append(f.keptSpecs, spec)
		}
		f.keptAgents = append(f.keptAgents, line)
	}
	return 0
}
