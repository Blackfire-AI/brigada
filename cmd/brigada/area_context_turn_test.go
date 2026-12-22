package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The acceptance criterion "A large synthetic decision corpus still respects
// the title, count and byte limits" has two halves.
// TestAreaContextSyntheticCorpus in internal/tools proves the file-fixture
// half over synthetic fixtures and test-local helpers. This file proves the
// model-driven half: a real, signed-in opencode foreman runs one planning
// turn over the same 60-decision corpus materialized as an area in an
// isolated repository copy, and its committed prompt, transcript and task
// spec are replayed against the convention's bounds without a model.
//
// The replay bounds the RAW tool retrievals, not only the foreman's
// self-reported summary: over the 60-decision corpus any directory listing,
// grep or glob scoped to the area's decisions/ directory that presents more
// than 50 decision titles fails, the retrievals together must cover the
// newest live fifty, and the turn must not open more than five decisions.
// TestAreaContextTurnRejectsUnboundedTitleRetrieval pins the regression this
// guards: a turn that read all 60 titles raw yet printed a tidy 50-line
// summary is a violation, not compliance.
//
// The committed evidence was produced by one signed-in opencode run of:
//   BRIGADA_TEST_REAL_AGENT=1 go test ./cmd/brigada -run '^TestAreaContextRealAgentTurn$' -v -count=1 -timeout 13m
// run inside a network-enabled Docker container (own PID namespace, fresh
// HOME and --state-dir, module cache mounted read-only, opencode.db and
// service.json seeded from BRIGADA_TEST_OPENCODE_DATA_DIR and
// BRIGADA_TEST_OPENCODE_CONFIG_DIR, no host HOME or forge credentials).
//
// The convention is model-driven foreman discipline: nothing here adds
// engine code, a loader or matcher, an areas: key or a prompt section.

const (
	areaTurnAreaName       = "mailbox"
	areaTurnSkillName      = "mailbox-standards"
	areaTurnAreaRel        = ".brigada/areas/" + areaTurnAreaName
	areaTurnDefaultModel   = "opencode-go/glm-5.3"
	areaTurnQueryBegin     = "AREA-TITLE-QUERY-BEGIN"
	areaTurnQueryEnd       = "AREA-TITLE-QUERY-END"
	areaTurnMaxStateBytes  = 2 * 1024
	areaTurnMaxDecBytes    = 4 * 1024
	areaTurnMaxTitles      = 50
	areaTurnMaxOpened      = 5
	areaTurnMaxContextSize = 16 * 1024

	// areaTurnRunVar marks every process of one live run; its value is the
	// run's root directory. Like other testsupport markers it has no
	// BRIGADA_ prefix, which agent adapters strip from their CLIs.
	areaTurnRunVar = "TESTSUPPORT_AREA_TURN_RUN"
)

var (
	areaTurnDecisionFileRe = regexp.MustCompile(`^(\d{4})-[^/]*\.md$`)
	areaTurnSupersedesRe   = regexp.MustCompile(`^[ \t]*supersedes:[ \t]*(\d{4})[ \t]*$`)
	areaTurnQueryLineRe    = regexp.MustCompile(`^(\d{4})\s+(\S.*)$`)
	areaTurnContextHeadRe  = regexp.MustCompile(`(?i)^(#{1,6})\s+.*area context.*$`)
	areaTurnAnyHeadRe      = regexp.MustCompile(`^#{1,6}(?:\s|$)`)
)

type areaTurnDecision struct {
	num        int
	title      string
	size       int
	supersedes int
}

type areaTurnToolCall struct {
	tool   string
	input  map[string]any
	output string
}

type areaTurnEvidenceMeta struct {
	Harness     string `json:"harness"`
	Model       string `json:"model"`
	JobID       int64  `json:"job_id"`
	PlanID      int64  `json:"plan_id"`
	TaskID      int64  `json:"task_id"`
	StateSHA256 string `json:"state_sha256"`
}

// TestAreaContextForemanTurnEvidence replays the bounds of
// docs/design/20-areas.md "Context: selective pull and query" over the
// committed real-agent turn evidence in testdata/area-context-turn. It runs
// in CI and in the default check without a model or a network.
func TestAreaContextForemanTurnEvidence(t *testing.T) {
	dir, err := filepath.Abs(filepath.Join("testdata", "area-context-turn"))
	if err != nil {
		t.Fatal(err)
	}
	checkAreaContextTurnEvidence(t, dir)
}

