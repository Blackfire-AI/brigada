package runner

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// setTaskSetup records a setup on the task, as the engine does at the
// task's creation (§5.7).
func (e *testEnv) setTaskSetup(task int64, spec engine.SetupSpec) {
	e.t.Helper()
	spec.Command = e.sub(spec.Command)
	b, err := json.Marshal(spec)
	if err != nil {
		e.t.Fatal(err)
	}
	err = e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET setup = ? WHERE id = ?", string(b), task)
		return err
	})
	if err != nil {
		e.t.Fatalf("record the task's setup: %v", err)
	}
}

// markerLines reads a marker file one line per entry.
func markerLines(t *testing.T, dir, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// setupWorker leaves work.txt behind, and edits the key file too when the
// test asked it to (the marker "mutate").
var setupWorker = `
cat > /dev/null
echo "worker cache=[${BRIGADA_CACHE_DIR-unset}]" >> "$BRIGADA_TEST_MARKERS/order.log"
: > "$BRIGADA_TEST_MARKERS/worker-started"
echo '{"type":"tool_start","name":"Edit"}'
echo hello > work.txt
if [ -f "$BRIGADA_TEST_MARKERS/mutate" ]; then echo changed >> README.md; fi
echo '{"type":"tool_end","name":"Edit"}'
` + fakeResultScript(`{"status":"done","summary":"edited"}`)

// cacheProbe is a setup command that notes whether its cache directory
// already held what a previous run left there.
const cacheProbe = `if [ -f "$BRIGADA_CACHE_DIR/stamp" ]; then echo hit; else echo miss; : > "$BRIGADA_CACHE_DIR/stamp"; fi >> "$TEST_MARKERS_DIR/cache.log"`

func TestRunnerSetupRunsBeforeWorkerAndCheck(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	task := e.seedTask("", `echo check >> "$TEST_MARKERS_DIR/order.log"`)
	e.setTaskSetup(task, engine.SetupSpec{
		Command:        `echo "setup: $(ls | tr '\n' ' ')" >> "$TEST_MARKERS_DIR/order.log"`,
		TimeoutMinutes: 5,
	})
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))

	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond)
	defer p.stop(t)
	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })

	want := []string{
		"setup: README.md ",
		"worker cache=[unset]", // the worker never sees the cache directory
		"setup: README.md work.txt ",
		"check",
	}
	got := markerLines(t, markers, "order.log")
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("order = %q, want %q", got, want)
	}
	if check := e.checkResult(done); check.ExitCode != 0 {
		t.Errorf("check = %+v, want a pass", check)
	}
	if _, ok := e.artifacts(job)["setup_log"]; !ok {
		t.Error("no setup log artifact for a job that ran a setup")
	}
	if info, _ := e.eng.Job(e.ctx, job); info == nil || info.SetupLogID == 0 {
		t.Errorf("the job does not link its setup log: %+v", info)
	}
	e.assertNoWorktrees()
	if entries, _ := os.ReadDir(filepath.Join(e.stateDir, "setup-jobs")); len(entries) != 0 {
		t.Errorf("the job's private cache copy was left behind: %v", entries)
	}
}

func TestRunnerSetupCacheReusedAndRebuilt(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	// review.family=require keeps the one agent's reviews parked
	// (issue #126): only the work jobs may spend the setup cache here.
	e := newTestEnv(t, engine.Config{Review: engine.ReviewConfig{Family: engine.ReviewFamilyRequire}})
	e.seedProject(remote)
	markers := markerDir(t)
	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond)
	defer p.stop(t)

	run := func() {
		t.Helper()
		task := e.seedTask("", "true")
		e.setTaskSetup(task, engine.SetupSpec{Command: cacheProbe, CacheKeyFiles: []string{"README.md"}, TimeoutMinutes: 5})
		job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
		e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	}

	// First job: the cache is cold before the worker and warm for the
	// second run, since the lock file is unchanged and the first run stored
	// its copy.
	run()
	// Second job, same lock file: both runs find the entry.
	run()
	// Third job, whose worker changes the key file: the first run still
	// hits, the run before the check has another key and is cold.
	if err := os.WriteFile(filepath.Join(markers, "mutate"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	run()
	// Fourth job: the cold run before the check stored nothing, so the
	// original key's entry is still the one, and the lock file is back.
	if err := os.Remove(filepath.Join(markers, "mutate")); err != nil {
		t.Fatal(err)
	}
	run()

	want := []string{"miss", "hit", "hit", "hit", "hit", "miss", "hit", "hit"}
	if got := markerLines(t, markers, "cache.log"); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("cache log = %v, want %v", got, want)
	}
}

