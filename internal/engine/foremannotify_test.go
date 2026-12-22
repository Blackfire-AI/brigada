package engine

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/notify"
)

const (
	outageNote = "the foreman stopped: its turns could not reach their remote for over 3 hours; send `brigada ask`, or switch it with `brigada project foreman`"
	stallNote  = "the foreman stopped: 3 turns in a row failed; see `brigada status`, then send `brigada ask` or switch it with `brigada project foreman`"
	switchNote = "the foreman stopped: its prompt is too big for its CLI; switch it with `brigada project foreman`"
	bigNote    = switchNote + ", or see `brigada status` for how much shorter it must be"
)

// stopNotes flushes the delivery loop and returns the banners raised since
// the last flush that say the foreman stopped.
func (e *env) stopNotes() []string {
	e.t.Helper()
	fake := &notify.Fake{}
	if err := notify.NewLoop(e.st, fake, nil).Flush(e.ctx); err != nil {
		e.t.Fatalf("flush notifications: %v", err)
	}
	var out []string
	for _, n := range fake.Notes() {
		if strings.HasPrefix(n.Body, "the foreman stopped:") {
			out = append(out, n.Body)
		}
	}
	return out
}

func (e *env) wantStopNotes(when string, want ...string) {
	e.t.Helper()
	if got := e.stopNotes(); !equalStrings(got, want) {
		e.t.Errorf("%s: notifications = %q, want %q", when, got, want)
	}
}

// failUntilStopped fails the live foreman turns, each after its delay,
// until the wake queues no more. kind is the error kind of each failure.
func (e *env) failUntilStopped(kind string) {
	e.t.Helper()
	for i := 0; e.liveForeman() != 0; i++ {
		if i > 100 {
			e.t.Fatal("the wake never stopped")
		}
		if e.str("SELECT not_before FROM jobs WHERE kind = 'foreman' AND status = 'queued'") != "" {
			e.waitOutInfraRetry(e.foremanTurn().Key)
		}
		e.complete(e.leaseForemanRun(kind != ErrorKindInfra), Completion{Error: "SECRET-OUTPUT", ErrorKind: kind})
	}
}

// The three ways the foreman stops, each from a new project.
var foremanStops = map[string]struct {
	note string
	run  func(e *env)
}{
	"stall":  {stallNote, func(e *env) { e.park("which file?"); e.failUntilStopped("") }},
	"outage": {outageNote, func(e *env) { e.park("which file?"); e.failUntilStopped(ErrorKindInfra) }},
	"prompt too big": {bigNote, func(e *env) {
		e.park("which file?")
		e.complete(e.leaseForeman(), foremanTooBig(231072, 131072))
	}},
	"prompt too big, no limit named": {switchNote, func(e *env) {
		e.park("which file?")
		e.complete(e.leaseForeman(), foremanTooBig(2200000, 0))
	}},
}

// Each stop raises one notification, with a fixed text that has none of
// the failed turn's words, in the banner and in the webhook alike.
func TestForemanStopNotifiesOnce(t *testing.T) {
	for name, stop := range foremanStops {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			posts := make(chan string, 100)
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				posts <- string(body)
			}))
			defer srv.Close()
			stop.run(e)
			e.mustSweep()
			fake := &notify.Fake{}
			loop := notify.NewLoop(e.st, fake, nil).WithWebhook(&notify.Webhook{URL: srv.URL, Timeout: time.Minute})
			if err := loop.Flush(e.ctx); err != nil {
				t.Fatalf("flush notifications: %v", err)
			}
			var banners []string
			for _, n := range fake.Notes() {
				if strings.HasPrefix(n.Body, "the foreman stopped:") {
					banners = append(banners, n.Body)
				}
			}
			if !equalStrings(banners, []string{stop.note}) {
				t.Fatalf("notifications = %q, want %q", banners, stop.note)
			}
			if len(stop.note) > 200 || strings.Count(stop.note, "`")%2 != 0 {
				t.Errorf("text of %d bytes, want at most 200 with whole commands: %q", len(stop.note), stop.note)
			}
			deadline := time.After(time.Minute)
			for found := false; !found; {
				select {
				case post := <-posts:
					var body struct{ Text string }
					if err := json.Unmarshal([]byte(post), &body); err != nil {
						t.Fatalf("read the post %q: %v", post, err)
					}
					if strings.HasPrefix(body.Text, "the foreman stopped:") {
						found = true
						if body.Text != stop.note || strings.Contains(post, "SECRET") || strings.Contains(post, "9999") {
							t.Errorf("post = %q, want the text %q alone", post, stop.note)
						}
					}
				case <-deadline:
					t.Fatal("no webhook post names the stop")
				}
			}
		})
	}
}

