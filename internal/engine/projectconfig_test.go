package engine

import (
	"errors"
	"strings"
	"testing"
)

const cfgRepo = "example.invalid/brigada"

// cfgFile is a schema-1 file naming the fixture's repo, plus body.
func cfgFile(body string) []byte {
	return []byte("schema: 1\nrepo: " + cfgRepo + "\n" + body)
}

func TestParseProjectConfigTable(t *testing.T) {
	const all = `default_check: go vet ./... && go test ./...  # the gate
worker_tools: Bash(go test:*)+Bash(go vet:*)
approval_max_tasks: 3
approval_budget: 2000000+$5
approval_classes: [implement, "review"]
approval_protected_paths:
  - infra/**
  - 'db/*.sql'
approval_tool_grants: ["Bash(git merge:*)", "Bash(git add:*)"]
branch_retention_days: 0
land_batch_max: 20
retro_min_tasks: 3
`
	cases := []struct {
		name    string
		content string
		wantErr string // "" = accepted
	}{
		{"minimal", "schema: 1\nrepo: " + cfgRepo + "\n", ""},
		{"leading document marker and comments", "---\n# shared\nschema: 1\nrepo: " + cfgRepo + " # origin\n", ""},
		{"every key", string(cfgFile(all)), ""},
		{"file remote identity", "schema: 1\nrepo: file:/srv/git/brigada\n", ""},
		{"none tool scope", string(cfgFile("worker_tools: none\n")), ""},
		{"empty file", "", "schema is required"},
		{"no schema", "repo: " + cfgRepo + "\n", "schema is required"},
		{"unknown schema version", "schema: 2\nrepo: " + cfgRepo + "\nfuture_key: x\n", "unknown schema version 2"},
		{"quoted schema", "schema: \"1\"\nrepo: " + cfgRepo + "\n", "schema must be the integer 1"},
		{"no repo", "schema: 1\n", "repo is required"},
		{"unknown key", string(cfgFile("agents: [claude]\n")), `unknown key "agents"`},
		{"secret-bearing key", string(cfgFile("api_token: abc\n")), `unknown key "api_token"`},
		{"local path key", string(cfgFile("state_dir: /home/me/.state\n")), `unknown key "state_dir"`},
		// A hold key of the removed wiring (hold bounds, quiet window) in an
		// existing file is reported as unknown, never a crash.
		{"removed hold key", string(cfgFile("hold_idle_minutes: 20\n")), `unknown key "hold_idle_minutes"`},
		{"retired quiet key", string(cfgFile("interactive_quiet_minutes: 5\n")), `unknown key "interactive_quiet_minutes"`},
		{"local-only wake budget", string(cfgFile("foreman_wakes_per_day: 30\n")), `foreman_wakes_per_day (line 3) is a local-only setting`},
		{"duplicate key", string(cfgFile("default_check: a\ndefault_check: b\n")), `key "default_check" appears twice`},
		{"repo with a scheme", "schema: 1\nrepo: https://example.invalid/brigada.git\n", "canonical form"},
		{"repo with a credential", "schema: 1\nrepo: https://tok:secret@example.invalid/brigada\n", "canonical form"},
		{"repo relative path", "schema: 1\nrepo: ../brigada\n", "repo:"},
		{"repo list", "schema: 1\nrepo: [a]\n", "canonical repo URL string"},
		{"max tasks not an integer", string(cfgFile("approval_max_tasks: many\n")), "approval_max_tasks takes an integer"},
		{"max tasks quoted", string(cfgFile("approval_max_tasks: \"3\"\n")), "approval_max_tasks (line 3) must be an integer"},
		{"max tasks list", string(cfgFile("approval_max_tasks: [3]\n")), "must be an integer"},
		{"amendment growth accepted", string(cfgFile("amendment_growth_max_pct: 50\n")), ""},
		{"amendment growth zero", string(cfgFile("amendment_growth_max_pct: 0\n")), "amendment_growth_max_pct takes a positive integer"},
		{"amendment growth negative", string(cfgFile("amendment_growth_max_pct: -5\n")), "amendment_growth_max_pct takes a positive integer"},
		{"amendment growth junk", string(cfgFile("amendment_growth_max_pct: 1.5\n")), "amendment_growth_max_pct takes a positive integer"},
		{"amendment growth signed", string(cfgFile("amendment_growth_max_pct: +5\n")), "amendment_growth_max_pct takes a positive integer"},
		{"amendment growth quoted", string(cfgFile("amendment_growth_max_pct: \"50\"\n")), "amendment_growth_max_pct (line 3) must be an integer"},
		{"amendment growth list", string(cfgFile("amendment_growth_max_pct: [50]\n")), "must be an integer"},
		{"batch max one", string(cfgFile("land_batch_max: 1\n")), ""},
		{"batch max zero", string(cfgFile("land_batch_max: 0\n")), "land_batch_max"},
		{"batch max over", string(cfgFile("land_batch_max: 21\n")), "land_batch_max"},
		{"batch max junk", string(cfgFile("land_batch_max: 2.5\n")), "land_batch_max"},
		{"batch max quoted", string(cfgFile("land_batch_max: \"5\"\n")), "must be an integer"},
		{"retro min zero", string(cfgFile("retro_min_tasks: 0\n")), ""},
		{"retro min negative", string(cfgFile("retro_min_tasks: -2\n")), ""},
		{"retro min junk", string(cfgFile("retro_min_tasks: 2.5\n")), "retro_min_tasks takes a whole number"},
		{"retro min quoted", string(cfgFile("retro_min_tasks: \"3\"\n")), "retro_min_tasks (line 3) must be an integer"},
		{"retro min list", string(cfgFile("retro_min_tasks: [3]\n")), "must be an integer"},
		{"retention zero", string(cfgFile("branch_retention_days: 0\n")), ""},
		{"retention negative", string(cfgFile("branch_retention_days: -1\n")), "branch_retention_days takes a whole number of days"},
		{"retention junk", string(cfgFile("branch_retention_days: soon\n")), "branch_retention_days takes a whole number of days"},
		{"retention quoted", string(cfgFile("branch_retention_days: \"7\"\n")), "branch_retention_days (line 3) must be an integer"},
		{"retention list", string(cfgFile("branch_retention_days: [7]\n")), "must be an integer"},
		{"budget accepted", string(cfgFile("approval_budget: $5+2000000\n")), ""},
		{"budget junk", string(cfgFile("approval_budget: cheap\n")), "approval_budget takes a whole number of tokens"},
		{"budget zero", string(cfgFile("approval_budget: 0\n")), "approval_budget takes a whole number of tokens"},
		{"budget list", string(cfgFile("approval_budget: [2000000]\n")), "must be a string"},
		{"default check list", string(cfgFile("default_check: [a, b]\n")), "must be a string"},
		{"default check empty", string(cfgFile("default_check:\n")), "has no value"},
		{"worker tools empty scope", string(cfgFile("worker_tools: \"+\"\n")), "worker_tools"},
		{"classes with a bad word", string(cfgFile("approval_classes: [\"has space\"]\n")), "is not a task class"},
		{"classes with an unknown class", string(cfgFile("approval_classes: [implement, nosuch]\n")), `"nosuch" is not a task class`},
		{"classes empty list", string(cfgFile("approval_classes: []\n")), "empty list"},
		{"list item holding the separator", string(cfgFile("approval_protected_paths: [\"a+b\"]\n")), "separates list items"},
		{"protected path absolute", string(cfgFile("approval_protected_paths: [/etc/passwd]\n")), "repo-relative"},
		{"protected path home", string(cfgFile("approval_protected_paths: [\"~/x\"]\n")), "repo-relative"},
		{"tool grant outside the allowlist", string(cfgFile("approval_tool_grants: [\"Bash(git push:*)\"]\n")), "not in the tool-grant allowlist"},
		{"protected path bad glob", string(cfgFile("approval_protected_paths: [\"bad[glob\"]\n")), "not a valid glob"},
		{"nested map", string(cfgFile("default_check:\n  cmd: x\n")), "nested structures"},
		{"list under a scalar", string(cfgFile("default_check: x\n  - y\n")), "already has a value"},
		{"second document", string(cfgFile("---\n")), "one document per file"},
		{"tab", string(cfgFile("default_check:\tx\n")), "tab"},
		{"anchor", string(cfgFile("default_check: &a x\n")), "quote the value"},
		{"mapping in a plain value", string(cfgFile("default_check: a: b\n")), "quote it"},
		{"not key value", string(cfgFile("just words\n")), "want `key: value`"},
		{"oversized", string(cfgFile("default_check: " + strings.Repeat("x", 70<<10) + "\n")), "byte limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseProjectConfig([]byte(tc.content))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				if cfg.Repo == "" {
					t.Fatalf("no repo in %+v", cfg)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parse err = %v, want it to contain %q", err, tc.wantErr)
			}
			if !errors.Is(err, ErrInvalidSetting) {
				t.Errorf("err = %v, want ErrInvalidSetting", err)
			}
		})
	}
	t.Run("values take the stored shape", func(t *testing.T) {
		cfg, err := ParseProjectConfig(cfgFile(all))
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			SettingDefaultCheck:           `"go vet ./... \u0026\u0026 go test ./..."`,
			SettingWorkerTools:            `"Bash(go test:*)+Bash(go vet:*)"`,
			SettingApprovalMaxTasks:       `3`,
			SettingApprovalClasses:        `["implement","review"]`,
			SettingApprovalProtectedPaths: `["infra/**","db/*.sql"]`,
			SettingApprovalToolGrants:     `["Bash(git merge:*)","Bash(git add:*)"]`,
			SettingBranchRetentionDays:    `0`,
			SettingLandBatchMax:           `20`,
			SettingRetroMinTasks:          `3`,
		}
		for k, w := range want {
			if got := string(cfg.Values[k]); got != w {
				t.Errorf("%s = %s, want %s", k, got, w)
			}
		}
	})
}

