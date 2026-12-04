package engine

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// retroAgented registers a runner with one agent, as agented does, that
// also advertises retro (§14.3): the runner a retro's jobs lease to.
func (e *env) retroAgented(name, family string, classes ...string) int64 {
	e.t.Helper()
	id, err := e.eng.Register(e.ctx, name, 0, []AgentAdvert{{
		Adapter: "fake", Harness: name, Model: family + "-1",
		Family: family, Account: family, Classes: classes,
	}}, CapabilityRetro)
	if err != nil {
		e.t.Fatalf("register %s: %v", name, err)
	}
	return id
}

// seedRoleFiles stores role texts as an import leaves them, each with
// the file the instructions map named, and the reviewer's under a local
// override.
func (e *env) seedRoleFiles() {
	e.t.Helper()
	for _, r := range []struct{ role, source, path string }{
		{RoleForeman, SourceImported, "docs/foreman.md"},
		{RoleWorker, SourceImported, ".brigada/instructions/worker.md"},
		{RoleReviewer, SourceLocal, ".brigada/instructions/reviewer.md"},
	} {
		e.exec(`INSERT OR REPLACE INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at, path)
			VALUES (?, ?, 'a rule', ?, '', '', ?, ?)`, e.project, r.role, r.source, seedTS, r.path)
	}
}

// TestRegisterRecordsCapabilities: a register records the capabilities
// the runner advertises, each once, and a re-register replaces them
// (§12.3, §14.3).
func TestRegisterRecordsCapabilities(t *testing.T) {
	e := newEnv(t)
	id, err := e.eng.Register(e.ctx, "r", 0, nil, CapabilityRetro, "later", CapabilityRetro, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT capabilities FROM runners WHERE id = ?", id); got != `["later","retro"]` {
		t.Errorf("capabilities = %s, want later and retro once each", got)
	}
	if _, err := e.eng.Register(e.ctx, "r", 0, nil); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT capabilities FROM runners WHERE id = ?", id); got != `[]` {
		t.Errorf("capabilities after a bare re-register = %s, want none", got)
	}
}

// TestRetroJobsLeaseOnlyToARetroRunner: a retro's work, review and land
// jobs go only to a runner that advertises retro (§14.3). With none
// registered the work waits held on the no_retro layer, past the queue
// TTL, and a runner that registers with retro lifts the hold and takes
// it. Its work grant and its land grant carry the listed files: the role
// files less the local override, then the skills pattern.
func TestRetroJobsLeaseOnlyToARetroRunner(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.QueueTTL = time.Minute })
	e.offerOpen(1)
	e.setSettings(`{"retro_min_tasks": 1, "skills_dir": "kit/skills"}`)
	e.seedRoleFiles()
	res := e.createPlan([]PlanTask{retroTask()})
	task, work := res.Tasks[0].TaskID, res.Tasks[0].JobID
	want := []string{"docs/foreman.md", ".brigada/instructions/worker.md", "kit/skills/*/SKILL.md"}

	plain := e.agented("plain", "anthropic", "implement", "review")
	if g := e.leaseAny(plain); g != nil {
		t.Fatalf("a runner without retro leased %s job %d", g.Kind, g.JobID)
	}
	e.clock.Advance(2 * time.Minute)
	e.mustSweep()
	if got := e.str("SELECT status || ' ' || COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", work); got != "queued "+layerNoRetro {
		t.Fatalf("work with no retro runner = %q, want queued and held on %s", got, layerNoRetro)
	}

	author := e.retroAgented("author", "anthropic", "implement")
	e.mustSweep()
	if got := e.str("SELECT COALESCE(cap_held_layer, '') FROM jobs WHERE id = ?", work); got != "" {
		t.Errorf("hold after a retro runner registered = %q, want lifted", got)
	}
	g := e.leaseAny(author)
	if g == nil || g.JobID != work {
		t.Fatalf("the retro runner leased %+v, want the retro's work", g)
	}
	if !slices.Equal(g.RetroFiles, want) {
		t.Errorf("work grant files = %q, want %q", g.RetroFiles, want)
	}
	if ans := e.complete(g, doneOn(branchOf(task), passCheck)); ans != AnsOK {
		t.Fatalf("complete the retro's work: %s", ans)
	}

	if g := e.leaseAny(plain); g != nil {
		t.Fatalf("a runner without retro leased the retro's %s job", g.Kind)
	}
	reviewer := e.retroAgented("reviewer", "google", "implement", "review")
	e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)

	land := e.int("SELECT id FROM jobs WHERE kind = 'land' AND status = 'queued'")
	if land == 0 {
		t.Fatalf("no land job queued for the approved retro; events %v", e.eventKinds())
	}
	if g := e.leaseGit(plain); g != nil {
		t.Fatalf("a runner without retro leased the land job %d", g.JobID)
	}
	lg := e.leaseGit(author)
	if lg == nil || lg.JobID != land {
		t.Fatalf("the retro runner leased %+v, want the land job %d", lg, land)
	}
	if !slices.Equal(lg.RetroFiles, want) {
		t.Errorf("land grant files = %q, want %q", lg.RetroFiles, want)
	}
	if lg.LandBatch {
		if len(lg.LandMembers) != 1 || !slices.Equal(lg.LandMembers[0].RetroFiles, want) {
			t.Errorf("land members = %+v, want the retro with its files", lg.LandMembers)
		}
	}
}

