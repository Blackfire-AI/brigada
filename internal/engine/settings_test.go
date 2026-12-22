package engine

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
)

const envRepo = "https://example.invalid/brigada.git"

// set applies key=value pairs the way the CLI sends them.
func (e *env) set(values map[string]string) ProjectSettings {
	e.t.Helper()
	got, err := e.eng.SetProjectSettings(e.ctx, envRepo, values)
	if err != nil {
		e.t.Fatalf("set settings %v: %v", values, err)
	}
	return got
}

// The approval limit reads what SetProjectSettings wrote: every value
// the CLI's parser accepts is one the limit understands.
func TestApprovalReadsWrittenSettings(t *testing.T) {
	t.Run("zero is off, the default", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalMaxTasks: "0"})
		e.assertRuns(e.createPlan(nTasks(9)), 9)
	})
	t.Run("a budget holds by spend", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalBudget: "1000000"})
		e.assertRuns(e.createPlan(nTasks(1)), 1) // a new plan has spent nothing
	})
	t.Run("negative switches the rules off", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalMaxTasks: "-1"})
		e.assertRuns(e.createPlan(nTasks(9)), 9)
	})
	t.Run("a raised limit", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalMaxTasks: "8"})
		e.assertRuns(e.createPlan(nTasks(8)), 8)
	})
	t.Run("classes", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalClasses: "review+answer"})
		e.assertAwaits(e.createPlan(nTasks(1)), "class implement outside review,answer")
	})
	t.Run("protected paths", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalProtectedPaths: "infra/**+db/*.sql"})
		e.assertAwaits(e.createPlan([]PlanTask{{Spec: "edit infra/main.tf"}}), "protected paths: infra/**")
	})
	t.Run("the plan gate holds every plan", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingGatePlan: GateAsk})
		e.assertAwaits(e.createPlan(nTasks(1)), "gate_plan is ask")
	})
	t.Run("the plan gate holds with the limit off", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalMaxTasks: "-1", SettingGatePlan: GateAsk})
		e.assertAwaits(e.createPlan(nTasks(1)), "gate_plan is ask")
	})
	t.Run("the plan gate reset", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingGatePlan: GateAsk})
		e.set(map[string]string{SettingGatePlan: ""})
		e.assertRuns(e.createPlan(nTasks(1)), 1)
	})
	t.Run("reset restores the default", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalMaxTasks: "1"})
		e.set(map[string]string{SettingApprovalMaxTasks: ""})
		e.assertRuns(e.createPlan(nTasks(5)), 5)
	})
	t.Run("a budget reset", func(t *testing.T) {
		e := newEnv(t)
		e.set(map[string]string{SettingApprovalBudget: "$5+2000000"})
		e.set(map[string]string{SettingApprovalBudget: ""})
		e.assertRuns(e.createPlan(nTasks(1)), 1)
	})
}