// The gates and land rules (§6.3) are schema-1 keys: the file's spelling
// parses, validates and stores like the approval limit's does.
func TestParseProjectConfigGates(t *testing.T) {
	const all = `gate_plan: ask
gate_land: ask
gate_push: never
approval_tiers: [light, heavy]
approval_restarted: true
approval_retro: true
land_target: brigada/landed
after_land: make announce
land_ready: .brigada/land-ready.sh
`
	cfg, err := ParseProjectConfig(cfgFile(all))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := map[string]string{
		SettingGatePlan:          `"ask"`,
		SettingGateLand:          `"ask"`,
		SettingGatePush:          `"never"`,
		SettingApprovalTiers:     `["light","heavy"]`,
		SettingApprovalRestarted: `true`,
		SettingApprovalRetro:     `true`,
		SettingLandTarget:        `"brigada/landed"`,
		SettingAfterLand:         `"make announce"`,
		SettingLandReady:         `".brigada/land-ready.sh"`,
	}
	for k, w := range want {
		if got := string(cfg.Values[k]); got != w {
			t.Errorf("%s = %s, want %s", k, got, w)
		}
	}
	for name, body := range map[string]string{
		"gate_plan value":     "gate_plan: maybe\n",
		"gate_land value":     "gate_land: never\n",
		"gate_push value":     "gate_push: always\n",
		"tier value":          "approval_tiers: [huge]\n",
		"restarted value":     "approval_restarted: maybe\n",
		"retro rule value":    "approval_retro: maybe\n",
		"branch name":         "land_target: bad..name\n",
		"branch lock suffix":  "land_target: feature/x.lock\n",
		"gate as a list":      "gate_plan: [ask]\n",
		"gate block open":     "gate_plan:\n",
		"land_ready absolute": "land_ready: /bin/ready\n",
		"land_ready escape":   "land_ready: ../ready.sh\n",
		"tiers with a + item": "approval_tiers: [\"light+heavy\"]\n",
	} {
		_, err := ParseProjectConfig(cfgFile(body))
		if err == nil {
			t.Errorf("%s: parse accepted %q", name, body)
			continue
		}
		if !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("%s: err = %v, want ErrInvalidSetting", name, err)
		}
	}
}

