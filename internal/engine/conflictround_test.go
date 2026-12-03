package engine

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// conflictRecord is a one-task land job's conflict report (§7.1): the
// conflicting files and the published ref the squash was attempted on.
const conflictRecord = `{"target_branch":"main","commit":"","check_passed":false,"conflict_files":["a.go","b.go"],"conflict_ref":"main"}`

// landConflict leases the task's queued land job and completes it with a
// conflict on main.
func (e *env) landConflict(owner int64) {
	e.t.Helper()
	g := e.leaseGit(owner)
	if g == nil || g.Kind != KindLand {
		e.t.Fatalf("the land job was not leased: %+v; events %v", g, e.eventKinds())
	}
	if ans := e.complete(g, Completion{Result: conflictRecord}); ans != AnsOK {
		e.t.Fatalf("complete the land job: %s", ans)
	}
}

// runConflictRound leases the queued conflict round as the author,
// completes it done with a passing check and the merged head, and has the
// reviewer approve it.
func (e *env) runConflictRound(author, reviewer int64, mergedHead string) *LeaseGrant {
	e.t.Helper()
	g := e.authorLease(author)
	if g == nil || g.Kind != KindFix {
		e.t.Fatalf("the conflict round was not leased: %+v; events %v", g, e.eventKinds())
	}
	c := Completion{
		Result:      `{"status":"done","summary":"resolved the merge","branch":"task/1-1","merged_head":"` + mergedHead + `"}`,
		CheckResult: passCheck,
	}
	if ans := e.complete(g, c); ans != AnsOK {
		e.t.Fatalf("complete the conflict round: %s", ans)
	}
	e.approveReview(reviewer)
	return g
}

// conflictRounds counts the task's conflict-round jobs.
func (e *env) conflictRounds(task int64) int64 {
	return e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix' AND round = ?", task, roundConflict)
}