func TestProjectSettingsView(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_max_tasks": 3, "other": "kept"}`)
	got := e.set(map[string]string{SettingApprovalProtectedPaths: "infra/**"})
	want := []SettingValue{
		{Key: SettingApprovalMaxTasks, Value: "3", Source: SourceLocal},
		{Key: SettingApprovalBudget, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingApprovalClasses, Value: "implement+review+answer", Default: true, Source: SourceDefault},
		{Key: SettingApprovalProtectedPaths, Value: "infra/**", Source: SourceLocal},
		{Key: SettingApprovalToolGrants, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingRequesterApprovalRules, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingGatePlan, Value: "auto", Default: true, Source: SourceDefault},
		{Key: SettingGateLand, Value: "auto", Default: true, Source: SourceDefault},
		{Key: SettingGatePush, Value: "auto", Default: true, Source: SourceDefault},
		{Key: SettingPlanReview, Value: "true", Default: true, Source: SourceDefault},
		{Key: SettingPlanReviewTier, Value: "standard", Default: true, Source: SourceDefault},
		{Key: SettingPlanReviewEffort, Value: "medium", Default: true, Source: SourceDefault},
		{Key: SettingApprovalTiers, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingApprovalRestarted, Value: "false", Default: true, Source: SourceDefault},
		{Key: SettingApprovalRetro, Value: "false", Default: true, Source: SourceDefault},
		{Key: SettingRequireIssue, Value: "false", Default: true, Source: SourceDefault},
		{Key: SettingLandTarget, Value: "main", Default: true, Source: SourceDefault},
		{Key: SettingAfterLand, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingLandReady, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingLandBatchMax, Value: "5", Default: true, Source: SourceDefault},
		{Key: SettingGateRelease, Value: "never", Default: true, Source: SourceDefault},
		{Key: SettingAfterReleaseLabel, Value: "git", Default: true, Source: SourceDefault},
		{Key: SettingReleaseNotify, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingAfterRelease, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingReleaseCITimeout, Value: "60", Default: true, Source: SourceDefault},
		{Key: SettingReleaseRequiredCheck, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingRetroMinTasks, Value: "0", Default: true, Source: SourceDefault},
		{Key: SettingDefaultCheck, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingWorkerTools, Value: "agent default", Default: true, Source: SourceDefault},
		{Key: SettingSetup, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingSetupCacheKeyFiles, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingSetupTimeout, Value: "15", Default: true, Source: SourceDefault},
		{Key: SettingCheckTimeout, Value: "10", Default: true, Source: SourceDefault},
		{Key: SettingCheckMaxParallel, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingExtraRepos, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingForemanRotateTokens, Value: "400000", Default: true, Source: SourceDefault},
		{Key: SettingForemanWakesPerDay, Value: "20", Default: true, Source: SourceDefault},
		{Key: SettingPlanFiles, Value: "on", Default: true, Source: SourceDefault},
		{Key: SettingPlanFileBranch, Value: defaultPlanFileBranch, Default: true, Source: SourceDefault},
		{Key: SettingBranchRetentionDays, Value: "7", Default: true, Source: SourceDefault},
		{Key: SettingTracker, Value: "auto", Default: true, Source: SourceDefault},
		{Key: SettingTrackerURL, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingTrackerPublic, Value: "false", Default: true, Source: SourceDefault},
		{Key: SettingInstructions, Value: "none", Default: true, Source: SourceDefault},
		{Key: SettingAmendmentGrowthMaxPct, Value: "0", Default: true, Source: SourceDefault},
		{Key: configKeyInstructionsBase, Value: "none", Default: true, Source: SourceDefault},
		{Key: configKeySkillsDir, Value: DefaultSkillsDir, Default: true, Source: SourceDefault},
	}
	if len(got.Settings) != len(want) {
		t.Fatalf("settings = %+v, want %+v", got.Settings, want)
	}
	for i := range want {
		if got.Settings[i] != want[i] {
			t.Errorf("setting %d = %+v, want %+v", i, got.Settings[i], want[i])
		}
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(raw, `"other":"kept"`) {
		t.Errorf("stored settings %s lost an unrelated key", raw)
	}
	read, err := e.eng.ProjectSettings(e.ctx, envRepo)
	if err != nil || read == nil || len(read.Settings) != len(SettingKeys)+2 || read.Settings[0].Value != "3" {
		t.Fatalf("read = %+v, %v", read, err)
	}
	if none, err := e.eng.ProjectSettings(e.ctx, "https://example.invalid/none.git"); err != nil || none != nil {
		t.Fatalf("read of an unknown repo = %+v, %v; want nil", none, err)
	}
}

func TestSetProjectSettingsRefusals(t *testing.T) {
	e := newEnv(t)
	for _, values := range []map[string]string{
		{"nope": "1"},
		{SettingApprovalMaxTasks: "many"},
		{SettingApprovalMaxTasks: "1.5"},
		{SettingApprovalBudget: "0"},
		{SettingApprovalBudget: "-3"},
		{SettingApprovalBudget: "$0"},
		{SettingApprovalBudget: "many"},
		{SettingApprovalBudget: "1000+2000"},
		{SettingApprovalBudget: "$5+$6"},
		{SettingApprovalBudget: "1+$2+$3"},
		{SettingApprovalClasses: "a++b"},
		{SettingApprovalClasses: "has space"},
		{SettingApprovalProtectedPaths: "bad[glob"},
		{SettingApprovalToolGrants: "Bash(git push:*)"},
		{SettingApprovalMaxTasks: "2", "nope": "1"},
		{SettingGatePlan: "maybe"},
		{SettingGateLand: "never"},
		{SettingGatePush: "always"},
		{SettingApprovalTiers: "huge"},
		{SettingApprovalTiers: "light+premium"},
		{SettingApprovalRestarted: "maybe"},
		{SettingApprovalRetro: "maybe"},
		{SettingLandTarget: "bad..name"},
		{SettingLandTarget: "feature/x.lock"},
		{SettingForemanWakesPerDay: "0"},
		{SettingForemanWakesPerDay: strconv.Itoa(MaxForemanWakesPerDay + 1)},
		{SettingBranchRetentionDays: "-1"},
		{SettingBranchRetentionDays: "soon"},
		{SettingLandBatchMax: "0"},
		{SettingLandBatchMax: "21"},
		{SettingLandBatchMax: "-1"},
		{SettingLandBatchMax: "2.5"},
		{SettingLandBatchMax: "many"},
		{SettingRetroMinTasks: "2.5"},
		{SettingRetroMinTasks: "many"},
		{SettingTracker: "gitlab"},
		{SettingTracker: "auto"},
		{SettingTrackerURL: "ssh://git.example.invalid"},
		{SettingTrackerURL: "git.example.invalid"},
		{SettingTrackerURL: "https://user:pw@git.example.invalid"},
	} {
		_, err := e.eng.SetProjectSettings(e.ctx, envRepo, values)
		if !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("set %v: err = %v, want ErrInvalidSetting", values, err)
		} else if !strings.Contains(err.Error(), "valid keys: approval_max_tasks, approval_budget, approval_classes") {
			t.Errorf("set %v: err = %v, want it to name the valid keys", values, err)
		}
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); raw != "{}" {
		t.Errorf("settings = %s after refusals, want {}", raw)
	}
}

