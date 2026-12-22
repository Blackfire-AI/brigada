package main

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

const (
	badClaudeLine = "harness=claude,model=opus,classes=implement+nosuch"
	badCodexLine  = "harness=codex,model=gpt-5,classes=spike"
	// A line with a field this build does not know is a newer format, even
	// with a class it does not know either.
	newerLine = "harness=claude,model=haiku,classes=nosuch,future=1"
)

// wantNamed fails unless out names every given text.
func wantNamed(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func wantAgentLines(t *testing.T, state string, want ...string) {
	t.Helper()
	got := loadAgentLines(t, state)
	if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("agent lines = %q, want %q", got, want)
	}
}

func TestRunnerRefusesUnknownClasses(t *testing.T) {
	fakeInitPATH(t, "claude")
	keepWorkingDir(t)
	for _, args := range [][]string{
		{"--classes", "implement,nosuch"},
		{"--classes", "implement,none"},
		{"--agent", "harness=claude,classes=implement+nosuch"},
		{"--agent", "harness=claude,classes=implement+none"},
	} {
		state := testsupport.ShortStateDir(t)
		code, _, errOut := agentsDo(t, append([]string{"runner", "--state-dir", state, "--no-start"}, args...)...)
		if code != 2 {
			t.Errorf("%v: code=%d stderr=%q", args, code, errOut)
		}
		bad := "nosuch"
		if strings.HasSuffix(args[1], "none") {
			bad = "none"
		}
		wantNamed(t, errOut, `class "`+bad+`" is not a task class`, "implement (", "review (", "answer (")
	}
}

func TestRunnerShorthandClassesNone(t *testing.T) {
	fakeInitPATH(t, "claude")
	if got := registeredClasses(t, "claude", "--harness", "claude", "--classes", "none"); len(got) != 0 {
		t.Errorf("classes = %q, want none", got)
	}
}

func TestBadClassLineRefusals(t *testing.T) {
	fakeInitPATH(t, "opencode")
	noEngine(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := testsupport.ShortStateDir(t)
	fakeOpenCodeModels(t, "zai/glm-5")
	saved := []string{"harness=opencode,model=zai/glm-5", badClaudeLine, "# mine"}
	saveAgentLines(t, state, saved...)
	const remedy = "brigada agents remove claude/opus"

	for _, args := range [][]string{
		{"start"},
		{"agents", "add", "codex/gpt-5"},
		{"agents", "update"},
		{"agents", "update", "--dry-run"},
	} {
		code, out, errOut := agentsDo(t, append(args, "--state-dir", state)...)
		if code != 1 || out != "" {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, out, errOut)
		}
		wantNamed(t, errOut, badClaudeLine, `class "nosuch"`, remedy)
		if strings.Contains(errOut, "--overwrite-config") {
			t.Errorf("%v: a good line is left, got %q", args, errOut)
		}
		wantAgentLines(t, state, saved...)
	}

	code, out, errOut := agentsDo(t, "agents", "--state-dir", state)
	if code != 0 || errOut != "" {
		t.Fatalf("list: code=%d stderr=%q", code, errOut)
	}
	wantNamed(t, out, badClaudeLine+" (unknown class nosuch: the runner will not start; remove it with brigada agents remove claude/opus)", "opencode/zai/glm-5  registered")

	// The restart path refuses with a runner running and asks it nothing.
	dir := filepath.Join(state, "runner")
	release, err := runnerstate.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var stdout, stderr bytes.Buffer
	rt := &runtime{stateDir: state, paths: lifecycle.PathsOf(state)}
	if code := restartRunnerForAgents(context.Background(), rt, false, &stdout, &stderr); code != 1 || stdout.Len() != 0 {
		t.Errorf("restart: code=%d stdout=%q", code, stdout.String())
	}
	wantNamed(t, stderr.String(), badClaudeLine, remedy)
	if mode, ok := runnerstate.RestartRequested(dir); ok {
		t.Errorf("restart requested: %q", mode)
	}
}

