package engine

import (
	"strings"
	"testing"
	"time"
)

func (e *env) tierWork(tier string) SubmitResult {
	e.t.Helper()
	task := e.addTask("{}")
	if tier != "" {
		e.exec("UPDATE tasks SET tier = ?, effective_tier = ? WHERE id = ?", tier, tier, task)
	}
	return e.submit(e.workOn(task))
}

func (e *env) assertTierPick(job, agent int64, asked, served string) {
	e.t.Helper()
	if got := e.jobAgent(job); got != agent {
		e.t.Errorf("picked agent %d, want %d", got, agent)
	}
	evs := e.pickEvents(job)
	if len(evs) != 1 {
		e.t.Fatalf("pick events = %+v, want one", evs)
	}
	if ev := evs[0]; ev.TierAsked != asked || ev.TierServed != served {
		e.t.Errorf("pick event = %+v, want tier asked %s, served %s", ev, asked, served)
	}
}

func TestLeaseServesTheTaskTier(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
	e.record(opus, 4, 4) // 0.9; haiku has the cold-start score of 0.5.
	job := e.tierWork("light")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, haiku, "light", "light")
}

func TestLeaseStandardByDefault(t *testing.T) {
	e := newEnv(t)
	opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	e.record(opus, 8, 8)
	e.record(haiku, 8, 8)
	job := e.tierWork("")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, sonnet, "standard", "standard")
}

func TestTierClimbsWhenNoneRegistered(t *testing.T) {
	e := newEnv(t)
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "work")
	job := e.tierWork("light")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, sonnet, "light", "standard")
}

func TestTierClimbsPastBrokenAgents(t *testing.T) {
	e := newEnv(t)
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
	e.exec("UPDATE agents SET health = 'broken' WHERE id = ?", sonnet)
	job := e.tierWork("standard")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, opus, "standard", "heavy")
}

// The asked tier is a floor (issue #263): a heavy task whose heavy agents
// are broken never steps down to a ready standard or light agent — it waits
// unplaced for a heavy one, however long that takes.
func TestTierNeverStepsDownFromHeavy(t *testing.T) {
	for _, brokenStandard := range []bool{false, true} {
		name := "standard ready"
		if brokenStandard {
			name = "standard broken"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
			e.addAgent(e.runner1, "claude", "haiku", "light")
			sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
			e.exec("UPDATE agents SET health = 'broken' WHERE id = ?", opus)
			if brokenStandard {
				e.exec("UPDATE agents SET health = 'broken' WHERE id = ?", sonnet)
			}
			job := e.tierWork("heavy")
			if g := e.leaseAny(e.runner1); g != nil {
				t.Fatalf("leased %+v below the heavy floor, want no placement", g)
			}
			if got := e.jobAgent(job.JobID); got != 0 {
				t.Errorf("picked agent %d, want none below the heavy floor", got)
			}
		})
	}
}

// A tier whose agents are cooling, even for minutes, is not available:
// the job falls back at once to the next tier up.
func TestTierFallsBackOnAShortCooling(t *testing.T) {
	e := newEnv(t)
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
	e.coolUntil(sonnet, 31*time.Minute)
	job := e.tierWork("standard")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d served by the heavier tier at once", g, job.JobID)
	}
	e.assertTierPick(job.JobID, opus, "standard", "heavy")
}

func TestTierWaitsAtCapRoom(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.Caps.Account = map[string]int{"standard": 1} })
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	e.addAgent(e.runner1, "claude", "opus", "heavy")
	first := e.leaseNew(e.runner1)
	e.assertTierPick(first.JobID, sonnet, "standard", "standard")
	job := e.tierWork("standard")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v while standard account is full", g)
	}
	e.assertHeld(job.JobID, "account")
	if got := e.str("SELECT cap_held_key FROM jobs WHERE id = ?", job.JobID); got != "standard" {
		t.Errorf("held account = %s, want standard", got)
	}
	if got := e.pickEvents(job.JobID); len(got) != 0 {
		t.Errorf("held job has pick events %+v", got)
	}
}

func TestSamplingStaysInTier(t *testing.T) {
	e := newEnv(t)
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	gpt := e.addAgent(e.runner1, "codex", "gpt-5", "standard")
	opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
	e.record(opus, 8, 8)
	e.record(sonnet, 4, 1)
	e.record(gpt, 4, 4)
	job := e.tierWork("standard")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, gpt, "standard", "standard")
	if ev := e.pickEvents(job.JobID)[0]; ev.Pick != pickSampled || len(ev.Candidates) != 2 {
		t.Errorf("pick event = %+v, want a sampled pick over the two standard agents", ev)
	}
}

