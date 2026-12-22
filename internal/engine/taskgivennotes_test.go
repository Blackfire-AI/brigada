package engine

import (
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// workGivenNote submits the fixture's work job with a real composed prompt,
// leaves it the pending note (spliced into the queued prompt) and leases it,
// so the lease delivers the note and records it given.
func (e *env) workGivenNote(author int64, note string) *LeaseGrant {
	e.t.Helper()
	p := e.work()
	p.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "")
	e.submit(p)
	e.setNote(e.task, note)
	g := e.leaseAny(author)
	if g == nil {
		e.t.Fatal("the work job was not leased")
	}
	if got := e.note(e.task); got != "" {
		e.t.Fatalf("the note %q survived its lease, want it delivered", got)
	}
	return g
}

// newestRestartPrompt reads the prompt of the task's newest restart job.
func (e *env) newestRestartPrompt() string {
	e.t.Helper()
	return e.str("SELECT prompt FROM jobs WHERE task_id = ? AND restart = 1 ORDER BY id DESC LIMIT 1", e.task)
}

// failCheckTail is a failed check result with its own output, so consecutive
// rounds do not read as a loop.
func failCheckTail(tail string) string {
	return `{"exit_code":3,"timed_out":false,"output_tail":"` + tail + `"}`
}

// givenNoteCount counts the task's given notes that still count.
func (e *env) givenNoteCount() int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM task_given_notes WHERE task_id = ? AND source IN ('note','question')", e.task)
}

// TestGivenNoteSurvivesSetupRetry: a note given to the work job rides the
// fresh prompt a failed setup's retry composes (the first lost-note restart).
func TestGivenNoteSurvivesSetupRetry(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.workGivenNote(author, "use the v2 client")
	if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.newestRestartPrompt()
	if !strings.Contains(p, "use the v2 client") || !strings.Contains(p, "An earlier note") {
		t.Errorf("the setup retry's prompt lost the given note:\n%s", p)
	}
	if !strings.Contains(p, "The environment failed before any work was judged") {
		t.Errorf("the setup retry's prompt lacks its own reason:\n%s", p)
	}
}

// TestGivenNoteSurvivesTransientWorkRestart: a note given to the work job
// rides the automatic restart a transient CLI failure queues on another
// agent (the second lost-note restart).
func TestGivenNoteSurvivesTransientWorkRestart(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "google", "implement")
	g := e.workGivenNote(author, "use the v2 client")
	if ans := e.complete(g, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.newestRestartPrompt()
	if !strings.Contains(p, "use the v2 client") || !strings.Contains(p, "An earlier note") {
		t.Errorf("the transient restart's prompt lost the given note:\n%s", p)
	}
	if !strings.Contains(p, "other: CLI crashed") {
		t.Errorf("the transient restart's prompt lacks its own reason:\n%s", p)
	}
}

