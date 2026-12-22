package engine

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests of a foreman turn whose prompt its CLI could not be started
// with (§4.4 "A prompt too big to start").

// foremanTooBig is the runner's completion of such a turn. Its text is
// longer than a line of the digest, so the digest's length does not
// depend on what the entry says after it.
func foremanTooBig(size, limit int64) Completion {
	return Completion{
		Error:       "start the foreman CLI: the prompt is too big for claude (model sonnet): one argument of its command line takes " + strings.Repeat("9", 40) + " bytes with the closing zero byte, and this system allows 131,072",
		ErrorKind:   "prompt_too_big",
		PromptSize:  size,
		PromptLimit: limit,
	}
}

// foremanEntries are the needs-you entries of the foreman.
func (e *env) foremanEntries() []NeedsYouItem {
	e.t.Helper()
	st, err := e.eng.Status(e.ctx, 0)
	if err != nil {
		e.t.Fatalf("status: %v", err)
	}
	var out []NeedsYouItem
	for _, it := range st.NeedsYou {
		if it.Kind == "foreman" {
			out = append(out, it)
		}
	}
	return out
}

// wantHeld checks that the foreman has turns turns, one entry with the
// runner's text, and rows events pending with no attempt counted.
func (e *env) wantHeld(when string, turns, rows int64) {
	e.t.Helper()
	if got := e.foremanJobs(); got != turns {
		e.t.Fatalf("%s: foreman turns = %d, want %d", when, got, turns)
	}
	if got := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending' AND attempts = 0"); got != rows {
		e.t.Errorf("%s: pending rows with no attempt counted = %d, want %d", when, got, rows)
	}
	if got := e.foremanEntries(); len(got) != 1 || !strings.Contains(got[0].Reason, "the prompt is too big for claude (model sonnet)") {
		e.t.Errorf("%s: foreman entries = %+v, want one with the runner's text", when, got)
	}
}

// TestForemanPromptTooBigHoldsTheWake: the refused turn is the only one,
// whatever asks for another: its own end, a sweep after any backoff, a
// further judgment event, a message of the user's and an engine's start.
func TestForemanPromptTooBigHoldsTheWake(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	e.complete(e.leaseForeman(), foremanTooBig(231072, 131072))
	e.wantHeld("after the refusal", 1, 1)
	e.clock.Advance(4 * time.Hour)
	e.mustSweep()
	e.wantHeld("after a sweep", 1, 1)
	e.park("and which branch?")
	e.wantHeld("after a further event", 1, 2)
	if _, err := e.eng.AskForeman(e.ctx, "", "status?", "cli"); err != nil {
		t.Fatalf("ask: %v", err)
	}
	e.wantHeld("after a message", 1, 3)
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.wantHeld("after an engine's start", 1, 3)
}

// TestForemanPromptHoldEndsWithThePair: another harness or another model
// ends the hold and the turn carries every waiting event; the effort
// alone, and the same pair named again, leave it.
func TestForemanPromptHoldEndsWithThePair(t *testing.T) {
	for _, tc := range []struct{ name, harness, model string }{
		{"harness", "codex", "sonnet"},
		{"model alone", "claude", "opus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.park("which file?")
			// No limit named: only the pair can end this hold.
			e.complete(e.leaseForeman(), foremanTooBig(2200000, 0))
			e.park("and which branch?")
			if _, err := e.eng.AskForeman(e.ctx, "", "status?", "cli"); err != nil {
				t.Fatal(err)
			}
			for _, effort := range []string{"high", ""} {
				if _, err := e.eng.SetProjectForemanEffort(e.ctx, envRepo, "claude", "sonnet", effort); err != nil {
					t.Fatal(err)
				}
				e.mustSweep()
				e.wantHeld("after a change of effort to "+effort, 1, 3)
			}
			if _, err := e.eng.SetProjectForemanEffort(e.ctx, envRepo, tc.harness, tc.model, ""); err != nil {
				t.Fatal(err)
			}
			e.wantCarried("after the switch", 2)
			if got := e.foremanEntries(); len(got) != 0 {
				t.Errorf("foreman entries after the switch = %+v, want none", got)
			}
			prompt := e.str("SELECT prompt FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1")
			for _, want := range []string{"which file?", "and which branch?", "status?"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("the released turn lacks %q", want)
				}
			}
			g := e.leaseForeman()
			if ans := e.complete(g, Completion{Result: "judged"}); ans != AnsOK {
				t.Fatalf("complete the released turn: %s", ans)
			}
			if n := e.int("SELECT COUNT(*) FROM foreman_inbox WHERE state <> 'consumed'"); n != 0 {
				t.Errorf("rows left after the done turn = %d, want none", n)
			}
		})
	}
}

