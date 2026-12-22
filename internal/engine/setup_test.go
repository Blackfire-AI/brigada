package engine

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

const setupFile = "setup: npm ci --cache \"$BRIGADA_CACHE_DIR\"\n" +
	"setup_cache_key_files: [package-lock.json, .nvmrc]\n" +
	"setup_timeout_minutes: 20\n"

func TestSetupKeysParse(t *testing.T) {
	cfg, err := ParseProjectConfig(cfgFile(setupFile))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		SettingSetup:              `"npm ci --cache \"$BRIGADA_CACHE_DIR\""`,
		SettingSetupCacheKeyFiles: `["package-lock.json",".nvmrc"]`,
		SettingSetupTimeout:       `20`,
	}
	for k, w := range want {
		if got := string(cfg.Values[k]); got != w {
			t.Errorf("%s = %s, want %s", k, got, w)
		}
	}
	for name, body := range map[string]string{
		"setup list":            "setup: [a, b]\n",
		"setup empty":           "setup:\n",
		"timeout zero":          "setup_timeout_minutes: 0\n",
		"timeout quoted":        "setup_timeout_minutes: \"5\"\n",
		"timeout word":          "setup_timeout_minutes: soon\n",
		"key file absolute":     "setup_cache_key_files: [/etc/passwd]\n",
		"key file home":         "setup_cache_key_files: [\"~/x\"]\n",
		"key file out of repo":  "setup_cache_key_files: [../x]\n",
		"key files empty list":  "setup_cache_key_files: []\n",
		"nested setup (design)": "setup:\n  command: x\n",
	} {
		if _, err := ParseProjectConfig(cfgFile(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSetupImportShowAndProvenance(t *testing.T) {
	e := newEnv(t)
	res := e.importCfg(cfgFile(setupFile), false)
	if res.NeedsConfirm || len(res.Applied) != 3 {
		t.Fatalf("result = %+v, want the three setup keys applied", res)
	}
	got, err := e.eng.ProjectSettings(e.ctx, envRepo)
	if err != nil || got == nil {
		t.Fatalf("read: %+v %v", got, err)
	}
	hash := ConfigHash(cfgFile(setupFile))
	for k, v := range map[string]string{
		SettingSetup:              `npm ci --cache "$BRIGADA_CACHE_DIR"`,
		SettingSetupCacheKeyFiles: "package-lock.json+.nvmrc",
		SettingSetupTimeout:       "20",
	} {
		s := settingOf(t, *got, k)
		if s.Value != v || s.Source != SourceImported || s.Hash != hash || s.Default {
			t.Errorf("%s = %+v, want %q imported from %s", k, s, v, hash)
		}
	}

	// A local override of the command wins over a later file and keeps its
	// provenance apart from the keys still imported.
	e.set(map[string]string{SettingSetup: "make deps"})
	res = e.importCfg(cfgFile(setupFile+"default_check: make test\n"), false)
	if len(res.Conflicts) != 1 || res.Conflicts[0].Key != SettingSetup || res.Conflicts[0].Old != "make deps" {
		t.Fatalf("conflicts = %+v, want the local setup kept", res.Conflicts)
	}
	got, _ = e.eng.ProjectSettings(e.ctx, envRepo)
	if s := settingOf(t, *got, SettingSetup); s.Source != SourceLocal || s.Value != "make deps" {
		t.Errorf("setup = %+v, want the local override", s)
	}
	if s := settingOf(t, *got, SettingSetupTimeout); s.Source != SourceImported {
		t.Errorf("setup_timeout_minutes = %+v, want still imported", s)
	}

	// A file that drops a key the import set returns it to the default.
	e.importCfg(cfgFile("setup_cache_key_files: [package-lock.json, .nvmrc]\n"), false)
	got, _ = e.eng.ProjectSettings(e.ctx, envRepo)
	if s := settingOf(t, *got, SettingSetupTimeout); !s.Default || s.Value != "15" {
		t.Errorf("setup_timeout_minutes = %+v, want the default 15", s)
	}

	// project set refuses what the file would.
	for _, bad := range []map[string]string{
		{SettingSetupTimeout: "0"},
		{SettingSetupCacheKeyFiles: "../lock"},
		{SettingSetupCacheKeyFiles: "/abs"},
	} {
		if _, err := e.eng.SetProjectSettings(e.ctx, envRepo, bad); err == nil {
			t.Errorf("project set %v accepted", bad)
		}
	}
}

func TestTaskRecordsTheSetupAtCreation(t *testing.T) {
	e := newEnv(t)
	e.set(map[string]string{SettingApprovalMaxTasks: "-1"})
	none := e.createPlan([]PlanTask{{Spec: "a"}})
	if got := e.str("SELECT COALESCE(setup, '') FROM tasks WHERE id = ?", none.Tasks[0].TaskID); got != "" {
		t.Errorf("no setting: task setup = %q, want none", got)
	}
	e.importCfg(cfgFile(setupFile), false)
	res := e.createPlan([]PlanTask{{Spec: "b"}})
	rec := e.str("SELECT COALESCE(setup, '') FROM tasks WHERE id = ?", res.Tasks[0].TaskID)
	var spec SetupSpec
	if err := json.Unmarshal([]byte(rec), &spec); err != nil {
		t.Fatalf("setup record %q: %v", rec, err)
	}
	if spec.Command != `npm ci --cache "$BRIGADA_CACHE_DIR"` || spec.TimeoutMinutes != 20 ||
		strings.Join(spec.CacheKeyFiles, ",") != "package-lock.json,.nvmrc" ||
		spec.Source != SourceImported || spec.Hash != ConfigHash(cfgFile(setupFile)) {
		t.Errorf("recorded setup = %+v, want the imported setting with its source and hash", spec)
	}

	// A later change leaves the recorded task alone; a task made after it
	// records the new value, with the default timeout.
	e.set(map[string]string{SettingSetup: "make deps", SettingSetupTimeout: ""})
	if got := e.str("SELECT setup FROM tasks WHERE id = ?", res.Tasks[0].TaskID); got != rec {
		t.Errorf("task setup after a setting change = %q, want %q", got, rec)
	}
	am := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Spec: "c"}}})
	var later SetupSpec
	if err := json.Unmarshal([]byte(e.str("SELECT setup FROM tasks WHERE id = ?", am.Added[0].TaskID)), &later); err != nil {
		t.Fatal(err)
	}
	if later.Command != "make deps" || later.TimeoutMinutes != defaultSetupTimeoutMinutes || later.Source != SourceLocal {
		t.Errorf("later task setup = %+v, want the local command and the default timeout", later)
	}

	// The lease grant carries the record, not the project's setting.
	r := e.agented("author", "fam", "implement")
	e.cancel(e.int("SELECT id FROM jobs WHERE task_id = ?", none.Tasks[0].TaskID))
	g := e.leaseAny(r)
	if g == nil || g.TaskID != res.Tasks[0].TaskID || g.Setup == nil || g.Setup.Command != spec.Command {
		t.Fatalf("grant = %+v, want the recorded setup of task %d", g, res.Tasks[0].TaskID)
	}
}