func TestRunnerSetupCacheNeverSharedAcrossRepositories(t *testing.T) {
	t.Parallel()
	remoteA, remoteB := newRemote(t), newRemote(t)
	// review.family=require keeps the one agent's reviews parked
	// (issue #126): only the work jobs may spend the setup cache here.
	e := newTestEnv(t, engine.Config{Review: engine.ReviewConfig{Family: engine.ReviewFamilyRequire}})
	e.seedProject(remoteA)
	markers := markerDir(t)
	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond)
	defer p.stop(t)

	for _, repo := range []string{"", remoteB} { // the project's repo, then another
		task := e.seedTask(repo, "true")
		e.setTaskSetup(task, engine.SetupSpec{Command: cacheProbe, CacheKeyFiles: []string{"README.md"}, TimeoutMinutes: 5})
		job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
		e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
	}

	// The second repository's seed has the same README, hence the same
	// key: it must still start cold.
	want := []string{"miss", "hit", "miss", "hit"}
	if got := markerLines(t, markers, "cache.log"); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("cache log = %v, want %v", got, want)
	}
	entries, err := os.ReadDir(filepath.Join(e.stateDir, "setup-cache"))
	if err != nil || len(entries) != 2 {
		t.Errorf("setup-cache holds %v (%v), want one directory per repository", entries, err)
	}
}

func TestRunnerFailedSetupIsAnInfrastructureFailure(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	clk := newManualClock()
	e := newTestEnv(t, engine.Config{Now: clk.Now})
	e.seedProject(remote)
	markers := markerDir(t)
	task := e.seedTask("", `echo check >> "$TEST_MARKERS_DIR/order.log"`)
	e.setTaskSetup(task, engine.SetupSpec{Command: "echo setup-boom; exit 7", TimeoutMinutes: 5})
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))

	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond)
	defer p.stop(t)
	failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })

	if msg := e.errorResult(failed); msg != "setup failed: exit code 7" {
		t.Errorf("error = %q, want the setup's exit code and none of its output", msg)
	}
	arts := e.artifacts(job)
	a, ok := arts["setup_log"]
	if !ok {
		t.Fatalf("a failed setup left no log artifact (have %v)", arts)
	}
	if data, _ := os.ReadFile(a.Path); !strings.Contains(string(data), "setup-boom") {
		t.Errorf("the setup log does not hold the output:\n%s", data)
	}
	if _, ok := arts["check_log"]; ok {
		t.Error("a check ran after a failed setup")
	}
	if _, err := os.Stat(filepath.Join(markers, "worker-started")); err == nil {
		t.Error("the worker started after a failed setup")
	}

	// Not a failed check, not a worker failure: the task is retried like
	// a transient error, capped, and then parked for the foreman; the
	// agent is not charged with any of it. waitParked steps the engine
	// clock over the retries' delays, so the test does not sleep for the
	// real 5s + 15s.
	e.waitParked(clk, task)
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND status = 'failed'", task); n != 3 {
		t.Errorf("failed jobs = %d, want the first run and two retries", n)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM agents WHERE health != 'ready'"); n != 0 {
		t.Errorf("%d agents were marked unhealthy by setup failures", n)
	}
	if _, err := os.Stat(filepath.Join(markers, "worker-started")); err == nil {
		t.Error("the worker started during the retries")
	}
	e.assertNoWorktrees()
}

func TestRunnerSetupTimeoutKillsTheTree(t *testing.T) {
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	task := e.seedTask("", "true")
	e.setTaskSetup(task, engine.SetupSpec{Command: `(sleep 30; : > "$TEST_MARKERS_DIR/straggler") & sleep 30`, TimeoutMinutes: 5})
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
	markerDir(t)

	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond, func(c *Config) {
		c.SetupTimeout = 300 * time.Millisecond
	})
	defer p.stop(t)
	start := time.Now()
	failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	if msg := e.errorResult(failed); !strings.HasPrefix(msg, "setup failed: timed out") {
		t.Errorf("error = %q, want a timeout", msg)
	}
	if time.Since(start) > 8*time.Second {
		t.Errorf("the timeout took %v to bite", time.Since(start))
	}
}

// TestRunnerSetupEndsWhatItLeftRunning covers a setup command that
// succeeds with a child still running in the background (§5.1): the
// job goes on, and the child dies with the setup's group instead of
// outliving it.
func TestRunnerSetupEndsWhatItLeftRunning(t *testing.T) {
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	task := e.seedTask("", "true")
	// The setup runs again for the review, and a run may be ended while
	// its child writes: each run fills a temp file and renames it into
	// its own marker, so a setup-child.* file only ever appears whole,
	// and the setup waits for that run's own marker to hold a pid.
	e.setTaskSetup(task, engine.SetupSpec{Command: `sh -c 'echo $$ > "$TEST_MARKERS_DIR/tmp-setup-child.$$"; mv "$TEST_MARKERS_DIR/tmp-setup-child.$$" "$TEST_MARKERS_DIR/setup-child.$$"; sleep 60' >/dev/null 2>&1 </dev/null &
child=$!
while [ ! -s "$TEST_MARKERS_DIR/setup-child.$child" ]; do sleep 0.01; done`, TimeoutMinutes: 5})
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))

	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond)
	defer p.stop(t)
	e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })

	// Read only complete markers: a run's rename puts a whole pid in
	// place, and every setup run leaves one marker behind.
	var pids []int
	e.waitUntil("every setup-child marker to hold a pid", func() bool {
		var ok bool
		pids, ok = markerPIDsUnder(markers, "setup-child.")
		return ok
	})
	for _, pid := range pids {
		waitProcGone(t, pid, "the setup's background child")
	}
}

