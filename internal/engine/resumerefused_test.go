package engine

import (
	"strings"
	"testing"
	"time"
)

// A fix round whose session the CLI no longer knows: the work is on the
// task's branch and only the conversation is gone, so the round continues
// in one fresh fix job — on every harness, for a review fix, a
// failed-check fix, a conflict round and an answer alike — instead of
// parking. The fresh job spends no round, restart or retry, the key's
// stored session id is cleared so a later session-mode job starts fresh by
// itself, and the refusal counts nothing against the agent's health.

// refusedResume is the completion a fix round ends with when the CLI
// refuses the session it was told to resume.
var refusedResume = Completion{
	Error:     "worker CLI failed (resume_failed): no conversation found with session ID: hs-author-1",
	ErrorKind: "resume_failed",
}

// queuedFix reads the task's one queued fix job, 0 when none is.
func (e *env) queuedFix() int64 {
	e.t.Helper()
	return e.int("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND kind = 'fix' AND status = 'queued'", e.task)
}

// wantFreshFix asserts the job is the refused round's fresh continuation:
// fresh mode, no round, restart or retry spent, pinned to the named agent,
// the round's prompt verbatim.
func (e *env) wantFreshFix(fresh, round, agent int64) {
	e.t.Helper()
	if fresh == 0 || fresh == round {
		e.t.Fatalf("fresh fix job = %d, want a new job beside the refused round %d; events %v", fresh, round, e.eventKinds())
	}
	for _, check := range []struct {
		query string
		want  string
		what  string
	}{
		{`SELECT mode FROM jobs WHERE id = ?`, string(ModeFresh), "mode"},
		{`SELECT round FROM jobs WHERE id = ?`, "", "round: the fresh start spends none"},
		{`SELECT restart FROM jobs WHERE id = ?`, "0", "restart flag"},
		{`SELECT retry FROM jobs WHERE id = ?`, "0", "retry flag: the fresh job keeps its one retry"},
		{`SELECT prompt FROM jobs WHERE id = ?`, e.str("SELECT prompt FROM jobs WHERE id = ?", round), "prompt: the round's verbatim"},
	} {
		if got := e.str(check.query, fresh); got != check.want {
			e.t.Errorf("fresh fix %s = %q, want %q", check.what, got, check.want)
		}
	}
	if pin := e.int("SELECT COALESCE(require_agent, 0) FROM jobs WHERE id = ?", fresh); pin != agent {
		e.t.Errorf("fresh fix pin = %d, want agent %d", pin, agent)
	}
}

