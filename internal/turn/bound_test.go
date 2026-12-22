package turn

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func inboxRendered(sel InboxSelection, intro string) string {
	return EventBlocks(sel.Events) + sel.Waiting + UserMessageBlocks(intro, sel.Messages)
}

func TestSelectInboxShortInboxUnchanged(t *testing.T) {
	items := []InboxItem{
		{EventID: 1, CreatedAt: "2026-12-18T09:00:00Z", Kind: "task_needs_help", Text: "task_needs_help task 1 t: which file?"},
		{EventID: 2, CreatedAt: "2026-12-18T09:01:00Z", IsUser: true, Source: "cli", Text: "do the small one"},
	}
	sel := SelectInbox(items, "Intro:\n", "status", nil)
	if sel.Waiting != "" || len(sel.EventIDs) != 2 {
		t.Fatalf("selection = %+v, want all rows and no waiting line", sel)
	}
	got := inboxRendered(sel, "Intro:\n")
	want := EventBlocks([]string{"task_needs_help task 1 t: which file?"}) + UserMessageBlocks("Intro:\n", []UserMessage{{Source: "cli", Text: "do the small one"}})
	if got != want {
		t.Errorf("rendered = %q, want byte-identical %q", got, want)
	}
}

func TestSelectInboxBoundary(t *testing.T) {
	// One event block is "\n<event>\n" + text + "\n</event>\n": 19 bytes
	// of framing. With no waiting line needed, exactly 48,000 bytes fit.
	const intro = "Intro:\n"
	first := strings.Repeat("a", InboxBound-19-131)
	second := strings.Repeat("b", 200)
	items := []InboxItem{
		{EventID: 1, CreatedAt: "2026-12-18T09:00:00.000000000Z", Text: first},
		{EventID: 2, CreatedAt: "2026-12-18T09:01:00.000000000Z", Text: second},
	}
	sel := SelectInbox(items, intro, "status", nil)
	if len(sel.Events) != 1 || sel.Events[0] != first || len(sel.EventIDs) != 1 || sel.EventIDs[0] != 1 {
		t.Fatalf("selection carried %d events (%v), want the first whole one", len(sel.Events), sel.EventIDs)
	}
	if got := len(inboxRendered(sel, intro)); got > InboxBound {
		t.Errorf("rendered inbox = %d bytes, want <= %d", got, InboxBound)
	}
	if !strings.Contains(sel.Waiting, "1 event waits (from 2026-12-18 09:01 UTC); check status before acting") {
		t.Errorf("waiting line = %q, want the count, oldest time and status advice", sel.Waiting)
	}

	// Exactly at the bound with nothing left over fits whole with no
	// waiting line; one byte more pushes the second item out.
	exact := []InboxItem{{EventID: 1, Text: strings.Repeat("b", InboxBound-19)}}
	if got := SelectInbox(exact, intro, "status", nil); got.Waiting != "" || len(got.Events) != 1 || len(got.Events[0]) != InboxBound-19 {
		t.Errorf("exact fit = %+v, want the whole item with no waiting line", got)
	}
}

func TestSelectInboxUserMessagesClaimBudgetFirst(t *testing.T) {
	items := []InboxItem{
		{EventID: 1, CreatedAt: "2026-12-18T09:00:00Z", Text: strings.Repeat("e", 48500)},
		{EventID: 2, CreatedAt: "2026-12-18T09:01:00Z", IsUser: true, Source: "cli", Text: "stop"},
	}
	sel := SelectInbox(items, "", "status", nil)
	if sel.Waiting == "" {
		t.Fatal("expected the 48.5 KB event to be left out")
	}
	if len(sel.Events) != 0 || len(sel.Messages) != 1 || sel.Messages[0].Text != "stop" {
		t.Errorf("selection = %+v, want the user message carried and the event left whole", sel)
	}
}

func TestSelectInboxUserMessageCutOnlyAsLastResort(t *testing.T) {
	huge := strings.Repeat("h", InboxBound+5000)
	items := []InboxItem{
		{EventID: 1, CreatedAt: "2026-12-18T09:00:00Z", IsUser: true, Source: "cli", Text: "first: " + huge},
		{EventID: 2, CreatedAt: "2026-12-18T09:01:00Z", IsUser: true, Source: "cli", Text: "second"},
	}
	sel := SelectInbox(items, "", "status", nil)
	if len(sel.Messages) != 1 || !strings.Contains(sel.Messages[0].Text, "read it whole with history") {
		t.Fatalf("messages = %+v, want the oversized message cut with its read named", sel.Messages)
	}
	if got := len(inboxRendered(sel, "")); got > InboxBound {
		t.Errorf("rendered inbox = %d bytes, want <= %d", got, InboxBound)
	}
	if len(sel.EventIDs) != 1 || sel.EventIDs[0] != 1 {
		t.Errorf("carried ids = %v, want only the first message; the second rides whole later", sel.EventIDs)
	}
}

func TestSelectInboxCutNamesResultAndCheckLog(t *testing.T) {
	big := strings.Repeat("x", InboxBound*2)
	for _, tc := range []struct{ kind, want string }{
		{"task_done", "result_read(job=7) or history(task=3)"},
		{"task_check_failed", "check_log(job=7) or history(task=3)"},
	} {
		sel := SelectInbox([]InboxItem{{EventID: 9, JobID: 7, TaskID: 3, Kind: tc.kind, Text: big}}, "", "status", nil)
		if len(sel.Events) != 1 || !strings.Contains(sel.Events[0], tc.want) {
			t.Errorf("kind %s cut = %.150s..., want it to name %s", tc.kind, sel.Events[0], tc.want)
		}
		if got := len(inboxRendered(sel, "")); got > InboxBound {
			t.Errorf("kind %s rendered = %d bytes, want <= %d", tc.kind, got, InboxBound)
		}
	}
}

func TestSelectInboxCountsNeutralizedBytesAndKeepsRunesWhole(t *testing.T) {
	// Every <event> tag grows from 7 to 12 bytes under Neutralize; a
	// multi-byte rune straddling the cut must not be split.
	tag := "<event>"
	payload := strings.Repeat("é"+tag, InboxBound/4)
	sel := SelectInbox([]InboxItem{{EventID: 1, Kind: "task_discoveries", Text: payload}}, "", "status", nil)
	rendered := inboxRendered(sel, "")
	if len(rendered) > InboxBound {
		t.Errorf("rendered inbox = %d bytes after neutralization, want <= %d", len(rendered), InboxBound)
	}
	if !utf8.ValidString(rendered) {
		t.Error("the cut split a UTF-8 rune")
	}
	if n := strings.Count(rendered, tag); n != len(sel.Events) {
		t.Errorf("%d <event> tags in %d blocks: an unescaped tag survived inside the data", n, len(sel.Events))
	}
}
