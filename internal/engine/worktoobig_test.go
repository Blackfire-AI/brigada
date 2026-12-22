package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

var workerPromptTooBig = Completion{
	Error:       "start the worker: the prompt is too big for opencode (model opencode-1): one argument of its command line takes 140,001 bytes with the closing zero byte, and this system allows 131,072",
	ErrorKind:   ErrorKindPromptTooBig,
	PromptSize:  140001,
	PromptLimit: 131072,
}

func TestWorkPromptTooBigGoesToAnotherAgentAtOnce(t *testing.T) {
	e := newEnv(t)
	opencode := e.agented("opencode", "opencode", "implement")
	claude := e.agented("claude", "claude", "implement")
	refused := e.agentOf(opencode)
	p := e.work()
	p.ExcludeAgents = []int64{99}
	e.submit(p)
	g := e.leaseAny(opencode)
	if g == nil || g.Kind != KindWork {
		t.Fatalf("opencode leased %+v, want the work job", g)
	}
	original := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID)
	e.complete(g, workerPromptTooBig)

	retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'work' AND status = 'queued'", e.task)
	if retry == 0 || retry == g.JobID {
		t.Fatalf("queued work retry = %d, want a new job; events %v", retry, e.eventKinds())
	}
	if got := e.str("SELECT mode || ':' || COALESCE(harness, '') || ':' || COALESCE(require_agent, 0) FROM jobs WHERE id = ?", retry); got != "fresh::0" {
		t.Errorf("retry mode, harness and pin = %q, want fresh::0", got)
	}
	if got := e.str("SELECT exclude_agents FROM jobs WHERE id = ?", retry); got != "[99,"+fmt.Sprint(refused)+"]" {
		t.Errorf("retry exclusions = %s, want the old one and opencode %d", got, refused)
	}
	if got := e.str("SELECT prompt FROM jobs WHERE id = ?", retry); got != original {
		t.Errorf("retry prompt = %q, want the same question %q", got, original)
	}
	if got := e.str("SELECT COALESCE(not_before, '') || ':' || restart || ':' || retry || ':' || round FROM jobs WHERE id = ?", retry); got != ":0:0:" {
		t.Errorf("retry wait, restart, retry flag and round = %q, want :0:0:", got)
	}
	if got := e.taskState(e.task); got != taskRunning {
		t.Errorf("task state = %s, want running", got)
	}
	for _, kind := range []string{evTaskInfraRetry, evTaskRestarted, evTaskFixRound, evTaskOutOfRounds, evTaskTierBumped, evTaskEffortBumped, evTaskFailed} {
		if n := e.countEvents(kind); n != 0 {
			t.Errorf("%s events = %d, want none", kind, n)
		}
	}
	if n := e.countEvents("task_size_retry"); n != 1 {
		t.Errorf("task_size_retry events = %d, want one", n)
	}
	assertHealthy(e, refused, "a work prompt refused for its size")
	if g := e.leaseAny(opencode); g != nil {
		t.Fatalf("the refused agent leased %+v", g)
	}
	fresh := e.leaseAny(claude)
	if fresh == nil || fresh.JobID != retry || fresh.Mode != ModeFresh || fresh.ResumeSessionID != "" {
		t.Fatalf("claude leased %+v, want fresh work job %d", fresh, retry)
	}
}

