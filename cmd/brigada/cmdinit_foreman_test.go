package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

func initForemanProjectID(t *testing.T, state, origin string) int64 {
	t.Helper()
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var id int64
	if err := st.View(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT id FROM projects WHERE repo_url = ?`, origin).Scan(&id)
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func initForemanRowHasCurrent(out, rowModel string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, rowModel) && strings.HasSuffix(line, "current") {
			return true
		}
	}
	return false
}

func initForemanRunnerCleanup(t *testing.T, state string) {
	t.Helper()
	t.Cleanup(func() {
		if rec, running, _ := runnerstate.Running(filepath.Join(state, "runner")); running {
			_ = syscall.Kill(rec.PID, syscall.SIGTERM)
		}
	})
}

func initForemanClient(t *testing.T, state string) *api.Client {
	t.Helper()
	_, token, err := lifecycle.TokenForRole(lifecycle.PathsOf(state).Tokens, "client")
	if err != nil {
		t.Fatal(err)
	}
	client := api.NewClient(lifecycle.PathsOf(state).Socket, token)
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func initForemanSet(t *testing.T, ctx context.Context, client *api.Client, repo, harness, model, effort string) {
	t.Helper()
	if _, err := client.WithDefaultBranch("main").SetProjectForeman(ctx, repo, harness, model, effort); err != nil {
		t.Fatal(err)
	}
}

func initForemanSeedSession(t *testing.T, state string, projectID int64, sessionID string) {
	t.Helper()
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Format(engine.TimeLayout)
	if err := st.Update(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, ?, 'active', ?)
			ON CONFLICT(key) DO UPDATE SET harness_session_id = excluded.harness_session_id, state = 'active'`,
			fmt.Sprintf("foreman:%d", projectID), sessionID, now); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE projects SET foreman_session_gen = 3 WHERE id = ?`, projectID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func initForemanSession(t *testing.T, state string, projectID int64) (gen int64, sessionID string) {
	t.Helper()
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var nullSession sql.NullString
	if err := st.View(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRow(`SELECT foreman_session_gen FROM projects WHERE id = ?`, projectID).Scan(&gen); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT harness_session_id FROM sessions WHERE key = ?`, fmt.Sprintf("foreman:%d", projectID)).Scan(&nullSession)
	}); err != nil {
		t.Fatal(err)
	}
	return gen, nullSession.String
}

func initForemanSecondRepo(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", origin},
		{"config", "user.name", "init test"},
		{"config", "user.email", "init-test@example.invalid"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

func TestInitRerunAfterForemanSwitchKeepsProjectForemanAndSession(t *testing.T) {
	binary := testsupport.BuildBrigada(t)
	oldBinary := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = oldBinary })
	state := testsupport.ShortStateDir(t)
	initApplyCleanup(t, state)
	ctx := context.Background()
	if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{
		Socket: lifecycle.PathsOf(state).Socket, StateDir: state, Binary: binary,
	}); err != nil {
		t.Fatal(err)
	}
	importRepo(t)
	initPushURL(t)
	fakeInitPATH(t, "claude", "codex")
	config := writeInitUserConfig(t, "caps.global = 4\ncaps.account.claude = 3\ncaps.account.codex = 2\n")
	code, out, errOut := initDo(t, state, "", "--yes",
		"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 {
		t.Fatalf("first init = %d\n%s\n%s", code, out, errOut)
	}
	client := initForemanClient(t, state)
	origin := "example.invalid/imported"
	transport := "https://example.invalid/imported"
	projectID := initForemanProjectID(t, state, origin)
	initForemanSet(t, ctx, client, transport, "codex", "gpt-5", "high")
	initForemanSeedSession(t, state, projectID, "codex-session-1")
	beforeYAML := readInitFile(t, engine.ProjectConfigPath)
	beforeConfig := readInitFile(t, config)

	code, out, errOut = initDo(t, state, "\n\n\ny\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 || errOut != "" {
		t.Fatalf("rerun = %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(strings.Join(strings.Fields(out), " "), "No files are written and no runner is started until you confirm at the end;") {
		t.Errorf("repeated setup intro sentence missing:\n%s", out)
	}
	if !initForemanRowHasCurrent(out, "5  codex/gpt-5") || !strings.Contains(out, "Pick 1-5, or type harness/model [5]:") {
		t.Errorf("project's foreman not selected and marked current:\n%s", out)
	}
	got, err := client.ProjectForeman(ctx, origin)
	if err != nil || got.Harness != "codex" || got.Model != "gpt-5" || got.Effort != "high" {
		t.Fatalf("project foreman changed: %+v, %v", got, err)
	}
	gen, sessionID := initForemanSession(t, state, projectID)
	if gen != 3 || sessionID != "codex-session-1" {
		t.Fatalf("foreman session changed: gen=%d session=%q", gen, sessionID)
	}
	if readInitFile(t, engine.ProjectConfigPath) != beforeYAML || readInitFile(t, config) != beforeConfig {
		t.Fatal("rerun with Enter changed project.yaml or the config file")
	}
}