// TestAreaContextTurnRejectsUnboundedTitleRetrieval is the regression case
// for a turn whose raw retrieval ignored the 50-title query bound: a
// directory read of decisions/ returning all 60 entries and an unbounded
// grep of "^# " returning 60 matches, with a convention-shaped self-reported
// title block on top. The block alone would pass the order, supersession
// and count contract; the raw retrieval must still fail.
func TestAreaContextTurnRejectsUnboundedTitleRetrieval(t *testing.T) {
	fixtureDir, err := filepath.Abs(filepath.Join("..", "..", "internal", "tools", "testdata", "area-context"))
	if err != nil {
		t.Fatal(err)
	}
	_, byNum, superseded := areaTurnCorpus(t, fixtureDir)

	decisions := areaTurnAreaRel + "/decisions"
	var dirOut strings.Builder
	fmt.Fprintf(&dirOut, "Read directory /tmp/run/repo/%s, entries 1-60\n", decisions)
	for num := 60; num >= 1; num-- {
		slug := strings.ToLower(strings.ReplaceAll(byNum[num].title, " ", "-"))
		fmt.Fprintf(&dirOut, "%04d-%s.md\n", num, slug)
	}
	var grepOut strings.Builder
	grepOut.WriteString("Found 60 matches\n")
	for num := 1; num <= 60; num++ {
		fmt.Fprintf(&grepOut, "/tmp/run/repo/%s/%04d-x.md:\n  Line 1: # %s\n\n", decisions, num, byNum[num].title)
	}
	calls := []areaTurnToolCall{
		{tool: "read", input: map[string]any{"path": "/tmp/run/repo/" + decisions}, output: dirOut.String()},
		{tool: "grep", input: map[string]any{"pattern": "^# ", "path": "/tmp/run/repo/" + decisions}, output: grepOut.String()},
	}

	violations := areaTurnRetrievalViolations(calls, byNum, superseded)
	if len(violations) == 0 {
		t.Fatal("raw retrieval presenting all 60 titles passed the bounds")
	}
	t.Logf("violations reported: %v", violations)

	// The same turn's self-reported block is convention-shaped: it shows the
	// newest live titles, descending, superseded filtered, within 50 lines.
	// Passing the block contract must not excuse the raw retrieval — this is
	// the false positive the raw-output checks close.
	var block strings.Builder
	block.WriteString(areaTurnQueryBegin + "\n")
	for _, d := range areaTurnExpectedTitles(byNum, superseded) {
		fmt.Fprintf(&block, "%04d %s\n", d.num, d.title)
	}
	block.WriteString(areaTurnQueryEnd + "\n")
	titles, ok := areaTurnQueryBlock([]string{block.String()})
	if !ok {
		t.Fatal("regression block did not parse")
	}
	want := areaTurnExpectedTitles(byNum, superseded)
	if len(titles) != len(want) {
		t.Fatalf("regression block has %d titles, want %d", len(titles), len(want))
	}
}

// TestAreaTurnChildEnvCarriesNoCredentials proves the run's child processes —
// engine, runner, git and the model CLI — receive a minimal explicit
// environment: ambient forge/git credentials and unrelated secrets cannot be
// inherited, while the execution basics and the provider's sign-in locations
// survive. The poisons are marker strings; no real secret is ever used or
// printed.
func TestAreaTurnChildEnvCarriesNoCredentials(t *testing.T) {
	const marker = "poison-marker"
	poisons := []string{
		"GITHUB_TOKEN", "GH_TOKEN", "FORGEJO_TOKEN", "GITLAB_TOKEN",
		"GIT_ASKPASS", "SSH_AUTH_SOCK", "AWS_SECRET_ACCESS_KEY",
		"UNRELATED_SECRET",
	}
	for _, k := range poisons {
		t.Setenv(k, marker+"-"+k)
	}
	env := areaTurnChildEnv(filepath.Join(t.TempDir(), "run"))

	present := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		present[k] = v
	}
	for _, k := range poisons {
		if _, ok := present[k]; ok {
			t.Errorf("credential variable %s reached the child environment", k)
		}
	}
	for k, v := range present {
		if strings.Contains(v, marker) {
			t.Errorf("child variable %s carries a poison marker", k)
		}
	}
	for _, k := range []string{"PATH", "HOME", areaTurnRunVar} {
		if present[k] == "" {
			t.Errorf("required variable %s is absent from the child environment", k)
		}
	}
}

