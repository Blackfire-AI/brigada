package history

import (
	"testing"
	"time"
)

func TestRoleRecordSummary(t *testing.T) {
	for _, c := range []struct{ kind, payload, want string }{
		{"role_record_saved", `{"role":"eng","commit":"abc","paths":["record.md","work/a"]}`, "role eng: record saved commit=abc paths=record.md,work/a"},
		{"role_turn_unfinished", `{"role":"eng"}`, "role eng: record.md unchanged"},
		{"role_record_refused", `{"role":"eng","reason":"push","paths":["x"],"detail":"a\nb","handback":"STOPPED  x\nTrigger  y"}`, "role eng: record save refused (push) paths=x detail=a b"},
		{"role_record_refused", `{"role":"eng","reason":"symlink","paths":["eng/work/escape"],"refused_at_prepare":true}`, "role eng: turn refused before it started (symlink) paths=eng/work/escape"},
	} {
		got := summary(Item{Type: TypeEvent, Kind: c.kind, Payload: []byte(c.payload)})
		if got != c.want {
			t.Errorf("%s: %q; want %q", c.kind, got, c.want)
		}
	}
}

func TestRoleLimitSummary(t *testing.T) {
	for _, c := range []struct{ kind, payload, want string }{
		{"role_conversation_capped", `{"role":"eng","from":"app/product","conversation":4,"message":21,"count":21,"threshold":20,"handback":"x\ny"}`,
			"role eng: conversation 4 capped at 20 messages (21), last message 21 from app/product"},
		{"role_request_overdue", `{"role":"eng","from":"app/product","message":5,"ask":"a\ndraft","deadline":"2026-01-02T00:00:00Z","handback":"x"}`,
			"role eng: request 5 from app/product overdue (deadline 2026-01-02T00:00:00Z): a draft"},
	} {
		if got := summary(Item{Type: TypeEvent, Kind: c.kind, Payload: []byte(c.payload)}); got != c.want {
			t.Errorf("%s: %q; want %q", c.kind, got, c.want)
		}
	}
}

// TestRoleReplyFailedLines: a role_reply_failed reads as one line in the
// timeline and as a role row in the bare view.
func TestRoleReplyFailedLines(t *testing.T) {
	payload := `{"role":"eng","role_id":2,"job":9,"to_message":5,"reason":"database\nis locked"}`
	want := "role eng: reply to message 5 not delivered job=9 error=database is locked"
	if got := summary(Item{Type: TypeEvent, Kind: "role_reply_failed", Payload: []byte(payload)}); got != want {
		t.Errorf("summary = %q; want %q", got, want)
	}
	row, ok := EventRow(tableEvent("2026-01-02T03:04:00Z", "role_reply_failed", 0, 0, payload), time.UTC, Titles{})
	if !ok || row.Kind != "role" || row.What != "reply failed" || row.Title != want || row.Handback != "" {
		t.Errorf("row = %+v, %t; want a reply failed role row %q", row, ok, want)
	}
}

// TestRoleRequestWithdrawnLines: a role_request_withdrawn reads as one
// line in the timeline and as a role row in the bare view.
func TestRoleRequestWithdrawnLines(t *testing.T) {
	payload := `{"role":"eng","role_id":2,"from":"p/eng","to":"p/sam","message":5,"conversation":4,"kind":"request","reason":"settled\nin chat","answered_in":7,"prior_state":"open"}`
	want := "request message=5 from p/eng to p/sam withdrawn answered_in=7 reason=settled in chat"
	if got := summary(Item{Type: TypeEvent, Kind: "role_request_withdrawn", Payload: []byte(payload)}); got != want {
		t.Errorf("summary = %q; want %q", got, want)
	}
	row, ok := EventRow(tableEvent("2026-01-02T03:04:00Z", "role_request_withdrawn", 0, 0, payload), time.UTC, Titles{})
	if !ok || row.Kind != "role" || row.What != "withdrawn" || row.Title != want || row.Handback != "" {
		t.Errorf("row = %+v, %t; want a withdrawn role row %q", row, ok, want)
	}
}

// TestRoleMessageDismissedLines: a role_message_dismissed reads as one
// line in the timeline and as a role row in the bare view, with and
// without --role, which select the same event.
func TestRoleMessageDismissedLines(t *testing.T) {
	payload := `{"role":"sam","role_id":2,"to":"p/sam","from":"p/eng","message":5,"conversation":4,"kind":"request","by":"alice"}`
	want := "request message=5 from p/eng to sam dismissed unanswered by=alice"
	if got := summary(Item{Type: TypeEvent, Kind: "role_message_dismissed", Payload: []byte(payload)}); got != want {
		t.Errorf("summary = %q; want %q", got, want)
	}
	row, ok := EventRow(tableEvent("2026-01-02T03:04:00Z", "role_message_dismissed", 0, 0, payload), time.UTC, Titles{})
	if !ok || row.Kind != "role" || row.What != "dismissed" || row.Title != want || row.Handback != "" {
		t.Errorf("row = %+v, %t; want a dismissed role row %q", row, ok, want)
	}
}