func TestInitTwoProjectRepeatedInitEndToEnd(t *testing.T) {
	binary := testsupport.BuildBrigada(t)
	oldBinary := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = oldBinary })
	state := testsupport.ShortStateDir(t)
	initApplyCleanup(t, state)
	ctx := context.Background()
	if err := lifecycle.EnsureEngine(ctx, lifecycle.StartOptions{
		Socket: lifecycle.PathsOf(state).Socket, StateDir: state, Binary: binary,
	}); err != nil {
		t.Fatal(err)
	}
	importRepo(t)
	repoA, _ := os.Getwd()
	initPushURL(t)
	fakeInitPATH(t, "claude", "codex")
	code, out, errOut := initDo(t, state, "", "--yes",
		"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 {
		t.Fatalf("init A = %d\n%s\n%s", code, out, errOut)
	}
	client := initForemanClient(t, state)
	projectA := initForemanProjectID(t, state, "example.invalid/imported")
	if code, out, errOut := runWithStdin(t, ctx, state, "",
		[]string{"project", "foreman", "--harness", "codex", "--model", "gpt-5", "--effort", "high"}); code != 0 {
		t.Fatalf("project foreman in A = %d\n%s\n%s", code, out, errOut)
	}
	initForemanSeedSession(t, state, projectA, "project-a-session")
	beforeA := readInitFile(t, engine.ProjectConfigPath)

	dirB := initForemanSecondRepo(t, "https://example.invalid/second.git")
	t.Chdir(dirB)
	code, out, errOut = initDo(t, state, "", "--yes",
		"--agent", "harness=claude,model=opus", "--agent", "harness=codex,model=gpt-5",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 {
		t.Fatalf("init B = %d\n%s\n%s", code, out, errOut)
	}
	if saved, err := runnerstate.LoadForeman(filepath.Join(state, "runner")); err != nil || saved != "claude/opus" {
		t.Fatalf("saved foreman after B = %q, %v", saved, err)
	}

	t.Chdir(repoA)
	code, out, errOut = initDo(t, state, "\n\n\ny\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 || errOut != "" {
		t.Fatalf("rerun A = %d\n%s\n%s", code, out, errOut)
	}
	if !initForemanRowHasCurrent(out, "5  codex/gpt-5") || !strings.Contains(out, "Pick 1-5, or type harness/model [5]:") {
		t.Fatalf("rerun A did not preselect A's foreman over B's saved choice:\n%s", out)
	}
	if got, err := client.ProjectForeman(ctx, "example.invalid/imported"); err != nil ||
		got.Harness != "codex" || got.Model != "gpt-5" || got.Effort != "high" {
		t.Fatalf("A's foreman changed: %+v %v", got, err)
	}
	if gen, sessionID := initForemanSession(t, state, projectA); gen != 3 || sessionID != "project-a-session" {
		t.Fatalf("A's session changed: gen=%d session=%q", gen, sessionID)
	}
	if readInitFile(t, engine.ProjectConfigPath) != beforeA {
		t.Fatal("rerun in A changed A's project.yaml")
	}
	if got, err := client.ProjectForeman(ctx, "example.invalid/second"); err != nil ||
		got.Harness != "claude" || got.Model != "opus" {
		t.Fatalf("B's foreman changed by A's rerun: %+v %v", got, err)
	}
}

