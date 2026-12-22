package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// A review whose prompt is too big for its agent's CLI (§7): asked again
// at once of another agent, outside the bound of three, charged to
// nobody, and with no agent left the foreman's at once.

// sizeEnv is a queued review, of a change or of a plan, with one runner
// per reviewer.
type sizeEnv struct {
	*env
	kind      Kind
	plan      int64
	reviewers map[string]int64
}

// eachReviewKind runs fn on a queued code review and on a queued plan
// review, with one reviewer of a family of its own per name.
func eachReviewKind(t *testing.T, names []string, fn func(t *testing.T, e *sizeEnv)) {
	t.Helper()
	for _, kind := range []Kind{KindReview, KindPlanReview} {
		t.Run(string(kind), func(t *testing.T) {
			e := &sizeEnv{env: newPlanReviewEnv(t), kind: kind, reviewers: map[string]int64{}}
			e.offerForeman(e.runner1)
			author := e.agented("author", "author-family", "implement")
			for _, name := range names {
				e.reviewers[name] = e.agented(name, name+"-family", "review")
			}
			if kind == KindReview {
				e.runToReview(author)
			} else {
				e.plan = e.createPlan(nTasks(2)).PlanID
			}
			fn(t, e)
		})
	}
}

// answer leases the review to the named reviewer, with no clock moved,
// and completes it.
func (e *sizeEnv) answer(name string, c Completion) {
	e.t.Helper()
	g := e.leaseAny(e.reviewers[name])
	if g == nil || g.Kind != e.kind {
		e.t.Fatalf("%s leased %+v, want the %s", name, g, e.kind)
	}
	if ans := e.complete(g, c); ans != AnsOK {
		e.t.Fatalf("complete the review of %s: %s", name, ans)
	}
}

// queued counts the reviews waiting for a runner.
func (e *sizeEnv) queued() int64 {
	e.t.Helper()
	return e.int("SELECT COUNT(*) FROM jobs WHERE kind = ? AND status = 'queued'", string(e.kind))
}

// state is the state of the task or plan under review.
func (e *sizeEnv) state() string {
	e.t.Helper()
	if e.kind == KindPlanReview {
		return e.str("SELECT state FROM plans WHERE id = ?", e.plan)
	}
	return e.str("SELECT state FROM tasks WHERE id = ?", e.task)
}

// parkText is what the foreman is told, checked to be in its turn's
// prompt too; it fails when nothing was parked.
func (e *sizeEnv) parkText() string {
	e.t.Helper()
	kind, parked := evReviewNoVerdict, e.state() == taskNeedsForeman
	if e.kind == KindPlanReview {
		kind, parked = evPlanReviewed, e.str("SELECT review_verdict FROM plans WHERE id = ?", e.plan) == planReviewNoRun
	}
	p, ok := e.eventPayloadOf(kind)
	if !ok || !parked || e.queued() != 0 {
		e.t.Fatalf("event %+v (%t), parked %t, %d reviews queued; want the park and no review", p, ok, parked, e.queued())
	}
	if wake := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1"); !strings.Contains(wake, p.Reason) {
		e.t.Errorf("the foreman's turn lacks the park's text %q:\n%s", p.Reason, wake)
	}
	return p.Reason
}

// wantIn checks that text holds every part.
func wantIn(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("text = %q\nwant %q in it", text, part)
		}
	}
}

var (
	goodReview = Completion{Result: `{"verdict":"approve","findings":"` + substantiveFindings + `"}`}
	noVerdict  = Completion{Result: "{}"}
)

