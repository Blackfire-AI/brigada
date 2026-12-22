package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestRequireIssueRefusalsAre400 (acceptance 15): every kind of
// require_issue refusal answers 400 through POST /v1/plans and the debug
// submit POST /v1/tasks, never 503, which the MCP bridge retries — the
// unreadable tracker, which wraps no ErrIssueRead, included.
func TestRequireIssueRefusalsAre400(t *testing.T) {
	answers := map[int]func(ctx context.Context) (*engine.Issue, error){
		57: func(context.Context) (*engine.Issue, error) {
			return nil, fmt.Errorf("%w (gh: Not Found)", engine.ErrIssueNotFound)
		},
		12: func(context.Context) (*engine.Issue, error) { return &engine.Issue{Number: 12, State: "closed"}, nil },
		31: func(context.Context) (*engine.Issue, error) {
			return &engine.Issue{Number: 31, State: "open", PullRequest: true}, nil
		},
		40: func(context.Context) (*engine.Issue, error) {
			return nil, fmt.Errorf("%w: gh is not logged in on the engine's host", engine.ErrIssueRead)
		},
	}
	e := newEnvTokensConfig(t, tokenFileBody, func(c *engine.Config) {
		c.IssueFetch = func(ctx context.Context, _ string, n int, _ bool) (*engine.Issue, error) {
			if a := answers[n]; a != nil {
				return a(ctx)
			}
			return &engine.Issue{Number: n, State: "open"}, nil
		}
	})
	e.exec("UPDATE projects SET repo_url = 'github.com/acme/widget', settings = '{\"require_issue\":true}' WHERE id = ?", e.project1)

	refs := func(nums ...int) string {
		parts := make([]string, len(nums))
		for i, n := range nums {
			parts[i] = fmt.Sprint(n)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	var many []int
	for n := 100; n < 107; n++ {
		many = append(many, n)
	}
	over := fmt.Sprintf(`[{"name":"a","spec":"s","refs":%s},{"name":"b","spec":"s","refs":%s},{"name":"c","spec":"s","refs":%s}]`,
		refs(many...), refs(107, 108, 109, 110, 111, 112, 113), refs(114, 115, 116, 117, 118, 119, 120))
	for name, c := range map[string]struct{ tasks, want string }{
		"none named":   {`[{"name":"t","spec":"s"}]`, `task 1 "t": require_issue is on for this project: an implement task names`},
		"missing":      {`[{"name":"t","spec":"s","refs":[57]}]`, `task 1 "t": issue 57 does not exist`},
		"closed":       {`[{"name":"t","spec":"s","commit_lines":["Closes acme/widget#12"]}]`, `task 1 "t": issue 12 is closed`},
		"PR":           {`[{"name":"t","spec":"s","closes":[31]}]`, `task 1 "t": 31 is a pull request`},
		"unreachable":  {`[{"name":"t","spec":"s","refs":[40]}]`, `the tracker could not be read, so require_issue refuses the task (nothing was created): gh is not logged in`},
		"over the cap": {over, `require_issue reads at most 20 distinct issues in one call, and this call names 21`},
	} {
		body := `{"title":"p","tasks":` + c.tasks + `}`
		code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "ri-"+strings.ReplaceAll(name, " ", "-"), []byte(body))
		if code != http.StatusBadRequest || !strings.Contains(decode[errBody](t, data).Error, c.want) {
			t.Errorf("%s: %d %s, want 400 with %q", name, code, data, c.want)
		}
	}
	// The debug submit.
	body := `{"repo_url":"https://github.com/acme/widget.git","base_ref":"main","spec":"do it"}`
	code, _, data := e.do(http.MethodPost, "/v1/tasks", "root", "ri-submit", []byte(body))
	if code != http.StatusBadRequest || !strings.Contains(string(data), "the debug submit names no issue") {
		t.Errorf("submit: %d %s, want 400", code, data)
	}
	// The timeout and 'call again' need the engine's unexported hooks:
	// its tests drive them, and both are the same IssueRefusal type.
	if n := e.count(t, "SELECT COUNT(*) FROM events WHERE kind = 'issue_check_refused'"); n != 7 {
		t.Errorf("issue_check_refused events = %d, want 7", n)
	}
}

// TestRequireIssueAmendStatuses (acceptance 6, 22, 23): through
// POST /v1/plans/{id}/amend a require_issue refusal answers 400 and
// records its event, while a plan of another project, one that is not
// live and one that does not exist keep the status and text they have
// with the setting off, with no forge read and no event.
func TestRequireIssueAmendStatuses(t *testing.T) {
	var reads atomic.Int32
	e := newEnvTokensConfig(t, tokenFileBody, func(c *engine.Config) {
		c.IssueFetch = func(ctx context.Context, _ string, n int, _ bool) (*engine.Issue, error) {
			reads.Add(1)
			switch n {
			case 12:
				return &engine.Issue{Number: n, State: "closed"}, nil
			case 40:
				return nil, fmt.Errorf("%w: gh is not logged in on the engine's host", engine.ErrIssueRead)
			}
			return &engine.Issue{Number: n, State: "open"}, nil
		}
	})
	e.exec("UPDATE projects SET repo_url = 'github.com/acme/widget' WHERE id = ?", e.project1)
	// The live plan, with a waiting task to respec.
	code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", "ria-plan",
		[]byte(`{"title":"p","tasks":[{"name":"a","spec":"s"},{"name":"b","spec":"s","deps":["a"],"refs":[7]}]}`))
	if code >= 300 {
		t.Fatalf("create: %d %s", code, data)
	}
	plan := decode[struct {
		PlanID int64 `json:"plan_id"`
	}](t, data).PlanID
	for _, p := range []struct {
		id      int64
		project int64
		state   string
	}{{901, e.project1, "done"}, {902, e.project1, "cancelled"}, {903, e.project2, "active"}} {
		e.exec("INSERT INTO plans (id, project_id, title, state, created_at, updated_at) VALUES (?, ?, 'p', ?, ?, ?)", p.id, p.project, p.state, seedTS, seedTS)
	}
	key := 0
	amend := func(plan int64, body string) (int, string) {
		t.Helper()
		key++
		code, _, data := e.do(http.MethodPost, fmt.Sprintf("/v1/plans/%d/amend", plan), "foreman1", fmt.Sprintf("ria-%d", key), []byte(body))
		return code, decode[errBody](t, data).Error
	}
	bare := `{"add":[{"name":"t","spec":"s"}]}`
	plans := map[int64]int{901: http.StatusConflict, 902: http.StatusConflict, 903: http.StatusForbidden, 999: http.StatusNotFound}
	off := map[int64]string{}
	for id, status := range plans {
		code, text := amend(id, bare)
		if code != status {
			t.Errorf("setting off, plan %d: %d %s, want %d", id, code, text, status)
		}
		off[id] = text
	}
	e.exec("UPDATE projects SET settings = '{\"require_issue\":true}'")
	for id, status := range plans {
		if code, text := amend(id, bare); code != status || text != off[id] {
			t.Errorf("setting on, plan %d: %d %q, want %d %q", id, code, text, status, off[id])
		}
	}
	events := "SELECT COUNT(*) FROM events WHERE kind = 'issue_check_refused'"
	if n := e.count(t, events); n != 0 || reads.Load() != 0 {
		t.Errorf("events = %d, forge reads = %d; want none", n, reads.Load())
	}

	for body, want := range map[string]string{
		bare: `task 1 "t": require_issue is on for this project: an implement task names`,
		`{"add":[{"name":"t","spec":"s","refs":[12]}]}`:                `task 1 "t": issue 12 is closed`,
		`{"add":[{"name":"t","spec":"s","refs":[40]}]}`:                `the tracker could not be read, so require_issue refuses the task`,
		`{"respec":[{"task":"b","spec":"s","refs":[]}]}`:               `"b": require_issue is on for this project: an implement task names`,
		`{"respec":[{"task":"b","spec":"s","commit_lines":[""]}]}`:     `commit_lines`,
		`{"respec":[{"task":"b","spec":"s","closes":[12],"refs":[]}]}`: `"b": issue 12 is closed`,
	} {
		if code, text := amend(plan, body); code != http.StatusBadRequest || !strings.Contains(text, want) {
			t.Errorf("%s: %d %s, want 400 with %q", body, code, text, want)
		}
	}
	if n := e.count(t, events); n != 5 {
		t.Errorf("issue_check_refused events = %d, want 5: the invalid commit line records none", n)
	}
	if code, text := amend(plan, `{"respec":[{"task":"b","spec":"s","refs":[7,8]}]}`); code >= 300 || reads.Load() != 4 {
		t.Errorf("a respec naming a new open number: %d %s, %d reads, want 4 in all", code, text, reads.Load())
	}
}