func TestWorkPromptTooBigWithNoAgentLeft(t *testing.T) {
	t.Run("park", func(t *testing.T) {
		e := newEnv(t)
		e.offerForeman(e.runner1)
		opencode := e.agented("opencode", "opencode", "implement")
		e.submit(e.work())
		e.complete(e.leaseAny(opencode), workerPromptTooBig)
		if got := e.taskState(e.task); got != taskNeedsForeman {
			t.Fatalf("task state = %s, want needs_foreman", got)
		}
		if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'queued'"); n != 0 {
			t.Fatalf("queued work jobs = %d, want none", n)
		}
		p, ok := e.eventPayloadOf(evTaskFailed)
		if !ok {
			t.Fatal("no task_failed park")
		}
		t.Logf("park: %s", p.Reason)
		wantIn(t, p.Reason, "no agent can take the work retry", "refused for its size on opencode/opencode-1", "140,001 bytes", "131,072")
		if wake := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1"); !strings.Contains(wake, p.Reason) {
			t.Errorf("foreman wake lacks the park's text %q", p.Reason)
		}
	})

	t.Run("cooling agent waits", func(t *testing.T) {
		e := newEnv(t)
		opencode := e.agented("opencode", "opencode", "implement")
		claude := e.agented("claude", "claude", "implement")
		e.coolUntil(e.agentOf(claude), 30*time.Minute)
		e.submit(e.work())
		e.complete(e.leaseAny(opencode), workerPromptTooBig)
		e.mustSweep()
		if got := e.leaseAny(claude); got != nil {
			t.Fatalf("cooling claude leased %+v", got)
		}
		if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'queued'"); n != 1 {
			t.Fatalf("queued work jobs = %d, want one waiting for claude", n)
		}
		if n := e.countEvents(evTaskFailed); n != 0 {
			t.Errorf("task_failed events = %d, want none while claude cools", n)
		}
		e.clock.Advance(31 * time.Minute)
		if got := e.leaseAny(claude); got == nil || got.Kind != KindWork {
			t.Fatalf("claude leased %+v after cooling, want the work retry", got)
		}
	})
	t.Run("cap-full agent waits", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.Caps.Account = map[string]int{"claude": 1} })
		opencode := e.agented("opencode", "opencode", "implement")
		claude := e.agented("claude", "claude", "implement")
		other := e.addTask("{}")
		e.submit(SubmitParams{Key: keyOf(other), ProjectID: e.project, TaskID: other, Kind: KindWork, Mode: ModeFresh, Prompt: "other work"})
		running := e.leaseAny(claude)
		if running == nil || running.TaskID != other {
			t.Fatalf("claude leased %+v, want the other task to fill its cap", running)
		}
		e.submit(e.work())
		e.complete(e.leaseAny(opencode), workerPromptTooBig)
		if got := e.leaseAny(claude); got != nil {
			t.Fatalf("cap-full claude leased %+v", got)
		}
		if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'work' AND status = 'queued'", e.task); n != 1 {
			t.Fatalf("queued work jobs = %d, want one waiting for claude's cap", n)
		}
		if n := e.countEvents(evTaskFailed); n != 0 {
			t.Errorf("task_failed events = %d, want none while claude is cap-full", n)
		}
		e.complete(running, doneOn("task/other", passCheck))
		if got := e.leaseAny(claude); got == nil || got.TaskID != e.task || got.Kind != KindWork {
			t.Fatalf("claude leased %+v after its cap freed, want the work retry", got)
		}
	})
	t.Run("required label has no agent", func(t *testing.T) {
		e := newEnv(t)
		opencode := e.agented("opencode", "opencode", "implement")
		e.agented("claude", "claude", "implement")
		p := e.work()
		p.Labels = []string{"git"}
		e.submit(p)
		g := e.lease(opencode, nil, []string{"git"})
		if g == nil {
			t.Fatal("the labelled opencode runner did not lease the work")
		}
		e.complete(g, workerPromptTooBig)
		if got := e.taskState(e.task); got != taskNeedsForeman {
			t.Errorf("task state = %s, want needs_foreman with no labelled agent left", got)
		}
		if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'work' AND status = 'queued'"); n != 0 {
			t.Errorf("queued work jobs = %d, want none", n)
		}
	})
}