// TestGivenNoteSurvivesTierStep: a note given to the work job rides the
// fresh prompt a tier/effort step composes (the third lost-note restart).
func TestGivenNoteSurvivesTierStep(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.exec("UPDATE tasks SET tier = 'light', effective_tier = 'light', effective_effort = 'low' WHERE id = ?", e.task)
	g := e.workGivenNote(author, "use the v2 client")
	if ans := e.complete(g, Completion{Result: `{"status":"failed","summary":"cannot do the task"}`}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.newestRestartPrompt()
	if !strings.Contains(p, "use the v2 client") || !strings.Contains(p, "An earlier note") {
		t.Errorf("the tier step's prompt lost the given note:\n%s", p)
	}
	if !strings.Contains(p, "previous attempt (tier light, effort low)") {
		t.Errorf("the tier step's prompt lacks its own reason:\n%s", p)
	}
}

// TestGivenNoteSurvivesSpentFixRounds: a note given to the work job is still
// in the fresh prompt after two spent fix rounds and the step up that
// follows — the failed fix job's own prompt held none of it.
func TestGivenNoteSurvivesSpentFixRounds(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.exec("UPDATE tasks SET tier = 'light', effective_tier = 'light', effective_effort = 'low' WHERE id = ?", e.task)
	g := e.workGivenNote(author, "use the v2 client")
	if ans := e.complete(g, doneOn("task/1-1", failCheckTail("the work check failed"))); ans != AnsOK {
		t.Fatalf("complete the work = %s", ans)
	}
	for i := 1; i <= 2; i++ {
		fg := e.authorLease(author)
		if fg == nil || fg.Kind != KindFix {
			t.Fatalf("fix round %d not leased: %+v", i, fg)
		}
		if ans := e.complete(fg, doneOn("task/1-1", failCheckTail("fix round "+string(rune('0'+i))+" failed"))); ans != AnsOK {
			t.Fatalf("complete fix %d = %s", i, ans)
		}
	}
	p := e.newestRestartPrompt()
	if !strings.Contains(p, "use the v2 client") || !strings.Contains(p, "An earlier note") {
		t.Errorf("the step-up prompt after spent fix rounds lost the given note:\n%s", p)
	}
}

// TestForemanRestartNoteSurvivesAutomaticRestartWhole: a note given with
// task_restart rides the next automatic restart whole, not cut to a note's
// 500-byte bound.
func TestForemanRestartNoteSurvivesAutomaticRestartWhole(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "google", "implement")
	e.parkAtNeedsHelp(author, "which API?")
	long := strings.Repeat("the foreman's long note, kept whole. ", 20) // > 500 bytes
	rs, err := e.eng.RestartTask(e.ctx, e.project, e.task, long)
	if err != nil {
		t.Fatal(err)
	}
	g := e.leaseAny(author)
	if g == nil || g.JobID != rs.JobID {
		t.Fatalf("restart leased = %+v, want job %d", g, rs.JobID)
	}
	if ans := e.complete(g, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.newestRestartPrompt()
	if !strings.Contains(p, long) {
		t.Errorf("the automatic restart cut the foreman restart's note (want it whole, %d bytes):\n%s", len(long), p)
	}
}

// TestGivenNotesAndPendingInOrder: two given notes and a pending one ride
// the next prompt all three, oldest first, the pending note last.
func TestGivenNotesAndPendingInOrder(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.workGivenNote(author, "note A")
	if ans := e.complete(g, doneOn("task/1-1", failCheckTail("the work check failed"))); ans != AnsOK {
		t.Fatalf("complete the work = %s", ans)
	}
	// note B is set while the fix round is queued, then delivered at its lease.
	e.setNote(e.task, "note B")
	fg := e.authorLease(author)
	if fg == nil || fg.Kind != KindFix {
		t.Fatalf("fix round not leased: %+v", fg)
	}
	// note C is set while the fix round runs: it stays pending.
	e.setNote(e.task, "note C")
	if ans := e.complete(fg, doneOn("task/1-1", failCheckTail("the fix check failed"))); ans != AnsOK {
		t.Fatalf("complete the fix = %s", ans)
	}
	fix2 := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' ORDER BY id DESC LIMIT 1", e.task)
	p := e.str("SELECT prompt FROM jobs WHERE id = ?", fix2)
	ia, ib, ic := strings.Index(p, "note A"), strings.Index(p, "note B"), strings.Index(p, "note C")
	if ia < 0 || ib < 0 || ic < 0 || !(ia < ib && ib < ic) {
		t.Errorf("the next prompt lacks the three notes in order (A=%d B=%d C=%d):\n%s", ia, ib, ic, p)
	}
	if !strings.Contains(p, "<pending-note>\nnote C\n</pending-note>") {
		t.Errorf("note C is not the pending note:\n%s", p)
	}
	if !strings.Contains(p, "Where two notes contradict, the later note counts") {
		t.Errorf("the block does not say the later note counts:\n%s", p)
	}
}

// TestReplacedPendingNoteNeverGiven: a note replaced while pending was never
// given, so it stays out of the restart's prompt; the replacement rides it.
func TestReplacedPendingNoteNeverGiven(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "google", "implement")
	p := e.work()
	p.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "")
	e.submit(p)
	e.setNote(e.task, "the replaced note")
	e.setNote(e.task, "the replacement note")
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("the work job was not leased")
	}
	if ans := e.complete(g, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	rp := e.newestRestartPrompt()
	if strings.Contains(rp, "the replaced note") {
		t.Errorf("the restart carries a note replaced while pending:\n%s", rp)
	}
	if !strings.Contains(rp, "the replacement note") {
		t.Errorf("the restart lacks the replacement note:\n%s", rp)
	}
}

