package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestStatusLine pins the one-line status a terminal status bar shows
// (§10): idle when nothing runs or waits; the first running job in a
// few words, the rest counted; then the queue and what needs the user.
func TestStatusLine(t *testing.T) {
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	leased := now.Add(-100 * time.Second).Format(engine.TimeLayout)
	work := engine.StatusJob{ID: 5, TaskID: 3, Kind: "work", Status: "running",
		Harness: "claude", Model: "sonnet", LeasedAt: leased, LastEvent: "tool_start Edit"}
	review := engine.StatusJob{ID: 6, TaskID: 4, Kind: "review", Status: "leased", Harness: "kimi"}
	cases := []struct {
		name string
		st   Status
		want string
	}{
		{"idle", Status{Jobs: map[string]int{}}, "brigada: idle"},
		{"idle after plans finished", Status{Plans: []engine.StatusPlan{
			{ID: 1, State: "done"}, {ID: 3, State: "done"}, {ID: 2, State: "done"},
		}}, "brigada: idle · plan #3 done"},
		{"an active plan's job hides the finished one", Status{
			Running: []engine.StatusJob{{ID: 9, Kind: "foreman"}},
			Plans:   []engine.StatusPlan{{ID: 1, State: "done"}},
		}, "brigada: job #9 foreman"},
		{"one job", Status{Running: []engine.StatusJob{work}},
			"brigada: task #3 work · claude/sonnet · 1m40s · Edit"},
		{"a non-tool event shows as it is", Status{Running: []engine.StatusJob{
			{ID: 7, TaskID: 5, Kind: "work", Status: "running", LastEvent: "text thinking"}}},
			"brigada: task #5 work · text thinking"},
		{"two jobs, a queue and a parked task", Status{
			Running:  []engine.StatusJob{work, review},
			Jobs:     map[string]int{"queued": 2},
			NeedsYou: []engine.NeedsYouItem{{Kind: "task", ID: 7}},
		}, "brigada: task #3 work · claude/sonnet · 1m40s · Edit (+1 more) · 2 queued · needs you: 1"},
		{"a foreman turn", Status{Running: []engine.StatusJob{{ID: 9, Kind: "foreman", Status: "running"}}},
			"brigada: job #9 foreman"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StatusLine(tc.st, now); got != tc.want {
				t.Errorf("StatusLine = %q\nwant         %q", got, tc.want)
			}
		})
	}
}

// TestEngineVersionNote pins the version parenthetical of the engine
// line: the reported version, or "version not reported" for an answer
// that carries none (an older engine).
func TestEngineVersionNote(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    string
	}{
		{"1.4.2", "(1.4.2)"},
		{"0.0.0-dev", "(0.0.0-dev)"},
		{"0.0.0-dev+abc123abc123-modified", "(0.0.0-dev+abc123abc123-modified)"},
		{"", "(version not reported)"},
	} {
		if got := EngineVersionNote(Status{EngineVersion: tc.version}); got != tc.want {
			t.Errorf("EngineVersionNote(%q) = %q, want %q", tc.version, got, tc.want)
		}
	}
}

// TestAnotherBuildLine pins the extra line's rules: equal version texts
// are the same build and give no line — two plain 0.0.0-dev and any equal
// -modified pair included; a differing text names both versions and the
// way out, saying "another build", never "older" or "newer"; an engine
// that reported no version says it "doesn't report its version".
func TestAnotherBuildLine(t *testing.T) {
	for _, tc := range []struct {
		name          string
		engineVersion string
		own           string
		wantEmpty     bool
		contains      []string
		notContains   []string
	}{
		{name: "two plain dev", engineVersion: "0.0.0-dev", own: "0.0.0-dev", wantEmpty: true},
		{name: "equal release", engineVersion: "1.4.2", own: "1.4.2", wantEmpty: true},
		{name: "equal modified", engineVersion: "0.0.0-dev+abc123abc123-modified", own: "0.0.0-dev+abc123abc123-modified", wantEmpty: true},
		{name: "another build", engineVersion: "1.4.1", own: "1.4.2",
			contains:    []string{"another build", "1.4.1", "1.4.2", "brigada stop --engine --drain", "brigada start"},
			notContains: []string{"older", "newer"}},
		{name: "no version reported", engineVersion: "", own: "1.4.2",
			contains:    []string{"doesn't report its version", "1.4.2", "brigada stop --engine --drain", "brigada start"},
			notContains: []string{"older", "newer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := AnotherBuildLine(tc.engineVersion, tc.own)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("AnotherBuildLine(%q, %q) = %q, want no line", tc.engineVersion, tc.own, got)
				}
				return
			}
			if got == "" {
				t.Fatalf("AnotherBuildLine(%q, %q) = no line, want one", tc.engineVersion, tc.own)
			}
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("line %q lacks %q", got, want)
				}
			}
			for _, unwanted := range tc.notContains {
				if strings.Contains(got, unwanted) {
					t.Errorf("line %q must not say %q", got, unwanted)
				}
			}
		})
	}
}