func TestInitTwoReposEachSuggestOwnForeman(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	importRepo(t)
	repoA, _ := os.Getwd()
	initPushURL(t)
	fakeInitPATH(t, "claude", "codex")
	if err := runnerstate.SaveForeman(filepath.Join(state, "runner"), "claude/sonnet@medium"); err != nil {
		t.Fatal(err)
	}
	client := initForemanClient(t, state)
	initForemanSet(t, ctx, client, "https://example.invalid/imported", "claude", "opus", "high")

	dirB := initForemanSecondRepo(t, "https://example.invalid/other.git")
	initForemanSet(t, ctx, client, "https://example.invalid/other.git", "codex", "default", "")

	t.Chdir(repoA)
	code, out, errOut := initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
		t.Fatalf("repo A init = %d\n%s\n%s", code, out, errOut)
	}
	if !initForemanRowHasCurrent(out, "2  claude/opus") || !strings.Contains(out, "Pick 1-4, or type harness/model [2]:") ||
		!initForemanRowHasCurrent(out, "3  high") || !strings.Contains(out, "Pick 1-5 or type a level [3]:") {
		t.Fatalf("repo A did not preselect its own foreman and effort:\n%s", out)
	}

	t.Chdir(dirB)
	code, out, errOut = initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
		t.Fatalf("repo B init = %d\n%s\n%s", code, out, errOut)
	}
	if !initForemanRowHasCurrent(out, "codex/CLI default") || !strings.Contains(out, "Pick 1-4, or type harness/model [4]:") {
		t.Fatalf("repo B did not preselect its own foreman:\n%s", out)
	}
}

func TestInitNewRepoUsesSavedForemanWithoutCurrent(t *testing.T) {
	importRepo(t)
	fakeInitPATH(t, "claude", "codex")
	state := testsupport.ShortStateDir(t)
	if err := runnerstate.SaveForeman(filepath.Join(state, "runner"), "claude/opus@high"); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
		t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{
		"Nothing is written or started until you confirm at the end.",
		"Pick 1-4, or type harness/model [2]:",
		"Pick 1-5 or type a level [3]:",
		"Foreman: claude/opus, effort high",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasSuffix(line, "current") {
			t.Errorf("new project marked the saved choice current:\n%s", out)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "store.db")); !os.IsNotExist(err) {
		t.Fatalf("first setup started the engine early: %v", err)
	}
}

func TestInitProjectForemanNotCandidate(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	importRepo(t)
	fakeInitPATH(t, "claude", "codex")
	client := initForemanClient(t, state)
	initForemanSet(t, ctx, client, "https://example.invalid/imported", "opencode", "fixture/gpt-5", "high")
	if err := runnerstate.SaveForeman(filepath.Join(state, "runner"), "codex/default"); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
		t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	line := "The project's foreman (opencode/fixture/gpt-5@high) is not among the candidates; the choice below replaces it."
	flat := strings.Join(strings.Fields(out), " ")
	pos := strings.Index(flat, line)
	if pos < 0 || pos > strings.Index(flat, "Which model should the foreman run?") {
		t.Fatalf("missing replacement line before the question:\n%s", out)
	}
	if !strings.Contains(out, "Pick 1-4, or type harness/model [1]:") || strings.Contains(out, "current") {
		t.Fatalf("unexpected default or current tag:\n%s", out)
	}
}

