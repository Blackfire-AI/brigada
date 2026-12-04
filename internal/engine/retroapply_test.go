package engine

import (
	"encoding/json"
	"strings"
	"testing"
)

// retroApplyEnv drives the fixture's task to an approved, done state with
// the push gate given, marks it a retro bound to an offer, and seeds the
// texts a retro changes: the foreman's and the worker's role files as an
// import leaves them (the worker's text the instructions setting too), the
// reviewer's under a local override, and one imported skill. It returns
// the retro runner the land job leases to.
func retroApplyEnv(t *testing.T, gate string) (*env, int64) {
	t.Helper()
	e := newEnv(t)
	if gate != "" {
		e.set(map[string]string{SettingGatePush: gate})
	}
	author := e.retroAgented("author", "anthropic", "implement")
	reviewer := e.retroAgented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.exec("UPDATE tasks SET retro = 1 WHERE id = ?", e.task)
	e.exec(`INSERT INTO retro_offers (project_id, tasks, offered_at, retro_task_id) VALUES (?, '[]', ?, ?)`, e.project, seedTS, e.task)
	for _, r := range []struct{ role, source, path string }{
		{RoleForeman, SourceImported, "docs/foreman.md"},
		{RoleWorker, SourceImported, ".brigada/instructions/worker.md"},
		{RoleReviewer, SourceLocal, ".brigada/instructions/reviewer.md"},
	} {
		e.exec(`INSERT OR REPLACE INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at, path)
			VALUES (?, ?, 'a rule', ?, 'h1', ?, ?, ?)`, e.project, r.role, r.source, instructionsDigest("a rule"), seedTS, r.path)
	}
	e.exec(`UPDATE projects SET settings = '{"instructions":"a rule"}', settings_prov = '{"hash":"h1","imported":{"instructions":"a rule"}}' WHERE id = ?`, e.project)
	e.importSkills(Skill{Name: "bugfix", Description: "fix a bug", Text: "reproduce first"})
	return e, author
}

// retroTexts is the texts a retro's land completion carries in the tests:
// the foreman's and the worker's files changed, the reviewer's too (a
// local override, which keeps its text), the bugfix skill changed and a
// triage skill added.
func retroTexts() []RetroText {
	return []RetroText{
		{Path: "docs/foreman.md", Text: "a rule\nplan smaller tasks\n"},
		{Path: ".brigada/instructions/worker.md", Text: "a rule\nrun the tests first\n"},
		{Path: ".brigada/instructions/reviewer.md", Text: "a rule\nread the diff\n"},
		{Path: ".brigada/skills/bugfix/SKILL.md", Skill: &Skill{Name: "bugfix", Description: "fix a bug", Text: "reproduce first, then fix", TreeDigest: "t1"}},
		{Path: ".brigada/skills/triage/SKILL.md", Skill: &Skill{Name: "triage", Description: "sort a report", Text: "read the log"}},
	}
}

// landRetro leases the retro's land job and completes it with a landing
// of commit abc123 in the push state given, carrying texts.
func (e *env) landRetro(owner int64, pushed string, texts []RetroText) {
	e.t.Helper()
	g := e.leaseGit(owner)
	if g == nil || g.Kind != KindLand {
		e.t.Fatalf("the land job was not leased: %+v", g)
	}
	rec := landRecord{TargetBranch: "main", Commit: "abc123", CheckPassed: true, Pushed: pushed, RetroTexts: texts}
	if pushed == "local" {
		rec.PushCmd = "git push origin brigada/waiting/main:main"
	}
	b, err := json.Marshal(rec)
	if err != nil {
		e.t.Fatal(err)
	}
	if ans := e.complete(g, Completion{Result: string(b)}); ans != AnsOK {
		e.t.Fatalf("complete the land job: %s", ans)
	}
}

