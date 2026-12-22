package main

// Process-level proof of the user's release path: the user's release
// request followed by release approve or release reject in an isolated
// engine, with the retained decision contract of
// internal/engine/releasedecide.go, operator notifications delivered only
// through internal/notify's webhook path to a loopback stand-in receiver,
// no role requester or delivery.request/delivery.approve surface, and
// nothing published, merged, tagged, built as an artifact or deployed.
//
// Like the operator-loop process test (operatorprocess_test.go), it starts
// a detached engine process, so it runs only in the established isolated
// container (golang:1.27.5 image, --network none, fresh state, host module
// cache mounted read-only, own PID namespace, no host HOME or
// ~/.local/state mount):
//
//	docker run --rm --network none --user "$(id -u):$(id -g)" \
//	  -e BRIGADA_TEST_RELEASE_USER_PROCESS=1 \
//	  -e HOME=/tmp/rel-home -e GOCACHE=/tmp/rel-gocache \
//	  -e GOMODCACHE=/go/pkg/mod -e GOFLAGS=-buildvcs=false \
//	  -v "$(go env GOMODCACHE):/go/pkg/mod:ro" \
//	  -v "$PWD:/src:ro" -w /src golang:1.27.5 \
//	  go test -count=1 -v -timeout 10m ./cmd/brigada -run '^TestReleaseUserDecisionProcess$'
//
// Publish safety of the approve scenario, whose approval queues the push
// job: no runner runs in the isolated environment at all (only
// `brigada engine` is started), so no merge or push job is ever leased,
// and a runner would additionally need the release capability and git
// credentials. PATH's git is a logging wrapper around the real binary,
// HOME and XDG state are throwaway, the origin remote is a local bare
// repository inside the test directory, forge and SSH credential
// variables are stripped from the engine's environment, `after_release`
// is a canary command that would write a sentinel file, and --network
// none leaves the container only the loopback interface.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/mcp"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// releaseUserProcessGate arms TestReleaseUserDecisionProcess.
const releaseUserProcessGate = "BRIGADA_TEST_RELEASE_USER_PROCESS"

