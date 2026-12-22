package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/lifecycle"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// startSettingsEngine runs a real engine in-process and returns its
// state directory.
func startSettingsEngine(t *testing.T) (context.Context, string) {
	t.Helper()
	state := testsupport.ShortStateDir(t)
	seedMigratedStore(t, lifecycle.PathsOf(state).Store)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.Run(ctx, lifecycle.Config{StateDir: state, Idle: time.Minute}) }()
	t.Cleanup(func() {
		cancel()
		// Run returns only after its plan-file mirror's in-flight git
		// push has ended, so waiting here keeps that git clear of the
		// temp dirs removed after this cleanup. The ceiling is loose:
		// a loaded machine takes its time, and a stuck engine is still
		// reported.
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the engine stopped with an error: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("the engine did not stop")
		}
	})
	socket := lifecycle.PathsOf(state).Socket
	deadline := time.Now().Add(10 * time.Second)
	for !lifecycle.EngineRunning(ctx, socket) {
		if time.Now().After(deadline) {
			t.Fatal("the engine did not answer in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ctx, state
}

// tailDefaults are the environment step's settings (§5.7, §5.8), the
// foreman wake budget (§4.3) and the project instructions (§5.9) at
// their defaults, the last lines of every settings print.
const tailDefaults = "setup=none (default)\n" + "setup_cache_key_files=none (default)\n" + "setup_timeout_minutes=15 (default)\n" + "check_timeout_minutes=10 (default)\n" + "check_max_parallel=none (default)\n" +
	"extra_repos=none (default)\n" + "foreman_rotate_tokens=400000 (default)\n" + "foreman_wakes_per_day=20 (default)\n" + "plan_files=on (default)\n" + "plan_file_branch=brigada/plans (default)\n" +
	"branch_retention_days=7 (default)\n" + "tracker=auto (default)\n" + "tracker_url=none (default)\n" + "tracker_public=false (default)\n" + "instructions=none (default)\n" +
	"amendment_growth_max_pct=0 (default)\n" +
	"instructions_base=none (default)\n" + "skills_dir=.brigada/skills (default)\n"

// gateDefaults are the pre-approved tool grants, the gates and land
// rules (§6.3), the plan review (§6.2) and the retro offer's threshold
// (§14.1) at their defaults, printed
// between the approval keys and default_check.
const gateDefaults = "approval_tool_grants=none (default)\n" + "requester_approval_rules=none (default)\n" + "gate_plan=auto (default)\n" + "gate_land=auto (default)\n" + "gate_push=auto (default)\n" +
	"plan_review=true (default)\n" + "plan_review.tier=standard (default)\n" + "plan_review.effort=medium (default)\n" +
	"approval_tiers=none (default)\n" + "approval_restarted=false (default)\n" + "approval_retro=false (default)\n" + "require_issue=false (default)\n" +
	"land_target=main (default)\n" + "after_land=none (default)\n" + "land_ready=none (default)\n" + "land_batch_max=5 (default)\n" + "gate_release=never (default)\n" + "after_release_label=git (default)\n" + "release_notify=none (default)\n" + "after_release=none (default)\n" + "release_ci_timeout_minutes=60 (default)\n" + "release_required_checks=none (default)\n" +
	"retro_min_tasks=0 (default)\n"

// guidanceDefaults is the per-role block and skills line `project show`
// prints after the settings (§5.9) for a project that configured none of
// them: every role not configured — at run time the engine never falls
// back to a text in the binary — so each shows its state alone, with no
// size, digest, generated-from or edited flag (§5.9 'Visible').
const guidanceDefaults = "instructions.foreman: not configured, file none\n" +
	"instructions.plan_review: not configured, file none\n" +
	"instructions.worker: not configured, file none\n" +
	"instructions.reviewer: not configured, file none\n" +
	"skills: none imported\n"

const validSettingKeys = "approval_max_tasks, approval_budget, approval_classes, approval_protected_paths, approval_tool_grants, requester_approval_rules, gate_plan, gate_land, gate_push, plan_review, plan_review.tier, plan_review.effort, approval_tiers, approval_restarted, approval_retro, require_issue, land_target, after_land, land_ready, land_batch_max, gate_release, after_release_label, release_notify, after_release, release_ci_timeout_minutes, release_required_checks, retro_min_tasks, default_check, worker_tools, setup, setup_cache_key_files, setup_timeout_minutes, check_timeout_minutes, check_max_parallel, extra_repos, foreman_rotate_tokens, foreman_wakes_per_day, plan_files, plan_file_branch, branch_retention_days, tracker, tracker_url, tracker_public, instructions, amendment_growth_max_pct"

// TestProjectSettingsGolden covers project set and show: the defaults,
// one override, the reset, and the usage errors for a bad key and value.
func TestProjectSettingsGolden(t *testing.T) {
	// project show reads the working directory's repository; run outside one.
	t.Chdir(t.TempDir())
	ctx, state := startSettingsEngine(t)
	repo := "https://example.invalid/settings.git"

	do := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		// Flags precede the key=value pairs: the first positional ends them.
		full := append([]string{args[0], args[1], "--state-dir", state}, args[2:]...)
		code := run(ctx, full, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	// No project yet: show says so.
	if code, _, stderr := do("project", "show", "--repo", repo); code != 1 || !strings.Contains(stderr, "no project for repo "+repo) {
		t.Fatalf("show without a project: code %d, stderr %q", code, stderr)
	}

	// An override creates the project; the others stay defaults.
	code, stdout, stderr := do("project", "set", "--repo", repo, "approval_protected_paths=infra/**+db/*.sql")
	if code != 0 {
		t.Fatalf("set exit = %d, stderr = %q", code, stderr)
	}
	want := "approval_max_tasks=0 (default)\n" +
		"approval_budget=none (default)\n" +
		"approval_classes=implement+review+answer (default)\n" +
		"approval_protected_paths=infra/**+db/*.sql (set)\n" +
		gateDefaults +
		"default_check=none (default)\n" +
		"worker_tools=agent default (default)\n" + tailDefaults
	if stdout != want {
		t.Fatalf("set printed %q, want %q", stdout, want)
	}

	// Show reads the same back.
	if code, stdout, stderr = do("project", "show", "--repo", repo); code != 0 || stdout != want+guidanceDefaults {
		t.Fatalf("show = %d %q (stderr %q), want %q", code, stdout, stderr, want)
	}

	// Two keys at once; an unnamed key keeps its value.
	code, stdout, stderr = do("project", "set", "--repo", repo, "approval_max_tasks=5", "approval_budget=2000000+$5.50")
	want = "approval_max_tasks=5 (set)\n" +
		"approval_budget=2000000+$5.5 (set)\n" +
		"approval_classes=implement+review+answer (default)\n" +
		"approval_protected_paths=infra/**+db/*.sql (set)\n" +
		gateDefaults +
		"default_check=none (default)\n" +
		"worker_tools=agent default (default)\n" + tailDefaults
	if code != 0 || stdout != want {
		t.Fatalf("second set = %d %q (stderr %q), want %q", code, stdout, stderr, want)
	}

	// An empty value resets to the default.
	code, stdout, stderr = do("project", "set", "--repo", repo, "approval_max_tasks=", "approval_budget=", "approval_classes=", "approval_protected_paths=")
	want = "approval_max_tasks=0 (default)\n" +
		"approval_budget=none (default)\n" +
		"approval_classes=implement+review+answer (default)\n" +
		"approval_protected_paths=none (default)\n" +
		gateDefaults +
		"default_check=none (default)\n" +
		"worker_tools=agent default (default)\n" + tailDefaults
	if code != 0 || stdout != want {
		t.Fatalf("reset = %d %q (stderr %q), want %q", code, stdout, stderr, want)
	}

	// A bad key is a usage error naming the valid keys and the help command.
	code, _, stderr = do("project", "set", "--repo", repo, "approval_max=3")
	wantErr := `brigada: invalid project setting: unknown key "approval_max"; valid keys: ` + validSettingKeys + "\nRun 'brigada project set --help' for usage.\n"
	if code != 2 || stderr != wantErr {
		t.Fatalf("bad key = %d %q, want 2 %q", code, stderr, wantErr)
	}

	// A bad value is a usage error naming what the key takes and the help command.
	code, _, stderr = do("project", "set", "--repo", repo, "approval_max_tasks=many")
	wantErr = `brigada: invalid project setting: approval_max_tasks takes an integer (0 = off, the default; negative = off too; the other rules still apply), got "many"; valid keys: ` + validSettingKeys + "\nRun 'brigada project set --help' for usage.\n"
	if code != 2 || stderr != wantErr {
		t.Fatalf("bad value = %d %q, want 2 %q", code, stderr, wantErr)
	}

	// Nothing was stored by the refused calls.
	if code, stdout, _ = do("project", "show", "--repo", repo); code != 0 || strings.Contains(stdout, "(set)") {
		t.Fatalf("show after refusals = %d %q, want all defaults", code, stdout)
	}

	// A pair without "=" and a set without pairs are usage errors too.
	if code, _, stderr = do("project", "set", "--repo", repo, "approval_max_tasks"); code != 2 || !strings.Contains(stderr, "key=value") {
		t.Fatalf("no equals = %d %q", code, stderr)
	}
	if code, _, stderr = do("project", "set", "--repo", repo); code != 2 || !strings.Contains(stderr, "valid keys: approval_max_tasks") {
		t.Fatalf("no pairs = %d %q", code, stderr)
	}
}

// TestProjectSettingsGates covers the gate and land keys (§6.3): a set
// and show round-trip, the reset, and the refusals for bad values.
func TestProjectSettingsGates(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	repo := "https://example.invalid/gates.git"
	do := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		full := append([]string{args[0], args[1], "--state-dir", state}, args[2:]...)
		code := run(ctx, full, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	code, stdout, stderr := do("project", "set", "--repo", repo,
		"gate_plan=ask", "gate_land=ask", "gate_push=never",
		"approval_tiers=light+heavy", "approval_restarted=true", "approval_retro=true",
		"land_target=brigada/landed", "after_land=make announce", "land_ready=.brigada/land-ready.sh",
		"retro_min_tasks=4")
	if code != 0 {
		t.Fatalf("set exit = %d, stderr = %q", code, stderr)
	}
	for _, line := range []string{
		"gate_plan=ask (set)\n", "gate_land=ask (set)\n", "gate_push=never (set)\n",
		"approval_tiers=light+heavy (set)\n", "approval_restarted=true (set)\n", "approval_retro=true (set)\n",
		"land_target=brigada/landed (set)\n", "after_land=make announce (set)\n",
		"land_ready=.brigada/land-ready.sh (set)\n", "retro_min_tasks=4 (set)\n",
	} {
		if !strings.Contains(stdout, line) {
			t.Errorf("set printed %q, want the line %q", stdout, line)
		}
	}
	if code, stdout, _ = do("project", "show", "--repo", repo); code != 0 || !strings.Contains(stdout, "gate_push=never (set)") {
		t.Fatalf("show = %d %q", code, stdout)
	}

	// An empty value resets each key to its default.
	if code, stdout, stderr = do("project", "set", "--repo", repo,
		"gate_plan=", "gate_land=", "gate_push=", "approval_tiers=",
		"approval_restarted=", "approval_retro=", "land_target=", "after_land=", "land_ready=", "retro_min_tasks="); code != 0 {
		t.Fatalf("reset = %d %q", code, stderr)
	}
	for _, line := range strings.Split(gateDefaults, "\n") {
		if line == "" {
			continue
		}
		if !strings.Contains(stdout, line) {
			t.Errorf("reset printed %q, want the default line %q", stdout, line)
		}
	}

	// Bad values are usage errors naming what the key takes.
	for _, pair := range []string{
		"gate_plan=maybe", "gate_land=never", "gate_push=always",
		"approval_tiers=huge", "approval_restarted=maybe", "approval_retro=maybe", "land_target=bad..name",
		"retro_min_tasks=2.5", "retro_min_tasks=some",
	} {
		if code, _, stderr = do("project", "set", "--repo", repo, pair); code != 2 || !strings.Contains(stderr, "invalid project setting") {
			t.Fatalf("set %s = %d %q, want a usage refusal", pair, code, stderr)
		}
	}

	// A negative retro_min_tasks is off, as 0 is, and shown as set.
	if code, stdout, stderr = do("project", "set", "--repo", repo, "retro_min_tasks=-1"); code != 0 || !strings.Contains(stdout, "retro_min_tasks=-1 (set)\n") {
		t.Fatalf("set retro_min_tasks=-1 = %d %q (stderr %q)", code, stdout, stderr)
	}
}

// TestProjectSettingsDefaultRepo takes the repo from the working
// directory's origin.
func TestProjectSettingsDefaultRepo(t *testing.T) {
	ctx, state := startSettingsEngine(t)
	repo := "https://example.invalid/origin.git"
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", repo}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git %v: %v: %s", args, err, out)
		}
	}
	t.Chdir(dir)
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"project", "set", "--state-dir", state, "approval_max_tasks=-1"}, &stdout, &stderr); code != 0 {
		t.Fatalf("set exit = %d, stderr = %q", code, stderr.String())
	}
	stdout.Reset()
	if code := run(ctx, []string{"project", "show", "--repo", repo, "--state-dir", state}, &stdout, &stderr); code != 0 ||
		!strings.HasPrefix(stdout.String(), "approval_max_tasks=-1 (set)\n") {
		t.Fatalf("show = %d %q, stderr %q", code, stdout.String(), stderr.String())
	}
}

