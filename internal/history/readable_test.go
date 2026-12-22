package history

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

const readableStamp = "2026-10-20T15:02:45.123456789Z"

func readableEvent(kind string, task, job int64, payload string) Item {
	return Item{Type: TypeEvent, ID: 1, Kind: kind, ProjectID: 1, TaskID: task, JobID: job,
		Payload: []byte(payload), CreatedAt: readableStamp}
}

func testClock(stamp string) string { return "<" + stamp + ">" }

// heavyRetryPayload is a task_heavy_retry as the engine stores it (§8): the
// ladder's extra attempt queued on agent 5 (claude/fable) after agent 3
// (claude/opus) failed, with agents 3 and 9 kept out of the new job.
const heavyRetryPayload = `{"agent":5,"harness":"claude","model":"fable","failed_agent":3,"from_harness":"claude","from_model":"opus",` +
	`"exclude_agents":[3,9],"score":0.5,"weight":10,"reason":"fix_rounds spent","run":2}`

func TestEventWords(t *testing.T) {
	tests := []struct {
		name string
		item Item
		want string
	}{
		{"default_branch_corrected", readableEvent("default_branch_corrected", 0, 0, `{"from_branch":"main","branch":"master","caller":"alice"}`), "project default branch corrected from main to master by alice"},
		{"plan_done", readableEvent("plan_done", 0, 0, `{"plan":99,"status":"done"}`), "plan #99 done"},
		{"plan_done without a plan", readableEvent("plan_done", 0, 0, `{}`), "plan done"},
		{"plan_approved", readableEvent("plan_approved", 0, 0, `{"plan":7,"status":"active"}`), "plan #7 approved"},
		{"plan_approved by a requester", readableEvent("plan_approved", 0, 0, `{"plan":7,"status":"active","by":"ops@example","request":5}`),
			"plan #7 approved by ops@example, requester of delivery request 5"},
		{"plan_rejected by a requester", readableEvent("plan_rejected", 0, 0, `{"plan":7,"status":"cancelled","by":"ops@example","request":5,"reason":"not\nneeded"}`),
			"plan #7 rejected by ops@example, requester of delivery request 5: not needed"},
		{"plan_reviewed", readableEvent("plan_reviewed", 0, 9, `{"plan":7,"status":"approve","version":3}`), "plan #7 reviewed approve, version 3"},
		{"plan_reviewed without a version", readableEvent("plan_reviewed", 0, 0, `{"plan":7,"status":"no_verdict"}`), "plan #7 reviewed no verdict"},
		{"plan_awaiting_approval", readableEvent("plan_awaiting_approval", 0, 0, `{"plan":8}`), "plan #8 awaiting approval"},
		{"issue_check_refused", readableEvent("issue_check_refused", 0, 0, `{"caller":"plan_create","task_label":"task 2 \"fix\"","issue_numbers":[12],"reason":"issue 12 is closed: name an open issue"}`),
			`issue check refused: plan_create task 2 "fix": issue 12 is closed: name an open issue`},
		{"issue_check_refused on an amend", readableEvent("issue_check_refused", 0, 0, `{"caller":"plan_amend","plan":7,"reason":"the project's require_issue or a task changed during this call; call again"}`),
			"issue check refused on plan #7: plan_amend: the project's require_issue or a task changed during this call; call again"},
		{"drain_abandoned", readableEvent("drain_abandoned", 0, 0, "{\"since\":\"2026-11-09T10:00:00.000000000Z\",\"count\":2,\"reason\":\"a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`\"}"), "engine drain abandoned: a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"},
		{"release_requested by a role", readableEvent("release_requested", 0, 0, `{"caller":"role","role":"lead","role_id":4,"from":"example.invalid/a/lead","release":5,"sha":"0123456789abcdef0123","issue_numbers":[12,14]}`),
			"release 5 requested: 0123456789ab by example.invalid/a/lead, issues 12, 14"},
		{"release_requested by the user", readableEvent("release_requested", 0, 0, `{"caller":"user","release":5,"sha":"0123abc"}`),
			"release 5 requested: 0123abc by the user"},
		{"release_approved", readableEvent("release_approved", 0, 0, `{"caller":"user","release":5,"sha":"0123456789abcdef0123"}`),
			"release 5 approved: 0123456789ab by the user"},
		{"release_rejected", readableEvent("release_rejected", 0, 0, `{"caller":"user","release":5,"sha":"0123abc"}`),
			"release 5 rejected: 0123abc by the user"},
		{"release_merge_made", readableEvent("release_merge_made", 0, 41, `{"release":5,"sha":"0123456789abcdef0123","commit":"fedcba9876543210fedc","branch":"brigada/release/5"}`),
			"release 5 candidate made: fedcba987654 on brigada/release/5 for 0123456789ab"},
		{"release_ci green", readableEvent("release_ci", 0, 0, `{"release":5,"sha":"0123456789abcdef0123","commit":"fedcba9876543210fedc","outcome":"green","ci_url":"https://forge.invalid/c"}`),
			"release 5 CI green: fedcba987654 https://forge.invalid/c"},
		{"release_ci red", readableEvent("release_ci", 0, 0, `{"release":5,"commit":"fedcba9876543210fedc","outcome":"red","ci_url":"https://forge.invalid/r","reason":"lint: failure (https://forge.invalid/r)"}`),
			"release 5 CI red: fedcba987654: lint: failure (https://forge.invalid/r)"},
		{"release_ci error", readableEvent("release_ci", 0, 0, `{"release":5,"commit":"fedcba9876543210fedc","outcome":"error","reason":"HTTP 403"}`),
			"release 5 CI unreadable: fedcba987654: HTTP 403"},
		{"release_held", readableEvent("release_held", 0, 0, `{"release":5,"sha":"0123456789abcdef0123","default_branch":"main","reason":"gate_release is now never"}`),
			"release 5 held: 0123456789ab to main: gate_release is now never"},
		{"release_after", readableEvent("release_after", 0, 41, `{"release":5,"commit":"fedcba9876543210fedc","after_release":"failed: exit 3: no\nroute"}`),
			"release 5 after_release: fedcba987654: failed: exit 3: no route"},
		{"release_settled", readableEvent("release_settled", 0, 41, `{"caller":"user","release":5,"sha":"0123456789abcdef0123","outcome":"not_on_target","reason":"commit x is not\nin staging"}`),
			"release 5 settled: not on target 0123456789ab: commit x is not in staging"},
		{"release_settled after an unclear push", readableEvent("release_settled", 0, 0, `{"caller":"user","release":5,"sha":"0123abc","commit":"fedcba9876543210fedc","default_branch":"main","outcome":"rejected","push_unclear":true,"reason":"rejected by the user"}`),
			"release 5 settled: rejected 0123abc: main may already hold fedcba987654: rejected by the user"},
		{"release_settled push_refused after an unclear push", readableEvent("release_settled", 0, 0, `{"caller":"user","release":5,"sha":"0123abc","commit":"fedcba9","default_branch":"main","outcome":"push_refused","push_unclear":true,"reason":"main is gone; an earlier push may have reached main with the candidate fedcba9"}`),
			"release 5 settled: push refused 0123abc: main is gone; an earlier push may have reached main with the candidate fedcba9"},
		{"sync_landed, a merge", readableEvent("sync_landed", 0, 41, `{"branch":"staging","commit":"fedcba9876543210fedc","pushed":"waiting","count":3}`),
			"sync merge waits: staging@fedcba987654"},
		{"sync_landed, a fast-forward", readableEvent("sync_landed", 0, 41, `{"branch":"staging","commit":"fedcba9876543210fedc","pushed":"waiting","count":3,"outcome":"fast_forwarded"}`),
			"sync fast-forward waits: staging@fedcba987654"},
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
		{"task_changed_never_lands", readableEvent("task_changed_never_lands", 4, 0, `{"class":"answer","branch":"fix/x","count":2}`), "#4 changed 2 paths, never lands fix/x"},
		{"task_changed_never_lands one path", readableEvent("task_changed_never_lands", 4, 0, `{"class":"answer","branch":"fix/x","count":1}`), "#4 changed 1 path, never lands fix/x"},
		{"task_heavy_retry", readableEvent("task_heavy_retry", 7, 0, heavyRetryPayload), "#7 heavy retry on claude/fable after claude/opus failed: fix_rounds spent"},
		{"task_heavy_retry, the reason on one line", readableEvent("task_heavy_retry", 7, 0, `{"harness":"claude","model":"fable","from_harness":"claude","from_model":"opus","reason":"fix_rounds spent:\nFAIL TestBoom"}`),
			"#7 heavy retry on claude/fable after claude/opus failed: fix_rounds spent: FAIL TestBoom"},
		{"task_heavy_retry without a reason", readableEvent("task_heavy_retry", 7, 0, `{"harness":"claude","model":"fable","from_harness":"claude","from_model":"opus"}`),
			"#7 heavy retry on claude/fable after claude/opus failed"},
		{"review approve", readableEvent("review_verdict", 0, 9, `{"status":"approve","branch":"fix/x"}`), "review approve fix/x"},
		{"review changes", readableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x"}`), "review changes fix/x"},
		{"review no verdict", readableEvent("review_verdict", 0, 9, `{"status":"no_verdict"}`), "review no verdict"},
		{"agent_broken", readableEvent("agent_broken", 0, 0, `{"harness":"codex","model":"gpt-5","reason":"auth"}`), "codex/gpt-5 broken"},
		{"agent_recovered", readableEvent("agent_recovered", 0, 0, `{"harness":"codex","model":"gpt-5"}`), "codex/gpt-5 recovered"},
		{"agent_cooling", readableEvent("agent_cooling", 3, 5, `{"account":"work","until":"U"}`), "work cooling until <U>"},
		{"agent_cooling without a deadline", readableEvent("agent_cooling", 3, 5, `{"account":"work"}`), "work cooling"},
		{"agent_cooling names the scope", readableEvent("agent_cooling", 3, 5, `{"account":"work","quota_scope":"opencode/zai-coding-plan","until":"U"}`), "opencode/zai-coding-plan cooling until <U>"},
		{"agent_cooling names one model", readableEvent("agent_cooling", 3, 5, `{"account":"work","quota_scope":"claude","cooling_model":"opus","until":"U"}`), "claude (opus) cooling until <U>"},
		{"foreman_report", readableEvent("foreman_report", 0, 41, `{"report":"all landed"}`), "report #41"},
		{"foreman_turn_moved", readableEvent("foreman_turn_moved", 0, 41, `{"harness":"codex","model":"default","from_harness":"claude","from_model":"opus"}`), "foreman turn #41 moved claude/opus to codex/default"},
		{"role_schedule_message", readableEvent("role_schedule_message", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","missed":3,"text":"Write the\ndigest.","source":"schedule t, due 2026-10-13T09:00:00Z, fired late (3 later times missed)"}`),
			"role ea schedule message entry=t due=2026-10-13T09:00:00Z missed=3"},
		{"role_scheduled", readableEvent("role_scheduled", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","missed":3,"outcome":"woken","job":41,"schedule_message":7}`),
			"role ea scheduled entry=t due=2026-10-13T09:00:00Z missed=3 outcome=woken job=41"},
		{"role_schedule_delivered", readableEvent("role_schedule_delivered", 0, 0, `{"role":"ea","role_id":2,"entry":"t","job":43,"schedule_message":7}`),
			"role ea schedule delivered entry=t job=43 message=7"},
		{"role_scheduled error", readableEvent("role_scheduled", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","outcome":"error","reason":"wake role free/ea: read the definition"}`),
			"role ea scheduled entry=t due=2026-10-13T09:00:00Z outcome=error"},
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
		{readableEvent("default_branch_corrected", 0, 0, `{"from_branch":"main","branch":"master","caller":"alice"}`), EventCols{Kind: "project", What: "default branch corrected", Subject: "from main to master by alice"}},
		{readableEvent("plan_done", 12, 0, `{"plan":99}`), EventCols{Kind: "plan", Number: 99, What: "done"}},
		{readableEvent("plan_done", 12, 0, `{}`), EventCols{Kind: "plan", What: "done"}},
		{readableEvent("plan_approved", 0, 0, `{"plan":7}`), EventCols{Kind: "plan", Number: 7, What: "approved"}},
		{readableEvent("plan_approved", 0, 0, `{"plan":7,"by":"ops","request":5}`), EventCols{Kind: "plan", Number: 7, What: "approved by ops, requester of delivery request 5"}},
		{readableEvent("plan_rejected", 0, 0, `{"plan":7,"by":"ops","request":5,"reason":"not needed"}`),
			EventCols{Kind: "plan", Number: 7, What: "rejected by ops, requester of delivery request 5: not needed"}},
		{readableEvent("plan_reviewed", 0, 9, `{"plan":7,"status":"changes","version":3}`), EventCols{Kind: "plan", Number: 7, What: "reviewed changes, version 3"}},
		{readableEvent("plan_reviewed", 0, 0, `{"plan":7,"status":"skipped"}`), EventCols{Kind: "plan", Number: 7, What: "reviewed skipped"}},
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
		{readableEvent("task_changed_never_lands", 3, 0, `{"branch":"fix/x","count":1}`),
			EventCols{Kind: "task", Number: 3, What: "changed 1 path, never lands", Subject: "fix/x"}},
		{readableEvent("task_heavy_retry", 7, 0, heavyRetryPayload),
			EventCols{Kind: "task", Number: 7, What: "heavy retry", Subject: "claude/fable after claude/opus failed: fix_rounds spent"}},
		{readableEvent("task_heavy_retry", 7, 0, `{"harness":"claude","model":"fable","from_harness":"claude","from_model":"opus","reason":"fix_rounds spent:\nFAIL TestBoom"}`),
			EventCols{Kind: "task", Number: 7, What: "heavy retry", Subject: "claude/fable after claude/opus failed: fix_rounds spent: FAIL TestBoom"}},
		{readableEvent("review_verdict", 3, 9, `{"status":"approve","branch":"fix/x"}`), EventCols{Kind: "review", Number: 3, What: "approve", Subject: "fix/x"}},
		{readableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x"}`), EventCols{Kind: "review", What: "changes", Subject: "fix/x"}},
		{readableEvent("review_verdict", 0, 9, `{}`), EventCols{Kind: "review", What: "no verdict"}},
		{readableEvent("agent_broken", 0, 0, `{"harness":"codex","model":"gpt-5"}`), EventCols{Kind: "agent", What: "broken", Subject: "codex/gpt-5"}},
		{readableEvent("agent_recovered", 0, 0, `{"harness":"codex","model":"gpt-5"}`), EventCols{Kind: "agent", What: "recovered", Subject: "codex/gpt-5"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work","until":"U"}`), EventCols{Kind: "agent", What: "cooling", Subject: "work until <U>"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work"}`), EventCols{Kind: "agent", What: "cooling", Subject: "work"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work","quota_scope":"zai"}`), EventCols{Kind: "agent", What: "cooling", Subject: "zai"}},
		{readableEvent("agent_cooling", 3, 5, `{"account":"work","quota_scope":"claude","cooling_model":"sonnet"}`), EventCols{Kind: "agent", What: "cooling", Subject: "claude (sonnet)"}},
		{readableEvent("foreman_report", 0, 41, `{}`), EventCols{Kind: "report", What: "#41"}},
		{readableEvent("retro_offered", 0, 0, `{"tasks":[12,14]}`), EventCols{Kind: "retro", What: "offered", Subject: "#12, #14"}},
		{readableEvent("retro_apply_failed", 0, 0, `{}`), EventCols{Kind: "retro", What: "apply failed"}},
		{readableEvent("retro_declined", 0, 0, `{"tasks":[12]}`), EventCols{Kind: "retro", What: "declined", Subject: "#12"}},
		{readableEvent("retro_declined", 0, 0, `{"reason":"not now"}`), EventCols{Kind: "retro", What: "declined", Subject: "not now"}},
		{readableEvent("retro_marked", 12, 0, `{"reason":"the texts\nmisled"}`), EventCols{Kind: "retro", Number: 12, What: "marked", Subject: "the texts misled"}},
		{readableEvent("issue_check_refused", 0, 0, `{"caller":"plan_create","task_label":"task 2 \"fix\"","issue_numbers":[12],"reason":"issue 12 is closed: name an open issue"}`),
			EventCols{Kind: "issue", What: "check refused", Subject: `plan_create task 2 "fix": issue 12 is closed: name an open issue`}},
		{readableEvent("issue_check_refused", 0, 0, `{"caller":"plan_amend","plan":7,"reason":"the project's require_issue or a task changed\nduring this call; call again"}`),
			EventCols{Kind: "issue", Number: 7, What: "check refused", Subject: "plan_amend: the project's require_issue or a task changed during this call; call again"}},
		{readableEvent("drain_abandoned", 0, 0, "{\"since\":\"2026-11-09T10:00:00.000000000Z\",\"count\":2,\"reason\":\"a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`\"}"), EventCols{Kind: "engine", What: "drain abandoned", Subject: "a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"}},
		{readableEvent("release_requested", 0, 0, `{"caller":"user","release":5,"sha":"0123abc","issue_numbers":[12]}`),
			EventCols{Kind: "release", Number: 5, What: "requested", Subject: "0123abc by the user, issues 12"}},
		{readableEvent("release_approved", 0, 0, `{"caller":"user","release":5,"sha":"0123abc"}`),
			EventCols{Kind: "release", Number: 5, What: "approved", Subject: "0123abc by the user"}},
		{readableEvent("release_rejected", 0, 0, `{"caller":"user","release":5,"sha":"0123abc"}`),
			EventCols{Kind: "release", Number: 5, What: "rejected", Subject: "0123abc by the user"}},
		{readableEvent("release_merge_made", 0, 41, `{"release":5,"sha":"0123abc","commit":"fedcba9","branch":"brigada/release/5"}`),
			EventCols{Kind: "release", Number: 5, What: "candidate made", Subject: "fedcba9 on brigada/release/5 for 0123abc"}},
		{readableEvent("release_merged", 0, 41, `{"release":5,"commit":"fedcba9","default_branch":"main","old_default_head":"0123abc"}`),
			EventCols{Kind: "release", Number: 5, What: "merged", Subject: "fedcba9 to main from 0123abc"}},
		{readableEvent("release_ci", 0, 0, `{"release":5,"commit":"fedcba9","outcome":"ci_timeout","reason":"CI was not green within 60m"}`),
			EventCols{Kind: "release", Number: 5, What: "CI timeout", Subject: "fedcba9: CI was not green within 60m"}},
		{readableEvent("release_held", 0, 0, `{"release":5,"sha":"0123abc","default_branch":"main","reason":"gate_release is ask"}`),
			EventCols{Kind: "release", Number: 5, What: "held", Subject: "0123abc to main: gate_release is ask"}},
		{readableEvent("release_after", 0, 41, `{"release":5,"commit":"fedcba9","after_release":"passed"}`),
			EventCols{Kind: "release", Number: 5, What: "after_release", Subject: "fedcba9: passed"}},
		{readableEvent("release_settled", 0, 0, `{"caller":"user","release":5,"sha":"0123abc","outcome":"rejected","reason":"rejected by the user"}`),
			EventCols{Kind: "release", Number: 5, What: "settled", Subject: "rejected 0123abc: rejected by the user"}},
		{readableEvent("sync_landed", 0, 41, `{"branch":"staging","commit":"fedcba9","pushed":"local"}`),
			EventCols{Kind: "sync", What: "merge waits", Subject: "staging@fedcba9"}},
		{readableEvent("sync_landed", 0, 41, `{"branch":"staging","commit":"fedcba9","pushed":"local","outcome":"fast_forwarded"}`),
			EventCols{Kind: "sync", What: "fast-forward waits", Subject: "staging@fedcba9"}},
		{readableEvent("foreman_turn_moved", 0, 41, `{"harness":"codex","model":"default","from_harness":"claude","from_model":"opus"}`),
			EventCols{Kind: "foreman", What: "turn moved", Subject: "claude/opus to codex/default"}},
		{readableEvent("role_schedule_message", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","missed":3,"text":"Write the\ndigest.","source":"schedule t, due 2026-10-13T09:00:00Z, fired late (3 later times missed)"}`),
			EventCols{Kind: "role", What: "schedule message", Subject: "role ea entry=t due=2026-10-13T09:00:00Z missed=3"}},
		{readableEvent("role_scheduled", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","missed":3,"outcome":"woken","job":41,"schedule_message":7}`),
			EventCols{Kind: "role", What: "scheduled", Subject: "role ea entry=t due=2026-10-13T09:00:00Z missed=3 outcome=woken job=41"}},
		{readableEvent("role_schedule_delivered", 0, 0, `{"role":"ea","role_id":2,"entry":"t","job":43,"schedule_message":7}`),
			EventCols{Kind: "role", What: "schedule delivered", Subject: "role ea entry=t job=43 message=7"}},
		{readableEvent("role_scheduled", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","outcome":"error","reason":"wake role free/ea: read the definition"}`),
			EventCols{Kind: "role", What: "scheduled", Subject: "role ea entry=t due=2026-10-13T09:00:00Z outcome=error"}},
	}
	for _, tt := range tests {
		got, ok := EventColumns(tt.item, testClock)
		if !ok || got != tt.want {
			t.Errorf("%s: EventColumns = %+v, %v, want %+v", tt.item.Kind, got, ok, tt.want)
		}
	}
	for _, kind := range []string{"plan_done", "plan_approved", "plan_rejected", "plan_reviewed", "plan_awaiting_approval", "task_done", "task_landed",
		"default_branch_corrected",
		"task_pushed", "task_failed", "task_land_failed", "task_changed_never_lands", "task_heavy_retry", "review_verdict", "agent_broken", "agent_recovered",
		"agent_cooling", "foreman_report", "foreman_turn_moved", "retro_offered", "retro_lapsed", "retro_applied",
		"retro_declined", "retro_marked", "retro_apply_failed", "retro_outside", "issue_check_refused", "role_schedule_message", "role_scheduled", "role_schedule_delivered", "drain_abandoned", "release_requested", "release_approved", "release_rejected", "release_merge_made", "release_merged", "release_ci", "release_held", "release_after", "release_settled", "sync_landed", "job_created", "job_leased", "task_running", "review_changes", "nonsense", ""} {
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

// TestRenderReadableCommitMessageSet: the foreman's commit message shows
// as an event naming the task, with no message body.
func TestRenderReadableCommitMessageSet(t *testing.T) {
	var b strings.Builder
	err := RenderReadable(&b, []Item{{Type: TypeEvent, Kind: "task_commit_message_set", TaskID: 7,
		Payload: []byte(`{}`), CreatedAt: "2026-10-20T15:02:00Z"}}, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if want := "10-20 15:02 #7 commit message set\n"; b.String() != want {
		t.Errorf("line = %q, want %q", b.String(), want)
	}
}

// TestRenderReadableWaitsOn: a park's link (§6.1) reads "waiting for task
// N to land" on the parking event and on task_wait, a cleared link says
// so, and a refused waits_on names why.
func TestRenderReadableWaitsOn(t *testing.T) {
	tests := []struct {
		kind, payload, want string
	}{
		{"task_needs_help", `{"status":"needs_foreman","question":"which API?","waits_on":9}`,
			"10-20 15:02 task 7 task needs help: status=needs_foreman question=which API? waiting for task 9 to land"},
		{"task_needs_help", `{"status":"needs_foreman","question":"which API?","waits_on_refused":"task 9 has ended: it landed"}`,
			"10-20 15:02 task 7 task needs help: status=needs_foreman question=which API? waits_on_refused=task 9 has ended: it landed"},
		{"task_wait", `{"status":"needs_foreman","waits_on":9}`,
			"10-20 15:02 task 7 task wait: status=needs_foreman waiting for task 9 to land"},
		{"task_wait", `{"status":"needs_foreman"}`,
			"10-20 15:02 task 7 task wait: status=needs_foreman waiting for no task"},
		{"wait_over", `{"status":"needs_foreman","waits_on":9,"ended":"landed"}`,
			"10-20 15:02 task 7 wait over: status=needs_foreman task 7 waited for task 9, which landed"},
		{"wait_over", `{"status":"needs_foreman","waits_on":9,"ended":"retired"}`,
			"10-20 15:02 task 7 wait over: status=needs_foreman task 7 waited for task 9, which was retired"},
	}
	for _, tt := range tests {
		var b strings.Builder
		err := RenderReadable(&b, []Item{{Type: TypeEvent, Kind: tt.kind, TaskID: 7,
			Payload: []byte(tt.payload), CreatedAt: "2026-10-20T15:02:00Z"}}, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSuffix(b.String(), "\n"); got != tt.want {
			t.Errorf("%s line = %q, want %q", tt.kind, got, tt.want)
		}
	}
}
