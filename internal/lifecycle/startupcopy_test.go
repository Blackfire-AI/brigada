package lifecycle_test

// Process-level proof of the startup clauses (§13.1): a fresh store
// starts, a store carrying the legacy company-role settings starts with
// those values warned and ignored, and a copy of the existing fleet store
// and config starts with its historical tables and migration state intact
// and nothing rewritten.
//
// The process tests start the engine and runner as real processes, so they
// run only in the established isolated container (golang image, --network
// none, fresh state, read-only module cache, own PID namespace, no host HOME
// or state mount) — never against the shared live engine.
// TestFleetCopyStarts is gated on BRIGADA_TEST_FLEET_STATE (the source state
// directory) and skips when it is unset; BRIGADA_TEST_FLEET_CONFIG optionally
// names the source machine config to copy alongside the store. The source is
// only ever read; the working copy lives in a fresh isolated state directory,
// and neither store contents nor secrets are logged. The mismatch-message
// regression test is in-process and runs with every ordinary package test.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/runnerstate"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// startupWorkerScript writes the trivial fake worker the startup runner
// offers. No job is submitted in these tests, so it is never meaningfully
// run; it only satisfies the fake adapter's --worker-script requirement.
func startupWorkerScript(t *testing.T) string {
	t.Helper()
	script := `#!/bin/sh
cat > /dev/null
echo '{"type":"system_init","session_id":"sess-startup"}'
printf '{"type":"result","text":"{\"status\":\"done\",\"summary\":\"startup\",\"branch\":\"main\"}"}\n'
`
	path := filepath.Join(t.TempDir(), "worker.sh")
	if err := testsupport.WriteExecutable(path, []byte(script)); err != nil {
		t.Fatalf("write the startup worker script: %v", err)
	}
	return path
}

// startStartupRunner runs `brigada runner` with the fake adapter as a child
// of the test, starting the engine on demand (§13). config, when set, is
// passed to the runner and so to the engine it starts. The cleanup stops the
// runner's process group; the detached engine is stopped by the
// killEngineOnCleanup the caller registers.
func startStartupRunner(t *testing.T, bin, state, script, config string) {
	t.Helper()
	args := []string{"runner", "--state-dir", state, "--harness", "fake", "--worker-script", script}
	if config != "" {
		args = append(args, "--config", config)
	}
	cmd := exec.Command(bin, args...)
	logPath := filepath.Join(t.TempDir(), "runner.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("open the runner log: %v", err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the runner: %v", err)
	}
	t.Cleanup(func() {
		pgid := cmd.Process.Pid
		syscall.Kill(-pgid, syscall.SIGTERM)
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			syscall.Kill(-pgid, syscall.SIGKILL)
			<-done
		}
		waitGroupGone(t, pgid, "runner")
		logFile.Close()
	})
}

// waitStartup polls cond until it holds, under a deadline generous enough
// that only a real hang trips it on a shared, loaded host.
func waitStartup(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// waitEngineAndRunnerUp waits for the engine to answer on the state dir's
// socket and for the runner to hold its lock — startup success for both
// roles.
func waitEngineAndRunnerUp(t *testing.T, state string) {
	t.Helper()
	socket := lifecycle.PathsOf(state).Socket
	waitStartup(t, "the engine to answer on "+socket, func() bool {
		return lifecycle.EngineRunning(context.Background(), socket)
	})
	waitStartup(t, "the runner to register", func() bool {
		_, running, _ := runnerstate.Running(filepath.Join(state, "runner"))
		return running
	})
}

// storeFacts are the read-only facts the integrity assertions compare: the
// schema version, the table set, and each project's stored settings bytes.
type storeFacts struct {
	version  int
	tables   []string
	settings map[int64]string
}

// readStoreFacts reads path's store through a read-only connection — never
// store.Open, which would migrate it. The source is never written.
func readStoreFacts(t *testing.T, path string) storeFacts {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open %s read-only: %v", path, err)
	}
	defer db.Close()
	ctx := context.Background()
	f := storeFacts{settings: map[int64]string{}}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&f.version); err != nil {
		t.Fatalf("read user_version of %s: %v", path, err)
	}
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if err != nil {
		t.Fatalf("read tables of %s: %v", path, err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan a table name of %s: %v", path, err)
		}
		f.tables = append(f.tables, n)
	}
	rows.Close()
	prows, err := db.QueryContext(ctx, "SELECT id, settings FROM projects")
	if err != nil {
		t.Fatalf("read projects of %s: %v", path, err)
	}
	for prows.Next() {
		var id int64
		var s sql.NullString
		if err := prows.Scan(&id, &s); err != nil {
			t.Fatalf("scan a project of %s: %v", path, err)
		}
		f.settings[id] = s.String
	}
	prows.Close()
	return f
}

