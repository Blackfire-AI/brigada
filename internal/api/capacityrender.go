package api

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/caps"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/term"
)

// CapacityTables renders the capacity snapshot (§12.2) as two aligned
// tables for a terminal. AGENTS: each agent's harness/model, tier, effort,
// cost weight, running jobs against its effective cap — its own cap folded
// with the global layer — and the layer that binds it, then its quota —
// ready, cooling until a local time, or broken. LAYERS: each cap layer's
// name and key, its cap, use and queue depth. A third table, PINS, lists the
// queued jobs pinned to an agent — job, task, kind, agent, whether the pin
// can place and the cap hold if any — and is left out when none is. A
// fourth table, HEADROOM, lists each account a project's foreman reserves
// headroom on (§8.2) — project, account and the cap task workers see
// there — and is left out when none is. style supplies the colour;
// with a plain style the text is the same and has no escapes. The last
// column of each table is cut to fit width.
func CapacityTables(snap engine.CapacitySnapshot, now time.Time, style term.Style, width int) string {
	lines := AgentsTable(snap, now, style, width)
	lines = append(lines, "", style.Bold("LAYERS"))
	rows := [][]capCell{capHeader(style, "LAYER", "KEY", "CAP", "USE", "QUEUE")}
	for _, l := range snap.Layers {
		rows = append(rows, []capCell{
			plainCell(l.Layer),
			plainCell(layerKey(l)),
			plainCell(capLimit(l.Cap)),
			plainCell(strconv.Itoa(l.Use)),
			plainCell(strconv.Itoa(l.Queue)),
		})
	}
	lines = append(lines, alignCapacity(rows, width)...)
	if len(snap.Pins) > 0 {
		lines = append(lines, "", style.Bold("PINS"))
		rows := [][]capCell{capHeader(style, "JOB", "TASK", "KIND", "AGENT", "STATE", "HELD")}
		for _, p := range snap.Pins {
			task := "-"
			if p.TaskID != 0 {
				task = strconv.FormatInt(p.TaskID, 10)
			}
			held := "-"
			if p.HeldLayer != "" {
				held = p.HeldLayer
				if p.HeldKey != "" {
					held += " " + p.HeldKey
				}
			}
			rows = append(rows, []capCell{
				plainCell(strconv.FormatInt(p.JobID, 10)),
				plainCell(task),
				plainCell(p.Kind),
				plainCell(strconv.FormatInt(p.AgentID, 10) + " " + p.Harness + "/" + p.Model),
				pinStateCell(p, now, style),
				plainCell(held),
			})
		}
		lines = append(lines, alignCapacity(rows, width)...)
	}
	if len(snap.Headroom) > 0 {
		lines = append(lines, "", style.Bold("HEADROOM"))
		rows := [][]capCell{capHeader(style, "PROJECT", "ACCOUNT", "CAP")}
		for _, h := range snap.Headroom {
			rows = append(rows, []capCell{
				plainCell(strconv.FormatInt(h.ProjectID, 10)),
				plainCell(h.Account),
				plainCell(capLimit(h.Cap)),
			})
		}
		lines = append(lines, alignCapacity(rows, width)...)
	}
	return strings.Join(lines, "\n")
}

// AgentsTable is the AGENTS table of CapacityTables alone, as lines.
func AgentsTable(snap engine.CapacitySnapshot, now time.Time, style term.Style, width int) []string {
	var lines []string
	lines = append(lines, style.Bold("AGENTS"))
	if len(snap.Agents) == 0 {
		lines = append(lines, "  no agents advertised")
	} else {
		rows := [][]capCell{capHeader(style, "AGENT", "TIER", "EFFORT", "COST", "RUNNING/CAP", "QUOTA")}
		global := GlobalCap(snap)
		for _, a := range snap.Agents {
			rows = append(rows, []capCell{
				plainCell(a.Harness + "/" + a.Model),
				plainCell(a.Tier),
				plainCell(a.Effort),
				plainCell(strconv.Itoa(a.Cost)),
				plainCell(RunningCap(a, global)),
				quotaCell(a, now, style),
			})
		}
		lines = append(lines, alignCapacity(rows, width)...)
	}
	return lines
}

// capCell is one table cell: its plain text, and the style that colours
// it. Padding is worked out from the text, so the colour adds no width.
type capCell struct {
	text  string
	style func(string) string
}

func plainCell(text string) capCell {
	return capCell{text: text, style: func(s string) string { return s }}
}

func capHeader(style term.Style, names ...string) []capCell {
	cells := make([]capCell, len(names))
	for i, name := range names {
		cells[i] = capCell{text: name, style: style.Dim}
	}
	return cells
}

