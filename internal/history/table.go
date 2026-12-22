package history

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// TableRows is how many rows the bare view of `brigada history` prints
// unless it is asked for them all.
const TableRows = 50

// Titles are the plan and task titles a table row looks up by number.
type Titles struct {
	Plans map[int64]string
	Tasks map[int64]string
}

// TableRow is one row of the bare view: the cells of an allowlisted event.
type TableRow struct {
	Time, Kind, Number, What, Title string
	// Commit is the landing's short commit; it opens the commit column.
	Commit string
	// AfterLandFailed is set on a landing whose after_land failed; the row
	// then ends with the text AfterLandText names.
	AfterLandFailed bool
	// Handback is the handback text of a role event that carries one; it
	// follows the row, indented.
	Handback      string
	afterLandTask int64
}

// AfterLandText is the tail of a landing row whose after_land failed.
func (r TableRow) AfterLandText() string {
	if !r.AfterLandFailed {
		return ""
	}
	return "after-land failed: --task " + strconv.FormatInt(r.afterLandTask, 10)
}

// TableWidths are the widths the columns are padded to. A column of width 0
// holding no text on a row takes no width and no gap.
type TableWidths struct {
	Time, Kind, Number, What int
	// Title is the width of the title column on a row that has a commit; a
	// title on any other row is its last cell and is never padded.
	Title int
}

// EventRow is an item as a table row, or false when the item is not on the
// allowlist EventColumns accepts. Times show in loc.
func EventRow(it Item, loc *time.Location, titles Titles) (TableRow, bool) {
	clock := func(stamp string) string { return readableTime(stamp, loc) }
	if it.Type == TypeEvent {
		if line, handback, ok := roleEventText(it.Kind, it.Payload); ok {
			return TableRow{Time: readableTime(it.CreatedAt, loc), Kind: "role", What: roleRowWhat[it.Kind],
				Title: line, Handback: strings.TrimRight(handback, "\n")}, true
		}
	}
	cols, ok := EventColumns(it, clock)
	if !ok {
		return TableRow{}, false
	}
	row := TableRow{Time: readableTime(it.CreatedAt, loc), Kind: cols.Kind, What: cols.What}
	if cols.Number != 0 {
		row.Number = "#" + strconv.FormatInt(cols.Number, 10)
	}
	title := cols.Subject
	switch cols.Kind {
	case "plan":
		title = titles.Plans[cols.Number]
	case "task":
		title = titles.Tasks[cols.Number]
		// A landing that reused its approved head's check says so beside
		// the title (§7.1), so the skip never reads as a missing check. A
		// heavy retry keeps beside it the agent it moved to, the one that
		// failed and the reason (§8), which the title alone would hide.
		if (it.Kind == "task_landed" || it.Kind == "task_heavy_retry") && cols.Subject != "" {
			if title == "" {
				title = cols.Subject
			} else {
				title += " · " + cols.Subject
			}
		}
	case "review":
		if cols.Number != 0 {
			title = titles.Tasks[cols.Number]
		} else {
			// A branch review: its job is how its findings are opened.
			title = strings.Join(strings.Fields(cols.Subject), " ")
			if it.JobID != 0 {
				job := "job " + strconv.FormatInt(it.JobID, 10)
				if title == "" {
					title = job
				} else {
					title += " · " + job
				}
			}
		}
	case "report":
		row.Number, row.What = cols.What, ""
	}
	row.Title = strings.Join(strings.Fields(title), " ")
	if it.Kind == "task_landed" || it.Kind == "task_pushed" {
		var p struct {
			Commit    string `json:"commit"`
			AfterLand string `json:"after_land_error"`
		}
		_ = json.Unmarshal(it.Payload, &p)
		if r := []rune(p.Commit); len(r) > 7 {
			p.Commit = string(r[:7])
		}
		row.Commit = p.Commit
		if p.AfterLand != "" {
			row.AfterLandFailed, row.afterLandTask = true, it.TaskID
		}
	}
	return row, true
}
