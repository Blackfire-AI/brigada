package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
)

// planFiles lists the files the plan writes: project.yaml with its
// proposed contents, then the generated role files and skills and the
// wiring an older init left behind.
func (f *initFlow) planFiles() {
	// Init writes no harness wiring; a rerun strips the wiring an older
	// init left behind, unless --no-wiring holds it back. The operator
	// artifacts an older init generated are not wiring: a rerun removes
	// the marked ones under --no-wiring too.
	wiring := planLegacyOperator(f.root)
	if !*f.flags.noWiring {
		wiring = append(wiring, planLegacyWiring(f.root)...)
	}
	// The generated role files and skills are written whole, under the
	// same plan, confirmation and recheck.
	generated := planGuidance(f.root, f.proposedCfg)
	f.generated = generated
	f.wiring = wiring
	f.files = append(append([]wireFile{{rel: engine.ProjectConfigPath, old: f.projectOld, next: f.proposed, exists: f.projectExists}}, generated...), wiring...)
}

// printPlan prints the plan's file list and then its two steps outside
// that list: the push probe, and the runner that starts in the background.
func (f *initFlow) printPlan(rt *runtime) {
	style := initPresentation(f.stdout).style
	printInitFiles(f.stdout, f.files, *f.flags.verbose)
	for _, note := range guidanceNotes(f.proposedCfg) {
		printInitWrapped(f.stdout, "  ", "    ", note)
	}
	printInitOperatorSkill(f.stdout)
	if *f.flags.noWiring {
		printInitWrapped(f.stdout, "", "  ", initDim(f.stdout, "--no-wiring: init in a repository no longer wires or unwires the harness; the flag matters only in a parent folder"))
	}
	// The push probe is named in the plan as its own step, outside the file
	// list: it is a network side effect, not a file edit.
	printInitWrapped(f.stdout, "  "+style.Bold("Push probe:")+" ", "    ", fmt.Sprintf("push a scratch ref to %s and delete it, to verify the push path before anything is written", f.selectedRemote))
	printInitWrapped(f.stdout, "  "+style.Bold("In the background:")+" ", "    ", "a runner starts now and keeps going (log: "+initHomePath(filepath.Join(rt.stateDir, "runner.log"))+"; stop it with: "+style.Accent("brigada stop")+"). The engine starts when needed and stops after 30 idle minutes.")
	fmt.Fprintln(f.stdout)
}

// confirmPlan ends a --probe run with its notice, and asks an interactive
// run to apply the displayed plan, naming what it writes and starts. stop
// is set when init ends here, with code.
func (f *initFlow) confirmPlan(rt *runtime) (code int, stop bool) {
	flags := &f.flags
	if *flags.probe {
		printInitWrapped(f.stdout, "", "  ", "Probe only; nothing written or started. Re-run without --probe to confirm, or with --yes to apply.")
		return 0, true
	}
	if !*flags.yes {
		files := 0
		if !f.projectExists || !bytes.Equal(f.projectOld, f.proposed) {
			files++
		}
		files += countChanged(f.generated)
		for _, w := range f.wiring {
			if w.changed() {
				files++
			}
		}
		rec, running, err := runnerstate.Running(runnerStateDir(rt))
		if err != nil {
			return fail(f.stderr, err), true
		}
		prompt := initApplyPrompt(files, running, true)
		if running && initAgentsDiffer(rec, f.runnerAdverts, f.runnerAgents, *flags.parallel) {
			noun := "files"
			if files == 1 {
				noun = "file"
			}
			prompt = fmt.Sprintf(
				"Write %d %s, push and delete a scratch commit, and restart the runner with the new agents?",
				files, noun)
		}
		answer, err := f.ask(prompt+" [y/N]: ", "--yes to apply the displayed plan")
		if err != nil {
			return fail(f.stderr, err), true
		}
		if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
			fmt.Fprintln(f.stdout, "Declined; nothing written or started.")
			return 1, true
		}
	}
	return 0, false
}