// TestRunnerSetupPassesWithStragglerHoldingOutput covers a setup command
// that ends 0 on its own but leaves a background process holding its
// output pipes (no redirection): the setup is a pass, the note is in its
// captured output, and the process dies with the setup's group.
func TestRunnerSetupPassesWithStragglerHoldingOutput(t *testing.T) {
	remote := newRemote(t)
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	markers := markerDir(t)
	task := e.seedTask("", "true")
	// No redirection: the straggler holds the setup's pipes, so a run
	// ends only when the WaitDelay grace closes them. Each run writes
	// its straggler's pid to its own marker, whole (as above).
	e.setTaskSetup(task, engine.SetupSpec{Command: `sh -c 'echo $$ > "$TEST_MARKERS_DIR/tmp-straggler.$$"; mv "$TEST_MARKERS_DIR/tmp-straggler.$$" "$TEST_MARKERS_DIR/straggler.$$"; exec sleep 60' &
echo setup-done`, TimeoutMinutes: 5})
	job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))

	p := e.startRunner(writeWorkerScript(t, setupWorker), 100*time.Millisecond)
	defer p.stop(t)
	done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" || j.Status == "failed" })
	if done.Status != "done" {
		t.Fatalf("job = %s (%s), want the setup to pass", done.Status, e.errorResult(done))
	}

	// Both runs (before the worker and before the check) left a marker:
	// each straggler died with its run's group.
	var pids []int
	e.waitUntil("every straggler marker to hold a pid", func() bool {
		var ok bool
		pids, ok = markerPIDsUnder(markers, "straggler.")
		return ok
	})
	for _, pid := range pids {
		waitProcGone(t, pid, "the setup's background straggler")
	}

	// The note is visible in the setup's captured output, the log
	// artifact.
	a, ok := e.artifacts(job)["setup_log"]
	if !ok {
		t.Fatal("no setup log artifact")
	}
	data, err := os.ReadFile(a.Path)
	if err != nil {
		t.Fatal(err)
	}
	assertStragglerNote(t, string(data))
}

// markerPIDsUnder reads the pids of every marker named with the prefix,
// reporting false while any of them is absent, empty or half-written,
// so a caller can poll until the set is complete.
func markerPIDsUnder(markers, prefix string) ([]int, bool) {
	names, err := filepath.Glob(filepath.Join(markers, prefix+"*"))
	if err != nil || len(names) == 0 {
		return nil, false
	}
	pids := make([]int, 0, len(names))
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, false
		}
		pids = append(pids, pid)
	}
	return pids, true
}

func TestSetupCacheKey(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := func(spec engine.SetupSpec) (string, bool) {
		t.Helper()
		k, ok, err := setupCacheKey(dir, &spec)
		if err != nil {
			t.Fatal(err)
		}
		return k, ok
	}
	spec := engine.SetupSpec{Command: "npm ci", CacheKeyFiles: []string{"lock.json"}}
	absent, cacheable := key(spec)
	if !cacheable {
		t.Fatal("a setup with key files is not cacheable")
	}
	write("lock.json", "v1")
	v1, _ := key(spec)
	write("lock.json", "v2")
	v2, _ := key(spec)
	if absent == v1 || v1 == v2 {
		t.Errorf("keys do not follow the file: absent=%s v1=%s v2=%s", absent, v1, v2)
	}
	other := spec
	other.Command = "npm install"
	if k, _ := key(other); k == v2 {
		t.Error("the key ignores the command text")
	}
	if _, cacheable := key(engine.SetupSpec{Command: "npm ci"}); cacheable {
		t.Error("a setup that names no key file got a cache")
	}
	if _, _, err := setupCacheKey(dir, &engine.SetupSpec{Command: "x", CacheKeyFiles: []string{"../escape"}}); err == nil {
		t.Error("a key file outside the repository was accepted")
	}
}

func TestPruneSetupCacheBounds(t *testing.T) {
	repoDir := t.TempDir()
	now := time.Now()
	for i, age := range []time.Duration{time.Hour, 2 * time.Hour, 3 * time.Hour, 4 * time.Hour, 40 * 24 * time.Hour} {
		p := filepath.Join(repoDir, string(rune('a'+i)))
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	pruneSetupCache(repoDir, now)
	left, _ := os.ReadDir(repoDir)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "a,b,c" {
		t.Errorf("entries left = %v, want the three most recent", names)
	}
}
