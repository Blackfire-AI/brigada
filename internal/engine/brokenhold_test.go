package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// The hold of a foreman's turn whose agents are all broken (§8.1).

type wakeEnv struct {
	*env
	foreman bool
	agent   int64 // the one claude/sonnet agent, on runner1
}

// foremanWake runs the test for a foreman with one agent of its pair.
func foremanWake(t *testing.T, name string, test func(w *wakeEnv)) {
	t.Run(strings.TrimPrefix(name+"/foreman", "/"), func(t *testing.T) {
		t.Parallel()
		w := &wakeEnv{env: newEnv(t), foreman: true}
		w.addAgent(w.runner1, "claude", "sonnet", "work")
		w.agent = w.int("SELECT id FROM agents")
		test(w)
	})
}

// send gives the foreman a user message.
func (w *wakeEnv) send(text string) {
	w.t.Helper()
	if _, err := w.eng.AskForeman(w.ctx, effortRepo, text, "phone"); err != nil {
		w.t.Fatalf("ask the foreman: %v", err)
	}
}

func (w *wakeEnv) key() string {
	return fmt.Sprintf("foreman:%d", w.project)
}

// queued is the one queued turn, 0 when there is none.
func (w *wakeEnv) queued() int64 {
	w.t.Helper()
	return w.int("SELECT COALESCE((SELECT id FROM jobs WHERE key = ? AND status = 'queued'), 0)", w.key())
}

func (w *wakeEnv) inboxSQL() string {
	return "foreman_inbox WHERE project_id = " + fmt.Sprint(w.project)
}

func (w *wakeEnv) attempts() int64 {
	w.t.Helper()
	return w.int("SELECT COALESCE(MAX(attempts), 0) FROM " + w.inboxSQL())
}

// events counts a kind's events of every scope.
func (w *wakeEnv) events(kind string) int64 {
	w.t.Helper()
	return w.int("SELECT COUNT(*) FROM events WHERE kind = ?", kind)
}

func (w *wakeEnv) stalls() int64 {
	w.t.Helper()
	return w.events(evForemanWakeStalled)
}

// poll is one round of a live runner: its lease poll, then the probes
// due on it, each reported with the outcome given.
func (w *wakeEnv) poll(runner int64, probe bool) *LeaseGrant {
	w.t.Helper()
	g := w.lease(runner, []string{"claude"}, nil)
	for _, p := range w.dueProbes(runner) {
		if err := w.eng.ReportProbe(w.ctx, runner, p.AgentID, probe); err != nil {
			w.t.Fatalf("report a probe: %v", err)
		}
	}
	return g
}

// polling steps the clock by d in the small steps of elapse while
// runner1 polls at each one; its probes fail and nothing is leased.
func (w *wakeEnv) polling(d time.Duration) {
	w.t.Helper()
	for ; d > 0; d -= w.eng.cfg.SweepInterval {
		w.clock.Advance(w.eng.cfg.SweepInterval)
		if g := w.poll(w.runner1, false); g != nil {
			w.t.Fatalf("runner 1 leased job %d with its agent broken", g.JobID)
		}
	}
}

// take polls until the turn is leased, past a retry's delay.
func (w *wakeEnv) take(runner int64) *LeaseGrant {
	w.t.Helper()
	for i := 0; i < 10; i++ {
		if g := w.poll(runner, false); g != nil {
			return g
		}
		w.clock.Advance(w.eng.cfg.SweepInterval)
	}
	w.t.Fatal("the turn was not leased")
	return nil
}

// breakAgent fails turns with c until the agent is broken.
func (w *wakeEnv) breakAgent(c Completion, turns int) {
	w.t.Helper()
	for i := 0; i < turns; i++ {
		w.complete(w.take(w.runner1), c)
	}
	if health, _, _ := w.agentState(w.agent); health != quotaBroken {
		w.t.Fatalf("agent health after %d failed turns = %q, want broken", turns, health)
	}
}

func (w *wakeEnv) wantHeld(when string, turn int64, layer string) {
	w.t.Helper()
	if got := w.queued(); got != turn || turn == 0 {
		w.t.Fatalf("%s: queued turn = %d, want %d", when, got, turn)
	}
	if got := w.heldLayer(turn); got != layer {
		w.t.Fatalf("%s: hold = %q, want %q", when, got, layer)
	}
	if n := w.stalls(); n != 0 {
		w.t.Fatalf("%s: stall events = %d, want none", when, n)
	}
	if n := w.events(evEngineSuspended); n != 0 {
		w.t.Fatalf("%s: the clock jumped: %d engine_suspended events", when, n)
	}
}