// TestRefusedFixSessionContinuesFresh: each of the four fix kinds — the
// review fix, the failed-check fix, the conflict round and the answer —
// continues in a fresh session on the task's branch after resume_failed,
// its prompt holding the spec and the feedback (the answer's holds the
// question beside the answer), the stored session cleared, nothing parked.
func TestRefusedFixSessionContinuesFresh(t *testing.T) {
	for _, kind := range []string{"check fix", "review fix", "conflict round", "answer"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			var fix *LeaseGrant
			switch kind {
			case "check fix":
				fix = driveFixRound(e, author, roundFix)
			case "review fix":
				fix = driveFixRound(e, author, roundReview)
			case "conflict round":
				reviewer := e.agented("reviewer", "google", "implement", "review")
				e.submit(e.work())
				g := e.leaseAny(author)
				if ans := e.complete(g, doneOnSession("task/1-1", passCheck, "hs-author-1")); ans != AnsOK {
					t.Fatalf("complete the work: %s", ans)
				}
				e.runReview(reviewer, `{"verdict":"approve","findings":"`+substantiveFindings+`"}`)
				e.landConflict(author)
				fix = e.authorLease(author)
				if fix == nil || fix.Kind != KindFix || fix.ConflictRef != "main" {
					t.Fatalf("conflict round grant = %+v, want a fix job naming main", fix)
				}
			case "answer":
				e.parkAtNeedsHelp(author, "which API should the client call?")
				res, err := e.eng.Answer(e.ctx, e.project, e.task, "Use the REST API over the Unix socket.")
				if err != nil {
					t.Fatalf("answer: %v", err)
				}
				fix = e.authorLease(author)
				if fix == nil || fix.JobID != res.JobID {
					t.Fatalf("answer grant = %+v, want the answer job %d", fix, res.JobID)
				}
			}
			if fix.Mode != ModeSession || fix.ResumeSessionID != "hs-author-1" {
				t.Fatalf("round grant = %+v, want the author's session resumed", fix)
			}
			if ans := e.complete(fix, refusedResume); ans != AnsOK {
				t.Fatalf("complete the refused round: %s", ans)
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskRunning {
				t.Fatalf("task state = %s, want running behind the fresh job", state)
			}
			fresh := e.queuedFix()
			e.wantFreshFix(fresh, fix.JobID, e.agentOf(author))
			// The spec and the round's feedback ride the fresh prompt.
			p := e.str("SELECT prompt FROM jobs WHERE id = ?", fresh)
			if !strings.Contains(p, "the spec") {
				t.Errorf("fresh prompt lacks the spec:\n%s", p)
			}
			switch kind {
			case "check fix":
				if !strings.Contains(p, "FAIL TestBoom") {
					t.Errorf("fresh prompt lacks the check's output:\n%s", p)
				}
			case "review fix":
				if !strings.Contains(p, substantiveFindings) {
					t.Errorf("fresh prompt lacks the review's findings:\n%s", p)
				}
			case "conflict round":
				if !strings.Contains(p, "merge is already in progress") {
					t.Errorf("fresh prompt lacks the conflict round's merge note:\n%s", p)
				}
			case "answer":
				if !strings.Contains(p, "which API should the client call?") || !strings.Contains(p, "Use the REST API over the Unix socket.") {
					t.Errorf("fresh prompt lacks the question beside the answer:\n%s", p)
				}
			}
			// The refused session id is cleared from the key.
			if sid := e.str("SELECT COALESCE(harness_session_id, '') FROM sessions WHERE key = ?", keyOf(e.task)); sid != "" {
				t.Errorf("stored session id = %q, want cleared", sid)
			}
			if pay, ok := e.eventPayloadOf(evTaskFixFresh); !ok || !strings.Contains(pay.Reason, "resume_failed") {
				t.Errorf("fresh event = %+v (%t), want the refusal's kind and text", pay, ok)
			}
			if n := e.countEvents(evTaskFailed); n != 0 {
				t.Errorf("task_failed events = %d, want none behind the fresh job", n)
			}
			// The fresh job leases at once on the task's own branch, in a
			// fresh session — no resume id, no restart's -r1.
			g := e.authorLease(author)
			if g == nil || g.JobID != fresh || g.Mode != ModeFresh || g.ResumeSessionID != "" {
				t.Fatalf("fresh grant = %+v, want job %d in a fresh session", g, fresh)
			}
			if g.Branch != branchOf(e.task) {
				t.Errorf("fresh branch = %q, want the task's own %q", g.Branch, branchOf(e.task))
			}
			if kind == "conflict round" && g.ConflictRef != "main" {
				t.Errorf("fresh conflict ref = %q, want main", g.ConflictRef)
			}
		})
	}
}

