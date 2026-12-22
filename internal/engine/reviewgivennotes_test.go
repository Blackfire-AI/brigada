package engine

import (
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// reviewPrompt reads the prompt of the task's newest review job.
func (e *env) reviewPrompt() string {
	e.t.Helper()
	id := e.int("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND kind = 'review'", e.task)
	if id == 0 {
		e.t.Fatalf("no review job queued; have %v", e.eventKinds())
	}
	return e.str("SELECT prompt FROM jobs WHERE id = ?", id)
}

// TestReviewShowsGivenNote: a note given to the work job rides the first
// review in its own <given-notes> block, so the reviewer judges the work
// against the corrected spec.
func TestReviewShowsGivenNote(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	g := e.workGivenNote(author, "use the v2 client")
	if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	p := e.reviewPrompt()
	if !strings.Contains(p, "<given-notes>") || !strings.Contains(p, "A note given to the work under review:\nuse the v2 client") {
		t.Errorf("the review lost the given note:\n%s", p)
	}
	if !strings.Contains(p, "Where a note contradicts the spec, the note counts") {
		t.Errorf("the block does not say the note counts over the spec:\n%s", p)
	}
}

// TestReviewShowsTwoGivenNotesInOrder: two notes given to successive jobs
// ride the review oldest first.
func TestReviewShowsTwoGivenNotesInOrder(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	g := e.workGivenNote(author, "note A")
	if ans := e.complete(g, doneOn("task/1-1", failCheck)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	e.setNote(e.task, "note B")
	fg := e.authorLease(author)
	if fg == nil || fg.Kind != KindFix {
		t.Fatalf("fix round not leased: %+v", fg)
	}
	if ans := e.complete(fg, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete the fix: %s", ans)
	}
	p := e.reviewPrompt()
	ia, ib := strings.Index(p, "note A"), strings.Index(p, "note B")
	if !(ia >= 0 && ia < ib) {
		t.Errorf("the review lacks the two notes in order (A=%d B=%d):\n%s", ia, ib, p)
	}
}

// TestReviewPendingNoteNotShown: a note still pending when the work was
// done — set while the job ran, never delivered — is not shown to the
// reviewer, and a task with no given notes grows no block.
func TestReviewPendingNoteNotShown(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	p := e.work()
	p.Prompt = prompt.ComposeWorkerPrompt("the spec", "go test ./...", "")
	e.submit(p)
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("the work job was not leased")
	}
	e.setNote(e.task, "the pending note") // set while running: stays pending
	if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	rp := e.reviewPrompt()
	if strings.Contains(rp, "the pending note") || strings.Contains(rp, "<given-notes>") {
		t.Errorf("the review shows a pending note or grew a block:\n%s", rp)
	}
}

// TestReviewWithdrawnNoteNotShown: a note given to the work job and then
// withdrawn by an empty note is not shown to the reviewer.
func TestReviewWithdrawnNoteNotShown(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	g := e.workGivenNote(author, "the given note")
	e.setNote(e.task, "") // withdraws the given note
	if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	rp := e.reviewPrompt()
	if strings.Contains(rp, "the given note") || strings.Contains(rp, "<given-notes>") {
		t.Errorf("the review shows a withdrawn note:\n%s", rp)
	}
}

// TestReviewNoNotesUnchanged: a task that never had a note gets the review
// prompt it always had, with no given-notes block.
func TestReviewNoNotesUnchanged(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	e.runToReview(author)
	rp := e.reviewPrompt()
	if strings.Contains(rp, "<given-notes>") || strings.Contains(rp, "A note given to the work under review") {
		t.Errorf("a no-note review grew a block:\n%s", rp)
	}
}

// TestReviewNoteAsFeedbackLeftOut: a foreman restart's note stands as the
// work job's feedback and is recorded given; the review shows it once, as
// feedback, and leaves it out of the given-notes block.
func TestReviewNoteAsFeedbackLeftOut(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	e.parkAtNeedsHelp(author, "which API?")
	rs, err := e.eng.RestartTask(e.ctx, e.project, e.task, "start over")
	if err != nil {
		t.Fatal(err)
	}
	g := e.leaseAny(author)
	if g == nil || g.JobID != rs.JobID {
		t.Fatalf("restart leased = %+v, want job %d", g, rs.JobID)
	}
	if ans := e.complete(g, doneOn("task/1-2", passCheck)); ans != AnsOK {
		t.Fatalf("complete the restart: %s", ans)
	}
	rp := e.reviewPrompt()
	if strings.Contains(rp, "<given-notes>") {
		t.Errorf("a note standing as feedback grew a block:\n%s", rp)
	}
	if !strings.Contains(rp, "<feedback>\nstart over\n</feedback>") {
		t.Errorf("the review lacks the note as feedback:\n%s", rp)
	}
}

// TestReviewQuestionAnswerWhole: a worker's question and the foreman's
// answer, given together, ride the review whole even though the answer also
// stands as the answer job's feedback.
func TestReviewQuestionAnswerWhole(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.agented("reviewer", "google", "review")
	e.parkAtNeedsHelp(author, "which API should the client call?")
	res, err := e.eng.Answer(e.ctx, e.project, e.task, "Use the REST API.")
	if err != nil {
		t.Fatal(err)
	}
	g := e.authorLease(author)
	if g == nil || g.JobID != res.JobID {
		t.Fatalf("answer job leased = %+v, want job %d", g, res.JobID)
	}
	if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete the answer: %s", ans)
	}
	rp := e.reviewPrompt()
	if !strings.Contains(rp, "<given-notes>") ||
		!strings.Contains(rp, "The worker asked:\nwhich API should the client call?") ||
		!strings.Contains(rp, "The foreman answered:\nUse the REST API.") {
		t.Errorf("the review does not show the question and answer whole:\n%s", rp)
	}
}