// wantTaken checks that the grant is the waiting turn and that it
// carries each text once, in its prompt and in the inbox.
func (w *wakeEnv) wantTaken(g *LeaseGrant, turn int64, texts ...string) {
	w.t.Helper()
	if g.JobID != turn {
		w.t.Fatalf("leased job %d, want the waiting turn %d", g.JobID, turn)
	}
	prompt := w.str("SELECT prompt FROM jobs WHERE id = ?", turn)
	for _, text := range texts {
		if n := strings.Count(prompt, text); n != 1 {
			w.t.Errorf("the prompt carries %q %d times, want once:\n%s", text, n, prompt)
		}
	}
	if n := w.int("SELECT COUNT(*) FROM "+w.inboxSQL()+" AND state = ? AND job_id = ?", inboxDelivered, turn); n != int64(len(texts)) {
		w.t.Errorf("inbox rows delivered to the turn = %d, want %d", n, len(texts))
	}
	w.complete(g, Completion{Result: "done"})
	if got := w.queued(); got != 0 || w.stalls() != 0 {
		w.t.Errorf("after the turn: queued %d, stall events %d, want neither", got, w.stalls())
	}
}

func (w *wakeEnv) reset(harness, model string) {
	w.t.Helper()
	if _, err := w.eng.ResetAgents(w.ctx, harness, model); err != nil {
		w.t.Fatalf("reset %s/%s: %v", harness, model, err)
	}
}

// breaks are the ways a turn breaks its agent.
var breaks = []struct {
	name  string
	c     Completion
	turns int
}{
	{"auth", Completion{Error: "not logged in", ErrorKind: "auth"}, 1},
	{"model", Completion{Error: "no such model", ErrorKind: string(adapter.ErrModel)}, 1},
	{"setting", Completion{Error: "unusable setting X", ErrorKind: string(adapter.ErrSetting)}, 1},
	{"too_old", Completion{Error: "error: unknown option '--tools'", ErrorKind: string(adapter.ErrCLITooOld)}, 1},
	{"failures", Completion{Error: "boom"}, defaultFailureStreak},
}

// A turn whose agent the turns before it broke waits, held, for as long
// as the agent stays broken, with no attempt added and no stall; a reset,
// or a probe that passes, lets it run with no new message.
func TestTurnOfABrokenAgentWaits(t *testing.T) {
	for _, b := range breaks {
		foremanWake(t, b.name, func(w *wakeEnv) {
			w.send("the first message")
			w.breakAgent(b.c, b.turns)
			turn, start := w.queued(), w.clock.Now()
			w.mustSweep()
			for _, at := range []time.Duration{11 * time.Minute, 40 * time.Minute, 12 * time.Hour} {
				w.polling(start.Add(at).Sub(w.clock.Now()))
				w.wantHeld(at.String(), turn, layerBroken)
				if got := w.attempts(); got != int64(b.turns) {
					w.t.Fatalf("attempts after %s = %d, want %d", at, got, b.turns)
				}
			}
			if layers := w.capHeldLayers(turn); len(layers) != 0 {
				w.t.Errorf("job_cap_held events = %v, want none", layers)
			}
			if b.name != "failures" {
				w.reset("claude", "sonnet")
			} else {
				if n := w.events(evAgentProbeFailed); n < 3 {
					w.t.Errorf("failed probes = %d, want the early ones to have failed", n)
				}
				for i := 0; w.events(evAgentRecovered) == 0; i++ {
					if i > 130 {
						w.t.Fatal("no probe came due")
					}
					w.clock.Advance(w.eng.cfg.SweepInterval)
					w.poll(w.runner1, true)
				}
			}
			w.wantTaken(w.take(w.runner1), turn, "the first message")
		})
	}
}

