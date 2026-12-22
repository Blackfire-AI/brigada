// Package tableview is the terminal table rendering of history's rows, kept
// apart from the data so that the engine links no terminal styling.
package tableview

import (
	"io"
	"strconv"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/term"
)

// tableTimeWidth is the width of the `MM-DD HH:MM` cell history's readable
// time lays out.
const tableTimeWidth = len("01-02 15:04")

// FitWidths are the widths that fit exactly the rows given: each column the
// widest of its cells, the title the widest among rows with a commit.
func FitWidths(rows []history.TableRow) history.TableWidths {
	var w history.TableWidths
	for _, r := range rows {
		w.Time = max(w.Time, term.CellWidth(r.Time))
		w.Kind = max(w.Kind, term.CellWidth(r.Kind))
		w.Number = max(w.Number, term.CellWidth(r.Number))
		w.What = max(w.What, term.CellWidth(r.What))
		if r.Commit != "" {
			w.Title = max(w.Title, term.CellWidth(r.Title))
		}
	}
	return w
}

// StatusWidths are the widths known before any row is read: a time, the
// widest kind (`review`) and what (`landed, push waits`), the widest `#id`
// of a plan or a task, and the widest task title, since a commit row's title
// is always a task title.
func StatusWidths(titles history.Titles) history.TableWidths {
	w := history.TableWidths{Time: tableTimeWidth, Kind: len("review"), What: len("landed, push waits")}
	for id := range titles.Plans {
		w.Number = max(w.Number, len(strconv.FormatInt(id, 10))+1)
	}
	for id, title := range titles.Tasks {
		w.Number = max(w.Number, len(strconv.FormatInt(id, 10))+1)
		w.Title = max(w.Title, term.CellWidth(strings.Join(strings.Fields(title), " ")))
	}
	return w
}

// Line is the row as one line in the widths given. A cell past its width is
// never cut: it runs on and shifts its row alone. Trailing spaces go.
func Line(row history.TableRow, w history.TableWidths, style term.Style) string {
	pad := func(cell string, width int) string {
		if n := width - term.CellWidth(cell); n > 0 {
			return cell + strings.Repeat(" ", n)
		}
		return cell
	}
	parts := []string{pad(row.Time, w.Time)}
	for _, c := range []struct {
		cell  string
		width int
	}{{row.Kind, w.Kind}, {row.Number, w.Number}, {row.What, w.What}} {
		if c.width == 0 && c.cell == "" {
			continue
		}
		parts = append(parts, pad(c.cell, c.width))
	}
	switch {
	case row.Commit != "":
		if w.Title > 0 || row.Title != "" {
			parts = append(parts, pad(row.Title, w.Title))
		}
		parts = append(parts, row.Commit)
	case row.Title != "":
		parts = append(parts, row.Title)
	}
	if row.AfterLandFailed {
		parts = append(parts, style.Bad(row.AfterLandText()))
	}
	return strings.TrimRight(strings.Join(parts, "  "), " ")
}

// WriteTable writes the rows, one line each, in the widths given.
func WriteTable(out io.Writer, rows []history.TableRow, w history.TableWidths, style term.Style) error {
	for _, r := range rows {
		if _, err := io.WriteString(out, Line(r, w, style)+"\n"); err != nil {
			return err
		}
		if r.Handback != "" {
			for _, l := range strings.Split(r.Handback, "\n") {
				if _, err := io.WriteString(out, strings.TrimRight("  "+l, " ")+"\n"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