// assertNotApplied checks that the store still holds the texts
// retroApplyEnv seeded, and the offer records no applied commit.
func (e *env) assertNotApplied(when string) {
	e.t.Helper()
	if n := e.int("SELECT COUNT(*) FROM role_instructions WHERE project_id = ? AND (source = ? OR text <> 'a rule')", e.project, SourceRetro); n != 0 {
		e.t.Errorf("%s: %d role rows changed, want none", when, n)
	}
	if n := e.int("SELECT COUNT(*) FROM skills WHERE project_id = ? AND (source = ? OR name <> 'bugfix')", e.project, SourceRetro); n != 0 {
		e.t.Errorf("%s: %d skill rows changed or added, want none", when, n)
	}
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `"a rule"`) || strings.Contains(got, "run the tests") {
		e.t.Errorf("%s: settings = %s, want the old worker text", when, got)
	}
	if n := e.int("SELECT COUNT(*) FROM retro_offers WHERE retro_task_id = ? AND applied_commit IS NOT NULL", e.task); n != 0 {
		e.t.Errorf("%s: the offer records an applied commit", when)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evRetroApplied); n != 0 {
		e.t.Errorf("%s: %d retro_applied events, want none", when, n)
	}
}

// assertApplied checks the application of retroTexts at commit abc123.
func (e *env) assertApplied() {
	e.t.Helper()
	old := instructionsDigest("a rule")
	for role, text := range map[string]string{RoleForeman: "a rule\nplan smaller tasks\n", RoleWorker: "a rule\nrun the tests first\n"} {
		ri := mustRole(e.t, e, role)
		if ri.Source != SourceRetro || ri.Text != text || ri.RetroCommit != "abc123" || ri.ReplacedDigest != old {
			e.t.Errorf("%s after the application = %+v, want the retro's text with its commit and the replaced digest", role, ri)
		}
	}
	if p := e.str("SELECT path FROM role_instructions WHERE project_id = ? AND role = ?", e.project, RoleWorker); p != ".brigada/instructions/worker.md" {
		e.t.Errorf("worker path = %q, want the file the text came from", p)
	}
	if ri := mustRole(e.t, e, RoleReviewer); ri.Source != SourceLocal || ri.Text != "a rule" {
		e.t.Errorf("reviewer = %+v, want the local override kept", ri)
	}
	// The worker's text is the instructions setting too, marked the
	// import's, so the settings view names the same text.
	if got := e.str("SELECT settings FROM projects WHERE id = ?", e.project); !strings.Contains(got, `run the tests first`) {
		e.t.Errorf("settings = %s, want the retro's worker text", got)
	}
	if got := e.str("SELECT settings_prov FROM projects WHERE id = ?", e.project); !strings.Contains(got, `run the tests first`) || !strings.Contains(got, `"hash":"h1"`) {
		e.t.Errorf("settings provenance = %s, want the retro's worker text marked imported under the same hash", got)
	}
	skills, err := e.eng.Skills(e.ctx, envRepo)
	if err != nil {
		e.t.Fatal(err)
	}
	byName := map[string]Skill{}
	for _, s := range skills {
		byName[s.Name] = s
	}
	if s := byName["bugfix"]; s.Source != SourceRetro || s.Text != "reproduce first, then fix" || s.RetroCommit != "abc123" ||
		s.ReplacedDigest != instructionsDigest("reproduce first") || s.TreeDigest != "t1" {
		e.t.Errorf("bugfix = %+v, want the retro's text", s)
	}
	if s := byName["triage"]; s.Source != SourceRetro || s.Text != "read the log" || s.ReplacedDigest != "" {
		e.t.Errorf("triage = %+v, want the retro's new skill", s)
	}
	if got := e.str("SELECT COALESCE(applied_commit, '') FROM retro_offers WHERE retro_task_id = ?", e.task); got != "abc123" {
		e.t.Errorf("offer applied_commit = %q, want abc123", got)
	}
	p, ok := e.taskEvent(e.task, evRetroApplied)
	if !ok || p.Commit != "abc123" || len(p.RetroTexts) != 4 {
		e.t.Fatalf("retro_applied = %+v (%v), want the commit and four texts", p, ok)
	}
	got := map[string]retroTextDigest{}
	for _, d := range p.RetroTexts {
		got[d.Key] = d
	}
	for key, want := range map[string]retroTextDigest{
		"instructions.foreman": {Old: old, New: instructionsDigest("a rule\nplan smaller tasks\n")},
		"instructions.worker":  {Old: old, New: instructionsDigest("a rule\nrun the tests first\n")},
		"skill.bugfix":         {Old: instructionsDigest("reproduce first"), New: instructionsDigest("reproduce first, then fix")},
		"skill.triage":         {New: instructionsDigest("read the log")},
	} {
		if d := got[key]; d.Old != want.Old || d.New != want.New {
			e.t.Errorf("retro_applied %s = %+v, want %+v", key, d, want)
		}
	}
	if n := e.int("SELECT COUNT(*) FROM foreman_inbox fi JOIN events ev ON ev.id = fi.event_id WHERE ev.kind = ?", evRetroApplied); n != 0 {
		e.t.Errorf("retro_applied is in the foreman's inbox %d times, want a plain log record", n)
	}
	if n := e.int("SELECT retro_pending FROM landings WHERE task_id = ?", e.task); n != 0 {
		e.t.Errorf("the landing still waits to apply its texts")
	}
}

