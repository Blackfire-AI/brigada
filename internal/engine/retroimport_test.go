package engine

import (
	"database/sql"
	"strings"
	"testing"
)

// TestRetroPrecedence is §14.4's rule on its own: the stored text's
// digest is unchanged, the replaced one in a working copy without the
// retro's commit is behind, anything else is an edit — the replaced text
// with the commit present (a revert) included, and a skill the retro
// added, which replaced nothing, never behind.
func TestRetroPrecedence(t *testing.T) {
	for _, c := range []struct {
		name                   string
		stored, replaced, file string
		hasCommit              bool
		want                   string
	}{
		{"stored text", "new", "old", "new", false, RetroUnchanged},
		{"stored text, commit present", "new", "old", "new", true, RetroUnchanged},
		{"replaced text without the commit", "new", "old", "old", false, RetroBehind},
		{"replaced text with the commit (a revert)", "new", "old", "old", true, RetroEdit},
		{"another text", "new", "old", "mine", false, RetroEdit},
		{"a skill the retro added", "new", "", "", false, RetroEdit},
	} {
		if got := RetroPrecedence(c.stored, c.replaced, c.file, c.hasCommit); got != c.want {
			t.Errorf("%s: RetroPrecedence = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestImportOverRetroTexts: an import meets role texts and a skill a
// landed retro stored with §14.4's precedence. A working copy without the
// retro's commit whose files still hold the replaced texts is behind: the
// import changes none of them and lists each with the commit. Files that
// hold the retro's texts are unchanged and keep the source retro. A
// revert in a working copy that has the commit, and any other edit,
// apply, the result naming the retro text each replaces.
func TestImportOverRetroTexts(t *testing.T) {
	e := newEnv(t)
	const commit = "c0ffee1234567890"
	body := "skills_dir: .brigada/skills\ninstructions:\n  reviewer: r.md\n  worker: w.md\n"
	importFiles := func(reviewer, worker, skill string, anc RetroAncestors) ImportResult {
		t.Helper()
		res, err := e.eng.ImportProjectRetro(e.ctx, envRepo, cfgFile(body), nil,
			map[string]string{RoleReviewer: reviewer, RoleWorker: worker},
			&[]Skill{impSkill("bugfix", skill), impSkill("plain", "plain v1")}, true, anc)
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		return res
	}
	importFiles("rev v1", "work v1", "fix v1", nil)
	// The retro's application, which a later change builds: the three
	// texts it changed, each with the digest of the text it replaced.
	applyRetro := func() {
		t.Helper()
		now := e.clock.Now()
		if err := e.eng.store.Store.Update(e.ctx, func(tx *sql.Tx) error {
			if err := setRoleRetroTx(tx, e.project, RoleReviewer, "rev v2", commit, instructionsDigest("rev v1"), now); err != nil {
				return err
			}
			if err := setRoleRetroTx(tx, e.project, RoleWorker, "work v2", commit, instructionsDigest("work v1"), now); err != nil {
				return err
			}
			return setSkillRetroTx(tx, e.project, impSkill("bugfix", "fix v2"), commit, instructionsDigest("fix v1"))
		}); err != nil {
			t.Fatalf("store the retro texts: %v", err)
		}
	}
	skill := func(name string) Skill {
		t.Helper()
		all, err := e.eng.Skills(e.ctx, envRepo)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range all {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("no skill %s in %+v", name, all)
		return Skill{}
	}
	wantRetro := func(when string) {
		t.Helper()
		for role, text := range map[string]string{RoleReviewer: "rev v2", RoleWorker: "work v2"} {
			if ri := mustRole(t, e, role); ri.Source != SourceRetro || ri.Text != text || ri.RetroCommit != commit {
				t.Errorf("%s: %s = %+v, want the retro's %q kept", when, role, ri, text)
			}
		}
		if s := skill("bugfix"); s.Source != SourceRetro || s.Text != "fix v2" || s.RetroCommit != commit {
			t.Errorf("%s: bugfix = %+v, want the retro's text kept", when, s)
		}
		// The worker's text is the instructions setting (§5.9): the
		// settings view and the text a task copies name the retro's
		// worker text, imported as a retro's text counts (§13.1).
		ps := mustSettings(t, e)
		if sv := settingOf(t, *ps, SettingInstructions); sv.Value != instructionsSummary("work v2") || sv.Source != SourceImported {
			t.Errorf("%s: the instructions setting = %+v, want the retro's worker text, imported", when, sv)
		}
		if err := e.eng.store.Store.View(e.ctx, func(tx *sql.Tx) error {
			text, meta, err := projectInstructionsTx(tx, e.project)
			if err != nil {
				return err
			}
			if text != "work v2" || meta.Source != SourceImported || meta.Digest != instructionsDigest("work v2") {
				t.Errorf("%s: the project instructions = %q %+v, want the retro's worker text", when, text, meta)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	behindKeys := func(res ImportResult) string {
		var keys []string
		for _, b := range res.Behind {
			if b.Commit != commit {
				t.Errorf("behind %s names commit %q, want %q", b.Key, b.Commit, commit)
			}
			keys = append(keys, b.Key)
		}
		return strings.Join(keys, ",")
	}
	appliedOf := func(res ImportResult, key string) *ConfigChange {
		for i := range res.Applied {
			if res.Applied[i].Key == key {
				return &res.Applied[i]
			}
		}
		return nil
	}

	// Behind: the replaced texts in a working copy that lacks the commit,
	// whether the client says so or sends nothing for it.
	applyRetro()
	for _, anc := range []RetroAncestors{nil, {commit: false}} {
		res := importFiles("rev v1", "work v1", "fix v1", anc)
		if got := behindKeys(res); got != "instructions.worker,instructions.reviewer,skill.bugfix" {
			t.Errorf("behind = %q, want the worker, the reviewer and bugfix", got)
		}
		for _, key := range []string{"instructions.reviewer", "instructions.worker", "skill.bugfix"} {
			if c := appliedOf(res, key); c != nil {
				t.Errorf("an import behind the retro applied %+v", *c)
			}
		}
		wantRetro("behind")
	}

	// Unchanged: the retro's own texts, the commit pulled.
	res := importFiles("rev v2", "work v2", "fix v2", RetroAncestors{commit: true})
	if len(res.Behind) != 0 {
		t.Errorf("behind = %+v, want none for files holding the retro's texts", res.Behind)
	}
	for _, key := range []string{"instructions.reviewer", "instructions.worker", "skill.bugfix"} {
		if c := appliedOf(res, key); c != nil {
			t.Errorf("an unchanged file applied %+v", *c)
		}
	}
	wantRetro("unchanged")

	// Undo: the retro reverted, so the files hold the replaced texts in a
	// working copy that has the commit. Each is an edit and applies.
	res = importFiles("rev v1", "work v1", "fix v1", RetroAncestors{commit: true})
	if len(res.Behind) != 0 {
		t.Errorf("behind = %+v, want none after a revert", res.Behind)
	}
	for key, old := range map[string]string{
		"instructions.reviewer": retroReplacedLine(commit, "rev v2"),
		"instructions.worker":   retroReplacedLine(commit, "work v2"),
		"skill.bugfix":          retroReplacedLine(commit, "fix v2"),
	} {
		c := appliedOf(res, key)
		if c == nil || c.Old != old || !strings.HasPrefix(c.Old, "retro c0ffee123456 ") {
			t.Errorf("applied %s = %+v, want it naming the retro text it replaces, %q", key, c, old)
		}
	}
	for role, text := range map[string]string{RoleReviewer: "rev v1", RoleWorker: "work v1"} {
		if ri := mustRole(t, e, role); ri.Source != SourceImported || ri.Text != text || ri.RetroCommit != "" {
			t.Errorf("after the revert %s = %+v, want the file's %q imported", role, ri, text)
		}
	}
	if s := skill("bugfix"); s.Source != SourceImported || s.Text != "fix v1" || s.RetroCommit != "" {
		t.Errorf("after the revert bugfix = %+v, want the file's text imported", s)
	}
	if sv := settingOf(t, *mustSettings(t, e), SettingInstructions); sv.Value != instructionsSummary("work v1") || sv.Source != SourceImported {
		t.Errorf("after the revert the instructions setting = %+v, want the file's worker text", sv)
	}

	// Any other file is an edit, the commit absent or not.
	applyRetro()
	res = importFiles("rev v3", "work v3", "fix v3", nil)
	if len(res.Behind) != 0 {
		t.Errorf("behind = %+v, want none for an edit", res.Behind)
	}
	if c := appliedOf(res, "instructions.reviewer"); c == nil || c.Old != retroReplacedLine(commit, "rev v2") || c.New != instructionsSummary("rev v3") {
		t.Errorf("applied reviewer = %+v, want the retro text it replaces and the file's", c)
	}
	for role, text := range map[string]string{RoleReviewer: "rev v3", RoleWorker: "work v3"} {
		if ri := mustRole(t, e, role); ri.Source != SourceImported || ri.Text != text {
			t.Errorf("after an edit %s = %+v, want the file's %q", role, ri, text)
		}
	}
	if s := skill("bugfix"); s.Source != SourceImported || s.Text != "fix v3" {
		t.Errorf("after an edit bugfix = %+v, want the file's text", s)
	}
	if s := skill("plain"); s.Source != SourceImported || s.Text != "plain v1" {
		t.Errorf("a skill no retro touched = %+v, want it imported as before", s)
	}
}

// TestImportRetroAddedSkill: a skill a retro added replaced nothing, so
// a working copy that lacks its file is behind the retro when it lacks
// the retro's commit, and the import keeps the skill and says so; with
// the commit present the file was deleted or the retro reverted, and the
// import removes it as it removes any skill missing from an import
// (§14.4). A file of its own present is unchanged or an edit as for any
// retro text.
func TestImportRetroAddedSkill(t *testing.T) {
	e := newEnv(t)
	const commit = "c0ffee1234567890"
	body := "skills_dir: .brigada/skills\n"
	importSkills := func(anc RetroAncestors, skills ...Skill) ImportResult {
		t.Helper()
		res, err := e.eng.ImportProjectRetro(e.ctx, envRepo, cfgFile(body), nil, nil, &skills, true, anc)
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		return res
	}
	addTriage := func() {
		t.Helper()
		if err := e.eng.store.Store.Update(e.ctx, func(tx *sql.Tx) error {
			return setSkillRetroTx(tx, e.project, impSkill("triage", "triage v1"), commit, "")
		}); err != nil {
			t.Fatalf("store the retro's skill: %v", err)
		}
	}
	triage := func() (Skill, bool) {
		t.Helper()
		all, err := e.eng.Skills(e.ctx, envRepo)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range all {
			if s.Name == "triage" {
				return s, true
			}
		}
		return Skill{}, false
	}
	plain := impSkill("plain", "plain v1")
	importSkills(nil, plain)
	addTriage()

	// Behind: the working copy lacks the file and the commit.
	for _, anc := range []RetroAncestors{nil, {commit: false}} {
		res := importSkills(anc, plain)
		if len(res.Behind) != 1 || res.Behind[0] != (RetroBehindItem{Key: "skill.triage", Commit: commit}) {
			t.Errorf("behind = %+v, want skill.triage behind the retro", res.Behind)
		}
		if s, ok := triage(); !ok || s.Source != SourceRetro || s.Text != "triage v1" || s.RetroCommit != commit || s.ReplacedDigest != "" {
			t.Errorf("triage after an import behind the retro = %+v (%t), want the retro's skill kept", s, ok)
		}
	}

	// Pulled: the file holds the retro's text, which stays.
	res := importSkills(RetroAncestors{commit: true}, plain, impSkill("triage", "triage v1"))
	if len(res.Behind) != 0 || len(res.Applied) != 0 {
		t.Errorf("result = %+v, want the pulled skill unchanged", res)
	}
	if s, ok := triage(); !ok || s.Source != SourceRetro {
		t.Errorf("triage after the pull = %+v (%t), want the retro's skill", s, ok)
	}

	// The commit present and the file gone: deleted or reverted, removed.
	res = importSkills(RetroAncestors{commit: true}, plain)
	if len(res.Behind) != 0 {
		t.Errorf("behind = %+v, want none once the working copy has the commit", res.Behind)
	}
	if s, ok := triage(); ok {
		t.Errorf("triage after its file went with the commit present = %+v, want it removed", s)
	}

	// A file of its own, the commit absent: an edit, which applies.
	addTriage()
	res = importSkills(nil, plain, impSkill("triage", "triage mine"))
	if len(res.Behind) != 0 || len(res.Applied) != 1 || res.Applied[0].Key != "skill.triage" || res.Applied[0].Old != retroReplacedLine(commit, "triage v1") {
		t.Errorf("result = %+v, want the edit applied over the retro's text", res)
	}
	if s, ok := triage(); !ok || s.Source != SourceImported || s.Text != "triage mine" {
		t.Errorf("triage after an edit = %+v (%t), want the file's text imported", s, ok)
	}
}

// TestMarkBehindRetro: status shows a file behind a landed retro as such
// in place of changed since import (§14.4), and leaves every other line
// as the digest comparison made it.
func TestMarkBehindRetro(t *testing.T) {
	changed := true
	roles := []StatusRoleInstructions{
		{ProjectID: 1, Role: RoleReviewer, Source: SourceRetro, Digest: "new", ReplacedDigest: "old", RetroCommit: "c1", ChangedSinceImport: &changed},
		{ProjectID: 1, Role: RoleForeman, Source: SourceRetro, Digest: "new", ReplacedDigest: "old", RetroCommit: "c2", ChangedSinceImport: &changed},
		{ProjectID: 1, Role: RoleWorker, Source: SourceImported, Digest: "old", ChangedSinceImport: &changed},
	}
	skills := []StatusSkill{
		{ProjectID: 1, Name: "bugfix", Source: SourceRetro, Digest: "new", ReplacedDigest: "old", RetroCommit: "c1", ChangedSinceImport: &changed},
		{ProjectID: 2, Name: "bugfix", Source: SourceRetro, Digest: "new", ReplacedDigest: "old", RetroCommit: "c1", ChangedSinceImport: &changed},
	}
	MarkBehindRetro(roles, skills, 1,
		map[string]string{RoleReviewer: "old", RoleForeman: "old", RoleWorker: "new"},
		map[string]SkillFileDigest{"bugfix": {Digest: "old"}},
		func(c string) bool { return c == "c2" })
	if r := roles[0]; !r.BehindRetro || r.ChangedSinceImport != nil {
		t.Errorf("reviewer = %+v, want behind retro in place of changed since import", r)
	}
	if r := roles[1]; r.BehindRetro || r.ChangedSinceImport == nil {
		t.Errorf("foreman, whose retro commit the working copy has = %+v, want changed since import", r)
	}
	if r := roles[2]; r.BehindRetro {
		t.Errorf("an imported worker = %+v, want no retro mark", r)
	}
	if s := skills[0]; !s.BehindRetro || s.ChangedSinceImport != nil {
		t.Errorf("bugfix = %+v, want behind retro", s)
	}
	if s := skills[1]; s.BehindRetro {
		t.Errorf("another project's bugfix = %+v, want it untouched", s)
	}

	// A skill a retro added whose file the working copy lacks: behind
	// without the commit, only when the client read the skills
	// directory (a nil map says nothing of what is missing).
	added := func() []StatusSkill {
		return []StatusSkill{{ProjectID: 1, Name: "triage", Source: SourceRetro, Digest: "new", RetroCommit: "c1"}}
	}
	none := func(string) bool { return false }
	for _, c := range []struct {
		name   string
		skills map[string]SkillFileDigest
		has    func(string) bool
		want   bool
	}{
		{"missing from the read directory, the commit absent", map[string]SkillFileDigest{}, none, true},
		{"no directory read", nil, none, false},
		{"missing, the commit present", map[string]SkillFileDigest{}, func(string) bool { return true }, false},
	} {
		got := added()
		MarkBehindRetro(nil, got, 1, nil, c.skills, c.has)
		if got[0].BehindRetro != c.want {
			t.Errorf("an added skill %s: behind retro %t, want %t", c.name, got[0].BehindRetro, c.want)
		}
	}
}
