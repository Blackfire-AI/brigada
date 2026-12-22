package engine

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/history/tableview"
	"github.com/Blackfire-AI/brigada/internal/term"
)

// The engine writes each event once, as eventPayload, and internal/history
// reads the stored rows back through four paths: EventWords, the words top
// and history share; Render, the raw view and the MCP bridge's history
// tool; RenderReadable, `brigada history`; and the bare view's table path,
// EventRow through tableview.FitWidths and tableview.Line. The name guard in
// internal/history/payloadcontract_test.go ties the readers' JSON names to
// the engine's struct. TestHistoryFactsSurviveRendering is the proof beside
// it with real events: each case drives the engine's own path to an event,
// takes the event as the engine's History reads it back, and asserts in
// each of the four paths the facts that path shows. The fixture's stored
// rows, which no engine writes any more, go through the same four paths
// with a payload built as an older engine stored it.

// historyClock is how a readable line and a table row show a deadline:
// `01-02 15:04` in the zone given, UTC here, the test engine's own.
func historyClock(stamp string) string {
	if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		return at.Format("01-02 15:04")
	}
	return stamp
}

// historyEventItem is the newest event of kind as the engine's History
// reads it back, out of the newest page the timeline answers.
func historyEventItem(t *testing.T, e *env, kind string) history.Item {
	t.Helper()
	page, err := e.eng.History(e.ctx, HistoryQuery{Last: true, Limit: maxHistoryLimit})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	for i := len(page.Items) - 1; i >= 0; i-- {
		if it := page.Items[i]; it.Type == history.TypeEvent && it.Kind == kind {
			return it
		}
	}
	t.Fatalf("the timeline holds no %s event: %v", kind, timeline(page.Items))
	return history.Item{}
}

// historyPayloadOf decodes an event's stored payload, as the engine's own
// readers do: the facts the renderings are checked against are the ones
// the engine wrote.
func historyPayloadOf(t *testing.T, it history.Item) eventPayload {
	t.Helper()
	var p eventPayload
	if err := json.Unmarshal(it.Payload, &p); err != nil {
		t.Fatalf("the %s event's payload %s: %v", it.Kind, it.Payload, err)
	}
	return p
}

// historyTitles is what the bare view looks a task's title up by, as
// `brigada history` passes it.
func historyTitles(e *env, it history.Item) history.Titles {
	if it.TaskID == 0 {
		return history.Titles{}
	}
	return history.Titles{Tasks: map[int64]string{
		it.TaskID: e.str("SELECT title FROM tasks WHERE id = ?", it.TaskID),
	}}
}

// historyView is one event as each of the four paths shows it.
type historyView struct {
	words    string // EventWords
	hasWords bool   // false: the kind is not on the words allowlist
	raw      string // Render
	readable string // RenderReadable
	row      history.TableRow
	line     string // the row through tableview.FitWidths and tableview.Line
	hasRow   bool   // false: the bare view shows no row for the kind
}

// renderHistoryView renders one event through the four paths.
func renderHistoryView(t *testing.T, it history.Item, titles history.Titles) historyView {
	t.Helper()
	var v historyView
	v.words, v.hasWords = history.EventWords(it, historyClock)
	var raw, readable strings.Builder
	if err := history.Render(&raw, []history.Item{it}); err != nil {
		t.Fatal(err)
	}
	if err := history.RenderReadable(&readable, []history.Item{it}, time.UTC); err != nil {
		t.Fatal(err)
	}
	v.raw, v.readable = raw.String(), readable.String()
	v.row, v.hasRow = history.EventRow(it, time.UTC, titles)
	if v.hasRow {
		v.line = tableview.Line(v.row, tableview.FitWidths([]history.TableRow{v.row}), term.Style{})
	}
	return v
}

// historyFacts is what the four paths show of one event: the words whole,
// and the facts each key=value line and the row must hold. A path is
// asserted only on what the case lists for it. noWords and noRow pin a
// kind's silence where the silence is the design: the words allowlist and
// the bare view leave the kind out. A case that neither lists words nor a
// row nor pins their absence says nothing of those paths, so a rendering
// that comes to show a fact lost today breaks nothing.
type historyFacts struct {
	words         string   // the whole of EventWords
	noWords       bool     // pin that the kind is not on the words allowlist
	raw, readable []string // in Render's and RenderReadable's line
	row           []string // in the bare view's line
	handback      string   // in the text that follows the row
	noRow         bool     // pin that the bare view shows no row for the kind
}