// TestAnotherBuildLineWithRunners covers the line once runners join the
// comparison: a runner alone adds no second line, both mismatches share
// one line, equal runner texts are skipped, and every runner mismatch
// keeps "another build" (or "doesn't report its version"), this command's
// version and the hand-started runner way out.
func TestAnotherBuildLineWithRunners(t *testing.T) {
	const own = "1.4.2"
	for _, tc := range []struct {
		name          string
		engineVersion string
		runners       []engine.RunnerVersion
		wantEmpty     bool
		contains      []string
		notContains   []string
	}{
		{name: "runner same build only", engineVersion: own, runners: []engine.RunnerVersion{{Name: "r1", Version: own}}, wantEmpty: true},
		{
			name:          "only runner differs",
			engineVersion: own,
			runners:       []engine.RunnerVersion{{Name: "hand-runner", Version: "1.4.1"}},
			contains:      []string{"hand-runner", "1.4.1", own, "another build", "start your own runner", "`brigada start`", "`brigada resume`"},
			notContains:   []string{"the engine is another build", "the engine doesn't report", "older", "newer"},
		},
		{
			name:          "runner reports none",
			engineVersion: own,
			runners:       []engine.RunnerVersion{{Name: "quiet-runner", Version: ""}},
			contains:      []string{"quiet-runner", "doesn't report its version", own, "start your own runner"},
			notContains:   []string{"older", "newer"},
		},
		{
			name:          "engine and two runners differ",
			engineVersion: "1.4.0",
			runners:       []engine.RunnerVersion{{Name: "r-b", Version: "1.4.1"}, {Name: "r-same", Version: own}, {Name: "r-a", Version: ""}},
			contains:      []string{"the engine", "1.4.0", "r-b", "1.4.1", "r-a", own, "doesn't report its version"},
			notContains:   []string{"r-same", "older", "newer"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := AnotherBuildLine(tc.engineVersion, own, tc.runners...)
			if tc.wantEmpty {
				if line != "" {
					t.Fatalf("line = %q, want none", line)
				}
				return
			}
			if strings.Contains(line, "\n") {
				t.Errorf("not one line: %q", line)
			}
			for _, want := range tc.contains {
				if !strings.Contains(line, want) {
					t.Errorf("line %q lacks %q", line, want)
				}
			}
			for _, unwanted := range tc.notContains {
				if strings.Contains(line, unwanted) {
					t.Errorf("line %q contains unwanted %q", line, unwanted)
				}
			}
		})
	}
}

// TestStatusSectionsConvertHint: a role row names `brigada instructions
// convert <role>` when the engine marks it Convert, and not otherwise.
func TestStatusSectionsConvertHint(t *testing.T) {
	st := Status{RoleInstructions: []engine.StatusRoleInstructions{
		{ProjectID: 1, Role: "worker", State: "file", Base: "none", Source: "generated", GeneratedFrom: "0.9.0", Convert: true},
		{ProjectID: 1, Role: "reviewer", State: "file", Base: "default", Source: "generated", GeneratedFrom: "0.9.0"},
		{ProjectID: 1, Role: "foreman", State: "file", Base: "none", Source: "imported", Convert: true},
		{ProjectID: 1, Role: "plan_review", State: "file", Base: "none", Source: "imported"},
	}}
	out := StatusSections(st)
	if !strings.Contains(out, ", convert: brigada instructions convert worker") {
		t.Errorf("worker row lacks the convert hint:\n%s", out)
	}
	if !strings.Contains(out, ", convert: brigada instructions convert foreman") || strings.Contains(out, "convert plan_review") {
		t.Errorf("imported rows: want the hint for the header-carrying foreman alone:\n%s", out)
	}
	if strings.Contains(out, "convert reviewer") || strings.Count(out, "convert:") != 2 {
		t.Errorf("reviewer row carries a convert hint:\n%s", out)
	}
}

// TestStatusSectionsRunning: the full status lists every running job
// under `running:`, before the plans, and says none when no runner
// holds one.
func TestStatusSectionsRunning(t *testing.T) {
	if got := StatusSections(Status{}); !strings.HasPrefix(got, "running: none\nplans: none") {
		t.Errorf("empty status sections begin %q, want running: none then plans: none", got)
	}
	st := Status{Running: []engine.StatusJob{{ID: 6, TaskID: 4, Kind: "review", Harness: "kimi"}}}
	if got := StatusSections(st); !strings.HasPrefix(got, "running:\n  task #4 review · kimi\nplans: none") {
		t.Errorf("status sections begin %q, want the running job's line", got)
	}
}

// TestStatusSectionsRunnerDraining: a pending restart drain (§5.1) is
// one line after the running jobs it waits out — plural and singular —
// and nothing is said when nothing runs or no runner drains.
func TestStatusSectionsRunnerDraining(t *testing.T) {
	st := Status{
		Running: []engine.StatusJob{
			{ID: 6, TaskID: 4, Kind: "review", Harness: "kimi"},
			{ID: 7, TaskID: 5, Kind: "work", Harness: "claude"},
		},
		RunnerDraining: true,
	}
	if got := StatusSections(st); !strings.Contains(got, "runner restarting after 2 running jobs\n") {
		t.Errorf("status sections = %q, want the drain's line after the running jobs", got)
	}
	st.Running = st.Running[:1]
	if got := StatusSections(st); !strings.Contains(got, "runner restarting after 1 running job\n") {
		t.Errorf("status sections = %q, want the singular drain line", got)
	}
	st.Running = nil
	if got := StatusSections(st); strings.Contains(got, "runner restarting") {
		t.Errorf("status sections = %q, want no drain line once nothing runs", got)
	}
	st.RunnerDraining = false
	st.Running = []engine.StatusJob{{ID: 6, TaskID: 4, Kind: "review", Harness: "kimi"}}
	if got := StatusSections(st); strings.Contains(got, "runner restarting") {
		t.Errorf("status sections = %q, want no drain line while no runner drains", got)
	}
}