// An import of the gate keys stores them with provenance and the plan
// gate holds a plan; dropping the key returns it to the default.
func TestImportGates(t *testing.T) {
	e := newEnv(t)
	res := e.importCfg(cfgFile("gate_plan: ask\ngate_push: never\napproval_tiers: [heavy]\napproval_restarted: true\napproval_retro: true\nland_target: brigada/landed\nafter_land: make announce\nland_ready: .brigada/land-ready.sh\n"), false)
	if len(res.Applied) != 8 || res.NeedsConfirm {
		t.Fatalf("result = %+v, want 8 applied", res)
	}
	for k, v := range map[string]string{
		SettingGatePlan: "ask", SettingGatePush: "never", SettingApprovalTiers: "heavy",
		SettingApprovalRestarted: "true", SettingApprovalRetro: "true", SettingLandTarget: "brigada/landed", SettingAfterLand: "make announce",
		SettingLandReady: ".brigada/land-ready.sh",
	} {
		if s := settingOf(t, *res.Settings, k); s.Value != v || s.Source != SourceImported {
			t.Errorf("%s = %+v, want %q imported", k, s, v)
		}
	}
	if s := settingOf(t, *res.Settings, SettingGateLand); s.Value != "auto" || !s.Default {
		t.Errorf("gate_land = %+v, want the auto default", s)
	}
	e.assertAwaits(e.createPlan(nTasks(1)), "gate_plan is ask")

	// The file drops gate_plan: the key returns to its default and a plan
	// runs again; the keys nobody overrode follow the file.
	res = e.importCfg(cfgFile("gate_push: never\n"), false)
	if s := settingOf(t, *res.Settings, SettingGatePlan); !s.Default {
		t.Errorf("gate_plan = %+v, want the default again", s)
	}
	e.assertRuns(e.createPlan(nTasks(1)), 1)

	// A local override wins over the file, as for any key.
	e.set(map[string]string{SettingGatePush: GateAsk})
	res = e.importCfg(cfgFile("gate_push: never\n"), false)
	if len(res.Conflicts) != 1 || res.Conflicts[0].Key != SettingGatePush {
		t.Fatalf("conflicts = %+v, want gate_push", res.Conflicts)
	}
}