func TestLegacyCompanyRoleSettings(t *testing.T) {
	e := newEnv(t)
	for _, key := range legacySettingKeys {
		for _, value := range []string{"", "classes", "not a valid legacy value"} {
			_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{key: value})
			if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "company roles were removed") {
				t.Errorf("set %s=%q: err = %v, want the company-role removal refusal", key, value, err)
			}
		}
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); raw != "{}" {
		t.Errorf("settings = %s after legacy refusals, want {}", raw)
	}

	cfg, err := ParseProjectConfig(cfgFile("requester_approval_rules: [classes, retro]\n"))
	if err != nil {
		t.Fatalf("import a legacy requester list: %v", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], SettingRequesterApprovalRules) || !strings.Contains(cfg.Warnings[0], "ignored") {
		t.Errorf("import warnings = %v, want the legacy requester notice", cfg.Warnings)
	}
	if _, ok := cfg.Values[SettingRequesterApprovalRules]; !ok {
		t.Error("the accepted legacy import dropped requester_approval_rules")
	}

	e.setSettings(`{"requester_approval_rules":["classes"],"release_notify":["qa"],"approval_max_tasks":2}`)
	warnings, err := e.eng.LegacySettingWarnings(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantWarnings := []string{
		"project 1: requester_approval_rules is accepted for compatibility and ignored: company roles were removed",
		"project 1: release_notify is accepted for compatibility and ignored: company roles were removed",
	}
	if strings.Join(warnings, "\n") != strings.Join(wantWarnings, "\n") {
		t.Errorf("startup warnings = %v, want %v", warnings, wantWarnings)
	}
	got, err := e.eng.ProjectSettings(e.ctx, envRepo)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{SettingRequesterApprovalRules: "classes", SettingReleaseNotify: "qa"} {
		if s := settingOf(t, *got, key); s.Value != want || s.Default || s.Source != SourceLocal {
			t.Errorf("stored %s = %+v, want visible local value %q", key, s, want)
		}
	}
}