// TestLandConflictStartsAConflictRound: a conflict with conflict rounds
// left (§7.1) returns the done task to running, keeping its branch, and
// queues a fix job of round conflict_rounds on the task's key in session
// mode whose grant names the conflict ref; task_conflict_round records the
// files and the ref, nothing parks and nobody is woken.
func TestLandConflictStartsAConflictRound(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	branch := e.str("SELECT branch FROM tasks WHERE id = ?", e.task)
	turns := e.foremanJobs()

	e.landConflict(author)

	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskRunning {
		t.Errorf("task state = %q, want running for its conflict round", state)
	}
	if got := e.str("SELECT branch FROM tasks WHERE id = ?", e.task); got != branch {
		t.Errorf("task branch = %q, want %q kept", got, branch)
	}
	var key, mode, ref string
	var restart int64
	if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT key, mode, COALESCE(conflict_ref, ''), restart FROM jobs
			WHERE task_id = ? AND kind = 'fix' AND round = ? AND status = 'queued'`, e.task, roundConflict).
			Scan(&key, &mode, &ref, &restart)
	}); err != nil {
		t.Fatalf("read the conflict round: %v; events %v", err, e.eventKinds())
	}
	if key != fmt.Sprintf("task:%d", e.task) || mode != string(ModeSession) || ref != "main" || restart != 0 {
		t.Errorf("conflict round key/mode/ref/restart = %s/%s/%s/%d, want task:%d/session/main/0", key, mode, ref, restart, e.task)
	}
	p, ok := e.taskEvent(e.task, evTaskConflictRound)
	if !ok || p.Ref != "main" || !slices.Equal(p.Paths, []string{"a.go", "b.go"}) {
		t.Errorf("task_conflict_round = %+v (%v), want the files and the ref", p, ok)
	}
	if _, parked := e.taskEvent(e.task, evTaskLandFailed); parked {
		t.Error("a conflict with rounds left recorded task_land_failed")
	}
	if got := e.foremanJobs(); got != turns {
		t.Errorf("foreman turns = %d, want %d: a conflict round wakes no one", got, turns)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", e.task); n != 0 {
		t.Errorf("landing records = %d, want none after a conflict", n)
	}

	g := e.authorLease(author)
	if g == nil || g.Kind != KindFix || g.ConflictRef != "main" {
		t.Fatalf("the conflict round's grant = %+v, want a fix job naming main", g)
	}
	if p := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID); p != prompt.ComposeConflictRoundPrompt(
		e.str("SELECT spec FROM tasks WHERE id = ?", e.task), e.str("SELECT COALESCE(check_cmd, '') FROM tasks WHERE id = ?", e.task),
		"main", []string{"a.go", "b.go"}) {
		t.Errorf("the conflict round's prompt is not the conflict-round template:\n%s", p)
	}
}

// TestReReviewAfterConflictRoundJudgesTheMergedHead: a re-review that
// follows a conflict round (§7.1) — a changes verdict stood in the
// attempt, so the review resumes its reviewer — is the merged-head case:
// the prompt names the merged head and the merge's unmerged paths, and the
// lease's since is the merged head, so the runner's diff file holds the
// whole change against it rather than a since-diff over the merge.
func TestReReviewAfterConflictRoundJudgesTheMergedHead(t *testing.T) {
	f := changesRound(t, nil)
	e := f.e
	f.fixDone("h2")
	rg := f.reviewerLease()
	if rg == nil || rg.Kind != KindReview {
		t.Fatalf("reviewer leased %+v, want the re-review", rg)
	}
	approve := Completion{Result: `{"verdict":"approve","findings":"` + substantiveFindings + `"}`, SessionID: reviewerSession}
	if ans := e.complete(rg, approve); ans != AnsOK {
		t.Fatalf("approve the re-review: %s", ans)
	}
	e.landConflict(f.author)

	g := e.authorLease(f.author)
	if g == nil || g.Kind != KindFix || g.ConflictRef != "main" {
		t.Fatalf("author leased %+v, want the conflict round", g)
	}
	c := Completion{
		Result:      `{"status":"done","summary":"resolved the merge","branch":"task/1-1","head":"h3","merged_head":"m1","merge_conflicts":["a.go"]}`,
		CheckResult: passCheck,
		SessionID:   authorSession,
	}
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete the conflict round: %s", ans)
	}
	j := f.secondReview()
	if j.Mode != ModeSession {
		t.Fatalf("review after the conflict round mode = %s, want the resumed re-review", j.Mode)
	}
	var base string
	if err := e.st.View(e.ctx, func(tx *sql.Tx) (err error) {
		_, base, err = taskSpecAndBaseTx(tx, e.task)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	branch := e.str("SELECT branch FROM tasks WHERE id = ?", e.task)
	if want := prompt.ComposeMergedReReviewPrompt("resolved the merge", passCheck, base, branch, "m1", []string{"a.go"}); j.Prompt != want {
		t.Errorf("re-review prompt =\n%s\nwant\n%s", j.Prompt, want)
	}
	rr := f.reviewerLease()
	if rr == nil || rr.JobID != j.ID || rr.ReviewSince != "m1" {
		t.Fatalf("re-review grant = %+v, want since the merged head m1", rr)
	}
}

// TestConflictRoundsSpentPark: the round's merged head is stored on its
// job; approval after a conflict round re-queues the landing through the
// land rule, approval_restarted not holding it; and the third conflict of
// one attempt, its two rounds spent, parks at needs_foreman with the files
// and no escalation step.
func TestConflictRoundsSpentPark(t *testing.T) {
	e := newEnv(t)
	e.set(map[string]string{SettingApprovalRestarted: "true"})
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)

	for i := 1; i <= conflictRoundsPerAttempt; i++ {
		e.landConflict(author)
		g := e.runConflictRound(author, reviewer, fmt.Sprintf("m%d", i))
		if got := e.str("SELECT COALESCE(merged_head, '') FROM jobs WHERE id = ?", g.JobID); got != fmt.Sprintf("m%d", i) {
			t.Errorf("round %d: merged_head = %q, want m%d", i, got, i)
		}
		if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskDone {
			t.Fatalf("round %d: task state after approval = %q, want done", i, state)
		}
		if n := e.int("SELECT COUNT(*) FROM land_holds WHERE task_id = ?", e.task); n != 0 {
			t.Errorf("round %d: land holds = %d, want none: a conflict round is no restart", i, n)
		}
		if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land' AND status = 'queued'", e.task); n != 1 {
			t.Fatalf("round %d: queued land jobs = %d, want the landing re-queued", i, n)
		}
	}
	turns := e.foremanJobs()
	e.landConflict(author)

	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Errorf("task state after the third conflict = %q, want needs_foreman", state)
	}
	if p, ok := e.taskEvent(e.task, evTaskLandFailed); !ok || !strings.Contains(p.Reason, "a.go") || !strings.Contains(p.Reason, "b.go") {
		t.Errorf("task_land_failed = %+v (%v), want the conflicting files", p, ok)
	}
	if n := e.conflictRounds(e.task); n != conflictRoundsPerAttempt {
		t.Errorf("conflict rounds = %d, want %d", n, conflictRoundsPerAttempt)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1", e.task); n != 0 {
		t.Errorf("restart jobs = %d, want no escalation", n)
	}
	if _, bumped := e.taskEvent(e.task, evTaskTierBumped); bumped {
		t.Error("a spent conflict round bumped the tier")
	}
	if got := e.foremanJobs(); got <= turns {
		t.Errorf("foreman turns = %d, want the park to wake the foreman", got)
	}
}

// TestConflictRoundCountPerAttempt: the count is read from the attempt's
// jobs (§7.1) — fix and review rounds never spend it, a caps key never
// raises it, and a restart resets it.
func TestConflictRoundCountPerAttempt(t *testing.T) {
	seed := func(e *env, round string, restart int) {
		e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, restart, round, created_at, updated_at)
			VALUES (?, ?, 'fix', ?, 'session', 'p', 'done', ?, ?, ?, ?)`,
			e.project, e.task, fmt.Sprintf("task:%d", e.task), restart, round, seedTS, seedTS)
	}
	for _, tc := range []struct {
		name    string
		seed    func(e *env)
		running bool
	}{
		{"spent", func(e *env) {
			seed(e, roundConflict, 0)
			seed(e, roundConflict, 0)
			e.exec(`UPDATE tasks SET caps = '{"conflict_rounds": 5}' WHERE id = ?`, e.task)
		}, false},
		{"fix rounds spend none", func(e *env) {
			seed(e, roundFix, 0)
			seed(e, roundReview, 0)
		}, true},
		{"restart resets", func(e *env) {
			seed(e, roundConflict, 0)
			seed(e, roundConflict, 0)
			e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, restart, created_at, updated_at)
				VALUES (?, ?, 'work', ?, 'fresh', 'p', 'cancelled', 1, ?, ?)`,
				e.project, e.task, fmt.Sprintf("task:%d", e.task), seedTS, seedTS)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			reviewer := e.agented("reviewer", "google", "implement", "review")
			tc.seed(e)
			e.runToDone(author, reviewer)
			e.landConflict(author)
			want := taskNeedsForeman
			if tc.running {
				want = taskRunning
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != want {
				t.Errorf("task state = %q, want %q", state, want)
			}
		})
	}
}

// TestPlanCountsLeaveConflictRoundsOut: the plan-level counts keyed on
// the fix and review rounds — the plan budget's actuals and the plan
// file's rounds — leave conflict rounds out (§7.1).
func TestPlanCountsLeaveConflictRoundsOut(t *testing.T) {
	e := newEnv(t)
	for _, round := range []string{roundFix, roundConflict, roundConflict} {
		e.exec(`INSERT INTO jobs (project_id, task_id, kind, key, mode, prompt, status, round, created_at, updated_at)
			VALUES (?, ?, 'fix', ?, 'session', 'p', 'done', ?, ?, ?)`,
			e.project, e.task, fmt.Sprintf("task:%d", e.task), round, seedTS, seedTS)
	}
	var a planActuals
	var s planSnapshot
	if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
		var err error
		if a, err = planActualsTx(tx, e.plan); err != nil {
			return err
		}
		s, err = readPlanSnapshotTx(tx, e.plan)
		return err
	}); err != nil {
		t.Fatalf("read the plan counts: %v", err)
	}
	if a.rounds != 1 {
		t.Errorf("plan budget rounds = %d, want 1: conflict rounds left out", a.rounds)
	}
	if len(s.plan.Tasks) != 1 || s.plan.Tasks[0].Rounds != 1 {
		t.Errorf("plan file tasks = %+v, want one task with 1 round", s.plan.Tasks)
	}
}
