package history

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// goldenItems is one small story: a task's spec, the run's events, the
// worker's answer — the shapes `brigada history` will render.
func goldenItems() []Item {
	return []Item{
		{
			Type: TypeEvent, ID: 1, Kind: "job_created", ProjectID: 7, TaskID: 3, JobID: 11,
			Payload:   []byte(`{"answer":"created","run":1}`),
			CreatedAt: "2026-10-12T12:00:00.000000000Z",
		},
		{
			Type: TypeMessage, ID: 1, Kind: "task_spec", ProjectID: 7, EventID: 1,
			Author:    "engine",
			Content:   "Add a README.\n\nIt should explain:\n" + "- what the tool does\n- how to run it",
			CreatedAt: "2026-10-12T12:00:00.000000000Z",
		},
		{
			Type: TypeEvent, ID: 2, Kind: "job_leased", ProjectID: 7, TaskID: 3, JobID: 11,
			Payload:   []byte(`{"lease":"2-abcd123","owner":2,"attempt":1}`),
			CreatedAt: "2026-10-12T12:00:01.000000000Z",
		},
		{
			Type: TypeEvent, ID: 3, Kind: "job_completed", ProjectID: 7, TaskID: 3, JobID: 11,
			Payload:   []byte(`{"status":"done","lease":"2-abcd123"}`),
			CreatedAt: "2026-10-12T12:04:00.000000000Z",
		},
		{
			Type: TypeMessage, ID: 2, Kind: "worker_result", ProjectID: 7, EventID: 3,
			Author:    "worker",
			Content:   `{"status":"done","summary":"added the README","branch":"task/3-1"}`,
			CreatedAt: "2026-10-12T12:04:00.000000000Z",
		},
		{
			Type: TypeEvent, ID: 4, Kind: "foreman_report", ProjectID: 7, JobID: 12,
			Payload:   []byte(`{"report":"the task's question is answered\nnothing needs you"}`),
			CreatedAt: "2026-10-12T12:05:00.000000000Z",
		},
	}
}

// TestRenderGolden is the plain-text rendering `brigada history` will
// sit on (§9): one line per item, bodies that run over several lines
// indented so items stay readable as blocks.
func TestRenderGolden(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, goldenItems()); err != nil {
		t.Fatalf("render: %v", err)
	}
	golden := filepath.Join("testdata", "timeline.golden")
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read the golden file: %v", err)
	}
	if buf.String() != string(want) {
		t.Errorf("the rendering:\n%s\nwant the golden:\n%s", buf.String(), want)
	}
}

func TestRenderTierBump(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_tier_bumped", Payload: []byte(`{"reason":"fix_rounds spent","tier_asked":"light","tier_served":"standard"}`)}
	if got := summary(it); got != "task tier light -> standard: fix_rounds spent" {
		t.Errorf("summary = %q", got)
	}
}

// TestRenderUnknownClassRecovered: plan recovery's warning for a task
// restored with a class outside the class table names the plan, the
// task and the class.
func TestRenderUnknownClassRecovered(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_class_unknown", TaskID: 901, Payload: []byte(`{"plan":90,"class":"spike"}`)}
	if got := summary(it); got != "plan 90: task 901 restored with unknown class spike: it runs as answer" {
		t.Errorf("summary = %q", got)
	}
}

// TestRenderResumedReview: a re-review's task_reviewing event shows in the
// text timeline as the reason line the engine writes for it, and a fresh
// review after a changes verdict says why it is fresh.
func TestRenderResumedReview(t *testing.T) {
	resumed := Item{Type: TypeEvent, Kind: "task_reviewing", Payload: []byte(`{"status":"reviewing","branch":"brigada/task-1","pick":"resumed","agent":4,"reason":"resumed review: the previous reviewer's session on agent 4"}`)}
	if got := summary(resumed); got != "status=reviewing reason=resumed review: the previous reviewer's session on agent 4" {
		t.Errorf("summary = %q", got)
	}
	fresh := Item{Type: TypeEvent, Kind: "task_reviewing", Payload: []byte(`{"status":"reviewing","reason":"fresh review: the previous reviewer's agent is broken"}`)}
	if got := summary(fresh); got != "status=reviewing reason=fresh review: the previous reviewer's agent is broken" {
		t.Errorf("summary = %q", got)
	}
}