func TestForemanStallNotifiesAgainOnlyAfterSomethingHappened(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	e.failUntilStopped("")
	e.wantStopNotes("the first stall", stallNote)
	for i := 0; i < 2; i++ {
		e.parkSecond()
		e.failUntilStopped("")
		e.wantStopNotes("a further event's stall")
	}
	if got := e.countEvents(evForemanWakeStalled); got != 3 {
		t.Errorf("foreman_wake_stalled events = %d, want 3", got)
	}
	if _, err := e.eng.AskForeman(e.ctx, "", "try again", "cli"); err != nil {
		t.Fatalf("ask: %v", err)
	}
	e.failUntilStopped("")
	e.wantStopNotes("after the user's message", stallNote)
	e.switchForeman("claude", "opus", "")
	e.failUntilStopped("")
	e.wantStopNotes("after a switch", stallNote)
	e.parkSecond()
	e.waitOutInfraRetry(e.foremanTurn().Key)
	e.complete(e.leaseForeman(), Completion{Result: "judged"})
	e.parkSecond()
	e.failUntilStopped("")
	e.wantStopNotes("after a done turn", stallNote)
	e.noSuspension()
}

// An outage event written while the wake goes on raises nothing.
func TestSpentWindowNotifiesOnlyWhenTheForemanStops(t *testing.T) {
	e := newEnv(t)
	e.park("which file?")
	start := e.clock.Now()
	g := e.leaseForemanRaw()
	for e.clock.Now().Sub(start) <= infraRetryWindow {
		e.complete(g, outageFailure)
		e.waitOutInfraRetry(e.foremanTurn().Key)
		g = e.leaseForemanRaw()
	}
	e.parkSecond()
	e.complete(g, outageFailure)
	if got := e.countEvents(evForemanOutageSpent); got != 1 || e.liveForeman() != 1 {
		t.Fatalf("outage events = %d, live turns = %d, want one of each", got, e.liveForeman())
	}
	e.wantStopNotes("the fresh event has tries left")
	e.failUntilStopped(ErrorKindInfra)
	e.wantStopNotes("the tries used up", outageNote)
	e.noSuspension()
}

// A chat that ran ends the silence; one that never ran does not.
func TestForemanStallNotifiesAgainAfterAChatThatRan(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(e *env, hold int64)
		want []string
	}{
		"a chat that read everything": {func(e *env, hold int64) { e.releaseAttach(hold, "") }, []string{stallNote}},
		"an expired hold":             {func(e *env, _ int64) { e.elapse(attachHoldTTL + time.Second) }, []string{stallNote}},
		"a chat that never started": {func(e *env, hold int64) {
			if _, err := e.eng.ReleaseUnstartedAttach(e.ctx, hold); err != nil {
				e.t.Fatalf("release the unstarted chat: %v", err)
			}
		}, nil},
		"a chat that failed unread": {func(e *env, hold int64) {
			if _, err := e.eng.ReleaseAttach(e.ctx, hold, "", ChatEnd{Failed: true, Ran: time.Second}); err != nil {
				e.t.Fatalf("release the failed chat: %v", err)
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.park("which file?")
			e.failUntilStopped("")
			e.wantStopNotes("the first stall", stallNote)
			tc.end(e, e.attach(false).HoldID)
			e.parkSecond()
			if e.liveForeman() != 1 {
				t.Fatal("the new event started no turn")
			}
			e.failUntilStopped("")
			e.wantStopNotes("the next stall", tc.want...)
			e.noSuspension()
		})
	}
}

