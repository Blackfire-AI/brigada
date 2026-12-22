package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// refusedSetting is the runner's completion of a job whose adapter refused
// a setting of the user's before the CLI started: longer than any bound a
// model's reason has.
var refusedSetting = Completion{
	Error:     "unusable setting OPENCODE_CONFIG_CONTENT: not valid JSON: " + strings.Repeat("a long explanation ", 30) + "and its end",
	ErrorKind: "setting",
}

// settingReasonOf is the whole reason of the agent refusedSetting breaks.
func settingReasonOf(pair string) string {
	return refusedSetting.Error + "; fix it, then `brigada agents reset " + pair + "`"
}

// wantSettingBroken checks that the agent is broken for the setting, with
// no probe scheduled.
func wantSettingBroken(e *env, agent int64, pair string) {
	e.t.Helper()
	if h, why, cooling := e.agentState(agent); h != "broken" || why != settingReasonOf(pair) || cooling != "" {
		e.t.Errorf("agent = %s (%q), cooling %q\nwant broken (%q)", h, why, cooling, settingReasonOf(pair))
	}
	if at, _ := e.agentProbe(agent); at != "" {
		e.t.Errorf("probe_at = %q, want none scheduled", at)
	}
	if n := e.int("SELECT COUNT(*) FROM class_cooldown"); n != 0 {
		e.t.Errorf("class cooldowns = %d, want none", n)
	}
}

// TestRefusedSettingMovesTheWork: the first refusal breaks the agent and
// the task's one automatic restart takes the work to another, as after a
// rejected model.
func TestRefusedSettingMovesTheWork(t *testing.T) {
	spent := map[string]string{}
	for kind, c := range map[string]Completion{"setting": refusedSetting, "model": {Error: "model x not found", ErrorKind: "model"}} {
		e := newEnv(t)
		opencode := e.agented("opencode", "opencode", "implement")
		claude := e.agented("claude", "claude", "implement")
		e.submit(e.work())
		e.complete(e.leaseAny(opencode), c)
		if kind == "setting" {
			wantSettingBroken(e, e.agentOf(opencode), "opencode/opencode-1")
		}
		if g := e.leaseAny(claude); g == nil || g.Kind != KindWork || g.TaskID != e.task {
			t.Fatalf("%s: the other agent leased %+v, want the task's work", kind, g)
		}
		spent[kind] = e.str(`SELECT group_concat(kind || ' ' || status || ' restart=' || restart || ' retry=' || retry || ' round=' || COALESCE(round, ''), '; ') FROM jobs`)
	}
	if spent["setting"] != spent["model"] {
		t.Errorf("spent on a refused setting: %s\non a rejected model: %s", spent["setting"], spent["model"])
	}
}

// TestRefusedSettingMovesTheFixRound: a fix round refused on the author's
// agent goes on at another and spends no round of its own.
func TestRefusedSettingMovesTheFixRound(t *testing.T) {
	e := newEnv(t)
	opencode := e.agented("opencode", "opencode", "implement")
	e.submit(e.work())
	e.complete(e.leaseAny(opencode), doneOnSession("task/1-1", passCheck, "hs-author-1"))
	reviewer := e.agented("reviewer", "reviewer", "review")
	e.complete(e.leaseAny(reviewer), Completion{Result: `{"verdict":"changes","findings":"the frobnicator is never initialized anywhere"}`})
	fix := e.fixJob()
	claude := e.agented("claude", "claude", "implement")
	e.complete(e.lease(opencode, []string{"opencode"}, nil), refusedSetting)
	wantSettingBroken(e, e.agentOf(opencode), "opencode/opencode-1")
	e.elapse(time.Minute)
	if g := e.leaseAny(claude); g == nil || g.Kind != KindFix || g.JobID == fix {
		t.Fatalf("the other agent leased %+v, want the fix round's retry", g)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE kind = 'fix' AND round = 'review_rounds'"); n != 1 {
		t.Errorf("round-spending fix jobs = %d, want the first alone", n)
	}
}

// TestRefusedSettingMovesTheReview: the review is asked again of another
// reviewer, and the refusal is neither counted nor listed among the
// cycle's answers.
func TestRefusedSettingMovesTheReview(t *testing.T) {
	e, rev := reviewStack(t)
	e.complete(e.leaseAny(rev[0]), refusedSetting)
	wantSettingBroken(e, e.agentOf(rev[0]), "first/b-1")
	if p, ok := e.eventPayloadOf(evReviewRetry); !ok || p.Reason != "reviewer unavailable (setting): first/b-1; requeued" {
		t.Errorf("review_retry = %+v (%t), want the unavailable reviewer", p, ok)
	}
	rev = [3]int64{rev[1], rev[2], e.agented("fourth", "e", "review")}
	for i, r := range rev {
		g := e.leaseAny(r)
		if g == nil || g.Kind != KindReview {
			t.Fatalf("reviewer %d leased %+v, want the review", i, g)
		}
		if i < 2 && e.spentRetry(g.JobID) {
			t.Errorf("review %d counts the refused one toward the bound", i+1)
		}
		e.complete(g, Completion{Result: "{}"})
	}
	p, ok := e.eventPayloadOf(evReviewNoVerdict)
	if !ok || strings.Contains(p.Reason, "OPENCODE_CONFIG_CONTENT") || !strings.Contains(p.Reason, "fourth/e-1: no verdict") {
		t.Errorf("parked review = %+v (%t), want the three that answered and not the refused one", p, ok)
	}
}