// TestRenderCancelReason: a plan_amend cancel's reason shows through the
// generic payload line, as a retirement's does — the reason verbatim, or
// "no reason given" for a cancel that gave none.
func TestRenderCancelReason(t *testing.T) {
	for _, tc := range []struct{ kind, payload, want string }{
		{"task_cancelled_by_amend", `{"status":"cancelled","plan":3,"reason":"superseded by task 274","caller":"foreman"}`, "status=cancelled reason=superseded by task 274"},
		{"task_cancelled_by_amend", `{"status":"cancelled","plan":3,"reason":"no reason given","caller":"user"}`, "status=cancelled reason=no reason given"},
		{"task_retired", `{"status":"retired","reason":"superseded by task 274","caller":"foreman"}`, "status=retired reason=superseded by task 274"},
		{"task_note_set", `{"note":"use the v2 client","caller":"user"}`, "note=use the v2 client"},
		{"task_note_set", `{"caller":"user"}`, "note=(cleared)"},
	} {
		it := Item{Type: TypeEvent, Kind: tc.kind, Payload: []byte(tc.payload)}
		if got := summary(it); got != tc.want {
			t.Errorf("%s summary = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestRenderEffortBump(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_effort_bumped", Payload: []byte(`{"reason":"no-result","effort_from":"medium","effort_to":"high"}`)}
	if got := summary(it); got != "task effort medium -> high: no-result" {
		t.Errorf("summary = %q", got)
	}
}

// TestRenderHeavyRetry: the ladder's one extra heavy attempt (§8) shows as
// key=value the failed agent's pair, the chosen one's, both ids, the agents
// kept out and the pick's score and cost weight — a pick's vocabulary —
// before every kind's reason and run. RenderReadable's line carries the
// same keys, and an unreadable payload is the raw text, as any kind's is.
func TestRenderHeavyRetry(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_heavy_retry", TaskID: 7, Payload: []byte(heavyRetryPayload)}
	want := "from=claude/opus to=claude/fable agent=5 failed_agent=3 excluded=3,9 score=0.5 weight=10 reason=fix_rounds spent run=2"
	if got := summary(it); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got := summaryOf(it, false); got != want {
		t.Errorf("readable summary = %q, want %q", got, want)
	}
	// As a pick's line leaves out a zero score, an absent weight and no
	// exclusions, so does this one, and an id of 0 adds no key.
	bare := Item{Type: TypeEvent, Kind: "task_heavy_retry", TaskID: 7, Payload: []byte(`{"harness":"claude","model":"fable","from_harness":"claude","from_model":"opus","score":0,"reason":"no-result"}`)}
	if got, want := summary(bare), "from=claude/opus to=claude/fable reason=no-result"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	raw := Item{Type: TypeEvent, Kind: "task_heavy_retry", Payload: []byte(`{not json`)}
	if got := summary(raw); got != `{not json` {
		t.Errorf("summary = %q, want the raw payload", got)
	}
}

// TestRenderLanding: the landing events show the record — the target
// branch, the resulting commit, the push state the gate made, the exact
// push command of gate_push never, and an after_land failure reported
// and never undone (§6.3, §7.1).
func TestRenderLanding(t *testing.T) {
	landed := Item{Type: TypeEvent, Kind: "task_landed", Payload: []byte(`{"status":"done","branch":"main","commit":"9f21ab3","pushed":"local",` +
		`"push_cmd":"git fetch origin refs/brigada/land/main && git push origin FETCH_HEAD:refs/heads/main",` +
		`"after_land_error":"exit 3: after-land boom"}`)}
	want := "branch=main status=done commit=9f21ab3 pushed=local" +
		" push_cmd=git fetch origin refs/brigada/land/main && git push origin FETCH_HEAD:refs/heads/main" +
		" after_land_error=exit 3: after-land boom"
	if got := summary(landed); got != want {
		t.Errorf("task_landed summary = %q, want %q", got, want)
	}
	// A landing whose check was skipped on an identical tree names the
	// job whose check it reused (§7.1), never reading as a missing check.
	reused := Item{Type: TypeEvent, Kind: "task_landed", Payload: []byte(`{"status":"done","branch":"main","commit":"9f21ab3","pushed":"pushed","check_reused_job":41}`)}
	if got, want := summary(reused), "branch=main status=done commit=9f21ab3 pushed=pushed check=skipped on an identical tree, reusing job 41's"; got != want {
		t.Errorf("task_landed summary = %q, want %q", got, want)
	}
	pushed := Item{Type: TypeEvent, Kind: "task_pushed", Payload: []byte(`{"status":"done","branch":"main","commit":"9f21ab3","pushed":"pushed"}`)}
	if got := summary(pushed); got != "branch=main status=done commit=9f21ab3 pushed=pushed" {
		t.Errorf("task_pushed summary = %q", got)
	}
}

// TestRenderStoppedRunFailure: a time-capped or stalled run's task_failed
// names the branch its work sits on and its size against the base
// (§5.6); a failure without them renders as before.
func TestRenderStoppedRunFailure(t *testing.T) {
	for _, tc := range []struct{ payload, want string }{
		{`{"status":"needs_foreman","reason":"time cap","branch":"brigada/task-7","files_changed":3,"lines_added":120,"lines_removed":8}`,
			"status=needs_foreman reason=time cap work=branch brigada/task-7 (3 files changed, +120/-8 against the base)"},
		{`{"status":"needs_foreman","reason":"stalled","branch":"brigada/task-7-salvage-9"}`,
			"status=needs_foreman reason=stalled work=branch brigada/task-7-salvage-9"},
		{`{"status":"needs_foreman","reason":"boom"}`, "status=needs_foreman reason=boom"},
	} {
		it := Item{Type: TypeEvent, Kind: "task_failed", Payload: []byte(tc.payload)}
		if got := summary(it); got != tc.want {
			t.Errorf("task_failed summary = %q, want %q", got, tc.want)
		}
	}
}

// TestStoppedWorkWording: the words and columns top and the history table
// show name the stopped run's branch and size in the history's wording.
func TestStoppedWorkWording(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_failed", TaskID: 7,
		Payload: []byte(`{"branch":"brigada/task-7","files_changed":3,"lines_added":120,"lines_removed":8}`)}
	clock := func(s string) string { return s }
	size := "branch brigada/task-7 (3 files changed, +120/-8 against the base)"
	if got, _ := EventWords(it, clock); got != "#7 failed; the stopped run's work is on "+size {
		t.Errorf("words = %q", got)
	}
	if got, _ := EventColumns(it, clock); got.What != "failed" || got.Subject != size {
		t.Errorf("columns = %+v", got)
	}
}

// TestCheckEnvWorkWording: the task_failed of a run whose check could not
// run (§5.5) names the finished work, never a stopped run's, with the same
// columns and work= as any branch on the event.
func TestCheckEnvWorkWording(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_failed", TaskID: 7,
		Payload: []byte(`{"status":"needs_foreman","reason":"the check could not run: exit 75 on 3 runs","error_kind":"check_env","branch":"brigada/task-7","files_changed":3,"lines_added":120,"lines_removed":8}`)}
	clock := func(s string) string { return s }
	size := "branch brigada/task-7 (3 files changed, +120/-8 against the base)"
	words := "#7 failed; the finished work, not checked, is on " + size
	if got, _ := EventWords(it, clock); got != words {
		t.Errorf("words = %q, want %q", got, words)
	}
	if got, _ := EventColumns(it, clock); got.What != "failed" || got.Subject != size {
		t.Errorf("columns = %+v", got)
	}
	if got, want := summary(it), "status=needs_foreman reason=the check could not run: exit 75 on 3 runs work="+size; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got, want := readableDetail(it, clock), words+": status=needs_foreman reason=the check could not run: exit 75 on 3 runs"; got != want {
		t.Errorf("readable = %q, want %q", got, want)
	}
}