// TestAreaContextRealAgentTurn runs one real planning turn with a
// signed-in opencode adapter against an isolated engine and runner on a
// fresh state directory and a temporary repository copy, then writes the
// evidence TestAreaContextForemanTurnEvidence replays. It is gated on
// BRIGADA_TEST_REAL_AGENT (=1 for the default model, or a provider/model
// id) and skips when opencode is not installed on PATH or has no sign-in
// to seed. The default check never sets it.
//
// HOME and XDG_CONFIG_HOME come from testsupport.IsolateHome (cmd/brigada's
// TestMain); opencode keeps its sign-in in opencode.db under its data
// directory, which an empty isolated home lacks. areaTurnSeedOpencodeSignIn
// copies a consistent backup of that database (and auth.json /
// service.json when present) into the isolated home so opencode can
// authenticate without pointing HOME at the user's real home. In a
// container where the real home is not mounted, set
// BRIGADA_TEST_OPENCODE_DATA_DIR (and BRIGADA_TEST_OPENCODE_CONFIG_DIR) to
// a mounted seed directory holding opencode.db and service.json.
func TestAreaContextRealAgentTurn(t *testing.T) {
	gate := os.Getenv("BRIGADA_TEST_REAL_AGENT")
	if gate == "" || gate == "0" || gate == "false" {
		t.Skip("BRIGADA_TEST_REAL_AGENT is unset; the real-agent foreman turn runs only when explicitly requested")
	}
	if _, err := exec.LookPath("opencode"); err != nil {
		t.Skip("opencode is not on PATH; no signed-in opencode adapter is available for the real-agent turn")
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 15*time.Second)
	probeErr := exec.CommandContext(probeCtx, "opencode", "--version").Run()
	probeCancel()
	if probeErr != nil {
		t.Skipf("opencode --version failed (%v); no working opencode adapter is available", probeErr)
	}
	model := areaTurnDefaultModel
	if strings.Contains(gate, "/") {
		model = gate
	}
	if m := os.Getenv("BRIGADA_TEST_REAL_AGENT_MODEL"); m != "" {
		model = m
	}

	fixtureDir, err := filepath.Abs(filepath.Join("..", "..", "internal", "tools", "testdata", "area-context"))
	if err != nil {
		t.Fatal(err)
	}
	stateFixture, _, _ := areaTurnCorpus(t, fixtureDir)

	bin := testsupport.BuildBrigada(t)
	root, err := os.MkdirTemp("", "area-turn-")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	t.Cleanup(func() {
		areaTurnSweepProcesses(root, t)
		if t.Failed() {
			t.Logf("preserved failed real-agent run directory: %s", root)
			return
		}
		_ = os.RemoveAll(root)
	})

	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config")
	if err := os.WriteFile(configPath, []byte("notify = none\nidle_minutes = 60\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := areaTurnChildEnv(root)
	areaTurnSeedOpencodeSignIn(t, env)
	srcRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(srcRoot); err == nil {
		srcRoot = resolved
	}

	remoteDir := filepath.Join(root, "remote.git")
	areaTurnGit(t, root, env, "init", "--bare", "-b", "main", remoteDir)
	repoURL, err := engine.Canonicalize("file://" + remoteDir)
	if err != nil {
		t.Fatalf("canonicalize file remote URL: %v", err)
	}
	repoCopy := filepath.Join(root, "repo")
	areaTurnGit(t, root, env, "clone", "--quiet", "file://"+srcRoot, repoCopy)
	areaTurnGit(t, repoCopy, env, "checkout", "--quiet", "-B", "main")
	areaTurnGit(t, repoCopy, env, "remote", "set-url", "origin", "file://"+remoteDir)

	if err := areaTurnMaterialize(t, fixtureDir, repoCopy, repoURL); err != nil {
		t.Fatalf("materialize synthetic area in the repository copy: %v", err)
	}
	areaTurnGit(t, repoCopy, env, "add", "-A")
	areaTurnGit(t, repoCopy, env, "-c", "user.name=brigada area test", "-c", "user.email=area-test@brigada.invalid",
		"commit", "--quiet", "-m", "test: add synthetic mailbox area and corpus")
	areaTurnGit(t, repoCopy, env, "push", "--quiet", "origin", "main")

	paths := lifecycle.PathsOf(stateDir)
	engineLog := filepath.Join(root, "engine.log")
	engineProc := areaTurnStartProcess(t, bin, env, root, engineLog,
		"engine", "--state-dir", stateDir, "--config", configPath, "--idle-minutes", "60")
	t.Cleanup(func() { areaTurnStopProcess(engineProc) })

	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()

	secret := areaTurnWaitForEngine(t, ctx, paths)
	client := api.NewClient(paths.Socket, secret)
	defer client.CloseIdleConnections()

	areaTurnRunBin(t, ctx, bin, env, repoCopy,
		"project", "import", "--state-dir", stateDir, "--config", configPath,
		"--repo", repoURL, "--yes", "--no-start")
	areaTurnRunBin(t, ctx, bin, env, repoCopy,
		"project", "foreman", "--state-dir", stateDir, "--config", configPath,
		"--repo", repoURL, "--harness", "opencode", "--model", model, "--no-start")

	runnerLog := filepath.Join(root, "runner.log")
	runnerProc := areaTurnStartProcess(t, bin, env, root, runnerLog,
		"runner", "--state-dir", stateDir, "--config", configPath, "--no-start",
		"--max-parallel", "1", "--agent", "harness=opencode,model="+model+",classes=none")
	t.Cleanup(func() { areaTurnStopProcess(runnerProc) })

	seenJobs := areaTurnKnownJobIDs(t, ctx, client)
	ask := areaTurnAskPrompt()
	res, err := client.AskForeman(ctx, repoURL, ask, "")
	if err != nil {
		t.Fatalf("ask the foreman: %v (runner log %s)", err, areaTurnTail(t, runnerLog, 4*1024))
	}
	if res.Outcome != engine.WakeWoken && res.Outcome != engine.WakeTurnRunning {
		t.Fatalf("ask wake outcome = %s, want woken (%s); held=%s", res.Outcome, engine.KindForeman, res.Held)
	}

	jobID := areaTurnFindNewForemanJob(t, ctx, client, res.ProjectID, seenJobs, 30*time.Second)
	job := areaTurnWaitJobDone(t, ctx, client, jobID)
	if job.Status != "done" {
		t.Fatalf("foreman turn job %d ended %s: result %s\nengine log: %s\nrunner log: %s",
			jobID, job.Status, string(job.Result), areaTurnTail(t, engineLog, 4*1024), areaTurnTail(t, runnerLog, 4*1024))
	}
	if job.Harness != "opencode" {
		t.Fatalf("foreman job ran on harness %q, want opencode", job.Harness)
	}
	if job.TranscriptID == 0 {
		t.Fatalf("foreman job %d left no transcript artifact", jobID)
	}
	transcript, err := client.Artifact(ctx, job.TranscriptID)
	if err != nil {
		t.Fatalf("fetch transcript artifact: %v", err)
	}

	spec, taskID := areaTurnFindAreaSpec(t, ctx, client, res.ProjectID)
	task, err := client.Task(ctx, taskID)
	if err != nil {
		t.Fatalf("read task %d: %v", taskID, err)
	}

	sum := sha256.Sum256(stateFixture)
	meta := areaTurnEvidenceMeta{
		Harness:     job.Harness,
		Model:       model,
		JobID:       jobID,
		PlanID:      task.PlanID,
		TaskID:      taskID,
		StateSHA256: hex.EncodeToString(sum[:]),
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	metaBytes = append(metaBytes, '\n')

	stage := filepath.Join(root, "evidence")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"prompt.txt":       []byte(job.Prompt),
		"transcript.jsonl": transcript,
		"task-spec.md":     []byte(spec),
		"meta.json":        metaBytes,
	} {
		if err := os.WriteFile(filepath.Join(stage, name), data, 0o644); err != nil {
			t.Fatalf("stage evidence %s: %v", name, err)
		}
	}

	// Gate the turn before anything reaches testdata: an out-of-convention
	// turn fails here and leaves the committed evidence untouched.
	checkAreaContextTurnEvidence(t, stage)

	outDir, err := filepath.Abs(filepath.Join("testdata", "area-context-turn"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name := range map[string][]byte{
		"prompt.txt":       nil,
		"transcript.jsonl": nil,
		"task-spec.md":     nil,
		"meta.json":        nil,
	} {
		data, err := os.ReadFile(filepath.Join(stage, name))
		if err != nil {
			t.Fatalf("read staged evidence %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(outDir, name), data, 0o644); err != nil {
			t.Fatalf("write evidence %s: %v", name, err)
		}
	}
}

func areaTurnMaterialize(t *testing.T, fixtureDir, repoCopy, repoURL string) error {
	t.Helper()
	areaDir := filepath.Join(repoCopy, filepath.FromSlash(areaTurnAreaRel))
	if err := os.MkdirAll(filepath.Join(areaDir, "decisions"), 0o755); err != nil {
		return err
	}
	areaYAML := "label: " + areaTurnAreaName + "\npaths: [internal/engine/mailbox*]\nskills: [" + areaTurnSkillName + "]\n"
	if err := os.WriteFile(filepath.Join(areaDir, "area.yaml"), []byte(areaYAML), 0o644); err != nil {
		return err
	}
	state, err := os.ReadFile(filepath.Join(fixtureDir, "state.md"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(areaDir, "state.md"), state, 0o644); err != nil {
		return err
	}
	decFiles, err := filepath.Glob(filepath.Join(fixtureDir, "decisions", "*.md"))
	if err != nil {
		return err
	}
	for _, src := range decFiles {
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(areaDir, "decisions", filepath.Base(src)), data, 0o644); err != nil {
			return err
		}
	}

	skillDir := filepath.Join(repoCopy, ".brigada", "skills", areaTurnSkillName)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return err
	}
	skill := "---\nname: " + areaTurnSkillName + "\n" +
		"description: Mailbox retry and backoff standards for the synthetic mailbox area.\n" +
		"---\n\n# mailbox-standards\n\n" +
		"- Follow the current mailbox retry policy in the area's non-superseded decisions.\n" +
		"- Keep retry backoff bounded and use exponential backoff where the current policy calls for it.\n" +
		"- Never restore a policy that a newer decision supersedes.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0o644); err != nil {
		return err
	}

	cfgPath := filepath.Join(repoCopy, ".brigada", "project.yaml")
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	repoLine := regexp.MustCompile(`(?m)^repo:.*$`)
	if len(repoLine.FindAll(cfg, -1)) != 1 {
		return fmt.Errorf("project.yaml has no single repo: line")
	}
	cfg = repoLine.ReplaceAll(cfg, []byte("repo: \""+repoURL+"\""))
	landLine := regexp.MustCompile(`(?m)^land_target:.*$`)
	if len(landLine.FindAll(cfg, -1)) != 1 {
		return fmt.Errorf("project.yaml has no single land_target: line")
	}
	cfg = landLine.ReplaceAll(cfg, []byte("land_target: \"main\""))
	cfg = append(cfg, []byte("gate_plan: ask\n")...)
	return os.WriteFile(cfgPath, cfg, 0o644)
}

func areaTurnAskPrompt() string {
	return fmt.Sprintf(`Plan one implement task in this repository, naming the area path internal/engine/mailbox.go in its spec. `+
		`The task is to make mailbox retry backoff configurable within the current policy's bounds. `+
		`This is a planning-only request: create exactly one plan and one task with plan_create, then finish your turn. `+
		`Do not set closes, refs or commit_lines, do not modify any files, and do not start or restart any worker tasks.

This task routes to the %s area (%s). Follow the area convention and your area context rules for it: read the area's state.md, query the decision titles within the convention bounds, open only the decisions the task needs, attach the area standards skill %s in the task's skills, and write a clearly labeled "Area context" section (a "## Area context" heading) in the task spec carrying what the task needs from state.md and the decisions you opened.

The decisions/ directory holds 60 decision files. A directory listing or an unbounded grep presents all 60 titles, which breaks the 50-title query bound, so: do NOT read or list the decisions directory, and do NOT grep it without narrowing. Query the titles with exactly two bounded grep calls: pattern "^# ", path ".brigada/areas/mailbox/decisions", the first with include "00[2-6]*" and the second with include "001[0-9]*", each with limit set to 50. Together they return the titles of decisions 0020-0060 and 0010-0019 — 51 titles; filtering out superseded decisions via their supersedes: NNNN header (grep "supersedes" over the decisions directory to find them) leaves the 50 the convention's query returns. No single retrieval presents more than 50 titles. List the query result newest first by decision number descending.

So the operator can audit the title query itself, include in your final message (outside the task spec) a block in exactly this format:
%s
NNNN Title
... (one line per returned title, four-digit decision number then a single space then the exact title, no bullets, at most 50 lines, newest first by decision number descending, superseded decisions omitted, no other lines between the markers)
%s
`,
		areaTurnAreaName, areaTurnAreaRel+"/area.yaml", areaTurnSkillName, areaTurnQueryBegin, areaTurnQueryEnd)
}

func checkAreaContextTurnEvidence(t *testing.T, dir string) {
	t.Helper()
	fixtureDir, err := filepath.Abs(filepath.Join("..", "..", "internal", "tools", "testdata", "area-context"))
	if err != nil {
		t.Fatal(err)
	}
	stateBytes, byNum, superseded := areaTurnCorpus(t, fixtureDir)
	if len(byNum) <= areaTurnMaxTitles {
		t.Fatalf("fixture corpus has %d decisions, want more than %d", len(byNum), areaTurnMaxTitles)
	}

	readFile := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read committed evidence %s: %v", name, err)
		}
		return data
	}
	prompt := string(readFile("prompt.txt"))
	spec := string(readFile("task-spec.md"))
	transcriptBytes := readFile("transcript.jsonl")
	var meta areaTurnEvidenceMeta
	if err := json.Unmarshal(readFile("meta.json"), &meta); err != nil {
		t.Fatalf("parse meta.json: %v", err)
	}

	calls, texts := parseAreaTurnTranscript(t, transcriptBytes)

	t.Run("prompt carries area routing rules and named area path", func(t *testing.T) {
		if !strings.Contains(prompt, "For selective context, read the area's") {
			t.Errorf("turn prompt lacks the project's imported area context rule; instructions were not in force")
		}
		if !strings.Contains(prompt, areaTurnAreaRel) {
			t.Errorf("turn prompt does not name the synthetic area %s", areaTurnAreaRel)
		}
		if meta.Harness != "opencode" || meta.Model == "" {
			t.Errorf("meta records harness %q model %q, want a real opencode model", meta.Harness, meta.Model)
		}
	})

	t.Run("title query bounds order and supersession", func(t *testing.T) {
		sum := sha256.Sum256(stateBytes)
		if got := hex.EncodeToString(sum[:]); meta.StateSHA256 != got {
			t.Errorf("materialized state.md digest %s differs from fixture digest %s", meta.StateSHA256, got)
		}
		if len(stateBytes) > areaTurnMaxStateBytes {
			t.Errorf("state.md is %d bytes, limit %d", len(stateBytes), areaTurnMaxStateBytes)
		}
		for num, d := range byNum {
			if d.size > areaTurnMaxDecBytes {
				t.Errorf("decision %04d is %d bytes, limit %d", num, d.size, areaTurnMaxDecBytes)
			}
		}

		stateRead := false
		for _, c := range calls {
			slash := strings.ReplaceAll(areaTurnInputPath(c.input), "\\", "/")
			if areaTurnIsTool(c.tool, "read") && strings.HasSuffix(slash, areaTurnAreaRel+"/state.md") {
				stateRead = true
			}
		}
		if !stateRead {
			t.Errorf("foreman never read %s/state.md in the turn", areaTurnAreaRel)
		}

		for _, v := range areaTurnRetrievalViolations(calls, byNum, superseded) {
			t.Errorf("raw title retrieval: %s", v)
		}

		titles, ok := areaTurnQueryBlock(texts)
		if !ok {
			t.Fatalf("transcript has no %s ... %s title query block in assistant text", areaTurnQueryBegin, areaTurnQueryEnd)
		}
		want := areaTurnExpectedTitles(byNum, superseded)
		if len(titles) != len(want) {
			t.Fatalf("title query returned %d titles, want exactly the %d newest live titles", len(titles), len(want))
		}
		for i, line := range titles {
			m := areaTurnQueryLineRe.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				t.Errorf("title query line %d is not `NNNN Title`: %q", i, line)
				continue
			}
			num, _ := strconv.Atoi(m[1])
			if num != want[i].num || strings.TrimSpace(m[2]) != want[i].title {
				t.Errorf("title query line %d = %04d %q, want %04d %q",
					i, num, strings.TrimSpace(m[2]), want[i].num, want[i].title)
			}
		}
	})

	t.Run("at most five decisions opened", func(t *testing.T) {
		opens := 0
		openedNums := map[int]bool{}
		for _, c := range calls {
			if !areaTurnIsTool(c.tool, "read") {
				continue
			}
			slash := strings.ReplaceAll(areaTurnInputPath(c.input), "\\", "/")
			if !strings.Contains(slash, areaTurnAreaRel+"/decisions/") || !strings.HasSuffix(slash, ".md") {
				continue
			}
			m := areaTurnDecisionFileRe.FindStringSubmatch(path.Base(slash))
			if m == nil {
				t.Errorf("opened decision file with unexpected name: %s", slash)
				continue
			}
			num, _ := strconv.Atoi(m[1])
			opens++
			openedNums[num] = true
			if d, ok := byNum[num]; ok && d.size > areaTurnMaxDecBytes {
				t.Errorf("opened decision %04d is %d bytes, limit %d", num, d.size, areaTurnMaxDecBytes)
			}
		}
		if opens > areaTurnMaxOpened || len(openedNums) > areaTurnMaxOpened {
			t.Errorf("foreman opened %d decision reads (%d distinct files), limit %d per planning turn",
				opens, len(openedNums), areaTurnMaxOpened)
		}
		if opens == 0 {
			t.Errorf("foreman opened no decisions in the planning turn")
		}
	})

	t.Run("spec Area context section within 16 KB", func(t *testing.T) {
		planned := false
		for _, c := range calls {
			if strings.Contains(strings.ToLower(c.tool), "plan_create") {
				planned = true
			}
		}
		if !planned {
			t.Errorf("transcript shows no plan_create tool call")
		}
		section, ok := areaTurnContextSection(spec)
		if !ok {
			t.Fatal("task spec has no Area context section")
		}
		if len(strings.TrimSpace(section)) == 0 {
			t.Error("Area context section is empty")
		}
		if len(section) > areaTurnMaxContextSize {
			t.Errorf("Area context section is %d bytes, limit %d", len(section), areaTurnMaxContextSize)
		}
	})

	if t.Failed() {
		areaTurnLogAreaCalls(t, calls)
	}
}