// TestRefusedFixSessionSpendsNoBudget: the fresh start spends no fix or
// review round and no restart, and neither the task_auto_retry setting nor
// the restart budget gates it; with no agent able to take it the task parks.
func TestRefusedFixSessionSpendsNoBudget(t *testing.T) {
	for _, scenario := range []string{"default", "config off", "restart cap zero", "no eligible agent"} {
		t.Run(scenario, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) {
				if scenario == "config off" {
					off := false
					c.TaskAutoRetry = &off
				}
			})
			author := e.agented("author", "anthropic", "implement")
			if scenario == "restart cap zero" {
				e.exec(`UPDATE tasks SET caps = '{"restart":0}' WHERE id = ?`, e.task)
			}
			fix := driveFixRound(e, author, roundReview)
			if scenario == "no eligible agent" {
				e.exec("UPDATE agents SET health = 'broken' WHERE id = ?", e.agentOf(author))
			}
			roundsBefore := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix' AND round <> ''", e.task)
			if ans := e.complete(fix, refusedResume); ans != AnsOK {
				t.Fatalf("complete the refused round: %s", ans)
			}
			if scenario == "no eligible agent" {
				if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
					t.Fatalf("task state = %s, want needs_foreman with no agent for the fresh job", state)
				}
				if n := e.countEvents(evTaskFixFresh); n != 0 {
					t.Errorf("fresh events = %d, want none", n)
				}
				return
			}
			fresh := e.queuedFix()
			e.wantFreshFix(fresh, fix.JobID, e.agentOf(author))
			if rounds := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix' AND round <> ''", e.task); rounds != roundsBefore {
				t.Errorf("rounds spent = %d, want the %d before the refusal", rounds, roundsBefore)
			}
			if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1", e.task); n != 0 {
				t.Errorf("restart jobs = %d, want none", n)
			}
			if n := e.countEvents(evTaskRestarted); n != 0 {
				t.Errorf("restart events = %d, want none", n)
			}
		})
	}
}

// TestSecondRefusedSessionParks: the fresh job runs in fresh mode, so its
// own resume_failed follows today's rules and parks — the session mode is
// the guard against a loop, not the retry flag. The fresh job is not marked
// retry, so a transient failure still earns its one retry.
func TestSecondRefusedSessionParks(t *testing.T) {
	for _, scenario := range []string{"refused again", "transient failure"} {
		t.Run(scenario, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			e.agented("other", "google", "implement") // another healthy agent cannot buy a second fresh start
			fix := driveFixRound(e, author, roundFix)
			if ans := e.complete(fix, refusedResume); ans != AnsOK {
				t.Fatalf("complete the refused round: %s", ans)
			}
			freshID := e.queuedFix()
			fresh := e.authorLease(author)
			if fresh == nil || fresh.JobID != freshID {
				t.Fatalf("fresh grant = %+v, want the fresh fix job %d", fresh, freshID)
			}
			if scenario == "refused again" {
				if ans := e.complete(fresh, refusedResume); ans != AnsOK {
					t.Fatalf("complete the fresh job's refusal: %s", ans)
				}
				if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
					t.Errorf("task state = %s, want needs_foreman after the second refusal", state)
				}
				if n := e.countEvents(evTaskFixFresh); n != 1 {
					t.Errorf("fresh events = %d, want one: no loop", n)
				}
				if n := e.countEvents(evTaskFailed); n != 1 {
					t.Errorf("task_failed events = %d, want the park", n)
				}
				if n := e.queuedFix(); n != 0 {
					t.Errorf("queued fix job = %d, want none after the park", n)
				}
				return
			}
			// The fresh job keeps its one retry for a transient failure.
			if ans := e.complete(fresh, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
				t.Fatalf("complete the fresh job's transient failure: %s", ans)
			}
			retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND retry = 1", e.task)
			if retry == 0 {
				t.Fatalf("no retry queued for the fresh job; events %v", e.eventKinds())
			}
			if n := e.countEvents(evTaskFixFresh); n != 1 {
				t.Errorf("fresh events = %d, want one", n)
			}
		})
	}
}