func settingOf(t *testing.T, ps ProjectSettings, key string) SettingValue {
	t.Helper()
	for _, s := range ps.Settings {
		if s.Key == key {
			return s
		}
	}
	t.Fatalf("no setting %s in %+v", key, ps.Settings)
	return SettingValue{}
}

func (e *env) importCfg(content []byte, accept bool) ImportResult {
	e.t.Helper()
	res, err := e.eng.ImportProjectConfig(e.ctx, envRepo, content, accept)
	if err != nil {
		e.t.Fatalf("import: %v", err)
	}
	return res
}

func TestImportApplies(t *testing.T) {
	e := newEnv(t)
	content := cfgFile("default_check: make test\napproval_max_tasks: 2\nworker_tools: Bash(make:*)\n")
	res := e.importCfg(content, false)
	if res.NeedsConfirm || len(res.Applied) != 3 || len(res.Conflicts) != 0 {
		t.Fatalf("result = %+v, want 3 applied", res)
	}
	hash := ConfigHash(content)
	if res.Hash != hash || res.Settings == nil || res.Settings.ImportHash != hash {
		t.Fatalf("hash = %s / %+v, want %s", res.Hash, res.Settings, hash)
	}
	got, err := e.eng.ProjectSettings(e.ctx, envRepo)
	if err != nil || got == nil {
		t.Fatalf("read: %+v %v", got, err)
	}
	for k, v := range map[string]string{SettingDefaultCheck: "make test", SettingApprovalMaxTasks: "2", SettingWorkerTools: "Bash(make:*)"} {
		s := settingOf(t, *got, k)
		if s.Value != v || s.Source != SourceImported || s.Hash != hash || s.Default {
			t.Errorf("%s = %+v, want %q imported from %s", k, s, v, hash)
		}
	}
	if s := settingOf(t, *got, SettingApprovalClasses); s.Source != SourceDefault || !s.Default {
		t.Errorf("approval_classes = %+v, want the default", s)
	}
	// The imported limit is the one the approval gate reads.
	e.assertAwaits(e.createPlan(nTasks(3)), "3 tasks, over the limit of 2")
}

