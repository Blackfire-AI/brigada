package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/term"
)

func (f *initFlow) printSelection(ctx context.Context, rt *runtime, origin, root string) {
	style := initPresentation(f.stdout).style
	if f.canAsk {
		fmt.Fprintln(f.stdout)
	}
	planForeman := *f.chosen
	planForeman.effort = f.foremanEffort
	printInitAgents(f.stdout, f.usable, len(f.families), f.requireFamily, planForeman, f.sources, rt.file.Caps.TierOf)
	var accounts []string
	seenAccounts := map[string]bool{}
	for _, h := range initHarnesses {
		for _, spec := range f.usable {
			label := spec.accountLabel()
			if spec.harness == h && !seenAccounts[label] {
				seenAccounts[label] = true
				accounts = append(accounts, label+" "+f.capValues["caps.account."+label])
			}
		}
	}
	printInitWrapped(f.stdout, "  "+style.Bold("At once:")+" ", "    ", fmt.Sprintf("%d tasks on this machine; per account: %s (change: brigada config)", *f.flags.parallel, strings.Join(accounts, ", ")), 80)
	for _, note := range f.capNotes {
		printInitWrapped(f.stdout, "  ", "    ", note)
	}
	if len(f.keptAgents) > 0 {
		names := make([]string, len(f.keptAgents))
		for i, line := range f.keptAgents {
			names[i] = line
			var one agentSpecs
			if one.Set(line) == nil && one.specs[0].model != "" {
				names[i] = one.specs[0].harness + "/" + one.specs[0].model
			}
		}
		printInitWrapped(f.stdout, "  ", "    ", fmt.Sprintf("kept saved agents this run does not offer: %s (--overwrite-config replaces them)", strings.Join(names, ", ")))
	}
	checkSummary := "none (work goes straight to review)"
	if *f.flags.check != "" {
		checkSummary = *f.flags.check + " (init doesn't run it; change it later in .brigada/project.yaml)"
	}
	printInitWrapped(f.stdout, "  "+style.Bold("Check:")+" ", "    ", checkSummary)
	// Known or new is read from a running engine; init starts none to look.
	var running *api.Client
	if lifecycle.EngineRunning(ctx, rt.paths.Socket) {
		if _, secret, err := lifecycle.TokenForRole(rt.paths.Tokens, "client"); err == nil {
			running = api.NewClient(rt.paths.Socket, secret)
		}
	}
	f.branch = plannedBranch(ctx, running, origin, root)
	f.branch.planCorrection(ctx, origin, root)
	printInitWrapped(f.stdout, "  "+style.Bold("Default branch:")+" ", "    ", f.branch.line)
	fmt.Fprintln(f.stdout, "  "+style.Bold("What workers may do:"))
	listed := map[string]bool{}
	for _, a := range f.adverts {
		if !slices.Contains(a.Classes, "implement") || listed[a.Harness] {
			continue
		}
		listed[a.Harness] = true
		var permissions string
		switch a.Harness {
		case "claude":
			permissions = "edit files; no commands"
			carriesTools := slices.ContainsFunc(f.usable, func(s agentSpec) bool {
				return s.harness == "claude" && s.model == a.Model && (s.tools != nil || rt.file.Tools["claude/"+s.model] != nil)
			})
			switch {
			case carriesTools && a.Tools != "none":
				permissions = "edit files; run only: " + initToolCommands(a.Tools)
			case !carriesTools && a.Permission != "none" && a.Permission != "":
				permissions = "edit files and run commands under permission " + a.Permission
			}
		case "codex":
			permissions = "edit files and run commands inside codex's sandbox"
		case "kimi":
			permissions = "edit files and run any command without asking"
		case "qwen-code":
			permissions = "edit files and run any command without asking"
		case "opencode":
			permissions = "edit files and run commands under OpenCode's rules for the agent's permission="
		case "dsh":
			permissions = "runs no job: brigada refuses every dsh job until a verified isolation of the CLI exists"
		}
		prefix := fmt.Sprintf("    %-9s ", a.Harness)
		printInitWrapped(f.stdout, prefix, strings.Repeat(" ", term.VisibleWidth(prefix)), permissions)
	}
}