// TestPassingSessionMentionChangesNothing: a failure that only mentions a
// session in passing keeps its kind today — a transient one retries on the
// author's session as before, an unclassified one parks — and neither
// clears the stored session id nor queues a fresh job.
func TestPassingSessionMentionChangesNothing(t *testing.T) {
	for _, scenario := range []string{"transient", "unclassified"} {
		t.Run(scenario, func(t *testing.T) {
			e := newEnv(t)
			author := e.agented("author", "anthropic", "implement")
			fix := driveFixRound(e, author, roundFix)
			c := Completion{Error: "Unexpected server error while reading the session list"}
			if scenario == "transient" {
				c.ErrorKind = "other"
			}
			if ans := e.complete(fix, c); ans != AnsOK {
				t.Fatalf("complete the fix round: %s", ans)
			}
			if n := e.countEvents(evTaskFixFresh); n != 0 {
				t.Errorf("fresh events = %d, want none for a passing mention", n)
			}
			if sid := e.str("SELECT COALESCE(harness_session_id, '') FROM sessions WHERE key = ?", keyOf(e.task)); sid != "hs-author-1" {
				t.Errorf("stored session id = %q, want hs-author-1 kept", sid)
			}
			if scenario == "transient" {
				retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND retry = 1", e.task)
				if retry == 0 {
					t.Fatalf("no transient retry queued; events %v", e.eventKinds())
				}
				if mode := e.str("SELECT mode FROM jobs WHERE id = ?", retry); mode != string(ModeSession) {
					t.Errorf("retry mode = %s, want session as before", mode)
				}
				return
			}
			if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
				t.Errorf("task state = %s, want needs_foreman as before", state)
			}
		})
	}
}

// TestRefusedConflictRoundFreshJobMergesAgain: a conflict round's fresh job
// names the same conflict ref, so the runner merges it again — the merge is
// in progress — and the review after the round names the merged head.
func TestRefusedConflictRoundFreshJobMergesAgain(t *testing.T) {
	f := changesRound(t, nil)
	e := f.e
	f.fixDone("h2")
	f.approveReReview()
	e.landConflict(f.author)
	g := e.authorLease(f.author)
	if g == nil || g.Kind != KindFix || g.ConflictRef != "main" {
		t.Fatalf("author leased %+v, want the conflict round naming main", g)
	}
	if ans := e.complete(g, refusedResume); ans != AnsOK {
		t.Fatalf("complete the refused conflict round: %s", ans)
	}
	fresh := e.queuedFix()
	e.wantFreshFix(fresh, g.JobID, e.agentOf(f.author))
	if got := e.str("SELECT COALESCE(conflict_ref, '') FROM jobs WHERE id = ?", fresh); got != "main" {
		t.Errorf("fresh conflict_ref = %q, want main", got)
	}
	if n := e.conflictRounds(e.task); n != 1 {
		t.Errorf("conflict rounds = %d, want only the original round", n)
	}
	rg := e.authorLease(f.author)
	if rg == nil || rg.JobID != fresh || rg.ConflictRef != "main" {
		t.Fatalf("fresh grant = %+v, want job %d naming main", rg, fresh)
	}
	if !strings.Contains(rg.Prompt, "merge is already in progress") {
		t.Errorf("fresh prompt does not say the merge is in progress:\n%s", rg.Prompt)
	}
	c := Completion{
		Result:      `{"status":"done","summary":"resolved the merge","branch":"task/1-1","head":"h3","merged_head":"m1","merge_conflicts":["a.go"]}`,
		CheckResult: passCheck,
		SessionID:   authorSession,
	}
	if ans := e.complete(rg, c); ans != AnsOK {
		t.Fatalf("complete the fresh conflict round: %s", ans)
	}
	j := f.secondReview()
	wantMergeLine(t, j, true)
	rr := f.reviewerLease()
	if rr == nil || rr.JobID != j.ID || rr.ReviewSince != "m1" {
		t.Fatalf("re-review grant = %+v, want since the merged head m1", rr)
	}
}

