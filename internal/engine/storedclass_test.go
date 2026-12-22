package engine

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/planfile"
)

// TestStoredSpikeTaskRunsAsAnswer: a task whose stored class is outside
// the class table (written directly in the store, as data from before
// the list closed) shows in status and history, ends done with no code
// review and never lands; a wait_landed dependent of it is released at
// its done, as a plain dependent is (§6.3 "Stored classes").
func TestStoredSpikeTaskRunsAsAnswer(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	res := e.createPlan([]PlanTask{
		{Name: "spike", Spec: "probe the api"},
		{Name: "verify", Spec: "verify", Deps: []string{"spike"}, WaitLanded: true},
		{Name: "plain", Spec: "plain", Deps: []string{"spike"}},
	})
	spike, verify, plain := res.Tasks[0].TaskID, res.Tasks[1].TaskID, res.Tasks[2].TaskID
	e.exec("UPDATE tasks SET class = 'spike' WHERE id = ?", spike)

	e.submit(e.workFor(spike))
	g := e.leaseAny(author)
	if g == nil || g.TaskID != spike {
		t.Fatalf("no work job of the spike task to lease: %+v", g)
	}
	if ans := e.complete(g, doneOn("task/1-1", passCheck)); ans != AnsOK {
		t.Fatalf("complete = %s", ans)
	}
	if got := e.str("SELECT state FROM tasks WHERE id = ?", spike); got != taskDone {
		t.Fatalf("spike state = %q, want done with no review", got)
	}
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind IN ('review', 'land')", spike); n != 0 {
		t.Errorf("review and land jobs of the spike task = %d, want none", n)
	}
	e.maybeLand(spike)
	if n := e.int("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND kind = 'land'", spike); n != 0 {
		t.Errorf("the land rule queued %d land jobs for the spike task, want none", n)
	}
	if n := e.int("SELECT COUNT(*) FROM landings WHERE task_id = ?", spike); n != 0 {
		t.Errorf("landings of the spike task = %d, want none", n)
	}
	for name, id := range map[string]int64{"verify": verify, "plain": plain} {
		if got := e.str("SELECT state FROM tasks WHERE id = ?", id); got != taskReady {
			t.Errorf("%s state = %q, want ready at the spike task's done", name, got)
		}
	}

	st, err := e.eng.Status(e.ctx, e.project)
	if err != nil {
		t.Fatal(err)
	}
	var shown bool
	for _, p := range st.Plans {
		for _, task := range p.Tasks {
			if task.ID != spike {
				continue
			}
			shown = true
			if task.Class != "spike" || task.State != taskDone || task.LandedLabel() != "" || task.LandReady != "" {
				t.Errorf("status task = class %q state %q label %q land_ready %q, want spike, done, no landing",
					task.Class, task.State, task.LandedLabel(), task.LandReady)
			}
		}
	}
	if !shown {
		t.Errorf("status does not show the spike task %d", spike)
	}

	page, err := e.eng.History(e.ctx, HistoryQuery{TaskID: spike})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, it := range page.Items {
		kinds = append(kinds, it.Kind)
	}
	if !slices.Contains(kinds, evTaskDone) {
		t.Errorf("history of the spike task = %v, want its task_done", kinds)
	}
}