// copyFile copies src to dst, owner-only.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// copyStoreFiles copies the source store into the fresh state directory:
// the database with its -wal and -shm together, so the copy is consistent.
// The source is only read.
func copyStoreFiles(t *testing.T, srcState, dstState string) {
	t.Helper()
	for _, name := range []string{"store.db", "store.db-wal", "store.db-shm"} {
		src := filepath.Join(srcState, name)
		if _, err := os.Stat(src); os.IsNotExist(err) {
			continue
		}
		copyFile(t, src, filepath.Join(dstState, name))
	}
}

// readEngineLog reads the detached engine's log, where startup's warnings
// land. It is never dumped whole: it can name repositories.
func readEngineLog(t *testing.T, state string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(state, "engine.log"))
	if err != nil {
		t.Fatalf("read the engine log: %v", err)
	}
	return string(data)
}

// TestFreshStoreStarts proves the fresh-store clause at process level: an
// engine and a runner start on a brand-new state directory, the store is
// created with the full schema, and no legacy warning is logged (there is
// nothing stored to warn about).
func TestFreshStoreStarts(t *testing.T) {
	bin := testsupport.BuildBrigada(t)
	state := testsupport.ShortStateDir(t)
	killEngineOnCleanup(t, state)
	startStartupRunner(t, bin, state, startupWorkerScript(t), "")
	waitEngineAndRunnerUp(t, state)

	facts := readStoreFacts(t, lifecycle.PathsOf(state).Store)
	if facts.version == 0 {
		t.Errorf("fresh store user_version = 0, want the migrated schema")
	}
	if log := readEngineLog(t, state); strings.Contains(log, "company roles were removed") {
		t.Error("a fresh store logged a legacy company-role warning")
	}
}

// legacySettingsMismatchMessage reports that the legacy project's stored
// settings changed without quoting either the stored or expected bytes.
func legacySettingsMismatchMessage(_ string) string {
	return "the stored legacy settings changed; want them left unchanged"
}

// fleetSettingsMismatchMessage reports that a copied project's settings were
// rewritten without quoting the stored settings bytes.
func fleetSettingsMismatchMessage(id int64, _ string) string {
	return fmt.Sprintf("project %d settings were rewritten", id)
}

// TestSettingsMismatchMessagesDoNotLeak proves a settings mismatch failure
// cannot expose stored store contents or secrets.
func TestSettingsMismatchMessagesDoNotLeak(t *testing.T) {
	const stored = `{"requester_approval_rules":["classes"],"release_notify":["do-not-log"]}`
	messages := map[string]string{
		"legacy store": legacySettingsMismatchMessage(stored),
		"fleet copy":   fleetSettingsMismatchMessage(7, stored),
	}
	for name, msg := range messages {
		if strings.Contains(msg, "do-not-log") {
			t.Errorf("%s message contains the do-not-log literal: %q", name, msg)
		}
		if strings.Contains(msg, stored) {
			t.Errorf("%s message contains the stored settings bytes: %q", name, msg)
		}
	}
}

