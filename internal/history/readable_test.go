package history

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/term"
)

const readableStamp = "2026-10-20T15:02:45.123456789Z"

func readableEvent(kind string, task, job int64, payload string) Item {
	return Item{Type: TypeEvent, ID: 1, Kind: kind, ProjectID: 1, TaskID: task, JobID: job,
		Payload: []byte(payload), CreatedAt: readableStamp}
}

func testClock(stamp string) string { return "<" + stamp + ">" }

func TestEventWords(t *testing.T) {
	tests := []struct {
		name string
		item Item
		want string
	}{
		{"plan_done", readableEvent("plan_done", 0, 0, `{"plan":99,"status":"done"}`), "plan #99 done"},
		{"plan_done without a plan", readableEvent("plan_done", 0, 0, `{}`), "plan done"},
		{"plan_approved", readableEvent("plan_approved", 0, 0, `{"plan":7,"status":"active"}`), "plan #7 approved"},
		{"plan_awaiting_approval", readableEvent("plan_awaiting_approval", 0, 0, `{"plan":8}`), "plan #8 awaiting approval"},
		{"task_done", readableEvent("task_done", 3, 0, `{"status":"done"}`), "#3 done"},
		{"task_landed", readableEvent("task_landed", 328, 0, `{"pushed":"pushed"}`), "#328 landed"},
		{"task_landed no push state", readableEvent("task_landed", 328, 0, ``), "#328 landed"},
		{"task_landed waiting", readableEvent("task_landed", 328, 0, `{"pushed":"waiting"}`), "#328 landed, push waits"},
		{"task_landed local", readableEvent("task_landed", 328, 0, `{"pushed":"local"}`), "#328 landed, push waits"},
		{"task_landed check reused", readableEvent("task_landed", 328, 0, `{"pushed":"pushed","check_reused_job":41}`),
			"#328 landed; check skipped on an identical tree, reusing job 41's"},
		{"task_landed waiting check reused", readableEvent("task_landed", 328, 0, `{"pushed":"waiting","check_reused_job":41}`),
			"#328 landed, push waits; check skipped on an identical tree, reusing job 41's"},
		{"task_pushed", readableEvent("task_pushed", 328, 0, `{}`), "#328 pushed"},
		{"task_failed", readableEvent("task_failed", 4, 0, `{"status":"failed"}`), "#4 failed"},
		{"task_land_failed", readableEvent("task_land_failed", 4, 0, `{"reason":"conflict"}`), "#4 land failed"},
		{"review approve", readableEvent("review_verdict", 0, 9, `{"status":"approve","branch":"fix/x"}`), "review approve fix/x"},
		{"review changes", readableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x"}`), "review changes fix/x"},
		{"review no verdict", readableEvent("review_verdict", 0, 9, `{"status":"no_verdict"}`), "review no verdict"},
		{"agent_broken", readableEvent("agent_broken", 0, 0, `{"harness":"codex","model":"gpt-5","reason":"auth"}`), "codex/gpt-5 broken"},
		{"agent_recovered", readableEvent("agent_recovered", 0, 0, `{"harness":"codex","model":"gpt-5"}`), "codex/gpt-5 recovered"},
		{"agent_cooling", readableEvent("agent_cooling", 3, 5, `{"account":"work","until":"U"}`), "work cooling until <U>"},
		{"agent_cooling without a deadline", readableEvent("agent_cooling", 3, 5, `{"account":"work"}`), "work cooling"},
		{"agent_cooling names the scope", readableEvent("agent_cooling", 3, 5, `{"account":"work","quota_scope":"opencode/zai-coding-plan","until":"U"}`), "opencode/zai-coding-plan cooling until <U>"},
		{"foreman_report", readableEvent("foreman_report", 0, 41, `{"report":"all landed"}`), "report #41"},
		{"foreman_turn_moved", readableEvent("foreman_turn_moved", 0, 41, `{"harness":"codex","model":"default","from_harness":"claude","from_model":"opus"}`), "foreman turn #41 moved claude/opus to codex/default"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := EventWords(tt.item, testClock)
			if !ok || got != tt.want {
				t.Errorf("EventWords = %q, %v, want %q", got, ok, tt.want)
			}
		})
	}
	for _, out := range []Item{
		{Type: TypeMessage, ID: 1, Kind: "worker_result", Author: "worker", Content: `{"status":"done"}`, CreatedAt: readableStamp},
		{Type: TypeMessage, ID: 2, Kind: "task_done", Author: "worker", CreatedAt: readableStamp},
		readableEvent("job_created", 3, 5, `{"branch":"task/3-1"}`),
		readableEvent("job_leased", 3, 5, `{}`),
		readableEvent("job_cap_held", 3, 5, `{}`),
		readableEvent("job_agent_picked", 3, 5, `{}`),
		readableEvent("task_running", 3, 0, `{}`),
		readableEvent("review_changes", 3, 0, `{}`),
	} {
		if words, ok := EventWords(out, testClock); ok {
			t.Errorf("%s %s is worded as %q", out.Type, out.Kind, words)
		}
	}
}