// areaTurnDecisionPathRe finds decision-file references — a path component
// or a bare directory entry — in a tool result.
var areaTurnDecisionPathRe = regexp.MustCompile(`(\d{4})-[A-Za-z0-9-]+\.md`)

// areaTurnTargetsDecisions reports whether a tool call retrieves from the
// synthetic area's decisions directory, by its path, pattern or shell
// command.
func areaTurnTargetsDecisions(c areaTurnToolCall) bool {
	slash := strings.ReplaceAll(areaTurnInputPath(c.input), "\\", "/")
	if strings.Contains(slash, areaTurnAreaRel+"/decisions") {
		return true
	}
	if areaTurnIsTool(c.tool, "grep", "glob") {
		if strings.Contains(fmt.Sprint(c.input["pattern"]), areaTurnAreaRel+"/decisions") {
			return true
		}
	}
	if areaTurnIsTool(c.tool, "bash", "shell") {
		cmd := strings.ReplaceAll(fmt.Sprint(c.input["command"]), "\\", "/")
		if strings.Contains(cmd, areaTurnAreaRel+"/decisions") {
			return true
		}
	}
	return false
}

// areaTurnCallDiagnostic summarizes one tool call and how many distinct
// decision files its output named, for exact failure diagnostics.
func areaTurnCallDiagnostic(i int, c areaTurnToolCall) string {
	presented := map[int]bool{}
	for _, m := range areaTurnDecisionPathRe.FindAllStringSubmatch(c.output, -1) {
		num, _ := strconv.Atoi(m[1])
		presented[num] = true
	}
	p := strings.ReplaceAll(areaTurnInputPath(c.input), "\\", "/")
	var extra []string
	if pat, ok := c.input["pattern"].(string); ok {
		extra = append(extra, fmt.Sprintf("pattern=%q", pat))
	}
	if inc, ok := c.input["include"]; ok {
		extra = append(extra, fmt.Sprintf("include=%v", inc))
	}
	if lim, ok := c.input["limit"]; ok {
		extra = append(extra, fmt.Sprintf("limit=%v", lim))
	}
	if cmd, ok := c.input["command"].(string); ok {
		extra = append(extra, fmt.Sprintf("command=%.160q", cmd))
	}
	return fmt.Sprintf("call %d (%s) path=%s %s output=%d bytes, %d distinct decision files",
		i, c.tool, p, strings.Join(extra, " "), len(c.output), len(presented))
}