// TestForemanPromptRefusedForALeftPairHoldsNothing: the user switched the
// foreman while the turn ran, so its refusal speaks for the old pair and
// the events reach the new one at once, uncounted.
func TestForemanPromptRefusedForALeftPairHoldsNothing(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	g := e.leaseForeman()
	if _, err := e.eng.SetProjectForeman(e.ctx, envRepo, "claude", "opus"); err != nil {
		t.Fatal(err)
	}
	e.complete(g, foremanTooBig(231072, 131072))
	e.wantCarried("after the old pair's refusal", 2)
	if n := e.int("SELECT MAX(attempts) FROM foreman_inbox"); n != 0 {
		t.Errorf("attempts = %d, want none counted", n)
	}
	if got := e.foremanEntries(); len(got) != 0 {
		t.Errorf("foreman entries = %+v, want none", got)
	}
}

// heldForShorter refuses a turn with the numbers given and then makes
// the foreman's instructions 7,500 bytes shorter. The session it
// resumed is past foreman_rotate_tokens, so a turn that started now would
// rotate it. It returns the refused prompt's length.
func heldForShorter(t *testing.T, size, limit int64) (*env, int64) {
	t.Helper()
	e := newEnv(t)
	instruct := func(n int) {
		t.Helper()
		if _, err := e.eng.SetRoleInstruction(e.ctx, envRepo, RoleForeman, strings.Repeat("a", n)); err != nil {
			t.Fatal(err)
		}
	}
	instruct(8000)
	e.park("which file?")
	e.complete(e.leaseForeman(), Completion{Result: "judged", SessionID: "fs-1"})
	e.park("and which branch?")
	g := e.leaseForeman()
	e.complete(g, foremanTooBig(size, limit))
	e.exec("UPDATE jobs SET input_tokens = 500000 WHERE id = ?", g.JobID)
	e.wantHeld("after the refusal", 2, 1)
	instruct(500)
	e.mustSweep()
	e.wantHeld("after the shorter instructions alone", 2, 1)
	return e, e.int("SELECT length(CAST(prompt AS BLOB)) FROM jobs WHERE id = ?", g.JobID)
}

// TestForemanPromptHoldEndsByTheExcess is the sum: the hold ends for a
// prompt shorter than the refused one by at least size less limit. One
// byte less starts nothing and leaves nothing behind, and a refusal that
// named no limit is not ended by any shorter prompt.
func TestForemanPromptHoldEndsByTheExcess(t *testing.T) {
	const limit = 131072
	ask := func(t *testing.T, e *env) AskResult {
		t.Helper()
		res, err := e.eng.AskForeman(e.ctx, "", "try again", "cli")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// What the next prompt saves over the refused one, read off a turn
	// that an excess of one byte lets through.
	e, refused := heldForShorter(t, limit+1, limit)
	if res := ask(t, e); res.Outcome != WakeWoken {
		t.Fatalf("ask with an excess of one byte = %+v, want a turn", res)
	}
	saved := refused - e.int("SELECT length(CAST(prompt AS BLOB)) FROM jobs WHERE kind = 'foreman' ORDER BY id DESC LIMIT 1")
	if saved < 2 {
		t.Fatalf("the next prompt saves %d bytes, want a real difference", saved)
	}

	for _, tc := range []struct {
		name        string
		size, limit int64
		runs        bool
	}{
		{"shorter by the excess", limit + saved, limit, true},
		{"shorter by the excess less one", limit + saved + 1, limit, false},
		{"no limit named", 2200000, 0, false},
		{"a size within the limit", limit, limit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := heldForShorter(t, tc.size, tc.limit)
			gen := e.int("SELECT foreman_session_gen FROM projects WHERE id = ?", e.project)
			events := e.int("SELECT COUNT(*) FROM events")
			res := ask(t, e)
			if tc.runs {
				if res.Outcome != WakeWoken || res.Held != "" {
					t.Errorf("ask = %+v, want a turn", res)
				}
				e.wantCarried("after the ask", 3)
				if got := e.foremanEntries(); len(got) != 0 {
					t.Errorf("foreman entries = %+v, want none", got)
				}
				if n := e.countEvents(evForemanSessionRotated); n != 1 {
					t.Errorf("rotations = %d, want the released turn's one", n)
				}
				return
			}
			if res.Outcome != WakePromptTooBig || !strings.Contains(res.Held, "the prompt is too big") {
				t.Errorf("ask = %+v, want it to say why the foreman is held", res)
			}
			e.wantHeld("after the ask", 2, 2)
			if sid := e.str("SELECT harness_session_id FROM sessions WHERE key = ?", e.foremanTurn().Key); sid != "fs-1" {
				t.Errorf("session = %q, want it as it was", sid)
			}
			if got := e.int("SELECT foreman_session_gen FROM projects WHERE id = ?", e.project); got != gen {
				t.Errorf("session generation = %d, want %d", got, gen)
			}
			if got := e.int("SELECT COUNT(*) FROM events"); got != events+1 {
				t.Errorf("the held wake appended %d events, want none beside the message", got-events-1)
			}
		})
	}
}

