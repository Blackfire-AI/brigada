package engine

import (
	"database/sql"
	"strings"
	"testing"
)

// emptyDone is a done run whose branch changes nothing against the base,
// under a passing check.
func emptyDone(summary string) Completion {
	return Completion{
		Result:      `{"status":"done","summary":"` + summary + `","unchanged":true}`,
		CheckResult: passCheck,
		SessionID:   "hs-author-1",
	}
}

// emptyEnv is the fixture's task with its work job queued, an author and
// a reviewer.
func emptyEnv(t *testing.T) (e *env, author, reviewer int64) {
	e = newEnv(t)
	author = e.agented("author", "anthropic", "implement")
	reviewer = e.agented("reviewer", "google", "implement", "review")
	e.submit(e.work())
	return e, author, reviewer
}

func (e *env) jobsOf(where string) int64 {
	return e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND "+where, e.task)
}

func (e *env) stateOf() string {
	return e.str("SELECT state FROM tasks WHERE id = ?", e.task)
}

// wantExtraTry asserts that the last completion queued a fix round and no
// review, the task's n-th spent fix round.
func (e *env) wantExtraTry(n int64) {
	e.t.Helper()
	if got := e.jobsOf("kind = 'fix' AND round = 'fix_rounds'"); got != n {
		e.t.Fatalf("fix rounds spent = %d, want %d; events %v", got, n, e.eventKinds())
	}
	if got := e.jobsOf("kind = 'fix' AND status = 'queued'"); got != 1 {
		e.t.Fatalf("queued fix jobs = %d, want 1", got)
	}
	if got := e.jobsOf("kind = 'review' AND status = 'queued'"); got != 0 {
		e.t.Fatalf("queued reviews = %d, want none", got)
	}
}

// wantEmptyPark asserts the task waits for the foreman over its empty
// branch, with no review and no job queued, and returns the reason.
func (e *env) wantEmptyPark() string {
	e.t.Helper()
	if got := e.stateOf(); got != taskNeedsForeman {
		e.t.Fatalf("state = %q, want needs_foreman; events %v", got, e.eventKinds())
	}
	if got := e.jobsOf("status = 'queued'"); got != 0 {
		e.t.Fatalf("queued jobs = %d, want none", got)
	}
	evs := e.retroEvents(evTaskFailed)
	if len(evs) == 0 {
		e.t.Fatalf("no task_failed event; events %v", e.eventKinds())
	}
	return evs[len(evs)-1].Reason
}

const waysOn = " Two ways on. If work is missing: task_restart with a note that says what is missing" +
	" and, if known, the directory in which the work stands; with no restart left, first raise" +
	" caps.restart with plan_amend (retier), then restart. If no change is right: re-point its" +
	" dependents with plan_amend, then retire it with task_retire."

func TestUnchangedDoneGetsAFixRoundBeforeAnyReview(t *testing.T) {
	e, author, _ := emptyEnv(t)
	e.runWork(author, emptyDone("all done"))
	e.wantExtraTry(1)
	if got := e.jobsOf("kind = 'review'"); got != 0 {
		t.Fatalf("reviews of the empty branch = %d, want none", got)
	}
	agent := e.int("SELECT agent_id FROM jobs WHERE task_id = ? AND kind = 'work'", e.task)
	if got := e.jobsOf("kind = 'fix' AND mode = 'session' AND harness = 'author' AND require_agent = " +
		e.str("SELECT CAST(? AS TEXT)", agent)); got != 1 {
		t.Errorf("fix jobs in session mode on the author's agent = %d, want 1", got)
	}
	p := e.jobPrompt(e.fixJob())
	for _, want := range []string{
		"The branch changes nothing against its base, so nothing of the work was published.",
		"this job's directory, which the base note in this prompt names",
		"bring it over as a diff, and change and delete nothing in the other directory",
		"report needs_help and say why, not done",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("fix prompt lacks %q:\n%s", want, p)
		}
	}
	e.runWork(author, doneOnSession("task/1-1", passCheck, "hs-author-1"))
	if got := e.jobsOf("kind = 'review'"); got != 1 || e.stateOf() != taskReviewing {
		t.Errorf("after the change: %d reviews, state %q; want one, reviewing", got, e.stateOf())
	}
}