// TestReadableStoppedRunFailure: the readable line names the stopped run's
// branch and size once, in its words.
func TestReadableStoppedRunFailure(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_failed", TaskID: 7,
		Payload: []byte(`{"status":"needs_foreman","reason":"time cap","branch":"brigada/task-7","files_changed":3,"lines_added":120,"lines_removed":8}`)}
	got := readableDetail(it, func(s string) string { return s })
	want := "#7 failed; the stopped run's work is on branch brigada/task-7 (3 files changed, +120/-8 against the base): status=needs_foreman reason=time cap"
	if got != want {
		t.Errorf("readable = %q, want %q", got, want)
	}
}

// TestRenderLeasedToolGrants: a lease event names the task's tool grants (§6.1).
func TestRenderLeasedToolGrants(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "job_leased", Payload: []byte(`{"lease":"abc","tool_grants":["Bash(git merge:*)","Bash(git add:*)"]}`)}
	want := "lease=abc tool_grants=Bash(git merge:*),Bash(git add:*)"
	if got := summary(it); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

// TestRenderLeasedPromptDigests: a lease event names the template and
// the shortened digests of the instruction and skill texts (§9).
func TestRenderLeasedPromptDigests(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "job_leased", Payload: []byte(`{"lease":"abc","prompt":{"template":2,"instructions":"0123456789abcdef","skills":["aaaaaaaaaaaaaaaa","bbbbbbbbbbbbbbbb"]}}`)}
	want := "lease=abc template=2 instructions=0123456789ab skills=aaaaaaaaaaaa,bbbbbbbbbbbb"
	if got := summary(it); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

// TestRenderChangedNeverLands: the warning of a task that never lands but
// changed files names the task, its class, the number of paths and the
// branch.
func TestRenderChangedNeverLands(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "task_changed_never_lands", TaskID: 7, Payload: []byte(`{"class":"answer","branch":"brigada/task-7","count":2}`)}
	if got := summary(it); got != "task 7 (class answer) changed 2 paths on branch brigada/task-7; answer never lands" {
		t.Errorf("summary = %q", got)
	}
	it.Payload = []byte(`{"class":"answer","branch":"brigada/task-7","count":1}`)
	if got := summary(it); got != "task 7 (class answer) changed 1 path on branch brigada/task-7; answer never lands" {
		t.Errorf("summary of one path = %q", got)
	}
}

// TestRenderIssueCheckRefused: brigada history names an
// issue_check_refused's caller, task, numbers and reason (§6.1).
func TestRenderIssueCheckRefused(t *testing.T) {
	it := Item{Type: TypeEvent, Kind: "issue_check_refused",
		Payload: []byte(`{"caller":"plan_create","task_label":"task 2 \"fix\"","issue_numbers":[12],"reason":"issue 12 is closed: name an open issue"}`)}
	want := `caller=plan_create task=task 2 "fix" issues=12 reason=issue 12 is closed: name an open issue`
	if got := summary(it); got != want {
		t.Errorf("summary = %q\nwant %q", got, want)
	}
}