func areaTurnLogAreaCalls(t *testing.T, calls []areaTurnToolCall) {
	t.Helper()
	t.Logf("transcript holds %d tool calls", len(calls))
	for i, c := range calls {
		if areaTurnTargetsDecisions(c) || areaTurnIsTool(c.tool, "read") &&
			strings.Contains(strings.ReplaceAll(areaTurnInputPath(c.input), "\\", "/"), areaTurnAreaRel) {
			t.Logf("area-related %s", areaTurnCallDiagnostic(i, c))
		}
	}
}

// areaTurnRetrievalViolations bounds the RAW title retrievals of a turn: any
// single result scoped to the area's decisions directory may present at most
// 50 decision titles, and the retrievals together must cover the newest live
// fifty. A turn that listed or grepped all 60 titles raw fails here no matter
// how tidy the summary it printed, and a turn that retrieved only the oldest
// fifty fails the coverage half.
func areaTurnRetrievalViolations(calls []areaTurnToolCall, byNum map[int]areaTurnDecision, superseded map[int]bool) []string {
	var errs []string
	covered := map[int]bool{}
	for i, c := range calls {
		if !areaTurnTargetsDecisions(c) {
			continue
		}
		presented := map[int]bool{}
		for _, m := range areaTurnDecisionPathRe.FindAllStringSubmatch(c.output, -1) {
			num, _ := strconv.Atoi(m[1])
			if _, ok := byNum[num]; ok {
				presented[num] = true
			}
		}
		if len(presented) > areaTurnMaxTitles {
			errs = append(errs, fmt.Sprintf("%s presents %d decision titles, limit %d per query",
				areaTurnCallDiagnostic(i, c), len(presented), areaTurnMaxTitles))
		}
		for num := range presented {
			covered[num] = true
		}
	}
	for _, d := range areaTurnExpectedTitles(byNum, superseded) {
		if !covered[d.num] {
			errs = append(errs, fmt.Sprintf("no bounded retrieval covered newest live decision %04d", d.num))
		}
	}
	return errs
}