// TestStatusSectionsPaused: one `paused:` line per dispatch pause (§8.3
// "What shows it") — scope, start, the origin only for a drain, the jobs
// still draining or `drained`, the queued jobs it holds — with no `held:`
// line for those jobs and no needs-you entry.
func TestStatusSectionsPaused(t *testing.T) {
	st := Status{
		Pauses: []engine.LivePause{
			{Origin: engine.PauseOriginDrain, StartedAt: "2026-11-09T10:00:00.000000000Z", Queued: 2,
				Draining: []engine.PauseJob{
					{ID: 5, TaskID: 3, Kind: "work", Status: "running"},
					{ID: 9, Kind: "foreman", Status: "leased"},
				}},
			{ProjectID: 2, RepoURL: "github.com/o/r", Origin: engine.PauseOriginUser,
				StartedAt: "2026-11-09T11:00:00.000000000Z", Drained: true},
		},
	}
	got := StatusSections(st)
	for _, want := range []string{
		"paused: engine since 2026-11-09T10:00:00.000000000Z (drain); draining: task #3 work (running), job #9 foreman (leased); 2 queued\n",
		"paused: project github.com/o/r since 2026-11-09T11:00:00.000000000Z; drained\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status sections = %q, want the line %q", got, want)
		}
	}
	if strings.Contains(got, "held:") || strings.Contains(got, "needs you: 1") || strings.Contains(got, "(user)") {
		t.Errorf("status sections = %q, want no held wait, no needs-you entry, no user origin", got)
	}
	if strings.Contains(StatusSections(Status{}), "paused:") {
		t.Error("an unpaused status shows a paused line")
	}
}

// TestStatusSectionsShowGateHolds: a task held at the land gate or
// waiting at the push gate is a needs-you line naming its task id and
// the rule that tripped.
func TestStatusSectionsShowGateHolds(t *testing.T) {
	st := Status{NeedsYou: []engine.NeedsYouItem{
		{Kind: "task", ID: 8, State: "done", Reason: "held by rule gate_land: gate_land is ask; release: brigada land approve 8; change the rule: brigada land approve --and-stop-asking 8"},
		{Kind: "task", ID: 9, State: "done", Reason: "waits to push: task/9-1@abc123"},
	}}
	want := "needs you:\ntask #8 done: held by rule gate_land: gate_land is ask; release: brigada land approve 8; change the rule: brigada land approve --and-stop-asking 8\ntask #9 done: waits to push: task/9-1@abc123"
	if got := StatusSections(st); !strings.HasSuffix(got, want) {
		t.Errorf("status sections end %q, want the needs-you block %q", got, want)
	}
}

// TestStatusSectionsNamesAMissingForemanPair: a foreman turn held because
// no runner offers its harness/model says so, naming the pair.
func TestStatusSectionsNamesAMissingForemanPair(t *testing.T) {
	st := Status{Held: []engine.HeldJob{{ID: 9, Kind: "foreman", Layer: "no_pair", Agent: "claude/opus"}}}
	want := "held: job #9 foreman: foreman turn waiting: no runner offers claude/opus"
	if got := StatusSections(st); !strings.Contains(got, want) {
		t.Errorf("status sections = %q, want the line %q", got, want)
	}
}

// TestHeldWait: the held-wait wording as a table — every form a held
// line shows — and the status's held lines carry it whole, so the
// wording cannot drift.
func TestHeldWait(t *testing.T) {
	tests := []struct {
		name string
		held engine.HeldJob
		want string
	}{
		{"a runner slot", engine.HeldJob{ID: 3, Kind: "work", Layer: "runner"}, "waiting for a runner slot"},
		{"a free slot on a global layer", engine.HeldJob{ID: 4, Kind: "work", Layer: "global"}, "waiting for a free global slot"},
		{"an account without a key", engine.HeldJob{ID: 4, Kind: "work", Layer: "account"}, "waiting for a free account slot"},
		{"a free slot on an account", engine.HeldJob{ID: 4, Kind: "work", Layer: "account", Key: "opencode"}, "waiting for a free account slot on opencode"},
		{"a free slot on a model", engine.HeldJob{ID: 4, Kind: "work", Layer: "model", Key: "glm-5.3"}, "waiting for a free model slot on glm-5.3"},
		{"a free slot on a plan", engine.HeldJob{ID: 4, Kind: "work", Layer: "plan", Key: "205"}, "waiting for a free plan slot on plan #205"},
		{"a runner slot with a key", engine.HeldJob{ID: 4, Kind: "work", Layer: "runner", Key: "7"}, "waiting for a runner slot"},
		{"an agent cooling", engine.HeldJob{ID: 5, Kind: "work", Layer: "cooling", Agent: "claude/opus", Until: "2026-10-14T12:30:00.000000000Z"}, "waiting: claude/opus cooling until 2026-10-14T12:30:00.000000000Z"},
		{"an unnamed agent cooling", engine.HeldJob{ID: 6, Kind: "work", Layer: "cooling"}, "waiting: agent cooling"},
		{"a foreman turn no runner offers", engine.HeldJob{ID: 9, Kind: "foreman", Layer: "no_pair", Agent: "claude/opus"}, "foreman turn waiting: no runner offers claude/opus"},
		{"a retro no runner advertises retro for", engine.HeldJob{ID: 10, TaskID: 3, Kind: "work", Layer: "no_retro"}, "retro waiting: no runner advertises retro"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HeldWait(tt.held); got != tt.want {
				t.Errorf("HeldWait = %q, want %q", got, tt.want)
			}
		})
	}
	st := Status{Held: []engine.HeldJob{
		{ID: 3, TaskID: 2, Kind: "work", Layer: "runner"},
		{ID: 9, Kind: "foreman", Layer: "no_pair", Agent: "claude/opus"},
	}}
	got := StatusSections(st)
	for _, want := range []string{
		"held: task #2 work: waiting for a runner slot\n",
		"held: job #9 foreman: foreman turn waiting: no runner offers claude/opus\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status sections lack %q:\n%s", want, got)
		}
	}
}