func TestInitTypedProjectForemanGetsOwnRow(t *testing.T) {
	for _, apply := range []bool{false, true} {
		name := "menu"
		if apply {
			name = "enter applies"
		}
		t.Run(name, func(t *testing.T) {
			binary := testsupport.BuildBrigada(t)
			oldBinary := initBinary
			initBinary = binary
			t.Cleanup(func() { initBinary = oldBinary })
			ctx, state := startSettingsEngine(t)
			if apply {
				initForemanRunnerCleanup(t, state)
			}
			importRepo(t)
			initPushURL(t)
			fakeInitPATH(t, "claude", "codex")
			client := initForemanClient(t, state)
			origin := "example.invalid/imported"
			transport := "https://example.invalid/imported"
			initForemanSet(t, ctx, client, transport, "claude", "claude-typed-custom", "high")
			projectID := initForemanProjectID(t, state, origin)
			initForemanSeedSession(t, state, projectID, "typed-session")
			answer := "\n\n\n\nn\n"
			if apply {
				answer = "\n\n\n\ny\n"
			}
			code, out, errOut := initDo(t, state, answer, "--parallel", "4",
				"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
			if apply && (code != 0 || errOut != "") || !apply && (code != 1 || errOut != "") {
				t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
			}
			if !initForemanRowHasCurrent(out, "claude/claude-typed-custom") || !strings.Contains(out, "Pick 1-5, or type harness/model [4]:") {
				t.Fatalf("typed project foreman did not get its own selected, current row:\n%s", out)
			}
			if !initForemanRowHasCurrent(out, "3  high") || !strings.Contains(out, "Pick 1-5 or type a level [3]:") {
				t.Fatalf("stored effort not selected and current:\n%s", out)
			}
			got, err := client.ProjectForeman(ctx, origin)
			if err != nil || got.Harness != "claude" || got.Model != "claude-typed-custom" || got.Effort != "high" {
				t.Fatalf("foreman changed: %+v %v", got, err)
			}
			if gen, sessionID := initForemanSession(t, state, projectID); gen != 3 || sessionID != "typed-session" {
				t.Fatalf("session changed: gen=%d session=%q", gen, sessionID)
			}
		})
	}
}

func TestInitSingleCandidateNotProjectForeman(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	importRepo(t)
	fakeInitPATH(t, "codex")
	client := initForemanClient(t, state)
	initForemanSet(t, ctx, client, "https://example.invalid/imported", "claude", "opus", "high")
	code, out, errOut := initFixedParallel(t, state, "n\n",
		"--signed-in", "codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 1 || errOut != "" || !strings.Contains(out, "Declined; nothing written or started.") {
		t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	flat := strings.Join(strings.Fields(out), " ")
	if !strings.Contains(flat, "The project's foreman (claude/opus@high) is not among the candidates") ||
		!strings.Contains(flat, "Use codex/CLI default as the foreman instead? [y/N]") {
		t.Fatalf("single candidate did not warn and ask:\n%s", out)
	}
	if _, err := os.Stat(engine.ProjectConfigPath); !os.IsNotExist(err) {
		t.Fatalf("declined single-candidate init wrote project.yaml: %v", err)
	}
}

func TestInitStoppedEngineStartedBeforeForemanQuestion(t *testing.T) {
	binary := testsupport.BuildBrigada(t)
	oldBinary := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = oldBinary })
	importRepo(t)
	fakeInitPATH(t, "claude", "codex")
	state := testsupport.ShortStateDir(t)
	initApplyCleanup(t, state)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	seedMigratedStore(t, lifecycle.PathsOf(state).Store)
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(engine.TimeLayout)
	err = st.Update(context.Background(), func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, foreman_effort, created_at, updated_at)
			VALUES ('example.invalid/imported', 'main', '{}', 'claude', 'opus', 'high', ?, ?)`, now, now)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at) VALUES (?, 'stopped-session', 'active', ?)`,
			fmt.Sprintf("foreman:%d", id), now)
		return err
	})
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if lifecycle.EngineRunning(context.Background(), lifecycle.PathsOf(state).Socket) {
		t.Fatal("engine already running before init")
	}
	code, out, errOut := initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
		"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
	if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
		t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
	}
	if !lifecycle.EngineRunning(context.Background(), lifecycle.PathsOf(state).Socket) {
		t.Fatal("init did not start the stopped engine")
	}
	if !strings.Contains(out, "No files are written and no runner is started until you confirm at the end;") ||
		!strings.Contains(out, "Pick 1-4, or type harness/model [2]:") ||
		!strings.Contains(out, "3  high    current") {
		t.Fatalf("init did not read the stopped engine's foreman:\n%s", out)
	}
}