// The hold lifts by itself at the first sweep after the reset, and the
// queue clock starts at that moment.
func TestBrokenHoldRestartsTheQueueClock(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.send("the waiting message")
		w.breakAgent(breaks[0].c, 1)
		turn := w.queued()
		w.polling(time.Hour)
		w.wantHeld("an hour on", turn, layerBroken)
		w.reset("claude", "sonnet")
		w.clock.Advance(time.Second)
		w.mustSweep()
		w.wantHeld("after the reset", turn, "")
		if got := w.str("SELECT cap_held_at FROM jobs WHERE id = ?", turn); got != fmtTime(w.clock.Now()) {
			w.t.Errorf("queue clock = %s, want the moment the hold lifted", got)
		}
		elapseWithRunnerPresent(w.env, 9*time.Minute, w.runner1)
		w.wantHeld("nine minutes after the reset", turn, "")
		elapseWithRunnerPresent(w.env, 2*time.Minute, w.runner1)
		if got := w.str("SELECT status FROM jobs WHERE id = ?", turn); got != statusFailed {
			w.t.Errorf("a turn with a ready agent whose present runner does not take it = %s past the queue limit, want failed", got)
		}
	})
}

// Of two agents of the pair one broken holds nothing: a ready one takes
// the turn, and a cooling one leaves the turn to the cooling hold.
func TestOneBrokenAgentOfTwoHoldsNothing(t *testing.T) {
	foremanWake(t, "ready", func(w *wakeEnv) {
		second := w.addAgent(w.runner2, "claude", "sonnet", "other")
		w.send("the waiting message")
		w.exec("UPDATE agents SET health = 'broken', health_reason = 'auth' WHERE id = ?", w.agent)
		turn := w.queued()
		w.mustSweep()
		w.wantHeld("one agent ready", turn, "")
		g := w.take(w.runner2)
		if got := w.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID); got != second {
			w.t.Errorf("the turn ran on agent %d, want the ready one %d", got, second)
		}
		w.wantTaken(g, turn, "the waiting message")
	})
	for _, before := range []bool{false, true} {
		foremanWake(t, fmt.Sprintf("cooling, held before %t", before), func(w *wakeEnv) {
			second := w.addAgent(w.runner2, "claude", "sonnet", "other")
			w.send("the waiting message")
			turn := w.queued()
			w.exec("UPDATE agents SET health = 'broken', health_reason = 'auth'")
			if before {
				w.elapse(time.Minute)
				w.wantHeld("both broken", turn, layerBroken)
			}
			w.exec("UPDATE agents SET health = 'ready', health_reason = '' WHERE id = ?", second)
			until := w.coolUntil(second, time.Hour)
			w.mustSweep()
			w.wantHeld("one cooling", turn, layerCooling)
			if held := w.heldNow(); len(held) != 1 || held[0].Until != fmtTime(until) || held[0].Broken != "" {
				w.t.Errorf("held = %+v, want the cooling agent's reset", held)
			}
			// And back: the cooling agent breaks too.
			w.exec("UPDATE agents SET health = 'broken', health_reason = 'auth' WHERE id = ?", second)
			w.mustSweep()
			w.wantHeld("both broken again", turn, layerBroken)
		})
	}
}

// A turn that runs after each reset and breaks the agent again counts
// its attempts, and the wake stalls after three as before.
func TestBrokenAgainAfterEachResetStalls(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.send("the waiting message")
		for i := 1; i <= foremanWakeStallThreshold; i++ {
			w.breakAgent(breaks[0].c, 1)
			if got := w.attempts(); got != int64(i) {
				w.t.Fatalf("attempts after %d failed turns = %d", i, got)
			}
			if i < foremanWakeStallThreshold {
				w.polling(11 * time.Minute)
				w.wantHeld(fmt.Sprintf("after failure %d", i), w.queued(), layerBroken)
			}
			w.reset("claude", "sonnet")
		}
		w.elapse(time.Minute)
		if w.queued() != 0 || w.stalls() != 1 {
			w.t.Errorf("after three failed turns: queued %d, stall events %d, want none and 1", w.queued(), w.stalls())
		}
	})
}