// historyFactCase is one event and what the paths show of it.
type historyFactCase struct {
	name string
	// drive is the engine's own path to the event, modeled on the test
	// its comment names. It returns the env it drove, the event as
	// History reads it back, and what the paths show of it.
	//
	// The fixture's stored rows are the one place a hand-built payload
	// is right: no engine path writes a role's release or a role row any
	// more, and only a row built as an older engine stored it shows
	// whether its facts still render. They drive no env and return nil.
	drive func(t *testing.T) (*env, history.Item, historyFacts)
}

// assertHistoryFacts checks that each of the four paths shows the facts
// the case lists for it and keeps a silence it pins; a path the case says
// nothing of is not checked.
func assertHistoryFacts(t *testing.T, it history.Item, titles history.Titles, want historyFacts) {
	t.Helper()
	v := renderHistoryView(t, it, titles)
	switch {
	case want.noWords && v.hasWords:
		t.Errorf("%s: the words path has %q, want none for the kind", it.Kind, v.words)
	case want.words != "" && !v.hasWords:
		t.Errorf("%s: the words path has no words, want %q", it.Kind, want.words)
	case want.words != "" && v.words != want.words:
		t.Errorf("%s: words = %q, want %q", it.Kind, v.words, want.words)
	}
	for _, path := range []struct {
		name, line string
		want       []string
	}{{"raw", v.raw, want.raw}, {"readable", v.readable, want.readable}} {
		for _, fact := range path.want {
			if !strings.Contains(path.line, fact) {
				t.Errorf("%s: the %s line lacks %q:\n%s", it.Kind, path.name, fact, path.line)
			}
		}
	}
	wantsRow := len(want.row) > 0 || want.handback != ""
	switch {
	case want.noRow && v.hasRow:
		t.Errorf("%s: the bare view shows a row %q, want none for the kind", it.Kind, v.line)
	case wantsRow && !v.hasRow:
		t.Errorf("%s: the bare view shows no row, want %q", it.Kind, want.row)
	}
	if v.hasRow {
		for _, fact := range want.row {
			if !strings.Contains(v.line, fact) {
				t.Errorf("%s: the bare view's line lacks %q:\n%s", it.Kind, fact, v.line)
			}
		}
		if want.handback != "" && !strings.Contains(v.row.Handback, want.handback) {
			t.Errorf("%s: the row's handback lacks %q:\n%s", it.Kind, want.handback, v.row.Handback)
		}
	}
}

// assertFutureFieldIgnored adds to the event's payload a field no reader
// knows and asserts the four paths render the event as before: an engine
// that starts writing a new field breaks no view.
func assertFutureFieldIgnored(t *testing.T, it history.Item, titles history.Titles) {
	t.Helper()
	before := renderHistoryView(t, it, titles)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(it.Payload, &fields); err != nil {
		t.Fatalf("the %s event's payload %s: %v", it.Kind, it.Payload, err)
	}
	fields["orbital_phase"] = json.RawMessage(`{"nested":[1,"two",true],"when":"2026-10-12T12:00:00Z"}`)
	payload, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	future := it
	future.Payload = payload
	if after := renderHistoryView(t, future, titles); after != before {
		t.Errorf("%s: a field no reader knows changed a rendering:\n before %+v\n after  %+v", it.Kind, before, after)
	}
}