// TestForemanPromptRefusedAgainKeepsOneEntry: a turn the shorter prompt
// released is refused all the same; the one entry shows the new numbers,
// and the sum counts from the new refusal.
func TestForemanPromptRefusedAgainKeepsOneEntry(t *testing.T) {
	e, _ := heldForShorter(t, 131072+77, 131072)
	if got := e.foremanEntries(); len(got) != 1 || !strings.Contains(got[0].Reason, "at least 77 bytes shorter") {
		t.Fatalf("entries before = %+v, want the first numbers", got)
	}
	if res, err := e.eng.AskForeman(e.ctx, "", "try again", "cli"); err != nil || res.Outcome != WakeWoken {
		t.Fatalf("ask = %+v, %v; want a turn", res, err)
	}
	e.complete(e.leaseForeman(), foremanTooBig(131072+5555, 131072))
	e.wantHeld("after the second refusal", 3, 2)
	if got := e.foremanEntries(); len(got) != 1 || !strings.Contains(got[0].Reason, "at least 5555 bytes shorter") || strings.Contains(got[0].Reason, " 77 ") {
		t.Errorf("entries after = %+v, want one with the new numbers", got)
	}
	e.park("a further event")
	e.mustSweep()
	e.wantHeld("after a further event", 3, 3)
}

// TestForemanPromptHoldOutlivesAManualTurn: a turn a person submits by
// hand does not end the hold, whatever becomes of it.
func TestForemanPromptHoldOutlivesAManualTurn(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	e.complete(e.leaseForeman(), foremanTooBig(231072, 131072))
	e.submit(e.foremanTurn())
	e.complete(e.leaseForeman(), Completion{Result: "a short one ran"})
	e.wantHeld("after a manual turn", 2, 1)
}

// TestForemanPromptHandbackCommand: the prompt hold names the foreman
// switch with HARNESS and MODEL, split by a real shell it reaches the
// project's foreman command, and typed unchanged it is refused and
// changes nothing.
func TestForemanPromptHandbackCommand(t *testing.T) {
	e := newEnv(t)
	before := e.str("SELECT foreman_harness || '/' || foreman_model FROM projects WHERE repo_url = ?", envRepo)
	e.park("which file?")
	e.complete(e.leaseForeman(), foremanTooBig(231072, 131072))
	entries := e.foremanEntries()
	if len(entries) != 1 {
		t.Fatalf("foreman entries = %+v, want one", entries)
	}
	text := entries[0].Reason
	if strings.ContainsAny(text, "<>") {
		t.Errorf("entry holds a placeholder a shell reads:\n%s", text)
	}
	const quoted = "`brigada project foreman --repo " + envRepo + " --harness HARNESS --model MODEL`"
	if !strings.Contains(text, quoted) {
		t.Errorf("entry lacks %q:\n%s", quoted, text)
	}
	cmd := strings.Trim(quoted, "`")
	want := []string{"project", "foreman", "--repo", envRepo, "--harness", "HARNESS", "--model", "MODEL"}
	if got := shellArgs(t, cmd); !slices.Equal(got, want) {
		t.Errorf("command %q reaches brigada as %q, want %q", cmd, got, want)
	}
	if _, err := e.eng.SetProjectForeman(e.ctx, envRepo, "HARNESS", "MODEL"); err == nil {
		t.Error("the command with HARNESS and MODEL unchanged was accepted")
	}
	if got := e.str("SELECT foreman_harness || '/' || foreman_model FROM projects WHERE repo_url = ?", envRepo); got != before {
		t.Errorf("refused command changed the foreman from %q to %q", before, got)
	}
}
