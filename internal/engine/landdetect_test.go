package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The trailer landing's fixture (§7.1): the branch and head trailerOK
// records for a task, which a matching LandedCommit candidate carries.
const (
	trailerBranch = "task/1-1"
	trailerHead   = "9d3c2b1a09876543210987654321098765432109"
)

// trailerOK makes a trailer landing for the task validatable (§7.1):
// the task's result branch is recorded — trailerBranch when the task
// has none yet — and the task's last done author job's result names the
// head, a minimal done work job inserted when the task has none, so a
// candidate from trailerFor passes recordLandedTx's check.
func (e *env) trailerOK(task int64) {
	e.t.Helper()
	if e.str("SELECT COALESCE(branch, '') FROM tasks WHERE id = ?", task) == "" {
		e.exec("UPDATE tasks SET branch = ? WHERE id = ?", trailerBranch, task)
	}
	branch := e.str("SELECT branch FROM tasks WHERE id = ?", task)
	res, err := json.Marshal(struct {
		Result string `json:"result"`
	}{`{"status":"done","summary":"s","branch":"` + branch + `","head":"` + trailerHead + `","commit_message":"feat: add the thing"}`})
	if err != nil {
		e.t.Fatal(err)
	}
	if e.int(`SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done'`, task) > 0 {
		e.exec(`UPDATE jobs SET result = ? WHERE id = (SELECT id FROM jobs WHERE task_id = ? AND kind IN ('work', 'fix') AND status = 'done' ORDER BY id DESC LIMIT 1)`,
			string(res), task)
		return
	}
	e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
		VALUES (?, ?, 'work', ?, 'fresh', 'the prompt', 'done', ?, ?, ?)`,
		e.project, task, fmt.Sprintf("task:%d", task), string(res), seedTS, seedTS)
}

// trailerFor is a candidate carrying a trailerOK'd task's own
// branch@head: the branch the task records and the head its last done
// author job's result names.
func (e *env) trailerFor(task int64, commit string) LandedCommit {
	e.t.Helper()
	return LandedCommit{TaskID: task, Commit: commit,
		Branch: e.str("SELECT COALESCE(branch, '') FROM tasks WHERE id = ?", task), Head: trailerHead}
}

// TestRecordLandedMarksTrailerTasks: a task whose Brigada-Task trailer is
// reported on the project's default branch gets a landing record with the
// commit and the trailer's branch and head, source 'trailer' and pushed,
// and a repeat report is a no-op.
func TestRecordLandedMarksTrailerTasks(t *testing.T) {
	e := newEnv(t)
	e.trailerOK(e.task)

	err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 1 {
		t.Fatalf("landings rows = %d, want 1", n)
	}
	if got := e.str("SELECT commit_sha FROM landings WHERE task_id = ?", e.task); got != "abc123" {
		t.Errorf("commit = %q, want abc123", got)
	}
	if got := e.str("SELECT pushed FROM landings WHERE task_id = ?", e.task); got != "pushed" {
		t.Errorf("pushed = %q, want pushed", got)
	}
	if got := e.str("SELECT source FROM landings WHERE task_id = ?", e.task); got != "trailer" {
		t.Errorf("source = %q, want trailer", got)
	}
	if got := e.str("SELECT target_branch FROM landings WHERE task_id = ?", e.task); got != "main" {
		t.Errorf("target_branch = %q, want main", got)
	}
	if got := e.str("SELECT COALESCE(trailer_branch, '') FROM landings WHERE task_id = ?", e.task); got != trailerBranch {
		t.Errorf("trailer_branch = %q, want %q", got, trailerBranch)
	}
	if got := e.str("SELECT COALESCE(trailer_head, '') FROM landings WHERE task_id = ?", e.task); got != trailerHead {
		t.Errorf("trailer_head = %q, want %q", got, trailerHead)
	}

	// A repeat detection is idempotent: no second row, no error.
	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 1 {
		t.Errorf("landings rows after a repeat = %d, want 1", n)
	}
}

// TestRecordLandedIgnoresOtherProject: a trailer naming another project's
// task id is not recorded — the engine matches the task to the project
// the repo URL names, even for a candidate that would validate.
func TestRecordLandedIgnoresOtherProject(t *testing.T) {
	e := newEnv(t)
	other := e.addProject("https://example.invalid/other.git")
	otherPlan := e.addPlanState(other, "the other plan", "active", e.clock.Now())
	otherTask := e.addTaskToPlan(otherPlan, "another task", "ready")
	e.trailerOK(otherTask)

	err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(otherTask, "abc123")})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", otherTask); n != 0 {
		t.Errorf("landings rows for the other project's task = %d, want 0", n)
	}
	// A no-such task is ignored too.
	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{{TaskID: 999999, Commit: "abc123", Branch: trailerBranch, Head: trailerHead}}); err != nil {
		t.Fatal(err)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = 999999"); n != 0 {
		t.Errorf("landings rows for a missing task = %d, want 0", n)
	}
}

// TestRecordLandedRefusesMismatchedTrailer: an old commit whose
// Brigada-Branch trailer does not name the task's recorded branch and
// approved head — a reused id's ancient trailer on an unrelated commit —
// is refused: no landing is recorded and the task is untouched. A
// candidate with no Brigada-Branch trailer at all, and one with a
// matching branch but an unapproved head, are refused with it.
func TestRecordLandedRefusesMismatchedTrailer(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)

	// The wedge's shape: an old main commit carrying the previous
	// store's trailer for the reused id.
	err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{
		{TaskID: e.task, Commit: "a7b61ba4", Branch: "brigada/task-4", Head: "0e31d17aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{TaskID: e.task, Commit: "b0r3n0tr"},
		{TaskID: e.task, Commit: "c0ffee00", Branch: trailerBranch, Head: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landings rows = %d, want none for a mismatched trailer", n)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("task state = %q, want done, untouched", state)
	}
}

// TestRecordLandedLeavesRetiredTaskAlone: a retired task never lands by
// any path (§6.2), so a candidate that would validate against the task's
// own branch and approved head records nothing and the task stays retired.
func TestRecordLandedLeavesRetiredTaskAlone(t *testing.T) {
	e := newEnv(t)
	e.trailerOK(e.task)
	e.exec("UPDATE tasks SET state = ? WHERE id = ?", taskRetired, e.task)

	if err := e.eng.RecordLanded(e.ctx, envRepo, "main",
		[]LandedCommit{e.trailerFor(e.task, "8e37d19e")}); err != nil {
		t.Fatal(err)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landings rows = %d, want none for a retired task", n)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskRetired {
		t.Errorf("task state = %q, want retired", state)
	}
}

// TestRecordLandedPicksTheMatchingNewestCandidate: a reused id's
// candidates arrive newest first — the task's real work and an old false
// one — and the candidate whose branch@head names the task's approved
// work is recorded; the false one is refused, the record stays the real
// one, and there is only ever one row.
func TestRecordLandedPicksTheMatchingNewestCandidate(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)

	falseOld := LandedCommit{TaskID: e.task, Commit: "a7b61ba4", Branch: "brigada/task-4", Head: "0e31d17aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	newest := e.trailerFor(e.task, "8e37d19eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")

	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{newest, falseOld}); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT commit_sha FROM landings WHERE task_id = ?", e.task); got != newest.Commit {
		t.Errorf("commit = %q, want the real newest %q", got, newest.Commit)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 1 {
		t.Errorf("landings rows = %d, want 1", n)
	}
}

// TestRecordLandedFalseOldestStillFindsTheReal: the false oldest walks
// first and the real newest second: the mismatched candidate is refused
// and the matching one is recorded all the same.
func TestRecordLandedFalseOldestStillFindsTheReal(t *testing.T) {
	e := newEnv(t)
	e.trailerOK(e.task)

	falseOld := LandedCommit{TaskID: e.task, Commit: "a7b61ba4", Branch: "brigada/task-4", Head: "0e31d17aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main",
		[]LandedCommit{falseOld, e.trailerFor(e.task, "8e37d19e")}); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT commit_sha FROM landings WHERE task_id = ?", e.task); got != "8e37d19e" {
		t.Errorf("commit = %q, want the real newest 8e37d19e", got)
	}
}

// TestRecordLandedShownInStatus: a task with a landing record is marked
// landed in the status's plan listing.
func TestRecordLandedShownInStatus(t *testing.T) {
	e := newEnv(t)
	e.trailerOK(e.task)
	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}

	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Plans) != 1 || len(st.Plans[0].Tasks) != 1 {
		t.Fatalf("status plans/tasks = %d/%d, want 1/1", len(st.Plans), len(st.Plans[0].Tasks))
	}
	if !st.Plans[0].Tasks[0].Landed {
		t.Errorf("the task is not marked landed in status: %+v", st.Plans[0].Tasks[0])
	}
}

// TestRecordLandedClearsLandConflict: a task parked at needs_foreman by a
// land conflict whose Brigada-Task trailer then appears on the default
// branch returns to done, its needs-you line gone, and a landing recorded.
func TestRecordLandedClearsLandConflict(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)
	g := e.leaseGit(author)
	if g == nil {
		t.Fatal("the land job was not leased")
	}
	if ans := e.complete(g, Completion{Result: `{"target_branch":"main","commit":"","check_passed":false,"conflict_files":["a.go"]}`}); ans != AnsOK {
		t.Fatalf("complete the land job: %s", ans)
	}
	if _, ok := e.needsYouTask(e.task); !ok {
		t.Fatal("the conflict raised no needs-you line")
	}

	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("task state = %q, want done", state)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you line left after the landing: %+v", it)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 1 {
		t.Errorf("landings rows = %d, want 1", n)
	}
}

// TestRecordLandedClearsRejectedPush: a landing waiting at the push gate,
// whose push was rejected and parked the task, is pushed and done once its
// trailer is on the branch; neither the park nor "waits to push" remains.
func TestRecordLandedClearsRejectedPush(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)
	g := e.leaseGit(author)
	if g == nil {
		t.Fatal("the land job was not leased")
	}
	if ans := e.complete(g, Completion{Result: `{"target_branch":"main","commit":"e7db0c2","check_passed":true,"pushed":"waiting"}`}); ans != AnsOK {
		t.Fatalf("complete the land job: %s", ans)
	}
	if _, err := e.eng.PushApprove(e.ctx, "https://example.invalid/brigada.git"); err != nil {
		t.Fatal(err)
	}
	g = e.leaseGit(author)
	if g == nil {
		t.Fatal("the push job was not leased")
	}
	if ans := e.complete(g, Completion{Error: "push e7db0c2 to main: ! [rejected] (non-fast-forward)"}); ans != AnsOK {
		t.Fatalf("complete the push job: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Fatalf("task state = %q, want needs_foreman after the rejected push", state)
	}

	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "f00dcafe")}); err != nil {
		t.Fatal(err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("task state = %q, want done", state)
	}
	if got := e.str("SELECT pushed FROM landings WHERE task_id = ?", e.task); got != "pushed" {
		t.Errorf("pushed = %q, want pushed", got)
	}
	if got := e.str("SELECT commit_sha FROM landings WHERE task_id = ?", e.task); got != "f00dcafe" {
		t.Errorf("commit = %q, want the trailer's commit f00dcafe", got)
	}
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range st.NeedsYou {
		if it.Kind == "task" && it.ID == e.task {
			t.Errorf("needs-you line left after the landing: %+v", it)
		}
	}
}

// TestRecordLandedSettlesLocalLanding: a gate_push never landing whose
// trailer shows on the branch is pushed, and its push command leaves the
// needs-you queue.
func TestRecordLandedSettlesLocalLanding(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)
	g := e.leaseGit(author)
	if g == nil {
		t.Fatal("the land job was not leased")
	}
	if ans := e.complete(g, Completion{Result: `{"target_branch":"main","commit":"e7db0c2","check_passed":true,"pushed":"local","push_cmd":"git push"}`}); ans != AnsOK {
		t.Fatalf("complete the land job: %s", ans)
	}
	if it, ok := e.needsYouTask(e.task); !ok || !strings.Contains(it.Reason, "git push") {
		t.Fatalf("needs-you entry = %+v (%t), want the push command", it, ok)
	}
	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "f00dcafe")}); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT pushed FROM landings WHERE task_id = ?", e.task); got != "pushed" {
		t.Errorf("pushed = %q, want pushed", got)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you line left after the landing: %+v", it)
	}
}

// TestRejectedPushOfLandedTaskRaisesNothing: a push rejected as
// non-fast-forward, for a task already recorded landed by its trailer,
// parks nothing and raises no land failure.
func TestRejectedPushOfLandedTaskRaisesNothing(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)
	g := e.leaseGit(author)
	if g == nil {
		t.Fatal("the land job was not leased")
	}
	if err := e.eng.RecordLanded(e.ctx, "https://example.invalid/brigada.git", "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if ans := e.complete(g, Completion{Error: "push e7db0c2 to main: ! [rejected] (non-fast-forward)"}); ans != AnsOK {
		t.Fatalf("complete the land job: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("task state = %q, want done", state)
	}
	if _, ok := e.eventPayloadOf(evTaskLandFailed); ok {
		t.Error("a task_land_failed event was raised for a landed task")
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", e.plan); got != "done" {
		t.Errorf("plan state = %q, want done once the land job ended", got)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you line raised: %+v", it)
	}
}

// TestPlanCloseWaitsForTheLastLanding: a done, approved task with no
// landing record and no hold — its land job retired with no outcome, as
// plan 84's tasks sat done behind a dependency held at the land gate
// (#133) — keeps the plan open: no plan_done is written until the
// landing is recorded, and the report that closes the plan names both
// tasks as landed, never "not yet landed".
func TestPlanCloseWaitsForTheLastLanding(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")

	first := e.task
	second := e.addTask("{}")

	// The first task lands: its land job completes pushed.
	e.runToDone(author, reviewer)
	g := e.leaseGit(author)
	if g == nil || g.TaskID != first {
		t.Fatalf("the first task's land job was not leased: %+v", g)
	}
	if ans := e.complete(g, Completion{Result: `{"target_branch":"main","commit":"abc123","check_passed":true,"pushed":"pushed"}`}); ans != AnsOK {
		t.Fatalf("complete the first task's land: %s", ans)
	}

	// The second task reaches done and approved; its land job is queued,
	// so the plan stays open until the landing has an outcome (§7.1).
	// Retiring the queued job without a landing leaves the outcome
	// unsettled — a done, approved task with no record and no hold — and
	// the close is still refused: the plan stays active, no plan_done.
	e.runTaskToDone(second, author, reviewer)
	e.trailerOK(second)
	e.exec("UPDATE jobs SET status = 'done' WHERE task_id = ? AND kind = 'land'", second)
	e.finishPlan(e.plan)
	if got := e.str("SELECT state FROM plans WHERE id = ?", e.plan); got != "active" {
		t.Fatalf("plan state = %q, want active: the second task's landing has no outcome", got)
	}
	if _, ok := e.eventPayloadOf(evPlanDone); ok {
		t.Fatal("the plan closed done over a landing with no outcome")
	}

	// The landing recorded — its trailer found on the branch — is the
	// outcome the close waited for: the plan closes naming both.
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main",
		[]LandedCommit{e.trailerFor(second, "abc234")}); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", e.plan); got != planDone {
		t.Fatalf("plan state = %q, want done once the landing was recorded", got)
	}
	p, ok := e.eventPayloadOf(evPlanDone)
	if !ok {
		t.Fatal("no plan_done event")
	}
	if !strings.Contains(p.Reason, "all tasks landed") {
		t.Errorf("plan_done report = %q, want all tasks landed: both records are in", p.Reason)
	}
}

// TestRecordLandedChainNoLandJobs: a chain whose head and tail are both
// landed by hand — each trailer on the default branch, reported in one
// detection — records both landings and queues no land job for either:
// the tail's landing row is written before the head's landing releases
// it, so the rule never hands a land job to a task already on the
// branch.
func TestRecordLandedChainNoLandJobs(t *testing.T) {
	// The agents serve the heavy tier the task asks (issue #263's floor).
	e := newEnvCfg(t, func(c *Config) {
		c.Caps.Tier = map[string]string{"author/anthropic-1": "heavy", "reviewer/google-1": "heavy"}
	})
	e.set(map[string]string{SettingApprovalTiers: "heavy"})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")

	head := e.task
	tail := e.addTask("{}")
	e.exec("UPDATE tasks SET effective_tier = 'heavy' WHERE id = ?", head)
	e.exec("UPDATE tasks SET state = 'pending' WHERE id = ?", tail)
	e.exec("INSERT INTO task_deps (plan_id, task_id, depends_on_task_id) VALUES (?, ?, ?)", e.plan, tail, head)

	// The head finishes and is held at the land gate — no land job. The
	// head's done releases the tail's work, which runs to done; its
	// dependency has no landing, so it queues no land job either.
	e.runToDone(author, reviewer)
	e.trailerOK(head)
	if n := e.int("SELECT COUNT(*) FROM land_holds WHERE task_id = ? AND state = 'held'", head); n != 1 {
		t.Fatalf("head land holds = %d, want 1", n)
	}
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("the tail's work job was not leased")
	}
	if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete the tail's work: %s", ans)
	}
	e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
	e.trailerOK(tail)
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'", tail); n != 0 {
		t.Fatalf("tail land jobs before the detection = %d, want none", n)
	}

	// Both landed by hand: the default branch carries both trailers.
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main",
		[]LandedCommit{e.trailerFor(head, "h1"), e.trailerFor(tail, "t1")}); err != nil {
		t.Fatal(err)
	}

	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'", head); n != 0 {
		t.Errorf("head land jobs = %d, want none", n)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'", tail); n != 0 {
		t.Errorf("tail land jobs = %d, want none", n)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id IN (?, ?)", head, tail); n != 2 {
		t.Errorf("landing rows = %d, want 2 (head and tail by trailer)", n)
	}
}

// TestRecordLandedRejectedHoldStaysRejected: a task held at the land
// gate and rejected is later found on the default branch by its trailer:
// the landing is recorded, the hold stays rejected, and no needs-you
// line is raised — the user's no already decided the landing.
func TestRecordLandedRejectedHoldStaysRejected(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.landGateRun(author, reviewer, GateAsk)
	e.trailerOK(e.task)

	res, err := e.eng.LandReject(e.ctx, e.project, e.task)
	if err != nil {
		t.Fatalf("LandReject: %v", err)
	}
	if res.Released {
		t.Fatalf("LandReject = %+v, want not released", res)
	}

	if err := e.eng.RecordLanded(e.ctx, envRepo, "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}

	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ? AND source = 'trailer'", e.task); n != 1 {
		t.Errorf("landing rows by trailer = %d, want 1", n)
	}
	if state := e.str("SELECT state FROM land_holds WHERE task_id = ?", e.task); state != "rejected" {
		t.Errorf("land_holds.state after the detection = %q, want rejected", state)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you entry = %+v, want none for a rejected landing recorded by trailer", it)
	}
}

// TestLandApproveTrailerLandedQueuesNothing: a task held at the land
// gate that the trailer detection then finds on the default branch is
// already landed; the recorded landing clears the hold, so the user has
// nothing to approve, and no land job is queued for the landed task.
func TestLandApproveTrailerLandedQueuesNothing(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.landGateRun(author, reviewer, GateAsk)
	e.trailerOK(e.task)

	if err := e.eng.RecordLanded(e.ctx, envRepo, "main",
		[]LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}

	// The recorded landing cleared the hold, so there is nothing for the
	// user to approve, and no land job is queued for the landed task.
	if _, err := e.eng.LandApprove(e.ctx, e.project, e.task, false); err == nil {
		t.Errorf("LandApprove after the trailer landing: want an error, the landing is no longer held")
	}
	if n := e.landJobs(); n != 0 {
		t.Errorf("land jobs after approve = %d, want none for a task already landed by trailer", n)
	}
	if n := e.int("SELECT COUNT(*) FROM land_holds WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("land_holds rows after approve = %d, want none", n)
	}
}

// parkSettleFixture parks the fixture's done task at needs_foreman with
// the given latest parking event and a dependent behind it, no land job
// live, so the plan's close hangs on the landing alone.
func (e *env) parkSettleFixture(kind, payload string) (dependent int64) {
	e.t.Helper()
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.trailerOK(e.task)
	e.exec("UPDATE jobs SET status = 'cancelled' WHERE task_id = ? AND kind = 'land'", e.task)
	dependent = e.addTask("{}")
	e.exec("UPDATE tasks SET state = 'pending' WHERE id = ?", dependent)
	e.exec("INSERT INTO task_deps (plan_id, task_id, depends_on_task_id) VALUES (?, ?, ?)", e.plan, dependent, e.task)
	e.exec("UPDATE tasks SET state = 'needs_foreman' WHERE id = ?", e.task)
	e.addTaskEvent(e.task, e.project, kind, payload)
	return dependent
}

// TestRecordLandedSettlesReviewParkedTask: a task parked by a review with
// no verdict, then landed by hand with a validated trailer, is done, its
// dependent released, its plan closed and its needs-you entry gone.
func TestRecordLandedSettlesReviewParkedTask(t *testing.T) {
	e := newEnv(t)
	dep := e.parkSettleFixture(evReviewNoVerdict, `{"reason":"no verdict"}`)
	if _, ok := e.needsYouTask(e.task); !ok {
		t.Fatal("the parked task has no needs-you entry")
	}
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("task state = %q, want done", state)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", dep); state != "ready" {
		t.Errorf("dependent state = %q, want ready after the landing", state)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", e.plan); got != "active" {
		t.Errorf("plan state = %q, want active while the released dependent is live", got)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you entry left: %+v", it)
	}
	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range st.NeedsYou {
		if it.Kind == "task" && it.ID == e.task {
			t.Errorf("status lists the settled task: %+v", it)
		}
	}
}

// TestRecordLandedSettlesParkedTaskWithRecord: the landing row already
// exists and the task is still parked; the next detection pass settles it
// with no new commit, and it counts as newly landed for its plan.
func TestRecordLandedSettlesParkedTaskWithRecord(t *testing.T) {
	e := newEnv(t)
	dep := e.parkSettleFixture(evReviewChanges, `{"reason":"changes"}`)
	// No dependent is left to run, so the landing is the plan's last live work.
	e.exec("DELETE FROM task_deps WHERE task_id = ?", dep)
	e.exec("DELETE FROM tasks WHERE id = ?", dep)
	e.exec(`INSERT INTO landings (task_id, project_id, target_branch, commit_sha, pushed, source, trailer_branch, trailer_head, created_at)
		VALUES (?, ?, 'main', 'abc123', 'pushed', 'trailer', ?, ?, ?)`,
		e.task, e.project, trailerBranch, trailerHead, seedTS)
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
		t.Errorf("task state = %q, want done", state)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you entry left: %+v", it)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", e.plan); got == "active" {
		t.Errorf("plan state = %q, want it closed", got)
	}
}

// TestRecordLandedLeavesPendingQuestionAlone: a task parked by a worker
// question still awaiting an answer stays the foreman's.
func TestRecordLandedLeavesPendingQuestionAlone(t *testing.T) {
	e := newEnv(t)
	e.parkSettleFixture(evTaskNeedsHelp, `{"question":"which one?"}`)
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Errorf("task state = %q, want needs_foreman", state)
	}
	if _, ok := e.needsYouTask(e.task); !ok {
		t.Error("the pending question left the needs-you queue")
	}
}

// A trailer whose head does not match the approved head changes nothing:
// TestRecordLandedRefusesMismatchedTrailer already covers the refusal
// (no landing row, task untouched); this pins it for a parked task.
func TestRecordLandedMismatchedHeadLeavesParkedTask(t *testing.T) {
	e := newEnv(t)
	e.parkSettleFixture(evReviewNoVerdict, `{"reason":"no verdict"}`)
	err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{
		{TaskID: e.task, Commit: "abc123", Branch: trailerBranch, Head: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}})
	if err != nil {
		t.Fatal(err)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Errorf("task state = %q, want needs_foreman", state)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landings rows = %d, want 0", n)
	}
}

// TestRecordLandedClosesPlanOfReviewParkedTask: the parked task is the
// plan's last live work, so its trailer landing closes the plan.
func TestRecordLandedClosesPlanOfReviewParkedTask(t *testing.T) {
	e := newEnv(t)
	dep := e.parkSettleFixture(evReviewNoVerdict, `{"reason":"no verdict"}`)
	e.exec("DELETE FROM task_deps WHERE task_id = ?", dep)
	e.exec("DELETE FROM tasks WHERE id = ?", dep)
	if err := e.eng.RecordLanded(e.ctx, envRepo, "main", []LandedCommit{e.trailerFor(e.task, "abc123")}); err != nil {
		t.Fatal(err)
	}
	if got := e.str("SELECT state FROM plans WHERE id = ?", e.plan); got != "done" {
		t.Errorf("plan state = %q, want done", got)
	}
	if it, ok := e.needsYouTask(e.task); ok {
		t.Errorf("needs-you entry left: %+v", it)
	}
}
