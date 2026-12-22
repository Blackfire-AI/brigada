package main

import (
	"slices"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// Init suggests the per-agent permission default, not a tool scope: a
// claude agent with no scope or permission of its own, here or in the
// machine config, saves the harness default as its explicit permission=.
// An explicit --tools still writes the deprecated spelling.
func (f *initFlow) selectPermissions(rt *runtime) int {
	var parsedTools []string
	var err error
	if f.toolsProvided {
		if parsedTools, err = lifecycle.ParseTools(*f.flags.tools); err != nil {
			return usagef(f.stderr, "--tools: %v", err)
		}
	}
	for i := range f.usable {
		if f.usable[i].harness != "claude" || f.usable[i].tools != nil || f.usable[i].permission != "" {
			continue
		}
		switch {
		case f.toolsProvided:
			f.usable[i].tools = parsedTools
		case rt.file.Tools["claude/"+f.usable[i].model] == nil && rt.file.AgentPermission("claude", f.usable[i].model) == "":
			f.usable[i].permission = adapter.DefaultPermission("claude")
		}
	}
	_, f.adverts, err = resolveRunnerAgents(rt, f.usable, "")
	if err != nil {
		return usagef(f.stderr, "%v", err)
	}
	// The runner serves the kept saved agents too, and the restart
	// comparison must see them, so an already-running runner is neither
	// restarted without them nor left serving a narrower set than the
	// saved file. A kept line that no longer resolves stays in the file
	// alone; the runner cannot serve it.
	f.runnerAgents = slices.Clone(f.usable)
	f.runnerAdverts = slices.Clone(f.adverts)
	for _, spec := range f.keptSpecs {
		_, keptAdverts, err := resolveRunnerAgents(rt, []agentSpec{spec}, "")
		if err != nil {
			continue
		}
		f.runnerAgents = append(f.runnerAgents, spec)
		f.runnerAdverts = append(f.runnerAdverts, keptAdverts...)
	}
	return 0
}