func TestReviewRefusedForSizeGoesToAnotherAgentAtOnce(t *testing.T) {
	eachReviewKind(t, []string{"kimi", "claude"}, func(t *testing.T, e *sizeEnv) {
		kimi := e.agentOf(e.reviewers["kimi"])
		e.answer("kimi", promptTooBig)
		if got, want := e.str("SELECT exclude_agents || COALESCE(not_before, '') FROM jobs WHERE kind = ? AND status = 'queued'", string(e.kind)), fmt.Sprintf("[%d]", kimi); got != want {
			t.Errorf("exclude_agents and not_before of the retry = %q, want %q and no wait", got, want)
		}
		if g := e.leaseAny(e.reviewers["kimi"]); g != nil {
			t.Fatalf("the refused agent leased %+v", g)
		}
		e.answer("claude", goodReview)
		if got := e.state(); got != taskDone && got != "active" {
			t.Errorf("state after the approve = %s, want it over", got)
		}
		assertHealthy(e.env, kimi, "a refusal for size")
		if n := e.int("SELECT COUNT(*) FROM events WHERE payload LIKE '%outage%' OR payload LIKE '%infra%'"); n != 0 {
			t.Errorf("events that speak of an outage = %d, want none", n)
		}
	})
}

func TestRefusalsForSizeDoNotUseUpTheBoundOfAgents(t *testing.T) {
	eachReviewKind(t, []string{"kimi", "opencode", "qwen", "claude", "codex", "dsh", "spare"}, func(t *testing.T, e *sizeEnv) {
		for _, name := range []string{"kimi", "opencode", "qwen"} {
			e.answer(name, promptTooBig)
			if e.queued() != 1 {
				t.Fatalf("after the refusal on %s no review is queued, state %s", name, e.state())
			}
		}
		// Three answers without a verdict are the bound, as ever.
		for _, name := range []string{"claude", "codex"} {
			e.answer(name, noVerdict)
			if e.queued() != 1 {
				t.Fatalf("after %s gave no verdict no review is queued, state %s", name, e.state())
			}
		}
		e.answer("dsh", noVerdict)
		text := e.parkText()
		t.Logf("park: %s", text)
		wantIn(t, text, "refused for its size on kimi/kimi-family-1, opencode/opencode-family-1, qwen/qwen-family-1;", "140,001 bytes", "131,072",
			"claude/claude-family-1", "codex/codex-family-1", "dsh/dsh-family-1")
		if e.kind == KindReview {
			wantIn(t, text, "its review retry is spent", "\ndsh/dsh-family-1: no verdict", "or review.family)")
			if strings.Contains(text, "\nkimi/") {
				t.Errorf("text = %q lists a refusal for size as a bad answer", text)
			}
		}
	})
}

// TestFailureBetweenRefusalsKeepsItsCount: the kinds are told apart by
// each agent's own job, whatever the order.
func TestFailureBetweenRefusalsKeepsItsCount(t *testing.T) {
	eachReviewKind(t, []string{"claude", "kimi", "codex", "qwen", "dsh", "spare"}, func(t *testing.T, e *sizeEnv) {
		e.answer("claude", noVerdict)
		e.answer("kimi", promptTooBig)
		e.answer("codex", noVerdict)
		e.answer("qwen", promptTooBig)
		if e.queued() != 1 {
			t.Fatalf("no review queued after two answers without a verdict, state %s", e.state())
		}
		e.answer("dsh", noVerdict)
		e.parkText()
	})
}

func TestRefusalForSizeWithNoAgentLeftGoesToTheForemanAtOnce(t *testing.T) {
	for _, names := range [][]string{{"kimi"}, {"kimi", "opencode", "qwen", "pi"}} {
		t.Run(fmt.Sprintf("%d tried", len(names)), func(t *testing.T) {
			eachReviewKind(t, names, func(t *testing.T, e *sizeEnv) {
				for _, name := range names {
					e.answer(name, promptTooBig)
				}
				text := e.parkText()
				t.Logf("park: %s", text)
				wantIn(t, text, "no other agent can take the retry", "140,001 bytes", "131,072")
				for _, name := range names {
					wantIn(t, text, name+"/"+name+"-family-1")
				}
				if strings.Contains(text, "spent") || strings.Contains(text, "gave no verdict either") {
					t.Errorf("text = %q speaks of a spent retry", text)
				}
				// The way out still stands at the end.
				if e.kind == KindReview {
					wantIn(t, text, "or review.family)")
				} else {
					wantIn(t, text, "lets the plan proceed")
				}
			})
		})
	}
}