func renderReadable(t *testing.T, items []Item) string {
	t.Helper()
	var b bytes.Buffer
	if err := RenderReadable(&b, items, time.UTC); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestRenderReadableTimeZone(t *testing.T) {
	loc := time.FixedZone("x", 2*3600)
	items := []Item{readableEvent("task_done", 3, 0, `{}`), {Type: TypeEvent, Kind: "task_done", TaskID: 4, CreatedAt: "garbage"}}
	var detail bytes.Buffer
	if err := RenderReadable(&detail, items, loc); err != nil {
		t.Fatal(err)
	}
	if want := "10-20 17:02 #3 done\ngarbage #4 done\n"; detail.String() != want {
		t.Errorf("detail got %q, want %q", detail.String(), want)
	}
	var rows []TableRow
	for _, it := range items {
		row, ok := EventRow(it, loc, Titles{})
		if !ok {
			t.Fatalf("%s is not a row", it.Kind)
		}
		rows = append(rows, row)
	}
	var table bytes.Buffer
	if err := WriteTable(&table, rows, FitWidths(rows), term.Style{}); err != nil {
		t.Fatal(err)
	}
	if want := "10-20 17:02  task  #3  done\ngarbage      task  #4  done\n"; table.String() != want {
		t.Errorf("table got %q, want %q", table.String(), want)
	}
}

func TestRenderReadableDetail(t *testing.T) {
	findings := strings.Repeat("finding line that runs long\n", 400) // past 4 KB
	result := `{"status":"done","summary":"Did it.\nTwo lines.","question":"which?","discoveries":"a quirk","commit_message":"feat: x"}`
	items := []Item{
		{Type: TypeMessage, ID: 1, Kind: "task_spec", Author: "foreman", Content: "Spec line one.\nSpec line two.", CreatedAt: readableStamp},
		readableEvent("job_leased", 3, 5, `{"lease":"abc"}`),
		{Type: TypeMessage, ID: 3, Kind: "worker_result", Author: "worker", Content: result, CreatedAt: readableStamp},
		{Type: TypeMessage, ID: 4, Kind: "worker_result", Author: "worker", Content: "not json at all", CreatedAt: readableStamp},
		readableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x","findings":`+quote(findings)+`}`),
		readableEvent("foreman_report", 0, 12, `{"report":"All landed.\nSecond line."}`),
		readableEvent("task_asked", 3, 5, `{"question":"which way?"}`),
	}
	got := renderReadable(t, items)
	for _, want := range []string{
		"10-20 15:02 foreman task spec: Spec line one.\n  Spec line two.\n",
		"10-20 15:02 job 5 job leased: lease=abc\n",
		"10-20 15:02 worker worker result: status=done\n  summary=Did it.\n  Two lines.\n  question=which?\n  discoveries=a quirk\n  commit_message=feat: x\n",
		"worker worker result: not json at all\n",
		"10-20 15:02 job 9 review changes fix/x: branch=fix/x status=changes findings=finding line that runs long\n  finding line",
		"10-20 15:02 report #12: report=All landed.\n  Second line.\n",
		"10-20 15:02 job 5 task asked: question=which way?\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("detail view lacks %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "finding line that runs long"); n != 400 {
		t.Errorf("findings printed %d lines, want 400 whole", n)
	}
	if strings.Contains(got, `{"status"`) || strings.Contains(got, ".123456789") {
		t.Errorf("detail view shows JSON or nanoseconds:\n%s", got)
	}
}

func TestRenderReadableDetailKeepsRaw(t *testing.T) {
	// --raw is Render, findings absent as today.
	it := readableEvent("review_verdict", 0, 9, `{"status":"changes","findings":"secret text"}`)
	var b bytes.Buffer
	if err := Render(&b, []Item{it}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "secret text") {
		t.Errorf("Render changed: %s", b.String())
	}
}

func quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}

