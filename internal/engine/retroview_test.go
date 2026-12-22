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

// TestRetroViewShowsTheLandingsCommitMessage: the view's commit_message
// is the one the landing reads (§7.1): the newest usable run's, though a
// later done run returned none, and the foreman's over every run's.
func TestRetroViewShowsTheLandingsCommitMessage(t *testing.T) {
	e := newEnv(t)
	author := e.agented("author", "anthropic", "implement")
	e.submit(e.work())
	g := e.leaseAny(author)
	if g == nil {
		t.Fatal("the work job was not leased")
	}
	e.complete(g, Completion{Result: `{"status":"done","summary":"s","branch":"task/1-1","commit_message":"feat: by a run"}`, CheckResult: passCheck})
	e.exec(`UPDATE tasks SET retro = 1 WHERE id = ?`, e.task)
	for _, want := range []string{"feat: by a run", "feat: by the foreman"} {
		if want == "feat: by the foreman" {
			e.exec(`UPDATE tasks SET commit_message = ? WHERE id = ?`, want, e.task)
		}
		view, err := e.eng.Retro(e.ctx, 0, e.task)
		if err != nil || view.CommitMessage != want {
			t.Errorf("Retro commit_message = %q, %v, want %q", view.CommitMessage, err, want)
		}
	}
}
