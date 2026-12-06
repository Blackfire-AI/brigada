package api

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestIssueLinesRoundTrip: closes and refs round-trip through POST
// /v1/plans and POST /v1/plans/{id}/amend (add and respec), read back on
// the task; a bad list is a 400 naming the field (§6.1).
func TestIssueLinesRoundTrip(t *testing.T) {
	e := newEnv(t)
	read := func(task int64) engine.TaskInfo {
		t.Helper()
		code, _, data := e.do(http.MethodGet, "/v1/tasks/"+strconv.FormatInt(task, 10), "alice", "", nil)
		if code != http.StatusOK {
			t.Fatalf("read task %d: %d %s", task, code, data)
		}
		return decode[engine.TaskInfo](t, data)
	}
	body := `{"title":"lines","tasks":[{"name":"build","spec":"the spec","closes":[3,4],"refs":[9]},{"name":"ship","spec":"ship it","deps":["build"]}]}`
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "lines-1", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("create with issue lines: %d %s", code, data)
	}
	res := decode[planCreateBody](t, data)
	if got := read(res.TaskID); !slices.Equal(got.Closes, []int64{3, 4}) || !slices.Equal(got.Refs, []int64{9}) {
		t.Errorf("created closes/refs = %v/%v, want [3 4]/[9]", got.Closes, got.Refs)
	}
	ship, err := strconv.ParseInt(e.str("SELECT id FROM tasks WHERE plan_id = ? AND name = 'ship'", res.PlanID), 10, 64)
	if err != nil {
		t.Fatalf("ship's id: %v", err)
	}
	if got := read(ship); len(got.Closes) != 0 || len(got.Refs) != 0 {
		t.Errorf("task without issue lines reads %v/%v, want none", got.Closes, got.Refs)
	}
	path := "/v1/plans/" + strconv.FormatInt(res.PlanID, 10) + "/amend"
	amend := func(idem, body string) (int, []byte) {
		t.Helper()
		code, _, data := e.do(http.MethodPost, path, "foreman1", idem, []byte(body))
		return code, data
	}
	code, data = amend("lines-2", `{"add":[{"name":"extra","spec":"extra work","deps":["build"],"refs":[5]}]}`)
	if code != http.StatusOK {
		t.Fatalf("amend add with refs: %d %s", code, data)
	}
	added := decode[struct {
		Added []struct {
			TaskID int64 `json:"task_id"`
		} `json:"added"`
	}](t, data).Added[0].TaskID
	if got := read(added); len(got.Closes) != 0 || !slices.Equal(got.Refs, []int64{5}) {
		t.Errorf("added closes/refs = %v/%v, want []/[5]", got.Closes, got.Refs)
	}
	if code, data := amend("lines-3", `{"respec":[{"task":"ship","spec":"ship more","closes":[8]}]}`); code != http.StatusOK {
		t.Fatalf("respec with closes: %d %s", code, data)
	}
	if got := read(ship); !slices.Equal(got.Closes, []int64{8}) {
		t.Errorf("respecced closes = %v, want [8]", got.Closes)
	}
	if code, data := amend("lines-4", `{"respec":[{"task":"ship","spec":"ship again"}]}`); code != http.StatusOK {
		t.Fatalf("respec without lists: %d %s", code, data)
	}
	if got := read(ship); !slices.Equal(got.Closes, []int64{8}) {
		t.Errorf("respec without closes = %v, want the recorded list kept", got.Closes)
	}
	if code, data := amend("lines-5", `{"respec":[{"task":"ship","spec":"ship clear","closes":[]}]}`); code != http.StatusOK {
		t.Fatalf("respec with []: %d %s", code, data)
	}
	if got := read(ship); len(got.Closes) != 0 {
		t.Errorf("respec with [] = %v, want the list cleared", got.Closes)
	}

	// Each refusal is a 400 naming the field, at create, add and respec.
	for name, c := range map[string]struct{ fields, want string }{
		"zero":     {`"closes":[0]`, "closes: 0 is not a positive integer"},
		"negative": {`"refs":[-2]`, "refs: -2 is not a positive integer"},
		"both":     {`"closes":[6],"refs":[6]`, "refs: issue 6 is also in closes"},
		"many":     {`"closes":[1,2,3,4,5,6],"refs":[7,8,9,10,11]`, "closes and refs: 11 numbers"},
	} {
		calls := map[string]struct{ path, token, body string }{
			"create": {"/v1/plans", "foreman1", `{"title":"bad","tasks":[{"spec":"s",` + c.fields + `}]}`},
			"add":    {path, "foreman1", `{"add":[{"name":"bad","spec":"s",` + c.fields + `}]}`},
			"respec": {path, "foreman1", `{"respec":[{"task":"ship","spec":"s",` + c.fields + `}]}`},
		}
		for kind, call := range calls {
			code, _, data := e.do(http.MethodPost, call.path, call.token, "lines-bad-"+name+"-"+kind, []byte(call.body))
			if code != http.StatusBadRequest || !strings.Contains(string(data), c.want) {
				t.Errorf("%s/%s: %d %s, want a 400 naming %q", name, kind, code, data, c.want)
			}
		}
	}
}
