package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/logo"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/term"
	"github.com/mattn/go-isatty"
)

// printHeader dresses the flow's stdout in init's presentation, detected on
// the original stream, and prints the header naming the repository.
func (f *initFlow) printHeader() {
	caps := initDetectCaps(f.stdout)
	styled := caps.TTY && caps.Color != logo.NoColor
	f.styled = styled
	if !styled {
		// Plain text keeps its existing symbols, but terminal width still
		// controls layout independently of color support.
		caps.Color = logo.NoColor
		caps.UTF8 = false
	}
	f.stdout = initOutput{Writer: f.stdout, style: term.New(caps), styled: styled, utf8: caps.UTF8}
	style := initPresentation(f.stdout).style
	if styled {
		printInitWrapped(f.stdout, "", "  ", style.Bold("brigada init")+initSeparator(f.stdout)+f.canon)
		fmt.Fprintln(f.stdout)
	} else {
		fmt.Fprintf(f.stdout, "brigada init: set up %s\n\n", f.canon)
	}
}

// loadRuntime resolves the state directory and the config file, refuses
// the ones a job must not write, and defaults tasks at once to the saved
// choice, else half the machine's cores.
func (f *initFlow) loadRuntime() (*runtime, int) {
	rt, code := resolveRuntime(f.flags.common, f.stderr)
	if code != 0 {
		return nil, code
	}
	f.requireFamily = rt.file.Review.Family == engine.ReviewFamilyRequire
	var err error
	rt.stateDir, err = filepath.Abs(rt.stateDir)
	if err != nil {
		return nil, fail(f.stderr, err)
	}
	rt.paths = lifecycle.PathsOf(rt.stateDir)
	if rt.configPath != "" {
		rt.configPath, err = filepath.Abs(rt.configPath)
		if err != nil {
			return nil, fail(f.stderr, err)
		}
	}
	configPath := rt.configPath
	if configPath == "" {
		configPath = lifecycle.DefaultConfigPath()
	}
	if err := guardConfigWrite(configPath); err != nil {
		return nil, fail(f.stderr, err)
	}
	if err := lifecycle.CheckConfigWritePath(configPath); err != nil {
		return nil, fail(f.stderr, err)
	}
	f.configPath = configPath
	f.cores = initCPUCount()
	if !f.parallelProvided {
		savedParallel, err := runnerstate.LoadParallel(runnerStateDir(rt))
		if err != nil {
			return nil, fail(f.stderr, err)
		}
		*f.flags.parallel = savedParallel
		if *f.flags.parallel == 0 {
			*f.flags.parallel = min(4, max(1, f.cores/2))
		}
	}
	return rt, 0
}

// loadForemanDefaults reads what a rerun defaults to for the foreman: the
// project's stored foreman or, for a new project, the saved one. The
// engine is started on demand to read the project's; repeatedSetup says
// it was running, or was started, to read the project's settings.
func (f *initFlow) loadForemanDefaults(ctx context.Context, rt *runtime) (repeatedSetup bool, exit int) {
	f.canAsk = !*f.flags.yes && !*f.flags.probe
	canAsk := f.canAsk
	var savedForeman agentSpec
	if canAsk {
		value, err := runnerstate.LoadForeman(runnerStateDir(rt))
		if err != nil {
			return false, fail(f.stderr, err)
		}
		if spec, _, ok := parseInitForeman(value); ok {
			savedForeman = spec
		}
	}
	var projectForeman agentSpec
	projectHasForeman := false
	engineUpBefore := lifecycle.EngineRunning(ctx, rt.paths.Socket)
	repeatedSetup = engineUpBefore
	if canAsk || (*f.flags.yes && *f.flags.foreman == "") {
		spec, known, err := readInitProjectForeman(ctx, rt, f.origin)
		if err != nil {
			printInitWrapped(f.stdout, "", "  ", initDim(f.stdout,
				"Could not read the project's foreman from the engine; no model is marked current."))
		} else if known {
			projectForeman, projectHasForeman = spec, true
		}
		repeatedSetup = repeatedSetup || lifecycle.EngineRunning(ctx, rt.paths.Socket)
	}
	defaultForeman := savedForeman
	if projectHasForeman {
		defaultForeman = projectForeman
	}
	f.defaultForeman = defaultForeman
	f.projectForeman = projectForeman
	f.projectHasForeman = projectHasForeman
	return repeatedSetup, 0
}

// loadSavedAgents reads the saved agent lines an interactive run without
// --agent offers as its defaults, one spec per model; a foreman-only spec
// (no classes) is no task choice. A line naming an unknown class is
// skipped under --overwrite-config and stops init without it.
func (f *initFlow) loadSavedAgents(rt *runtime) int {
	var saved map[string][]agentSpec
	// savedAny is every saved line, a foreman-only one (no classes) included.
	var savedAny map[string][]agentSpec
	rerun := false
	if f.canAsk && len(f.flags.agents.specs) == 0 {
		lines, err := runnerstate.LoadAgents(runnerStateDir(rt))
		if err != nil {
			return fail(f.stderr, err)
		}
		if lines != nil {
			var choices agentSpecs
			skipped := false
			for _, line := range lines {
				err := choices.Set(line)
				var unknown *unknownClassError
				switch {
				case errors.As(err, &unknown):
					// --overwrite-config replaces the line, so it is
					// neither offered nor kept.
					if !*f.flags.overwrite {
						return fail(f.stderr, checkBadClassLines(lines))
					}
					skipped = true
				case err != nil:
					return fail(f.stderr, fmt.Errorf("saved agents: %w", err))
				}
			}
			// With nothing but skipped lines this is a fresh setup.
			rerun = !skipped || len(choices.specs) > 0
			saved = make(map[string][]agentSpec)
			savedAny = make(map[string][]agentSpec)
			for _, spec := range choices.specs {
				if len(spec.classes) > 0 {
					saved[spec.harness] = append(saved[spec.harness], spec)
				}
				savedAny[spec.harness] = append(savedAny[spec.harness], spec)
			}
		}
	}
	f.saved = saved
	f.savedAny = savedAny
	f.rerun = rerun
	return 0
}

// printIntro says what brigada does before its first step, in an
// interactive run: repeatedSetup is true when the engine is running from
// here on to read the project's settings.
func (f *initFlow) printIntro(repeatedSetup bool) {
	if f.canAsk {
		nothingStarted := "Nothing is written or started until you confirm at the end."
		if repeatedSetup {
			nothingStarted = "No files are written and no runner is started until you confirm at the end;\nthe engine is running from here to read the project's settings."
		}
		fmt.Fprint(f.stdout, initDim(f.stdout, "brigada runs coding tasks on the agent CLIs you are signed in to. A foreman\n(an agent) turns your request into a plan of tasks; workers (other agents)\nwrite the code in their own git worktrees; your check command tests it; and\nan agent of another model family reviews it\n"+initReviewIntro(f.requireFamily)+" Four short steps follow.\nThe engine mirrors plan files (titles, task states, dependencies,\nbranches, open questions, extra repositories) to the brigada/plans\nbranch of your remote; turn that off with\n`brigada project set plan_files=off`.\n"+nothingStarted+"\n\n"))
	}
}

// detectTerminal notes whether stdin is a terminal, which decides how the
// prompts print.
func (f *initFlow) detectTerminal() {
	if file, ok := projectStdin.(*os.File); ok {
		f.terminal = isatty.IsTerminal(file.Fd())
	}
}
