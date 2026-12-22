package adapter_test

import (
	"slices"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/codex"
	"github.com/Blackfire-AI/brigada/internal/adapter/dsh"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/kimi"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/adapter/qwencode"
)

func TestHarnessGuardAdapterNames(t *testing.T) {
	implementations := []adapter.Adapter{
		&claude.Adapter{},
		&codex.Adapter{},
		&dsh.Adapter{},
		&fake.Adapter{},
		&kimi.Adapter{},
		&opencode.Adapter{},
		&qwencode.Adapter{},
	}
	known := append(adapter.HarnessNames(), "fake")
	present := make(map[string]bool, len(implementations))
	for _, ad := range implementations {
		name := ad.Name()
		if !slices.Contains(known, name) {
			t.Errorf("%T has Name() %q, which HarnessNames plus fake does not list", ad, name)
		}
		present[name] = true
	}
	for _, name := range adapter.HarnessNames() {
		if !present[name] {
			t.Errorf("HarnessNames lists %q, which none of the seven adapter packages provides", name)
		}
	}
}