// TestRefusedSettingMovesThePlanReview: the plan's review goes to another
// reviewer at once and no event speaks of an outage.
func TestRefusedSettingMovesThePlanReview(t *testing.T) {
	e := newPlanReviewEnv(t)
	e.offerForeman(e.runner1)
	e.offerReviewer()
	e.offerSecondReviewer()
	e.createPlan(nTasks(2))
	g := e.lease(e.runner2, nil, nil)
	first := e.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID)
	e.complete(g, refusedSetting)
	wantSettingBroken(e, first, e.str("SELECT harness || '/' || model FROM agents WHERE id = ?", first))
	g = e.lease(e.runner2, nil, nil)
	if g == nil || g.Kind != KindPlanReview || e.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID) == first {
		t.Fatalf("lease = %+v, want the plan review on the other reviewer", g)
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE payload LIKE '%outage%' OR payload LIKE '%infra%'"); n != 0 {
		t.Errorf("events that speak of an outage = %d, want none", n)
	}
}

// TestRefusedSettingBreaksTheTurnsAgent: a foreman turn has no second
// agent; its agent is broken at once and nothing is retried on it until the
// reset.
func TestRefusedSettingBreaksTheTurnsAgent(t *testing.T) {
	t.Run("foreman", func(t *testing.T) {
		e := newEnv(t)
		e.offerForeman(e.runner1)
		wantSettingBroken(e, failTurns(e, refusedSetting), "claude/sonnet")
	})
}

// TestRefusedSettingEndsWithTheResetAlone: neither a passing probe nor the
// runner's return heals the agent; the command the reason prints does, for
// a model whose name holds slashes too.
func TestRefusedSettingEndsWithTheResetAlone(t *testing.T) {
	for _, model := range []string{"sonnet", "opencode-go/glm-5.3"} {
		t.Run(model, func(t *testing.T) {
			e := newEnv(t)
			agent := e.addAgent(e.runner1, "opencode", model, "work")
			pair := "opencode/" + model
			e.runPinned(e.runner1, "opencode", refusedSetting)
			wantSettingBroken(e, agent, pair)

			e.clock.Advance(time.Hour)
			e.mustSweep()
			if got := e.dueProbes(e.runner1); len(got) != 0 {
				t.Errorf("due probes = %v, want none", got)
			}
			if err := e.eng.ReportProbe(e.ctx, e.runner1, agent, true); err != nil {
				t.Fatal(err)
			}
			e.leaseAny(e.runner1)
			wantSettingBroken(e, agent, pair)

			st, err := e.eng.Status(e.ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			var reason string
			for _, it := range st.NeedsYou {
				if it.Kind == "agent" && it.ID == agent {
					reason = it.Reason
				}
			}
			if reason != settingReasonOf(pair) {
				t.Fatalf("needs-you reason = %q\nwant %q", reason, settingReasonOf(pair))
			}
			_, command, _ := strings.Cut(reason, "`brigada agents reset ")
			harness, printed, _ := strings.Cut(strings.TrimSuffix(command, "`"), "/")
			if n, err := e.eng.ResetAgents(e.ctx, harness, printed); err != nil || n != 1 {
				t.Fatalf("reset %s/%s = %d, %v, want 1", harness, printed, n, err)
			}
			if h, why, _ := e.agentState(agent); h != "ready" || why != "" {
				t.Errorf("agent after the reset = %s (%q), want ready", h, why)
			}
		})
	}
}

// TestRefusedSettingReasonIsOneLine: line breaks in the text do not break
// the status line, through the flow and through settingReason itself,
// whose answer for a setting of the user's is the legacy string exactly,
// "fix it" included.
func TestRefusedSettingReasonIsOneLine(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "opencode", "m", "work")
	e.runPinned(e.runner1, "opencode", Completion{Error: "unusable setting X:\n  line two", ErrorKind: "setting"})
	if _, why, _ := e.agentState(agent); why != fmt.Sprintf("unusable setting X: line two; fix it, then `brigada agents reset %s`", "opencode/m") {
		t.Errorf("reason = %q", why)
	}
	if got, want := settingReason("unusable setting X:\n  line two", "opencode", "m"), "unusable setting X: line two; fix it, then `brigada agents reset opencode/m`"; got != want {
		t.Errorf("settingReason = %q\nwant %q", got, want)
	}
}

