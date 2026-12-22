package engine

import (
	"strings"
	"testing"
	"time"
)

// A retried job keeps what it was told to start from: the conflict ref and
// the seed branch ride the retry as they ride the size retry, so a retried
// conflict round still merges the ref it was resolving against and a
// retried seeded attempt still starts from the same branch.

// TestRetriedConflictRoundKeepsItsRef: each retry that requeues a conflict
// round — the infra backoff, the one publish retry, the transient fix retry
// — names the same conflict ref, spends no further conflict round, and the
// review after it names the merged head the retry's result recorded.
func TestRetriedConflictRoundKeepsItsRef(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail Completion
		wait time.Duration
	}{
		{"infra", Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}, infraDelayFor(1)},
		{"publish", leaseRefused, 0},
		{"transient", Completion{Error: "CLI crashed", ErrorKind: "other"}, retryDelayFor(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := changesRound(t, nil)
			e := f.e
			f.fixDone("h2")
			f.approveReReview()
			e.landConflict(f.author)
			g := e.authorLease(f.author)
			if g == nil || g.Kind != KindFix || g.ConflictRef != "main" {
				t.Fatalf("author leased %+v, want the conflict round naming main", g)
			}
			if ans := e.complete(g, tc.fail); ans != AnsOK {
				t.Fatalf("complete the conflict round: %s", ans)
			}
			retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND status = 'queued'", e.task)
			if retry == 0 || retry == g.JobID {
				t.Fatalf("queued conflict retry = %d, want a new job; events %v", retry, e.eventKinds())
			}
			if got := e.str("SELECT COALESCE(conflict_ref, '') FROM jobs WHERE id = ?", retry); got != "main" {
				t.Errorf("retry conflict_ref = %q, want main", got)
			}
			if got := e.str("SELECT COALESCE(round, '') FROM jobs WHERE id = ?", retry); got != "" {
				t.Errorf("retry round = %q, want none: the retry spends no round", got)
			}
			if n := e.conflictRounds(e.task); n != 1 {
				t.Errorf("conflict rounds = %d, want only the original round", n)
			}
			e.clock.Advance(tc.wait + time.Second)
			rg := e.authorLease(f.author)
			if rg == nil || rg.JobID != retry || rg.ConflictRef != "main" {
				t.Fatalf("author leased %+v, want the retry %d naming main", rg, retry)
			}
			c := Completion{
				Result:      `{"status":"done","summary":"resolved the merge","branch":"task/1-1","head":"h3","merged_head":"m1","merge_conflicts":["a.go"]}`,
				CheckResult: passCheck,
				SessionID:   authorSession,
			}
			if ans := e.complete(rg, c); ans != AnsOK {
				t.Fatalf("complete the retried conflict round: %s", ans)
			}
			j := f.secondReview()
			wantMergeLine(t, j, true)
			rr := f.reviewerLease()
			if rr == nil || rr.JobID != j.ID || rr.ReviewSince != "m1" {
				t.Fatalf("re-review grant = %+v, want since the merged head m1", rr)
			}
		})
	}
}

// TestRetriedWorkJobKeepsItsSeed: each retry of a seeded work job — the
// infra backoff, the one publish retry, the setup retry and the transient
// restart on another agent — starts the fresh attempt from the same branch
// the failed job was told to start from.
func TestRetriedWorkJobKeepsItsSeed(t *testing.T) {
	const seed = "brigada/task-1-seed"
	for _, tc := range []struct {
		name       string
		fail       Completion
		otherAgent bool
	}{
		{"infra", Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}, false},
		{"publish", leaseRefused, false},
		{"setup", Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}, false},
		{"transient", Completion{Error: "CLI crashed", ErrorKind: "other"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			if tc.otherAgent {
				e.agented("other", "google", "implement")
			}
			p := e.work()
			p.SeedBranch = seed
			e.submit(p)
			g := e.leaseAny(author)
			if g == nil {
				t.Fatal("nothing to lease")
			}
			if g.SeedBranch != seed {
				t.Fatalf("grant seed = %q, want %q", g.SeedBranch, seed)
			}
			if ans := e.complete(g, tc.fail); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'work' AND status = 'queued'", e.task)
			if retry == 0 || retry == g.JobID {
				t.Fatalf("queued work retry = %d, want a new job; events %v", retry, e.eventKinds())
			}
			if got := e.str("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", retry); got != seed {
				t.Errorf("retry seed_branch = %q, want %q", got, seed)
			}
		})
	}
}