func TestFixPromptTooBigGoesOnFreshWithSpecAndFeedback(t *testing.T) {
	e := newEnv(t)
	opencode := e.agented("opencode", "opencode", "implement")
	e.submit(e.work())
	e.complete(e.leaseAny(opencode), doneOnSession("task/1-1", passCheck, "hs-author-1"))
	reviewer := e.agented("reviewer", "reviewer", "implement", "review")
	findings := "the frobnicator is never initialized; the spec's second clause is unaddressed"
	e.complete(e.leaseAny(reviewer), Completion{Result: `{"verdict":"changes","findings":"` + findings + `"}`})
	fix := e.fixJob()
	fg := e.lease(opencode, []string{"opencode"}, nil)
	if fg == nil || fg.JobID != fix || fg.Mode != ModeSession {
		t.Fatalf("opencode leased %+v, want session fix %d", fg, fix)
	}
	claude := e.agented("claude", "claude", "implement")
	e.complete(fg, workerPromptTooBig)

	retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND status = 'queued'", e.task)
	if retry == 0 || retry == fix {
		t.Fatalf("queued fix retry = %d, want a new job", retry)
	}
	if got := e.str("SELECT mode || ':' || COALESCE(harness, '') || ':' || COALESCE(require_agent, 0) || ':' || round FROM jobs WHERE id = ?", retry); got != "fresh::0:" {
		t.Errorf("retry mode, harness, pin and round = %q, want fresh::0:", got)
	}
	wantPrompt := prompt.ComposeWorkerPrompt("the spec", "go test ./...", findings)
	if got := e.str("SELECT prompt FROM jobs WHERE id = ?", retry); got != wantPrompt {
		t.Errorf("fresh fix prompt = %q\nwant the spec and feedback\n%q", got, wantPrompt)
	}
	wantIn(t, e.str("SELECT prompt FROM jobs WHERE id = ?", retry), "the spec", findings)
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'fix' AND round = 'review_rounds'", e.task); n != 1 {
		t.Errorf("round-spending fix jobs = %d, want only the first", n)
	}
	if n := e.countEvents(evTaskOutOfRounds) + e.countEvents(evTaskRestarted) + e.countEvents(evTaskTierBumped) + e.countEvents(evTaskEffortBumped); n != 0 {
		t.Errorf("round, restart or tier events = %d, want none", n)
	}
	fresh := e.leaseAny(claude)
	if fresh == nil || fresh.JobID != retry || fresh.Mode != ModeFresh || fresh.ResumeSessionID != "" {
		t.Fatalf("claude leased %+v, want the fresh fix %d", fresh, retry)
	}

	e.complete(fresh, doneOnSession("task/1-2", passCheck, "hs-claude-1"))
	e.complete(e.lease(reviewer, []string{"reviewer"}, nil), Completion{Result: `{"verdict":"changes","findings":"` + findings + `"}`})
	later := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' ORDER BY id DESC LIMIT 1", e.task)
	if got := e.str("SELECT exclude_agents FROM jobs WHERE id = ?", later); got != "[]" {
		t.Errorf("later fix exclusions = %s, want a fresh set", got)
	}
}

func TestContinuedWorkPromptTooBigGoesOnFreshWithFullPrompt(t *testing.T) {
	e := newEnv(t)
	claude := e.claudeAgent("claude", "claude", "implement")
	res := e.continuePlan("answer")
	build := e.leaseAny(claude)
	if build == nil {
		t.Fatal("build was not leased")
	}
	c := doneOn(branchOf(build.TaskID), "")
	c.SessionID = "hs-build-1"
	e.complete(build, c)
	ship := res.Tasks[1].TaskID
	continued := e.shipJob(res)
	opencode := e.agented("opencode", "opencode", "implement")
	g := e.lease(claude, []string{"claude"}, nil)
	if g == nil || g.JobID != continued || g.Mode != ModeSession {
		t.Fatalf("claude leased %+v, want continued session job %d", g, continued)
	}
	e.complete(g, workerPromptTooBig)

	retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'work' AND status = 'queued'", ship)
	if retry == 0 || retry == continued {
		t.Fatalf("queued continued-work retry = %d, want a new job", retry)
	}
	if got := e.str("SELECT mode || ':' || COALESCE(harness, '') || ':' || COALESCE(require_agent, 0) FROM jobs WHERE id = ?", retry); got != "fresh::0" {
		t.Errorf("retry mode, harness and pin = %q, want fresh::0", got)
	}
	wantPrompt := prompt.ComposeWorkerPrompt("ship it", "", "")
	if got := e.str("SELECT prompt FROM jobs WHERE id = ?", retry); got != wantPrompt {
		t.Errorf("fresh continued-work prompt = %q\nwant the full fresh prompt\n%q", got, wantPrompt)
	}
	if got := e.str("SELECT prompt FROM jobs WHERE id = ?", retry); strings.Contains(got, "A new task follows in this session") || !strings.Contains(got, "ship it") {
		t.Errorf("fresh continued-work prompt has the wrong session wording or lacks the spec: %q", got)
	}
	fresh := e.leaseAny(opencode)
	if fresh == nil || fresh.JobID != retry || fresh.Mode != ModeFresh || fresh.ResumeSessionID != "" {
		t.Fatalf("opencode leased %+v, want fresh continued work %d", fresh, retry)
	}
}

