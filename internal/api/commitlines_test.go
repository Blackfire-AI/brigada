package api

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestCommitLinesAPI: commit_lines round-trip through POST /v1/plans and
// the amend route (add, respec keep/replace/clear), and each bad list is
// a 400 naming the field (§6.1).
func TestCommitLinesAPI(t *testing.T) {
	e := newEnv(t)
	read := func(task int64) []string {
		t.Helper()
		code, _, data := e.do(http.MethodGet, "/v1/tasks/"+strconv.FormatInt(task, 10), "alice", "", nil)
		if code != http.StatusOK {
			t.Fatalf("read task %d: %d %s", task, code, data)
		}
		return decode[engine.TaskInfo](t, data).CommitLines
	}
	body := `{"title":"lines","tasks":[{"name":"build","spec":"s"},{"name":"ship","spec":"s","deps":["build"],"commit_lines":["Refs o/r#6"]}]}`
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "cl-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, data)
	}
	res := decode[planCreateBody](t, data)
	ship, err := strconv.ParseInt(e.str("SELECT id FROM tasks WHERE plan_id = ? AND name = 'ship'", res.PlanID), 10, 64)
	if err != nil {
		t.Fatalf("ship's id: %v", err)
	}
	if got := read(ship); !slices.Equal(got, []string{"Refs o/r#6"}) {
		t.Errorf("created = %q", got)
	}
	path := "/v1/plans/" + strconv.FormatInt(res.PlanID, 10) + "/amend"
	for i, step := range []struct {
		body string
		want []string
	}{
		{`{"add":[{"name":"extra","spec":"s","deps":["build"],"commit_lines":["a"]}]}`, []string{"Refs o/r#6"}},
		{`{"respec":[{"task":"ship","spec":"s"}]}`, []string{"Refs o/r#6"}},
		{`{"respec":[{"task":"ship","spec":"s","commit_lines":["b"]}]}`, []string{"b"}},
		{`{"respec":[{"task":"ship","spec":"s","commit_lines":[]}]}`, nil},
	} {
		code, _, data := e.do(http.MethodPost, path, "foreman1", "cl-amend-"+strconv.Itoa(i), []byte(step.body))
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", step.body, code, data)
		}
		if got := read(ship); !slices.Equal(got, step.want) {
			t.Errorf("%s: commit_lines = %q, want %q", step.body, got, step.want)
		}
	}
	if got := e.str("SELECT commit_lines FROM tasks WHERE name = 'extra'"); got != `["a"]` {
		t.Errorf("added = %q", got)
	}
	for name, c := range map[string]struct{ lines, want string }{
		"empty":   {`[""]`, "commit_lines: line 1 is empty"},
		"newline": {`["a\nb"]`, "commit_lines: line 1 holds a newline"},
		"long":    {`["` + strings.Repeat("x", 201) + `"]`, "commit_lines: line 1 is 201 bytes"},
		"many":    {`["1","2","3","4","5","6"]`, "commit_lines: 6 lines"},
	} {
		for kind, call := range map[string]struct{ path, body string }{
			"create": {"/v1/plans", `{"title":"bad","tasks":[{"spec":"s","commit_lines":` + c.lines + `}]}`},
			"add":    {path, `{"add":[{"name":"bad","spec":"s","commit_lines":` + c.lines + `}]}`},
			"respec": {path, `{"respec":[{"task":"ship","spec":"s","commit_lines":` + c.lines + `}]}`},
		} {
			code, _, data := e.do(http.MethodPost, call.path, "foreman1", "cl-bad-"+name+"-"+kind, []byte(call.body))
			if code != http.StatusBadRequest || !strings.Contains(string(data), c.want) {
				t.Errorf("%s/%s: %d %s, want a 400 naming %q", name, kind, code, data, c.want)
			}
		}
	}
}