// TestRequireIssueRetroPlanCreate (acceptance 21): through POST /v1/plans
// a retro naming no issue answers 400 in the retro's words and leaves the
// offer open; closes is refused; a qualified Refs line is accepted and
// binds the offer.
func TestRequireIssueRetroPlanCreate(t *testing.T) {
	e := newEnvTokensConfig(t, tokenFileBody, func(c *engine.Config) {
		c.IssueFetch = func(_ context.Context, _ string, n int, _ bool) (*engine.Issue, error) {
			return &engine.Issue{Number: n, State: "open"}, nil
		}
	})
	e.exec("UPDATE projects SET repo_url = 'github.com/acme/widget', settings = '{\"require_issue\":true}' WHERE id = ?", e.project1)
	e.exec("UPDATE tasks SET state = 'retired', settled_at = '2026-11-05T10:00:00Z' WHERE id = ?", e.task)
	e.exec(`INSERT INTO retro_offers (project_id, tasks, offered_at) VALUES (?, ?, '2026-11-06T10:00:00Z')`,
		e.project1, fmt.Sprintf(`[{"task_id":%d,"flags":["needs_help"]}]`, e.task))
	open := func(when string) {
		t.Helper()
		if n := e.count(t, "SELECT COUNT(*) FROM retro_offers WHERE retro_task_id IS NULL AND lapsed_at IS NULL AND declined_at IS NULL"); n != 1 {
			t.Errorf("%s: open offers = %d, want 1", when, n)
		}
	}
	post := func(key, task string) (int, string) {
		code, _, data := e.do(http.MethodPost, "/v1/plans", "foreman1", key, []byte(`{"title":"p","tasks":[`+task+`]}`))
		return code, string(data)
	}
	for key, c := range map[string]struct{ task, want string }{
		"none":   {`{"spec":"look","retro":true}`, `a retro names its change's issue in refs, or in commit_lines as the exact line "Refs acme/widget#n"`},
		"closes": {`{"spec":"look","retro":true,"closes":[4]}`, "the retro task names closes"},
	} {
		code, data := post("rr-"+key, c.task)
		if code != http.StatusBadRequest || !strings.Contains(data, strings.ReplaceAll(c.want, `"`, `\"`)) && !strings.Contains(data, c.want) {
			t.Errorf("%s: %d %s, want 400 with %q", key, code, data, c.want)
		}
		open(key)
	}
	if code, data := post("rr-none", `{"spec":"look","retro":true}`); strings.Contains(data, "or closes") {
		t.Errorf("none-named wording suggests closes: %d %s", code, data)
	}
	if code, data := post("rr-ok", `{"spec":"look","retro":true,"commit_lines":["Refs acme/widget#4"]}`); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("qualified refs retro: %d %s", code, data)
	}
	if n := e.count(t, "SELECT COUNT(*) FROM retro_offers WHERE retro_task_id IS NOT NULL"); n != 1 {
		t.Errorf("bound offers = %d, want 1", n)
	}
}
