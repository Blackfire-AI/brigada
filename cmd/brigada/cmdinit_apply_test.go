package main

// TestInitApplyWritesBeforeTheEngineStarts pins the apply phases short of a
// running engine, so that it starts none: initBinary names a binary that
// does not exist. A --yes run then pushes and deletes its scratch ref,
// writes every file of the plan, saves the caps, tasks at once, the agent
// lines and the foreman, and fails as a partial init at the engine start,
// before the project is registered or a runner is started.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

func TestInitApplyWritesBeforeTheEngineStarts(t *testing.T) {
	oldBinary := initBinary
	initBinary = filepath.Join(t.TempDir(), "missing-brigada")
	t.Cleanup(func() { initBinary = oldBinary })
	oldCPUCount := initCPUCount
	initCPUCount = func() int { return 14 }
	t.Cleanup(func() { initCPUCount = oldCPUCount })
	importRepo(t)
	initPushURL(t)
	fakeInitPATH(t, "claude")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := testsupport.ShortStateDir(t)
	runner := filepath.Join(state, "runner")

	code, out, errOut := initDo(t, state, "", "--yes", "--parallel", "2",
		"--agent", "harness=claude,model=sonnet", "--signed-in", "claude",
		"--check", "go test ./...")
	const partial = "brigada: partial init: project.yaml is in place; "
	if code != 1 || !strings.HasPrefix(errOut, partial) || !strings.Contains(errOut, "missing-brigada engine:") {
		t.Fatalf("init --yes = %d\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, absent := range []string{"Done:", "Next:", "Detached runner started"} {
		if strings.Contains(out, absent) {
			t.Errorf("the failed apply printed %q:\n%s", absent, out)
		}
	}
	project, err := os.ReadFile(engine.ProjectConfigPath)
	if err != nil {
		t.Fatalf("project.yaml after the failed apply: %v", err)
	}
	cfg, err := engine.ParseProjectConfig(project)
	if err != nil {
		t.Fatalf("parse the written project.yaml: %v", err)
	}
	if cfg.Repo != "example.invalid/imported" {
		t.Errorf("project.yaml names %q, want example.invalid/imported", cfg.Repo)
	}
	if _, err := os.Stat(filepath.Join(".brigada", "instructions", "worker.md")); err != nil {
		t.Errorf("the generated role files were not written: %v", err)
	}
	file, err := lifecycle.LoadConfigFile(lifecycle.DefaultConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if file.Caps.Global == nil || *file.Caps.Global != 2 || file.Caps.Account["claude"] != 2 {
		t.Errorf("caps after the failed apply = global %v, accounts %v; want global 2 and claude 2", file.Caps.Global, file.Caps.Account)
	}
	parallel, err := runnerstate.LoadParallel(runner)
	if err != nil || parallel != 2 {
		t.Errorf("saved tasks at once = %d, %v; want 2", parallel, err)
	}
	lines, err := runnerstate.LoadAgents(runner)
	if err != nil || len(lines) != 1 {
		t.Errorf("saved agent lines = %q, %v; want one", lines, err)
	} else {
		var one agentSpecs
		if err := one.Set(lines[0]); err != nil || one.specs[0].harness != "claude" || one.specs[0].model != "sonnet" {
			t.Errorf("saved agent line %q = %v, want claude/sonnet", lines[0], err)
		}
	}
	foreman, err := runnerstate.LoadForeman(runner)
	if err != nil || foreman != "claude/sonnet" {
		t.Errorf("saved foreman = %q, %v; want claude/sonnet", foreman, err)
	}
	if _, running, err := runnerstate.Running(runner); err != nil || running {
		t.Errorf("a runner is running after the failed apply: %v, %v", running, err)
	}
}