func TestUnchangedDoneTwiceGoesToTheForeman(t *testing.T) {
	e, author, _ := emptyEnv(t)
	tier := func() string {
		return e.str("SELECT effective_tier || '/' || effective_effort || '/' || effort FROM tasks WHERE id = ?", e.task)
	}
	before := tier()
	e.runWork(author, emptyDone("all done"))
	e.runWork(author, emptyDone("it is all there"))
	want := "the branch changes nothing against its base, for the second time in this attempt." +
		" The worker's last words: it is all there" + "\n" + waysOn[1:]
	if got := e.wantEmptyPark(); got != want {
		t.Errorf("reason =\n%q\nwant\n%q", got, want)
	}
	if got := e.jobsOf("kind = 'review' OR restart = 1"); got != 0 {
		t.Errorf("reviews and restarts = %d, want none", got)
	}
	if got := tier(); got != before {
		t.Errorf("tier and effort = %q, want %q", got, before)
	}
}

func TestUnchangedDoneWithNoFixRoundLeftGoesToTheForeman(t *testing.T) {
	for name, caps := range map[string]string{"none": `{"fix_rounds":0}`, "spent by review": `{"fix_rounds":1}`} {
		t.Run(name, func(t *testing.T) {
			e, author, reviewer := emptyEnv(t)
			e.exec("UPDATE tasks SET caps = ? WHERE id = ?", caps, e.task)
			if name == "spent by review" {
				e.runWork(author, doneOnSession("task/1-1", passCheck, "hs-author-1"))
				e.runReview(reviewer, `{"verdict":"changes","findings":"`+substantiveFindings+`"}`)
			}
			e.runWork(author, emptyDone("all done"))
			got := e.wantEmptyPark()
			if !strings.HasPrefix(got, "the branch changes nothing against its base, and no fix round is left.") ||
				!strings.Contains(got, "task_restart") {
				t.Errorf("reason = %q", got)
			}
			if got := e.jobsOf("restart = 1"); got != 0 {
				t.Errorf("restarts = %d, want none", got)
			}
		})
	}
}

