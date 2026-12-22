package main

import (
	"context"
	"fmt"
)

func (f *initFlow) detectModels(ctx context.Context) {
	f.probes = map[string]harnessProbe{}
	f.sources = map[string]initModelSource{}
	for _, h := range initHarnesses {
		var source initModelSource
		switch h {
		case "claude":
			source = initClaudeModels(ctx)
		case "codex":
			source = initCodexModels(ctx)
		case "kimi":
			source = initKimiModels(ctx)
		case "opencode":
			source = initOpenCodeModels(ctx)
		case "dsh":
			source = initDshModels(ctx)
		case "qwen-code":
			source = initQwenModels(ctx)
		}
		// Only OpenCode's picks are individual choices: a saved model its
		// list no longer shows stays pickable. The other CLIs offer every model.
		if h == "opencode" {
			for _, spec := range f.saved[h] {
				source = initCurrentModel(source, spec)
			}
		}
		if f.defaultForeman.harness == h {
			source = initForemanModel(source, f.defaultForeman)
		}
		source = initMarkSaved(source, f.savedAny[h])
		f.sources[h] = source
		f.probes[h] = source.signIn
	}
	if f.canAsk {
		printInitSignedIn(f.stdout, f.probes, f.flags.signedIn)
		if len(f.flags.agents.specs) == 0 {
			fmt.Fprintln(f.stdout)
		}
	} else {
		fmt.Fprintln(f.stdout, "Agent CLIs found:")
		for _, h := range initHarnesses {
			printInitWrapped(f.stdout, fmt.Sprintf("  %-9s ", initHarnessLabel(h)), "  ", f.probes[h].status)
		}
		fmt.Fprintln(f.stdout)
	}
}