// TestRetriedPlainJobCarriesNoSeedOrRef: a job without a seed or a conflict
// ref is retried exactly as before — the retry names neither.
func TestRetriedPlainJobCarriesNoSeedOrRef(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fail       Completion
		otherAgent bool
	}{
		{"infra", Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}, false},
		{"publish", leaseRefused, false},
		{"setup", Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}, false},
		{"transient", Completion{Error: "CLI crashed", ErrorKind: "other"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			if tc.otherAgent {
				e.agented("other", "google", "implement")
			}
			e.submit(e.work())
			g := e.leaseAny(author)
			if g == nil {
				t.Fatal("nothing to lease")
			}
			if ans := e.complete(g, tc.fail); ans != AnsOK {
				t.Fatalf("complete = %s", ans)
			}
			retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'work' AND status = 'queued'", e.task)
			if retry == 0 {
				t.Fatalf("no retry queued; events %v", e.eventKinds())
			}
			if got := e.str("SELECT COALESCE(seed_branch, '') || ':' || COALESCE(conflict_ref, '') FROM jobs WHERE id = ?", retry); got != ":" {
				t.Errorf("retry seed:ref = %q, want neither", got)
			}
		})
	}
}

// TestAnswerKeepsTheConflictRefOfTheAskingRound: a question asked in a
// conflict round is answered by a job that carries the round's conflict ref
// and is marked an answer, so the runner merges the ref again and runs the
// worker even when the merge turned clean. With no salvage recorded, the
// answer keeps the asking job's own empty seed.
func TestAnswerKeepsTheConflictRefOfTheAskingRound(t *testing.T) {
	f := changesRound(t, nil)
	e := f.e
	f.fixDone("h2")
	f.approveReReview()
	e.landConflict(f.author)
	g := e.authorLease(f.author)
	if g == nil || g.Kind != KindFix || g.ConflictRef != "main" {
		t.Fatalf("author leased %+v, want the conflict round naming main", g)
	}
	c := Completion{
		Result:    `{"status":"needs_help","summary":"stuck on the merge","question":"which side wins?"}`,
		SessionID: authorSession,
	}
	if ans := e.complete(g, c); ans != AnsOK {
		t.Fatalf("complete the asking conflict round: %s", ans)
	}
	if state := e.taskState(e.task); state != taskNeedsForeman {
		t.Fatalf("task state after the ask = %q, want needs_foreman", state)
	}
	res, err := e.eng.Answer(e.ctx, e.project, e.task, "keep both sides' intent")
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if got := e.str("SELECT COALESCE(conflict_ref, '') FROM jobs WHERE id = ?", res.JobID); got != "main" {
		t.Errorf("answer job conflict_ref = %q, want main", got)
	}
	if got := e.str("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", res.JobID); got != "" {
		t.Errorf("answer job seed_branch = %q, want the asking job's empty seed", got)
	}
	if got := e.int("SELECT is_answer FROM jobs WHERE id = ?", res.JobID); got != 1 {
		t.Errorf("answer job is_answer = %d, want 1", got)
	}
	ag := e.authorLease(f.author)
	if ag == nil || ag.JobID != res.JobID || ag.ConflictRef != "main" || !ag.IsAnswer {
		t.Fatalf("answer grant = %+v, want the answer job %d naming main", ag, res.JobID)
	}
}

// TestAnswerSeedsFromTheAskingRunsSalvage translates the asking run's
// structured salvage outcome into the answer job's start. A saved branch the
// branch guard refused is kept for inspection but never seeds; with nothing
// newly saved, the answer keeps the branch its asking job started from.
func TestAnswerSeedsFromTheAskingRunsSalvage(t *testing.T) {
	const askingSeed = "brigada/task-1-earlier"
	for _, tc := range []struct {
		name        string
		outcome     string
		want        string
		wantAborted bool
	}{
		{name: "clean salvage", outcome: `,"salvage_branch":"brigada/task-1-salvage-1"`, want: "brigada/task-1-salvage-1"},
		{name: "guard refused", outcome: `,"salvage_branch":"brigada/task-1-salvage-1","salvage_guard_refused":true`},
		{name: "save failed", outcome: `,"salvage_failed":true`, want: askingSeed},
		{name: "nothing saved", want: askingSeed},
		{name: "aborted merge", outcome: `,"salvage_branch":"brigada/task-1-salvage-1","merge_aborted":true`, want: "brigada/task-1-salvage-1", wantAborted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			p := e.work()
			p.SeedBranch = askingSeed
			e.submit(p)
			g := e.leaseAny(author)
			if g == nil {
				t.Fatal("nothing to lease")
			}
			c := Completion{SessionID: authorSession, Result: `{"status":"needs_help","question":"which way?"` + tc.outcome + `}`}
			if ans := e.complete(g, c); ans != AnsOK {
				t.Fatalf("complete the asking run: %s", ans)
			}
			res, err := e.eng.Answer(e.ctx, e.project, e.task, "continue")
			if err != nil {
				t.Fatalf("answer: %v", err)
			}
			if got := e.str("SELECT COALESCE(seed_branch, '') FROM jobs WHERE id = ?", res.JobID); got != tc.want {
				t.Errorf("answer seed = %q, want %q", got, tc.want)
			}
			ag := e.authorLease(author)
			if ag == nil || ag.JobID != res.JobID || ag.SeedBranch != tc.want {
				t.Fatalf("answer grant = %+v, want job %d seeded from %q", ag, res.JobID, tc.want)
			}
			if ag.AnswerMergeAborted != tc.wantAborted {
				t.Errorf("answer merge-aborted flag = %v, want %v", ag.AnswerMergeAborted, tc.wantAborted)
			}
			if tc.name == "save failed" && !strings.Contains(ag.Prompt, "Your newest edits could not be saved and are gone") {
				t.Errorf("save-failed answer prompt does not name the lost edits:\n%s", ag.Prompt)
			}
		})
	}
}

