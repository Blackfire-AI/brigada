package history_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/history/tableview"
	"github.com/Blackfire-AI/brigada/internal/term"
)

func TestRoleEventRows(t *testing.T) {
	const handback = "STOPPED  x\nTrigger  y"
	cases := []struct{ kind, payload, what, title, handback string }{
		{"role_added", `{"role":"eng","performer":"agent","harness":"claude","model":"m","path":"eng.md"}`, "added", "role eng performer=agent agent=claude/m path=eng.md", ""},
		{"role_changed", `{"role":"eng","performer":"person"}`, "changed", "role eng performer=person", ""},
		{"role_removed", `{"role":"eng","job":7}`, "removed", "role eng job=7", ""},
		{"role_instruction_set", `{"reason":"eng instructions set, 12 bytes","text_digest":"abc"}`, "instructions", "role eng instructions set, 12 bytes", ""},
		{"role_user_message", `{"role":"eng","source":"cli","text":"secret words"}`, "user message", "role eng source=cli", ""},
		{"role_message", `{"from":"a/p","role":"eng","kind":"request","conversation":2,"message":3,"ask":"x","text":"hi"}`, "message", "request from a/p to eng conversation=2 message=3 ask=x: hi", ""},
		{"role_message", `{"from":"a/foreman","role":"ops","kind":"reply","conversation":2,"message":4,"reply_to":3,"still_owed":"the follow-up","text":"planned"}`, "message", "reply from a/foreman to ops conversation=2 message=4 reply_to=3 still owed: the follow-up: planned", ""},
		{"role_message", `{"from":"a/foreman","role":"ops","kind":"reply","conversation":2,"message":5,"reply_to":3,"text":"done"}`, "message", "reply from a/foreman to ops conversation=2 message=5 reply_to=3: done", ""},
		{"role_delivery_request", `{"from":"a/eng","role":"eng","kind":"request","conversation":2,"message":3,"ask":"build\nit","deadline":"D","source":"s","text":"secret words"}`, "delivery request", "request from a/eng to the foreman conversation=2 message=3 ask=build it deadline=D", ""},
		{"role_delivery_update", `{"role":"eng","message":3,"plan":4,"title":"the\nexport","change":"approved"}`, "delivery update", "role eng request=3 plan=4 change=approved title=the export", ""},
		{"role_delivery_update", `{"role":"eng","message":3,"plan":4,"title":"x","change":"done","plan_tasks":[{"id":1,"title":"a","state":"done","commit":"abc"},{"id":2,"title":"b","state":"failed"}]}`, "delivery update", "role eng request=3 plan=4 change=done tasks=2 landed=1 title=x", ""},
		{"role_delivery_update", `{"role":"eng","message":3,"plan":4,"title":"x","change":"approved","accepted_by":"gate"}`, "delivery update", "role eng request=3 plan=4 change=approved by the gate title=x", ""},
		{"role_delivery_update", `{"role":"eng","message":3,"plan":4,"title":"x","change":"approved","accepted_by":"user"}`, "delivery update", "role eng request=3 plan=4 change=approved by the user title=x", ""},
		{"role_message_out_failed", `{"message":3,"adapter":"chat","reason":"down"}`, "send failed", "message 3 adapter=chat reason=down", ""},
		{"role_message_dropped", `{"adapter":"chat","identity":"mal@chat","to":"eng","reason":"unmapped","text":"let me in"}`, "dropped", "adapter chat from=mal@chat to=eng reason=unmapped", ""},
		{"role_budget_spent", `{"role":"eng","budget":"turns_per_day","threshold":5,"job":9}`, "budget spent", "role eng budget=turns_per_day limit=5 job=9", ""},
		{"role_budget_spent", `{"role":"eng","budget":"tokens_per_turn","threshold":5,"tokens":9,"job":9,"handback":"STOPPED  x\nTrigger  y"}`, "budget spent", "role eng budget=tokens_per_turn limit=5 tokens=9 job=9", handback},
		{"role_limited", `{"role":"eng","job":9,"reason":"limit","harness":"claude","model":"m","until":"2026-01-02T05:00:00Z","handback":"STOPPED  x\nTrigger  y"}`, "limited", "role eng reason=limit agent=claude/m job=9 until=2026-01-02T05:00:00Z", handback},
		{"role_limited", `{"role":"eng","job":9,"reason":"balance"}`, "limited", "role eng reason=balance job=9", ""},
		{"role_wake_stalled", `{"role":"eng","count":3,"job":9,"reason":"boom","harness":"claude","model":"m","handback":"STOPPED  x\nTrigger  y"}`, "stalled", "role eng failures=3 agent=claude/m job=9 reason=boom", handback},
		{"role_definition_unreadable", `{"role":"eng","path":"/d/eng.md","reason":"no such file or directory","handback":"STOPPED  x\nTrigger  y"}`, "definition", "role eng path=/d/eng.md reason=no such file or directory", handback},
		{"role_conversation_capped", `{"role":"eng","from":"a/p","conversation":4,"message":21,"count":21,"threshold":20,"handback":"` + `STOPPED  x\nTrigger  y` + `"}`, "capped", "role eng: conversation 4 capped at 20 messages (21), last message 21 from a/p", handback},
		{"role_request_overdue", `{"role":"eng","from":"a/p","message":5,"ask":"a","deadline":"D","handback":"STOPPED  x\nTrigger  y"}`, "overdue", "role eng: request 5 from a/p overdue (deadline D): a", handback},
		{"role_session_rotated", `{"role":"eng","role_id":2,"tokens":900,"threshold":800,"gen":3}`, "session rotated", "role eng tokens=900 limit=800 gen=3", ""},
		{"role_attached", `{"role":"eng","role_id":2,"hold":4}`, "attached", "role eng hold=4", ""},
		{"role_attached", `{"role":"eng","role_id":2,"hold":4,"job":9}`, "attached", "role eng hold=4 cancelled=9", ""},
		{"role_detached", `{"role":"eng","role_id":2,"hold":4,"status":"released"}`, "detached", "role eng hold=4 ended=released", ""},
		{"role_detached", `{"role":"eng","role_id":2,"hold":4,"status":"expired"}`, "detached", "role eng hold=4 ended=expired", ""},
		{"role_record_saved", `{"role":"eng","commit":"abc"}`, "record saved", "role eng: record saved commit=abc", ""},
		{"role_turn_unfinished", `{"role":"eng"}`, "unfinished", "role eng: record.md unchanged", ""},
		{"role_record_refused", `{"role":"eng","reason":"push","handback":"STOPPED  x\nTrigger  y"}`, "record refused", "role eng: record save refused (push)", handback},
	}
	var rows []history.TableRow
	for _, c := range cases {
		row, ok := history.EventRow(tableEvent("2026-01-02T03:04:00Z", c.kind, 0, 0, c.payload), time.UTC, history.Titles{})
		if !ok {
			t.Errorf("%s: no row", c.kind)
			continue
		}
		if row.Kind != "role" || row.What != c.what || row.Title != c.title || row.Handback != c.handback {
			t.Errorf("%s: row %+v; want what %q title %q handback %q", c.kind, row, c.what, c.title, c.handback)
		}
		if strings.Contains(row.Title, "let me in") || strings.Contains(row.Title, "secret words") {
			t.Errorf("%s: row carries a body: %q", c.kind, row.Title)
		}
		rows = append(rows, row)
	}
	var b strings.Builder
	if err := tableview.WriteTable(&b, rows, tableview.FitWidths(rows), term.Style{}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if !strings.Contains(out, "capped at 20 messages (21), last message 21 from a/p\n  STOPPED  x\n  Trigger  y\n") {
		t.Errorf("the handback does not follow its row, indented:\n%s", out)
	}
	// One line per row, and two more under each row with a handback.
	want := len(cases)
	for _, c := range cases {
		if c.handback != "" {
			want += 2
		}
	}
	if n := strings.Count(out, "\n"); n != want {
		t.Errorf("%d lines, want %d:\n%s", n, want, out)
	}
}

func TestRenderReadableTimeZone(t *testing.T) {
	loc := time.FixedZone("x", 2*3600)
	items := []history.Item{history.ReadableEvent("task_done", 3, 0, `{}`), {Type: history.TypeEvent, Kind: "task_done", TaskID: 4, CreatedAt: "garbage"}}
	var detail bytes.Buffer
	if err := history.RenderReadable(&detail, items, loc); err != nil {
		t.Fatal(err)
	}
	if want := "10-20 17:02 #3 done\ngarbage #4 done\n"; detail.String() != want {
		t.Errorf("detail got %q, want %q", detail.String(), want)
	}
	var rows []history.TableRow
	for _, it := range items {
		row, ok := history.EventRow(it, loc, history.Titles{})
		if !ok {
			t.Fatalf("%s is not a row", it.Kind)
		}
		rows = append(rows, row)
	}
	var table bytes.Buffer
	if err := tableview.WriteTable(&table, rows, tableview.FitWidths(rows), term.Style{}); err != nil {
		t.Fatal(err)
	}
	if want := "10-20 17:02  task  #3  done\ngarbage      task  #4  done\n"; table.String() != want {
		t.Errorf("table got %q, want %q", table.String(), want)
	}
}

// TestRenderReadablePinsEveryKind pins history's output for every
// allowlisted kind with literal lines, so a change to the column words top
// reads cannot move what `brigada history` prints.
func TestRenderReadablePinsEveryKind(t *testing.T) {
	tests := []struct {
		item history.Item
		bare string
		all  string
	}{
		{history.ReadableEvent("default_branch_corrected", 0, 0, `{"from_branch":"main","branch":"master","caller":"alice"}`), "10-20 15:02  project  default branch corrected  from main to master by alice",
			"10-20 15:02 project default branch corrected from main to master by alice: from_branch=main branch=master caller=alice"},
		{history.ReadableEvent("plan_done", 12, 0, `{"plan":99,"status":"done"}`), "10-20 15:02  plan  #99  done", "10-20 15:02 plan #99 done: status=done"},
		{history.ReadableEvent("plan_done", 12, 0, `{"status":"done"}`), "10-20 15:02  plan  done", "10-20 15:02 plan done: status=done"},
		{history.ReadableEvent("plan_approved", 0, 0, `{"plan":7,"status":"active"}`), "10-20 15:02  plan  #7  approved", "10-20 15:02 plan #7 approved: status=active"},
		{history.ReadableEvent("plan_approved", 0, 0, `{"plan":7,"status":"active","by":"ops","request":5}`), "10-20 15:02  plan  #7  approved by ops, requester of delivery request 5", "10-20 15:02 plan #7 approved by ops, requester of delivery request 5: status=active"},
		{history.ReadableEvent("plan_rejected", 0, 0, `{"plan":7,"status":"cancelled","by":"ops","request":5,"reason":"not needed"}`), "10-20 15:02  plan  #7  rejected by ops, requester of delivery request 5: not needed", "10-20 15:02 plan #7 rejected by ops, requester of delivery request 5: not needed: status=cancelled reason=not needed"},
		{history.ReadableEvent("plan_reviewed", 0, 9, `{"plan":7,"status":"approve","version":3}`), "10-20 15:02  plan  #7  reviewed approve, version 3", "10-20 15:02 plan #7 reviewed approve, version 3: status=approve"},
		{history.ReadableEvent("plan_awaiting_approval", 0, 0, `{"plan":8}`), "10-20 15:02  plan  #8  awaiting approval", "10-20 15:02 plan #8 awaiting approval"},
		{history.ReadableEvent("task_done", 3, 0, `{"status":"done"}`), "10-20 15:02  task  #3  done", "10-20 15:02 #3 done: status=done"},
		{history.ReadableEvent("task_landed", 328, 0, `{"pushed":"waiting","branch":"main","commit":"abc123"}`),
			"10-20 15:02  task  #328  landed, push waits  abc123", "10-20 15:02 #328 landed, push waits: branch=main commit=abc123 pushed=waiting"},
		{history.ReadableEvent("task_landed", 329, 0, `{"pushed":"pushed"}`), "10-20 15:02  task  #329  landed", "10-20 15:02 #329 landed: pushed=pushed"},
		{history.ReadableEvent("task_pushed", 328, 0, `{"branch":"main"}`), "10-20 15:02  task  #328  pushed", "10-20 15:02 #328 pushed: branch=main"},
		{history.ReadableEvent("task_failed", 4, 0, `{"status":"failed"}`), "10-20 15:02  task  #4  failed", "10-20 15:02 #4 failed: status=failed"},
		{history.ReadableEvent("task_land_failed", 4, 0, `{"reason":"conflict"}`), "10-20 15:02  task  #4  land failed", "10-20 15:02 #4 land failed: reason=conflict"},
		{history.ReadableEvent("task_heavy_retry", 7, 0, history.HeavyRetryPayload), "10-20 15:02  task  #7  heavy retry  claude/fable after claude/opus failed: fix_rounds spent",
			"10-20 15:02 #7 heavy retry on claude/fable after claude/opus failed: fix_rounds spent: from=claude/opus to=claude/fable agent=5 failed_agent=3 excluded=3,9 score=0.5 weight=10 reason=fix_rounds spent run=2"},
		{history.ReadableEvent("review_verdict", 3, 9, `{"status":"approve","branch":"fix/x"}`), "10-20 15:02  review  #3  approve", "10-20 15:02 job 9 review approve fix/x: branch=fix/x status=approve"},
		{history.ReadableEvent("review_verdict", 3, 9, `{"status":"changes","branch":"fix/x"}`), "10-20 15:02  review  #3  changes", "10-20 15:02 job 9 review changes fix/x: branch=fix/x status=changes"},
		{history.ReadableEvent("review_verdict", 0, 9, `{"status":"changes","branch":"fix/x"}`), "10-20 15:02  review  changes  fix/x · job 9", "10-20 15:02 job 9 review changes fix/x: branch=fix/x status=changes"},
		{history.ReadableEvent("review_verdict", 0, 9, `{"status":"no_verdict"}`), "10-20 15:02  review  no verdict  job 9", "10-20 15:02 job 9 review no verdict: status=no_verdict"},
		{history.ReadableEvent("agent_broken", 0, 0, `{"harness":"codex","model":"gpt-5","reason":"auth"}`), "10-20 15:02  agent  broken  codex/gpt-5", "10-20 15:02 codex/gpt-5 broken: reason=auth"},
		{history.ReadableEvent("agent_recovered", 0, 0, `{"harness":"codex","model":"gpt-5"}`), "10-20 15:02  agent  recovered  codex/gpt-5", "10-20 15:02 codex/gpt-5 recovered"},
		{history.ReadableEvent("agent_cooling", 3, 5, `{"account":"work","until":"2026-10-20T16:04:00.000000000Z"}`), "10-20 15:02  agent  cooling  work until 10-20 16:04", "10-20 15:02 work cooling until 10-20 16:04"},
		{history.ReadableEvent("foreman_report", 0, 41, `{"report":"all landed"}`), "10-20 15:02  report  #41", "10-20 15:02 report #41: report=all landed"},
		{history.ReadableEvent("foreman_turn_moved", 0, 41, `{"harness":"codex","model":"default","from_harness":"claude","from_model":"opus"}`),
			"10-20 15:02  foreman  turn moved  claude/opus to codex/default",
			"10-20 15:02 foreman turn #41 moved claude/opus to codex/default"},
		{history.ReadableEvent("release_requested", 0, 0, `{"caller":"role","role":"lead","role_id":4,"from":"a/lead","release":5,"sha":"0123456789abcdef","issue_numbers":[12,14]}`),
			"10-20 15:02  release  #" + "5  requested  0123456789ab by a/lead, issues 12, 14",
			"10-20 15:02 release 5 requested: 0123456789ab by a/lead, issues 12, 14: release=5 sha=0123456789abcdef by=role from=a/lead issues=12,14"},
		{history.ReadableEvent("release_merged", 0, 41, `{"release":5,"sha":"0123456789abcdef","commit":"fedcba9876543210","default_branch":"main","old_default_head":"aaaaaaaaaaaaaaaa"}`),
			"10-20 15:02  release  #" + "5  merged  fedcba987654 to main from aaaaaaaaaaaa",
			"10-20 15:02 release 5 merged: fedcba987654 to main from aaaaaaaaaaaa: release=5 sha=0123456789abcdef commit=fedcba9876543210 default_branch=main old_default_head=aaaaaaaaaaaaaaaa"},
		{history.ReadableEvent("release_ci", 0, 0, `{"release":5,"sha":"0123456789abcdef","commit":"fedcba9876543210","outcome":"green","ci_url":"https://forge.invalid/c"}`),
			"10-20 15:02  release  #" + "5  CI green  fedcba987654 https://forge.invalid/c",
			"10-20 15:02 release 5 CI green: fedcba987654 https://forge.invalid/c: release=5 outcome=green sha=0123456789abcdef commit=fedcba9876543210 ci_url=https://forge.invalid/c"},
		{history.ReadableEvent("release_held", 0, 41, `{"release":5,"sha":"0123456789abcdef","commit":"fedcba9876543210","default_branch":"main","ci_url":"https://forge.invalid/c","push_unclear":true,"reason":"gate_release is now never"}`),
			"10-20 15:02  release  #" + "5  held  0123456789ab to main: gate_release is now never",
			"10-20 15:02 release 5 held: 0123456789ab to main: gate_release is now never: release=5 sha=0123456789abcdef commit=fedcba9876543210 ci_url=https://forge.invalid/c push_unclear=true reason=gate_release is now never"},
		{history.ReadableEvent("release_after", 0, 41, `{"release":5,"sha":"0123456789abcdef","commit":"fedcba9876543210","after_release":"unknown (job 41 ended without a result)"}`),
			"10-20 15:02  release  #" + "5  after_release  fedcba987654: unknown (job 41 ended without a result)",
			"10-20 15:02 release 5 after_release: fedcba987654: unknown (job 41 ended without a result): release=5 sha=0123456789abcdef commit=fedcba9876543210 after_release=unknown (job 41 ended without a result)"},
		{history.ReadableEvent("release_settled", 0, 41, `{"caller":"user","release":5,"sha":"0123456789abcdef","outcome":"conflict","reason":"the merge conflicts in a.txt","issue_numbers":[12]}`),
			"10-20 15:02  release  #" + "5  settled  conflict 0123456789ab: the merge conflicts in a.txt",
			"10-20 15:02 release 5 settled: conflict 0123456789ab: the merge conflicts in a.txt: release=5 outcome=conflict sha=0123456789abcdef by=user issues=12 reason=the merge conflicts in a.txt"},
		{history.ReadableEvent("release_settled", 0, 41, `{"caller":"role","from":"a/lead","release":5,"sha":"0123456789abcdef","outcome":"released","commit":"fedcba9876543210","default_branch":"main","ci_result":"green","ci_url":"https://forge.invalid/c","after_release":"not run (after_release is no longer set)","issue_numbers":[12],"commit_issues":{"issues":[{"number":12,"commits":[{"sha":"aaa","subject":"x"},{"sha":"bbb","subject":"y"}]},{"number":14,"commits":[{"sha":"ccc","subject":"z"}]}],"left_out":3},"notice_skipped":[{"role":"ghost","reason":"no such role"}],"reason":"the default branch main now holds fedcba9876543210; after_release: not run (after_release is no longer set)"}`),
			"10-20 15:02  release  #" + "5  settled  released 0123456789ab: the default branch main now holds fedcba9876543210; after_release: not run (after_release is no longer set)",
			"10-20 15:02 release 5 settled: released 0123456789ab: the default branch main now holds fedcba9876543210; after_release: not run (after_release is no longer set): release=5 outcome=released sha=0123456789abcdef commit=fedcba9876543210 ci=green ci_url=https://forge.invalid/c by=role from=a/lead issues=12 after_release=not run (after_release is no longer set) default_branch=main commit_issues=12:aaa+bbb,14:ccc commit_issues_left_out=3 notice_skipped=ghost (no such role) reason=the default branch main now holds fedcba9876543210; after_release: not run (after_release is no longer set)"},
		{history.ReadableEvent("sync_landed", 0, 41, `{"branch":"staging","commit":"fedcba9876543210","pushed":"waiting","outcome":"fast_forwarded"}`),
			"10-20 15:02  sync  fast-forward waits  staging@fedcba987654",
			"10-20 15:02 sync fast-forward waits: staging@fedcba987654"},
		{history.ReadableEvent("retro_offered", 0, 0, `{"plan":5,"tasks":[12,14],"count":3,"reason":"task 12 \"fix the parser\"; skills: go; flags: needs_help, discoveries\ntask 14 \"docs\"; skills: none; flags: fix_rounds"}`),
			"10-20 15:02  retro  offered  #12 needs_help, discoveries; #14 fix_rounds",
			"10-20 15:02 retro offered #12 needs_help, discoveries; #14 fix_rounds: plan=5 tasks=12,14 count=3 reason=task 12 \"fix the parser\"; skills: go; flags: needs_help, discoveries\n  task 14 \"docs\"; skills: none; flags: fix_rounds"},
		{history.ReadableEvent("retro_lapsed", 0, 0, `{"plan":6,"tasks":[12,14]}`), "10-20 15:02  retro  lapsed  #12, #14", "10-20 15:02 retro lapsed #12, #14: plan=6 tasks=12,14"},
		{history.ReadableEvent("retro_declined", 0, 0, `{"tasks":[12,14],"reason":"a flaky runner,\nnow fixed"}`),
			"10-20 15:02  retro  declined  #12, #14: a flaky runner, now fixed",
			"10-20 15:02 retro declined #12, #14: a flaky runner, now fixed: tasks=12,14 reason=a flaky runner,\n  now fixed"},
		{history.ReadableEvent("retro_marked", 12, 0, `{"reason":"the texts misled\nthe worker"}`),
			"10-20 15:02  retro  #12  marked  the texts misled the worker",
			"10-20 15:02 retro marked #12: the texts misled the worker: reason=the texts misled\n  the worker"},
		{history.ReadableEvent("retro_applied", 20, 0, `{"commit":"c0ffee1234567890","reason":"applied instructions.worker, skill.triage","retro_texts":[{"key":"instructions.worker","old":"aaaaaaaaaaaaaaaa","new":"bbbbbbbbbbbbbbbb"},{"key":"skill.triage","new":"cccccccccccccccc"}]}`),
			"10-20 15:02  retro  applied  c0ffee1 instructions.worker, skill.triage",
			"10-20 15:02 retro applied c0ffee1 instructions.worker, skill.triage: commit=c0ffee1234567890 texts=instructions.worker:aaaaaaaaaaaa->bbbbbbbbbbbb,skill.triage:(new)->cccccccccccc reason=applied instructions.worker, skill.triage"},
		{history.ReadableEvent("retro_apply_failed", 20, 0, `{"commit":"c0ffee1234567890","reason":"the retro's texts were not applied: the landing carried no texts for the retro"}`),
			"10-20 15:02  retro  apply failed  c0ffee1",
			"10-20 15:02 retro apply failed c0ffee1: commit=c0ffee1234567890 reason=the retro's texts were not applied: the landing carried no texts for the retro"},
		{history.ReadableEvent("retro_outside", 20, 0, `{"outside":[{"about":"agent","tasks":[12],"text":"drops\nlines"},{"about":"project","tasks":[12,14],"text":"slow check"}],"count":1,"not_reviewed":true}`),
			"10-20 15:02  retro  #20  outside, not reviewed  agent #12: drops lines; project #12, #14: slow check; 1 dropped",
			"10-20 15:02 retro outside, not reviewed #20: agent #12: drops lines; project #12, #14: slow check; 1 dropped: outside=agent #12: drops lines; project #12, #14: slow check dropped=1 not_reviewed=true"},
		{history.ReadableEvent("retro_outside", 20, 0, `{"withdrawn":true}`),
			"10-20 15:02  retro  #20  outside withdrawn",
			"10-20 15:02 retro outside withdrawn #20: withdrawn=true"},
		{history.ReadableEvent("role_schedule_message", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","missed":3,"text":"Write the\ndigest.","source":"schedule t, due 2026-10-13T09:00:00Z, fired late (3 later times missed)"}`),
			"10-20 15:02  role  schedule message  role ea entry=t due=2026-10-13T09:00:00Z missed=3",
			"10-20 15:02 role ea schedule message entry=t due=2026-10-13T09:00:00Z missed=3"},
		{history.ReadableEvent("role_scheduled", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","missed":3,"outcome":"woken","job":41,"schedule_message":7}`),
			"10-20 15:02  role  scheduled  role ea entry=t due=2026-10-13T09:00:00Z missed=3 outcome=woken job=41",
			"10-20 15:02 role ea scheduled entry=t due=2026-10-13T09:00:00Z missed=3 outcome=woken job=41"},
		{history.ReadableEvent("role_schedule_delivered", 0, 0, `{"role":"ea","role_id":2,"entry":"t","job":43,"schedule_message":7}`),
			"10-20 15:02  role  schedule delivered  role ea entry=t job=43 message=7",
			"10-20 15:02 role ea schedule delivered entry=t job=43 message=7"},
		{history.ReadableEvent("role_scheduled", 0, 0, `{"role":"ea","role_id":2,"entry":"t","due_at":"2026-10-13T09:00:00Z","outcome":"error","reason":"wake role free/ea: read the definition"}`),
			"10-20 15:02  role  scheduled  role ea entry=t due=2026-10-13T09:00:00Z outcome=error",
			"10-20 15:02 role ea scheduled entry=t due=2026-10-13T09:00:00Z outcome=error: reason=wake role free/ea: read the definition"},
		{history.ReadableEvent("drain_abandoned", 0, 0, "{\"since\":\"2026-11-09T10:00:00.000000000Z\",\"count\":2,\"reason\":\"a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`\"}"),
			"10-20 15:02  engine  drain abandoned  a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`",
			"10-20 15:02 engine drain abandoned: a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`: reason=a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"},
	}
	for _, tt := range tests {
		var b bytes.Buffer
		if err := history.RenderReadable(&b, []history.Item{tt.item}, time.UTC); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSuffix(b.String(), "\n"); got != tt.all {
			t.Errorf("%s detail: line = %q, want %q", tt.item.Kind, got, tt.all)
		}
		row, ok := history.EventRow(tt.item, time.UTC, history.Titles{})
		if !ok {
			t.Fatalf("%s is not a row", tt.item.Kind)
		}
		if got := tableview.Line(row, tableview.FitWidths([]history.TableRow{row}), term.Style{}); got != tt.bare {
			t.Errorf("%s table: line = %q, want %q", tt.item.Kind, got, tt.bare)
		}
	}
}
