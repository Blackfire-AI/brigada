package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// startRunner starts the runner with the plan's agents and tasks at once.
// A running runner that serves other ones gets a restart request instead,
// honoured between its jobs unless --now asked to cut them.
func (f *initFlow) startRunner(ctx context.Context, rt *runtime) int {
	runnerSpecs := runnerSpecStrings(f.runnerAgents)
	result, err := startDetachedRunner(ctx, rt, runnerSpecs, *f.flags.parallel, "")
	if err != nil {
		return f.partialInit(fmt.Errorf("project registered and imported, but runner startup failed: %w", err))
	}
	if result.Existing && initAgentsDiffer(result.Record, f.runnerAdverts, f.runnerAgents, *f.flags.parallel) {
		// The handoff is the runner's own protocol: init leaves a
		// restart request it honours between jobs, so no running job is
		// cut — unless --now asked for exactly that.
		mode := runnerstate.RestartDrain
		if *f.flags.now {
			mode = runnerstate.RestartNow
		}
		if result.Existing && !*f.flags.now {
			fmt.Fprintln(f.stdout, "runner restarting: it finishes its running jobs first; --now cuts them")
		}
		result, err = startDetachedRunner(ctx, rt, runnerSpecs, *f.flags.parallel, mode)
		if err != nil {
			return f.partialInit(fmt.Errorf("restart runner: %w", err))
		}
		f.restarted = true
		if result.Existing && initAgentsDiffer(result.Record, f.runnerAdverts, f.runnerAgents, *f.flags.parallel) {
			return f.partialInit(fmt.Errorf("another runner started with different agents; rerun init"))
		}
	}
	f.result = result
	return 0
}

// printSummary prints the final summary: what init wrote and started, and
// what to do next.
func (f *initFlow) printSummary() {
	style := initPresentation(f.stdout).style
	agentsMatch := true
	var done strings.Builder
	done.WriteString("Done: ")
	switch f.written {
	case 0:
		done.WriteString("no files needed writing.")
	case 1:
		done.WriteString("wrote 1 file (not committed).")
	default:
		fmt.Fprintf(&done, "wrote %d files (not committed).", f.written)
	}
	if f.result.Existing {
		difference := "agents match the chosen ones"
		if f.result.Record.Agents == nil {
			agentsMatch = false
			difference = "existing agents unavailable; cannot compare to chosen ones"
		}
		fmt.Fprintf(&done, " Runner already running (pid %d); no second runner started; %s.", f.result.Record.PID, difference)
	} else if f.restarted {
		fmt.Fprintf(&done, " Runner restarted with the new agents (pid %d).", f.result.Record.PID)
	} else {
		fmt.Fprintf(&done, " Detached runner started (pid %d).", f.result.Record.PID)
	}
	if f.isLimited {
		done.WriteString(" Limited setup applied (review.family=require); reviews wait for another family.")
	} else if agentsMatch {
		done.WriteString(" Setup ready.")
	} else {
		done.WriteString(" Project configured; inspect the existing runner agents above before sending work.")
	}
	printInitWrapped(f.stdout, "", "  ", done.String())
	if f.engineRunning && f.capsChanged {
		printInitWrapped(f.stdout, "", "  ", "the engine reads caps when it starts: run brigada stop --engine, then any command starts it with the new values")
	}
	fmt.Fprintln(f.stdout, style.Bold("Next:"))
	fmt.Fprintf(f.stdout, "  1. Talk to the foreman: %s\n", style.Accent("brigada attach"))
	fmt.Fprintf(f.stdout, "  2. Or, without a conversation: %s\n", style.Accent("brigada ask \"what you want built\""))
	printInitWords(f.stdout, "  3. ", "     ", operatorSkillWords(f.stdout, "Or through your own coding agent: give it the operator skill with"))
	fmt.Fprintln(f.stdout, "  Watch progress: "+style.Accent("brigada status")+"    Stop the runner: "+style.Accent("brigada stop"))
}
