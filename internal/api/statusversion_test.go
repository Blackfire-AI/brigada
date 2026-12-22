package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestStatusSectionsPlanVersion: a plan's needs-you line names its
// version before the reason; a plan line names it only while the plan has
// held tasks.
func TestStatusSectionsPlanVersion(t *testing.T) {
	reason := strings.Repeat("x", 160)
	got := StatusSections(Status{NeedsYou: []engine.NeedsYouItem{
		{Kind: "plan", ID: 7, State: "pending_approval", Version: 3, Reason: reason},
	}})
	if want := "plan #7 pending_approval, version 3: " + reason + "\n"; !strings.Contains(got+"\n", want) {
		t.Errorf("needs-you line lacks %q:\n%s", want, got)
	}

	held := engine.StatusPlan{ID: 8, State: "active", Title: "held one", Version: 4, HasHeldTasks: true}
	plain := engine.StatusPlan{ID: 9, State: "active", Title: "plain one", Version: 5}
	got = StatusSections(Status{Plans: []engine.StatusPlan{held, plain}})
	for _, want := range []string{"#8 active held one, version 4\n", "#9 active plain one\n"} {
		if !strings.Contains(got+"\n", want) {
			t.Errorf("status lacks %q:\n%s", want, got)
		}
	}

	b, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"version":5`) {
		t.Errorf("status plan JSON = %s, want its version", b)
	}
}