// TestStatusSectionsShowsAnInfraRetry: a job waiting out an infra
// backoff reads as the retry with its wait and the failure's words.
func TestStatusSectionsShowsAnInfraRetry(t *testing.T) {
	nb := time.Now().Add(5 * time.Minute).UTC().Format(engine.TimeLayout)
	st := Status{Retries: []engine.InfraRetry{{ID: 9, TaskID: 4, Kind: "work", NotBefore: nb, Reason: "could not resolve github.com"}}}
	want := "waiting: task #4 work: retry in 5m: could not resolve github.com"
	if got := StatusSections(st); !strings.Contains(got, want) {
		t.Errorf("status sections = %q, want the line %q", got, want)
	}
}

// TestStatusLineCountsMessagesForTheForeman: a waiting user message is
// no idle state (§4.2 item 3): the bar counts it.
func TestStatusLineCountsMessagesForTheForeman(t *testing.T) {
	if got := StatusLine(Status{ForemanMessages: 1}, time.Now()); got != "brigada: 1 message for the foreman" {
		t.Errorf("StatusLine = %q", got)
	}
	if got := StatusLine(Status{ForemanMessages: 2}, time.Now()); got != "brigada: 2 messages for the foreman" {
		t.Errorf("StatusLine = %q", got)
	}
}

func TestStatusSectionsTaskTierEffort(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "plain", State: "ready", Tier: "standard", EffectiveTier: "standard"},
		{ID: 2, Title: "build", State: "ready", Tier: "heavy", EffectiveTier: "heavy", Effort: "high"},
		{ID: 3, Title: "bumped", State: "ready", Tier: "standard", EffectiveTier: "heavy"},
		{ID: 4, Title: "think", State: "ready", Tier: "standard", EffectiveTier: "standard", Effort: "max", EffectiveEffort: "max"},
		{ID: 5, Title: "stepped", State: "ready", Tier: "standard", EffectiveTier: "standard", Effort: "low", EffectiveEffort: "medium"},
		{ID: 6, Title: "default", State: "ready", Tier: "standard", EffectiveTier: "standard", EffectiveEffort: "high"},
		{ID: 7, Title: "parked", State: "needs_foreman", Tier: "heavy", EffectiveTier: "heavy", Caps: map[string]int{"restart": 4}},
	}}}}
	got := StatusSections(st)
	for _, want := range []string{"  task #7 needs_foreman parked  heavy (restarts 4)\n", "  task #1 ready plain\n", "  task #2 ready build  heavy @high\n", "  task #3 ready bumped  standard->heavy\n", "  task #4 ready think  @max\n",
		"  task #5 ready stepped  @low->medium\n", "  task #6 ready default  @default->high\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("status lacks %q:\n%s", want, got)
		}
	}
}

// TestStatusSectionsShowsSkills: a task's skills ride its line, in order
// (§5.10); a task with none shows no word.
func TestStatusSectionsShowsSkills(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "skilled", State: "ready", Skills: []string{"cli-flag", "bugfix"}},
		{ID: 2, Title: "plain", State: "ready"},
	}}}}
	got := StatusSections(st)
	if !strings.Contains(got, "  task #1 ready skilled skills:cli-flag,bugfix") {
		t.Errorf("status lacks the skills beside the task:\n%s", got)
	}
	if strings.Contains(got, "task #2 ready plain skills") {
		t.Errorf("a task with no skills shows the word:\n%s", got)
	}
}

// TestStatusSectionsShowsWaitLanded: a task whose release waits for
// landing (§6.1) carries the marker beside tier and effort; one that
// does not shows no word.
func TestStatusSectionsShowsWaitLanded(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "gated", State: "pending", WaitLanded: true},
		{ID: 2, Title: "plain", State: "pending"},
	}}}}
	got := StatusSections(st)
	if !strings.Contains(got, "  task #1 pending gated  wait-landed") {
		t.Errorf("status lacks the wait-landed marker beside the task:\n%s", got)
	}
	if strings.Contains(got, "task #2 pending plain  wait-landed") {
		t.Errorf("a task that does not wait for landing shows the marker:\n%s", got)
	}
}

// TestStatusSectionsShowsPendingNote: a task's pending note (§6.2) rides
// its line, on one line and bounded; a task without one shows none.
func TestStatusSectionsShowsPendingNote(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "noted", State: "pending", Note: "use the v2\nclient"},
		{ID: 2, Title: "long", State: "pending", Note: strings.Repeat("x", 200)},
		{ID: 3, Title: "plain", State: "pending"},
	}}}}
	got := StatusSections(st)
	if !strings.Contains(got, `note: "use the v2 client"`) {
		t.Errorf("status lacks the pending note:\n%s", got)
	}
	if !strings.Contains(got, strings.Repeat("x", 80)+"…") || strings.Contains(got, strings.Repeat("x", 81)) {
		t.Errorf("a long note is not cut at 80 runes:\n%s", got)
	}
	if strings.Contains(got, "plain  note") || strings.Count(got, "note:") != 2 {
		t.Errorf("a task without a note shows one:\n%s", got)
	}
}