func TestSetupFailureIsRetriedAsInfrastructure(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "fam", "implement")
	e.submit(e.work())
	fail := func() *LeaseGrant {
		g := e.leaseAny(author)
		if g == nil {
			t.Fatal("nothing to lease")
		}
		if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
			t.Fatalf("complete = %s", ans)
		}
		return g
	}
	for i := 1; i <= setupRetries; i++ {
		fail()
		if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskReady {
			t.Fatalf("after setup failure %d: task state = %s, want ready (retried)", i, state)
		}
		// The retry waits out the growing delay before it may be leased.
		e.clock.Advance(retryDelayFor(i))
	}
	if n := e.countEvents(evTaskFailed); n != 0 {
		t.Errorf("task_failed events = %d, want none while retries remain", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1", e.task); n != setupRetries {
		t.Errorf("retry jobs = %d, want %d", n, setupRetries)
	}
	// The retries are spent: the foreman judges it.
	fail()
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Errorf("task state = %s, want needs_foreman once the retries are out", state)
	}
	if n := e.countEvents(evTaskFailed); n != 1 {
		t.Errorf("task_failed events = %d, want one", n)
	}
	// Neither agent health nor a fix round is charged: three failed jobs
	// on one agent are past the failure streak.
	if h := e.str("SELECT health FROM agents WHERE id = ?", e.agentOf(author)); h != "ready" {
		t.Errorf("agent health = %s, want ready", h)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix'", e.task); n != 0 {
		t.Errorf("fix jobs = %d, want none", n)
	}
}