func TestHeldPromptNotifiesOnce(t *testing.T) {
	e := newEnv(t)
	foremanStops["prompt too big"].run(e)
	e.wantStopNotes("the refusal", bigNote)
	e.releaseAttach(e.attach(false).HoldID, "")
	e.parkSecond()
	e.wantStopNotes("a new event meets the hold")
	if got := e.foremanJobs(); got != 1 {
		t.Errorf("foreman turns = %d, want 1", got)
	}
}

// declaredConsts reads the values of the constants of one type from the
// package's source.
func declaredConsts(t *testing.T, typ string) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != typ {
				return true
			}
			for _, v := range spec.Values {
				value, err := strconv.Unquote(v.(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, value)
			}
			return true
		})
	}
	if len(out) == 0 {
		t.Fatalf("no constant of type %s in the source", typ)
	}
	return out
}

// Every reason the foreman stops for has a needs-you entry and a
// notification, and every wake outcome says which reasons it stands for.
func TestEveryForemanStopIsListedAndNotified(t *testing.T) {
	reasons := map[foremanStop]struct {
		entry, note string
		budget      int
		run         func(e *env)
	}{
		stopLimit:        {entry: "limited", note: "the foreman hit its limit", run: func(e *env) { e.limitForeman("") }},
		stopBudget:       {entry: "budget_spent", note: "the foreman's wake budget is spent", budget: 1, run: spendTheBudget},
		stopOutage:       {entry: "outage", note: outageNote, run: foremanStops["outage"].run},
		stopStall:        {entry: "wake_stalled", note: stallNote, run: foremanStops["stall"].run},
		stopPromptTooBig: {entry: "prompt_too_big", note: bigNote, run: foremanStops["prompt too big"].run},
	}
	for _, declared := range declaredConsts(t, "foremanStop") {
		reason, ok := reasons[foremanStop(declared)]
		if !ok {
			t.Errorf("the stop %q has no needs-you entry and notification here", declared)
			continue
		}
		t.Run(declared, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) {
				if reason.budget != 0 {
					c.ForemanWakeBudget = reason.budget
				}
			})
			reason.run(e)
			e.wantForemanStates("stopped", reason.entry)
			fake := &notify.Fake{}
			if err := notify.NewLoop(e.st, fake, nil).Flush(e.ctx); err != nil {
				t.Fatalf("flush notifications: %v", err)
			}
			for _, n := range fake.Notes() {
				if strings.HasPrefix(n.Body, reason.note) {
					return
				}
			}
			t.Errorf("notes %v, want one beginning %q", fake.Notes(), reason.note)
		})
	}
	// nil: the outcome is no stop of the foreman.
	outcomes := map[WakeOutcome][]foremanStop{
		WakeWoken: nil, WakeNothing: nil, WakeAttached: nil, WakeTurnRunning: nil,
		WakeNoForeman: nil, WakeDuplicate: nil, WakePaused: nil,
		WakeStalled:      {stopStall, stopOutage},
		WakeBudgetSpent:  {stopBudget},
		WakeLimited:      {stopLimit},
		WakePromptTooBig: {stopPromptTooBig},
	}
	for _, declared := range declaredConsts(t, "WakeOutcome") {
		stops, ok := outcomes[WakeOutcome(declared)]
		if !ok {
			t.Errorf("the wake outcome %q does not say whether it is a stop of the foreman", declared)
		}
		for _, stop := range stops {
			if _, ok := reasons[stop]; !ok {
				t.Errorf("the wake outcome %q names the unknown stop %q", declared, stop)
			}
		}
	}
}