func TestInitUnreadableProjectForemanMarksNothingCurrent(t *testing.T) {
	t.Run("cannot start", func(t *testing.T) {
		oldBinary := initBinary
		initBinary = filepath.Join(t.TempDir(), "missing-brigada")
		t.Cleanup(func() { initBinary = oldBinary })
		importRepo(t)
		fakeInitPATH(t, "claude", "codex")
		state := testsupport.ShortStateDir(t)
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		seedMigratedStore(t, lifecycle.PathsOf(state).Store)
		if err := runnerstate.SaveForeman(filepath.Join(state, "runner"), "claude/opus@high"); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
			"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
		if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
			t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
		}
		if !strings.Contains(out, "Could not read the project's foreman from the engine") {
			t.Fatalf("missing unreadable line:\n%s", out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.HasSuffix(line, "current") {
				t.Fatalf("marked current despite unreadable project foreman:\n%s", out)
			}
		}
	})
	t.Run("cannot ask", func(t *testing.T) {
		importRepo(t)
		fakeInitPATH(t, "claude", "codex")
		state := testsupport.ShortStateDir(t)
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.EnsureTokenFile(lifecycle.PathsOf(state).Tokens); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", lifecycle.PathsOf(state).Socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/health" {
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Error(w, "foreman read failed", http.StatusInternalServerError)
		})}
		go srv.Serve(ln)
		t.Cleanup(func() { _ = srv.Close() })
		code, out, errOut := initDo(t, state, "\n\n\n\nn\n", "--parallel", "4",
			"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
		if code != 1 || errOut != "" || !strings.Contains(out, "Declined") {
			t.Fatalf("init = %d\n%s\n%s", code, out, errOut)
		}
		if !strings.Contains(out, "Could not read the project's foreman from the engine") {
			t.Fatalf("missing unreadable line:\n%s", out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.HasSuffix(line, "current") {
				t.Fatalf("marked current despite unreadable project foreman:\n%s", out)
			}
		}
	})
}

func TestInitYesRefusesToMoveStoredForeman(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"one model on another harness", []string{"--agent", "harness=codex,model=gpt-5", "--signed-in", "codex"}},
		{"two models on another harness", []string{
			"--agent", "harness=opencode,model=fixture/gpt-5",
			"--agent", "harness=opencode,model=fixture/glm-5.3", "--signed-in", "opencode"}},
		{"other model on same harness first", []string{
			"--agent", "harness=claude,model=opus",
			"--agent", "harness=claude,model=sonnet", "--signed-in", "claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, state := startSettingsEngine(t)
			importRepo(t)
			initPushURL(t)
			fakeInitPATH(t, "claude", "codex", "opencode")
			client := initForemanClient(t, state)
			origin := "example.invalid/imported"
			transport := "https://example.invalid/imported"
			initForemanSet(t, ctx, client, transport, "claude", "sonnet", "high")
			projectID := initForemanProjectID(t, state, origin)
			initForemanSeedSession(t, state, projectID, "kept-session")
			write := func() string {
				cfg, err := engine.ProjectConfigDefaults(nil, origin, "true", "none")
				if err != nil {
					t.Fatal(err)
				}
				return string(cfg)
			}
			beforeYAML := write()
			if err := os.MkdirAll(".brigada", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(engine.ProjectConfigPath, []byte(beforeYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := runnerstate.SaveForeman(filepath.Join(state, "runner"), "claude/sonnet@high"); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"--yes", "--check", "true", "--tools", "none", "--no-wiring"}, tc.args...)
			code, out, errOut := initDo(t, state, "", args...)
			if code != 1 || !strings.Contains(errOut, "claude/sonnet") || !strings.Contains(errOut, "--foreman") {
				t.Fatalf("init --yes = %d, want refusal naming both foremen and --foreman\n%s\n%s", code, out, errOut)
			}
			got, err := client.ProjectForeman(ctx, origin)
			if err != nil || got.Harness != "claude" || got.Model != "sonnet" || got.Effort != "high" {
				t.Fatalf("foreman changed: %+v %v", got, err)
			}
			if readInitFile(t, engine.ProjectConfigPath) != beforeYAML {
				t.Fatal("refusal rewrote project.yaml")
			}
			if _, err := os.Stat(filepath.Join(state, "runner", "agents")); !os.IsNotExist(err) {
				t.Fatalf("refusal wrote runner agents: %v", err)
			}
			if gen, sessionID := initForemanSession(t, state, projectID); gen != 3 || sessionID != "kept-session" {
				t.Fatalf("refusal changed session: gen=%d session=%q", gen, sessionID)
			}
		})
	}
}