// TestLegacyStoreStarts proves the stored-legacy clause at process level:
// an engine started on a store carrying requester_approval_rules and
// release_notify warns once per stored value, never logs the values, and
// leaves them stored unchanged — ignored, not rewritten or migrated away.
func TestLegacyStoreStarts(t *testing.T) {
	bin := testsupport.BuildBrigada(t)
	state := testsupport.ShortStateDir(t)
	killEngineOnCleanup(t, state)

	const legacyJSON = `{"requester_approval_rules":["classes"],"release_notify":["do-not-log"]}`
	ctx := context.Background()
	st, err := store.Open(ctx, lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatalf("seed the store: %v", err)
	}
	err = st.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO projects (id, repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
			VALUES (7, 'https://example.invalid/legacy.git', 'main', ?, 'claude', 'sonnet', 'now', 'now')`, legacyJSON)
		return err
	})
	st.Close()
	if err != nil {
		t.Fatalf("seed the legacy project: %v", err)
	}

	startStartupRunner(t, bin, state, startupWorkerScript(t), "")
	waitEngineAndRunnerUp(t, state)

	log := readEngineLog(t, state)
	for _, want := range []string{
		"project 7: requester_approval_rules",
		"project 7: release_notify",
		"company roles were removed",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("engine log lacks the legacy warning %q", want)
		}
	}
	if strings.Contains(log, "do-not-log") {
		t.Error("the engine log quotes a stored legacy value")
	}
	if got := readStoreFacts(t, lifecycle.PathsOf(state).Store).settings[7]; got != legacyJSON {
		t.Error(legacySettingsMismatchMessage(got))
	}
}

// TestFleetCopyStarts proves the fleet-copy clause at process level: a copy
// of the existing fleet store and config starts an engine and a runner
// successfully, logs the warning lines the source carries (the config's
// disabled messaging keys, and any stored legacy company-role values), and
// leaves the schema version, the table set — the historical matrix and role
// tables included — and every project's stored settings exactly as the
// source had them. Nothing is migrated or rewritten.
//
// It is gated on BRIGADA_TEST_FLEET_STATE, the source state directory, and
// skips when unset; BRIGADA_TEST_FLEET_CONFIG optionally names the source
// machine config. Run it in the isolated container against a read-only
// snapshot of the fleet state, never against the live engine.
func TestFleetCopyStarts(t *testing.T) {
	srcState := os.Getenv("BRIGADA_TEST_FLEET_STATE")
	if srcState == "" {
		t.Skip("BRIGADA_TEST_FLEET_STATE is unset; the fleet-copy startup test runs only against a read-only fleet snapshot in the isolated container")
	}
	srcConfig := os.Getenv("BRIGADA_TEST_FLEET_CONFIG")

	bin := testsupport.BuildBrigada(t)
	state := testsupport.ShortStateDir(t)
	killEngineOnCleanup(t, state)

	// Read the source's facts and expected config warnings before copying;
	// both reads leave the source untouched.
	srcFacts := readStoreFacts(t, filepath.Join(srcState, "store.db"))
	var wantConfigWarnings []string
	configPath := ""
	if srcConfig != "" {
		cfg, err := lifecycle.LoadConfigFile(srcConfig)
		if err != nil {
			t.Fatalf("the source config does not load: %v", err)
		}
		wantConfigWarnings = cfg.Warnings
	}

	copyStoreFiles(t, srcState, state)
	if srcConfig != "" {
		configPath = filepath.Join(state, "config")
		copyFile(t, srcConfig, configPath)
	}

	startStartupRunner(t, bin, state, startupWorkerScript(t), configPath)
	waitEngineAndRunnerUp(t, state)

	log := readEngineLog(t, state)
	for _, w := range wantConfigWarnings {
		if !strings.Contains(log, w) {
			t.Errorf("engine log lacks the source config warning %q", w)
		}
	}
	// A stored legacy value earns its warning; the current fleet may carry
	// none, in which case this loop proves the clause vacuously and the
	// seeded TestLegacyStoreStarts proves it outright.
	for id, settings := range srcFacts.settings {
		for _, key := range []string{"requester_approval_rules", "release_notify"} {
			if strings.Contains(settings, `"`+key+`"`) {
				want := fmt.Sprintf("project %d: %s", id, key)
				if !strings.Contains(log, want) || !strings.Contains(log, "company roles were removed") {
					t.Errorf("engine log lacks the stored legacy warning %q", want)
				}
			}
		}
	}

	// Startup migrated nothing, dropped no historical table, and rewrote no
	// project's settings.
	copyFacts := readStoreFacts(t, lifecycle.PathsOf(state).Store)
	if copyFacts.version != srcFacts.version {
		t.Errorf("copy user_version = %d, want the source's %d (no migration)", copyFacts.version, srcFacts.version)
	}
	if !slices.Equal(copyFacts.tables, srcFacts.tables) {
		t.Errorf("copy table set changed:\n got %v\nwant %v", copyFacts.tables, srcFacts.tables)
	}
	if !slices.Contains(copyFacts.tables, "matrix_secrets") {
		t.Error("the historical matrix_secrets table is gone from the copy")
	}
	for id, settings := range srcFacts.settings {
		if copyFacts.settings[id] != settings {
			t.Error(fleetSettingsMismatchMessage(id, copyFacts.settings[id]))
		}
	}
}