// refusedHarness is the runner's completion of a job the dsh adapter
// refused: the Error of its adapter.SettingError{Var: "harness=dsh"}, and
// Error() is "unusable setting " + Var + ": " + Text. The text and the
// ending below are the same literals internal/notify's loop_test.go holds;
// neither package imports the other for them.
var refusedHarness = Completion{
	Error:     "unusable setting harness=dsh: run this agent on another harness (claude, codex, kimi, opencode or qwen-code); brigada refuses every dsh job until a verified isolation mechanism exists, because it cannot isolate the dsh CLI from the user's own dsh configuration and an unisolated job never runs",
	ErrorKind: "setting",
}

// harnessRefusalEnd is how the reason of an agent refused as a whole
// harness ends, after the adapter's text: nothing to fix, and the reset
// command last.
func harnessRefusalEnd(pair string) string {
	return "; the agent stays out of rotation until brigada can isolate this harness; once one exists, bring it back with `brigada agents reset " + pair + "`"
}

// wantHarnessRefused checks that the agent is broken for the refused
// harness with exactly want as its reason, and that no probe is scheduled.
func wantHarnessRefused(e *env, agent int64, want string) {
	e.t.Helper()
	if h, why, cooling := e.agentState(agent); h != "broken" || why != want || cooling != "" {
		e.t.Errorf("agent = %s (%q), cooling %q\nwant broken (%q)", h, why, cooling, want)
	}
	if at, _ := e.agentProbe(agent); at != "" {
		e.t.Errorf("probe_at = %q, want none scheduled", at)
	}
	if n := e.int("SELECT COUNT(*) FROM class_cooldown"); n != 0 {
		e.t.Errorf("class cooldowns = %d, want none", n)
	}
}

// TestRefusedSettingOfAWholeHarnessHasNothingToFix: the reason of a
// harness brigada refuses whole is the adapter's text, the way back first,
// then the ending that says the agent stays out until brigada can isolate
// the harness: "fix it" nowhere, and the reset command the last thing.
func TestRefusedSettingOfAWholeHarnessHasNothingToFix(t *testing.T) {
	got := settingReason(refusedHarness.Error, "dsh", "deepseek-flash")
	want := refusedHarness.Error + harnessRefusalEnd("dsh/deepseek-flash")
	if got != want {
		t.Fatalf("settingReason = %q\nwant %q", got, want)
	}
	if !strings.HasPrefix(got, "unusable setting harness=dsh: run this agent on another harness") {
		t.Errorf("reason = %q\nwant the adapter's way back first", got)
	}
	if strings.Contains(got, "fix it") || !strings.HasSuffix(got, "`brigada agents reset dsh/deepseek-flash`") {
		t.Errorf("reason = %q\nwant no \"fix it\" and the reset command last", got)
	}
	// A line break in the adapter's text is folded, as for any setting.
	if got, want := settingReason("unusable setting harness=dsh:\n  run this agent on another harness", "dsh", "deepseek-flash"),
		"unusable setting harness=dsh: run this agent on another harness"+harnessRefusalEnd("dsh/deepseek-flash"); got != want {
		t.Errorf("settingReason of a two-line text = %q\nwant %q", got, want)
	}
}

// TestRefusedSettingOfAWholeHarnessEndsWithTheResetAlone: neither a
// passing probe nor the runner's return heals an agent refused as a whole
// harness; its needs-you entry shows the reason whole, and the reset
// command the reason prints brings it back.
func TestRefusedSettingOfAWholeHarnessEndsWithTheResetAlone(t *testing.T) {
	e := newEnv(t)
	agent := e.addAgent(e.runner1, "dsh", "deepseek-flash", "work")
	// deepseek-flash is a light model and the fixture's task is standard
	// tier; the override lets the dsh agent take the job at all.
	e.eng.cfg.Caps.Tier = map[string]string{"dsh/deepseek-flash": "standard"}
	want := refusedHarness.Error + harnessRefusalEnd("dsh/deepseek-flash")
	e.runPinned(e.runner1, "dsh", refusedHarness)
	wantHarnessRefused(e, agent, want)

	e.clock.Advance(time.Hour)
	e.mustSweep()
	if got := e.dueProbes(e.runner1); len(got) != 0 {
		t.Errorf("due probes = %v, want none", got)
	}
	if err := e.eng.ReportProbe(e.ctx, e.runner1, agent, true); err != nil {
		t.Fatal(err)
	}
	e.leaseAny(e.runner1)
	wantHarnessRefused(e, agent, want)

	st, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var reason string
	for _, it := range st.NeedsYou {
		if it.Kind == "agent" && it.ID == agent {
			reason = it.Reason
		}
	}
	if reason != want {
		t.Fatalf("needs-you reason = %q\nwant %q", reason, want)
	}
	_, command, _ := strings.Cut(reason, "`brigada agents reset ")
	harness, printed, _ := strings.Cut(strings.TrimSuffix(command, "`"), "/")
	if n, err := e.eng.ResetAgents(e.ctx, harness, printed); err != nil || n != 1 {
		t.Fatalf("reset %s/%s = %d, %v, want 1", harness, printed, n, err)
	}
	if h, why, _ := e.agentState(agent); h != "ready" || why != "" {
		t.Errorf("agent after the reset = %s (%q), want ready", h, why)
	}
}