// land_target's default (§6.3) is the project's default branch, whatever
// that branch is named.
func TestLandTargetDefaultBranch(t *testing.T) {
	e := newEnv(t)
	e.exec("UPDATE projects SET default_branch = 'trunk' WHERE id = ?", e.project)
	got, err := e.eng.ProjectSettings(e.ctx, envRepo)
	if err != nil || got == nil {
		t.Fatalf("read: %+v %v", got, err)
	}
	if s := settingOf(t, *got, SettingLandTarget); s.Value != "trunk" || !s.Default {
		t.Errorf("land_target = %+v, want trunk at the default", s)
	}
}

// The gate and land keys (§6.3) round-trip: what SetProjectSettings
// accepts is what the view shows and the settings row stores, in the
// shape approvalSettings reads back.
func TestGateLandSettingsRoundTrip(t *testing.T) {
	e := newEnv(t)
	values := map[string]string{
		SettingGatePlan:          GateAsk,
		SettingGateLand:          GateAsk,
		SettingGatePush:          GateNever,
		SettingApprovalTiers:     "light+heavy",
		SettingApprovalRestarted: "true",
		SettingApprovalRetro:     "true",
		SettingLandTarget:        "brigada/landed",
		SettingAfterLand:         "make announce",
		SettingLandReady:         ".brigada/land-ready.sh",
	}
	got := e.set(values)
	for k, v := range values {
		if s := settingOf(t, got, k); s.Value != v || s.Default || s.Source != SourceLocal {
			t.Errorf("%s = %+v, want %q local", k, s, v)
		}
	}
	raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project)
	for _, want := range []string{
		`"gate_plan":"ask"`, `"gate_land":"ask"`, `"gate_push":"never"`,
		`"approval_tiers":["light","heavy"]`, `"approval_restarted":true`, `"approval_retro":true`,
		`"land_target":"brigada/landed"`, `"after_land":"make announce"`,
		`"land_ready":".brigada/land-ready.sh"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("stored settings %s lacks %s", raw, want)
		}
	}
	// Unset returns land_ready to its default.
	got = e.set(map[string]string{SettingLandReady: ""})
	if s := settingOf(t, got, SettingLandReady); s.Value != "none" || !s.Default {
		t.Errorf("land_ready after unset = %+v, want none at the default", s)
	}
}

// branch_retention_days (§13.2) round-trips like the other numeric
// settings: 0 is a value of its own (delete at once), not the default,
// and a reset returns the 7 the design note records.
func TestBranchRetentionDaysRoundTrip(t *testing.T) {
	e := newEnv(t)
	got := e.set(map[string]string{SettingBranchRetentionDays: "0"})
	if s := settingOf(t, got, SettingBranchRetentionDays); s.Value != "0" || s.Default || s.Source != SourceLocal {
		t.Errorf("branch_retention_days 0 = %+v, want a local 0", s)
	}
	got = e.set(map[string]string{SettingBranchRetentionDays: "30"})
	if s := settingOf(t, got, SettingBranchRetentionDays); s.Value != "30" {
		t.Errorf("branch_retention_days 30 = %+v, want 30", s)
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(raw, `"branch_retention_days":30`) {
		t.Errorf("stored settings %s lack branch_retention_days 30", raw)
	}
	got = e.set(map[string]string{SettingBranchRetentionDays: ""})
	if s := settingOf(t, got, SettingBranchRetentionDays); s.Value != "7" || !s.Default {
		t.Errorf("branch_retention_days after reset = %+v, want the 7 default", s)
	}
}

// land_batch_max takes 1 to 20, defaults to 5, and a refused value names
// the key and leaves the prior setting in place.
func TestLandBatchMaxValidation(t *testing.T) {
	e := newEnv(t)
	for _, v := range []string{"1", "20", "7"} {
		got := e.set(map[string]string{SettingLandBatchMax: v})
		if s := settingOf(t, got, SettingLandBatchMax); s.Value != v || s.Default || s.Source != SourceLocal {
			t.Errorf("land_batch_max %s = %+v, want a local %s", v, s, v)
		}
	}
	for _, v := range []string{"0", "21", "-1", "2.5", "many"} {
		_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingLandBatchMax: v})
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), SettingLandBatchMax) {
			t.Errorf("land_batch_max %s: err = %v, want ErrInvalidSetting naming the key", v, err)
		}
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(raw, `"land_batch_max":7`) {
		t.Errorf("stored settings %s lost the prior land_batch_max 7", raw)
	}
	got := e.set(map[string]string{SettingLandBatchMax: ""})
	if s := settingOf(t, got, SettingLandBatchMax); s.Value != "5" || !s.Default {
		t.Errorf("land_batch_max after reset = %+v, want the 5 default", s)
	}
}

// retro_min_tasks takes any whole number and defaults to 0 (§6.3,
// §14.1); 0 and a negative value are off, which the accessor the retro
// offer reads gives as 0, and a refused value names the key and leaves
// the prior setting in place.
func TestRetroMinTasksValidation(t *testing.T) {
	e := newEnv(t)
	read := func() int {
		t.Helper()
		var n int
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			var err error
			n, err = retroMinTasksTx(tx, e.project)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := read(); n != 0 {
		t.Errorf("retro_min_tasks unset reads %d, want 0 (off)", n)
	}
	for _, c := range []struct {
		value string
		read  int
	}{{"0", 0}, {"-3", 0}, {" 4 ", 4}, {"1", 1}} {
		got := e.set(map[string]string{SettingRetroMinTasks: c.value})
		shown := strings.TrimSpace(c.value)
		if s := settingOf(t, got, SettingRetroMinTasks); s.Value != shown || s.Default || s.Source != SourceLocal {
			t.Errorf("retro_min_tasks %q = %+v, want a local %s", c.value, s, shown)
		}
		if n := read(); n != c.read {
			t.Errorf("retro_min_tasks %q reads %d, want %d", c.value, n, c.read)
		}
	}
	for _, v := range []string{"2.5", "many", "1e3", "-"} {
		_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingRetroMinTasks: v})
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), SettingRetroMinTasks) {
			t.Errorf("retro_min_tasks %s: err = %v, want ErrInvalidSetting naming the key", v, err)
		}
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(raw, `"retro_min_tasks":1`) {
		t.Errorf("stored settings %s lost the prior retro_min_tasks 1", raw)
	}
	got := e.set(map[string]string{SettingRetroMinTasks: ""})
	if s := settingOf(t, got, SettingRetroMinTasks); s.Value != "0" || !s.Default || s.Source != SourceDefault {
		t.Errorf("retro_min_tasks after reset = %+v, want the 0 default", s)
	}
	if n := read(); n != 0 {
		t.Errorf("retro_min_tasks after reset reads %d, want 0", n)
	}
}

// amendment_growth_max_pct takes positive integers alone (§6.3): 1, 50
// and 200 are legal; 0, a negative, a non-integer such as 1.5 and a signed
// +5 are refused, each naming the key and the value. This differs
// deliberately from approval_max_tasks, whose parser takes 0 and
// negatives. Unset, and a stored 0, are off and read 0; an empty value
// follows the general `project set` rule and puts the key back to its
// default.
func TestAmendmentGrowthMaxPctValidation(t *testing.T) {
	e := newEnv(t)
	read := func() int {
		t.Helper()
		var n int
		if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
			s, err := projectApprovalTx(tx, e.project)
			if err != nil {
				return err
			}
			n = s.AmendmentGrowthMaxPct
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := read(); n != 0 {
		t.Errorf("amendment_growth_max_pct unset reads %d, want 0 (off)", n)
	}
	if s := settingOf(t, *mustSettings(t, e), SettingAmendmentGrowthMaxPct); !s.Default || s.Value != "0" || s.Source != SourceDefault {
		t.Errorf("default = %+v, want 0 from the default", s)
	}
	for _, v := range []string{"1", "50", "200"} {
		if raw, err := parseSettingValue(SettingAmendmentGrowthMaxPct, v); err != nil || string(raw) != v {
			t.Errorf("parse %q = %s, %v; want the integer %s", v, raw, err, v)
		}
		got := e.set(map[string]string{SettingAmendmentGrowthMaxPct: v})
		if s := settingOf(t, got, SettingAmendmentGrowthMaxPct); s.Value != v || s.Default || s.Source != SourceLocal {
			t.Errorf("amendment_growth_max_pct %s = %+v, want a local %s", v, s, v)
		}
	}
	if n := read(); n != 200 {
		t.Errorf("amendment_growth_max_pct reads %d after the legal sets, want the last, 200", n)
	}
	for _, bad := range []string{"0", "-1", "abc", "1.5", "+5"} {
		_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingAmendmentGrowthMaxPct: bad})
		if !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("set %q: err = %v, want ErrInvalidSetting", bad, err)
			continue
		}
		// The refusal ends before the list of valid keys.
		msg, _, _ := strings.Cut(err.Error(), "; valid keys:")
		if !strings.Contains(msg, SettingAmendmentGrowthMaxPct) || !strings.Contains(msg, strconv.Quote(bad)) {
			t.Errorf("set %q: err = %q, want the refusal naming the key and the value", bad, err)
		}
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(raw, `"amendment_growth_max_pct":200`) {
		t.Errorf("stored settings %s lost the prior amendment_growth_max_pct 200", raw)
	}
	// An empty value removes the key, as it does for every setting: back
	// to the default, which is off.
	got := e.set(map[string]string{SettingAmendmentGrowthMaxPct: ""})
	if s := settingOf(t, got, SettingAmendmentGrowthMaxPct); !s.Default || s.Value != "0" || s.Source != SourceDefault {
		t.Errorf("after reset = %+v, want 0 from the default again", s)
	}
	if n := read(); n != 0 {
		t.Errorf("amendment_growth_max_pct after reset reads %d, want 0", n)
	}
	// A stored 0 — unreachable through the parser, but a row may hold one
	// — is off too and shows 0.
	e.setSettings(`{"amendment_growth_max_pct": 0}`)
	if s := settingOf(t, *mustSettings(t, e), SettingAmendmentGrowthMaxPct); s.Value != "0" {
		t.Errorf("a stored 0 shows %+v, want 0", s)
	}
	if n := read(); n != 0 {
		t.Errorf("a stored 0 reads %d, want 0 (off)", n)
	}
}

// land_ready is a repo-relative path: an absolute path or one that
// escapes the repository is refused.
func TestLandReadyValidation(t *testing.T) {
	for _, v := range []string{"/bin/ready", "../ready.sh", "a/../../ready.sh", "..", "~/land-ready.sh", `.brigada\ready.sh`} {
		if _, err := parseSettingValue(SettingLandReady, v); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("land_ready %q: err = %v, want ErrInvalidSetting", v, err)
		}
	}
	raw, err := parseSettingValue(SettingLandReady, " .brigada/land-ready.sh ")
	if err != nil || string(raw) != `".brigada/land-ready.sh"` {
		t.Errorf("land_ready valid = %s, %v", raw, err)
	}
}

func TestCheckTimeoutSetting(t *testing.T) {
	e := newEnv(t)
	if s := settingOf(t, *mustSettings(t, e), SettingCheckTimeout); !s.Default || s.Value != "10" || s.Source != SourceDefault {
		t.Errorf("default = %+v, want 10 from the default", s)
	}
	got := e.set(map[string]string{SettingCheckTimeout: "20"})
	if s := settingOf(t, got, SettingCheckTimeout); s.Value != "20" || s.Source != SourceLocal {
		t.Errorf("after set = %+v, want 20 local", s)
	}
	for _, bad := range []string{"0", "-1", "abc"} {
		_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingCheckTimeout: bad})
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), "takes a positive whole number of minutes") {
			t.Errorf("set %q: err = %v, want the positive-integer refusal", bad, err)
		}
	}
}

// check_max_parallel is a positive whole number of checks, never minutes:
// 0, a negative number and anything that is not a whole number are refused
// naming the key and the value. It has no built-in value: unset shows
// none, a stored value shows the integer, and an empty value removes it.
func TestCheckMaxParallelSetting(t *testing.T) {
	e := newEnv(t)
	if s := settingOf(t, *mustSettings(t, e), SettingCheckMaxParallel); !s.Default || s.Value != "none" || s.Source != SourceDefault {
		t.Errorf("default = %+v, want none from the default", s)
	}
	for _, v := range []string{"1", "2", "12"} {
		if raw, err := parseSettingValue(SettingCheckMaxParallel, v); err != nil || string(raw) != v {
			t.Errorf("parse %q = %s, %v; want the integer %s", v, raw, err, v)
		}
	}
	got := e.set(map[string]string{SettingCheckMaxParallel: "2"})
	if s := settingOf(t, got, SettingCheckMaxParallel); s.Value != "2" || s.Default || s.Source != SourceLocal {
		t.Errorf("after set = %+v, want 2 local", s)
	}
	for _, bad := range []string{"0", "-1", "1.5", "abc", "two"} {
		_, err := e.eng.SetProjectSettings(e.ctx, envRepo, map[string]string{SettingCheckMaxParallel: bad})
		if !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("set %q: err = %v, want ErrInvalidSetting", bad, err)
			continue
		}
		// The refusal ends before the list of valid keys, whose names
		// alone hold the word minutes.
		msg, _, _ := strings.Cut(err.Error(), "; valid keys:")
		if !strings.Contains(msg, "takes a positive whole number") || !strings.Contains(msg, SettingCheckMaxParallel+" takes") ||
			!strings.Contains(msg, strconv.Quote(bad)) || strings.Contains(msg, "minutes") {
			t.Errorf("set %q: err = %q, want the positive-whole-number refusal naming the key and the value", bad, err)
		}
	}
	// A row that holds no positive integer shows none, as unset does.
	for _, row := range []string{`{"check_max_parallel":0}`, `{"check_max_parallel":-1}`, `{"check_max_parallel":"2"}`} {
		e.exec(`UPDATE projects SET settings = ? WHERE id = ?`, row, e.project)
		if s := settingOf(t, *mustSettings(t, e), SettingCheckMaxParallel); s.Value != "none" {
			t.Errorf("row %s = %+v, want none", row, s)
		}
	}
	// An empty value removes the key, as it does for every setting.
	e.set(map[string]string{SettingCheckMaxParallel: "12"})
	got = e.set(map[string]string{SettingCheckMaxParallel: ""})
	if s := settingOf(t, got, SettingCheckMaxParallel); !s.Default || s.Value != "none" || s.Source != SourceDefault {
		t.Errorf("after reset = %+v, want none from the default again", s)
	}
	if raw := e.str("SELECT settings FROM projects WHERE id = ?", e.project); strings.Contains(raw, SettingCheckMaxParallel) {
		t.Errorf("the reset left %s in the stored settings %s", SettingCheckMaxParallel, raw)
	}
}
