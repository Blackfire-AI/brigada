package bridge

import (
	"slices"
	"testing"
)

// TestServerNameAndEnvToken pins the two constants: the harness's config
// names the server by the first, and the bridge reads its token from the
// second — a harness config, a job's environment or a foreman's allow
// list spelled with another value would silently miss the bridge.
func TestServerNameAndEnvToken(t *testing.T) {
	if ServerName != "brigada" {
		t.Errorf("ServerName = %q, want brigada", ServerName)
	}
	if EnvToken != "BRIGADA_TOKEN" {
		t.Errorf("EnvToken = %q, want BRIGADA_TOKEN", EnvToken)
	}
}

// TestToolNamesAreFresh: every call returns a slice of its own. A caller
// writing into the slice it got changes neither the package's list nor
// the next call's answer.
func TestToolNamesAreFresh(t *testing.T) {
	before := slices.Clone(toolNames)
	if len(before) == 0 {
		t.Fatal("the bridge offers no tool")
	}
	first := ToolNames()
	for i := range first {
		first[i] = "written by the caller"
	}
	if !slices.Equal(toolNames, before) {
		t.Errorf("a write into one result changed the package's list to %v", toolNames)
	}
	if got := ToolNames(); !slices.Equal(got, before) {
		t.Errorf("ToolNames() after a write into an earlier result = %v, want %v", got, before)
	}
}

// TestToolNamesAreUnique: no tool is named twice, and none is unnamed.
func TestToolNamesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, name := range ToolNames() {
		if name == "" {
			t.Error("an empty tool name in the list")
			continue
		}
		if seen[name] {
			t.Errorf("%q is named twice in the bridge's tool list", name)
		}
		seen[name] = true
	}
}