// TestEventColumns: the columns of every allowlisted kind, and the same
// allowlist as EventWords for every kind, allowlisted or not, and for a
// message of an allowlisted kind's name.
func TestEventColumns(t *testing.T) {
	tests := []struct {
		item Item
		want EventCols
	}{
		{readableEvent("plan_done", 12, 0, `{"plan":99}`), EventCols{Kind: "plan", Number: 99, What: "done"}},
		{readableEvent("plan_done", 12, 0, `{}`), EventCols{Kind: "plan", What: "done"}},
		{readableEvent("plan_approved", 0, 0, `{"plan":7}`), EventCols{Kind: "plan", Number: 7, What: "approved"}},
		{readableEvent("plan_awaiting_approval", 5, 0, `{"plan":8}`), EventCols{Kind: "plan", Number: 8, What: "awaiting approval"}},
		{readableEvent("task_done", 3, 0, `{}`), EventCols{Kind: "task", Number: 3, What: "done"}},
		{readableEvent("task_done", 0, 0, `{}`), EventCols{Kind: "task", What: "done"}},
		{readableEvent("task_landed", 3, 0, `{"pushed":"pushed"}`), EventCols{Kind: "task", Number: 3, What: "landed"}},
		{readableEvent("task_landed", 3, 0, `{"pushed":"local"}`), EventCols{Kind: "task", Number: 3, What: "landed, push waits"}},
		{readableEvent("task_landed", 3, 0, `{"pushed":"pushed","check_reused_job":41}`),
			EventCols{Kind: "task", Number: 3, What: "landed", Subject: "check skipped on an identical tree, reusing job 41's"}},
		{readableEvent("task_pushed", 3, 0, `{}`), EventCols{Kind: "task", Number: 3, What: "pushed"}},
		{readableEvent("task_failed", 3, 0, `{}`), EventCols{Kind: "task", Number: 3, What: "failed"}},
		{readableEvent("task_land_failed", 3, 0, `{}`), EventCols{Kind: "task", Number: 3, What: "land failed"}},
		{readableEvent("review_verdict", 3, 9, `{"status":"approve","branch":"fix/x"}`), EventCols{Kind: "review", Number: 3, What: "approve", Subject: "fix/x"}},
		{readableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x"}`), EventCols{Kind: "review", What: "changes", Subject: "fix/x"}},
		{readableEvent("review_verdict", 0, 9, `{}`), EventCols{Kind: "review", What: "no verdict"}},
		{readableEvent("agent_broken", 0, 0, `{"harness":"codex","model":"gpt-5"}`), EventCols{Kind: "agent", What: "broken", Subject: "codex/gpt-5"}},
		{readableEvent("agent_recovered", 0, 0, `{"harness":"codex","model":"gpt-5"}`), EventCols{Kind: "agent", What: "recovered", Subject: "codex/gpt-5"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work","until":"U"}`), EventCols{Kind: "agent", What: "cooling", Subject: "work until <U>"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work"}`), EventCols{Kind: "agent", What: "cooling", Subject: "work"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work","quota_scope":"zai"}`), EventCols{Kind: "agent", What: "cooling", Subject: "zai"}},
		{readableEvent("foreman_report", 0, 41, `{}`), EventCols{Kind: "report", What: "#41"}},
		{readableEvent("retro_offered", 0, 0, `{"tasks":[12,14]}`), EventCols{Kind: "retro", What: "offered", Subject: "#12, #14"}},
		{readableEvent("retro_apply_failed", 0, 0, `{}`), EventCols{Kind: "retro", What: "apply failed"}},
		{readableEvent("retro_declined", 0, 0, `{"tasks":[12]}`), EventCols{Kind: "retro", What: "declined", Subject: "#12"}},
		{readableEvent("retro_declined", 0, 0, `{"reason":"not now"}`), EventCols{Kind: "retro", What: "declined", Subject: "not now"}},
		{readableEvent("retro_marked", 12, 0, `{"reason":"the texts\nmisled"}`), EventCols{Kind: "retro", Number: 12, What: "marked", Subject: "the texts misled"}},
		{readableEvent("foreman_turn_moved", 0, 41, `{"harness":"codex","model":"default","from_harness":"claude","from_model":"opus"}`),
			EventCols{Kind: "foreman", What: "turn moved", Subject: "claude/opus to codex/default"}},
	}
	for _, tt := range tests {
		got, ok := EventColumns(tt.item, testClock)
		if !ok || got != tt.want {
			t.Errorf("%s: EventColumns = %+v, %v, want %+v", tt.item.Kind, got, ok, tt.want)
		}
	}
	for _, kind := range []string{"plan_done", "plan_approved", "plan_awaiting_approval", "task_done", "task_landed",
		"task_pushed", "task_failed", "task_land_failed", "review_verdict", "agent_broken", "agent_recovered",
		"agent_cooling", "foreman_report", "foreman_turn_moved", "retro_offered", "retro_lapsed", "retro_applied",
		"retro_declined", "retro_marked", "retro_apply_failed", "retro_outside", "job_created", "job_leased", "task_running", "review_changes", "nonsense", ""} {
		for _, typ := range []string{TypeEvent, TypeMessage} {
			it := Item{Type: typ, Kind: kind, CreatedAt: readableStamp}
			_, wordsOK := EventWords(it, testClock)
			_, colsOK := EventColumns(it, testClock)
			if wordsOK != colsOK {
				t.Errorf("%s %s: EventWords says %v, EventColumns %v", typ, kind, wordsOK, colsOK)
			}
		}
	}
}