func TestInitYesWithoutForemanKeepsMatchingForeman(t *testing.T) {
	binary := testsupport.BuildBrigada(t)
	oldBinary := initBinary
	initBinary = binary
	t.Cleanup(func() { initBinary = oldBinary })
	ctx, state := startSettingsEngine(t)
	initForemanRunnerCleanup(t, state)
	importRepo(t)
	initPushURL(t)
	fakeInitPATH(t, "claude", "codex")
	client := initForemanClient(t, state)
	origin := "example.invalid/imported"
	transport := "https://example.invalid/imported"
	initForemanSet(t, ctx, client, transport, "claude", "sonnet", "high")
	projectID := initForemanProjectID(t, state, origin)
	initForemanSeedSession(t, state, projectID, "same-session")
	code, out, errOut := initDo(t, state, "", "--yes",
		"--agent", "harness=claude,model=sonnet,effort=high",
		"--agent", "harness=codex,model=gpt-5", "--signed-in", "claude,codex",
		"--check", "true", "--tools", "none", "--no-wiring")
	if code != 0 || errOut != "" {
		t.Fatalf("init --yes = %d\n%s\n%s", code, out, errOut)
	}
	if got, err := client.ProjectForeman(ctx, origin); err != nil || got.Harness != "claude" || got.Model != "sonnet" || got.Effort != "high" {
		t.Fatalf("foreman changed: %+v %v", got, err)
	}
	if gen, sessionID := initForemanSession(t, state, projectID); gen != 3 || sessionID != "same-session" {
		t.Fatalf("session changed: gen=%d session=%q", gen, sessionID)
	}
}

func TestInitYesWithForemanAndProbeKeepNoninteractiveBehavior(t *testing.T) {
	t.Run("yes with foreman", func(t *testing.T) {
		binary := testsupport.BuildBrigada(t)
		oldBinary := initBinary
		initBinary = binary
		t.Cleanup(func() { initBinary = oldBinary })
		ctx, state := startSettingsEngine(t)
		initForemanRunnerCleanup(t, state)
		importRepo(t)
		initPushURL(t)
		fakeInitPATH(t, "claude", "codex")
		client := initForemanClient(t, state)
		initForemanSet(t, ctx, client, "https://example.invalid/imported", "claude", "sonnet", "high")
		code, out, errOut := initDo(t, state, "", "--yes", "--foreman", "codex/gpt-5@high",
			"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5",
			"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
		if code != 0 || errOut != "" {
			t.Fatalf("init --yes --foreman = %d\n%s\n%s", code, out, errOut)
		}
		if got, err := client.ProjectForeman(ctx, "example.invalid/imported"); err != nil || got.Harness != "codex" || got.Model != "gpt-5" || got.Effort != "high" {
			t.Fatalf("explicit --foreman not applied: %+v %v", got, err)
		}
	})
	t.Run("probe starts nothing", func(t *testing.T) {
		importRepo(t)
		fakeInitPATH(t, "claude", "codex")
		state := testsupport.ShortStateDir(t)
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		seedMigratedStore(t, lifecycle.PathsOf(state).Store)
		code, out, errOut := initDo(t, state, "", "--probe",
			"--agent", "harness=claude,model=sonnet", "--agent", "harness=codex,model=gpt-5",
			"--signed-in", "claude,codex", "--check", "true", "--tools", "none", "--no-wiring")
		if code != 0 || errOut != "" || !strings.Contains(out, "Probe only; nothing written or started.") {
			t.Fatalf("init --probe = %d\n%s\n%s", code, out, errOut)
		}
		if lifecycle.EngineRunning(context.Background(), lifecycle.PathsOf(state).Socket) {
			t.Fatal("--probe started an engine")
		}
	})
}
