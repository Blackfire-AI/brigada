package main

import (
	"context"
	"fmt"
	"os"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// selectRepository settles what init sets up. Inside one repository that
// is its remote and registration transport, confirmed when init had to
// choose; outside one, the parent-folder run takes over from here and
// stop is set with its exit code as init's. The --foreman flag is checked
// before any is read.
func (f *initFlow) selectRepository(ctx context.Context) (code int, stop bool) {
	flags := &f.flags
	cwd, err := os.Getwd()
	if err != nil {
		return fail(f.stderr, err), true
	}
	root, err := gitRoot(cwd)
	if err != nil {
		// Not a repository: the parent-folder run (design §13.1, §4.6).
		if f.parallelProvided {
			return usagef(f.stderr, "--parallel sets up one repository; this folder is not one"), true
		}
		if *flags.repo != "" || *flags.remote != "" || *flags.check != "" || f.toolsProvided || len(flags.agents.specs) > 0 || *flags.limited || len(flags.signedIn) > 0 || f.baseProvided {
			return usagef(f.stderr, "--repo, --remote, --check, --tools, --agent, --signed-in, --accept-limited and --base set up one repository; this folder is not one (parent-folder init takes --all, --foreman, --yes, --probe and --no-wiring)"), true
		}
		return runInitParent(ctx, cwd, parentOptions{yes: *flags.yes, probe: *flags.probe, all: *flags.all, noWiring: *flags.noWiring, foreman: *flags.foreman}, flags.common, f.reader, f.stdout, f.stderr), true
	}
	if *flags.all {
		return usagef(f.stderr, "--all selects projects in a parent folder; this is one repository"), true
	}
	foremanWant, foremanHasEffort, foremanOK := parseInitForeman(*flags.foreman)
	if *flags.foreman != "" && !foremanOK {
		return usagef(f.stderr, "--foreman: want HARNESS/MODEL[@EFFORT], e.g. claude/sonnet@high"), true
	}
	if foremanHasEffort {
		if err := adapter.ValidateEffort(foremanWant.harness, foremanWant.effort); err != nil {
			return usagef(f.stderr, "--foreman: %v", err), true
		}
	}
	f.foremanWant = foremanWant
	f.foremanHasEffort = foremanHasEffort
	// A remote must exist; a real local bare remote is valid. Multiple URLs
	// of the chosen remote must still name one identity.
	var askRemote func([]gitRemote) (string, error)
	if !*flags.yes && !*flags.probe {
		askRemote = f.askRemote
	}
	selection, selectedRemote, err := selectInitOriginWithRemote(ctx, root, *flags.repo, *flags.remote, askRemote)
	if err != nil {
		return fail(f.stderr, err), true
	}
	if selectedRemote != "origin" || *flags.remote != "" {
		fmt.Fprintf(f.stdout, "Using git remote %s\n", selectedRemote)
	}
	accepted, err := confirmInitSelection(selection, *flags.yes, *flags.probe, f.reader, f.stdout)
	if err != nil {
		return fail(f.stderr, err), true
	}
	if !accepted {
		return 1, true
	}
	f.root = root
	f.origin = selection.transport
	f.canon = selection.canon
	f.selectedRemote = selectedRemote
	return 0, false
}
