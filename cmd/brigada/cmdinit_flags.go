package main

import (
	"flag"
	"fmt"
	"slices"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// initFlags holds brigada init's registered flag values.
type initFlags struct {
	common      *commonFlags
	yes         *bool
	now         *bool
	probe       *bool
	verbose     *bool
	limited     *bool
	check       *string
	repo        *string
	remote      *string
	tools       *string
	foreman     *string
	noWiring    *bool
	parallel    *int
	all         *bool
	overwrite   *bool
	takeDefault *string
	base        *string
	agents      *agentSpecs
	signedIn    map[string]bool
}

// registerInitFlags registers init's flags on fs and stores their bindings
// in flags.
func registerInitFlags(fs *flag.FlagSet, flags *initFlags) {
	flags.common = addCommon(fs)
	flags.yes = fs.Bool("yes", false, "apply the displayed plan without prompting (does not confirm authentication)")
	flags.now = fs.Bool("now", false, "restart the runner at once when its agents change, cutting its running jobs; without it the restart waits out running jobs (not used in a parent folder)")
	flags.probe = fs.Bool("probe", false, "print the plan only; write nothing and start nothing")
	flags.verbose = fs.Bool("verbose", false, "also print the full contents of new repository setup files (not used in a parent folder)")
	flags.limited = fs.Bool("accept-limited", false, "acknowledge fewer than two review families; matters only under review.family=require, where reviews wait for another family; under the default prefer it changes nothing")
	flags.check = fs.String("check", "", "default check command, or none / - for no check (never executed by init)")
	flags.repo = fs.String("repo", "", "repository URL or canonical identity to register instead of the selected remote")
	flags.remote = fs.String("remote", "", "git remote to use as the project's repository")
	flags.tools = fs.String("tools", "", "deprecated: worker scope in runner tools= syntax; reaches claude work and fix jobs only (opencode takes the agent's permission=)")
	flags.foreman = fs.String("foreman", "", "choose the foreman, a signed-in claude, codex, opencode or qwen-code model, as harness/model[@effort]; without @effort an interactive run asks for the effort")
	flags.noWiring = fs.Bool("no-wiring", false, "in a parent folder, skip the coordinator's wiring; in a repository, leave the harness untouched: init writes no harness wiring, and an older init's stays")
	flags.parallel = fs.Int("parallel", 0, "tasks at once on this machine (1..64; default: the saved choice, else half the cores, at most 4)")
	flags.all = fs.Bool("all", false, "in a folder that is not a repository: register every new repository found, without asking")
	flags.overwrite = fs.Bool("overwrite-config", false, "replace config caps and saved agent lines that already hold another value; without it init adds only missing keys and reports each value it keeps and changes (not used in a parent folder)")
	flags.takeDefault = fs.String("take-default", "", "reset one role file or default skill (a role: foreman, plan_review, worker, reviewer; or a skill name) to the new default under a fresh header; touches that file and, when project.yaml lacks the role's key, that one map line")
	flags.base = fs.String("base", engine.InstructionsBaseDefault, "what a new project's role files hold: default writes rules-only files and sets instructions_base: default for the four roles; none writes the complete default text into each file and sets none (a project that already has role files keeps its setting)")
	flags.agents = &agentSpecs{}
	fs.Var(&initAgentFlag{flags.agents}, "agent", "--agent once per harness and model, same complete syntax and model defaults as brigada runner")
	flags.signedIn = map[string]bool{}
	fs.Func("signed-in", "confirm an installed harness is authenticated (repeatable or comma-separated); local only", func(v string) error {
		for _, h := range splitList(v) {
			if !slices.Contains(initHarnesses, h) {
				return fmt.Errorf("unknown harness %q", h)
			}
			flags.signedIn[h] = true
		}
		return nil
	})
}

// parseInitFlags parses init's arguments and checks the argument rules that
// run before runInit's exit-code defer: flag and argument errors return 2.
func parseInitFlags(flow *initFlow) (code int, stop bool) {
	flags := &flow.flags
	if code, stop := flags.common.parse(flow.stdout, flow.stderr, flow.args); stop {
		return code, true
	}
	if len(flow.fs.Args()) != 0 {
		return usagef(flow.stderr, "init takes no positional arguments; run it inside one repository"), true
	}
	if err := engine.ValidateInstructionsBase(engine.RoleWorker, *flags.base); err != nil {
		return usagef(flow.stderr, "--base: want %s or %s", engine.InstructionsBaseDefault, engine.InstructionsBaseNone), true
	}
	return 0, false
}

// validateInitFlags checks the flag combinations after runInit's exit-code
// defer is installed, where a non-zero return exits init with 1.
func validateInitFlags(flow *initFlow) (code int, stop bool) {
	flags := &flow.flags
	flow.fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "parallel":
			flow.parallelProvided = true
		case "base":
			flow.baseProvided = true
		}
	})
	if flow.parallelProvided && (*flags.parallel < 1 || *flags.parallel > 64) {
		return usagef(flow.stderr, "--parallel N: want an integer from 1 to 64"), true
	}
	flow.toolsProvided = *flags.tools != ""
	if *flags.yes && *flags.probe {
		return usagef(flow.stderr, "--yes and --probe are mutually exclusive"), true
	}
	if !*flags.yes && !*flags.probe {
		printInitBanner(flow.stdout)
	}
	return 0, false
}
