package main

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// probePush runs the push probe, after the confirmation and before the
// first write: a refused push fails init before anything is written or
// the runner is started; an unreachable remote warns and setup continues.
func (f *initFlow) probePush(ctx context.Context) int {
	pushProbe, probeErr := runInitPushProbe(ctx, f.root, f.selectedRemote)
	if probeErr != nil {
		return fail(f.stderr, probeErr)
	}
	switch pushProbe.outcome {
	case probeOutcomeRefused:
		msg := "push probe failed: " + f.selectedRemote + " refused the push; nothing written or started"
		if fix := initProbeFix(pushProbe.words); fix != "" {
			msg += ". Fix: " + fix
		}
		return fail(f.stderr, fmt.Errorf("%s\n%s", msg, pushProbe.words))
	case probeOutcomeUnreachable:
		printInitWrapped(f.stdout, "WARNING: ", "  ", fmt.Sprintf("the push path could not be verified (%s); init continues, and the push path stays unverified", pushProbe.words))
	}
	if pushProbe.deleteErr != nil {
		// A failed delete is a warning, not a failure: setup continues, and
		// nothing later reconciles probe refs, so the command is printed on
		// its own unwrapped line to copy and run as it stands.
		printInitWrapped(f.stdout, "WARNING: ", "  ", fmt.Sprintf("the push probe could not delete its scratch ref %s from %s (%v); init continues. Delete it with:", pushProbe.ref, f.selectedRemote, pushProbe.deleteErr))
		fmt.Fprintf(f.stdout, "  git push %s --delete %s\n", f.selectedRemote, pushProbe.ref)
	}
	return 0
}

// writePlan makes the first mutations after the complete plan and its
// confirmation: project.yaml, then the caps, tasks at once, the generated
// files and the unwiring, the agent lines and the foreman. written counts
// the files that changed, for the summary.
func (f *initFlow) writePlan(ctx context.Context, rt *runtime) int {
	flags := &f.flags
	f.engineRunning = lifecycle.EngineRunning(ctx, rt.paths.Socket)
	// Recheck before the first write, in case the path changed during prompts.
	if err := lifecycle.CheckConfigWritePath(f.configPath); err != nil {
		return fail(f.stderr, err)
	}
	// The first mutation is after the complete plan and confirmation. A
	// concurrent edit must not be silently overwritten after the review.
	if err := writeInitFile(f.projectFile, f.projectOld, f.proposed, f.projectExists); err != nil {
		return fail(f.stderr, err)
	}
	var err error
	f.capsChanged, err = lifecycle.SetConfigValues(f.configPath, f.capValues)
	if err != nil {
		return f.partialInit(fmt.Errorf("save caps: %w", err))
	}
	if err := runnerstate.SaveParallel(runnerStateDir(rt), *flags.parallel); err != nil {
		return f.partialInit(fmt.Errorf("save tasks at once: %w", err))
	}
	if err := applyWiring(append(slices.Clone(f.generated), f.wiring...)); err != nil {
		return f.partialInit(err)
	}
	savedSpecs := append(runnerSpecStrings(f.usable), f.keptAgents...)
	if err := runnerstate.SaveAgents(
		runnerStateDir(rt), savedSpecs); err != nil {
		return f.partialInit(fmt.Errorf("save agent choices: %w", err))
	}
	if err := runnerstate.SaveForeman(runnerStateDir(rt), agentName(f.chosen.harness, f.chosen.model, f.foremanEffort)); err != nil {
		return f.partialInit(fmt.Errorf("save foreman choice: %w", err))
	}
	written := 0
	if !f.projectExists || !bytes.Equal(f.projectOld, f.proposed) {
		written++
	}
	written += countChanged(f.generated)
	for _, w := range f.wiring {
		if w.changed() {
			written++
		}
	}
	f.written = written
	return 0
}

// registerProject starts the engine when it is not running and registers
// or imports the project: the foreman is registered when the import did
// not record the chosen one, and a recorded default branch the remote
// lacks is corrected.
func (f *initFlow) registerProject(ctx context.Context, rt *runtime) int {
	if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{Socket: rt.paths.Socket, StateDir: rt.stateDir, ConfigPath: rt.configForStart(), Binary: initBinary}); err != nil {
		return f.partialInit(err)
	}
	// Reuse project import's validation, first-import confirmation and conflict
	// reporting, rather than implementing a second provenance path.
	importArgs := []string{"--repo", f.origin, "--file", f.projectFile, "--state-dir", rt.stateDir, "--no-start"}
	if rt.explicitCfg {
		importArgs = append(importArgs, "--config", rt.configPath)
	}
	if *f.flags.yes {
		importArgs = append(importArgs, "--yes")
	}
	branch := f.branch
	code := runProjectImportWithConfirm(ctx, importArgs, f.stdout, f.stderr, &branch, func(prompt string) (bool, error) {
		return f.confirm(prompt, "--yes to accept replacing hand-set values on import")
	})
	if code != 0 {
		return f.partialInit(fmt.Errorf("project import did not finish; the engine may be running; no runner was started"))
	}
	client, code := connect(ctx, rt, "client", true, f.stderr)
	if code != 0 {
		return f.partialInit(fmt.Errorf("connect after import failed"))
	}
	currentForeman, err := client.ProjectForeman(ctx, f.origin)
	if err != nil {
		return f.partialInit(fmt.Errorf("import succeeded but reading foreman failed: %w", err))
	}
	if currentForeman.Harness != f.chosen.harness || currentForeman.Model != f.chosen.model || currentForeman.Effort != f.foremanEffort {
		creator, err := newProjectCreator(ctx, client, f.origin, f.root, branch.asked, f.stdout)
		if err == nil {
			_, err = creator.SetProjectForeman(ctx, f.origin, f.chosen.harness, f.chosen.model, f.foremanEffort)
		}
		if err != nil {
			return f.partialInit(fmt.Errorf("import succeeded but foreman registration failed: %w", err))
		}
		creator.created()
	}
	// Not beside the foreman's registration: a rerun with the same foreman
	// skips that.
	if err := branch.correct(ctx, client, f.origin, f.root, f.stdout); err != nil {
		return f.partialInit(fmt.Errorf("project registered and imported, but %w; no runner was started", err))
	}
	return 0
}

// partialInit fails a step after project.yaml is in place, saying so: a
// rerun completes the setup from there.
func (f *initFlow) partialInit(err error) int {
	return fail(f.stderr, fmt.Errorf("partial init: project.yaml is in place; %w; fix the error and rerun init", err))
}