// TestStoredSpikeTaskAmendments: plan_amend may still retier, respec and
// cancel a task of a stored class outside the table (§6.3 "Stored
// classes"); the amendment's own class check covers added tasks only.
func TestStoredSpikeTaskAmendments(t *testing.T) {
	e := newEnv(t)
	// Behind a dependency, so it stays pending: a respec is for a task
	// with no job yet.
	res := e.createPlan([]PlanTask{{Name: "first", Spec: "first"}, {Name: "spike", Spec: "probe", Deps: []string{"first"}}})
	spike := res.Tasks[1].TaskID
	e.exec("UPDATE tasks SET class = 'spike' WHERE id = ?", spike)

	am, err := e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Retier: []PlanRetier{{Task: "spike", Tier: "heavy"}},
	})
	if err != nil || !slices.Contains(am.Retiered, spike) {
		t.Fatalf("retier = %+v, %v; want the spike task retiered", am, err)
	}
	am, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Respec: []PlanRespec{{Task: "spike", Spec: "probe the other api", Mode: RespecReplace}},
	})
	if err != nil || !slices.Contains(am.Respecced, spike) {
		t.Fatalf("respec = %+v, %v; want the spike task respecced", am, err)
	}
	am, err = e.eng.AmendPlan(e.ctx, e.project, res.PlanID, PlanAmendment{
		Cancel: []PlanCancel{{Task: "spike", Reason: "not needed"}},
	})
	if err != nil || !slices.Contains(am.Cancelled, spike) {
		t.Fatalf("cancel = %+v, %v; want the spike task cancelled", am, err)
	}
	if got := e.str("SELECT class || ' ' || state FROM tasks WHERE id = ?", spike); got != "spike cancelled" {
		t.Errorf("spike task = %q, want its stored class kept and cancelled", got)
	}
}

// TestStoredApprovalClassesWithSpikeRunsPlans: an approval_classes value
// stored with a name outside the table (written directly in the store,
// in its own list format) still runs plans: the extra name has no
// effect on a plan of table classes.
func TestStoredApprovalClassesWithSpikeRunsPlans(t *testing.T) {
	e := newEnv(t)
	e.setSettings(`{"approval_classes": ["implement", "review", "answer", "spike"]}`)
	res := e.createPlan([]PlanTask{{Spec: "build"}, {Spec: "answer it", Class: "answer"}})
	if res.State != "active" {
		t.Fatalf("plan state = %q, want active", res.State)
	}
	for _, c := range res.Tasks {
		if got := e.taskState(c.TaskID); got != taskReady {
			t.Errorf("task %d = %q, want ready", c.TaskID, got)
		}
	}
}

// TestRecoverRestoresUnknownClass: plan recovery restores a class
// outside the table verbatim, refuses nothing, and writes one warning
// event per such task naming the task and its class (§6.3 "Stored
// classes"); a table class writes none.
func TestRecoverRestoresUnknownClass(t *testing.T) {
	r := newRecoverEnv(t)
	at := time.Date(2026, 10, 12, 13, 0, 0, 0, time.UTC)
	r.pushFile(planfile.Plan{ID: 90, Title: "old classes", State: "active", Created: at, Updated: at,
		Tasks: []planfile.Task{
			{ID: 901, Name: "probe", Title: "probe", Class: "spike", State: "ready"},
			{ID: 902, Name: "build", Title: "build", Class: "implement", State: "pending", Deps: []string{"probe"}},
		}})
	res := r.recoverPlans()
	var rebuilt bool
	for _, p := range res {
		if p.PlanID == 90 {
			rebuilt = p.Action == PlanRebuilt
		}
	}
	if !rebuilt {
		t.Fatalf("recovery = %+v, want plan 90 rebuilt", res)
	}
	if got := r.str("SELECT class FROM tasks WHERE id = 901"); got != "spike" {
		t.Errorf("restored class = %q, want spike verbatim", got)
	}
	if n := r.int("SELECT COUNT(*) FROM events WHERE kind = ?", evTaskClassUnknown); n != 1 {
		t.Fatalf("task_class_unknown events = %d, want 1", n)
	}
	if got := r.int("SELECT task_id FROM events WHERE kind = ?", evTaskClassUnknown); got != 901 {
		t.Errorf("task_class_unknown names task %d, want 901", got)
	}
	payload := r.str("SELECT payload FROM events WHERE kind = ?", evTaskClassUnknown)
	if !strings.Contains(payload, `"class":"spike"`) || !strings.Contains(payload, `"plan":90`) {
		t.Errorf("task_class_unknown payload = %s, want plan 90 and class spike", payload)
	}
}
