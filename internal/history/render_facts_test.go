package history

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

const renderFactsStamp = "2026-10-20T15:02:45.123456789Z"

func renderFactsItem(kind string, task, job int64, payload string) Item {
	return Item{Type: TypeEvent, ID: 1, Kind: kind, ProjectID: 1, TaskID: task, JobID: job,
		Payload: []byte(payload), CreatedAt: renderFactsStamp}
}

// TestRenderRawFactsGatedByWithWork pins the whole Render line of the
// check failures and coolings whose facts Render carries, and proves that
// RenderReadable shows none of them: its line is unchanged.
func TestRenderRawFactsGatedByWithWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		item Item
		want string
	}{
		{
			name: "task_check_failed, command, exit code and multi-line tail",
			item: renderFactsItem("task_check_failed", 7, 0,
				`{"status":"needs_foreman","check":"go test ./...","exit_code":3,"check_output":"FAIL TestBoom\nthe frobnicator was off","reason":"FAIL TestBoom\nthe frobnicator was off"}`),
			want: renderFactsStamp + " task_check_failed task 7: status=needs_foreman check=go test ./... exit_code=3 reason=FAIL TestBoom\n" +
				"  the frobnicator was off\n",
		},
		{
			name: "task_check_failed, a stored zero exit code",
			item: renderFactsItem("task_check_failed", 7, 0,
				`{"status":"needs_foreman","check":"go test ./...","exit_code":0,"reason":"the check failed"}`),
			want: renderFactsStamp + " task_check_failed task 7: status=needs_foreman check=go test ./... exit_code=0 reason=the check failed\n",
		},
		{
			name: "task_check_failed, an absent exit code",
			item: renderFactsItem("task_check_failed", 7, 0,
				`{"status":"needs_foreman","check":"go test ./...","reason":"the check failed"}`),
			want: renderFactsStamp + " task_check_failed task 7: status=needs_foreman check=go test ./... reason=the check failed\n",
		},
		{
			name: "agent_cooling, quota scope and until",
			item: renderFactsItem("agent_cooling", 7, 0,
				`{"account":"work","quota_scope":"opencode/zai-coding-plan","until":"2026-10-20T16:04:00.000000000Z"}`),
			want: renderFactsStamp + " agent_cooling task 7: quota_scope=opencode/zai-coding-plan until=2026-10-20T16:04:00.000000000Z\n",
		},
		{
			name: "agent_cooling, account, model line and until",
			item: renderFactsItem("agent_cooling", 7, 0,
				`{"account":"work","cooling_model":"opus","until":"2026-10-20T16:04:00.000000000Z"}`),
			want: renderFactsStamp + " agent_cooling task 7: account=work cooling_model=opus until=2026-10-20T16:04:00.000000000Z\n",
		},
		{
			name: "agent_cooling without until",
			item: renderFactsItem("agent_cooling", 7, 0,
				`{"account":"work","cooling_model":"opus"}`),
			want: renderFactsStamp + " agent_cooling task 7: account=work cooling_model=opus\n",
		},
		{
			name: "task_out_of_rounds, a failed check spent the round",
			item: renderFactsItem("task_out_of_rounds", 7, 0,
				`{"status":"needs_foreman","check":"go test ./...","exit_code":3,"check_output":"FAIL TestBoom\nthe frobnicator was off","reason":"fix_rounds spent: FAIL TestBoom\nthe frobnicator was off"}`),
			want: renderFactsStamp + " task_out_of_rounds task 7: status=needs_foreman check=go test ./... exit_code=3 reason=fix_rounds spent: FAIL TestBoom\n" +
				"  the frobnicator was off\n",
		},
		{
			name: "task_out_of_rounds, a spent review round",
			item: renderFactsItem("task_out_of_rounds", 7, 0,
				`{"status":"needs_foreman","reason":"review_rounds spent: the reviewer asked again"}`),
			want: renderFactsStamp + " task_out_of_rounds task 7: status=needs_foreman reason=review_rounds spent: the reviewer asked again\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw bytes.Buffer
			if err := Render(&raw, []Item{tc.item}); err != nil {
				t.Fatalf("render: %v", err)
			}
			if got := raw.String(); got != tc.want {
				t.Errorf("Render = %q, want %q", got, tc.want)
			}
			var readable bytes.Buffer
			if err := RenderReadable(&readable, []Item{tc.item}, time.UTC); err != nil {
				t.Fatalf("render readable: %v", err)
			}
			for _, key := range []string{"check=", "exit_code=", "quota_scope=", "account=", "cooling_model=", "until="} {
				if strings.Contains(readable.String(), key) {
					t.Errorf("RenderReadable shows %q: %q", key, readable.String())
				}
			}
		})
	}
}