// TestClearedWhileRunningWithdrawsGivenNotes: a note given to the work job,
// then a note set and cleared while the job ran, leaves neither in the
// restart's prompt — the empty note withdrew the given one.
func TestClearedWhileRunningWithdrawsGivenNotes(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "google", "implement")
	g := e.workGivenNote(author, "the given note")
	e.setNote(e.task, "the running note")
	e.setNote(e.task, "")
	if ans := e.complete(g, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	rp := e.newestRestartPrompt()
	if strings.Contains(rp, "the given note") || strings.Contains(rp, "the running note") {
		t.Errorf("the restart carries a withdrawn or cleared note:\n%s", rp)
	}
	if n := e.givenNoteCount(); n != 0 {
		t.Errorf("given notes still counting = %d, want 0 after the withdrawal", n)
	}
}

// TestForemanRestartStartsClean: a foreman restart carries no note given to
// an earlier job; its own note rides as feedback.
func TestForemanRestartStartsClean(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	g := e.workGivenNote(author, "use the v2 client")
	if ans := e.complete(g, Completion{Result: `{"status":"needs_help","summary":"stuck","question":"which API?"}`}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	rs, err := e.eng.RestartTask(e.ctx, e.project, e.task, "start over")
	if err != nil {
		t.Fatal(err)
	}
	p := e.str("SELECT prompt FROM jobs WHERE id = ?", rs.JobID)
	if strings.Contains(p, "use the v2 client") {
		t.Errorf("the foreman restart carries an earlier given note:\n%s", p)
	}
	if !strings.Contains(p, "start over") {
		t.Errorf("the foreman restart lacks its own note:\n%s", p)
	}
	if n := e.int("SELECT COUNT(*) FROM task_given_notes WHERE task_id = ? AND source = 'note' AND text = 'use the v2 client'", e.task); n != 0 {
		t.Errorf("the earlier given note survived the foreman restart")
	}
}

// TestNoNotesPromptsUnchanged: a task without notes composes every prompt
// byte for byte as before — no note block anywhere.
func TestNoNotesPromptsUnchanged(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("other", "google", "implement")
	p := e.work()
	p.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "")
	e.submit(p)
	g := e.leaseAny(author)
	if ans := e.complete(g, doneOn("task/1-1", failCheckTail("the work check failed"))); ans != AnsOK {
		t.Fatalf("complete the work = %s", ans)
	}
	fix := e.str("SELECT prompt FROM jobs WHERE id = ?", e.fixJob())
	if strings.Contains(fix, "<task-note>") {
		t.Errorf("a no-note fix prompt grew a note block:\n%s", fix)
	}
	// A transient work failure's restart composes byte for byte as before.
	e2 := newEnv(t)
	a2 := e2.agented("author", "anthropic", "implement")
	e2.agented("other", "google", "implement")
	p2 := e2.work()
	p2.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "")
	e2.submit(p2)
	g2 := e2.leaseAny(a2)
	if ans := e2.complete(g2, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	rp := e2.newestRestartPrompt()
	if want := prompt.ComposeWorkerPrompt("the spec", "go test ./...", "other: CLI crashed"); rp != want {
		t.Errorf("a no-note restart prompt changed:\n got %q\nwant %q", rp, want)
	}
}

// TestRetryCarriesNoteSetWhileRunning: a note set while the job runs rides
// the retry's prompt after a network failure, a failed push, and a CLI
// failure in a fix round — the retries that re-queue the old prompt.
func TestRetryCarriesNoteSetWhileRunning(t *testing.T) {
	for _, kind := range []string{ErrorKindInfra, ErrorKindPublish} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			p := e.work()
			p.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "")
			e.submit(p)
			g := e.leaseAny(author)
			e.setNote(e.task, "the running note")
			if ans := e.complete(g, Completion{Error: "the plumbing failed", ErrorKind: kind}); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND id > ? ORDER BY id DESC LIMIT 1", e.task, g.JobID)
			rp := e.str("SELECT prompt FROM jobs WHERE id = ?", retry)
			if !strings.Contains(rp, "the running note") {
				t.Errorf("the %s retry's prompt lost the note set while running:\n%s", kind, rp)
			}
		})
	}
	t.Run("fix-cli", func(t *testing.T) {
		e := newEnv(t)
		author := e.agented("author", "anthropic", "implement")
		g := e.workGivenNote(author, "the work note")
		if ans := e.complete(g, doneOn("task/1-1", failCheckTail("the work check failed"))); ans != AnsOK {
			t.Fatalf("complete the work = %s", ans)
		}
		fg := e.authorLease(author)
		if fg == nil || fg.Kind != KindFix {
			t.Fatalf("fix round not leased: %+v", fg)
		}
		e.setNote(e.task, "the running note")
		if ans := e.complete(fg, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
			t.Fatalf("complete the fix = %s", ans)
		}
		retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND retry = 1", e.task)
		rp := e.str("SELECT prompt FROM jobs WHERE id = ?", retry)
		if !strings.Contains(rp, "the running note") {
			t.Errorf("the fix retry's prompt lost the note set while running:\n%s", rp)
		}
	})
}