// quotaCell is an agent's quota state: ready, cooling until the local
// time the cooling lapses with any model line named, or broken.
func quotaCell(a engine.CapacityAgent, now time.Time, style term.Style) capCell {
	switch a.Quota {
	case "broken":
		return capCell{text: "broken", style: style.Bad}
	case "cooling":
		text := "cooling "
		if a.CoolingModel != "" {
			text += a.CoolingModel + " "
		}
		return capCell{text: text + "until " + LocalClock(a.CoolingUntil, now), style: style.Warn}
	}
	return plainCell("ready")
}

// pinStateCell is a pin's state: ready, cooling until the local time the
// cooling lapses with any model line named, broken, or capped_at_0.
func pinStateCell(p engine.CapacityPin, now time.Time, style term.Style) capCell {
	switch p.State {
	case engine.PinBroken, engine.PinCappedAtZero:
		return capCell{text: p.State, style: style.Bad}
	case engine.PinCooling:
		text := "cooling "
		if p.CoolingModel != "" {
			text += p.CoolingModel + " "
		}
		return capCell{text: text + "until " + LocalClock(p.CoolingUntil, now), style: style.Warn}
	}
	return plainCell(p.State)
}

// LocalClock is a stored UTC stamp as a clock time in now's zone (the
// local zone when now is time.Now): the hour and minute on the day of now,
// the date too on any other day. A stamp that does not parse is shown as
// it is.
func LocalClock(stamp string, now time.Time) string {
	t, err := time.Parse(engine.TimeLayout, stamp)
	if err != nil {
		return stamp
	}
	t = t.In(now.Location())
	if t.Format("2006-01-02") == now.Format("2006-01-02") {
		return t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

// RunningCap is an agent's running jobs against its effective cap — the
// smaller of the agent's own cap and the snapshot's global cap — with the
// layer that binds it: "1/4 (runner)", "1/8 (global)", or "1/none" when no
// layer caps it. A tie names the agent's own layer.
func RunningCap(a engine.CapacityAgent, global *int) string {
	limit, layer := a.Cap, a.CapLayer
	if global != nil && (limit == nil || *global < *limit) {
		limit, layer = global, caps.LayerGlobal
	}
	text := strconv.Itoa(a.Running) + "/" + capLimit(limit)
	if limit != nil {
		text += " (" + layer + ")"
	}
	return text
}

// GlobalCap is the snapshot's global layer cap, nil when there is no
// global layer or the layer is uncapped. Plan layers stay out of an
// agent's effective cap: they bound a plan, not an agent.
func GlobalCap(snap engine.CapacitySnapshot) *int {
	for _, l := range snap.Layers {
		if l.Layer == caps.LayerGlobal {
			return l.Cap
		}
	}
	return nil
}

// capLimit is one cap as the tables show it: "none" for an uncapped
// layer, the number otherwise. 0 stays "0", a layer capped at nothing.
func capLimit(cap *int) string {
	if cap == nil {
		return "none"
	}
	return strconv.Itoa(*cap)
}

// layerKey names a layer row's instance: the runner or plan id, the
// account or model label, "-" for a layer with no instance (global).
func layerKey(l engine.CapacityLayer) string {
	key := ""
	switch l.Layer {
	case caps.LayerRunner:
		key = strconv.FormatInt(l.RunnerID, 10)
	case caps.LayerAccount:
		key = l.Account
	case caps.LayerModel:
		key = l.Model
	case caps.LayerPlan:
		key = strconv.FormatInt(l.PlanID, 10)
	}
	if key == "" {
		return "-"
	}
	return key
}

// alignCapacity lays rows out in columns two spaces apart. Every column
// but the last is padded to its widest cell; the last is not padded and
// is cut with "..." to the width the others leave.
func alignCapacity(rows [][]capCell, width int) []string {
	last := len(rows[0]) - 1
	widths := make([]int, last)
	for _, r := range rows {
		for c := range last {
			widths[c] = max(widths[c], utf8.RuneCountInString(r[c].text))
		}
	}
	used := 0
	for _, w := range widths {
		used += w + 2
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		var b strings.Builder
		for c := range last {
			b.WriteString(r[c].style(r[c].text))
			b.WriteString(strings.Repeat(" ", widths[c]-utf8.RuneCountInString(r[c].text)+2))
		}
		b.WriteString(r[last].style(fitCell(r[last].text, width-used)))
		out = append(out, b.String())
	}
	return out
}

// fitCell cuts text to room runes, ending it with "...", when it is longer
// and room leaves space for the cut; otherwise it is returned whole.
func fitCell(text string, room int) string {
	if n := utf8.RuneCountInString(text); n > room && room > 3 {
		return string([]rune(text)[:room-3]) + "..."
	}
	return text
}