// A switch of the harness or the model carries a held foreman turn to the
// new pair and settles its hold in the switch.
func TestSwitchCarriesATurnHeldForABrokenAgent(t *testing.T) {
	for _, to := range []struct{ harness, model string }{{"codex", "m1"}, {"claude", "opus"}} {
		foremanWake(t, to.harness+"/"+to.model, func(w *wakeEnv) {
			agent := w.addAgent(w.runner1, to.harness, to.model, "other")
			w.send("the waiting message")
			w.breakAgent(breaks[0].c, 1)
			turn := w.queued()
			w.mustSweep()
			w.wantHeld("before the switch", turn, layerBroken)
			w.setForemanOf(effortRepo, to.harness, to.model)
			turn = w.sameTurn(turn)
			w.wantHeld("after the switch", turn, "")
			var g *LeaseGrant
			for i := 0; i < 10 && g == nil; i++ {
				w.clock.Advance(w.eng.cfg.SweepInterval)
				g = w.lease(w.runner1, []string{to.harness}, nil)
			}
			if g == nil || w.int("SELECT agent_id FROM jobs WHERE id = ?", g.JobID) != agent {
				w.t.Fatalf("lease after the switch = %+v, want the turn on %s/%s", g, to.harness, to.model)
			}
			w.wantTaken(g, turn, "the waiting message")
		})
	}
}

func (w *wakeEnv) setForemanOf(repo, harness, model string) {
	w.t.Helper()
	if _, err := w.eng.SetProjectForeman(w.ctx, repo, harness, model); err != nil {
		w.t.Fatalf("choose the foreman %s/%s: %v", harness, model, err)
	}
}

// sameTurn checks that the queued turn is still the one given.
func (w *wakeEnv) sameTurn(turn int64) int64 {
	w.t.Helper()
	if got := w.queued(); got != turn {
		w.t.Fatalf("queued turn after the switch = %d, want %d carried over", got, turn)
	}
	return turn
}

// A foreman switch to a pair nobody offers leaves the missing pair's
// hold at once, and one to a pair whose agent is broken too leaves the
// broken agent's, naming the new one.
func TestForemanSwitchSettlesTheBrokenHoldAtOnce(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.send("the waiting message")
		w.breakAgent(breaks[0].c, 1)
		turn := w.queued()
		w.mustSweep()
		w.setForemanOf(effortRepo, "codex", "m1")
		w.wantHeld("a pair nobody offers", turn, layerNoPair)
		broken := w.addAgent(w.runner1, "claude", "opus", "other")
		w.exec("UPDATE agents SET health = 'broken', health_reason = 'auth' WHERE id = ?", broken)
		w.setForemanOf(effortRepo, "claude", "opus")
		w.wantHeld("a pair with a broken agent", turn, layerBroken)
		if held := w.heldNow(); len(held) != 1 || held[0].Agent != "claude/opus" {
			w.t.Errorf("held = %+v, want the new pair's agent", held)
		}
	})
}

// An attach finds a held turn's foreman busy, and with force it takes over.
func TestAttachTakesOverATurnHeldForABrokenAgent(t *testing.T) {
	foremanWake(t, "", func(w *wakeEnv) {
		w.send("the waiting message")
		w.breakAgent(breaks[0].c, 1)
		turn := w.queued()
		w.mustSweep()
		w.wantHeld("before the attach", turn, layerBroken)
		attach := func(force bool) (Answer, int64) {
			res := w.attach(force)
			return res.Answer, res.JobID
		}
		if ans, job := attach(false); ans != AnsBusy || job != turn {
			w.t.Fatalf("attach = %s on job %d, want busy on %d", ans, job, turn)
		}
		if ans, _ := attach(true); ans != AnsCreated {
			w.t.Fatalf("forced attach = %s, want created", ans)
		}
		if got := w.str("SELECT status FROM jobs WHERE id = ?", turn); got != statusCancelled {
			w.t.Errorf("the held turn after the forced attach = %s, want cancelled", got)
		}
		if got := w.attempts(); got != 1 {
			w.t.Errorf("attempts after the forced attach = %d, want 1", got)
		}
	})
}