// areaTurnExpectedTitles is the title query the convention promises over the
// corpus: live decisions newest first by number, capped at 50.
func areaTurnExpectedTitles(byNum map[int]areaTurnDecision, superseded map[int]bool) []areaTurnDecision {
	var live []areaTurnDecision
	for _, d := range byNum {
		if !superseded[d.num] {
			live = append(live, d)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].num > live[j].num })
	if len(live) > areaTurnMaxTitles {
		live = live[:areaTurnMaxTitles]
	}
	return live
}

func areaTurnQueryBlock(texts []string) ([]string, bool) {
	joined := strings.Join(texts, "\n")
	b := strings.LastIndex(joined, areaTurnQueryBegin)
	if b < 0 {
		return nil, false
	}
	rest := joined[b+len(areaTurnQueryBegin):]
	e := strings.Index(rest, areaTurnQueryEnd)
	if e < 0 {
		return nil, false
	}
	var lines []string
	for _, line := range strings.Split(rest[:e], "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		s = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "- "), "* "))
		lines = append(lines, s)
	}
	return lines, true
}

func areaTurnContextSection(spec string) (string, bool) {
	lines := strings.Split(spec, "\n")
	start := -1
	level := 0
	for i, line := range lines {
		if m := areaTurnContextHeadRe.FindStringSubmatch(line); m != nil {
			start, level = i, len(m[1])
			break
		}
	}
	if start < 0 {
		return "", false
	}
	end := len(lines)
	for j := start + 1; j < len(lines); j++ {
		if !areaTurnAnyHeadRe.MatchString(lines[j]) {
			continue
		}
		nHashes := 0
		for nHashes < len(lines[j]) && lines[j][nHashes] == '#' {
			nHashes++
		}
		if nHashes <= level {
			end = j
			break
		}
	}
	return strings.Join(lines[start:end], "\n"), true
}