// TestLeaseWithoutNoteInPromptLeavesItPending: a lease of a job whose prompt
// does not hold the pending note leaves the note pending, not given.
func TestLeaseWithoutNoteInPromptLeavesItPending(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.setNote(e.task, "the pending note")
	p := e.work()
	p.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "") // no note
	e.submit(p)
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("the work job was not leased")
	}
	if got := e.note(e.task); got != "the pending note" {
		t.Errorf("note after a lease whose prompt lacked it = %q, want it pending", got)
	}
	if n := e.givenNoteCount(); n != 0 {
		t.Errorf("given notes = %d, want 0: the lease delivered nothing", n)
	}
}

// TestQuestionAnswerSurviveAutomaticRestart: a worker's question and the
// foreman's answer, given together at the answer job's lease, both ride the
// next automatic restart.
func TestQuestionAnswerSurviveAutomaticRestart(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.exec("UPDATE tasks SET tier = 'light', effective_tier = 'light', effective_effort = 'low' WHERE id = ?", e.task)
	e.parkAtNeedsHelp(author, "which API should the client call?")
	res, err := e.eng.Answer(e.ctx, e.project, e.task, "Use the REST API over the Unix socket.")
	if err != nil {
		t.Fatal(err)
	}
	g := e.authorLease(author)
	if g == nil || g.JobID != res.JobID {
		t.Fatalf("answer job leased = %+v, want job %d", g, res.JobID)
	}
	if ans := e.complete(g, Completion{Result: `{"status":"failed","summary":"cannot proceed"}`}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.newestRestartPrompt()
	if !strings.Contains(p, "The worker asked:\nwhich API should the client call?") ||
		!strings.Contains(p, "The foreman answered:\nUse the REST API over the Unix socket.") {
		t.Errorf("the automatic restart lost the question and answer:\n%s", p)
	}
}

// TestEmptyNoteKeepsQuestionAnswerWithdrawsNotes: after a question and its
// answer, an empty note withdraws the given notes but keeps the exchange;
// the next automatic restart carries the question and answer, not the
// withdrawn note.
func TestEmptyNoteKeepsQuestionAnswerWithdrawsNotes(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.exec("UPDATE tasks SET tier = 'light', effective_tier = 'light', effective_effort = 'low' WHERE id = ?", e.task)
	g := e.workGivenNote(author, "the withdrawn note")
	if ans := e.complete(g, Completion{Result: `{"status":"needs_help","summary":"stuck","question":"which API?"}`}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	res, err := e.eng.Answer(e.ctx, e.project, e.task, "Use the REST API.")
	if err != nil {
		t.Fatal(err)
	}
	ag := e.authorLease(author)
	if ag == nil || ag.JobID != res.JobID {
		t.Fatalf("answer job leased = %+v, want job %d", ag, res.JobID)
	}
	e.setNote(e.task, "") // withdraws the given note, keeps the question/answer
	if ans := e.complete(ag, Completion{Result: `{"status":"failed","summary":"cannot proceed"}`}); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	p := e.newestRestartPrompt()
	if strings.Contains(p, "the withdrawn note") {
		t.Errorf("the restart carries a withdrawn note:\n%s", p)
	}
	if !strings.Contains(p, "The worker asked:\nwhich API?") || !strings.Contains(p, "The foreman answered:\nUse the REST API.") {
		t.Errorf("the empty note withdrew the question and answer too:\n%s", p)
	}
}
