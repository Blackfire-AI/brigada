package notify

import (
	"fmt"
	"strings"
	"testing"
)

func TestMessage(t *testing.T) {
	cases := []struct {
		name  string
		ev    Event
		title string
		body  string
		ok    bool
	}{
		{
			name:  "plan awaiting approval",
			ev:    Event{Kind: KindPlanAwaitingApproval, PlanID: 9, Reason: "6 tasks, over the limit of 5"},
			title: "brigada",
			body:  "plan #9 needs your approval: 6 tasks, over the limit of 5: `brigada plan approve 9` or `brigada plan reject 9`",
			ok:    true,
		},
		{
			name:  "an abandoned drain speaks with the entry's text",
			ev:    Event{Kind: KindDrainAbandoned, Reason: "a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"},
			title: "brigada",
			body:  "a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`",
			ok:    true,
		},
		{
			name: "an old approval_signature_wanted event is skipped",
			ev:   Event{Kind: "approval_signature_wanted", Reason: "signature wanted out of band"},
			ok:   false,
		},
		{
			name:  "plan done",
			ev:    Event{Kind: KindPlanDone, PlanID: 7, PlanTitle: "Fix the parser"},
			title: "brigada",
			body:  "plan #7 done: Fix the parser",
			ok:    true,
		},
		{
			name:  "a retro plan's done names the texts its retro changed",
			ev:    Event{Kind: KindPlanDone, PlanID: 8, PlanTitle: "retro", Retro: true, RetroChanged: []string{".brigada/instructions/worker.md", ".brigada/skills/triage/SKILL.md"}},
			title: "brigada",
			body:  "plan #8 done: retro; retro changed: .brigada/instructions/worker.md, .brigada/skills/triage/SKILL.md",
			ok:    true,
		},
		{
			name:  "a retro plan that changed nothing says so",
			ev:    Event{Kind: KindPlanDone, PlanID: 8, PlanTitle: "retro", Retro: true},
			title: "brigada",
			body:  "plan #8 done: retro; retro changed no texts",
			ok:    true,
		},
		{
			name:  "a retro plan counts its outside findings",
			ev:    Event{Kind: KindPlanDone, PlanID: 8, PlanTitle: "retro", Retro: true, RetroOutside: 2},
			title: "brigada",
			body:  "plan #8 done: retro; retro changed no texts; 2 outside findings",
			ok:    true,
		},
		{
			name:  "one outside finding, its room kept when the paths are cut",
			ev:    Event{Kind: KindPlanDone, PlanID: 8, PlanTitle: "retro", Retro: true, RetroChanged: []string{strings.Repeat("p", 300)}, RetroOutside: 1},
			title: "brigada",
			body:  "plan #8 done: retro; retro changed: " + strings.Repeat("p", bodyLimit-len("plan #8 done: retro; retro changed: ; 1 outside finding")) + "; 1 outside finding",
			ok:    true,
		},
		{
			name:  "foreman report reads its first line, with the pointer to the rest",
			ev:    Event{Kind: KindForemanReport, JobID: 12, Reason: "plan #2 done: merge task/6-1 then task/7-1\nthe rest waits for you"},
			title: "brigada foreman",
			body:  "plan #2 done: merge task/6-1 then task/7-1… (full: brigada history --job 12)",
			ok:    true,
		},
		{
			name:  "a one-line report carries no pointer",
			ev:    Event{Kind: KindForemanReport, JobID: 12, Reason: "all quiet; nothing needs you"},
			title: "brigada foreman",
			body:  "all quiet; nothing needs you",
			ok:    true,
		},
		{
			name:  "a report whose job is unknown carries no pointer",
			ev:    Event{Kind: KindForemanReport, Reason: "plan #2 done: merge task/6-1 then task/7-1\nthe rest waits for you"},
			title: "brigada foreman",
			body:  "plan #2 done: merge task/6-1 then task/7-1",
			ok:    true,
		},
		{
			name:  "foreman report falls back to the kind",
			ev:    Event{Kind: KindForemanReport},
			title: "brigada foreman",
			body:  "foreman_report",
			ok:    true,
		},
		{
			name:  "check failed",
			ev:    Event{Kind: KindTaskCheckFailed, Parked: true, ParkedAtUser: true, TaskID: 3, Reason: "exit 1: parser_test.go:42"},
			title: "brigada",
			body:  "task #3 needs you: exit 1: parser_test.go:42",
			ok:    true,
		},
		{
			name:  "needs help reads the question",
			ev:    Event{Kind: KindTaskNeedsHelp, Parked: true, ParkedAtUser: true, TaskID: 4, Reason: "ignored", PlanTitle: "x"},
			title: "brigada",
			body:  "task #4 needs you: ignored",
			ok:    true,
		},
		{
			name:  "run failed",
			ev:    Event{Kind: KindTaskFailed, Parked: true, ParkedAtUser: true, TaskID: 5, Reason: "the CLI died mid-run"},
			title: "brigada",
			body:  "task #5 needs you: the CLI died mid-run",
			ok:    true,
		},
		{
			name:  "review changes read the findings",
			ev:    Event{Kind: KindReviewChanges, Parked: true, ParkedAtUser: true, TaskID: 6, Reason: "the off-by-one in retry"},
			title: "brigada",
			body:  "task #6 needs you: the off-by-one in retry",
			ok:    true,
		},
		{
			name:  "no verdict",
			ev:    Event{Kind: KindReviewNoVerdict, Parked: true, ParkedAtUser: true, TaskID: 7, Reason: "verdict block missing"},
			title: "brigada",
			body:  "task #7 needs you: verdict block missing",
			ok:    true,
		},
		{
			name:  "out of rounds, once the engine emits it",
			ev:    Event{Kind: KindTaskOutOfRounds, Parked: true, ParkedAtUser: true, TaskID: 8, Reason: "fix rounds spent"},
			title: "brigada",
			body:  "task #8 needs you: fix rounds spent",
			ok:    true,
		},
		{
			name:  "foreman limited, reset time known",
			ev:    Event{Kind: KindForemanLimited, Reason: "2026-10-21T18:00:00Z"},
			title: "brigada",
			body:  "the foreman hit its limit (until 2026-10-21T18:00:00Z): wait, or switch it with `brigada project foreman`",
			ok:    true,
		},
		{
			name:  "foreman limited, no reset time known",
			ev:    Event{Kind: KindForemanLimited},
			title: "brigada",
			body:  "the foreman hit its limit (reset time unknown): its work does not resume by itself; switch it with `brigada project foreman`",
			ok:    true,
		},
		{
			name:  "foreman wake budget spent",
			ev:    Event{Kind: KindForemanWakeBudgetSpent, Reason: "20/20 today, resets 2026-10-17T00:00:00.000000000Z"},
			title: "brigada",
			body:  "the foreman's wake budget is spent (20/20 today, resets 2026-10-17T00:00:00.000000000Z); raise it with `brigada budget --wakes N` or send `brigada ask`",
			ok:    true,
		},
		{
			name:  "foreman wake budget spent, no window named",
			ev:    Event{Kind: KindForemanWakeBudgetSpent},
			title: "brigada",
			body:  "the foreman's wake budget is spent (resets at the next UTC day); raise it with `brigada budget --wakes N` or send `brigada ask`",
			ok:    true,
		},
		{
			name:  "empty reason falls back to the kind",
			ev:    Event{Kind: KindTaskCheckFailed, Parked: true, ParkedAtUser: true, TaskID: 9},
			title: "brigada",
			body:  "task #9 needs you: task_check_failed",
			ok:    true,
		},
		{
			name:  "reason flattens to one line",
			ev:    Event{Kind: KindTaskCheckFailed, Parked: true, ParkedAtUser: true, TaskID: 2, Reason: "first line\nsecond\tline"},
			title: "brigada",
			body:  "task #2 needs you: first line second line",
			ok:    true,
		},
		// Everything else in the log never notifies.
		{name: "job created", ev: Event{Kind: "job_created", TaskID: 1}},
		{name: "task done", ev: Event{Kind: "task_done", TaskID: 1}},
		{name: "plan created", ev: Event{Kind: "plan_created"}},
		{name: "foreman set", ev: Event{Kind: "project_foreman_set"}},
		{name: "lease events", ev: Event{Kind: "job_leased", TaskID: 1}},
		{name: "empty kind", ev: Event{}},
		// A failed check or a changes verdict that a fix round answers
		// lands without parking the task: no banner.
		{name: "check failed without park", ev: Event{Kind: KindTaskCheckFailed, TaskID: 1, Reason: "exit 1"}},
		{name: "review changes without park", ev: Event{Kind: KindReviewChanges, TaskID: 1, Reason: "nit"}},
		// A park at needs_foreman is the foreman's: no banner of its own.
		{name: "park at needs_foreman", ev: Event{Kind: KindTaskNeedsHelp, Parked: true, TaskID: 1, Reason: "which way?"}},
		{
			name:  "task unattended",
			ev:    Event{Kind: KindTaskUnattended, TaskID: 11, Reason: "which way?", ParkKind: KindTaskNeedsHelp},
			title: "brigada",
			body:  "task #11 needs you: which way?",
			ok:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			title, body, ok := Message(tc.ev)
			if ok != tc.ok {
				t.Fatalf("Message ok = %v, want %v", ok, tc.ok)
			}
			if !tc.ok {
				return
			}
			if title != tc.title {
				t.Errorf("title = %q, want %q", title, tc.title)
			}
			if body != tc.body {
				t.Errorf("body = %q, want %q", body, tc.body)
			}
			if strings.Contains(body, "\n") {
				t.Errorf("body %q is not one line", body)
			}
		})
	}
}