func TestImportLocalOverrideWinsWithConflict(t *testing.T) {
	e := newEnv(t)
	e.importCfg(cfgFile("default_check: make test\napproval_max_tasks: 2\n"), false)
	e.set(map[string]string{SettingDefaultCheck: "go test ./..."})

	res := e.importCfg(cfgFile("default_check: make check\napproval_max_tasks: 4\n"), false)
	if len(res.Conflicts) != 1 || res.Conflicts[0] != (ConfigChange{SettingDefaultCheck, "go test ./...", "make check"}) {
		t.Fatalf("conflicts = %+v", res.Conflicts)
	}
	if len(res.Applied) != 1 || res.Applied[0].Key != SettingApprovalMaxTasks {
		t.Fatalf("applied = %+v, want only approval_max_tasks", res.Applied)
	}
	if s := settingOf(t, *res.Settings, SettingDefaultCheck); s.Value != "go test ./..." || s.Source != SourceLocal {
		t.Errorf("default_check = %+v, want the local override kept", s)
	}
	if s := settingOf(t, *res.Settings, SettingApprovalMaxTasks); s.Value != "4" || s.Source != SourceImported {
		t.Errorf("approval_max_tasks = %+v, want 4 imported", s)
	}

	// The same file again is the same conflict, still no silent overwrite.
	if res = e.importCfg(cfgFile("default_check: make check\napproval_max_tasks: 4\n"), true); len(res.Conflicts) != 1 {
		t.Fatalf("repeat conflicts = %+v", res.Conflicts)
	}

	// Resetting the override hands the key back to the file.
	e.set(map[string]string{SettingDefaultCheck: ""})
	res = e.importCfg(cfgFile("default_check: make check\napproval_max_tasks: 4\n"), false)
	if s := settingOf(t, *res.Settings, SettingDefaultCheck); s.Value != "make check" || s.Source != SourceImported || len(res.Conflicts) != 0 {
		t.Errorf("default_check = %+v (conflicts %+v), want make check imported", s, res.Conflicts)
	}

	// A set to the very value the import holds is still the user's.
	e.set(map[string]string{SettingApprovalMaxTasks: "4"})
	if got, _ := e.eng.ProjectSettings(e.ctx, envRepo); settingOf(t, *got, SettingApprovalMaxTasks).Source != SourceLocal {
		t.Errorf("a set after the import should make the key local: %+v", got.Settings)
	}
}

