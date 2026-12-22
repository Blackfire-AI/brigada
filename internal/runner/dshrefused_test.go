package runner

import (
	"errors"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/dsh"
)

// dshAsLeased is the dsh adapter under the name the refusedPlaces helpers'
// lease carries. sessionTurnRun advertises one agent, fake/fake-1, and
// Config.agentFor pairs an advertised agent with the adapter of its
// adapter name, so a lease there never reaches an adapter named dsh: the
// job would end with `agent fake names adapter "fake", which the runner
// does not carry` before any Command. Name is this type's own;
// everything else, Command first of all, is the dsh adapter's.
type dshAsLeased struct{ *dsh.Adapter }

func (dshAsLeased) Name() string { return "fake" }

// TestDshJobIsRefusedBeforeItsCLIStarts: the dsh adapter's own refusal —
// no canned error — ends each place that starts a CLI with the kind
// setting and the refusal's text whole, and the stub named as the
// adapter's binary never runs.
func TestDshJobIsRefusedBeforeItsCLIStarts(t *testing.T) {
	t.Parallel()
	_, refusal := (&dsh.Adapter{}).Command(adapter.Job{}, "", "")
	var setting *adapter.SettingError
	if !errors.As(refusal, &setting) || setting.Var != "harness=dsh" {
		t.Fatalf("the dsh adapter's Command = %v, want a *adapter.SettingError with Var harness=dsh", refusal)
	}
	for _, p := range refusedPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			stub, started := startedScript(t)
			kind, text := p.run(t, dshAsLeased{&dsh.Adapter{Binary: stub}})
			if kind != "setting" || text != refusal.Error() {
				t.Errorf("completion = %q, %q\nwant %q, %q", kind, text, "setting", refusal.Error())
			}
			if started() {
				t.Error("the dsh stub ran")
			}
		})
	}
}