// TestRefusalForSizeAfterABadAnswerNamesBothAgents: with no agent left
// the foreman reads of every agent tried.
func TestRefusalForSizeAfterABadAnswerNamesBothAgents(t *testing.T) {
	for _, order := range [][]string{{"claude", "kimi"}, {"kimi", "claude"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			eachReviewKind(t, order, func(t *testing.T, e *sizeEnv) {
				for _, name := range order {
					if name == "kimi" {
						e.answer(name, promptTooBig)
					} else {
						e.answer(name, noVerdict)
					}
				}
				wantIn(t, e.parkText(), "refused for its size on kimi/kimi-family-1;", "claude/claude-family-1", "140,001 bytes", "131,072", "no other agent can take the retry")
			})
		})
	}
}

func TestRefusalForSizeWaitsForACoolingReviewer(t *testing.T) {
	eachReviewKind(t, []string{"kimi", "claude"}, func(t *testing.T, e *sizeEnv) {
		e.coolUntil(e.agentOf(e.reviewers["claude"]), 30*time.Minute)
		e.answer("kimi", promptTooBig)
		e.mustSweep()
		if g := e.leaseAny(e.reviewers["claude"]); g != nil || e.queued() != 1 {
			t.Fatalf("leased %+v, %d reviews queued; want the review waiting", g, e.queued())
		}
		if n := e.countEvents(evReviewNoVerdict) + e.countEvents(evPlanReviewed); n != 0 {
			t.Errorf("events that end the review = %d, want none", n)
		}
		e.clock.Advance(31 * time.Minute)
		e.answer("claude", goodReview)
	})
}

// TestRefusalForSizeKeepsTheFamilyRule: the author's family takes the
// review when no other is left under prefer, and never under require.
func TestRefusalForSizeKeepsTheFamilyRule(t *testing.T) {
	for _, rule := range []string{ReviewFamilyPrefer, ReviewFamilyRequire} {
		t.Run(rule, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) { c.Review.Family = rule })
			author := e.agented("author", "anthropic", "implement")
			sibling := e.agented("sibling", "anthropic", "review")
			kimi := e.agented("kimi", "moonshot", "review")
			e.runToReview(author)
			if g := e.leaseAny(sibling); g != nil {
				t.Fatalf("the author's family leased %+v before the other was tried", g)
			}
			e.complete(e.leaseAny(kimi), promptTooBig)
			g := e.leaseAny(sibling)
			if rule == ReviewFamilyPrefer {
				if g == nil || g.Kind != KindReview {
					t.Fatalf("the author's family leased %+v, want the retry", g)
				}
				return
			}
			p, ok := e.eventPayloadOf(evReviewNoVerdict)
			if g != nil || !ok {
				t.Fatalf("leased %+v, park %t; want the park", g, ok)
			}
			wantIn(t, p.Reason, "no other agent of another family can take the retry", "140,001 bytes")
		})
	}
}

// TestReReviewRefusedForSizeGoesOnFresh: a re-review in its reviewer's
// session goes on as a fresh review of another agent.
func TestReReviewRefusedForSizeGoesOnFresh(t *testing.T) {
	f := changesRound(t, nil)
	e := f.e
	other := e.agented("other", "moonshot", "review")
	f.fixDone("h2")
	attempts, _ := e.outcomeOf(e.agentOf(f.reviewer), "review")
	g := f.reviewerLease()
	if g == nil || g.Mode != ModeSession {
		t.Fatalf("leased %+v, want the re-review in its session", g)
	}
	if ans := e.complete(g, promptTooBig); ans != AnsOK {
		t.Fatal(ans)
	}
	again := f.secondReview()
	if again.ID == g.JobID || again.Mode != ModeFresh || again.RequireAgent != 0 || !slices.Equal(again.ExcludeAgents, []int64{e.agentOf(f.reviewer)}) {
		t.Fatalf("retry = job %d %s/%d/%v, want a fresh one, unpinned, off the refused reviewer", again.ID, again.Mode, again.RequireAgent, again.ExcludeAgents)
	}
	if strings.Contains(again.Prompt, "re-review") || !strings.Contains(again.Prompt, "<task-spec>") {
		t.Errorf("the retry's prompt is not the full review's:\n%.200s", again.Prompt)
	}
	if after, _ := e.outcomeOf(e.agentOf(f.reviewer), "review"); after != attempts {
		t.Errorf("review attempts of the refused reviewer = %d, want %d as before", after, attempts)
	}
	if rg := e.leaseAny(other); rg == nil || rg.JobID != again.ID || rg.ResumeSessionID != "" {
		t.Errorf("leased %+v, want the fresh review", rg)
	}
}

