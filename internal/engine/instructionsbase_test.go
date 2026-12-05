package engine

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/defaults"
)

// TestParseInstructionsBase: the instructions_base map (§13.1) takes
// default or none per role and stores the roles it names; an absent key
// leaves it unset, which is none for every role; anything else is
// refused naming the key, the role and the legal values.
func TestParseInstructionsBase(t *testing.T) {
	cfg, err := ParseProjectConfig(cfgFile("instructions_base:\n  foreman: default\n  worker: none\n  reviewer: 'default'\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := cfg.InstructionsBase; len(got) != 3 || got[RoleForeman] != "default" || got[RoleWorker] != "none" || got[RoleReviewer] != "default" {
		t.Errorf("InstructionsBase = %v", got)
	}
	if got := string(cfg.Values[configKeyInstructionsBase]); got != `{"foreman":"default","reviewer":"default","worker":"none"}` {
		t.Errorf("stored value = %s", got)
	}
	if got := renderSettingRaw(configKeyInstructionsBase, cfg.Values[configKeyInstructionsBase]); got != "foreman=default, worker=none, reviewer=default" {
		t.Errorf("shown as %q", got)
	}
	unset, err := ParseProjectConfig(cfgFile(""))
	if err != nil || unset.InstructionsBase != nil || unset.Values[configKeyInstructionsBase] != nil {
		t.Fatalf("no key = %+v, %v; want no base set", unset, err)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"bad value", "instructions_base:\n  worker: full\n", `instructions_base.worker (line 4): worker base "full" is not default or none`},
		{"case is not folded", "instructions_base:\n  worker: Default\n", `worker base "Default" is not default or none`},
		{"empty value", "instructions_base:\n  worker:\n", `worker base "" is not default or none`},
		{"unknown role", "instructions_base:\n  coordinator: default\n", `unknown role "coordinator"`},
		{"scalar", "instructions_base: default\n", "instructions_base (line 3) must be a map of role: default or none"},
		{"empty map", "instructions_base:\n", "instructions_base (line 3) must be a map"},
		{"list", "instructions_base: [default]\n", "must be a map"},
		{"twice", "instructions_base:\n  worker: none\n  worker: default\n", `key "worker" appears twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseProjectConfig(cfgFile(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, ErrInvalidSetting) {
				t.Fatalf("err = %v, want ErrInvalidSetting containing %q", err, tc.want)
			}
		})
	}
	if err := ValidateInstructionsBase(RoleWorker, "default"); err != nil {
		t.Errorf("default refused: %v", err)
	}
	if err := ValidateInstructionsBase(RoleWorker, "none"); err != nil {
		t.Errorf("none refused: %v", err)
	}
}

// effective reads one role's effective text for the fixture's project.
func (e *env) effective(role string) (string, *RoleBase) {
	e.t.Helper()
	var text string
	var base *RoleBase
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		var err error
		text, base, err = effectiveRoleTextTx(tx, e.project, role)
		return err
	}); err != nil {
		e.t.Fatalf("effective %s text: %v", role, err)
	}
	return text, base
}

// importBase imports a project.yaml with the given instructions_base
// body ("" for none at all).
func (e *env) importBase(body string) *ProjectSettings {
	e.t.Helper()
	res, err := e.eng.ImportProjectConfig(e.ctx, envRepo, cfgFile(body), true)
	if err != nil {
		e.t.Fatalf("import: %v", err)
	}
	return res.Settings
}

// TestNoInstructionsBaseKeepsTexts: a project with no instructions_base
// key — or one naming none — runs every role on exactly the text it ran
// before the base existed (§5.9 'Upgrade to the base layer'): the
// effective text is the stored rules byte for byte, a task records no
// base, and the settings show none.
func TestNoInstructionsBaseKeepsTexts(t *testing.T) {
	for _, body := range []string{"", "instructions_base:\n  worker: none\n  reviewer: none\n  foreman: none\n  plan_review: none\n"} {
		e := newEnv(t)
		settings := e.importBase(body)
		texts := map[string]string{RoleForeman: "plan small\n", RolePlanReview: "judge size", RoleWorker: "work here\n\n", RoleReviewer: ""}
		for _, role := range RoleKeys {
			if texts[role] != "" {
				e.setRole(role, texts[role])
			}
		}
		for _, role := range RoleKeys {
			got, base := e.effective(role)
			if got != texts[role] || base != nil {
				t.Errorf("body %q: %s effective = %q, base %+v; want the rules %q byte for byte and no base", body, role, got, base, texts[role])
			}
		}
		res := e.createPlan([]PlanTask{{Spec: "do it"}})
		snap := e.snapshot(res.Tasks[0].TaskID)
		if snap.Worker.Base != nil || snap.Reviewer.Base != nil || snap.Worker.Effective() != texts[RoleWorker] || snap.Worker.Text != texts[RoleWorker] {
			t.Errorf("body %q: snapshot = %+v, want the rules alone and no base", body, snap)
		}
		if got := e.str("SELECT instructions_base || instructions_base_meta || reviewer_instructions_base || reviewer_instructions_base_meta FROM tasks WHERE id = ?", res.Tasks[0].TaskID); got != "" {
			t.Errorf("body %q: recorded base = %q, want none", body, got)
		}
		want := "none"
		if body != "" {
			want = "foreman=none, plan_review=none, worker=none, reviewer=none"
		}
		for _, v := range settings.Settings {
			if v.Key == configKeyInstructionsBase && v.Value != want {
				t.Errorf("body %q: shown as %+v, want none", body, v)
			}
		}
	}
}

// TestTaskKeepsBaseAcrossUpgrade: on base: default a task records the
// base's defaults version and digest at creation beside its rules, and a
// later binary's default — a changed live base — never changes the text
// a created task runs on, while a new task takes the new base (§5.9
// 'Versioning').
func TestTaskKeepsBaseAcrossUpgrade(t *testing.T) {
	e := newEnv(t)
	settings := e.importBase("instructions_base:\n  worker: default\n  reviewer: default\n  foreman: default\n")
	shown := false
	for _, v := range settings.Settings {
		if v.Key == configKeyInstructionsBase {
			shown = v.Value == "foreman=default, worker=default, reviewer=default" && v.Source == SourceImported
		}
	}
	if !shown {
		t.Errorf("settings = %+v, want instructions_base shown as imported", settings.Settings)
	}
	e.setRole(RoleWorker, "our rule")
	live, err := defaults.LiveRoleText(RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	if got, base := e.effective(RoleWorker); base == nil || base.Version != defaults.Version || !strings.HasPrefix(got, live) || !strings.HasSuffix(got, "\n\nour rule") {
		t.Errorf("worker effective = %q, base %+v; want the live default, then the rules", got, base)
	}
	if got, base := e.effective(RolePlanReview); got != "" || base != nil {
		t.Errorf("plan_review, not named = %q, %+v; want none", got, base)
	}
	if got, _ := e.effective(RoleForeman); got == "" {
		t.Error("foreman on default with no rules has no text; want its base")
	}

	res := e.createPlan([]PlanTask{{Spec: "do it"}})
	task := res.Tasks[0].TaskID
	before := e.snapshot(task)
	wb := before.Worker.Base
	if wb == nil || wb.Version != defaults.Version || wb.Digest != instructionsDigest(live) || wb.Text != live || before.Worker.Text != "our rule" {
		t.Fatalf("worker snapshot = %+v, want the live base %s recorded beside the rules", before.Worker, defaults.Version)
	}
	if before.Reviewer.Base == nil || before.Reviewer.Base.Version != defaults.Version {
		t.Errorf("reviewer snapshot = %+v, want its base recorded", before.Reviewer)
	}
	effective := before.Worker.Effective()

	restore := liveRoleBase
	t.Cleanup(func() { liveRoleBase = restore })
	liveRoleBase = func(role string) (RoleBase, error) {
		text := "a later default for " + role + "\n"
		return RoleBase{Text: text, Version: "9.9.9", Digest: instructionsDigest(text), Bytes: len(text)}, nil
	}

	after := e.snapshot(task)
	if after.Worker.Base == nil || *after.Worker.Base != *wb || after.Worker.Effective() != effective {
		t.Errorf("after the upgrade the task's worker = %+v, want the base it recorded", after.Worker)
	}
	fresh := e.createPlan([]PlanTask{{Spec: "do more"}})
	if got := e.snapshot(fresh.Tasks[0].TaskID).Worker; got.Base == nil || got.Base.Version != "9.9.9" ||
		got.Effective() != "a later default for worker\n\nour rule" {
		t.Errorf("a new task's worker = %+v, want the new base", got)
	}
}

// TestStatusShowsBase: status names each role's base (§5.9 'Visible'): on
// default its defaults version and digest with the rules' own size, on
// none or an absent key just none; asked for the text it carries the two
// layers apart.
func TestStatusShowsBase(t *testing.T) {
	e := newEnv(t)
	e.importBase("instructions_base:\n  worker: default\n  reviewer: none\n")
	e.setRole(RoleWorker, "my rules\n")
	e.setRole(RoleReviewer, "rev rules")
	st, err := e.eng.StatusWithInstructions(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range st.RoleInstructions {
		switch r.Role {
		case RoleWorker:
			live, err := liveRoleBase(RoleWorker)
			if err != nil {
				t.Fatal(err)
			}
			if r.Base != InstructionsBaseDefault || r.BaseVersion != live.Version || r.BaseDigest != live.Digest || r.BaseBytes != len(live.Text) || r.Bytes != len("my rules\n") {
				t.Errorf("worker = %+v, want default %s %s with the rules' size", r, live.Version, live.Digest)
			}
			if r.BaseText != live.Text || r.RulesText != "my rules\n" {
				t.Errorf("worker layers = %q / %q", r.BaseText, r.RulesText)
			}
		case RoleReviewer, RoleForeman, RolePlanReview:
			if r.Base != InstructionsBaseNone || r.BaseVersion != "" || r.BaseDigest != "" || r.BaseText != "" {
				t.Errorf("%s = %+v, want base none", r.Role, r)
			}
		}
	}
	plain, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range plain.RoleInstructions {
		if r.BaseText != "" || r.RulesText != "" {
			t.Errorf("%s carries text without being asked", r.Role)
		}
	}
}