// TestRetroAppliedAtItsPush: a retro landed and pushed by brigada applies
// its texts at once (§14.4), and a task created afterwards resolves the
// applied texts: the worker's role text and the changed skill.
func TestRetroAppliedAtItsPush(t *testing.T) {
	e, author := retroApplyEnv(t, "")
	e.landRetro(author, "pushed", retroTexts())
	e.assertApplied()

	task := e.createPlan([]PlanTask{{Spec: "fix the parser", Skills: []string{"bugfix"}}}).TaskID
	if got := e.str("SELECT instructions FROM tasks WHERE id = ?", task); got != "a rule\nrun the tests first\n" {
		t.Errorf("a later task's worker text = %q, want the retro's", got)
	}
	if got := e.str("SELECT skills FROM tasks WHERE id = ?", task); !strings.Contains(got, "reproduce first, then fix") {
		t.Errorf("a later task's skills = %s, want the retro's bugfix text", got)
	}
}

// TestRetroAppliedAtPublication: a landing that waits for its push
// changes nothing in the store (§14.4); the texts apply when the commit is
// published — brigada's push after the user's release under ask, the
// trailer scan finding it on the branch under never, where the push is
// the user's.
func TestRetroAppliedAtPublication(t *testing.T) {
	t.Run("ask", func(t *testing.T) {
		e, author := retroApplyEnv(t, GateAsk)
		e.landRetro(author, "waiting", retroTexts())
		e.assertNotApplied("waiting at the push gate")
		if _, err := e.eng.PushApprove(e.ctx, envRepo); err != nil {
			t.Fatal(err)
		}
		e.landPushPhase(author)
		e.assertApplied()
	})
	t.Run("never", func(t *testing.T) {
		e, author := retroApplyEnv(t, GateNever)
		e.landRetro(author, "local", retroTexts())
		e.assertNotApplied("left to the user's push")
		e.trailerOK(e.task)
		if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
			t.Fatal(err)
		}
		e.assertApplied()
	})
}

// landPushPhase leases the push phase the user's release queued and
// completes it with the push of abc123.
func (e *env) landPushPhase(owner int64) {
	e.t.Helper()
	g := e.leaseGit(owner)
	if g == nil || g.Kind != KindLand || !g.Push {
		e.t.Fatalf("the push phase was not leased: %+v", g)
	}
	if ans := e.complete(g, Completion{Result: `{"target_branch":"main","commit":"abc123","pushed":"pushed"}`}); ans != AnsOK {
		e.t.Fatalf("complete the push: %s", ans)
	}
}