type releaseUserHookBody struct {
	Project string `json:"project"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Task    int64  `json:"task"`
	Plan    int64  `json:"plan"`
	Time    string `json:"time"`
}

type releaseUserHookPost struct {
	method      string
	contentType string
	body        releaseUserHookBody
	decodeErr   bool
}

type releaseUserRelay struct {
	mu    sync.Mutex
	posts []releaseUserHookPost
}

func (r *releaseUserRelay) snapshot() []releaseUserHookPost {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]releaseUserHookPost(nil), r.posts...)
}

// releaseUserEnv builds the engine's environment without any forge, SSH
// or messaging credentials.
func releaseUserEnv(w *guardWorld, xdg string) []string {
	drop := []string{
		"GH_TOKEN=", "GITHUB_TOKEN=", "GITEA_TOKEN=", "FORGEJO_TOKEN=",
		"SSH_AUTH_SOCK=", "SSH_ASKPASS=", "GIT_ASKPASS=", "GIT_CONFIG_GLOBAL=",
		"MATRIX_", "NETRC=", "NETRC_PATH=",
	}
	return slices.DeleteFunc(w.env(guardRun{xdg: xdg}), func(kv string) bool {
		return slices.ContainsFunc(drop, func(p string) bool { return strings.HasPrefix(kv, p) })
	})
}

// releaseUserGit runs a read-only git command directly with the real
// binary (outside the logging PATH wrapper) and clean HOME.
func releaseUserGit(t *testing.T, realGit, dir string, args ...string) (string, error) {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command(realGit, full...)
	home := filepath.Dir(dir) + "-githome"
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + filepath.Dir(realGit) + ":/usr/bin:/bin",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=gc.auto",
		"GIT_CONFIG_VALUE_0=0",
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// releaseUserAPI posts to the engine's Unix socket and returns the HTTP
// status. The token never enters any log line.
func releaseUserAPI(t *testing.T, socket, token, method, path, body string) int {
	t.Helper()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://brigada.socket"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode
}

// releaseUserMCPList runs a real stdio MCP bridge process, sends one
// tools/list request and returns the offered tool names on clean EOF.
func releaseUserMCPList(t *testing.T, w *guardWorld, r guardRun, args []string, extraEnv ...string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.bin, args...)
	cmd.Dir = w.repo
	cmd.Env = append(w.env(r), extraEnv...)
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}` + "\n")
	cmd.WaitDelay = 10 * time.Second
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("brigada %q failed: %v\nstdout: %s\nstderr: %s", args, err, out.String(), errb.String())
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
			Error any `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("bridge output line %q: %v", line, err)
		}
		if resp.ID != 1 {
			continue
		}
		if resp.Error != nil {
			t.Fatalf("tools/list answered an error: %v", resp.Error)
		}
		var names []string
		for _, tool := range resp.Result.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	t.Fatalf("no tools/list answer in bridge output:\n%s", out.String())
	return nil
}

type releaseUserRow struct {
	state, outcome, reason          string
	landTarget, defaultBranch       string
	sha, resolved, candidate, candB string
	afterResult, ciResult           string
	approvedGate                    string
	requester                       string
	address                         string
	roleID, pushJob, afterJob       int64
	pushUnclear                     int64
	settled                         bool
}

type releaseUserJob struct {
	id       int64
	kind     string
	status   string
	prompt   string
	attempts int64
	taskID   int64
}

type releaseUserEvent struct {
	id      int64
	kind    string
	payload string
}

func relScalar(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var n int64
	if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func relString(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var s string
	if err := db.QueryRowContext(ctx, query, args...).Scan(&s); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return s
}

func relReleaseRow(t *testing.T, db *sql.DB, id int64) releaseUserRow {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var r releaseUserRow
	var settled sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT state, outcome, reason, land_target, default_branch, sha, resolved_sha,
		candidate_commit, candidate_branch, after_release, ci_result, COALESCE(approved_gate, ''),
		requester, requester_address, COALESCE(requester_role_id, -1), COALESCE(push_job, 0),
		COALESCE(after_release_job, 0), push_unclear, settled_at
		FROM releases WHERE id = ?`, id).
		Scan(&r.state, &r.outcome, &r.reason, &r.landTarget, &r.defaultBranch, &r.sha, &r.resolved,
			&r.candidate, &r.candB, &r.afterResult, &r.ciResult, &r.approvedGate,
			&r.requester, &r.address, &r.roleID, &r.pushJob, &r.afterJob, &r.pushUnclear, &settled); err != nil {
		t.Fatalf("read release %d row: %v", id, err)
	}
	r.settled = settled.Valid && settled.String != ""
	return r
}

func relJobs(t *testing.T, db *sql.DB) []releaseUserJob {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SELECT id, kind, status, attempts, COALESCE(task_id, 0), prompt FROM jobs ORDER BY id")
	if err != nil {
		t.Fatalf("query jobs: %v", err)
	}
	defer rows.Close()
	var out []releaseUserJob
	for rows.Next() {
		var j releaseUserJob
		if err := rows.Scan(&j.id, &j.kind, &j.status, &j.attempts, &j.taskID, &j.prompt); err != nil {
			t.Fatal(err)
		}
		out = append(out, j)
	}
	return out
}

