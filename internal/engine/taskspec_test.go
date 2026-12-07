package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/history"
)

// TestPendingTaskSpecIsReadableInHistory (#313): a task waiting on a dep
// has no job, yet its history shows its spec — as created, as respecified
// and when added by an amendment — and its pending note, through both the
// rendering the MCP history uses and the one `brigada history --task` does.
func TestPendingTaskSpecIsReadableInHistory(t *testing.T) {
	e := newEnv(t)
	res := e.twoStep()
	ship := res.Tasks[1].TaskID

	check := func(task int64, note string) {
		t.Helper()
		page, err := e.eng.History(e.ctx, HistoryQuery{TaskID: task})
		if err != nil {
			t.Fatalf("history: %v", err)
		}
		var specs []string
		for _, it := range page.Items {
			if it.Kind == msgKindTaskSpec {
				specs = append(specs, it.Content)
			}
		}
		want := e.str("SELECT spec FROM tasks WHERE id = ?", task)
		if len(specs) == 0 || specs[len(specs)-1] != want {
			t.Fatalf("task %d specs in history = %q, want the latest %q", task, specs, want)
		}
		var raw, readable strings.Builder
		if err := history.Render(&raw, page.Items); err != nil {
			t.Fatal(err)
		}
		if err := history.RenderReadable(&readable, page.Items, time.UTC); err != nil {
			t.Fatal(err)
		}
		first, _, _ := strings.Cut(want, "\n")
		for name, out := range map[string]string{"raw": raw.String(), "readable": readable.String()} {
			if !strings.Contains(out, first) || !strings.Contains(out, note) {
				t.Errorf("%s history of task %d lacks the spec or the note %q:\n%s", name, task, note, out)
			}
		}
		if got := e.queuedWork(task); got != 0 {
			t.Errorf("task %d has %d queued jobs, want none", task, got)
		}
	}

	check(ship, "")
	e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "ship it differently"}}})
	check(ship, "")
	e.amend(res.PlanID, PlanAmendment{Respec: []PlanRespec{{Task: "ship", Spec: "also tag it", Mode: RespecAppend}}})
	check(ship, "")
	e.amend(res.PlanID, PlanAmendment{Note: []PlanNote{{Task: "ship", Note: "mind the tag"}}})
	check(ship, "mind the tag")
	added := e.amend(res.PlanID, PlanAmendment{Add: []PlanTask{{Name: "later", Spec: "announce it", Deps: []string{"ship"}}}})
	check(added.Added[0].TaskID, "")
}