// TestRenderReadablePinsEveryKind pins history's output for every
// allowlisted kind with literal lines, so a change to the column words top
// reads cannot move what `brigada history` prints.
func TestRenderReadablePinsEveryKind(t *testing.T) {
	tests := []struct {
		item Item
		bare string
		all  string
	}{
		{readableEvent("plan_done", 12, 0, `{"plan":99,"status":"done"}`), "10-20 15:02  plan  #99  done", "10-20 15:02 plan #99 done: status=done"},
		{readableEvent("plan_done", 12, 0, `{"status":"done"}`), "10-20 15:02  plan  done", "10-20 15:02 plan done: status=done"},
		{readableEvent("plan_approved", 0, 0, `{"plan":7,"status":"active"}`), "10-20 15:02  plan  #7  approved", "10-20 15:02 plan #7 approved: status=active"},
		{readableEvent("plan_awaiting_approval", 0, 0, `{"plan":8}`), "10-20 15:02  plan  #8  awaiting approval", "10-20 15:02 plan #8 awaiting approval"},
		{readableEvent("task_done", 3, 0, `{"status":"done"}`), "10-20 15:02  task  #3  done", "10-20 15:02 #3 done: status=done"},
		{readableEvent("task_landed", 328, 0, `{"pushed":"waiting","branch":"main","commit":"abc123"}`),
			"10-20 15:02  task  #328  landed, push waits  abc123", "10-20 15:02 #328 landed, push waits: branch=main commit=abc123 pushed=waiting"},
		{readableEvent("task_landed", 329, 0, `{"pushed":"pushed"}`), "10-20 15:02  task  #329  landed", "10-20 15:02 #329 landed: pushed=pushed"},
		{readableEvent("task_pushed", 328, 0, `{"branch":"main"}`), "10-20 15:02  task  #328  pushed", "10-20 15:02 #328 pushed: branch=main"},
		{readableEvent("task_failed", 4, 0, `{"status":"failed"}`), "10-20 15:02  task  #4  failed", "10-20 15:02 #4 failed: status=failed"},
		{readableEvent("task_land_failed", 4, 0, `{"reason":"conflict"}`), "10-20 15:02  task  #4  land failed", "10-20 15:02 #4 land failed: reason=conflict"},
		{readableEvent("review_verdict", 3, 9, `{"status":"approve","branch":"fix/x"}`), "10-20 15:02  review  #3  approve", "10-20 15:02 job 9 review approve fix/x: branch=fix/x status=approve"},
		{readableEvent("review_verdict", 3, 9, `{"status":"changes","branch":"fix/x"}`), "10-20 15:02  review  #3  changes", "10-20 15:02 job 9 review changes fix/x: branch=fix/x status=changes"},
		{readableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x"}`), "10-20 15:02  review  changes  fix/x · job 9", "10-20 15:02 job 9 review changes fix/x: branch=fix/x status=changes"},
		{readableEvent("review_verdict", 0, 9, `{"status":"no_verdict"}`), "10-20 15:02  review  no verdict  job 9", "10-20 15:02 job 9 review no verdict: status=no_verdict"},
		{readableEvent("agent_broken", 0, 0, `{"harness":"codex","model":"gpt-5","reason":"auth"}`), "10-20 15:02  agent  broken  codex/gpt-5", "10-20 15:02 codex/gpt-5 broken: reason=auth"},
		{readableEvent("agent_recovered", 0, 0, `{"harness":"codex","model":"gpt-5"}`), "10-20 15:02  agent  recovered  codex/gpt-5", "10-20 15:02 codex/gpt-5 recovered"},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work","until":"2026-10-20T16:04:00.000000000Z"}`), "10-20 15:02  agent  cooling  work until 10-20 16:04", "10-20 15:02 work cooling until 10-20 16:04"},
		{readableEvent("foreman_report", 0, 41, `{"report":"all landed"}`), "10-20 15:02  report  #41", "10-20 15:02 report #41: report=all landed"},
		{readableEvent("foreman_turn_moved", 0, 41, `{"harness":"codex","model":"default","from_harness":"claude","from_model":"opus"}`),
			"10-20 15:02  foreman  turn moved  claude/opus to codex/default",
			"10-20 15:02 foreman turn #41 moved claude/opus to codex/default"},
		{readableEvent("retro_offered", 0, 0, `{"plan":5,"tasks":[12,14],"count":3,"reason":"task 12 \"fix the parser\"; skills: go; flags: needs_help, discoveries\ntask 14 \"docs\"; skills: none; flags: fix_rounds"}`),
			"10-20 15:02  retro  offered  #12 needs_help, discoveries; #14 fix_rounds",
			"10-20 15:02 retro offered #12 needs_help, discoveries; #14 fix_rounds: plan=5 tasks=12,14 count=3 reason=task 12 \"fix the parser\"; skills: go; flags: needs_help, discoveries\n  task 14 \"docs\"; skills: none; flags: fix_rounds"},
		{readableEvent("retro_lapsed", 0, 0, `{"plan":6,"tasks":[12,14]}`), "10-20 15:02  retro  lapsed  #12, #14", "10-20 15:02 retro lapsed #12, #14: plan=6 tasks=12,14"},
		{readableEvent("retro_declined", 0, 0, `{"tasks":[12,14],"reason":"a flaky runner,\nnow fixed"}`),
			"10-20 15:02  retro  declined  #12, #14: a flaky runner, now fixed",
			"10-20 15:02 retro declined #12, #14: a flaky runner, now fixed: tasks=12,14 reason=a flaky runner,\n  now fixed"},
		{readableEvent("retro_marked", 12, 0, `{"reason":"the texts misled\nthe worker"}`),
			"10-20 15:02  retro  #12  marked  the texts misled the worker",
			"10-20 15:02 retro marked #12: the texts misled the worker: reason=the texts misled\n  the worker"},
		{readableEvent("retro_applied", 20, 0, `{"commit":"c0ffee1234567890","reason":"applied instructions.worker, skill.triage","retro_texts":[{"key":"instructions.worker","old":"aaaaaaaaaaaaaaaa","new":"bbbbbbbbbbbbbbbb"},{"key":"skill.triage","new":"cccccccccccccccc"}]}`),
			"10-20 15:02  retro  applied  c0ffee1 instructions.worker, skill.triage",
			"10-20 15:02 retro applied c0ffee1 instructions.worker, skill.triage: commit=c0ffee1234567890 texts=instructions.worker:aaaaaaaaaaaa->bbbbbbbbbbbb,skill.triage:(new)->cccccccccccc reason=applied instructions.worker, skill.triage"},
		{readableEvent("retro_apply_failed", 20, 0, `{"commit":"c0ffee1234567890","reason":"the retro's texts were not applied: the landing carried no texts for the retro"}`),
			"10-20 15:02  retro  apply failed  c0ffee1",
			"10-20 15:02 retro apply failed c0ffee1: commit=c0ffee1234567890 reason=the retro's texts were not applied: the landing carried no texts for the retro"},
		{readableEvent("retro_outside", 20, 0, `{"outside":[{"about":"agent","tasks":[12],"text":"drops\nlines"},{"about":"project","tasks":[12,14],"text":"slow check"}],"count":1,"not_reviewed":true}`),
			"10-20 15:02  retro  #20  outside, not reviewed  agent #12: drops lines; project #12, #14: slow check; 1 dropped",
			"10-20 15:02 retro outside, not reviewed #20: agent #12: drops lines; project #12, #14: slow check; 1 dropped: outside=agent #12: drops lines; project #12, #14: slow check dropped=1 not_reviewed=true"},
		{readableEvent("retro_outside", 20, 0, `{"withdrawn":true}`),
			"10-20 15:02  retro  #20  outside withdrawn",
			"10-20 15:02 retro outside withdrawn #20: withdrawn=true"},
	}
	for _, tt := range tests {
		var b bytes.Buffer
		if err := RenderReadable(&b, []Item{tt.item}, time.UTC); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSuffix(b.String(), "\n"); got != tt.all {
			t.Errorf("%s detail: line = %q, want %q", tt.item.Kind, got, tt.all)
		}
		row, ok := EventRow(tt.item, time.UTC, Titles{})
		if !ok {
			t.Fatalf("%s is not a row", tt.item.Kind)
		}
		if got := row.Line(FitWidths([]TableRow{row}), term.Style{}); got != tt.bare {
			t.Errorf("%s table: line = %q, want %q", tt.item.Kind, got, tt.bare)
		}
	}
}
