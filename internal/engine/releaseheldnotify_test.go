package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/notify"
)

// heldNotes flushes the delivery loop and returns the banners that name
// the release's hold.
func (e *ciEnv) heldNotes() []string {
	e.t.Helper()
	fake := &notify.Fake{}
	if err := notify.NewLoop(e.st, fake, nil).Flush(e.ctx); err != nil {
		e.t.Fatalf("flush notifications: %v", err)
	}
	var out []string
	prefix := fmt.Sprintf("release %d needs your approval:", e.id)
	for _, n := range fake.Notes() {
		if strings.HasPrefix(n.Body, prefix) {
			out = append(out, n.Body)
		}
	}
	return out
}

// TestReleaseHeldNotifies: the gate's hold raises one banner naming the
// release and both commands as the CLI spells them, with the changed
// gate's reason when it is the cause; under auto, and for the user's own
// request under ask, no release_held and no banner.
func TestReleaseHeldNotifies(t *testing.T) {
	banner := func(id int64) string {
		return fmt.Sprintf("release %d needs your approval: staging@%s -> main: `brigada release approve %d` or `brigada release reject %d`",
			id, releaseFull[:12], id, id)
	}
	t.Run("a role's release under ask", func(t *testing.T) {
		e := newCIEnv(t)
		e.byRole()
		e.green()
		e.wantHeld(releaseHeldAsk)
		notes := e.heldNotes()
		if len(notes) != 1 || notes[0] != banner(e.id) {
			t.Fatalf("notes = %q, want one banner %q", notes, banner(e.id))
		}
	})
	for _, role := range []bool{true, false} {
		t.Run(fmt.Sprintf("never before green, by a role %v", role), func(t *testing.T) {
			e := newCIEnv(t)
			if role {
				e.byRole()
			}
			e.gateNever(GateNever)
			e.green()
			e.wantHeld(releaseHeldNever)
			notes := e.heldNotes()
			want := banner(e.id) + "; gate_release is now never"
			if len(notes) != 1 || notes[0] != want {
				t.Fatalf("notes = %q, want one banner %q", notes, want)
			}
		})
	}
	t.Run("auto queues the push", func(t *testing.T) {
		e := newCIEnv(t)
		e.setting("gate_release", `"auto"`)
		e.green()
		if e.events("release_held") != 0 {
			t.Error("a release under auto wrote release_held")
		}
		if notes := e.heldNotes(); len(notes) != 0 {
			t.Errorf("notes = %q, want no hold banner", notes)
		}
	})
	t.Run("the user's own request under ask", func(t *testing.T) {
		e := newCIEnv(t)
		e.green()
		if e.events("release_held") != 0 {
			t.Error("the user's own request wrote release_held under ask")
		}
		if notes := e.heldNotes(); len(notes) != 0 {
			t.Errorf("notes = %q, want no hold banner", notes)
		}
	})
}