func TestUnchangedDoneIsReviewedWhereTheRuleDoesNotApply(t *testing.T) {
	for name, result := range map[string]string{
		"wait_landed": `{"status":"done","summary":"verified","unchanged":true}`,
		"no field":    `{"status":"done","summary":"older runner"}`,
		"false":       `{"status":"done","summary":"changed","unchanged":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			e, author, _ := emptyEnv(t)
			if name == "wait_landed" {
				e.exec("UPDATE tasks SET wait_landed = 1 WHERE id = ?", e.task)
			}
			e.runWork(author, Completion{Result: result, CheckResult: passCheck})
			if got := e.jobsOf("kind = 'review'"); got != 1 || e.jobsOf("kind = 'fix'") != 0 {
				t.Errorf("reviews = %d, want one and no fix round", got)
			}
		})
	}
}

// A conflict round may leave the branch as it was, and is no earlier time.
func TestUnchangedConflictRoundIsReviewedAndNotCounted(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "implement", "review")
	e.runToDone(author, reviewer)
	e.landConflict(author)
	e.runWork(author, emptyDone("nothing to resolve"))
	if got := e.jobsOf("kind = 'review' AND status = 'queued'"); got != 1 {
		t.Fatalf("queued reviews after the conflict round = %d, want 1; events %v", got, e.eventKinds())
	}
	e.runReview(reviewer, `{"verdict":"changes","findings":"`+substantiveFindings+`"}`)
	e.runWork(author, emptyDone("all done"))
	e.wantExtraTry(1)
}

func TestUnchangedDoneAfterAFailedCheckIsTheFirstTime(t *testing.T) {
	e, author, _ := emptyEnv(t)
	e.runWork(author, Completion{
		Result:      `{"status":"check_failed","summary":"red","unchanged":true}`,
		CheckResult: failCheck,
		SessionID:   "hs-author-1",
	})
	e.wantExtraTry(1)
	if p := e.jobPrompt(e.fixJob()); !strings.Contains(p, "the frobnicator was off") || strings.Contains(p, emptyBranchLead) {
		t.Errorf("fix prompt after the failed check:\n%s", p)
	}
	e.runWork(author, emptyDone("all done"))
	e.wantExtraTry(2)
	p := e.str("SELECT prompt FROM jobs WHERE task_id = ? AND status = 'queued'", e.task)
	if !strings.Contains(p, emptyBranchLead) || !strings.Contains(p, "the frobnicator was off") {
		t.Errorf("extra try's prompt lacks its text or the check's output:\n%s", p)
	}
}

func TestUnchangedDoneCountsPerAttemptFromItsRestart(t *testing.T) {
	e, author, _ := emptyEnv(t)
	e.runWork(author, emptyDone("all done"))
	e.runWork(author, emptyDone("all done"))
	e.wantEmptyPark()
	if _, err := e.eng.RestartTask(e.ctx, e.project, e.task, "the work is missing"); err != nil {
		t.Fatal(err)
	}
	e.runWork(author, emptyDone("all done"))
	e.wantExtraTry(2)
	e.runWork(author, emptyDone("all done"))
	e.wantEmptyPark()
}

func TestUnchangedExtraTryKeepsTheReviewFindings(t *testing.T) {
	e, author, reviewer := emptyEnv(t)
	e.runWork(author, doneOnSession("task/1-1", passCheck, "hs-author-1"))
	e.runReview(reviewer, `{"verdict":"changes","findings":"`+substantiveFindings+`"}`)
	e.runWork(author, emptyDone("all done"))
	p := e.str("SELECT prompt FROM jobs WHERE task_id = ? AND status = 'queued'", e.task)
	if !strings.Contains(p, emptyBranchLead) || !strings.Contains(p, strings.TrimSpace(substantiveFindings)) {
		t.Errorf("extra try's prompt lacks its text or the findings:\n%s", p)
	}
}

// The answer's job is a fix job of no round, and the count sees the first
// job behind the question.
func TestUnchangedDoneAfterAnAnswerIsTheSecondTime(t *testing.T) {
	e, author, _ := emptyEnv(t)
	e.runWork(author, emptyDone("all done"))
	e.runWork(author, Completion{
		Result:    `{"status":"needs_help","question":"which directory?"}`,
		SessionID: "hs-author-1",
	})
	if _, err := e.eng.Answer(e.ctx, e.project, e.task, "this one"); err != nil {
		t.Fatal(err)
	}
	e.runWork(author, emptyDone("all done"))
	e.wantEmptyPark()
	if got := e.jobsOf("kind = 'review'"); got != 0 {
		t.Errorf("reviews = %d, want none", got)
	}
	if got := e.jobsOf("round = 'fix_rounds'"); got != 1 {
		t.Errorf("fix rounds = %d, want the extra try alone", got)
	}
}

func TestUnchangedExtraTryIsNoFailedCheckInTheRetroEvidence(t *testing.T) {
	e, author, _ := emptyEnv(t)
	e.runWork(author, doneOnSession("task/1-1", failCheck, "hs-author-1"))
	e.runWork(author, emptyDone("all done"))
	e.wantExtraTry(2)
	err := e.st.View(e.ctx, func(tx *sql.Tx) error {
		share, _, err := retroShareTx(tx, retroOfferTask{TaskID: e.task})
		if len(share.CheckTails) != 1 || !strings.Contains(share.CheckTails[0], "the frobnicator was off") {
			t.Errorf("failed checks = %q, want the real one alone", share.CheckTails)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