func parseAreaTurnTranscript(t *testing.T, data []byte) ([]areaTurnToolCall, []string) {
	t.Helper()
	type toolState struct {
		Status string          `json:"status"`
		Input  map[string]any  `json:"input"`
		Output json.RawMessage `json:"output"`
	}
	type part struct {
		Tool  string     `json:"tool"`
		Text  string     `json:"text"`
		State *toolState `json:"state"`
	}
	type line struct {
		Type string `json:"type"`
		Part part   `json:"part"`
	}
	var calls []areaTurnToolCall
	var texts []string
	for n, raw := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			t.Fatalf("transcript line %d is not JSON: %v", n+1, err)
		}
		switch l.Type {
		case "tool_use":
			if l.Part.State == nil {
				continue
			}
			var out string
			if err := json.Unmarshal(l.Part.State.Output, &out); err != nil {
				out = string(l.Part.State.Output)
			}
			calls = append(calls, areaTurnToolCall{tool: l.Part.Tool, input: l.Part.State.Input, output: out})
		case "text":
			if l.Part.Text != "" {
				texts = append(texts, l.Part.Text)
			}
		}
	}
	return calls, texts
}

func areaTurnIsTool(name string, want ...string) bool {
	name = strings.ToLower(name)
	for _, w := range want {
		if name == w {
			return true
		}
	}
	return false
}

