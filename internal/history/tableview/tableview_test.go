package tableview

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/term"
)

func TestStatusWidthsTimeIsReadableTime(t *testing.T) {
	it := history.Item{Type: history.TypeEvent, Kind: "task_done", CreatedAt: "2026-10-20T15:02:45.123456789Z"}
	row, ok := history.EventRow(it, time.UTC, history.Titles{})
	if !ok {
		t.Fatal("task_done is not a table row")
	}
	if row.Time != "10-20 15:02" {
		t.Fatalf("time cell = %q, want %q", row.Time, "10-20 15:02")
	}
	got := StatusWidths(history.Titles{}).Time
	if want := term.CellWidth(row.Time); got != want {
		t.Errorf("StatusWidths(...).Time = %d, want the readable time cell's width %d", got, want)
	}
	if got != 11 {
		t.Errorf("StatusWidths(...).Time = %d, want 11", got)
	}
	if tableTimeWidth != 11 {
		t.Errorf("tableTimeWidth = %d, want 11", tableTimeWidth)
	}
}

func TestWriteTableLines(t *testing.T) {
	style := term.Style{}
	w := history.TableWidths{Time: 11, Kind: 4, Number: 4, What: 6, Title: 3}
	rows := []history.TableRow{
		{Time: "10-20 15:02", Kind: "task", Number: "#id", What: "done", Title: "t", Handback: "STOPPED  \nTrigger  y  "},
		{Time: "10-20 15:02", Kind: "plan", Number: "#p", What: "done"},
	}
	want := Line(rows[0], w, style) + "\n" +
		"  STOPPED\n" +
		"  Trigger  y\n" +
		Line(rows[1], w, style) + "\n"
	var b bytes.Buffer
	if err := WriteTable(&b, rows, w, style); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if got != want {
		t.Errorf("WriteTable =\n%q\nwant\n%q", got, want)
	}
	for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
		if strings.HasSuffix(line, " ") {
			t.Errorf("line %q ends with a space", line)
		}
	}

	failErr := errors.New("write refused")
	for _, failAt := range []int{0, 1} {
		err := WriteTable(&failingWriter{err: failErr, failAt: failAt}, rows[:1], w, style)
		if err != failErr {
			t.Errorf("failing write %d: WriteTable error = %v, want the writer's own error", failAt, err)
		}
	}
}

type failingWriter struct {
	err    error
	writes int
	failAt int
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.writes == w.failAt {
		return 0, w.err
	}
	w.writes++
	return len(p), nil
}

func TestLineKeepsWideCellsAndTrims(t *testing.T) {
	style := term.Style{}
	w := history.TableWidths{Time: 11, Kind: 4, Number: 3, What: 6, Title: 3}

	wide := history.TableRow{Time: "10-20 15:02", Kind: "review", Number: "#long", What: "landed, push waits", Title: "a much longer title", Commit: "abcdef0"}
	wantWide := "10-20 15:02  review  #long  landed, push waits  a much longer title  abcdef0"
	if got := Line(wide, w, style); got != wantWide {
		t.Errorf("wide line =\n%q\nwant\n%q", got, wantWide)
	}

	normal := history.TableRow{Time: "10-20 15:02", Kind: "task", Number: "#n", What: "done", Title: "t", Commit: "abcdef0"}
	wantNormal := "10-20 15:02  task  #n   done    t    abcdef0"
	if got := Line(normal, w, style); got != wantNormal {
		t.Errorf("normal line =\n%q\nwant\n%q", got, wantNormal)
	}

	short := history.TableRow{Time: "10-20 15:02", Kind: "task", Number: "#n", What: "done"}
	wantShort := "10-20 15:02  task  #n   done"
	gotShort := Line(short, w, style)
	if gotShort != wantShort {
		t.Errorf("short line =\n%q\nwant\n%q", gotShort, wantShort)
	}
	if strings.HasSuffix(gotShort, " ") {
		t.Errorf("short line %q ends with a space", gotShort)
	}
}