// TestAgentlessRefusalsForSizeStayBounded: a run with no agent excludes
// nobody, so its refusals count, or the same question would go round
// without end.
func TestAgentlessRefusalsForSizeStayBounded(t *testing.T) {
	e := newEnv(t)
	// A reviewer that only cools: the retries are possible, not parked.
	e.coolUntil(e.agentOf(e.agented("cooling", "google", "review")), time.Hour)
	e.runToReview(e.runner1)
	for i := 1; i <= maxStageAgents; i++ {
		g := e.leaseAny(e.runner2)
		if g == nil || g.Kind != KindReview {
			t.Fatalf("lease %d = %+v, want the review", i, g)
		}
		e.complete(g, promptTooBig)
	}
	if got := e.str("SELECT state FROM tasks WHERE id = ?", e.task); got != taskNeedsForeman {
		t.Errorf("task state after %d refusals with no agent = %s, want %s", maxStageAgents, got, taskNeedsForeman)
	}
}

// TestRefusalForSizeIsNotChargedOnTheReviewClass: two refusals in a row
// leave the outcome record and the class cooldown alone, for a code
// review, a plan review and a review without a task; two reviews
// without a verdict then charge both.
func TestRefusalForSizeIsNotChargedOnTheReviewClass(t *testing.T) {
	for _, kind := range []string{"code review", "plan review", "review without a task"} {
		t.Run(kind, func(t *testing.T) {
			e := newPlanReviewEnv(t)
			e.offerForeman(e.runner1)
			author := e.agented("author", "anthropic", "implement")
			reviewer := e.agented("kimi", "moonshot", "review")
			agent := e.agentOf(reviewer)
			branch := ""
			if kind == "review without a task" {
				branch = e.authored(author)
			}
			review := func(c Completion) {
				t.Helper()
				switch kind {
				case "code review":
					e.task = e.addTask("{}")
					e.runToReview(author)
				case "plan review":
					e.createPlan(nTasks(2))
				default:
					if _, err := e.reviewBranch(branch); err != nil {
						t.Fatal(err)
					}
				}
				g := e.leaseAny(reviewer)
				if g == nil {
					t.Fatal("the review was not leased")
				}
				if ans := e.complete(g, c); ans != AnsOK {
					t.Fatal(ans)
				}
			}
			review(promptTooBig)
			review(promptTooBig)
			if n := e.int("SELECT COUNT(*) FROM outcomes WHERE agent_id = ?", agent); n != 0 {
				t.Errorf("outcome rows after two refusals for size = %d, want none", n)
			}
			if n := e.int("SELECT COUNT(*) FROM class_cooldown WHERE agent_id = ?", agent); n != 0 {
				t.Errorf("class cooldown rows after two refusals for size = %d, want none", n)
			}
			if kind == "review without a task" {
				if p, ok := e.eventPayloadOf(evReviewVerdict); !ok || p.Status != "no_verdict" || !strings.Contains(p.Reason, "140,001 bytes") {
					t.Errorf("review_verdict = %+v (%t), want no verdict with the error", p, ok)
				}
			}
			e.exec("DELETE FROM outcomes")
			e.exec("DELETE FROM class_cooldown")
			review(noVerdict)
			review(noVerdict)
			if attempts, ok := e.outcomeOf(agent, "review"); attempts != 2 || ok != 0 {
				t.Errorf("outcome after two reviews without a verdict = %d/%d, want 2/0", attempts, ok)
			}
			if streak, until, _ := e.classCooldownOf(agent, "review"); streak != 2 || until == "" {
				t.Errorf("class cooldown after two reviews without a verdict = %d until %q, want 2 and a wait", streak, until)
			}
		})
	}
}