func TestMessageBodyLimit(t *testing.T) {
	ev := Event{Kind: KindTaskCheckFailed, Parked: true, ParkedAtUser: true, TaskID: 1, Reason: strings.Repeat("x", bodyLimit*2)}
	_, body, ok := Message(ev)
	if !ok {
		t.Fatal("a long reason must still notify")
	}
	if len(body) > bodyLimit+len("task #1 needs you: ")+4 {
		t.Errorf("body is %d bytes, want it bounded near %d", len(body), bodyLimit)
	}
	if !strings.HasSuffix(body, "x") {
		t.Errorf("body ends mid-rune: %q", body)
	}

	// A report's banner is bounded the same way: its first line alone,
	// cut at the limit with room left for the pointer, the lines after
	// it never joined in.
	report := Event{Kind: KindForemanReport, JobID: 3, Reason: strings.Repeat("y", bodyLimit*2) + "\nsecond line"}
	title, body, ok := Message(report)
	if !ok {
		t.Fatal("a long report must still notify")
	}
	if title != foremanTitle {
		t.Errorf("title = %q, want %q", title, foremanTitle)
	}
	if len(body) > bodyLimit {
		t.Errorf("report body is %d bytes, want it bounded at %d", len(body), bodyLimit)
	}
	if strings.Contains(body, "second line") {
		t.Errorf("report body = %q, want the first line alone", body)
	}
	if !strings.HasSuffix(body, reportPointer(3)) {
		t.Errorf("report body = %q, want it to end with the pointer to the history", body)
	}

	// A report of one long line is cut too, and the cut still ends
	// with the pointer, never silently.
	oneline := Event{Kind: KindForemanReport, JobID: 3, Reason: strings.Repeat("z", bodyLimit*2)}
	_, body, ok = Message(oneline)
	if !ok {
		t.Fatal("a long one-line report must still notify")
	}
	if len(body) > bodyLimit {
		t.Errorf("one-line report body is %d bytes, want it bounded at %d", len(body), bodyLimit)
	}
	if !strings.HasPrefix(body, "z") {
		t.Errorf("one-line report body = %q, want the line's own bytes first", body)
	}
	if !strings.HasSuffix(body, reportPointer(3)) {
		t.Errorf("one-line report body = %q, want it to end with the pointer to the history", body)
	}
}