// The only runner goes away for twelve hours and returns: the waiting
// turn runs with no new message, whether the message came when the agents
// were already stale or right after the runner was last seen.
func TestTurnWaitsForARunnerThatIsAway(t *testing.T) {
	foremanWake(t, "message after the runner went stale", func(w *wakeEnv) {
		w.poll(w.runner1, false)
		w.elapse(20 * time.Minute)
		w.send("the waiting message")
		turn := w.queued()
		w.mustSweep()
		w.wantHeld("the first sweep", turn, layerBroken)
		w.elapse(12 * time.Hour)
		w.wantHeld("twelve hours on", turn, layerBroken)
		if got := w.attempts(); got != 0 {
			w.t.Errorf("attempts = %d, want none", got)
		}
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
	foremanWake(t, "message right after the last poll", func(w *wakeEnv) {
		w.eng.cfg.SweepInterval = 5 * time.Minute
		w.poll(w.runner1, false)
		w.send("the waiting message")
		w.elapse(30 * time.Minute)
		turn := w.queued()
		w.wantHeld("thirty minutes on", turn, layerBroken)
		w.elapse(12 * time.Hour)
		w.wantHeld("twelve hours on", turn, layerBroken)
		if got := w.attempts(); got != 0 {
			w.t.Errorf("attempts = %d, want none", got)
		}
		w.wantTaken(w.take(w.runner1), turn, "the waiting message")
	})
}

// An agent capped at exactly 0 never takes the turn, so a broken one
// holds nothing and the queue limit fails the turn. A foreman's turn
// ignores a model cap of 0, so its agent is still waited for.
func TestBrokenAgentCappedAtZeroHoldsNothing(t *testing.T) {
	for _, layer := range []string{"account", "model"} {
		foremanWake(t, layer, func(w *wakeEnv) {
			if layer == "account" {
				w.eng.cfg.Caps.Account = map[string]int{"work": 0}
			} else {
				w.eng.cfg.Caps.Model = map[string]int{"sonnet": 0}
			}
			w.exec("UPDATE agents SET health = 'broken', health_reason = 'auth'")
			w.send("the waiting message")
			turn := w.queued()
			w.elapse(9 * time.Minute)
			if layer == "model" && w.foreman {
				w.elapse(2 * time.Minute)
				w.wantHeld("a foreman's model cap of 0", turn, layerBroken)
				return
			}
			w.wantHeld("inside the queue limit", turn, "")
			w.elapse(2 * time.Minute)
			if got := w.str("SELECT status FROM jobs WHERE id = ?", turn); got != statusFailed || w.attempts() != 1 {
				w.t.Errorf("the turn past the queue limit = %s with %d attempts, want failed with 1", got, w.attempts())
			}
		})
	}
}

// A work job, a review and a plan review whose only agent is broken are
// not held: the queue limit fails them as before.
func TestBrokenAgentHoldsNoOtherKind(t *testing.T) {
	for _, kind := range []Kind{KindWork, KindReview, KindPlanReview} {
		t.Run(string(kind), func(t *testing.T) {
			e := newEnv(t)
			e.addAgent(e.runner1, "claude", "sonnet", "work")
			e.exec("UPDATE agents SET health = 'broken', health_reason = 'auth'")
			p := e.work()
			p.Kind = kind
			if kind == KindPlanReview {
				p.Key, p.TaskID = fmt.Sprintf("plan:%d:review", e.plan), 0
			}
			job := e.submit(p).JobID
			e.elapse(9 * time.Minute)
			if st, layer := e.str("SELECT status FROM jobs WHERE id = ?", job), e.heldLayer(job); st != statusQueued || layer != "" {
				t.Fatalf("inside the queue limit: %s, hold %q, want queued and not held", st, layer)
			}
			e.elapse(2 * time.Minute)
			if st := e.str("SELECT status FROM jobs WHERE id = ?", job); st != statusFailed {
				t.Errorf("past the queue limit: %s, want failed", st)
			}
		})
	}
}

// The held entry names one broken agent of the pair: one brigada tries
// again by itself first, the earliest probe among several, then one whose
// runner is away, then one that needs a reset, in whatever order they
// registered. It carries brigada's own word for the case and never the
// words of the provider or the CLI, and a probe time only while it lies
// ahead.
func TestHeldEntryNamesTheBrokenAgent(t *testing.T) {
	const secret = "words of the provider"
	model, setting := modelReason(secret), settingReason(secret, "claude", "sonnet")
	tooOld := cliTooOldReason("claude", "sonnet")
	// The whole-harness refusal: settingReason of the dsh adapter's Error,
	// which names no setting of the user's to fix.
	harness := settingReason(refusedHarness.Error, "claude", "sonnet")
	type agent struct {
		reason string
		probe  time.Duration // from now; 0 is an empty probe_at
	}
	for _, tc := range []struct {
		name   string
		agents []agent
		want   string
		until  time.Duration
	}{
		{"auth", []agent{{brokenAuth, 0}}, "auth", 0},
		{"model", []agent{{model, 0}}, "model", 0},
		{"setting", []agent{{setting, 0}}, "setting", 0},
		{"harness", []agent{{harness, 0}}, "harness", 0},
		{"too_old", []agent{{tooOld, 0}}, "too_old", 0},
		{"too_old after stale", []agent{{tooOld, 0}, {brokenStale, 0}}, "stale", 0},
		{"stale", []agent{{brokenStale, 0}}, "stale", 0},
		{"failures", []agent{{brokenFailures, time.Hour}}, "failures", time.Hour},
		{"failures, probe time passed", []agent{{brokenFailures, -time.Hour}}, "failures", 0},
		{"failures, no probe time", []agent{{brokenFailures, 0}}, "failures", 0},
		{"failures before stale", []agent{{brokenFailures, time.Hour}, {brokenStale, 0}}, "failures", time.Hour},
		{"failures without a time before stale", []agent{{brokenFailures, 0}, {brokenStale, 0}}, "failures", 0},
		{"failures before auth", []agent{{brokenFailures, time.Hour}, {brokenAuth, 0}}, "failures", time.Hour},
		{"stale before model", []agent{{brokenStale, 0}, {model, 0}}, "stale", 0},
		{"stale before setting", []agent{{brokenStale, 0}, {setting, 0}}, "stale", 0},
		{"the earliest probe", []agent{{brokenFailures, time.Hour}, {brokenFailures, 2 * time.Hour}}, "failures", time.Hour},
		{"a probe time before none", []agent{{brokenFailures, time.Hour}, {brokenFailures, 0}}, "failures", time.Hour},
	} {
		for _, reversed := range []bool{false, true} {
			if reversed && len(tc.agents) == 1 {
				continue
			}
			foremanWake(t, fmt.Sprintf("%s, reversed %t", tc.name, reversed), func(w *wakeEnv) {
				w.exec("DELETE FROM agents")
				now := w.clock.Now()
				for i := range tc.agents {
					a := tc.agents[i]
					if reversed {
						a = tc.agents[len(tc.agents)-1-i]
					}
					id := w.addAgent([]int64{w.runner1, w.runner2}[i], "claude", "sonnet", "work")
					probe := ""
					if a.probe != 0 {
						probe = fmtTime(now.Add(a.probe))
					}
					w.exec("UPDATE agents SET health = 'broken', health_reason = ?, probe_at = ? WHERE id = ?", a.reason, probe, id)
				}
				w.send("the waiting message")
				w.mustSweep()
				held := w.heldNow()
				if len(held) != 1 {
					w.t.Fatalf("held = %+v, want the one turn", held)
				}
				until := ""
				if tc.until != 0 {
					until = fmtTime(now.Add(tc.until))
				}
				h := held[0]
				if h.Layer != layerBroken || h.Agent != "claude/sonnet" || h.Broken != tc.want || h.Until != until {
					w.t.Errorf("held = %+v, want %s of claude/sonnet until %q", h, tc.want, until)
				}
				if raw, err := json.Marshal(held); err != nil || strings.Contains(string(raw), secret) {
					w.t.Errorf("the JSON carries the provider's words: %s (%v)", raw, err)
				}
				// The agent is ready before the next sweep lifts the hold.
				w.exec("UPDATE agents SET health = 'ready', health_reason = '', probe_at = ''")
				var left []HeldJob
				if err := w.st.View(w.ctx, func(tx *sql.Tx) (err error) {
					left, err = w.eng.statusHeldTx(tx, 0, now)
					return err
				}); err != nil {
					w.t.Fatal(err)
				}
				if len(left) != 1 || left[0].Agent != "claude/sonnet" || left[0].Broken != "" || left[0].Until != "" {
					w.t.Errorf("held before the sweep lifts it = %+v, want the pair alone", left)
				}
			})
		}
	}
}

// TestBrokenWordOfARefusedHarness: brokenWord reads a whole-harness
// refusal by its prefix alone, so an agent refused as a harness holds a
// turn with the word harness — no setting of the user's to fix — while an
// ordinary refused setting stays setting.
func TestBrokenWordOfARefusedHarness(t *testing.T) {
	if got, want := brokenWord(settingReason(refusedHarness.Error, "dsh", "deepseek-flash")), "harness"; got != want {
		t.Errorf("brokenWord of a whole-harness refusal = %q, want %q", got, want)
	}
	if got, want := brokenWord(settingReason("unusable setting X: wrong", "claude", "sonnet")), "setting"; got != want {
		t.Errorf("brokenWord of a refused setting = %q, want %q", got, want)
	}
}