// amendment_growth_max_pct is a shared schema-1 key of
// approval_max_tasks' class (§6.3), and imports like it: a first import
// over a hand-set value asks first, a file change over a value still the
// previous import's applies, and a local override wins over a later
// import with the conflict reported.
func TestImportAmendmentGrowthMaxPct(t *testing.T) {
	e := newEnv(t)
	file := func(pct string) []byte {
		return cfgFile("amendment_growth_max_pct: " + pct + "\n")
	}

	// A first import over a hand-set value is a diff applied on accept.
	e.set(map[string]string{SettingAmendmentGrowthMaxPct: "10"})
	res := e.importCfg(file("25"), false)
	if !res.NeedsConfirm || len(res.Diffs) != 1 || res.Diffs[0] != (ConfigChange{SettingAmendmentGrowthMaxPct, "10", "25"}) {
		t.Fatalf("first import = %+v, want one diff and NeedsConfirm", res)
	}
	if res.Settings != nil || len(res.Applied) != 0 {
		t.Fatalf("a pending import reports nothing applied: %+v", res)
	}
	res = e.importCfg(file("25"), true)
	if res.NeedsConfirm || len(res.Conflicts) != 0 {
		t.Fatalf("accepted import = %+v", res)
	}
	if s := settingOf(t, *res.Settings, SettingAmendmentGrowthMaxPct); s.Value != "25" || s.Source != SourceImported {
		t.Errorf("amendment_growth_max_pct = %+v, want 25 imported", s)
	}

	// A file change over a value still the previous import's applies.
	res = e.importCfg(file("40"), false)
	if len(res.Conflicts) != 0 || len(res.Applied) != 1 || res.Applied[0] != (ConfigChange{SettingAmendmentGrowthMaxPct, "25", "40"}) {
		t.Fatalf("applied = %+v, want 25 -> 40 applied", res.Applied)
	}
	if s := settingOf(t, *res.Settings, SettingAmendmentGrowthMaxPct); s.Value != "40" || s.Source != SourceImported {
		t.Errorf("amendment_growth_max_pct = %+v, want 40 imported", s)
	}

	// A local override wins over a later import; the conflict is reported.
	e.set(map[string]string{SettingAmendmentGrowthMaxPct: "10"})
	res = e.importCfg(file("40"), false)
	if len(res.Conflicts) != 1 || res.Conflicts[0] != (ConfigChange{SettingAmendmentGrowthMaxPct, "10", "40"}) {
		t.Fatalf("conflicts = %+v", res.Conflicts)
	}
	if s := settingOf(t, *res.Settings, SettingAmendmentGrowthMaxPct); s.Value != "10" || s.Source != SourceLocal {
		t.Errorf("after the conflict = %+v, want the local 10 kept", s)
	}

	// A set to the very value the import holds is still the user's.
	e.set(map[string]string{SettingAmendmentGrowthMaxPct: "40"})
	if got, _ := e.eng.ProjectSettings(e.ctx, envRepo); settingOf(t, *got, SettingAmendmentGrowthMaxPct).Source != SourceLocal {
		t.Errorf("a set after the import should make the key local: %+v", got.Settings)
	}
}

func TestReimportAfterFileChange(t *testing.T) {
	e := newEnv(t)
	v1 := cfgFile("default_check: make test\napproval_classes: [implement]\n")
	e.importCfg(v1, false)

	// Same content: nothing to do.
	if res := e.importCfg(v1, false); len(res.Applied) != 0 || len(res.Conflicts) != 0 {
		t.Fatalf("re-import of the same file = %+v", res)
	}

	// A change over a value that is still the previous import's applies;
	// a key the file dropped returns to its default.
	v2 := cfgFile("default_check: make check\n")
	res := e.importCfg(v2, false)
	want := []ConfigChange{
		{SettingApprovalClasses, "implement", "default"},
		{SettingDefaultCheck, "make test", "make check"},
	}
	if len(res.Applied) != 2 || res.Applied[0] != want[0] || res.Applied[1] != want[1] {
		t.Fatalf("applied = %+v, want %+v", res.Applied, want)
	}
	if s := settingOf(t, *res.Settings, SettingDefaultCheck); s.Hash != ConfigHash(v2) {
		t.Errorf("default_check hash = %s, want the new import's %s", s.Hash, ConfigHash(v2))
	}
	if s := settingOf(t, *res.Settings, SettingApprovalClasses); !s.Default {
		t.Errorf("approval_classes = %+v, want the default", s)
	}
	if res.Settings.ImportHash != ConfigHash(v2) {
		t.Errorf("import hash = %s", res.Settings.ImportHash)
	}
}