func relEvents(t *testing.T, db *sql.DB) []releaseUserEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SELECT id, kind, payload FROM events WHERE kind LIKE 'release_%' ORDER BY id")
	if err != nil {
		t.Fatalf("query release events: %v", err)
	}
	defer rows.Close()
	var out []releaseUserEvent
	for rows.Next() {
		var e releaseUserEvent
		if err := rows.Scan(&e.id, &e.kind, &e.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func (j releaseUserJob) parsed(t *testing.T) (rel int64, phase string) {
	t.Helper()
	var p struct {
		Release int64  `json:"release"`
		Phase   string `json:"phase"`
	}
	if err := json.Unmarshal([]byte(j.prompt), &p); err != nil {
		t.Fatalf("job %d prompt %q: %v", j.id, j.prompt, err)
	}
	return p.Release, p.Phase
}

// TestReleaseUserDecisionProcess exercises release request -> release
// approve and release request -> release reject as real CLI commands in
// two separate isolated engines inside the isolated container.
func TestReleaseUserDecisionProcess(t *testing.T) {
	if os.Getenv(releaseUserProcessGate) == "" {
		t.Skip(releaseUserProcessGate + " is unset; the release decision process tests run only in the isolated container")
	}
	if os.Getenv(testsupport.IsolatedHomeVar) == "" {
		t.Fatal("TestMain must isolate the home through testsupport.IsolateHome")
	}
	// The scenario has no external network: loopback alone is present.
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) != 1 || ifaces[0].Flags&net.FlagLoopback == 0 {
		t.Fatalf("network interfaces = %+v (%v), want loopback alone (--network none)", ifaces, err)
	}
	for _, verb := range []string{"approve", "reject"} {
		t.Run(verb, func(t *testing.T) {
			runReleaseUserProcessScenario(t, verb)
		})
	}
}

func runReleaseUserProcessScenario(t *testing.T, verb string) {
	t.Helper()
	w := newGuardWorld(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gitLogPath := filepath.Join(w.root, "git-calls.bin")

	// Wrap PATH's git so every git command the code under test spawns has
	// its argument words recorded NUL-separated, then execs real git.
	if err := os.Remove(filepath.Join(w.path, "git")); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\000' \"$@\" >> " + shellQuote(gitLogPath) + "\nexec " + shellQuote(realGit) + " \"$@\"\n"
	if err := testsupport.WriteExecutable(filepath.Join(w.path, "git"), []byte(script)); err != nil {
		t.Fatal(err)
	}

	// Put a commit on a local staging branch that never reaches any remote.
	if out, err := releaseUserGit(t, realGit, w.repo, "checkout", "-q", "-b", "staging"); err != nil {
		t.Fatalf("git checkout staging: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(w.repo, "feature.txt"), []byte("staging work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := releaseUserGit(t, realGit, w.repo, "add", "feature.txt"); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	if out, err := releaseUserGit(t, realGit, w.repo, "-c", "commit.gpgsign=false", "commit", "-qm", "add staging feature"); err != nil {
		t.Fatalf("git commit: %v: %s", err, out)
	}
	sha := strings.TrimSpace(mustGit(t, realGit, w.repo, "rev-parse", "HEAD"))
	baseSHA := strings.TrimSpace(mustGit(t, realGit, w.remote, "rev-parse", "refs/heads/main"))
	beforeRefs := mustGit(t, realGit, w.remote, "for-each-ref", "--format=%(refname) %(objectname)")

	// One isolated state directory and loopback webhook stand-in.
	xdg := filepath.Join(w.root, "rel-xdg")
	state := filepath.Join(xdg, "brigada")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := lifecycle.PathsOf(state)

	relay := &releaseUserRelay{}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(io.LimitReader(req.Body, 64<<10))
		var b releaseUserHookBody
		err := json.Unmarshal(data, &b)
		relay.mu.Lock()
		relay.posts = append(relay.posts, releaseUserHookPost{
			method: req.Method, contentType: req.Header.Get("Content-Type"), body: b, decodeErr: err != nil,
		})
		relay.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	hookURL := "http://" + ln.Addr().String() + "/hook"

	// The scenario is not an idle-exit test: a 60-minute idle keeps idle
	// shutdown from racing the polling on loaded hosts, and t.Cleanup
	// stops the detached engine as soon as the test ends.
	cfgBody := "notify = none\nidle_minutes = 60\nnotify.webhook = " + hookURL + "\n"
	if err := os.WriteFile(w.config, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := lifecycle.LoadConfigFile(w.config)
	if err != nil || cfg.NotifyWebhook != hookURL || cfg.Notify != "none" || len(cfg.Warnings) != 0 {
		t.Fatalf("scenario config = %+v, %v", cfg, err)
	}

	// Seed a clean store with one project before starting the engine.
	st := openFreshStore(t, paths.Store)
	projectID, err := func() (int64, error) {
		var id int64
		err := st.Update(context.Background(), func(tx *sql.Tx) error {
			settings := `{"gate_release":"ask","land_target":"staging","tracker":"none","after_release":"touch after-release-ran"}`
			res, err := tx.Exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
				VALUES (?, 'main', ?, 'claude', 'sonnet', ?, ?)`, w.remote, settings, time.Now().UTC().Format(engine.TimeLayout), time.Now().UTC().Format(engine.TimeLayout))
			if err != nil {
				return err
			}
			id, err = res.LastInsertId()
			return err
		})
		return id, err
	}()
	st.Close()
	if err != nil {
		t.Fatalf("seed project: %v", err)
	}

	if err := lifecycle.EnsureTokenFile(paths.Tokens); err != nil {
		t.Fatal(err)
	}
	rawTokens, err := os.ReadFile(paths.Tokens)
	if err != nil {
		t.Fatal(err)
	}
	secretBuf := make([]byte, 24)
	if _, err := rand.Read(secretBuf); err != nil {
		t.Fatal(err)
	}
	foremanSecret := hex.EncodeToString(secretBuf)
	if err := os.WriteFile(paths.Tokens, append(rawTokens, []byte("probe-foreman foreman:"+strconv.FormatInt(projectID, 10)+" "+foremanSecret+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start only `brigada engine` as a detached process: no runner ever
	// runs, so no release job can be leased or executed.
	logFile, err := os.OpenFile(filepath.Join(state, "engine.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(w.bin, "engine", "--config", w.config, "--state-dir", state)
	cmd.Dir = w.repo
	cmd.Env = releaseUserEnv(w, xdg)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		t.Fatalf("start isolated engine: %v", err)
	}
	enginePID := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-enginePID, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		logFile.Close()
	})

	waitOperator(t, state, "the isolated engine to answer on its socket", func() bool {
		return lifecycle.EngineRunning(context.Background(), paths.Socket)
	})
	if _, running, _ := runnerstate.Running(filepath.Join(state, "runner")); running {
		t.Fatal("a runner is running in the isolated state directory")
	}

	db, err := sql.Open("sqlite", "file:"+paths.Store+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })

	user := guardRun{xdg: xdg}
	cliFlags := w.explicit(state)

	// 1. User release request through the real CLI (client token), with
	// --repo omitted so the working tree's origin names the project.
	out := w.mustRun(t, user, guardArgs(cliFlags, 2, "release", "request", "--no-start", sha)...)
	var relID int64
	if _, err := fmt.Sscanf(out, "release %d: requested\n", &relID); err != nil || out != fmt.Sprintf("release %d: requested\n", relID) {
		t.Fatalf("release request printed %q (%v), want release N: requested", out, err)
	}
	if r := relReleaseRow(t, db, relID); r.state != "requested" || r.requester != "user" || r.roleID != -1 || r.address != "" ||
		r.sha != sha || r.landTarget != "staging" || r.defaultBranch != "main" {
		t.Fatalf("release row after request = %+v", r)
	}
	if n := relScalar(t, db, "SELECT COUNT(*) FROM jobs"); n != 1 {
		t.Fatalf("jobs after request = %d, want the one merge job", n)
	}

	// 2. Hold the release for the user's decision (as cmdrelease_test.go
	// does, in one transaction with its release_held event and with the
	// merge job left queued and never leased so the engine stays busy).
	{
		rw, err := sql.Open("sqlite", "file:"+paths.Store+"?_pragma=busy_timeout(10000)")
		if err != nil {
			t.Fatal(err)
		}
		rw.SetMaxOpenConns(1)
		tx, err := rw.Begin()
		if err != nil {
			rw.Close()
			t.Fatal(err)
		}
		now := time.Now().UTC().Format(engine.TimeLayout)
		res, err := tx.Exec("UPDATE releases SET state = 'held', updated_at = ? WHERE id = ? AND state = 'requested'", now, relID)
		if err != nil {
			tx.Rollback()
			rw.Close()
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			tx.Rollback()
			rw.Close()
			t.Fatalf("hold updated %d rows, want 1", n)
		}
		holdPayload, _ := json.Marshal(map[string]any{
			"release": relID, "sha": sha, "land_target": "staging", "default_branch": "main",
			"reason": "gate_release is now never", "caller": "user",
		})
		if _, err := tx.Exec(`INSERT INTO events (kind, project_id, task_id, job_id, payload, created_at)
			VALUES ('release_held', ?, NULL, NULL, ?, ?)`, projectID, string(holdPayload), now); err != nil {
			tx.Rollback()
			rw.Close()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			rw.Close()
			t.Fatal(err)
		}
		rw.Close()
	}

	// The operator's retained notification path delivers the hold's
	// webhook to the loopback stand-in before any decision is taken. The
	// webhook's project field is the store's canonical project repo URL.
	projectRepo := relString(t, db, "SELECT repo_url FROM projects WHERE id = ?", projectID)
	if !strings.Contains(projectRepo, w.remote) {
		t.Fatalf("project repo_url = %q, want the local bare remote %s", projectRepo, w.remote)
	}
	wantHoldText := fmt.Sprintf("release %d needs your approval: staging@%s -> main: `brigada release approve %d` or `brigada release reject %d`; gate_release is now never", relID, sha[:12], relID, relID)
	waitOperator(t, state, "the release_held webhook post at the loopback receiver", func() bool {
		return len(relay.snapshot()) >= 1
	})
	holdPosts := relay.snapshot()
	if len(holdPosts) != 1 {
		t.Fatalf("webhook posts after hold = %d, want 1", len(holdPosts))
	}
	hp := holdPosts[0]
	if hp.method != http.MethodPost || hp.contentType != "application/json" || hp.decodeErr ||
		hp.body.Kind != "release_held" || hp.body.Text != wantHoldText || hp.body.Project != projectRepo ||
		hp.body.Task != 0 || hp.body.Plan != 0 || hp.body.Time == "" {
		t.Fatalf("hold webhook post = %+v (decodeErr=%v), want release_held with text %q", hp.body, hp.decodeErr, wantHoldText)
	}

	// 3. Role requesters and delivery.request / delivery.approve surfaces
	// are refused or absent on the live API, MCP bridges and settings.
	_, clientSecret, err := lifecycle.TokenForRole(paths.Tokens, "client")
	if err != nil {
		t.Fatal(err)
	}
	_, runnerSecret, err := lifecycle.TokenForRole(paths.Tokens, "runner")
	if err != nil {
		t.Fatal(err)
	}
	releasePath := fmt.Sprintf("/v1/releases/%d", relID)
	for name, tok := range map[string]string{"runner token": runnerSecret, "foreman token": foremanSecret} {
		for _, call := range [][2]string{
			{"/v1/releases", fmt.Sprintf(`{"repo_url":%q,"sha":%q}`, w.remote, sha)},
			{releasePath + "/approve", `{}`},
			{releasePath + "/reject", `{}`},
		} {
			if code := releaseUserAPI(t, paths.Socket, tok, http.MethodPost, call[0], call[1]); code != http.StatusForbidden {
				t.Errorf("%s POST %s = %d, want 403", name, call[0], code)
			}
		}
	}
	for _, retired := range []string{"/v1/delivery-requests", "/v1/delivery-plans/1/approve", "/v1/delivery-plans/1/reject"} {
		if code := releaseUserAPI(t, paths.Socket, clientSecret, http.MethodPost, retired, `{}`); code != http.StatusNotFound {
			t.Errorf("client POST retired delivery route %s = %d, want 404", retired, code)
		}
	}
	if r := relReleaseRow(t, db, relID); r.state != "held" {
		t.Fatalf("release left held after refused API probes: %s", r.state)
	}

	for _, key := range []string{"requester_approval_rules", "release_notify"} {
		code, out, errs := w.run(t, user, "project", "set", "--config", w.config, "--state-dir", state, "--no-start", key+"=classes")
		if code == 0 || !strings.Contains(errs, key) || !strings.Contains(errs, "company roles were removed") {
			t.Errorf("project set %s: exit %d, stdout %q, stderr %q; want a removal refusal", key, code, out, errs)
		}
	}

	clientTools := releaseUserMCPList(t, w, user, append([]string{"mcp", "--client"}, cliFlags...))
	if !slices.Equal(clientTools, []string{"ask_foreman", "status", "history"}) {
		t.Errorf("mcp --client tools = %v, want [ask_foreman status history]", clientTools)
	}
	foremanTools := releaseUserMCPList(t, w,
		guardRun{xdg: xdg},
		[]string{"mcp", "--socket", paths.Socket},
		mcp.EnvToken+"="+foremanSecret)
	if !slices.Contains(foremanTools, "status") || len(foremanTools) == 0 {
		t.Errorf("foreman MCP bridge offered %v tools, want the foreman offer", len(foremanTools))
	}
	for _, name := range append(slices.Clone(clientTools), foremanTools...) {
		if strings.Contains(name, "delivery") || strings.Contains(name, "release") {
			t.Errorf("live MCP bridge offered %q, a delivery or release tool surface", name)
		}
	}

	// 4. The user's decision through the real CLI.
	out = w.mustRun(t, user, guardArgs(cliFlags, 2, "release", verb, "--no-start", strconv.FormatInt(relID, 10))...)
	if verb == "approve" {
		wantOut := fmt.Sprintf("release %d: pushing\n", relID)
		if out != wantOut {
			t.Fatalf("release approve printed %q, want %q", out, wantOut)
		}
	} else {
		wantOut := fmt.Sprintf("release %d: settled (rejected)\n", relID)
		if out != wantOut {
			t.Fatalf("release reject printed %q, want %q", out, wantOut)
		}
	}

	// 5. Exact decision contract, events and operator notifications.
	events := relEvents(t, db)
	var kinds []string
	for _, e := range events {
		var p struct {
			Caller      string `json:"caller"`
			Role        string `json:"role"`
			RoleID      int64  `json:"role_id"`
			From        string `json:"from"`
			AfterResult string `json:"after_release"`
		}
		if err := json.Unmarshal([]byte(e.payload), &p); err != nil {
			t.Fatalf("event %s payload: %v", e.kind, err)
		}
		if p.Caller != "user" || p.Role != "" || p.RoleID != 0 || p.From != "" {
			t.Errorf("%s payload names a non-user requester: %s", e.kind, e.payload)
		}
		kinds = append(kinds, e.kind)
	}
	maxEventID := relScalar(t, db, "SELECT COALESCE(MAX(id), 0) FROM events")
	waitCursor := func() {
		t.Helper()
		// Delivery cursor passing the last event proves the loop processed
		// every release event and queued its last post to the worker.
		waitOperator(t, state, "the notification cursor to reach the last event", func() bool {
			return relScalar(t, db, "SELECT COALESCE(notify_cursor, 0) FROM meta WHERE id = 1") >= maxEventID
		})
	}

	r := relReleaseRow(t, db, relID)
	jobs := relJobs(t, db)
	if r.requester != "user" || r.roleID != -1 || r.address != "" || r.candidate != "" || r.candB != "" ||
		r.resolved != "" || r.afterResult != "" || r.ciResult != "" || r.pushUnclear != 0 {
		t.Errorf("release common invariants broken: %+v", r)
	}

	if verb == "approve" {
		if r.state != "pushing" || r.outcome != "" || r.settled || r.approvedGate != "ask" || r.pushJob == 0 || r.afterJob != 0 {
			t.Errorf("approved release row = %+v, want pushing, unsettled, approved_gate=ask, push queued", r)
		}
		if !slices.Equal(kinds, []string{"release_requested", "release_held", "release_approved"}) {
			t.Errorf("release events = %v, want release_requested, release_held, release_approved", kinds)
		}
		// release_held was already delivered before approve; the single
		// FIFO worker and advanced cursor prove nothing else followed.
		waitCursor()
		if posts := relay.snapshot(); len(posts) != 1 || posts[0].body.Kind != "release_held" {
			t.Errorf("webhook posts after approve = %+v, want only the earlier hold post and no settlement post", posts)
		}
		if len(jobs) != 2 {
			t.Errorf("jobs after approve = %d, want merge and push jobs only (%+v)", len(jobs), jobs)
		}
		var pushQueued, mergeCancelled bool
		for _, j := range jobs {
			rel, phase := j.parsed(t)
			if j.kind != "release" || j.attempts != 0 || j.taskID != 0 || rel != relID {
				t.Errorf("unexpected job after approve: %+v (rel=%d phase=%s)", j, rel, phase)
			}
			switch phase {
			case "merge":
				mergeCancelled = j.status == "cancelled"
			case "push":
				pushQueued = j.id == r.pushJob && j.status == "queued"
			default:
				t.Errorf("unexpected release phase %q queued (job %d)", phase, j.id)
			}
		}
		if !pushQueued || !mergeCancelled {
			t.Errorf("approve jobs = %+v, want merge cancelled by replacement and the one push job queued and unleased", jobs)
		}
	} else {
		if r.state != "settled" || r.outcome != "rejected" || !r.settled || r.reason != "rejected by the user" ||
			r.approvedGate != "" || r.pushJob != 0 || r.afterJob != 0 {
			t.Errorf("rejected release row = %+v, want settled (rejected), push and after jobs unset", r)
		}
		if !slices.Equal(kinds, []string{"release_requested", "release_held", "release_rejected", "release_settled"}) {
			t.Errorf("release events = %v, want release_requested, release_held, release_rejected, release_settled", kinds)
		}
		wantRejectText := fmt.Sprintf("release %d: rejected %s: rejected by the user", relID, sha[:12])
		// Wait for the settlement POST itself to land at the receiver
		// first (the cursor advances when a post is queued, before the
		// async worker sends it), then for the cursor to pass the last
		// event so nothing more can follow.
		waitOperator(t, state, "the settlement webhook post to land at the loopback receiver", func() bool {
			return len(relay.snapshot()) >= 2
		})
		waitCursor()
		posts := relay.snapshot()
		if len(posts) != 2 {
			t.Fatalf("webhook posts after reject = %d, want hold and one settlement post (%+v)", len(posts), posts)
		}
		rp := posts[1]
		if rp.body.Kind != "release_settled" || rp.body.Text != wantRejectText || rp.body.Project != projectRepo ||
			rp.body.Task != 0 || rp.body.Plan != 0 || rp.body.Time == "" || rp.decodeErr || rp.method != http.MethodPost {
			t.Errorf("settlement webhook post = %+v (decodeErr=%v), want release_settled with %q", rp.body, rp.decodeErr, wantRejectText)
		}
		if len(jobs) != 1 {
			t.Errorf("jobs after reject = %+v, want only the never-leased merge job and no push or after job", jobs)
		} else if rel, phase := jobs[0].parsed(t); jobs[0].kind != "release" || phase != "merge" || jobs[0].status != "queued" || jobs[0].attempts != 0 || rel != relID {
			t.Errorf("merge job after reject = %+v, want queued and never leased", jobs[0])
		}
	}

	// 6. Nothing published, no deployment or after_release, role tables
	// and role sessions empty, canary directories untouched.
	assertReleaseUserNothingPublished(t, w, realGit, gitLogPath, sha, baseSHA, beforeRefs)
	assertReleaseUserRoleAbsence(t, w, state, db, enginePID)
	if logData, err := os.ReadFile(filepath.Join(state, "engine.log")); err == nil {
		if strings.Contains(string(logData), "webhook post failed") {
			t.Errorf("engine log records a failed webhook post:\n%s", logData)
		}
	} else {
		t.Fatalf("read engine log: %v", err)
	}
}

func mustGit(t *testing.T, realGit, dir string, args ...string) string {
	t.Helper()
	out, err := releaseUserGit(t, realGit, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func assertReleaseUserNothingPublished(t *testing.T, w *guardWorld, realGit, gitLogPath, sha, baseSHA, beforeRefs string) {
	t.Helper()
	afterRefs := mustGit(t, realGit, w.remote, "for-each-ref", "--format=%(refname) %(objectname)")
	if afterRefs != beforeRefs || afterRefs != "refs/heads/main "+baseSHA+"\n" {
		t.Errorf("remote refs changed:\nbefore %q\nafter  %q", beforeRefs, afterRefs)
	}
	if tags := mustGit(t, realGit, w.remote, "tag", "-l"); tags != "" {
		t.Errorf("tags exist on the remote: %q", tags)
	}
	if tags := mustGit(t, realGit, w.repo, "tag", "-l"); tags != "" {
		t.Errorf("tags exist in the local checkout: %q", tags)
	}
	if branches := mustGit(t, realGit, w.repo, "branch", "--list", "brigada/release/*"); strings.TrimSpace(branches) != "" {
		t.Errorf("candidate release branches exist locally: %q", branches)
	}
	if _, err := releaseUserGit(t, realGit, w.remote, "cat-file", "-t", sha); err == nil {
		t.Errorf("commit %s reached the remote; the release never left the engine", sha)
	}
	if st := mustGit(t, realGit, w.repo, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Errorf("working tree changed during the release flow:\n%s", st)
	}

	// The git wrapper saw calls but never a push, tag or merge.
	data, err := os.ReadFile(gitLogPath)
	if err != nil {
		t.Fatalf("read git call log: %v", err)
	}
	words := strings.Split(string(data), "\x00")
	if !slices.Contains(words, "remote") {
		t.Errorf("git call log lacks the origin remote read of release request: %q", string(data))
	}
	for _, word := range words {
		if word == "push" || word == "tag" || word == "merge" {
			t.Errorf("a git %q command ran in the isolated environment; full call words: %q", word, words)
		}
	}

	// No deployment sentinel, release artifact directory or after_release
	// result anywhere in the isolated root.
	err = filepath.WalkDir(w.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == "after-release-ran" || d.Name() == "dist" {
			t.Errorf("release artifact or deployment marker found: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertReleaseUserRoleAbsence(t *testing.T, w *guardWorld, state string, db *sql.DB, enginePID int) {
	t.Helper()
	for _, table := range []string{
		"roles", "role_inbox", "role_messages", "role_tokens", "role_schedules", "role_attach_tokens",
		"messaging_positions", "matrix_rooms", "matrix_members", "matrix_channels", "matrix_sync",
		"matrix_appservice", "matrix_secrets", "sessions", "runners", "plans", "tasks", "artifacts",
		"foreman_inbox",
	} {
		if n := relScalar(t, db, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("%s has %d rows, want none in the user release flow", table, n)
		}
	}
	if n := relScalar(t, db, `SELECT COUNT(*) FROM plans WHERE delivery_request IS NOT NULL`); n != 0 {
		t.Errorf("%d plans carry a delivery request, want none", n)
	}
	if n := relScalar(t, db, `SELECT COUNT(*) FROM events WHERE kind LIKE 'role_%' OR kind LIKE '%delivery%'`); n != 0 {
		t.Errorf("%d role or delivery events recorded, want none", n)
	}
	settings := relString(t, db, "SELECT settings FROM projects LIMIT 1")
	for _, key := range []string{"requester_approval_rules", "release_notify"} {
		if strings.Contains(settings, key) {
			t.Errorf("project settings carry legacy %s: %s", key, settings)
		}
	}
	rawConfig, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"messaging.", "matrix", "role_"} {
		if strings.Contains(string(rawConfig), key) {
			t.Errorf("machine config names %q", key)
		}
	}

	// The engine process carries no forge or SSH credentials and a clean
	// home and PATH.
	environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", enginePID))
	if err != nil {
		t.Fatalf("read engine environ: %v", err)
	}
	for _, kv := range strings.Split(string(environ), "\x00") {
		for _, prefix := range []string{"GH_TOKEN=", "GITHUB_TOKEN=", "GITEA_TOKEN=", "FORGEJO_TOKEN=", "SSH_AUTH_SOCK=", "BRIGADA_TOKEN=", "PATH=", "HOME="} {
			if strings.HasPrefix(kv, prefix) {
				switch prefix {
				case "PATH=":
					if kv != "PATH="+w.path {
						t.Errorf("engine PATH = %q, want %q", kv, w.path)
					}
				case "HOME=":
					if kv != "HOME="+filepath.Join(w.root, "home") {
						t.Errorf("engine HOME = %q, want the isolated home", kv)
					}
				default:
					t.Errorf("engine carries credential variable %s...", prefix)
				}
			}
		}
	}

	// Only the one engine process carries this test's process mark: no
	// runner, worker or second engine ever ran.
	pids := w.processes()
	if len(pids) != 1 || pids[0] != enginePID {
		t.Errorf("marked processes = %v, want only the isolated engine pid %d", pids, enginePID)
	}
	if _, running, _ := runnerstate.Running(filepath.Join(state, "runner")); running {
		t.Error("a runner holds the isolated state directory's runner lock")
	}
	if fileExists(filepath.Join(w.marked, "store.db")) || lifecycle.EnginePid(lifecycle.PathsOf(w.marked).Lock) != 0 {
		t.Error("the guardWorld marked default state directory was opened by an engine")
	}
	if fileExists(filepath.Join(w.root, "home", ".local", "state", "brigada", "store.db")) {
		t.Error("the isolated HOME default state directory was opened by an engine")
	}
}
