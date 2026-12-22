package history

import (
	"strings"
	"testing"
	"time"
)

func TestRoleIssueSummary(t *testing.T) {
	for _, c := range []struct{ kind, payload, want string }{
		{"role_issue_write_started", `{"role":"r","role_id":1,"job":9,"tool":"issue_comment","issue":7,"idempotency_key":"k"}`,
			"role r: issue_comment on issue 7 started turn=9"},
		{"role_issue_write_started", `{"role":"r","job":9,"tool":"issue_create","outcome_not_recorded":true}`,
			"role r: issue_create started, outcome not recorded turn=9"},
		{"role_issue_written", `{"role":"r","job":9,"tool":"issue_create","issue":12,"url":"http://f/12"}`,
			"role r: issue_create on issue 12 written turn=9 url=http://f/12"},
		{"role_issue_written", `{"role":"r","job":9,"tool":"issue_close","issue":7,"url":"http://f/c","status":"closed"}`,
			"role r: issue_close on issue 7 written turn=9 url=http://f/c state=closed"},
		{"role_issue_written", `{"role":"r","job":9,"tool":"issue_label","issue":7,"labels_added":["a","b"],"labels_removed":["c"]}`,
			"role r: issue_label on issue 7 written turn=9 added=a,b removed=c"},
		{"role_issue_written", `{"role":"r","job":9,"tool":"issue_label","issue":7,"labels_added":["a"],"labels_not_removed":["b"],"outcome_unknown":true}`,
			"role r: issue_label on issue 7 written, the rest of unknown outcome turn=9 added=a unknown_removed=b"},
		{"role_issue_written", `{"role":"r","job":9,"tool":"issue_reopen","issue":7,"url":"http://f/c","outcome_unknown":true,"state_unknown":"open"}`,
			"role r: issue_reopen on issue 7 written, the rest of unknown outcome turn=9 url=http://f/c unknown_state=open"},
		{"role_issue_write_failed", `{"role":"r","job":9,"tool":"issue_label","issue":7,"labels_not_removed":["x"],"reason":"HTTP 500:\nlocked"}`,
			"role r: issue_label on issue 7 failed turn=9 not_removed=x reason=HTTP 500: locked"},
	} {
		it := Item{Type: TypeEvent, Kind: c.kind, Payload: []byte(c.payload)}
		if got := summary(it); got != c.want {
			t.Errorf("%s: summary %q; want %q", c.kind, got, c.want)
		}
		row, ok := EventRow(it, time.UTC, Titles{})
		if !ok || row.Kind != "role" || row.Title != c.want || !strings.HasPrefix(row.What, "issue") {
			t.Errorf("%s: row %+v, %v", c.kind, row, ok)
		}
	}
}

// TestRoleIssueSummaryWriteKey: the machine key a write used and its
// forge user end the line, after every other word; empty, they add
// nothing.
func TestRoleIssueSummaryWriteKey(t *testing.T) {
	for _, c := range []struct{ kind, payload, want string }{
		{"role_issue_write_started", `{"role":"r","job":9,"tool":"issue_comment","issue":7,"write_key":"role","forge_user":"bot-r"}`,
			"role r: issue_comment on issue 7 started turn=9 write_key=role forge_user=bot-r"},
		{"role_issue_written", `{"role":"r","job":9,"tool":"issue_create","issue":12,"url":"http://f/12","write_key":"host"}`,
			"role r: issue_create on issue 12 written turn=9 url=http://f/12 write_key=host"},
		{"role_issue_write_failed", `{"role":"r","job":9,"tool":"issue_label","issue":7,"labels_not_removed":["x"],"reason":"HTTP 403","write_key":"role","forge_user":"bot-r"}`,
			"role r: issue_label on issue 7 failed turn=9 not_removed=x reason=HTTP 403 write_key=role forge_user=bot-r"},
	} {
		it := Item{Type: TypeEvent, Kind: c.kind, Payload: []byte(c.payload)}
		if got := summary(it); got != c.want {
			t.Errorf("%s: summary %q; want %q", c.kind, got, c.want)
		}
	}
}