func TestFirstImportOverHandSetValuesAsksFirst(t *testing.T) {
	e := newEnv(t)
	e.set(map[string]string{SettingDefaultCheck: "hand check", SettingApprovalMaxTasks: "7"})
	before := e.str("SELECT settings || '|' || settings_prov FROM projects WHERE id = ?", e.project)

	content := cfgFile("default_check: file check\napproval_max_tasks: 7\nworker_tools: none\n")
	res := e.importCfg(content, false)
	if !res.NeedsConfirm || len(res.Diffs) != 1 || res.Diffs[0] != (ConfigChange{SettingDefaultCheck, "hand check", "file check"}) {
		t.Fatalf("result = %+v, want one diff and NeedsConfirm", res)
	}
	if res.Settings != nil || len(res.Applied) != 0 {
		t.Fatalf("a pending import reports nothing applied: %+v", res)
	}
	if after := e.str("SELECT settings || '|' || settings_prov FROM projects WHERE id = ?", e.project); after != before {
		t.Fatalf("store changed before acceptance: %s -> %s", before, after)
	}

	res = e.importCfg(content, true)
	if res.NeedsConfirm || res.Settings == nil {
		t.Fatalf("accepted result = %+v", res)
	}
	if s := settingOf(t, *res.Settings, SettingDefaultCheck); s.Value != "file check" || s.Source != SourceImported {
		t.Errorf("default_check = %+v, want the file's, imported", s)
	}
	// The hand-set value the file agrees with stays the user's own.
	if s := settingOf(t, *res.Settings, SettingApprovalMaxTasks); s.Value != "7" || s.Source != SourceLocal {
		t.Errorf("approval_max_tasks = %+v, want 7 still local", s)
	}
	if s := settingOf(t, *res.Settings, SettingWorkerTools); s.Value != "none" || s.Source != SourceImported {
		t.Errorf("worker_tools = %+v, want none imported", s)
	}

	// After a first import the next one is a conflict, not a question.
	e.set(map[string]string{SettingDefaultCheck: "mine again"})
	res = e.importCfg(cfgFile("default_check: file v2\n"), false)
	if res.NeedsConfirm || len(res.Conflicts) != 1 {
		t.Fatalf("second import = %+v, want a conflict and no question", res)
	}
}

func TestImportRefusals(t *testing.T) {
	e := newEnv(t)
	e.set(map[string]string{SettingDefaultCheck: "hand check"})
	before := e.str("SELECT settings || '|' || settings_prov FROM projects WHERE id = ?", e.project)

	t.Run("repo mismatch", func(t *testing.T) {
		other := []byte("schema: 1\nrepo: example.invalid/other\ndefault_check: x\n")
		_, err := e.eng.ImportProjectConfig(e.ctx, envRepo, other, true)
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), "not this repository's origin") {
			t.Fatalf("err = %v, want a repo mismatch", err)
		}
	})
	t.Run("the origin spelling does not matter", func(t *testing.T) {
		for _, origin := range []string{"git@example.invalid:brigada.git", "ssh://git@example.invalid/brigada", "https://user:pw@example.invalid/brigada.git"} {
			if _, err := e.eng.ImportProjectConfig(e.ctx, origin, []byte("schema: 1\nrepo: example.invalid/other\n"), true); err == nil || strings.Contains(err.Error(), "pw") {
				t.Errorf("origin %q: err = %v, want a mismatch with no credential in it", origin, err)
			}
		}
	})
	t.Run("invalid file", func(t *testing.T) {
		_, err := e.eng.ImportProjectConfig(e.ctx, envRepo, cfgFile("token: s3cret\n"), true)
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), `unknown key "token"`) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a refused import changes nothing", func(t *testing.T) {
		if after := e.str("SELECT settings || '|' || settings_prov FROM projects WHERE id = ?", e.project); after != before {
			t.Fatalf("store changed: %s -> %s", before, after)
		}
	})
	t.Run("a file remote matches its canonical identity", func(t *testing.T) {
		res, err := e.eng.ImportProjectConfig(e.ctx, "file:///srv/git/brigada", []byte("schema: 1\nrepo: file:/srv/git/brigada\ndefault_check: x\n"), false)
		if err != nil || res.Settings == nil || settingOf(t, *res.Settings, SettingDefaultCheck).Source != SourceImported {
			t.Fatalf("file remote import = %+v, %v", res, err)
		}
	})
}