// A tier whose agents are all capped at exactly 0 serves like a tier with no
// ready agent: the task climbs. A cap that is merely full still waits.
func TestTierFallsBackFromZeroCap(t *testing.T) {
	for name, adjust := range map[string]func(*Config){
		"account": func(c *Config) { c.Caps.Account = map[string]int{"standard": 0} },
		"model":   func(c *Config) { c.Caps.Model = map[string]int{"sonnet": 0} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvCfg(t, adjust)
			e.addAgent(e.runner1, "claude", "sonnet", "standard")
			opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
			job := e.tierWork("standard")
			if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
				t.Fatalf("lease = %+v, want job %d", g, job.JobID)
			}
			e.assertTierPick(job.JobID, opus, "standard", "heavy")
		})
	}
	// Issue #195: an agent capped at 0 is no candidate at all, so a zero
	// cap on every tier is an unmet placement — nothing leases, nothing is
	// cap-held, and the queue TTL measures the wait.
	t.Run("a zero cap on every tier is no candidate, not a hold", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.Caps.Account = map[string]int{"standard": 0, "heavy": 0} })
		e.addAgent(e.runner1, "claude", "sonnet", "standard")
		e.addAgent(e.runner1, "claude", "opus", "heavy")
		job := e.tierWork("standard")
		if g := e.leaseAny(e.runner1); g != nil {
			t.Fatalf("leased %+v with every account capped at 0", g)
		}
		if got := e.heldLayer(job.JobID); got != "" {
			t.Errorf("cap_held_layer = %q, want no hold for agents capped at 0", got)
		}
		if layers := e.capHeldLayers(job.JobID); len(layers) != 0 {
			t.Errorf("job_cap_held events = %v, want none", layers)
		}
	})
	// The hold the subtest above used to show: a full cap, not a zero
	// one, keeps the tier and holds the job at its layer.
	t.Run("a full cap waits", func(t *testing.T) {
		e := newEnvCfg(t, func(c *Config) { c.Caps.Model = map[string]int{"sonnet": 1} })
		sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
		e.addAgent(e.runner1, "claude", "opus", "heavy")
		running := e.tierWork("standard")
		if g := e.leaseAny(e.runner1); g == nil || g.JobID != running.JobID {
			t.Fatalf("filling lease = %+v, want job %d", g, running.JobID)
		}
		e.assertTierPick(running.JobID, sonnet, "standard", "standard")
		job := e.tierWork("standard")
		if g := e.leaseAny(e.runner1); g != nil {
			t.Fatalf("leased %+v through the full sonnet cap", g)
		}
		e.assertHeld(job.JobID, "model")
	})
}

// TestUnpinnedDispatchNeverLeasesZeroCapped (issue #195): a model or an
// account capped at 0 is never leased, even when its agent shares the
// served tier with others and the outcome record favours it.
func TestUnpinnedDispatchNeverLeasesZeroCapped(t *testing.T) {
	for name, adjust := range map[string]func(*Config){
		"account": func(c *Config) { c.Caps.Account = map[string]int{"acct-zero": 0} },
		"model":   func(c *Config) { c.Caps.Model = map[string]int{"opus": 0} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) {
				adjust(c)
				// Both agents serve the task's tier: only the cap tells them apart.
				c.Caps.Tier = map[string]string{"claude/opus": "standard", "codex/gpt-5": "standard"}
			})
			zero := e.addAgent(e.runner1, "claude", "opus", "acct-zero")
			other := e.addAgent(e.runner1, "codex", "gpt-5", "acct-other")
			e.record(zero, 20, 20)
			e.record(other, 20, 1)
			for i := 0; i < 5; i++ {
				job := e.tierWork("standard")
				g := e.leaseAny(e.runner1)
				if g == nil || g.JobID != job.JobID {
					t.Fatalf("lease %d = %+v, want job %d", i, g, job.JobID)
				}
				if got := e.jobAgent(job.JobID); got != other {
					t.Fatalf("lease %d ran on agent %d, want %d, never the agent capped at 0", i, got, other)
				}
				for _, ev := range e.pickEvents(job.JobID) {
					for _, c := range ev.Candidates {
						if c.Agent == zero {
							t.Errorf("pick %+v lists the agent capped at 0 as a candidate", ev)
						}
					}
				}
			}
		})
	}
}

func TestFixRoundPinIgnoresTier(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	e.addAgent(e.runner1, "claude", "sonnet", "standard")
	job := e.pinnedFix(haiku) // The fixture task defaults to standard.
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want pinned fix %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, haiku, "standard", "light")
}