func TestAnswerPromptTooBigKeepsAnswerFraming(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.parkAtNeedsHelp(author, "which API should the client call?")
	answer := "Use the REST API over the Unix socket."
	res, err := e.eng.Answer(e.ctx, e.project, e.task, answer)
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	original := e.str("SELECT prompt FROM jobs WHERE id = ?", res.JobID)
	g := e.authorLease(author)
	if g == nil || g.JobID != res.JobID || g.Mode != ModeSession {
		t.Fatalf("author leased %+v, want the answer's session job %d", g, res.JobID)
	}
	claude := e.agented("claude", "claude", "implement")
	e.complete(g, workerPromptTooBig)

	retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND status = 'queued'", e.task)
	if got := e.str("SELECT prompt FROM jobs WHERE id = ?", retry); got != original {
		t.Errorf("fresh answer prompt = %q\nwant the original answer prompt\n%q", got, original)
	}
	wantIn(t, e.str("SELECT prompt FROM jobs WHERE id = ?", retry), "Your question reached", "the foreman's answer", answer)
	fresh := e.leaseAny(claude)
	if fresh == nil || fresh.JobID != retry || fresh.Mode != ModeFresh || fresh.ResumeSessionID != "" {
		t.Fatalf("claude leased %+v, want the fresh answer job %d", fresh, retry)
	}
}

func TestConflictPromptTooBigKeepsInstructionsAndMergedHead(t *testing.T) {
	f := changesRound(t, nil)
	e := f.e
	f.fixDone("h2")
	f.approveReReview()
	e.landConflict(f.author)
	g := e.authorLease(f.author)
	if g == nil || g.Kind != KindFix || g.ConflictRef != "main" || g.Mode != ModeSession {
		t.Fatalf("author leased %+v, want the conflict round", g)
	}
	original := e.str("SELECT prompt FROM jobs WHERE id = ?", g.JobID)
	claude := e.agented("claude", "claude", "implement")
	e.complete(g, workerPromptTooBig)

	retry := e.int("SELECT id FROM jobs WHERE task_id = ? AND kind = 'fix' AND status = 'queued'", e.task)
	if got := e.str("SELECT prompt FROM jobs WHERE id = ?", retry); got != original {
		t.Errorf("fresh conflict prompt = %q\nwant the original conflict prompt\n%q", got, original)
	}
	wantIn(t, e.str("SELECT prompt FROM jobs WHERE id = ?", retry),
		"that merge is already in progress", "do not start\nanother merge", "resolve every one of them", "Leave the\nmerge's commit to the runner")
	if got := e.str("SELECT COALESCE(round, '') || ':' || COALESCE(conflict_ref, '') FROM jobs WHERE id = ?", retry); got != ":main" {
		t.Errorf("retry round and conflict ref = %q, want :main", got)
	}
	if n := e.conflictRounds(e.task); n != 1 {
		t.Errorf("conflict rounds = %d, want only the original round", n)
	}
	fresh := e.leaseAny(claude)
	if fresh == nil || fresh.JobID != retry || fresh.Mode != ModeFresh || fresh.ConflictRef != "main" {
		t.Fatalf("claude leased %+v, want the fresh conflict retry %d", fresh, retry)
	}
	e.complete(fresh, Completion{
		Result:      `{"status":"done","summary":"resolved the merge","branch":"task/1-1","head":"h3","merged_head":"m1","merge_conflicts":["a.go"]}`,
		CheckResult: passCheck,
		SessionID:   "hs-claude-1",
	})
	j := f.secondReview()
	if j.Mode != ModeSession {
		t.Fatalf("review after the conflict retry mode = %s, want the resumed re-review", j.Mode)
	}
	wantMergeLine(t, j, true)
	rr := f.reviewerLease()
	if rr == nil || rr.JobID != j.ID || rr.ReviewSince != "m1" {
		t.Fatalf("re-review grant = %+v, want since the merged head m1", rr)
	}
}