// plan_file_branch is a schema-1 key (§6.4): the file's spelling stores
// the branch as the setting does, and a value that is no branch name is
// refused.
func TestParseProjectConfigPlanFileBranch(t *testing.T) {
	cfg, err := ParseProjectConfig(cfgFile("plan_file_branch: mirrors/plans\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := string(cfg.Values[SettingPlanFileBranch]); got != `"mirrors/plans"` {
		t.Errorf("plan_file_branch = %s, want \"mirrors/plans\"", got)
	}
	if _, err := ParseProjectConfig(cfgFile("plan_file_branch: -bad\n")); !errors.Is(err, ErrInvalidSetting) {
		t.Errorf("plan_file_branch: -bad: err = %v, want ErrInvalidSetting", err)
	}
}

func TestCheckTimeoutImportRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.importCfg(cfgFile("check_timeout_minutes: 7\n"), false)
	if s := settingOf(t, *mustSettings(t, e), SettingCheckTimeout); s.Value != "7" || s.Source != SourceImported {
		t.Errorf("after import = %+v, want 7 imported", s)
	}
}

// check_max_parallel is a schema-1 key the file carries as it carries
// check_timeout_minutes: a positive whole number imports with its
// provenance, and a value that is not one is refused naming the key,
// leaving the store as it was.
func TestCheckMaxParallelImportRoundTrip(t *testing.T) {
	e := newEnv(t)
	res := e.importCfg(cfgFile("check_max_parallel: 2\n"), false)
	if s := settingOf(t, *res.Settings, SettingCheckMaxParallel); s.Value != "2" || s.Source != SourceImported || s.Default {
		t.Errorf("after import = %+v, want 2 imported", s)
	}
	// The file drops the key: nobody overrode it, so it is unset again.
	res = e.importCfg(cfgFile(""), false)
	if s := settingOf(t, *res.Settings, SettingCheckMaxParallel); s.Value != "none" || !s.Default {
		t.Errorf("after the file drops the key = %+v, want none from the default", s)
	}
	e.importCfg(cfgFile("check_max_parallel: 2\n"), false)
	before := e.str("SELECT settings || '|' || settings_prov FROM projects WHERE id = ?", e.project)
	// A value that is no positive whole number is refused naming the key.
	for _, body := range []string{"check_max_parallel: 0\n", "check_max_parallel: -1\n", "check_max_parallel: two\n", "check_max_parallel: 1.5\n"} {
		_, err := e.eng.ImportProjectConfig(e.ctx, envRepo, cfgFile(body), true)
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), "check_max_parallel takes a positive whole number") {
			t.Errorf("%q: err = %v, want the positive-whole-number refusal naming the key", body, err)
		}
	}
	// A quoted or a list value is refused by the file's own type check,
	// which names the key and its line.
	for _, body := range []string{"check_max_parallel: \"2\"\n", "check_max_parallel: [2]\n"} {
		_, err := e.eng.ImportProjectConfig(e.ctx, envRepo, cfgFile(body), true)
		if !errors.Is(err, ErrInvalidSetting) || !strings.Contains(err.Error(), "check_max_parallel (line 3) must be an integer") {
			t.Errorf("%q: err = %v, want the integer refusal naming the key and the line", body, err)
		}
	}
	if after := e.str("SELECT settings || '|' || settings_prov FROM projects WHERE id = ?", e.project); after != before {
		t.Errorf("a refused import changed the store: %s -> %s", before, after)
	}
}