// TestHistoryFactsSurviveRendering proves with real events that the facts
// the engine writes survive history's rendering.
func TestHistoryFactsSurviveRendering(t *testing.T) {
	for _, c := range []historyFactCase{
		{
			// Modeled on TestLandSuccessMarksLanded (land_test.go).
			name: "task_landed, pushed",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				author := e.agented("author", "anthropic", "implement")
				reviewer := e.agented("reviewer", "google", "implement", "review")
				e.runToDone(author, reviewer)
				if ans := e.complete(e.leaseGit(author), Completion{Result: `{"target_branch":"main","commit":"abc123","check_passed":true,"pushed":"pushed"}`}); ans != AnsOK {
					t.Fatalf("complete the land job: %s", ans)
				}
				it := historyEventItem(t, e, evTaskLanded)
				p := historyPayloadOf(t, it)
				line := []string{"commit=" + p.Commit, "pushed=" + p.Pushed}
				return e, it, historyFacts{
					// A pushed landing says so by its silence: the words
					// and the row add "push waits" only to a waiting one.
					words:    fmt.Sprintf("#%d landed", e.task),
					raw:      line,
					readable: line,
					row:      []string{"landed", p.Commit},
				}
			},
		},
		{
			// Modeled on TestPushGateNeverRecordsThePushCmd
			// (landgate_test.go).
			name: "task_landed, local under gate_push never",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				e.set(map[string]string{SettingGatePush: GateNever})
				author := e.agented("author", "anthropic", "implement")
				reviewer := e.agented("reviewer", "google", "implement", "review")
				e.runToDone(author, reviewer)
				cmd := "git fetch origin refs/brigada/land/main && git push origin FETCH_HEAD:refs/heads/main"
				if ans := e.complete(e.leaseGit(author), Completion{Result: `{"target_branch":"main","commit":"abc123","check_passed":true,"pushed":"local","push_cmd":"` + cmd + `"}`}); ans != AnsOK {
					t.Fatalf("complete the land job: %s", ans)
				}
				it := historyEventItem(t, e, evTaskLanded)
				p := historyPayloadOf(t, it)
				line := []string{"pushed=" + p.Pushed, "push_cmd=" + p.PushCmd}
				return e, it, historyFacts{
					// The exact push command is the key=value lines'; the
					// words and the row say only that the push waits.
					words:    fmt.Sprintf("#%d landed, push waits", e.task),
					raw:      line,
					readable: line,
					row:      []string{"landed, push waits", p.Commit},
				}
			},
		},
		{
			// Modeled on TestAfterLandFailureReportedNeverUndone
			// (landgate_test.go).
			name: "task_landed, after_land failed",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				e.set(map[string]string{SettingAfterLand: "go run ./cmd/post-land", SettingLandReady: ".brigada/land-ready.sh"})
				author := e.agented("author", "anthropic", "implement")
				reviewer := e.agented("reviewer", "google", "implement", "review")
				e.runToDone(author, reviewer)
				if ans := e.complete(e.leaseGit(author), Completion{Result: `{"target_branch":"main","commit":"abc123","check_passed":true,"pushed":"pushed","after_land_error":"exit 1: boom"}`}); ans != AnsOK {
					t.Fatalf("complete the land job: %s", ans)
				}
				it := historyEventItem(t, e, evTaskLanded)
				p := historyPayloadOf(t, it)
				line := []string{"pushed=" + p.Pushed, "after_land_error=" + p.AfterLandError}
				return e, it, historyFacts{
					words:    fmt.Sprintf("#%d landed", e.task),
					raw:      line,
					readable: line,
					// The row ends with the failure and the task to look at;
					// the error's own words are the key=value lines'.
					row: []string{p.Commit + "  after-land failed: --task " + fmt.Sprint(e.task)},
				}
			},
		},
		{
			// Modeled on TestOutputLimitWorkFailureParksWithItsReason
			// (outputlimit_test.go).
			name: "task_failed, the failure's reason",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				author := e.agented("author", "family", "implement")
				e.submit(e.work())
				e.complete(e.leaseAny(author), Completion{Error: outputLimitText, ErrorKind: "output_limit"})
				it := historyEventItem(t, e, evTaskFailed)
				p := historyPayloadOf(t, it)
				line := []string{"reason=" + p.Reason}
				return e, it, historyFacts{
					// The words and the row say the task failed; the
					// reason is the key=value lines'.
					words:    fmt.Sprintf("#%d failed", e.task),
					raw:      line,
					readable: line,
					row:      []string{"failed"},
				}
			},
		},
		{
			// Modeled on TestCheckFailFixRoundRunsAgainAndReviews
			// (rounds_test.go).
			//
			// The output tail survives, as reason: the engine stores the
			// tail there beside check_output. Render's raw line carries the
			// command and the exit code beside the tail, while the readable
			// line, the words and the row keep the tail alone. Both lines
			// keep the tail's shape, each line after the first indented by
			// two spaces.
			name: "task_check_failed, the output tail",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				author := e.agented("author", "anthropic", "implement")
				e.submit(e.work())
				e.complete(e.leaseAny(author), doneOnSession("task/1-1", failCheck, "hs-author-1"))
				it := historyEventItem(t, e, evTaskCheckFailed)
				p := historyPayloadOf(t, it)
				if p.Check != "go test ./..." || p.ExitCode != 3 || p.CheckOutput != "FAIL TestBoom\nthe frobnicator was off" {
					t.Fatalf("the check failure = %+v, want the command, the exit code and the tail", p)
				}
				raw := []string{"check=" + p.Check + " exit_code=" + strconv.Itoa(p.ExitCode) +
					" reason=" + strings.ReplaceAll(p.Reason, "\n", "\n  ")}
				readable := []string{"reason=" + strings.ReplaceAll(p.Reason, "\n", "\n  ")}
				return e, it, historyFacts{raw: raw, readable: readable}
			},
		},
		{
			// Modeled on TestHeavyRetryChoosesWeightAndRecordsTheAttempt
			// (heavyretry_test.go), the case of two heavy agents: the
			// weight-10 one takes the ladder's extra attempt, and the event
			// names both pairs, both ids, the failed agent kept out of the
			// new job, and the pick's score and weight.
			name: "task_heavy_retry, the extra attempt on another heavy agent",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newHeavyRetryEnv(t, map[string]int{"author/author-1": 5, "other/other-1": 10}, "author", "other")
				author := e.agented("author", "author", "implement")
				other := e.agented("other", "other", "implement")
				e.submit(e.work())
				e.runWork(author, doneOn("", failCheck))
				if e.countEvents(evTaskHeavyRetry) != 1 {
					t.Fatalf("events = %v, want one heavy retry", e.eventKinds())
				}
				it := historyEventItem(t, e, evTaskHeavyRetry)
				p := historyPayloadOf(t, it)
				if p.Agent != e.agentOf(other) || p.Harness != "other" || p.Model != "other-1" ||
					p.FailedAgent != e.agentOf(author) || p.FromHarness != "author" || p.FromModel != "author-1" ||
					len(p.ExcludeAgents) != 1 || p.Score != Score(0, 0) || p.Weight == nil || *p.Weight != 10 {
					t.Fatalf("the heavy retry = %+v, want the chosen and the failed agents with their pairs, the failed agent kept out, the prior score and the weight", p)
				}
				chosen, failed := p.Harness+"/"+p.Model, p.FromHarness+"/"+p.FromModel
				reason := strings.Join(strings.Fields(p.Reason), " ")
				excluded := make([]string, len(p.ExcludeAgents))
				for i, id := range p.ExcludeAgents {
					excluded[i] = strconv.FormatInt(id, 10)
				}
				// The key=value lines name the pairs, the ids, the exclusion
				// set, the score, the weight and the reason as stored; the
				// words and the row, the pairs and the reason on one line.
				line := []string{
					"from=" + failed, "to=" + chosen,
					"agent=" + strconv.FormatInt(p.Agent, 10), "failed_agent=" + strconv.FormatInt(p.FailedAgent, 10),
					"excluded=" + strings.Join(excluded, ","), "score=" + strconv.FormatFloat(p.Score, 'f', -1, 64),
					"weight=" + strconv.Itoa(*p.Weight), "reason=" + p.Reason,
				}
				// The row keeps the pairs and the reason beside the task's
				// title, as a landing keeps its reused check.
				title := strings.Join(strings.Fields(e.str("SELECT title FROM tasks WHERE id = ?", it.TaskID)), " ")
				return e, it, historyFacts{
					words:    fmt.Sprintf("#%d heavy retry on %s after %s failed: %s", e.task, chosen, failed, reason),
					raw:      line,
					readable: line,
					row:      []string{"heavy retry  " + title + " · " + chosen + " after " + failed + " failed: " + reason},
				}
			},
		},
		{
			// Modeled on TestPreferFallsBackToTheAuthorsFamily, the
			// cooling case (reviewfamily_test.go): the other family's
			// reviewer cools, the review falls to the author's family, and
			// the pick records the placement, the fallback and the cooled
			// reviewer with its reason.
			name: "job_agent_picked, the placement and the agents removed",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t) // the prefer default
				author := e.agented("author", "anthropic", "implement")
				sibling := e.agented("sibling", "anthropic", "review")
				other := e.agented("other", "google", "review")
				e.runToReview(author)
				e.coolUntil(e.agentOf(other), time.Hour)
				if g := e.leaseAny(sibling); g == nil || g.Kind != KindReview {
					t.Fatalf("the review was not leased to the author's family: %+v", g)
				}
				it := historyEventItem(t, e, evJobAgentPicked)
				p := historyPayloadOf(t, it)
				if p.Placement != placeSameFamily || !hasRemoved(p.Removed, e.agentOf(other), "cooling until") {
					t.Fatalf("the pick = %+v, want the placement and the cooled reviewer removed", p)
				}
				line := []string{
					fmt.Sprintf("reviewer agent %d (%s: same family as the author, review.family=prefer)", e.agentOf(sibling), placeSameFamily),
					"family=prefer",
					"fallback=" + placeSameFamily,
					fmt.Sprintf("%d: cooling until ", e.agentOf(other)),
				}
				// The pick has no words and no row: the key=value lines
				// are the one rendering of the decision.
				return e, it, historyFacts{noWords: true, raw: line, readable: line, noRow: true}
			},
		},
		{
			// Modeled on TestModelLimitCoolsOnlyItsLine, the Opus case
			// (modelcooling_test.go).
			name: "agent_cooling, a model line of an account",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				failed := e.addAgent(e.runner1, "claude", "opus", "work")
				e.addAgent(e.runner1, "claude", "claude-opus-5-5", "work")
				e.addAgent(e.runner1, "claude", "sonnet", "work")
				until := e.clock.Now().Add(3 * time.Hour)
				completeLimitOn(e, e.runner1, failed, "claude", Completion{
					Error: "worker CLI failed (limit)", ErrorKind: "limit",
					LimitUntil: until.Format(time.RFC3339), LimitModel: "claude-opus-5-5",
				})
				it := historyEventItem(t, e, evAgentCooling)
				p := historyPayloadOf(t, it)
				if p.CoolingModel != "opus" || p.Until == "" {
					t.Fatalf("the cooling = %+v, want the model line and the deadline", p)
				}
				// Render's raw line carries the account, the model line and
				// the stored deadline; the readable line, the words and the
				// row keep their own formats, the row's what cell saying
				// cooling and its title the rest.
				words := fmt.Sprintf("%s (%s) cooling until %s", p.Account, p.CoolingModel, historyClock(p.Until))
				raw := []string{"account=" + p.Account + " cooling_model=" + p.CoolingModel + " until=" + p.Until}
				return e, it, historyFacts{
					words:    words,
					raw:      raw,
					readable: []string{words},
					row:      []string{"cooling", p.Account + " (" + p.CoolingModel + ")", "until " + historyClock(p.Until)},
				}
			},
		},
		{
			// Modeled on TestCoolingEventNamesScope (quota_scope_test.go).
			name: "agent_cooling, a quota scope",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newEnv(t)
				e.addAgent(e.runner1, "opencode", "zai-coding-plan/glm-5.4", "work")
				e.exec("UPDATE agents SET quota_scope = 'opencode/zai-coding-plan'")
				until := e.clock.Now().Add(time.Hour)
				e.runPinned(e.runner1, "opencode", Completion{
					Error: "worker CLI failed (limit): quota", ErrorKind: "limit", LimitUntil: until.Format(time.RFC3339)})
				it := historyEventItem(t, e, evAgentCooling)
				p := historyPayloadOf(t, it)
				if p.QuotaScope != "opencode/zai-coding-plan" || p.Until == "" {
					t.Fatalf("the cooling = %+v, want the scope and the deadline", p)
				}
				// Render's raw line carries the scope in place of the account
				// and the stored deadline; the readable line, the words and
				// the row keep their own formats, the scope standing in for
				// the account and the deadline being the clock's. The row's
				// what cell says cooling, its title the rest.
				words := fmt.Sprintf("%s cooling until %s", p.QuotaScope, historyClock(p.Until))
				raw := []string{"quota_scope=" + p.QuotaScope + " until=" + p.Until}
				return e, it, historyFacts{
					words:    words,
					raw:      raw,
					readable: []string{words},
					row:      []string{"cooling", p.QuotaScope, "until " + historyClock(p.Until)},
				}
			},
		},
		{
			// Modeled on TestReleaseRequestAccepted
			// (releaserequest_test.go).
			name: "release_requested, the user's request",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				ie := newReleaseEnv(t)
				ie.answer(12, &Issue{Number: 12, State: "closed"}, nil)
				if _, err := ie.request(12, 7, 12); err != nil {
					t.Fatalf("request a release: %v", err)
				}
				it := historyEventItem(t, ie.env, evReleaseRequested)
				p := historyPayloadOf(t, it)
				if p.Release == 0 || p.SHA != releaseSHAAsked || p.Caller != "user" || len(p.IssueNumbers) != 2 {
					t.Fatalf("the request = %+v, want the row, the sha, the issues and the caller", p)
				}
				line := []string{fmt.Sprintf("release=%d", p.Release), "sha=" + p.SHA, "by=" + p.Caller, "issues=12,7"}
				return ie.env, it, historyFacts{
					words:    fmt.Sprintf("release %d requested: %s by the user, issues 12, 7", p.Release, releaseSHAAsked[:12]),
					raw:      line,
					readable: line,
					row:      []string{fmt.Sprintf("#%d  requested  %s by the user, issues 12, 7", p.Release, releaseSHAAsked[:12])},
				}
			},
		},
		{
			// Modeled on TestReleaseGateAsk, the approve half
			// (releasegate_test.go): a role's release held at green.
			name: "release_held, a role's release at green under ask",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newCIEnv(t)
				e.byRole()
				e.green()
				e.wantHeld(releaseHeldAsk)
				it := historyEventItem(t, e.env, evReleaseHeld)
				p := historyPayloadOf(t, it)
				if p.Reason != releaseHeldAsk || p.CIURL != gatePage || p.Commit != releaseM {
					t.Fatalf("the hold = %+v, want the gate's reason, the CI page and the candidate", p)
				}
				line := []string{"sha=" + p.SHA, "commit=" + p.Commit, "ci_url=" + p.CIURL, "reason=" + p.Reason}
				return e.env, it, historyFacts{
					words: fmt.Sprintf("release %d held: %s to %s: %s", p.Release, releaseFull[:12], p.DefaultBranch, p.Reason),
					// The CI page and the candidate are the key=value lines';
					// the default branch it waits to reach is the words' and
					// the row's.
					raw:      line,
					readable: line,
					row:      []string{"held", fmt.Sprintf("%s to %s: %s", releaseFull[:12], p.DefaultBranch, p.Reason)},
				}
			},
		},
		{
			// Modeled on TestReleaseGateAsk, the approve half
			// (releasegate_test.go), and TestReleaseDecisions
			// (releasedecide_test.go).
			name: "release_approved, the user's approval",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newCIEnv(t)
				e.byRole()
				e.green()
				e.wantHeld(releaseHeldAsk)
				e.approve()
				it := historyEventItem(t, e.env, evReleaseApproved)
				p := historyPayloadOf(t, it)
				if p.Caller != "user" || p.SHA != releaseSHAAsked {
					t.Fatalf("the approval = %+v, want the user and the sha as asked", p)
				}
				line := []string{fmt.Sprintf("release=%d", p.Release), "sha=" + p.SHA, "by=" + p.Caller}
				return e.env, it, historyFacts{
					words:    fmt.Sprintf("release %d approved: %s by the user", p.Release, releaseSHAAsked[:12]),
					raw:      line,
					readable: line,
					row:      []string{"approved", releaseSHAAsked[:12] + " by the user"},
				}
			},
		},
		{
			// Modeled on TestReleaseCIRedSettles (releaseci_test.go).
			name: "release_ci, red",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newCIEnv(t)
				e.statuses(50, status(9, "ci / build (push)", "failure"), status(8, "lint", "success"))
				e.minute(3)
				page := e.forge.srv.URL + "/o/r/actions/runs/9"
				it := historyEventItem(t, e.env, evReleaseCI)
				p := historyPayloadOf(t, it)
				if p.Outcome != "red" || p.CIURL != page || p.Commit != releaseM {
					t.Fatalf("the CI answer = %+v, want red, the failing status's page and the candidate", p)
				}
				line := []string{"outcome=" + p.Outcome, "ci_url=" + p.CIURL, "reason=" + p.Reason}
				return e.env, it, historyFacts{
					words:    fmt.Sprintf("release %d CI red: %s: %s", p.Release, releaseM[:12], p.Reason),
					raw:      line,
					readable: line,
					row:      []string{"CI red", releaseM[:12] + ": " + p.Reason},
				}
			},
		},
		{
			// Modeled on TestReleaseGateAsk, the user's own request under
			// ask (releasegate_test.go): a green answer with its page.
			name: "release_ci, green",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newCIEnv(t)
				e.green()
				it := historyEventItem(t, e.env, evReleaseCI)
				p := historyPayloadOf(t, it)
				if p.Outcome != "green" || p.CIURL != gatePage {
					t.Fatalf("the CI answer = %+v, want green with its page", p)
				}
				line := []string{"outcome=green", "ci_url=" + p.CIURL}
				return e.env, it, historyFacts{
					// A green answer has no reason, so the words and the
					// row carry the page too.
					words:    fmt.Sprintf("release %d CI green: %s %s", p.Release, releaseM[:12], p.CIURL),
					raw:      line,
					readable: line,
					row:      []string{"CI green", p.CIURL},
				}
			},
		},
		{
			// Modeled on TestReleaseCIRedSettles (releaseci_test.go).
			name: "release_settled, red",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newCIEnv(t)
				e.statuses(50, status(9, "ci / build (push)", "failure"), status(8, "lint", "success"))
				e.minute(3)
				page := e.forge.srv.URL + "/o/r/actions/runs/9"
				it := historyEventItem(t, e.env, evReleaseSettled)
				p := historyPayloadOf(t, it)
				if p.Outcome != "red" || p.CIResult != "red" || p.CIURL != page || p.Commit != releaseM {
					t.Fatalf("the settlement = %+v, want red, the CI answer and its page, and the candidate", p)
				}
				line := []string{"outcome=" + p.Outcome, "commit=" + p.Commit, "ci=" + p.CIResult, "ci_url=" + p.CIURL, "reason=" + p.Reason}
				return e.env, it, historyFacts{
					words:    fmt.Sprintf("release %d settled: red %s: %s", p.Release, releaseFull[:12], p.Reason),
					raw:      line,
					readable: line,
					row:      []string{"settled", "red " + releaseFull[:12] + ": " + p.Reason},
				}
			},
		},
		{
			// Modeled on TestReleaseMergeMovesToCIWait (releasejob_test.go)
			// for the merge that names the issues its commits cite, and on
			// TestReleaseGateAsk's pushesM (releasegate_test.go) for the
			// push that settles the release as released.
			name: "release_settled, released with the issues its commits name",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				e := newCIEnv(t)
				// The first release goes, so the project takes a second.
				e.green()
				e.pushesM()
				next := e.mustRequest()
				rec := mergedRecord(next)
				rec.Issues = &ReleaseIssues{Issues: []ReleaseIssue{{Number: 7, Commits: []ReleaseCommit{{SHA: "0123456789ab", Subject: "fix: it"}}}}, LeftOut: 3}
				b, err := json.Marshal(rec)
				if err != nil {
					t.Fatal(err)
				}
				if ans := e.complete(e.leaseRelease(next), Completion{Result: string(b)}); ans != AnsOK {
					t.Fatalf("complete the merge: %s", ans)
				}
				e.id = next
				e.green()
				e.pushesM()
				it := historyEventItem(t, e.env, evReleaseSettled)
				p := historyPayloadOf(t, it)
				if p.Release != next || p.Outcome != ReleaseReleased || p.Commit != releaseM || p.CommitIssues == nil ||
					len(p.CommitIssues.Issues) != 1 || p.CommitIssues.LeftOut != 3 || p.CIResult != "green" || p.CIURL != gatePage {
					t.Fatalf("the settlement = %+v, want released, the candidate, the commits' issues, the CI answer and its page", p)
				}
				line := []string{
					"outcome=" + p.Outcome, "commit=" + p.Commit, "commit_issues=7:0123456789ab", "commit_issues_left_out=3",
					"ci=" + p.CIResult, "ci_url=" + p.CIURL, "reason=" + p.Reason,
				}
				return e.env, it, historyFacts{
					// The candidate, the commits' issues and the CI answer
					// are the key=value lines'; the words and the row keep
					// the outcome and the reason, which names the candidate.
					words:    fmt.Sprintf("release %d settled: released %s: %s", p.Release, releaseFull[:12], p.Reason),
					raw:      line,
					readable: line,
					row:      []string{"settled", "released " + releaseFull[:12] + ": " + p.Reason},
				}
			},
		},
		{
			// The fixture, as an older engine stored the row: a role's
			// request (caller role, role_id and its address in from) whose
			// notice skipped a recipient, beside the facts a settlement
			// carries.
			name: "stored release_settled of a role's request",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				it := history.Item{Type: history.TypeEvent, ID: 901, Kind: evReleaseSettled, ProjectID: 1, CreatedAt: seedTS,
					Payload: []byte(fmt.Sprintf(`{"release":5,"sha":%q,"caller":"role","role_id":2,"from":"example.invalid/brigada/lead",`+
						`"outcome":"released","reason":"pushed the candidate to main","commit":%q,"land_target":"staging","default_branch":"main",`+
						`"issue_numbers":[12,7],"commit_issues":{"issues":[{"number":7,"commits":[{"sha":"0123456789ab","subject":"fix: it"}]}],"left_out":3},`+
						`"ci_result":"green","ci_url":"https://forge.invalid/o/r/commit/c","notice_skipped":[{"role":"example.invalid/acme/tools","reason":"its project was removed"}]}`,
						releaseFull, releaseM))}
				line := []string{
					"by=role", "from=example.invalid/brigada/lead", "issues=12,7",
					"commit_issues=7:0123456789ab", "commit_issues_left_out=3",
					"ci=green", "ci_url=https://forge.invalid/o/r/commit/c",
					"notice_skipped=example.invalid/acme/tools (its project was removed)",
					"reason=pushed the candidate to main",
				}
				return nil, it, historyFacts{
					words:    "release 5 settled: released " + releaseFull[:12] + ": pushed the candidate to main",
					raw:      line,
					readable: line,
					row:      []string{"settled", "released " + releaseFull[:12] + ": pushed the candidate to main"},
				}
			},
		},
		{
			// The fixture's role row, as the role layer stored a spent
			// tokens_per_turn budget.
			name: "stored role_budget_spent",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				it := history.Item{Type: history.TypeEvent, ID: 902, Kind: "role_budget_spent", ProjectID: 1, CreatedAt: seedTS,
					Payload: []byte(`{"role":"eng","role_id":2,"budget":"tokens_per_turn","threshold":80000,"tokens":91234,"job":9,` +
						`"handback":"STOPPED  tokens_per_turn\nTrigger  91234 of 80000 tokens"}`)}
				line := "role eng budget=tokens_per_turn limit=80000 tokens=91234 job=9"
				// Render prints no key=value of the row: its summary reads
				// none of budget, threshold, tokens or job. The readable
				// line and the bare view's row carry them.
				return nil, it, historyFacts{
					noWords:  true,
					readable: []string{line},
					row:      []string{"budget spent", line},
					handback: "Trigger  91234 of 80000 tokens",
				}
			},
		},
		{
			// The fixture's other role row, a message a role was sent.
			name: "stored role_message",
			drive: func(t *testing.T) (*env, history.Item, historyFacts) {
				it := history.Item{Type: history.TypeEvent, ID: 903, Kind: "role_message", ProjectID: 1, CreatedAt: seedTS,
					Payload: []byte(`{"from":"a/p","role":"eng","kind":"request","conversation":2,"message":3,"ask":"ship it",` +
						`"deadline":"2026-10-13T12:00:00Z","text":"please"}`)}
				line := "request from a/p to eng conversation=2 message=3 ask=ship it deadline=2026-10-13T12:00:00Z: please"
				return nil, it, historyFacts{
					noWords:  true,
					raw:      []string{line},
					readable: []string{line},
					row:      []string{"message", line},
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, it, want := c.drive(t)
			var titles history.Titles
			if e != nil {
				titles = historyTitles(e, it)
			}
			assertHistoryFacts(t, it, titles, want)
			assertFutureFieldIgnored(t, it, titles)
		})
	}
}