// TestStatusSectionsLandReadyStates: the land_ready gate's target state
// (issue #87) rides the task line — ready, the hold, and the not-ready
// backoff's wait.
func TestStatusSectionsLandReadyStates(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "clear", State: "done", LandReady: "ready"},
		{ID: 2, Title: "held", State: "done", LandReady: "held by rule land_ready: the release window is closed"},
		{ID: 3, Title: "waiting", State: "done", LandReady: "waiting (retry at 2026-10-12T12:00:05.000000000Z, last exit 2)"},
	}}}}
	got := StatusSections(st)
	for _, want := range []string{
		"  task #1 done clear ready\n",
		"  task #2 done held held by rule land_ready: the release window is closed\n",
		"  task #3 done waiting waiting (retry at 2026-10-12T12:00:05.000000000Z, last exit 2)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status sections lack %q:\n%s", want, got)
		}
	}
}

// TestStatusSectionsLandedLabels: a done implement task carries its
// landing state beside the state (§7.1) — `landed@<sha>` or `not
// landed` — so a task done and not landed reads differently from a
// landed one; a class that never lands says neither.
func TestStatusSectionsLandedLabels(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "merged", State: "done", Class: "implement", Landed: true, LandedCommit: "abc123"},
		{ID: 2, Title: "waiting", State: "done", Class: "implement"},
		{ID: 3, Title: "answer", State: "done", Class: "answer", Landed: false},
	}}}}
	got := StatusSections(st)
	for _, want := range []string{
		"  task #1 done merged landed@abc123\n",
		"  task #2 done waiting not landed\n",
		"  task #3 done answer\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status sections lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "task #3 done answer landed") {
		t.Errorf("a task of a class that never lands carries a landing marker:\n%s", got)
	}
}

// TestStatusSectionsCountsHiddenFinishedPlans: the trimmed plans list
// says in one line, after the plans, how many older finished plans it
// left out and what lists them (§10); nothing is said when none hide.
func TestStatusSectionsCountsHiddenFinishedPlans(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 3, State: "done"}}, HiddenFinishedPlans: 5}
	want := "#3 done \n5 older finished plans hidden; pass all=true\n"
	if got := StatusSections(st); !strings.Contains(got, want) {
		t.Errorf("status sections = %q, want the hidden count after the last plan:\n%s", got, want)
	}
	if got := StatusSections(Status{Plans: []engine.StatusPlan{{ID: 3, State: "done"}}}); strings.Contains(got, "hidden") {
		t.Errorf("status sections = %q, want no hidden line when nothing hides", got)
	}
}

// TestStatusSectionsPlanReviewFindings: a parked or reviewing plan names
// its round, and its review line cuts long findings at render time,
// ending with the pointer to the review job's history (§6.2, §9); short
// findings show whole, with no pointer.
func TestStatusSectionsPlanReviewFindings(t *testing.T) {
	long := strings.Repeat("the findings go on and on. ", 40) // well past the line's 200-byte bound
	st := Status{Plans: []engine.StatusPlan{
		{ID: 7, Title: "parked", State: "needs_foreman", ReviewRound: 1, ReviewVerdict: "changes", ReviewFindings: long, ReviewJob: 12},
		{ID: 8, Title: "short", State: "reviewing", ReviewRound: 2, ReviewVerdict: "changes", ReviewFindings: "split the storage layer out"},
		{ID: 9, Title: "amended", State: "reviewing", ReviewRound: 1, WaitingAmendment: true},
	}}
	got := StatusSections(st)
	for _, want := range []string{
		"#7 needs_foreman (round 1) parked",
		"#8 reviewing (round 2) short",
		"#9 reviewing (round 1) amended\n  amendment waits for the review round\n",
		"… (full: brigada history --job 12)",
		"findings: split the storage layer out\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status sections lack %q:\n%s", want, got)
		}
	}
	cut := strings.Index(got, "findings: the findings go on")
	pointer := strings.Index(got, "… (full: brigada history --job 12)")
	if cut < 0 || pointer < cut || pointer-cut > 400 {
		t.Errorf("the long findings are not cut just before the pointer (cut %d, pointer %d):\n%s", cut, pointer, got)
	}
	if strings.Count(got, "(full: brigada history") != 1 {
		t.Errorf("short findings grew a pointer:\n%s", got)
	}
}

// TestStatusSectionsForemanReportPreview pins the shared status report
// block: the renderer keeps the engine's five-line preview and its single
// history pointer verbatim, renders an uncut report whole without one,
// and says "foreman report: none" when there is no report.
func TestStatusSectionsForemanReportPreview(t *testing.T) {
	const stamp = "2026-10-20T15:00:00.000000000Z"
	pointer := "… (full: brigada history --job 41)"
	st := Status{Report: &engine.StatusReport{
		ProjectID: 1, JobID: 41, CreatedAt: stamp,
		Text: "l1\nl2\nl3\nl4\nl5" + pointer,
	}}
	want := "foreman report:\n" + stamp + " project #1: l1\n  l2\n  l3\n  l4\n  l5" + pointer + "\n"
	if got := StatusSections(st); !strings.Contains(got, want) {
		t.Errorf("status sections = %q, want the bounded report block:\n%s", got, want)
	}
	if n := strings.Count(StatusSections(st), "(full: brigada history --job 41)"); n != 1 {
		t.Errorf("the pointer shows %d times, want once", n)
	}

	st.Report.Text = "l1\nl2\nl3"
	want = "foreman report:\n" + stamp + " project #1: l1\n  l2\n  l3\n"
	if got := StatusSections(st); !strings.Contains(got, want) || strings.Contains(got, "full: brigada history") {
		t.Errorf("an uncut report should render whole with no pointer:\n%s", got)
	}

	if got := StatusSections(Status{}); !strings.Contains(got, "foreman report: none\n") {
		t.Errorf("an empty status should say no report:\n%s", got)
	}
}