func TestBadClassLineRemove(t *testing.T) {
	fakeInitPATH(t, "opencode")
	noEngine(t)

	// The only line: it goes, leaving none.
	state := testsupport.ShortStateDir(t)
	saveAgentLines(t, state, badClaudeLine)
	code, _, errOut := agentsDo(t, "agents", "add", "--state-dir", state, "codex/gpt-5")
	if code != 1 {
		t.Errorf("add: code=%d", code)
	}
	wantNamed(t, errOut, "brigada agents remove claude/opus", "brigada init --overwrite-config")
	if code, out, errOut := agentsDo(t, "agents", "remove", "--state-dir", state, "claude/opus"); code != 0 {
		t.Fatalf("remove: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	wantAgentLines(t, state)

	// Two bad lines: each removal stands, the first still refusing to
	// restart over the other.
	state = testsupport.ShortStateDir(t)
	saveAgentLines(t, state, badClaudeLine, badCodexLine)
	code, out, errOut := agentsDo(t, "agents", "remove", "--state-dir", state, "claude/opus")
	if code != 1 {
		t.Errorf("first remove: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	wantNamed(t, out, "removed claude/opus")
	wantNamed(t, errOut, badCodexLine, "brigada agents remove codex/gpt-5", "brigada init --overwrite-config")
	wantAgentLines(t, state, badCodexLine)
	if code, out, errOut = agentsDo(t, "agents", "remove", "--state-dir", state, "codex/gpt-5"); code != 0 {
		t.Fatalf("second remove: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	wantAgentLines(t, state)

	// Removing the last good line beside a bad one points past agents add.
	state = testsupport.ShortStateDir(t)
	saveAgentLines(t, state, "harness=claude,model=sonnet", badCodexLine)
	code, _, errOut = agentsDo(t, "agents", "remove", "--state-dir", state, "claude/sonnet")
	if code != 1 || strings.Contains(errOut, "agents add") {
		t.Errorf("good remove: code=%d stderr=%q", code, errOut)
	}
	wantNamed(t, errOut, "would leave no agent", "brigada agents remove codex/gpt-5", "brigada init --overwrite-config")
	wantAgentLines(t, state, "harness=claude,model=sonnet", badCodexLine)
}

func TestNewerFormatLineStaysSkipped(t *testing.T) {
	fakeInitPATH(t, "opencode")
	noEngine(t)
	state := testsupport.ShortStateDir(t)
	saveAgentLines(t, state, "harness=claude,model=sonnet", newerLine)
	code, out, errOut := agentsDo(t, "agents", "--state-dir", state)
	if code != 0 || errOut != "" || strings.Contains(out, "unknown class") {
		t.Errorf("list: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	for _, args := range [][]string{
		{"agents", "add", "codex/gpt-5"},
		{"agents", "update"},
		{"agents", "remove", "codex/gpt-5"},
	} {
		if code, out, errOut := agentsDo(t, append(args, "--state-dir", state)...); code != 0 || errOut != "" {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, out, errOut)
		}
	}
	wantAgentLines(t, state, "harness=claude,model=sonnet", newerLine)
}

func TestAgentsAddClasses(t *testing.T) {
	fakeInitPATH(t, "opencode")
	state := testsupport.ShortStateDir(t)
	saveAgentLines(t, state, "harness=claude,model=sonnet")
	for _, classes := range []string{"implement+nosuch", "implement,nosuch"} {
		code, out, errOut := agentsDo(t, "agents", "add", "--state-dir", state, "codex/gpt-5", "--classes", classes)
		if code != 2 || out != "" {
			t.Errorf("%s: code=%d stdout=%q", classes, code, out)
		}
		wantNamed(t, errOut, `--classes: class "nosuch" is not a task class`)
		wantAgentLines(t, state, "harness=claude,model=sonnet")
	}
	if code, out, errOut := agentsDo(t, "agents", "add", "--state-dir", state, "codex/gpt-5", "--classes", "none"); code != 0 || errOut != "" {
		t.Fatalf("none: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	wantAgentLines(t, state, "harness=claude,model=sonnet", "harness=codex,model=gpt-5,classes=none")
}

func TestInitRefusesUnknownClasses(t *testing.T) {
	importRepo(t)
	fakeInitPATH(t, "claude", "codex")
	flags := []string{"--check", "true", "--tools", "none", "--no-wiring", "--signed-in", "claude,codex"}
	two := []string{"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5"}

	state := testsupport.ShortStateDir(t)
	for _, mode := range [][]string{{"--probe"}, {"--yes"}, {}} {
		args := append(append(mode, "--agent", "harness=claude,model=sonnet,classes=custom"), flags...)
		code, _, errOut := initFixedParallel(t, state, "\n\n\n\n", args...)
		if code != 1 {
			t.Errorf("%v: code=%d stderr=%q", mode, code, errOut)
		}
		wantNamed(t, errOut, "agent classes:", `class "custom" is not a task class`)
	}
	wantAgentLines(t, state)

	// A kept line, a saved line read by interactive init.
	saveAgentLines(t, state, badClaudeLine)
	for name, args := range map[string][]string{
		"kept":        append(append([]string{"--probe"}, two...), flags...),
		"interactive": flags,
	} {
		code, out, errOut := initFixedParallel(t, state, "", args...)
		if code != 1 {
			t.Errorf("%s: code=%d stdout=%q", name, code, out)
		}
		wantNamed(t, errOut, badClaudeLine, `class "nosuch"`, "brigada agents remove claude/opus", "brigada init --overwrite-config")
		wantAgentLines(t, state, badClaudeLine)
	}
	code, out, errOut := initFixedParallel(t, state, "", append(append([]string{"--probe", "--overwrite-config"}, two...), flags...)...)
	if code != 0 || errOut != "" {
		t.Errorf("overwrite: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	// A line the run's own agent replaces is not kept.
	code, out, errOut = initFixedParallel(t, state, "", append([]string{"--probe", "--agent", "harness=claude,model=opus"}, flags...)...)
	if code != 0 || errOut != "" {
		t.Errorf("replaced: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
}

func TestInitInteractiveOverwriteDropsBadClassLine(t *testing.T) {
	binary := testsupport.BuildBrigada(t)
	old := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = old })
	importRepo(t)
	initPushURL(t)
	fakeInitPATH(t, "claude", "codex")
	state := testsupport.ShortStateDir(t)
	initApplyCleanup(t, state)
	writeInitUserConfig(t, "notify = none\n")
	saveAgentLines(t, state, badCodexLine)
	// Enter takes every default; the last answer applies the plan.
	code, out, errOut := initFixedParallel(t, state, "\n\n\n\ny\n", "--overwrite-config",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 {
		t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	lines := loadAgentLines(t, state)
	if bad, good := badClassLines(lines); len(bad) != 0 || !good {
		t.Errorf("written lines = %q", lines)
	}
}

func TestConfigFlagsBadClassLine(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx, state := startSettingsEngine(t)
	write := importRepo(t)
	write(projectFile("default_check: go test ./...\n"))
	knownProject(t, state, importOrigin)
	if code, out, errs := runWithStdin(t, ctx, state, "", []string{"project", "import"}); code != 0 || errs != "" {
		t.Fatalf("import: code=%d stdout=%q stderr=%q", code, out, errs)
	}
	bad := "harness=claude,model=opus,classes=implement+spike"
	flagged := bad + " (unknown class spike: the runner will not start; remove it with brigada agents remove claude/opus"
	saveAgentLines(t, state, "harness=claude,model=sonnet", bad)
	out := configDo(t, ctx, "--state-dir", state)
	flat := strings.Join(strings.Fields(out), " ")
	wantNamed(t, flat, "claude sonnet", flagged+")", "Foreman (", "This project (", "This machine", "saved in:")
	if strings.Contains(flat, "--overwrite-config") {
		t.Errorf("a good line is left:\n%s", out)
	}

	saveAgentLines(t, state, bad)
	out = configDo(t, ctx, "--state-dir", state)
	flat = strings.Join(strings.Fields(out), " ")
	wantNamed(t, flat, flagged+", then set agents again with brigada init --overwrite-config)")
	if strings.Contains(flat, "no saved agents") {
		t.Errorf("output:\n%s", out)
	}
}