// TestReReviewShowsGivenNotesResumed: a second review after a fix round,
// resumed on the reviewer that gave the changes verdict, still shows the
// notes given before the first review.
func TestReReviewShowsGivenNotesResumed(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "review")
	g := e.workGivenNote(author, "use the v2 client")
	first := headResult("task/1-1", "added the thing", "h1")
	first.SessionID = authorSession
	if ans := e.complete(g, first); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	rg := e.leaseAny(reviewer)
	if rg == nil || rg.Kind != KindReview {
		t.Fatalf("first review grant = %+v", rg)
	}
	if ans := e.complete(rg, Completion{Result: `{"verdict":"changes","findings":"the loop leaks"}`, SessionID: reviewerSession}); ans != AnsOK {
		t.Fatalf("complete the review: %s", ans)
	}
	fg := e.authorLease(author)
	if fg == nil || fg.Kind != KindFix {
		t.Fatalf("fix round not leased: %+v", fg)
	}
	if ans := e.complete(fg, headResult("task/1-1", "closed the leak", "h2")); ans != AnsOK {
		t.Fatalf("complete the fix: %s", ans)
	}
	if mode := e.str("SELECT mode FROM jobs WHERE task_id = ? AND kind = 'review' ORDER BY id DESC LIMIT 1", e.task); mode != string(ModeSession) {
		t.Fatalf("second review mode = %s, want the resumed session", mode)
	}
	rp := e.reviewPrompt()
	if !strings.Contains(rp, "<given-notes>") || !strings.Contains(rp, "use the v2 client") {
		t.Errorf("the resumed re-review lost the note given before the first review:\n%s", rp)
	}
}

// TestReReviewShowsGivenNotesFresh: a second review after a fix round that
// cannot resume the previous reviewer — its session id is unknown — is
// fresh, and still shows the notes given before the first review.
func TestReReviewShowsGivenNotesFresh(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	reviewer := e.agented("reviewer", "google", "review")
	e.agented("other", "moonshot", "review")
	g := e.workGivenNote(author, "use the v2 client")
	first := headResult("task/1-1", "added the thing", "h1")
	first.SessionID = authorSession
	if ans := e.complete(g, first); ans != AnsOK {
		t.Fatalf("complete the work: %s", ans)
	}
	rg := e.leaseAny(reviewer)
	if rg == nil || rg.Kind != KindReview {
		t.Fatalf("first review grant = %+v", rg)
	}
	// No session id: the next review cannot resume and goes fresh.
	if ans := e.complete(rg, Completion{Result: `{"verdict":"changes","findings":"the loop leaks"}`}); ans != AnsOK {
		t.Fatalf("complete the review: %s", ans)
	}
	fg := e.authorLease(author)
	if fg == nil || fg.Kind != KindFix {
		t.Fatalf("fix round not leased: %+v", fg)
	}
	if ans := e.complete(fg, headResult("task/1-1", "closed the leak", "h2")); ans != AnsOK {
		t.Fatalf("complete the fix: %s", ans)
	}
	if mode := e.str("SELECT mode FROM jobs WHERE task_id = ? AND kind = 'review' ORDER BY id DESC LIMIT 1", e.task); mode != string(ModeFresh) {
		t.Fatalf("second review mode = %s, want fresh", mode)
	}
	rp := e.reviewPrompt()
	if !strings.Contains(rp, "<task-spec>") || !strings.Contains(rp, "<given-notes>") || !strings.Contains(rp, "use the v2 client") {
		t.Errorf("the fresh second review lost the note given before the first review:\n%s", rp)
	}
}