// TestOneLineCutsOnARune: a cut that falls inside a multi-byte character,
// on its lead byte or after it, backs off to the character's start, so
// the line stays valid UTF-8.
func TestOneLineCutsOnARune(t *testing.T) {
	for _, tc := range []struct {
		s    string
		max  int
		want string
	}{
		{"abécd", 3, "ab"},  // é is 2 bytes: the cut falls after its lead byte
		{"ab€cd", 3, "ab"},  // € is 3 bytes: the cut falls after its lead byte
		{"ab€cd", 4, "ab"},  // inside €, after a continuation byte
		{"ab€cd", 5, "ab€"}, // right after €
		{"a  b\n c", 10, "a b c"},
	} {
		got := oneLine(tc.s, tc.max)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("oneLine(%q, %d) = %q, want %q", tc.s, tc.max, got, tc.want)
		}
	}
}

// TestStatusSectionsCoolingNamesScope: the cooling line names the quota
// scope when the agent has one and the account when it has none.
func TestStatusSectionsCoolingNamesScope(t *testing.T) {
	got := StatusSections(Status{Cooling: []engine.CoolingAgent{
		{ID: 1, Harness: "opencode", Model: "zai-coding-plan/glm-5.4", Account: "work", QuotaScope: "opencode/zai-coding-plan", Until: "U1"},
		{ID: 2, Harness: "claude", Model: "sonnet", Account: "work", Until: "U2"},
		{ID: 3, Harness: "claude", Model: "claude-opus-5-5", Account: "work", CoolingModel: "opus", Until: "U3"},
	}})
	for _, want := range []string{
		"cooling: opencode/zai-coding-plan/glm-5.4 until U1 (scope opencode/zai-coding-plan)",
		"cooling: claude/sonnet until U2 (account work)",
		"cooling: claude/claude-opus-5-5 until U3 (account work, model opus)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status = %q, want the line %q", got, want)
		}
	}
}

// TestStatusSectionsLandTargetLag: the lag line (§7.1) rides on status
// only for a project that reports one — the engine lists a project only
// with a land target set and a count above zero — and reads the same on
// the CLI and the MCP tool, which share StatusSections.
func TestStatusSectionsLandTargetLag(t *testing.T) {
	line := "land target is 3 commits behind main (project #1)"
	lag := Status{LandSyncs: []engine.StatusLandSync{{ProjectID: 1, DefaultBranch: "main", TargetBranch: "brigada/landed", Behind: 3}}}
	if got := StatusSections(lag); !strings.Contains(got, line) {
		t.Errorf("status sections = %q, want the line %q", got, line)
	}
	if got := StatusSections(Status{}); strings.Contains(got, "commits behind") {
		t.Errorf("status without a lag = %q, want no lag line", got)
	}
}

// TestStatusSectionsRetroSource: a role text and a skill a landed retro
// stored show as `(retro <commit>)`, the commit cut to 12 characters as
// an import's hash is (§13.1, §14.4); an imported or local row shows no
// such mark.
func TestStatusSectionsRetroSource(t *testing.T) {
	st := Status{
		RoleInstructions: []engine.StatusRoleInstructions{
			{ProjectID: 1, Role: "reviewer", State: "file", Source: engine.SourceRetro, RetroCommit: "c0ffee1234567890", Bytes: 9, Digest: "d1"},
			{ProjectID: 1, Role: "worker", State: "file", Source: engine.SourceImported, Bytes: 4, Digest: "d2"},
		},
		Skills: []engine.StatusSkill{
			{ProjectID: 1, Name: "bugfix", Description: "fix a bug", Digest: "d3", TimesUsed: 2, Source: engine.SourceRetro, RetroCommit: "c0ffee1234567890"},
			{ProjectID: 1, Name: "refactor", Description: "reshape", Digest: "d4", Source: engine.SourceImported},
		},
	}
	out := StatusSections(st)
	for _, want := range []string{
		"reviewer instructions (project #1): file, 9 bytes, sha256 d1 (retro c0ffee123456)",
		"worker instructions (project #1): file, 4 bytes, sha256 d2",
		"skill bugfix (project #1): fix a bug, sha256 d3, used 2 times (retro c0ffee123456)",
		"skill refactor (project #1): reshape, sha256 d4, used 0 times",
	} {
		found := false
		for _, l := range strings.Split(out, "\n") {
			if l == want {
				found = true
			}
		}
		if !found {
			t.Errorf("status lacks the line %q:\n%s", want, out)
		}
	}
	if got := RetroSource(engine.SourceLocal, "abc"); got != "" {
		t.Errorf("RetroSource of a local row = %q, want none", got)
	}
}

