package adapter

import (
	"maps"
	"slices"
	"testing"
)

func TestHarnessGuardCanonicalList(t *testing.T) {
	want := []string{"claude", "codex", "kimi", "opencode", "dsh", "qwen-code"}
	got := HarnessNames()
	if !slices.Equal(got, want) {
		t.Fatalf("HarnessNames() = %v; want %v", got, want)
	}
	seen := make(map[string]bool, len(got))
	for _, name := range got {
		if name == "fake" {
			t.Errorf("HarnessNames() holds fake, which is the scripted test adapter")
		}
		if seen[name] {
			t.Errorf("HarnessNames() holds %q twice", name)
		}
		seen[name] = true
	}
	got[0] = "changed"
	if next := HarnessNames(); !slices.Equal(next, want) {
		t.Fatalf("HarnessNames() after mutating an earlier result = %v; want a fresh %v", next, want)
	}
}

func TestHarnessGuardAdapterMaps(t *testing.T) {
	known := make(map[string]bool)
	for _, name := range append(HarnessNames(), "fake") {
		known[name] = true
	}
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{name: "resumesInNewDirHarnesses", keys: slices.Collect(maps.Keys(resumesInNewDirHarnesses))},
		{name: "ResumeCapableHarnesses", keys: slices.Collect(maps.Keys(ResumeCapableHarnesses))},
		{name: "effortLevels", keys: slices.Collect(maps.Keys(effortLevels))},
	} {
		for _, key := range tc.keys {
			if !known[key] {
				t.Errorf("%s has key %q, which is neither a canonical harness nor fake", tc.name, key)
			}
		}
	}
}