func TestParkedBy(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{"needs_foreman parks", `{"status":"needs_foreman","reason":"exit 1"}`, true},
		{"needs_user parks", `{"status":"needs_user"}`, true},
		{"no status does not park", `{"reason":"exit 1"}`, false},
		{"another state does not park", `{"status":"running"}`, false},
		{"empty payload does not park", "", false},
		{"malformed payload does not park", "{not json", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parkedBy(tc.payload); got != tc.want {
				t.Errorf("parkedBy(%q) = %v, want %v", tc.payload, got, tc.want)
			}
		})
	}
}

func TestParkedAtUserAndParkKind(t *testing.T) {
	if parkedAtUser(`{"status":"needs_foreman"}`) || !parkedAtUser(`{"status":"needs_user"}`) || parkedAtUser("") {
		t.Error("parkedAtUser must be true for needs_user only")
	}
	if got := parkKindOf(`{"park_kind":"task_check_failed"}`); got != KindTaskCheckFailed {
		t.Errorf("parkKindOf = %q, want task_check_failed", got)
	}
	if got := hookText(Event{Kind: KindTaskUnattended, TaskID: 4, ParkKind: KindTaskCheckFailed}, "task #4 needs you: secret"); got != "task #4 needs you: its check failed" {
		t.Errorf("hookText = %q, want the check output left out", got)
	}
	if got := hookText(Event{Kind: KindTaskUnattended, TaskID: 4, ParkKind: KindTaskNeedsHelp}, "task #4 needs you: why?"); got != "task #4 needs you: why?" {
		t.Errorf("hookText = %q, want the banner's line", got)
	}
}