// TestRetroApplicationIsAllOrNothing: when any text fails the import's
// validation, or the completion carried none, nothing is stored (§14.4):
// the landing stands, no retro_applied is recorded, and retro_apply_failed
// wakes the foreman with the reason.
func TestRetroApplicationIsAllOrNothing(t *testing.T) {
	cases := []struct {
		name  string
		texts func() []RetroText
		why   string
	}{
		{"a role text with a NUL", func() []RetroText {
			return append(retroTexts(), RetroText{Path: "docs/foreman.md", Text: "a\x00b"})[1:]
		}, "NUL"},
		{"a skill over its bound", func() []RetroText {
			return append(retroTexts(), RetroText{Path: ".brigada/skills/big/SKILL.md",
				Skill: &Skill{Name: "big", Description: "too long", Text: strings.Repeat("x", MaxSkillBytes+1)}})
		}, ".brigada/skills/big/SKILL.md"},
		{"a skill whose frontmatter the runner refused", func() []RetroText {
			return append(retroTexts(), RetroText{Path: ".brigada/skills/bad/SKILL.md", Error: "frontmatter has no description"})
		}, "frontmatter has no description"},
		{"a skill named for another directory", func() []RetroText {
			return append(retroTexts(), RetroText{Path: ".brigada/skills/one/SKILL.md", Skill: &Skill{Name: "two", Description: "d", Text: "t"}})
		}, `"two"`},
		{"a removed skill", func() []RetroText {
			return append(retroTexts()[:3], RetroText{Path: ".brigada/skills/bugfix/SKILL.md", Removed: true})
		}, "removed"},
		{"a path that is no listed file", func() []RetroText {
			return append(retroTexts(), RetroText{Path: "README.md", Text: "x"})
		}, "README.md"},
		{"no texts", func() []RetroText { return nil }, retroTextsMissing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, author := retroApplyEnv(t, "")
			e.landRetro(author, "pushed", c.texts())
			e.assertNotApplied("after the refusal")
			if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ? AND pushed = 'pushed'", e.task); n != 1 {
				t.Errorf("landing records = %d, want the landing to stand", n)
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
				t.Errorf("the retro is %s, want done", state)
			}
			p, ok := e.taskEvent(e.task, evRetroApplyFailed)
			if !ok || p.Commit != "abc123" || !strings.Contains(p.Reason, c.why) {
				t.Errorf("retro_apply_failed = %+v (%v), want the commit and a reason naming %q", p, ok, c.why)
			}
			if n := e.int("SELECT COUNT(*) FROM foreman_inbox fi JOIN events ev ON ev.id = fi.event_id WHERE ev.kind = ?", evRetroApplyFailed); n != 1 {
				t.Errorf("retro_apply_failed in the inbox %d times, want once: it wakes the foreman", n)
			}
			// The application ran once: a later publication of the
			// project applies nothing again.
			if err := e.eng.RecordLanded(e.ctx, envRepo, "main", nil); err != nil {
				t.Fatal(err)
			}
			if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evRetroApplyFailed); n != 1 {
				t.Errorf("retro_apply_failed recorded %d times, want once", n)
			}
		})
	}
}

// TestPlainLandingKeepsNoRetroTexts: a landing that is no retro's keeps no
// texts and applies nothing, whatever its record carries.
func TestPlainLandingKeepsNoRetroTexts(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.landRetro(author, "pushed", retroTexts())
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ? AND retro_pending = 0 AND retro_texts = ''", e.task); n != 1 {
		t.Errorf("a plain landing kept retro texts")
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind IN (?, ?)", evRetroApplied, evRetroApplyFailed); n != 0 {
		t.Errorf("a plain landing recorded %d retro application events", n)
	}
}

// TestRetroPlanDoneNamesTheChangedTexts: a retro plan's plan_done marks
// it a retro's and names the texts its landed commit changed, in the
// done report too (§14.5, §10).
func TestRetroPlanDoneNamesTheChangedTexts(t *testing.T) {
	e, author := retroApplyEnv(t, "")
	texts := retroTexts()
	texts = append(texts, RetroText{Path: ".brigada/skills/old/SKILL.md", Removed: true})
	e.landRetro(author, "pushed", texts)
	done := e.retroEvents(evPlanDone)
	if len(done) != 1 {
		t.Fatalf("plan_done events = %d, want 1", len(done))
	}
	want := []string{"docs/foreman.md", ".brigada/instructions/worker.md", ".brigada/instructions/reviewer.md",
		".brigada/skills/bugfix/SKILL.md", ".brigada/skills/triage/SKILL.md", ".brigada/skills/old/SKILL.md (removed)"}
	if !done[0].Retro || strings.Join(done[0].RetroChanged, "|") != strings.Join(want, "|") {
		t.Errorf("plan_done retro %t changed %q, want true and %q", done[0].Retro, done[0].RetroChanged, want)
	}
	if !strings.Contains(done[0].Reason, "retro changed: docs/foreman.md, ") {
		t.Errorf("done report = %q, want the changed texts named", done[0].Reason)
	}
}