// TestSetupRetrySpendsNoRestart: a setup retry is a fresh attempt the
// restart cap neither gates nor counts (§5.7). With one restart left,
// a setup failure is retried, and the retried work job's transient
// failure still gets its automatic restart on another agent — the
// restart the setup retry did not spend.
func TestSetupRetrySpendsNoRestart(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "fam", "implement")
	other := e.agented("other", "fam2", "implement")
	e.submit(e.work())
	e.exec(`UPDATE tasks SET caps = '{"restart":1}' WHERE id = ?`, e.task)
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskReady {
		t.Fatalf("after the setup failure: task state = %s, want ready (retried)", state)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1 AND retry = 1", e.task); n != 1 {
		t.Fatalf("setup retry jobs = %d, want 1 marked retry", n)
	}
	if p, ok := e.eventPayloadOf(evTaskRestarted); !ok || p.RestartClass != restartSetupRetry {
		t.Errorf("restart event = %+v (%t), want the setup retry's class", p, ok)
	}
	e.clock.Advance(retryDelayFor(1))
	g = e.leaseAny(author)
	if g == nil {
		t.Fatal("the setup retry was not leased")
	}
	if ans := e.complete(g, Completion{Error: "server error", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskReady {
		t.Fatalf("after the transient failure: task state = %s, want ready (restarted on another agent)", state)
	}
	if pin := e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE task_id = ? ORDER BY id DESC LIMIT 1", e.task); pin != e.agentOf(other) {
		t.Errorf("the restart's pin = %d, want the other agent %d", pin, e.agentOf(other))
	}
}

// TestSetupRetryIgnoresASpentRestartCap: with no restart left, a setup
// failure is still retried — the retry is not the restart cap's.
func TestSetupRetryIgnoresASpentRestartCap(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "fam", "implement")
	e.submit(e.work())
	e.exec(`UPDATE tasks SET caps = '{"restart":0}' WHERE id = ?`, e.task)
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("nothing to lease")
	}
	if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskReady {
		t.Errorf("task state = %s, want ready: the setup retry spends no restart", state)
	}
}

func TestGrantsCarryTheCheckTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  bool
		want int
	}{{"project value", true, 25}, {"default", false, 10}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			reviewer := e.agented("reviewer", "google", "implement", "review")
			if tc.set {
				e.set(map[string]string{SettingCheckTimeout: "25"})
			}
			e.submit(e.work())
			g := e.leaseAny(author)
			if g == nil || g.CheckTimeoutMinutes != tc.want {
				t.Fatalf("work grant = %+v, want check timeout %d", g, tc.want)
			}
			if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
				t.Fatal(ans)
			}
			e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
			l := e.leaseGit(author)
			if l == nil || l.Kind != KindLand || l.CheckTimeoutMinutes != tc.want {
				t.Fatalf("land grant = %+v, want check timeout %d", l, tc.want)
			}
		})
	}
}

// TestGrantsCarryTheCheckMaxParallel: the work grant and the land grant
// carry the project's check_max_parallel, and 0 — no cap of the project's
// own — when the project sets none.
func TestGrantsCarryTheCheckMaxParallel(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  bool
		want int
	}{{"project value", true, 2}, {"unset", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			reviewer := e.agented("reviewer", "google", "implement", "review")
			if tc.set {
				e.set(map[string]string{SettingCheckMaxParallel: "2"})
			}
			e.submit(e.work())
			g := e.leaseAny(author)
			if g == nil || g.CheckMaxParallel != tc.want {
				t.Fatalf("work grant = %+v, want check max parallel %d", g, tc.want)
			}
			if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
				t.Fatal(ans)
			}
			e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
			l := e.leaseGit(author)
			if l == nil || l.Kind != KindLand || l.CheckMaxParallel != tc.want {
				t.Fatalf("land grant = %+v, want check max parallel %d", l, tc.want)
			}
		})
	}
}

// projectCheckMaxParallelTx reads the row as the view shows it: the
// positive integer the project sets, 0 for unset or any other value.
func TestProjectCheckMaxParallelTx(t *testing.T) {
	e := newEnv(t)
	read := func() int {
		t.Helper()
		var n int
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			var err error
			if n, err = projectCheckMaxParallelTx(tx, e.project); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := read(); n != 0 {
		t.Errorf("unset = %d, want 0: no cap of the project's own", n)
	}
	e.set(map[string]string{SettingCheckMaxParallel: "12"})
	if n := read(); n != 12 {
		t.Errorf("set 12 = %d, want 12", n)
	}
	for _, row := range []string{`{"check_max_parallel":0}`, `{"check_max_parallel":-2}`, `{"check_max_parallel":"2"}`, `{"check_max_parallel":1.5}`} {
		e.exec(`UPDATE projects SET settings = ? WHERE id = ?`, row, e.project)
		if n := read(); n != 0 {
			t.Errorf("row %s = %d, want 0: no cap of the project's own", row, n)
		}
	}
}