func TestForemanTurnIgnoresClassFilter(t *testing.T) {
	e := newEnv(t)
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "foreman")
	e.exec("UPDATE agents SET classes = '[]' WHERE id = ?", sonnet)
	work := e.tierWork("standard")
	turn := e.submit(e.foremanTurn())
	if g := e.leaseClaude(e.runner1); g == nil || g.JobID != turn.JobID || e.jobAgent(g.JobID) != sonnet {
		t.Fatalf("lease = %+v, want foreman turn %d on class-less agent", g, turn.JobID)
	}
	if g := e.leaseClaude(e.runner1); g != nil {
		t.Fatalf("class-less agent leased work %+v", g)
	}
	if got := e.str("SELECT status FROM jobs WHERE id = ?", work.JobID); got != statusQueued {
		t.Errorf("work status = %s, want queued", got)
	}
}

func TestTierServed(t *testing.T) {
	// Each row lists the expected service tier for asked light, standard,
	// heavy, respectively, for every combination of ready-health tiers. The
	// asked tier is a floor: the choice climbs but never steps down, so a
	// ready tier below the ask is never served (issue #263).
	for _, tt := range []struct {
		ready []string
		want  [3]string
	}{
		{nil, [3]string{"light", "standard", "heavy"}},
		{[]string{"light"}, [3]string{"light", "standard", "heavy"}},
		{[]string{"standard"}, [3]string{"standard", "standard", "heavy"}},
		{[]string{"heavy"}, [3]string{"heavy", "heavy", "heavy"}},
		{[]string{"light", "standard"}, [3]string{"light", "standard", "heavy"}},
		{[]string{"light", "heavy"}, [3]string{"light", "heavy", "heavy"}},
		{[]string{"standard", "heavy"}, [3]string{"standard", "standard", "heavy"}},
		{[]string{"light", "standard", "heavy"}, [3]string{"light", "standard", "heavy"}},
	} {
		t.Run(strings.Join(tt.ready, "/"), func(t *testing.T) {
			hasReady := map[string]bool{}
			for _, tier := range tt.ready {
				hasReady[tier] = true
			}
			for i, asked := range []string{"light", "standard", "heavy"} {
				if got := tierServed(asked, hasReady); got != tt.want[i] {
					t.Errorf("tierServed(%s, %v) = %s, want %s", asked, hasReady, got, tt.want[i])
				}
			}
		})
	}
}

func TestTierSelectionAcrossRunners(t *testing.T) {
	e := newEnv(t)
	e.addAgent(e.runner1, "claude", "opus", "heavy")
	sonnet := e.addAgent(e.runner2, "claude", "sonnet", "standard")
	job := e.tierWork("standard")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased heavier model while another runner offers standard: %+v", g)
	}
	if g := e.leaseAny(e.runner2); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, sonnet, "standard", "standard")
}

func TestTierOverrideInDispatch(t *testing.T) {
	e := newEnvCfg(t, func(c *Config) { c.Caps.Tier = map[string]string{"claude/opus": "light"} })
	opus := e.addAgent(e.runner1, "claude", "opus", "work")
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "work")
	e.record(sonnet, 8, 8)
	job := e.tierWork("light")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, opus, "light", "light")
}

func TestTierQueueTTLNamesAskedTier(t *testing.T) {
	e := newEnv(t)
	job := e.tierWork("heavy")
	e.elapse(11 * time.Minute)
	e.mustSweep()
	if got := e.str("SELECT result FROM jobs WHERE id = ?", job.JobID); !strings.Contains(got, "no agent of tier heavy or above offers implement") {
		t.Errorf("park reason = %s, want the asked tier and class", got)
	}
}

// tierReview submits a review of a task of the given tier, written by the
// claude family, so only another family may review it (§7). The task's own
// review tier pins the review to the tier under test, whatever the
// default below-the-task's says.
func (e *env) tierReview(tier string) SubmitResult {
	e.t.Helper()
	task := e.addTask("{}")
	e.exec("UPDATE tasks SET tier = ?, effective_tier = ?, review_tier = ? WHERE id = ?", tier, tier, tier, task)
	p := e.workOn(task)
	p.Kind = KindReview
	p.ExcludeFamily = "claude"
	return e.submit(p)
}