// TestStatusSectionsBehindRetro: a role file or skill behind a landed
// retro shows `behind retro <commit>` in place of `changed since import`
// (§14.4), the commit cut as in `(retro <commit>)`.
func TestStatusSectionsBehindRetro(t *testing.T) {
	changed := true
	st := Status{
		RoleInstructions: []engine.StatusRoleInstructions{
			{ProjectID: 1, Role: "reviewer", State: "file", Source: engine.SourceRetro, RetroCommit: "c0ffee1234567890", Bytes: 9, Digest: "d1", BehindRetro: true},
			{ProjectID: 1, Role: "foreman", State: "file", Source: engine.SourceRetro, RetroCommit: "c0ffee1234567890", Bytes: 9, Digest: "d2", ChangedSinceImport: &changed},
		},
		Skills: []engine.StatusSkill{
			{ProjectID: 1, Name: "bugfix", Description: "fix a bug", Digest: "d3", Source: engine.SourceRetro, RetroCommit: "c0ffee1234567890", BehindRetro: true},
		},
	}
	out := StatusSections(st)
	for _, want := range []string{
		"reviewer instructions (project #1): file, 9 bytes, sha256 d1 (retro c0ffee123456), behind retro c0ffee123456",
		"foreman instructions (project #1): file, 9 bytes, sha256 d2 (retro c0ffee123456), changed since import true",
		"skill bugfix (project #1): fix a bug, sha256 d3, used 0 times (retro c0ffee123456), behind retro c0ffee123456",
	} {
		if !strings.Contains(out, want+"\n") && !strings.HasSuffix(out, want) {
			t.Errorf("status lacks the line %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "changed since import") != 1 {
		t.Errorf("status = %q, want changed since import on the foreman alone", out)
	}
}

// TestStatusSectionsRetroOffer: an open retro offer (§14.5) renders a
// head line and one line per task with its skills and flags, the same
// on the CLI and the MCP tool, which share StatusSections; no offer, no
// line.
func TestStatusSectionsRetroOffer(t *testing.T) {
	st := Status{RetroOffers: []engine.StatusRetroOffer{{ProjectID: 2, OfferedAt: "T", Tasks: []engine.StatusRetroOfferTask{
		{ID: 5, Title: "fix the parser", Skills: []string{"go", "parser"}, Flags: []string{"fix_rounds", "needs_help"}},
		{ID: 9, Title: "docs", Flags: []string{"discoveries"}},
	}}}}
	want := "retro offer (project #2): 2 flagged tasks, offered T; plan_create with one retro task takes it\n" +
		"  task #5 fix the parser skills:go,parser flags:fix_rounds,needs_help\n" +
		"  task #9 docs flags:discoveries\n"
	if got := StatusSections(st); !strings.Contains(got, want) {
		t.Errorf("status sections = %q, want %q", got, want)
	}
	if got := StatusSections(Status{}); strings.Contains(got, "retro offer") {
		t.Errorf("status without an offer = %q, want no offer line", got)
	}
}

// TestStatusSectionsRetroGuidanceWarning: a foreman text with no
// retro-offer guidance gets one warning line naming the fix.
func TestStatusSectionsRetroGuidanceWarning(t *testing.T) {
	st := Status{RoleInstructions: []engine.StatusRoleInstructions{
		{ProjectID: 1, Role: "foreman", State: "file", Bytes: 9, Digest: "d1", RetroGuidanceMissing: true},
		{ProjectID: 1, Role: "worker", State: "file", Bytes: 4, Digest: "d2"},
	}}
	out := StatusSections(st)
	if strings.Count(out, "no retro-offer guidance") != 1 || !strings.Contains(out, "brigada instructions diff foreman") || !strings.Contains(out, "brigada init --take-default foreman") {
		t.Errorf("status lacks the one warning:\n%s", out)
	}
	st.RoleInstructions[0].RetroGuidanceMissing = false
	if out = StatusSections(st); strings.Contains(out, "retro-offer guidance") {
		t.Errorf("warning without the flag:\n%s", out)
	}
}

func TestBaseSummary(t *testing.T) {
	for in, want := range map[string]engine.StatusRoleInstructions{
		"":                                {},
		"base none, ":                     {Base: "none"},
		"base default 1.6.0, sha256 ab, ": {Base: "default", BaseVersion: "1.6.0", BaseDigest: "ab"},
	} {
		if got := BaseSummary(want); got != in {
			t.Errorf("BaseSummary(%+v) = %q, want %q", want, got, in)
		}
	}
	st := Status{RoleInstructions: []engine.StatusRoleInstructions{{Role: "worker", ProjectID: 1, State: "file", Bytes: 4, Digest: "d", Base: "default", BaseVersion: "1.6.0", BaseDigest: "ab"}}}
	if got := StatusSections(st); !strings.Contains(got, "worker instructions (project #1): base default 1.6.0, sha256 ab, file, 4 bytes, sha256 d") {
		t.Errorf("row = %q", got)
	}
}

// TestStatusSectionsShowsWaitsOn: a parked task's link (§6.1) rides its
// line as "waiting for task N to land"; a task without one shows none.
func TestStatusSectionsShowsWaitsOn(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "parked", State: "needs_foreman", WaitsOn: 7},
		{ID: 2, Title: "plain", State: "needs_foreman"},
	}}}}
	got := StatusSections(st)
	if !strings.Contains(got, "task #1 needs_foreman parked (waiting for task 7 to land)") {
		t.Errorf("status lacks the link:\n%s", got)
	}
	if strings.Count(got, "waiting for task") != 1 {
		t.Errorf("a task without a link shows one:\n%s", got)
	}
}

// TestStatusSectionsShowsWaitOver: once the awaited task ended, the
// parked task's line says how (§6.1).
func TestStatusSectionsShowsWaitOver(t *testing.T) {
	st := Status{Plans: []engine.StatusPlan{{ID: 1, Tasks: []engine.StatusTask{
		{ID: 1, Title: "parked", State: "needs_foreman", WaitsOn: 7, WaitOver: &engine.StatusWaitOver{Event: 40, Ended: "cancelled"}},
	}}}}
	if got := StatusSections(st); !strings.Contains(got, "task #1 needs_foreman parked (waited for task 7, which was cancelled)") {
		t.Errorf("status lacks the wait's end:\n%s", got)
	}
}