// TestRefusedAnswerFreshJobKeepsSalvageAndMarkers: an answer's fresh job
// keeps the asking run's salvage seed and the answer markers, so the runner
// still starts from the saved work and runs the worker on a clean merge.
func TestRefusedAnswerFreshJobKeepsSalvageAndMarkers(t *testing.T) {
	const salvage = "brigada/task-1-salvage-1"
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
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
	if ans := e.complete(answer, refusedResume); ans != AnsOK {
		t.Fatalf("complete the refused answer: %s", ans)
	}
	fresh := e.queuedFix()
	e.wantFreshFix(fresh, answer.JobID, e.agentOf(author))
	if got := e.str("SELECT COALESCE(seed_branch, '') || ':' || is_answer || ':' || answer_merge_aborted FROM jobs WHERE id = ?", fresh); got != salvage+":1:1" {
		t.Errorf("fresh seed, answer marker and abort flag = %q, want %s:1:1", got, salvage)
	}
	rg := e.authorLease(author)
	if rg == nil || rg.JobID != fresh || rg.Mode != ModeFresh || !rg.IsAnswer || rg.SeedBranch != salvage || !rg.AnswerMergeAborted {
		t.Fatalf("fresh grant = %+v, want job %d marked as an answer seeded from %s", rg, fresh, salvage)
	}
	if !strings.Contains(rg.Prompt, "which way?") || !strings.Contains(rg.Prompt, "continue") {
		t.Errorf("fresh prompt lacks the question beside the answer:\n%s", rg.Prompt)
	}
}

// TestRefusedRetryGetsOneFreshStart: a round that failed on a limit, was
// retried on the same session and is then refused gets one fresh start —
// the retry flag is not the guard. The output limit cools no account, so
// the retry resumes the author's session on the author's agent.
func TestRefusedRetryGetsOneFreshStart(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	fix := driveFixRound(e, author, roundFix)
	if ans := e.complete(fix, Completion{Error: "the run was cut off at its output token limit", ErrorKind: "output_limit"}); ans != AnsOK {
		t.Fatalf("complete the limit failure: %s", ans)
	}
	e.clock.Advance(retryDelayFor(1) + time.Second)
	retry := e.authorLease(author)
	if retry == nil || retry.Mode != ModeSession || retry.ResumeSessionID != "hs-author-1" {
		t.Fatalf("retry grant = %+v, want the same-session retry", retry)
	}
	if flag := e.int("SELECT retry FROM jobs WHERE id = ?", retry.JobID); flag != 1 {
		t.Fatalf("retry flag = %d, want 1", flag)
	}
	if ans := e.complete(retry, refusedResume); ans != AnsOK {
		t.Fatalf("complete the retry's refusal: %s", ans)
	}
	fresh := e.queuedFix()
	e.wantFreshFix(fresh, retry.JobID, e.agentOf(author))
	if n := e.countEvents(evTaskFixFresh); n != 1 {
		t.Errorf("fresh events = %d, want one", n)
	}
}