// A heavy review whose only cross-family heavy reviewer is cooling waits
// for it: the floor never steps down to the ready standard reviewer of
// another family (issue #263).
func TestHeavyReviewWaitsForItsCoolingReviewer(t *testing.T) {
	e := newEnv(t)
	codex := e.addAgent(e.runner1, "codex", "gpt-5-pro", "codex")
	e.addAgent(e.runner1, "opencode", "glm-5", "opencode")
	e.coolUntil(codex, 3*time.Hour)
	job := e.tierReview("heavy")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v below the heavy floor, want the cooling wait", g)
	}
	e.assertHeld(job.JobID, layerCooling)
}

// Even a short cooling does not move a heavy review below its floor: it
// waits for the heavy reviewer's reset rather than stepping down to the
// standard reviewer of the other family (issue #263).
func TestHeavyReviewWaitsEvenForAShortCooling(t *testing.T) {
	e := newEnv(t)
	codex := e.addAgent(e.runner1, "codex", "gpt-5-pro", "codex")
	e.addAgent(e.runner1, "opencode", "glm-5", "opencode")
	e.coolUntil(codex, 30*time.Minute)
	job := e.tierReview("heavy")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v below the heavy floor, want the cooling wait", g)
	}
	e.assertHeld(job.JobID, layerCooling)
}

func TestLightTaskClimbsPastCooling(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	e.addAgent(e.runner1, "claude", "opus", "heavy")
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	e.coolUntil(haiku, 3*24*time.Hour)
	job := e.tierWork("light")
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, sonnet, "light", "standard")
}

// With no tier available, the job waits for the earliest reset among the
// tiers at or above the floor — minutes away as much as days. A lower tier
// that resets sooner is never waited on (issue #263).
func TestEveryTierCoolingHoldsForTheEarliestReset(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	opus := e.addAgent(e.runner1, "claude", "opus", "heavy")
	e.coolUntil(haiku, 5*time.Minute) // resets first, but below the standard floor
	e.coolUntil(sonnet, 50*time.Minute)
	soon := e.coolUntil(opus, 20*time.Minute)
	job := e.tierWork("standard")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v while every agent cools", g)
	}
	e.assertHeld(job.JobID, layerCooling)
	info, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(info.Held) != 1 || info.Held[0].Agent != "claude/opus" || info.Held[0].Until != fmtTime(soon) {
		t.Fatalf("status held = %+v, want claude/opus until %s", info.Held, fmtTime(soon))
	}
}

// A pinned fix round never moves to another tier: it waits for its agent
// while the reset lies within the cooling-wait bound.
func TestPinnedFixWaitsForCooling(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	e.addAgent(e.runner1, "claude", "sonnet", "standard")
	e.coolUntil(haiku, 3*time.Hour)
	job := e.pinnedFix(haiku)
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v while the pinned agent cools", g)
	}
	e.assertHeld(job.JobID, layerCooling)
}

// A cooling hold lifts once the served tier has moved to an available
// agent: a short cooling is not waited out when another tier is free.
func TestCoolingHoldLiftsWhenTierMoves(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	e.coolUntil(haiku, 40*time.Minute)
	job := e.tierWork("light")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v while the light tier cools", g)
	}
	e.assertHeld(job.JobID, layerCooling)

	// A standard agent registers: the tier moves to it and the hold lifts.
	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	e.mustSweep()
	if got := e.heldLayer(job.JobID); got != "" {
		t.Fatalf("hold layer = %q after the tier moved, want it lifted", got)
	}
	if g := e.leaseAny(e.runner1); g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want job %d", g, job.JobID)
	}
	e.assertTierPick(job.JobID, sonnet, "light", "standard")
}

// A job already held on cooling is re-placed on the next dispatch pass:
// when a tier with an available agent appears, the pass itself serves
// it, without a sweep between and without waiting for the reset.
func TestCoolingHeldJobIsRePlacedOnTheNextPass(t *testing.T) {
	e := newEnv(t)
	haiku := e.addAgent(e.runner1, "claude", "haiku", "light")
	e.coolUntil(haiku, 30*time.Minute)
	job := e.tierWork("light")
	if g := e.leaseAny(e.runner1); g != nil {
		t.Fatalf("leased %+v while the light tier cools", g)
	}
	e.mustSweep()
	if got := e.heldLayer(job.JobID); got != layerCooling {
		t.Fatalf("hold layer = %q, want %q", got, layerCooling)
	}

	sonnet := e.addAgent(e.runner1, "claude", "sonnet", "standard")
	g := e.leaseAny(e.runner1) // the next dispatch pass, no sweep between
	if g == nil || g.JobID != job.JobID {
		t.Fatalf("lease = %+v, want the held job %d re-placed on the standard tier", g, job.JobID)
	}
	e.assertTierPick(job.JobID, sonnet, "light", "standard")
}