// TestProjectSettingsLegacyCompanyRoleKeys refuses every direct set of the
// removed role settings, an empty value included, while their defaults stay
// visible through SettingKeys.
func TestProjectSettingsLegacyCompanyRoleKeys(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	repo := "https://example.invalid/requester.git"
	for _, key := range []string{"requester_approval_rules", "release_notify"} {
		for _, value := range []string{"", "classes", "not a valid legacy value"} {
			var stdout, stderr bytes.Buffer
			code := run(ctx, []string{"project", "set", "--state-dir", state, "--repo", repo, key + "=" + value}, &stdout, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), key+" can no longer be set") || !strings.Contains(stderr.String(), "company roles were removed") {
				t.Errorf("set %s=%q = %d %q (stderr %q), want the removal refusal", key, value, code, stdout.String(), stderr.String())
			}
		}
	}
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"project", "set", "--help"}, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), "company roles were removed") || strings.Contains(stdout.String(), "issues.write") {
		t.Errorf("project set help = %d %q (stderr %q), want the legacy removal contract", code, stdout.String(), stderr.String())
	}
}

// TestProjectShowFlagsUnknownApprovalClass: an approval_classes value
// stored with a name outside the class table (written directly in the
// store, in its own list format, as data from before the list closed)
// is shown as stored, and project show flags the unknown name on a
// line of its own (§6.3 "Stored classes"); nothing rewrites the value.
func TestProjectShowFlagsUnknownApprovalClass(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, state := startSettingsEngine(t)
	repo := "https://example.invalid/classes.git"
	do := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		full := append([]string{args[0], args[1], "--state-dir", state}, args[2:]...)
		code := run(ctx, full, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	if code, _, stderr := do("project", "set", "--repo", repo, "approval_max_tasks=5"); code != 0 {
		t.Fatalf("set = %d, stderr %q", code, stderr)
	}
	st, err := store.Open(context.Background(), lifecycle.PathsOf(state).Store)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	defer st.Close()
	write := func(value string) {
		t.Helper()
		if err := st.Update(context.Background(), func(tx *sql.Tx) error {
			// The store holds this test's one project.
			res, err := tx.Exec(`UPDATE projects SET settings = json_set(settings, '$.approval_classes', json(?))`, value)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return fmt.Errorf("updated %d projects (%v), want 1", n, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("write approval_classes: %v", err)
		}
	}
	write(`["implement", "review", "answer", "spike"]`)
	code, stdout, stderr := do("project", "show", "--repo", repo)
	want := "approval_classes=implement+review+answer+spike (set)\n  spike (unknown class: no effect; remove it)\n"
	if code != 0 || !strings.Contains(stdout, want) {
		t.Fatalf("show = %d %q (stderr %q), want %q", code, stdout, stderr, want)
	}
	if n := strings.Count(stdout, "unknown class"); n != 1 {
		t.Errorf("show flags %d names, want spike alone", n)
	}
	var stored string
	if err := st.Update(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT json_extract(settings, '$.approval_classes') FROM projects`).Scan(&stored)
	}); err != nil {
		t.Fatal(err)
	}
	if stored != `["implement","review","answer","spike"]` {
		t.Errorf("stored approval_classes = %s, want the value untouched", stored)
	}

	// A value of table classes alone flags nothing.
	write(`["implement", "answer"]`)
	if code, stdout, _ = do("project", "show", "--repo", repo); code != 0 || strings.Contains(stdout, "unknown class") {
		t.Errorf("show = %d %q, want no flag", code, stdout)
	}
}

// TestProjectSettingsRequireIssue covers require_issue on the CLI (§6.1):
// set, show and help name it, a bad value is a usage refusal, and a set
// that leaves it on with no tracker to read is applied with the warning,
// whichever of require_issue and tracker the set names.
func TestProjectSettingsRequireIssue(t *testing.T) {
	_, state := startSettingsEngine(t)
	const repo = "https://example.invalid/issues.git"
	knownProject(t, state, repo)
	const warning = "warning: every new implement task will be refused until a tracker is set\n"
	do := func(verb string, pairs ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		args := append([]string{"project", verb, "--state-dir", state, "--repo", repo, "--no-start"}, pairs...)
		code := run(context.Background(), args, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	// No tracker on a repository off GitHub: the check would fail closed.
	if code, out, errOut := do("set", "require_issue=true"); code != 0 || !strings.Contains(out, "require_issue=true (set)\n") || errOut != warning {
		t.Fatalf("set on, no tracker: %d\nstdout: %s\nstderr: %q", code, out, errOut)
	}
	if code, out, errOut := do("set", "tracker=gitea", "tracker_url=https://forge.example.invalid"); code != 0 || errOut != "" {
		t.Fatalf("set gitea: %d %s %q", code, out, errOut)
	}
	if code, out, errOut := do("show"); code != 0 || !strings.Contains(out, "require_issue=true (set)\n") || errOut != "" {
		t.Fatalf("show: %d\nstdout: %s\nstderr: %q", code, out, errOut)
	}
	// The other direction: tracker none while it is on.
	if code, _, errOut := do("set", "tracker=none"); code != 0 || errOut != warning {
		t.Fatalf("set tracker none: %d %q", code, errOut)
	}
	// Off, the tracker change earns nothing.
	if code, out, errOut := do("set", "require_issue=false"); code != 0 || !strings.Contains(out, "require_issue=false (set)\n") || errOut != "" {
		t.Fatalf("set off: %d %s %q", code, out, errOut)
	}
	if code, _, errOut := do("set", "require_issue=maybe"); code != 2 || !strings.Contains(errOut, "require_issue takes true or false") {
		t.Fatalf("set maybe: %d %q", code, errOut)
	}
	if code, out, _ := do("set", "--help"); code != 0 || !strings.Contains(out, "require_issue=true makes every new implement task name an open issue") {
		t.Fatalf("help: %d %s", code, out)
	}
}