// TestRetriedAnswerKeepsItsMarkerAndStart: every fix-job retry carries the
// answer marker with the asking run's salvage seed and aborted-merge flag, so
// the runner still uses the saved work and runs the worker on a clean merge.
func TestRetriedAnswerKeepsItsMarkerAndStart(t *testing.T) {
	const salvage = "brigada/task-1-salvage-1"
	for _, tc := range []struct {
		name       string
		fail       Completion
		wait       time.Duration
		otherAgent bool
	}{
		{name: "infra", fail: Completion{Error: "could not resolve host", ErrorKind: ErrorKindInfra}, wait: infraDelayFor(1)},
		{name: "publish", fail: leaseRefused},
		{name: "transient", fail: Completion{Error: "CLI crashed", ErrorKind: "other"}, wait: retryDelayFor(1)},
		{name: "prompt too big", fail: workerPromptTooBig, otherAgent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			other := e.agented("other", "google", "implement")
			e.submit(e.work())
			asking := e.leaseAny(author)
			if asking == nil {
				t.Fatal("nothing to lease")
			}
			c := Completion{SessionID: authorSession, Result: `{"status":"needs_help","question":"which way?","salvage_branch":"` + salvage + `","merge_aborted":true}`}
			if ans := e.complete(asking, c); ans != AnsOK {
				t.Fatalf("complete the asking run: %s", ans)
			}
			res, err := e.eng.Answer(e.ctx, e.project, e.task, "continue")
			if err != nil {
				t.Fatalf("answer: %v", err)
			}
			answer := e.authorLease(author)
			if answer == nil || answer.JobID != res.JobID || !answer.IsAnswer || answer.SeedBranch != salvage || !answer.AnswerMergeAborted {
				t.Fatalf("answer grant = %+v, want the marked salvage answer %d", answer, res.JobID)
			}
			if ans := e.complete(answer, tc.fail); ans != AnsOK {
				t.Fatalf("complete the answer's %s failure: %s", tc.name, ans)
			}
			retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND status = 'queued' AND id != ?", e.task, answer.JobID)
			if retry == 0 {
				t.Fatalf("no answer retry queued; events %v", e.eventKinds())
			}
			if got := e.str("SELECT COALESCE(seed_branch, '') || ':' || is_answer || ':' || answer_merge_aborted FROM jobs WHERE id = ?", retry); got != salvage+":1:1" {
				t.Errorf("retry seed, answer marker and abort flag = %q, want %s:1:1", got, salvage)
			}
			e.clock.Advance(tc.wait + time.Second)
			agent := author
			if tc.otherAgent {
				agent = other
			}
			var rg *LeaseGrant
			if tc.otherAgent {
				rg = e.leaseAny(agent)
			} else {
				rg = e.authorLease(agent)
			}
			if rg == nil || rg.JobID != retry || !rg.IsAnswer || rg.SeedBranch != salvage || !rg.AnswerMergeAborted {
				t.Fatalf("retried answer grant = %+v, want job %d marked as an answer seeded from %s", rg, retry, salvage)
			}
		})
	}
}

// TestSetupParkNamesTheSeedBranch: a seed that itself breaks the setup fails
// every setup retry until the task parks, and the park's text names the
// branch the attempt started from.
func TestSetupParkNamesTheSeedBranch(t *testing.T) {
	const seed = "brigada/task-1-seed"
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	p := e.work()
	p.SeedBranch = seed
	e.submit(p)
	fail := func() {
		g := e.leaseAny(author)
		if g == nil {
			t.Fatal("nothing to lease")
		}
		if ans := e.complete(g, Completion{Error: "setup failed: exit code 1", ErrorKind: ErrorKindSetup}); ans != AnsOK {
			t.Fatalf("complete = %s", ans)
		}
	}
	for i := 1; i <= setupRetries; i++ {
		fail()
		e.clock.Advance(retryDelayFor(i))
	}
	fail()
	if state := e.taskState(e.task); state != taskNeedsForeman {
		t.Fatalf("task state = %q, want needs_foreman once the setup retries are spent", state)
	}
	pay, ok := e.eventPayloadOf(evTaskFailed)
	if !ok || !strings.Contains(pay.Reason, seed) {
		t.Errorf("park reason = %+v (%t), want the seed branch %q named", pay, ok, seed)
	}
}
