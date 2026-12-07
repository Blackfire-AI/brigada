package api

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestRetroEndpoints covers the retros group (§12.1, §14.5): the roles
// and the foreman's wall, the offers newest first with how each ended,
// and one retro whole with its commit message, findings and comparison.
func TestRetroEndpoints(t *testing.T) {
	e := newEnv(t)
	one := "?repo=https://example.invalid/one.git"
	two := "?repo=https://example.invalid/two.git"

	if code, _, data := e.do(http.MethodGet, "/v1/retros"+one, "r1", "", nil); code != http.StatusForbidden {
		t.Fatalf("runner reads retros: %d %s, want 403", code, data)
	}
	if code, _, data := e.do(http.MethodPost, "/v1/retros", "alice", "", nil); code != http.StatusMethodNotAllowed {
		t.Errorf("POST retros: %d %s, want 405", code, data)
	}
	code, _, data := e.do(http.MethodGet, "/v1/retros", "alice", "", nil)
	if code != http.StatusNotFound || !strings.Contains(string(data), "name one by its repo URL") {
		t.Errorf("client names no project of two: %d %s, want 404", code, data)
	}
	code, _, data = e.do(http.MethodGet, "/v1/retros", "foreman1", "", nil)
	if code != http.StatusOK || !strings.Contains(string(data), `"offers":[]`) {
		t.Fatalf("foreman reads an empty project: %d %s", code, data)
	}
	if code, _, data = e.do(http.MethodGet, "/v1/retros"+two, "foreman1", "", nil); code != http.StatusForbidden {
		t.Errorf("foreman reads another project: %d %s, want 403", code, data)
	}

	offered := `[{"task_id":` + strconv.FormatInt(e.task, 10) + `,"flags":["needs_help"]}]`
	e.exec(`INSERT INTO retro_offers (project_id, tasks, offered_at, lapsed_at)
		VALUES (?, ?, '2026-11-01T10:00:00Z', '2026-11-02T10:00:00Z')`, e.project1, offered)
	e.exec(`INSERT INTO retro_offers (project_id, tasks, offered_at, declined_at, decline_reason)
		VALUES (?, ?, '2026-11-03T10:00:00Z', '2026-11-04T10:00:00Z', 'the runner was at fault')`, e.project1, offered)
	e.exec(`INSERT INTO tasks (id, plan_id, title, spec, class, state, base_ref, caps, retro, created_at, updated_at)
		VALUES (900, ?, 'retro', 'look at the questions', 'implement', 'done', 'main', '{}', 1, ?, ?)`, e.plan, seedTS, seedTS)
	e.exec(`INSERT INTO retro_offers (project_id, tasks, offered_at, retro_task_id)
		VALUES (?, ?, '2026-11-05T10:00:00Z', 900)`, e.project1, offered)
	e.exec(`INSERT INTO jobs (id, project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
		VALUES (901, ?, 900, 'work', 'task:900', 'fresh', '', 'done', ?, ?, ?)`,
		e.project1, `{"result":"{\"status\":\"done\",\"commit_message\":\"retro: ask early\"}"}`, seedTS, seedTS)
	e.exec(`INSERT INTO jobs (id, project_id, task_id, kind, key, mode, prompt, status, result, created_at, updated_at)
		VALUES (902, ?, 900, 'review', 'task:900', 'fresh', '', 'done', ?, ?, ?)`,
		e.project1, `{"result":"{\"verdict\":\"approve\",\"findings\":\"the rule answers task 1\"}"}`, seedTS, seedTS)
	e.exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_applied', ?, 900, ?, ?)`,
		e.project1, `{"commit":"c0ffee1234567890","retro_texts":[{"key":"skill.go","new":"bbbbbbbbbbbbbbbb"}]}`, seedTS)
	e.exec(`INSERT INTO retro_offers (project_id, tasks, offered_at)
		VALUES (?, ?, '2026-11-06T10:00:00Z')`, e.project1, offered)
	e.exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_outside', ?, 900, ?, ?)`,
		e.project1, `{"outside":[{"about":"project","tasks":[1],"text":"the check is slow"}],"count":1}`, seedTS)

	code, _, data = e.do(http.MethodGet, "/v1/retros"+one, "alice", "", nil)
	if code != http.StatusOK {
		t.Fatalf("read retros: %d %s", code, data)
	}
	list := decode[engine.RetroList](t, data)
	var outcomes []string
	for _, o := range list.Offers {
		outcomes = append(outcomes, o.Outcome)
		if len(o.Tasks) != 1 || o.Tasks[0].ID != e.task || o.Tasks[0].Title != "a task" || len(o.Tasks[0].Flags) != 1 {
			t.Errorf("offer tasks = %+v", o.Tasks)
		}
	}
	if got := strings.Join(outcomes, ","); got != "open,bound,declined,lapsed" {
		t.Fatalf("outcomes = %s, want newest first", got)
	}
	if o := list.Offers[2]; o.Reason != "the runner was at fault" {
		t.Errorf("declined reason = %q", o.Reason)
	}
	bound := list.Offers[1]
	if bound.RetroTask != 900 || bound.TaskState != "done" || bound.Applied == nil || bound.Applied.Commit != "c0ffee1234567890" {
		t.Fatalf("bound offer = %+v", bound)
	}
	if texts := bound.Applied.Texts; len(texts) != 1 || texts[0].Text != "skill.go" || texts[0].State != "removed" ||
		!texts[0].With.TooFewToCompare || !texts[0].Before.None || texts[0].Before.TooFewToCompare {
		t.Errorf("texts = %+v", texts)
	}
	if !strings.Contains(string(data), `"too_few":true`) {
		t.Errorf("JSON lacks the too few mark: %s", data)
	}

	code, _, data = e.do(http.MethodGet, "/v1/retros/900", "foreman1", "", nil)
	if code != http.StatusOK {
		t.Fatalf("read one retro: %d %s", code, data)
	}
	d := decode[engine.RetroDetail](t, data)
	if d.Spec != "look at the questions" || d.CommitMessage != "retro: ask early" || d.Commit != "c0ffee1234567890" ||
		len(d.Tasks) != 1 || len(d.Reviews) != 1 || d.Reviews[0].Findings != "the rule answers task 1" ||
		d.Applied == nil || len(d.Applied.Texts) != 1 {
		t.Errorf("detail = %+v", d)
	}
	for name, o := range map[string]*engine.RetroViewOutside{"list": bound.Outside, "detail": d.Outside} {
		if o == nil || len(o.Findings) != 1 || o.Findings[0].Text != "the check is slow" || o.Dropped != 1 || o.NotReviewed {
			t.Errorf("%s outside = %+v, want the recorded finding", name, o)
		}
	}
	// A withdrawal leaves no findings standing.
	e.exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at) VALUES ('retro_outside', ?, 900, '{"withdrawn":true}', ?)`,
		e.project1, seedTS)
	if _, _, data = e.do(http.MethodGet, "/v1/retros/900", "alice", "", nil); strings.Contains(string(data), `"outside"`) {
		t.Errorf("withdrawn findings still shown: %s", data)
	}
	// A task that is no retro, and a missing one, read as not found.
	for _, id := range []int64{e.task, 999} {
		if code, _, data = e.do(http.MethodGet, "/v1/retros/"+strconv.FormatInt(id, 10), "alice", "", nil); code != http.StatusNotFound {
			t.Errorf("retro %d: %d %s, want 404", id, code, data)
		}
	}
	if code, _, data = e.do(http.MethodGet, "/v1/retros/x", "alice", "", nil); code != http.StatusBadRequest {
		t.Errorf("malformed id: %d %s, want 400", code, data)
	}
	// Another project's retro is not found to a foreman.
	e.exec(`UPDATE plans SET project_id = ? WHERE id = ?`, e.project2, e.plan)
	if code, _, data = e.do(http.MethodGet, "/v1/retros/900", "foreman1", "", nil); code != http.StatusNotFound {
		t.Errorf("foreman reads another project's retro: %d %s, want 404", code, data)
	}
}