func TestReasonOf(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		payload string
		want    string
	}{
		{"question wins for needs help", KindTaskNeedsHelp,
			`{"question":"how deep?\nnow","reason":"tail"}`, "how deep? now"},
		{"findings win for review changes", KindReviewChanges,
			`{"findings":"off by one","reason":"tail"}`, "off by one"},
		{"a report keeps its whole text for the mapper to cut", KindForemanReport,
			`{"report":"plan #3 done: merge task/4-1\nthen task/5-1"}`, "plan #3 done: merge task/4-1\nthen task/5-1"},
		{"a report that names nothing yields nothing", KindForemanReport, `{"reason":"tail"}`, ""},
		{"the budget spent reads count and window end", KindForemanWakeBudgetSpent,
			`{"count":20,"until":"2026-10-17T00:00:00.000000000Z"}`, "20/20 today, resets 2026-10-17T00:00:00.000000000Z"},
		{"the budget spent without a count keeps the window", KindForemanWakeBudgetSpent,
			`{"until":"2026-10-17T00:00:00.000000000Z"}`, "resets 2026-10-17T00:00:00.000000000Z"},
		{"the budget spent that names nothing yields nothing", KindForemanWakeBudgetSpent, `{"reason":"tail"}`, ""},
		{"an abandoned drain reads the entry's text", KindDrainAbandoned,
			"{\"since\":\"2026-11-09T10:00:00.000000000Z\",\"count\":2,\"reason\":\"a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`\"}", "a drain paused the engine at 2026-11-09T10:00:00.000000000Z and never stopped it; 2 queued jobs held: `brigada start` or `brigada resume`"},
		{"reason for the rest", KindTaskCheckFailed,
			`{"reason":"exit 3\nboom"}`, "exit 3 boom"},
		{"status-only payload yields nothing", KindTaskFailed, `{"status":"needs_foreman"}`, ""},
		{"empty payload yields nothing", KindTaskFailed, "", ""},
		{"malformed payload yields nothing", KindTaskFailed, "{not json", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reasonOf(tc.kind, tc.payload); got != tc.want {
				t.Errorf("reasonOf = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMessageReleaseHeldText: every hold notifies, whoever asked — the
// line names the release, the branches and both commands, with the
// changed gate's reason and an unclear push's words when they stand,
// and never the CI page. Long branch names give way to the limit; the
// id and both commands stay whole, also with a four-digit id.
func TestMessageReleaseHeldText(t *testing.T) {
	held := func(payload string) (string, string, bool) {
		return Message(Event{Kind: KindReleaseHeld, Reason: reasonOf(KindReleaseHeld, payload)})
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	payload := func(id int64, land, def, reason string, unclear bool) string {
		return fmt.Sprintf(`{"release":%d,"sha":%q,"commit":"fedcba9876543210fedcba9876543210fedcba98","land_target":%q,"default_branch":%q,"ci_url":"https://ci.example.invalid/1","reason":%q,"push_unclear":%v}`,
			id, sha, land, def, reason, unclear)
	}
	commands := func(id int64) string {
		return fmt.Sprintf("`brigada release approve %d` or `brigada release reject %d`", id, id)
	}
	ask := "release 5 needs your approval: staging@0123456789ab -> main: " + commands(5)
	for _, c := range []struct{ name, payload, want string }{
		{"ask", payload(5, "staging", "main", "gate_release is ask", false), ask},
		{"never", payload(5, "staging", "main", "gate_release is now never", false), ask + "; gate_release is now never"},
		{"never with an unclear push", payload(5, "staging", "main", "gate_release is now never", true),
			ask + "; gate_release is now never; an earlier push may have gone through"},
	} {
		t.Run(c.name, func(t *testing.T) {
			title, body, ok := held(c.payload)
			if !ok || title != "brigada" || body != c.want {
				t.Errorf("Message = %q, %q, %v, want %q, %q, true", title, body, ok, "brigada", c.want)
			}
			if strings.Contains(body, "ci.example.invalid") {
				t.Errorf("body = %q, want the CI page left out", body)
			}
		})
	}
	for _, id := range []int64{5, 1234} {
		t.Run(fmt.Sprintf("long names, id %d", id), func(t *testing.T) {
			long := strings.Repeat("a-very-long-branch-name/", 10)
			_, body, ok := held(payload(id, long, long, "gate_release is now never", true))
			if !ok {
				t.Fatal("a hold with long names must still notify")
			}
			if len(body) > bodyLimit {
				t.Errorf("body is %d bytes, want at most %d: %q", len(body), bodyLimit, body)
			}
			if !strings.HasPrefix(body, fmt.Sprintf("release %d needs your approval: ", id)) ||
				!strings.Contains(body, commands(id)) ||
				!strings.Contains(body, "@"+sha[:12]+" -> ") ||
				!strings.HasSuffix(body, "; gate_release is now never; an earlier push may have gone through") {
				t.Errorf("body = %q, want the id, the sha, both commands and the fixed words whole", body)
			}
		})
	}
}

// TestMessagePlanAwaitingApprovalLongReason: a long reason is cut to the
// room the fixed words and both commands leave, so the commands stay
// whole within the limit; a short reason reads byte for byte as before.
func TestMessagePlanAwaitingApprovalLongReason(t *testing.T) {
	long := "6 tasks, over the limit of 5; protected paths: " + strings.Repeat("protected/path ", 40)
	_, body, ok := Message(Event{Kind: KindPlanAwaitingApproval, PlanID: 9, Reason: long})
	if !ok {
		t.Fatal("a long reason must still notify")
	}
	if len(body) > bodyLimit {
		t.Errorf("body is %d bytes, want at most %d: %q", len(body), bodyLimit, body)
	}
	if !strings.HasPrefix(body, "plan #9 needs your approval: ") ||
		!strings.HasSuffix(body, "`brigada plan approve 9` or `brigada plan reject 9`") {
		t.Errorf("body = %q, want both commands whole at the end", body)
	}
	_, short, ok := Message(Event{Kind: KindPlanAwaitingApproval, PlanID: 9, Reason: "6 tasks, over the limit of 5"})
	if !ok || short != "plan #9 needs your approval: 6 tasks, over the limit of 5: `brigada plan approve 9` or `brigada plan reject 9`" {
		t.Errorf("short reason = %q, %v, want today's text", short, ok)
	}
}

// TestMessageAgentBrokenLongReason: a broken reason without its own
// reset command is cut to the room the whole real-name command leaves;
// a reason that ends in its own command keeps today's text byte for
// byte.
func TestMessageAgentBrokenLongReason(t *testing.T) {
	long := strings.Repeat("provider error: 529 overloaded, try again later; ", 10)
	payload := fmt.Sprintf(`{"harness":"claude","model":"sonnet","reason":%q}`, long)
	ev := Event{Kind: KindAgentBroken, Reason: reasonOf(KindAgentBroken, payload), Harness: "claude", Model: "sonnet"}
	_, body, ok := Message(ev)
	if !ok {
		t.Fatal("a long reason must still notify")
	}
	if len(body) > bodyLimit {
		t.Errorf("body is %d bytes, want at most %d: %q", len(body), bodyLimit, body)
	}
	if !strings.HasPrefix(body, "agent broken, claude/sonnet: ") ||
		!strings.HasSuffix(body, ": fix it, then `brigada agent reset claude/sonnet`") {
		t.Errorf("body = %q, want the whole real-name command at the end", body)
	}
	setting := "unusable setting OPENCODE_CONFIG_CONTENT: not JSON; fix it, then `brigada agents reset opencode/m`"
	payload = fmt.Sprintf(`{"harness":"opencode","model":"m","reason":%q}`, setting)
	_, body, ok = Message(Event{Kind: KindAgentBroken, Reason: reasonOf(KindAgentBroken, payload)})
	if !ok || body != "agent broken, "+setting {
		t.Errorf("own-command reason = %q, %v, want today's text", body, ok)
	}
}
