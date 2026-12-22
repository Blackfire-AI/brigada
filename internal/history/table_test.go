package history_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/history/tableview"
	"github.com/Blackfire-AI/brigada/internal/logo"
	"github.com/Blackfire-AI/brigada/internal/term"
)

// tableEvent is history.TableEvent, under the name the moved tests already use.
var tableEvent = history.TableEvent

func tableRows(t *testing.T, items []history.Item, titles history.Titles) []history.TableRow {
	t.Helper()
	var rows []history.TableRow
	for _, it := range items {
		if row, ok := history.EventRow(it, time.UTC, titles); ok {
			rows = append(rows, row)
		}
	}
	return rows
}

func tableText(t *testing.T, rows []history.TableRow, w history.TableWidths, style term.Style) string {
	t.Helper()
	var b bytes.Buffer
	if err := tableview.WriteTable(&b, rows, w, style); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

var tableTitles = history.Titles{
	Plans: map[int64]string{107: "top keeps its last column and redraws on resize"},
	Tasks: map[int64]string{353: "top: keep the last column and redraw on resize", 356: "top: EVENTS rows\nread as a table"},
}

func TestTableGolden(t *testing.T) {
	items := []history.Item{
		tableEvent("2026-11-05T14:55:00.000000000Z", "task_landed", 353, 0, `{"commit":"e899618aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`),
		tableEvent("2026-11-05T15:06:00.000000000Z", "plan_done", 356, 0, `{"plan":107}`),
		tableEvent("2026-11-05T15:06:30.000000000Z", "foreman_report", 0, 2925, `{"report":"x"}`),
		tableEvent("2026-11-05T15:46:00.000000000Z", "task_done", 356, 0, `{}`),
		tableEvent("2026-11-05T15:51:00.000000000Z", "task_landed", 356, 0, `{"commit":"e357f12bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`),
		{Type: history.TypeMessage, ID: 9, Kind: "worker_result", Content: "noise", CreatedAt: "2026-11-05T15:52:00.000000000Z"},
	}
	rows := tableRows(t, items, tableTitles)
	want := "11-05 14:55  task    #353   landed  top: keep the last column and redraw on resize  e899618\n" +
		"11-05 15:06  plan    #107   done    top keeps its last column and redraws on resize\n" +
		"11-05 15:06  report  #2925\n" +
		"11-05 15:46  task    #356   done    top: EVENTS rows read as a table\n" +
		"11-05 15:51  task    #356   landed  top: EVENTS rows read as a table                e357f12\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}

func TestTableShortCommit(t *testing.T) {
	sha := "9f21ab3c4d5e6f708192a3b4c5d6e7f890123456"
	rows := tableRows(t, []history.Item{
		history.ReadableEvent("task_landed", 3, 0, `{"commit":"`+sha+`","pushed":"pushed"}`),
		history.ReadableEvent("task_landed", 3, 0, `{"commit":"`+sha+`","pushed":"waiting"}`),
		history.ReadableEvent("task_pushed", 3, 0, `{"commit":"`+sha+`"}`),
		history.ReadableEvent("task_landed", 3, 0, `{"commit":"abc"}`),
		history.ReadableEvent("task_landed", 3, 0, `{}`),
		history.ReadableEvent("task_done", 3, 0, `{"commit":"`+sha+`"}`),
	}, history.Titles{Tasks: map[int64]string{3: "t"}})
	want := "10-20 15:02  task  #3  landed              t  9f21ab3\n" +
		"10-20 15:02  task  #3  landed, push waits  t  9f21ab3\n" +
		"10-20 15:02  task  #3  pushed              t  9f21ab3\n" +
		"10-20 15:02  task  #3  landed              t  abc\n" +
		"10-20 15:02  task  #3  landed              t\n" +
		"10-20 15:02  task  #3  done                t\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}

func TestTableBlankNumberAndTitle(t *testing.T) {
	rows := tableRows(t, []history.Item{
		history.ReadableEvent("plan_done", 0, 0, `{}`),
		history.ReadableEvent("task_landed", 5, 0, `{"commit":"abcdef0123"}`),
		history.ReadableEvent("task_landed", 6, 0, `{"commit":"1234567890"}`),
	}, history.Titles{Tasks: map[int64]string{6: "six"}})
	want := "10-20 15:02  plan      done\n" +
		"10-20 15:02  task  #5  landed       abcdef0\n" +
		"10-20 15:02  task  #6  landed  six  1234567\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}

// TestTableCheckReused: a landing that reused its approved head's check
// says so beside its title (§7.1); one that ran its check shows the title
// alone.
func TestTableCheckReused(t *testing.T) {
	rows := tableRows(t, []history.Item{
		history.ReadableEvent("task_landed", 6, 0, `{"commit":"1234567890","check_reused_job":41}`),
		history.ReadableEvent("task_landed", 6, 0, `{"commit":"1234567890"}`),
	}, history.Titles{Tasks: map[int64]string{6: "six"}})
	want := "10-20 15:02  task  #6  landed  six · check skipped on an identical tree, reusing job 41's  1234567\n" +
		"10-20 15:02  task  #6  landed  six                                                         1234567\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}

// TestTableHeavyRetry: the ladder's one extra heavy attempt says beside the
// task's title the agent it moved to, the one that failed and the reason
// (§8), as a landing shows its reused check; with no title the line is the
// subject alone, and another task kind keeps the title alone.
func TestTableHeavyRetry(t *testing.T) {
	it := history.ReadableEvent("task_heavy_retry", 7, 0, history.HeavyRetryPayload)
	rows := tableRows(t, []history.Item{it}, history.Titles{Tasks: map[int64]string{7: "seven"}})
	want := "10-20 15:02  task  #7  heavy retry  seven · claude/fable after claude/opus failed: fix_rounds spent\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
	rows = tableRows(t, []history.Item{it}, history.Titles{})
	want = "10-20 15:02  task  #7  heavy retry  claude/fable after claude/opus failed: fix_rounds spent\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table without a title =\n%s\nwant\n%s", got, want)
	}
	// The rule is the landing's and the heavy retry's alone: another task
	// kind with a subject shows the title in its place, as before.
	stopped := history.ReadableEvent("task_failed", 7, 0, `{"branch":"brigada/task-7","files_changed":3,"lines_added":120,"lines_removed":8}`)
	rows = tableRows(t, []history.Item{stopped}, history.Titles{Tasks: map[int64]string{7: "seven"}})
	if got, want := tableText(t, rows, tableview.FitWidths(rows), term.Style{}), "10-20 15:02  task  #7  failed  seven\n"; got != want {
		t.Errorf("table of a failed task =\n%s\nwant\n%s", got, want)
	}
}

func TestTableBranchReview(t *testing.T) {
	rows := tableRows(t, []history.Item{
		history.ReadableEvent("review_verdict", 0, 2900, `{"status":"approve","branch":"fix/x"}`),
		history.ReadableEvent("review_verdict", 0, 2901, `{"status":"changes"}`),
		history.ReadableEvent("review_verdict", 0, 0, `{"status":"changes","branch":"fix/y"}`),
		history.ReadableEvent("review_verdict", 4, 2902, `{"status":"approve","branch":"task/4"}`),
		history.ReadableEvent("task_landed", 4, 0, `{"commit":"abcdef0123"}`),
	}, history.Titles{Tasks: map[int64]string{4: "four"}})
	got := tableText(t, rows, tableview.FitWidths(rows), term.Style{})
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("table =\n%s", got)
	}
	for i, wantPart := range []string{"approve  fix/x · job 2900", "changes  job 2901", "changes  fix/y", "approve  four", "landed   four  abcdef0"} {
		if !strings.HasSuffix(lines[i], wantPart) {
			t.Errorf("line %d = %q, want it to end %q", i, lines[i], wantPart)
		}
	}
	if rows[0].Number != "" || rows[1].Number != "" || rows[2].Number != "" {
		t.Errorf("a branch review has a number: %+v", rows[:3])
	}
	if strings.Contains(lines[3], "job") || rows[3].Number != "#4" {
		t.Errorf("a review with a task id shows a job: %q", lines[3])
	}
	// the branch-review titles do not widen the commit column
	if !strings.HasSuffix(lines[4], "landed   four  abcdef0") {
		t.Errorf("commit column moved: %q", lines[4])
	}
}

func TestTableAfterLand(t *testing.T) {
	colour := term.New(logo.Caps{Color: logo.Color256, UTF8: true})
	for _, kind := range []string{"task_landed", "task_pushed"} {
		failed := tableRows(t, []history.Item{history.ReadableEvent(kind, 7, 0, `{"commit":"abcdef0123","after_land_error":"exit 3: boom","push_cmd":"git push"}`)}, history.Titles{Tasks: map[int64]string{7: "seven"}})
		clean := tableRows(t, []history.Item{history.ReadableEvent(kind, 7, 0, `{"commit":"abcdef0123"}`)}, history.Titles{Tasks: map[int64]string{7: "seven"}})
		w := tableview.FitWidths(failed)
		base := tableview.Line(failed[0], w, term.Style{})
		tail := "after-land failed: --task 7"
		if !strings.HasSuffix(base, "seven  abcdef0  "+tail) || strings.Contains(base, "\x1b") || strings.Contains(base, "boom") || strings.Contains(base, "git push") {
			t.Errorf("%s plain line = %q", kind, base)
		}
		if got, want := tableview.Line(failed[0], w, colour), strings.TrimSuffix(base, tail)+colour.Bad(tail); got != want || !strings.Contains(got, "\x1b") {
			t.Errorf("%s coloured line = %q, want %q", kind, got, want)
		}
		if got := tableview.Line(clean[0], tableview.FitWidths(clean), colour); strings.Contains(got, "after-land") || strings.Contains(got, "\x1b") {
			t.Errorf("%s clean line has a tail: %q", kind, got)
		}
	}
	// no commit: one gap after the title; the tail never widens a column
	rows := tableRows(t, []history.Item{
		history.ReadableEvent("task_landed", 7, 0, `{"after_land_error":"x"}`),
		history.ReadableEvent("task_landed", 8, 0, `{"commit":"abcdef0"}`),
	}, history.Titles{Tasks: map[int64]string{7: "seven", 8: "e"}})
	want := "10-20 15:02  task  #7  landed  seven  after-land failed: --task 7\n" +
		"10-20 15:02  task  #8  landed  e  abcdef0\n"
	if got := tableText(t, rows, tableview.FitWidths(rows), term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}

func TestTableStatusWidths(t *testing.T) {
	w := tableview.StatusWidths(history.Titles{Plans: map[int64]string{1234: "p"}, Tasks: map[int64]string{7: "a  b\nc", 20: "xy"}})
	if w.Kind != 6 || w.What != 18 || w.Number != 5 || w.Title != 5 || w.Time != 11 {
		t.Errorf("widths = %+v", w)
	}
	// A commit aligns with no look-ahead; a wide cell shifts its row only.
	rows := tableRows(t, []history.Item{
		history.ReadableEvent("task_landed", 7, 0, `{"commit":"abcdef0"}`),
		history.ReadableEvent("task_landed", 123456, 0, `{"commit":"abcdef0"}`),
		history.ReadableEvent("foreman_report", 0, 2925, `{}`),
		history.ReadableEvent("task_landed", 20, 0, `{"commit":"abcdef0"}`),
	}, history.Titles{Tasks: map[int64]string{7: "a b c", 20: "xy", 123456: "a much longer title"}})
	want := "10-20 15:02  task    #7     landed              a b c  abcdef0\n" +
		"10-20 15:02  task    #123456  landed              a much longer title  abcdef0\n" +
		"10-20 15:02  report  #2925\n" +
		"10-20 15:02  task    #20    landed              xy     abcdef0\n"
	if got := tableText(t, rows, w, term.Style{}); got != want {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}