// TestStatusSectionsShowChangedNeverLands: a done task that never lands
// but changed files is a needs-you line with the warning's own words.
func TestStatusSectionsShowChangedNeverLands(t *testing.T) {
	st := Status{NeedsYou: []engine.NeedsYouItem{
		{Kind: "task", ID: 7, State: "done", Reason: engine.ChangedNeverLandsText(7, "answer", 2, "brigada/task-7")},
	}}
	want := "needs you:\ntask #7 done: task 7 (class answer) changed 2 paths on branch brigada/task-7; answer never lands"
	if got := StatusSections(st); !strings.HasSuffix(got, want) {
		t.Errorf("status sections end %q, want the needs-you block %q", got, want)
	}
}

// abandonedEntry is the engine's needs-you entry of an abandoned drain,
// as the engine words it (§8.3).
var abandonedEntry = engine.NeedsYouItem{Kind: "engine", ID: 12, State: "abandoned_drain", Title: "the engine",
	Reason: "a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"}

// TestStatusShowsAnAbandonedDrain: the status text marks the pause and
// lists the engine's entry with its whole reason and no task or plan
// number; --line counts it; a drain that is not abandoned and a user's
// pause read as before; the JSON field is there only when true.
func TestStatusShowsAnAbandonedDrain(t *testing.T) {
	now := time.Date(2026, 11, 9, 10, 30, 0, 0, time.UTC)
	const started = "2026-11-09T10:00:00.000000000Z"
	drain := engine.LivePause{Origin: engine.PauseOriginDrain, StartedAt: started, Drained: true, Queued: 2}
	abandoned := drain
	abandoned.Abandoned = true
	user := engine.LivePause{Origin: engine.PauseOriginUser, StartedAt: started, Drained: true, Queued: 2}
	cases := []struct {
		name      string
		st        Status
		wantLine  string
		wantEntry bool
		wantLn    string
	}{
		{"abandoned drain", Status{Pauses: []engine.LivePause{abandoned}, NeedsYou: []engine.NeedsYouItem{abandonedEntry}},
			"paused: engine since " + started + " (drain, abandoned); drained; 2 queued", true, "brigada: needs you: 1"},
		{"drain not abandoned", Status{Pauses: []engine.LivePause{drain}},
			"paused: engine since " + started + " (drain); drained; 2 queued", false, "brigada: idle"},
		{"user's pause", Status{Pauses: []engine.LivePause{user}},
			"paused: engine since " + started + "; drained; 2 queued", false, "brigada: idle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StatusSections(tc.st)
			if !strings.Contains(got, tc.wantLine+"\n") {
				t.Errorf("status = %q, want the line %q", got, tc.wantLine)
			}
			wantEntry := "engine abandoned_drain: " + abandonedEntry.Reason
			if has := strings.Contains(got, wantEntry); has != tc.wantEntry {
				t.Errorf("status = %q, entry present %v, want %v (%q)", got, has, tc.wantEntry, wantEntry)
			}
			if strings.Contains(got, "engine #") {
				t.Errorf("status = %q, want no number on the engine's entry", got)
			}
			if !tc.wantEntry && !strings.Contains(got, "needs you: nothing") {
				t.Errorf("status = %q, want `needs you: nothing`", got)
			}
			if line := StatusLine(tc.st, now); line != tc.wantLn {
				t.Errorf("StatusLine = %q, want %q", line, tc.wantLn)
			}
			if b, _ := json.Marshal(tc.st.Pauses[0]); strings.Contains(string(b), `"abandoned":true`) != (tc.name == "abandoned drain") {
				t.Errorf("pause JSON = %s", b)
			}
		})
	}
}

// TestStatusShowsALiveRelease: a live release has one line with its state
// and, when held, why; its needs-you entry is its line alone; and a status
// with no live release reads as before, its JSON without the field.
func TestStatusShowsALiveRelease(t *testing.T) {
	none := StatusSections(Status{})
	if b, _ := json.Marshal(Status{}); strings.Contains(none, "release") || strings.Contains(string(b), "releases") {
		t.Errorf("with no live release: %q, %s", none, b)
	}
	r := engine.StatusRelease{ID: 5, ProjectID: 1, State: "ci_wait", SHA: "0123456789ab", LandTarget: "staging", DefaultBranch: "main"}
	head := fmt.Sprintf("release 5 (project %c%d): ", '#', 1)
	waiting := head + "ci_wait, staging@0123456789ab -> main\n"
	got := StatusSections(Status{Releases: []engine.StatusRelease{r}})
	if strings.Replace(got, waiting, "", 1) != none || !strings.Contains(got, waiting) {
		t.Errorf("status = %q, want %q added to %q", got, waiting, none)
	}
	r.State, r.Reason = "held", "gate_release is now never"
	entry := engine.NeedsYouItem{Kind: "release", ID: 5, State: "held", Reason: "release 5: the line"}
	got = StatusSections(Status{Releases: []engine.StatusRelease{r}, NeedsYou: []engine.NeedsYouItem{entry}})
	for _, want := range []string{head + "held, staging@0123456789ab -> main: gate_release is now never\n", "needs you:\nrelease 5: the line"} {
		if !strings.Contains(got, want) {
			t.Errorf("status = %q, want %q", got, want)
		}
	}
}