// TestOrdinaryJobsCarryNoRetroFiles: an ordinary task's work leases to a
// runner without retro, as before, and its grant names no listed files.
func TestOrdinaryJobsCarryNoRetroFiles(t *testing.T) {
	e := newEnv(t)
	e.seedRoleFiles()
	res := e.createPlan(nTasks(1))
	plain := e.agented("plain", "anthropic", "implement")
	g := e.leaseAny(plain)
	if g == nil || g.JobID != res.Tasks[0].JobID {
		t.Fatalf("the ordinary work was not leased: %+v", g)
	}
	if g.RetroFiles != nil {
		t.Errorf("ordinary grant files = %q, want none", g.RetroFiles)
	}
}

// TestImportRecordsRoleFiles: an import keeps the file the instructions
// map names for each role, and a role the map drops loses it (§14.3).
func TestImportRecordsRoleFiles(t *testing.T) {
	e := newEnv(t)
	repo := e.str("SELECT repo_url FROM projects WHERE id = ?", e.project)
	yaml := "schema: 1\nrepo: example.invalid/brigada\ninstructions:\n  worker:\n  reviewer: docs/review.md\n"
	if _, err := e.eng.ImportProject(e.ctx, repo, []byte(yaml), nil, map[string]string{RoleWorker: "w", RoleReviewer: "r"}, nil, true); err != nil {
		t.Fatalf("import: %v", err)
	}
	for role, want := range map[string]string{RoleWorker: DefaultRoleFile(RoleWorker), RoleReviewer: "docs/review.md"} {
		if got := e.str("SELECT path FROM role_instructions WHERE project_id = ? AND role = ?", e.project, role); got != want {
			t.Errorf("%s file = %q, want %q", role, got, want)
		}
	}
	yaml = "schema: 1\nrepo: example.invalid/brigada\ninstructions:\n  worker:\n"
	if _, err := e.eng.ImportProject(e.ctx, repo, []byte(yaml), nil, map[string]string{RoleWorker: "w"}, nil, true); err != nil {
		t.Fatalf("second import: %v", err)
	}
	if n := e.int("SELECT COUNT(*) FROM role_instructions WHERE project_id = ? AND role = ? AND path <> ''", e.project, RoleReviewer); n != 0 {
		t.Errorf("the dropped reviewer still names a file")
	}
}

// TestRetroPathCheckParksTheMember: a retro member the landing's path
// check refused, here for .brigada/project.yaml, comes back parked with
// the paths named (§12.3, §14.3): nothing of it lands, the task waits for
// the foreman with task_land_failed naming the paths, whose remedy is
// task_restart, and the other members of the batch land.
func TestRetroPathCheckParksTheMember(t *testing.T) {
	e, tasks, blocker := landBatchEnv(t)
	e.exec("UPDATE tasks SET retro = 1 WHERE id = ?", tasks[1])
	if ans, err := e.eng.Cancel(e.ctx, blocker); err != nil || ans != AnsOK {
		t.Fatalf("cancel the stand-in batch: %s, %v", ans, err)
	}
	e.formBatch()
	plain := e.agented("plain", "anthropic", "implement")
	if g := e.leaseGit(plain); g != nil {
		t.Fatalf("a runner without retro leased the batch holding a retro: job %d", g.JobID)
	}
	g := e.leaseGit(e.retroAgented("knows-retros", "anthropic", "implement"))
	if g == nil || !g.LandBatch {
		t.Fatalf("leased %+v, want the batch grant", g)
	}
	for _, m := range g.LandMembers {
		if (m.TaskID == tasks[1]) != (len(m.RetroFiles) > 0) {
			t.Errorf("member %d carries listed files %q; want them on the retro alone", m.TaskID, m.RetroFiles)
		}
	}
	why := "the landing's path check refused it: the retro changes 1 path(s) outside its listed files: .brigada/project.yaml (a retro changes only its listed files); nothing of it landed"
	c := batchResult(t, "",
		landedResult(tasks[0], "c0"),
		landMemberResult{TaskID: tasks[1], Outcome: landMemberParked, Reason: why},
		landedResult(tasks[2], "c2"),
		landedResult(tasks[3], "c3"))
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete the batch: %s", ans)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", tasks[1]); n != 0 {
		t.Errorf("the refused retro has %d landing records, want none", n)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", tasks[1]); state != taskNeedsForeman {
		t.Errorf("the refused retro is %s, want needs_foreman", state)
	}
	if p, ok := e.taskEvent(tasks[1], evTaskLandFailed); !ok || !strings.Contains(p.Reason, ProjectConfigPath) {
		t.Errorf("the refused retro's land failure = %+v (%v), want the path named", p, ok)
	}
	for _, id := range []int64{tasks[0], tasks[2], tasks[3]} {
		if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", id); n != 1 {
			t.Errorf("landings of task %d = %d, want 1", id, n)
		}
	}
}
