package mcp

import (
	"encoding/json"
	"testing"
)

// TestTaskClassSchema pins the class property of plan_create's tasks and
// of plan_amend's added tasks: the closed list and what each class means.
func TestTaskClassSchema(t *testing.T) {
	const want = `{"description":"the task's class (default implement). ` +
		`implement: changes the repository; ` +
		`review: reads a branch and reports; ` +
		`answer: investigates or answers a question, no change to keep. ` +
		`Only implement lands. A task that changes files is implement, whatever else it is. Put any other label in the title.",` +
		`"enum":["implement","review","answer"],"type":"string"}`
	lists := map[string]string{"plan_create": "tasks", "plan_amend": "add"}
	seen := 0
	for _, tool := range tools {
		list, ok := lists[tool.Name]
		if !ok {
			continue
		}
		seen++
		schema := tool.InputSchema.(map[string]any)
		items := schema["properties"].(map[string]any)[list].(map[string]any)["items"].(map[string]any)
		got, err := json.Marshal(items["properties"].(map[string]any)["class"])
		if err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		if string(got) != want {
			t.Errorf("%s class schema = %s, want %s", tool.Name, got, want)
		}
	}
	if seen != len(lists) {
		t.Errorf("tools seen = %d, want %d", seen, len(lists))
	}
}