// TestTwoRefusedSessionsLeaveAgentReady: resume_failed counts neither
// toward the failure streak nor as a break — two refused sessions in a row
// on one agent leave it ready, with a transient failure between them.
func TestTwoRefusedSessionsLeaveAgentReady(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	fix := driveFixRound(e, author, roundFix)
	if ans := e.complete(fix, refusedResume); ans != AnsOK {
		t.Fatalf("complete the first refusal: %s", ans)
	}
	if h, why, _ := e.agentState(e.agentOf(author)); h != "ready" || why != "" {
		t.Fatalf("agent after one refusal = %s (%s), want ready", h, why)
	}
	fresh := e.authorLease(author)
	if fresh == nil {
		t.Fatal("no fresh job to lease")
	}
	if ans := e.complete(fresh, Completion{Error: "CLI crashed", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete the fresh job's transient failure: %s", ans)
	}
	e.clock.Advance(retryDelayFor(1) + time.Second)
	retry := e.authorLease(author)
	if retry == nil || retry.Mode != ModeSession {
		t.Fatalf("retry grant = %+v, want the same-session retry", retry)
	}
	if ans := e.complete(retry, refusedResume); ans != AnsOK {
		t.Fatalf("complete the second refusal: %s", ans)
	}
	if h, why, _ := e.agentState(e.agentOf(author)); h != "ready" || why != "" {
		t.Errorf("agent after two refusals = %s (%s), want ready", h, why)
	}
	if n := e.countEvents(evAgentBroken); n != 0 {
		t.Errorf("agent_broken events = %d, want none", n)
	}
	if e.queuedFix() == 0 {
		t.Errorf("no fresh job after the second refusal; events %v", e.eventKinds())
	}
}

// TestRefusedSessionLoopGuard: the stored session id is cleared with the
// fresh start, so a fresh job that hits a limit before reporting a session
// id has its retry start without an old id — and a further transient
// failure parks the task instead of earning another fresh start.
func TestRefusedSessionLoopGuard(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	fix := driveFixRound(e, author, roundFix)
	if ans := e.complete(fix, refusedResume); ans != AnsOK {
		t.Fatalf("complete the refused round: %s", ans)
	}
	if sid := e.str("SELECT COALESCE(harness_session_id, '') FROM sessions WHERE key = ?", keyOf(e.task)); sid != "" {
		t.Fatalf("stored session id = %q, want cleared with the fresh start", sid)
	}
	fresh := e.authorLease(author)
	if fresh == nil || fresh.Mode != ModeFresh || fresh.ResumeSessionID != "" {
		t.Fatalf("fresh grant = %+v, want a fresh session", fresh)
	}
	// The fresh job hits a limit before reporting a session id. The output
	// limit cools no account, so its retry stays on the author's agent.
	if ans := e.complete(fresh, Completion{Error: "the run was cut off at its output token limit", ErrorKind: "output_limit"}); ans != AnsOK {
		t.Fatalf("complete the fresh job's limit: %s", ans)
	}
	e.clock.Advance(retryDelayFor(1) + time.Second)
	retry := e.authorLease(author)
	if retry == nil || retry.Mode != ModeSession || retry.ResumeSessionID != "" {
		t.Fatalf("retry grant = %+v, want a session-mode job with no old id to resume", retry)
	}
	if ans := e.complete(retry, Completion{Error: "CLI crashed again", ErrorKind: "other"}); ans != AnsOK {
		t.Fatalf("complete the retry's transient failure: %s", ans)
	}
	if state := e.str("SELECT state FROM tasks WHERE id = ?", e.task); state != taskNeedsForeman {
		t.Errorf("task state = %s, want needs_foreman: the retry's own failure parks", state)
	}
	if n := e.countEvents(evTaskFixFresh); n != 1 {
		t.Errorf("fresh events = %d, want one: no loop", n)
	}
	if n := e.queuedFix(); n != 0 {
		t.Errorf("queued fix job = %d, want none after the park", n)
	}
}

// TestRefusedFixSessionGoesToAnotherAgent: when the author's agent cannot
// take the fresh job, it goes to another eligible agent of the tier, the
// task's branch and the round's prompt kept.
func TestRefusedFixSessionGoesToAnotherAgent(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	other := e.agented("other", "google", "implement")
	fix := driveFixRound(e, author, roundReview)
	e.exec("UPDATE agents SET health = 'broken' WHERE id = ?", e.agentOf(author))
	if ans := e.complete(fix, refusedResume); ans != AnsOK {
		t.Fatalf("complete the refused round: %s", ans)
	}
	fresh := e.queuedFix()
	e.wantFreshFix(fresh, fix.JobID, e.agentOf(other))
	g := e.leaseAny(other)
	if g == nil || g.JobID != fresh || g.Mode != ModeFresh || g.ResumeSessionID != "" {
		t.Fatalf("fresh grant = %+v, want job %d in a fresh session on the other agent", g, fresh)
	}
	if g.Branch != branchOf(e.task) {
		t.Errorf("fresh branch = %q, want the task's own %q", g.Branch, branchOf(e.task))
	}
	if !strings.Contains(g.Prompt, substantiveFindings) {
		t.Errorf("fresh prompt lacks the review's findings:\n%s", g.Prompt)
	}
	if sid := e.str("SELECT COALESCE(harness_session_id, '') FROM sessions WHERE key = ?", keyOf(e.task)); sid != "" {
		t.Errorf("stored session id = %q, want cleared", sid)
	}
}