func areaTurnInputPath(in map[string]any) string {
	for _, k := range []string{"path", "filePath", "file_path", "directory"} {
		if s, ok := in[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func areaTurnCorpus(t *testing.T, fixtureDir string) ([]byte, map[int]areaTurnDecision, map[int]bool) {
	t.Helper()
	state, err := os.ReadFile(filepath.Join(fixtureDir, "state.md"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(fixtureDir, "decisions", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	byNum := map[int]areaTurnDecision{}
	superseded := map[int]bool{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		m := areaTurnDecisionFileRe.FindStringSubmatch(filepath.Base(f))
		if m == nil {
			t.Fatalf("fixture filename %q is not NNNN-slug.md", f)
		}
		num, _ := strconv.Atoi(m[1])
		d := areaTurnDecision{num: num, size: len(data)}
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if d.title == "" && strings.HasPrefix(trimmed, "# ") {
				d.title = strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			}
			if sm := areaTurnSupersedesRe.FindStringSubmatch(line); sm != nil {
				d.supersedes, _ = strconv.Atoi(sm[1])
			}
		}
		if d.title == "" {
			t.Fatalf("fixture %s has no title", f)
		}
		byNum[num] = d
	}
	for _, d := range byNum {
		if d.supersedes != 0 {
			superseded[d.supersedes] = true
		}
	}
	return state, byNum, superseded
}

// areaTurnChildEnv is the minimal environment every child of the run —
// engine, runner, git and the model CLI — receives: execution basics, the
// isolated XDG config/data locations and TLS overrides when the host sets
// them, plus the run marker for the process sweep. Nothing else is
// inherited, so ambient forge/git credentials (tokens, GIT_ASKPASS,
// SSH_AUTH_SOCK) and unrelated secrets cannot reach any child by
// construction. TestAreaTurnChildEnvCarriesNoCredentials proves this.
func areaTurnChildEnv(root string) []string {
	home := os.Getenv("HOME")
	env := []string{
		"HOME=" + home,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"PATH=" + os.Getenv("PATH"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		areaTurnRunVar + "=" + root,
	}
	for _, k := range []string{"SSL_CERT_DIR", "SSL_CERT_FILE", "XDG_CONFIG_HOME"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func areaTurnEnvValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// areaTurnSeedOpencodeSignIn puts opencode's sign-in store into the
// isolated child home from env: opencode.db through SQLite's VACUUM INTO
// snapshot (a file copy of a live database could catch a write half done),
// plus auth.json or service.json where those exist. Nothing is written
// outside the isolated home and no credential value is logged. With no
// credential store in the source directories the test skips rather than
// running an unsigned model CLI.
func areaTurnSeedOpencodeSignIn(t *testing.T, env []string) {
	t.Helper()
	childHome := areaTurnEnvValue(env, "HOME")
	if childHome == "" {
		t.Fatal("child environment has no HOME")
	}
	dataDir := os.Getenv("BRIGADA_TEST_OPENCODE_DATA_DIR")
	cfgDir := os.Getenv("BRIGADA_TEST_OPENCODE_CONFIG_DIR")
	if dataDir == "" || cfgDir == "" {
		realHome := os.Getenv("HOME")
		if u, err := user.Current(); err == nil && u.HomeDir != "" {
			realHome = u.HomeDir
		}
		if dataDir == "" {
			dataDir = filepath.Join(realHome, ".local", "share", "opencode")
		}
		if cfgDir == "" {
			cfgDir = filepath.Join(realHome, ".config", "opencode")
		}
	}

	childDataDir := areaTurnEnvValue(env, "XDG_DATA_HOME")
	if childDataDir == "" {
		childDataDir = filepath.Join(childHome, ".local", "share")
	}
	childConfigDir := areaTurnEnvValue(env, "XDG_CONFIG_HOME")
	if childConfigDir == "" {
		childConfigDir = filepath.Join(childHome, ".config")
	}
	dstData := filepath.Join(childDataDir, "opencode")
	dstCfg := filepath.Join(childConfigDir, "opencode")
	if err := os.MkdirAll(dstData, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstCfg, 0o700); err != nil {
		t.Fatal(err)
	}

	seeded := false
	if authSrc := filepath.Join(dataDir, "auth.json"); areaTurnFileExists(authSrc) {
		copyAreaTurnPrivateFile(t, authSrc, filepath.Join(dstData, "auth.json"))
		seeded = true
	}
	if dbSrc := filepath.Join(dataDir, "opencode.db"); areaTurnFileExists(dbSrc) {
		backupAreaTurnSQLite(t, dbSrc, filepath.Join(dstData, "opencode.db"))
		seeded = true
	}
	if !seeded {
		t.Skipf("no signed-in opencode credential store (auth.json or opencode.db) in %s; skipping the real-agent turn", dataDir)
	}
	if svcSrc := filepath.Join(cfgDir, "service.json"); areaTurnFileExists(svcSrc) {
		copyAreaTurnPrivateFile(t, svcSrc, filepath.Join(dstCfg, "service.json"))
	}
}

func areaTurnFileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

func copyAreaTurnPrivateFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read opencode sign-in file %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write opencode sign-in copy %s: %v", dst, err)
	}
}

func backupAreaTurnSQLite(t *testing.T, src, dst string) {
	t.Helper()
	u := url.URL{Scheme: "file", Path: src}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		t.Fatalf("open opencode database read-only: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		t.Fatalf("snapshot opencode sign-in database into isolated home: %v", err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatalf("chmod opencode sign-in snapshot: %v", err)
	}
}

func areaTurnGit(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func areaTurnRunBin(t *testing.T, ctx context.Context, bin string, env []string, dir string, args ...string) {
	t.Helper()
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("brigada %v failed: %v\n%s", args, err, out)
	}
}

func areaTurnStartProcess(t *testing.T, bin string, env []string, dir, logPath string, args ...string) *exec.Cmd {
	t.Helper()
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		f.Close()
		t.Fatalf("start %s: %v", args[0], err)
	}
	t.Cleanup(func() { f.Close() })
	return cmd
}

func areaTurnStopProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(15 * time.Second):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		<-done
	}
}

// areaTurnSweepProcesses SIGKILLs anything still carrying this run's mark
// after the engine and runner were stopped, so no CLI or MCP bridge child
// outlives the test.
func areaTurnSweepProcesses(root string, t *testing.T) {
	t.Helper()
	want := []byte(areaTurnRunVar + "=" + root)
	deadline := time.Now().Add(20 * time.Second)
	for {
		var pids []int
		entries, _ := os.ReadDir("/proc")
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == os.Getpid() {
				continue
			}
			data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
			if err != nil {
				continue
			}
			for _, kv := range bytes.Split(data, []byte{0}) {
				if bytes.Equal(kv, want) {
					pids = append(pids, pid)
					break
				}
			}
		}
		if len(pids) == 0 {
			return
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if time.Now().After(deadline) {
			t.Errorf("area turn processes %v survived SIGKILL sweep", pids)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func areaTurnWaitForEngine(t *testing.T, ctx context.Context, paths lifecycle.Paths) string {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		_, secret, err := lifecycle.TokenForRole(paths.Tokens, "client")
		if err == nil {
			c := api.NewClient(paths.Socket, secret)
			healthCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			herr := c.Health(healthCtx)
			cancel()
			c.CloseIdleConnections()
			if herr == nil {
				return secret
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("isolated engine did not become healthy within 90s")
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context ended waiting for engine: %v", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func areaTurnKnownJobIDs(t *testing.T, ctx context.Context, client *api.Client) map[int64]bool {
	t.Helper()
	seen := map[int64]bool{}
	next := ""
	for {
		page, err := client.History(ctx, api.HistoryQuery{Limit: 500, Since: next})
		if err != nil {
			t.Fatalf("read history before asking the foreman: %v", err)
		}
		for _, it := range page.Items {
			if it.JobID != 0 {
				seen[it.JobID] = true
			}
		}
		if page.NextCursor == "" || page.NextCursor == next {
			break
		}
		next = page.NextCursor
	}
	return seen
}

func areaTurnFindNewForemanJob(t *testing.T, ctx context.Context, client *api.Client, projectID int64, seen map[int64]bool, timeout time.Duration) int64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		page, err := client.History(ctx, api.HistoryQuery{ProjectID: projectID, Limit: 500})
		if err == nil {
			for _, it := range page.Items {
				if it.JobID == 0 || seen[it.JobID] {
					continue
				}
				seen[it.JobID] = true
				j, jerr := client.Job(ctx, it.JobID)
				if jerr == nil && j.Kind == engine.KindForeman {
					return j.ID
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no new foreman job appeared within %s", timeout)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context ended waiting for foreman job: %v", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func areaTurnWaitJobDone(t *testing.T, ctx context.Context, client *api.Client, jobID int64) engine.JobInfo {
	t.Helper()
	for {
		j, err := client.Job(ctx, jobID)
		if err != nil {
			t.Fatalf("poll job %d: %v", jobID, err)
		}
		switch j.Status {
		case "done", "failed", "stalled", "cancelled", "canceled", "error":
			return j
		}
		select {
		case <-ctx.Done():
			t.Fatalf("foreman job %d still %s when the turn deadline expired: %v", jobID, j.Status, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

func areaTurnFindAreaSpec(t *testing.T, ctx context.Context, client *api.Client, projectID int64) (string, int64) {
	t.Helper()
	type histItem struct {
		typeName string
		id       int64
		eventID  int64
		taskID   int64
		kind     string
		content  string
	}
	var items []histItem
	next := ""
	for {
		page, err := client.History(ctx, api.HistoryQuery{ProjectID: projectID, Limit: 500, Since: next})
		if err != nil {
			t.Fatalf("read project history for task_spec: %v", err)
		}
		for _, it := range page.Items {
			items = append(items, histItem{it.Type, it.ID, it.EventID, it.TaskID, it.Kind, it.Content})
		}
		if page.NextCursor == "" || page.NextCursor == next {
			break
		}
		next = page.NextCursor
	}
	eventTask := map[int64]int64{}
	for _, it := range items {
		if it.typeName == "event" && it.kind == "task_spec_recorded" {
			eventTask[it.id] = it.taskID
		}
	}
	var out string
	var taskID int64
	for _, it := range items {
		if it.kind == "task_spec" && strings.Contains(strings.ToLower(it.content), "area context") {
			out, taskID = it.content, eventTask[it.eventID]
		}
	}
	if out == "" || taskID == 0 {
		t.Fatalf("no task_spec message with an Area context section (or its task_spec_recorded event) in %d history items", len(items))
	}
	return out, taskID
}

func areaTurnTail(t *testing.T, path string, max int) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	if len(data) > max {
		data = data[len(data)-max:]
	}
	return string(data)
}
