package engine

import (
	"errors"
	"testing"
)

// TestRetroViewRefusals: the view (§14.5) of a project the engine does
// not have, and of a task that is no retro, refuse with their own
// errors; a project with no offer lists none.
func TestRetroViewRefusals(t *testing.T) {
	e := newEnv(t)
	list, err := e.eng.Retros(e.ctx, 0, "")
	if err != nil || list.ProjectID != e.project || list.Offers == nil || len(list.Offers) != 0 {
		t.Errorf("Retros = %+v, %v; want the only project with no offers", list, err)
	}
	if _, err := e.eng.Retros(e.ctx, 0, "https://example.invalid/other.git"); !errors.Is(err, ErrNoProject) {
		t.Errorf("Retros of an unknown repo = %v, want ErrNoProject", err)
	}
	for _, task := range []int64{e.task, e.task + 100} {
		if _, err := e.eng.Retro(e.ctx, 0, task); !errors.Is(err, ErrNoRetro) {
			t.Errorf("Retro of task %d = %v, want ErrNoRetro", task, err)
		}
	}
}
