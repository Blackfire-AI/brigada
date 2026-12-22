package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releaseEnv is an authority env in a project that allows releases;
// issue 40 cannot be read and the others are closed issues.
func releaseEnv(t *testing.T) *authorityEnv {
	t.Helper()
	e := newAuthorityEnvConfig(t, func(c *engine.Config) {
		c.IssueFetch = func(_ context.Context, _ string, n int, _ bool) (*engine.Issue, error) {
			if n == 40 {
				return nil, fmt.Errorf("%w: gh is not logged in on the engine's host", engine.ErrIssueRead)
			}
			return &engine.Issue{Number: n, State: "closed"}, nil
		}
	})
	e.exec(`UPDATE projects SET settings = '{"gate_release":"ask","land_target":"staging","tracker":"github"}' WHERE id IN (?, ?)`, e.project3, e.project1)
	return e
}

// ask posts a release request with a bearer secret under a fresh key.
func (e *authorityEnv) ask(secret, key, body string) (int, string) {
	e.t.Helper()
	code, _, data, err := e.call(http.MethodPost, "/v1/releases", "Bearer "+secret, key, []byte(body))
	if err != nil {
		e.t.Fatal(err)
	}
	return code, string(data)
}

const releaseBody = `{"repo_url":"https://example.invalid/three.git","sha":"0123abcdef4567","issues":[12]}`

// nothingAsked asserts no release and no release event is recorded.
func (e *authorityEnv) nothingAsked(what string) {
	e.t.Helper()
	if r, ev := e.count(e.t, "SELECT COUNT(*) FROM releases"), e.count(e.t, "SELECT COUNT(*) FROM events WHERE kind LIKE 'release%'"); r != 0 || ev != 0 {
		e.t.Errorf("%s: %d releases and %d release events, want none", what, r, ev)
	}
}

// TestReleaseRouteRefusesTheCaller: a foreman or runner token is refused
// and changes nothing.
func TestReleaseRouteRefusesTheCaller(t *testing.T) {
	e := releaseEnv(t)
	for _, token := range []string{"foreman1", "r1"} {
		if code, data := e.ask(e.secrets[token], "k4", releaseBody); code != http.StatusForbidden {
			t.Errorf("%s = %d %s, want 403", token, code, data)
		}
	}
	e.nothingAsked("refused callers")
}

// TestReleaseRouteRefusals: an engine refusal answers 400, an unreadable
// tracker included, and a user's call naming no project or an unknown one
// 400 and 404; each records nothing.
func TestReleaseRouteRefusals(t *testing.T) {
	e := releaseEnv(t)
	if code, data := e.ask(e.secrets["alice"], "k1", `{"repo_url":"https://example.invalid/three.git","sha":"nope"}`); code != http.StatusBadRequest || !strings.Contains(data, "hexadecimal digits") {
		t.Errorf("bad sha = %d %s, want 400", code, data)
	}
	if code, data := e.ask(e.secrets["alice"], "k2", `{"repo_url":"https://example.invalid/three.git","sha":"0123abcdef4567","issues":[40]}`); code != http.StatusBadRequest || !strings.Contains(data, "could not be read") {
		t.Errorf("unreadable tracker = %d %s, want 400", code, data)
	}
	if code, data := e.ask(e.secrets["alice"], "k3", `{"sha":"0123abcdef4567"}`); code != http.StatusBadRequest || !strings.Contains(data, "repo_url is required") {
		t.Errorf("the user naming no project = %d %s, want 400", code, data)
	}
	if code, data := e.ask(e.secrets["alice"], "k4", `{"repo_url":"https://example.invalid/unknown.git","sha":"0123abcdef4567"}`); code != http.StatusNotFound {
		t.Errorf("the user on an unknown project = %d %s, want 404", code, data)
	}
	e.exec(`UPDATE projects SET settings = '{"land_target":"staging"}' WHERE id = ?`, e.project3)
	if code, data := e.ask(e.secrets["alice"], "k5", releaseBody); code != http.StatusBadRequest || !strings.Contains(data, "gate_release is never") {
		t.Errorf("gate_release never = %d %s, want 400", code, data)
	}
	e.nothingAsked("refusals")
}

// TestReleaseRouteAccepts: the user's request is marked as the user's, a
// repeat under one key answers the same release, and a second request on
// the project answers 409 naming the live one.
func TestReleaseRouteAccepts(t *testing.T) {
	e := releaseEnv(t)
	code, data := e.ask(e.secrets["alice"], "k1", releaseBody)
	if code != http.StatusOK {
		t.Fatalf("the user's request = %d %s, want 200", code, data)
	}
	res := decode[engine.ReleaseRequested](t, []byte(data))
	if again, data2 := e.ask(e.secrets["alice"], "k1", releaseBody); again != code || data2 != data {
		t.Errorf("the repeat = %d %s, want %d %s", again, data2, code, data)
	}
	if n := e.count(t, fmt.Sprintf(`SELECT COUNT(*) FROM releases WHERE id = %d AND project_id = %d AND requester = 'user'
		AND requester_role_id IS NULL AND requester_address = '' AND issues = '[12]' AND state = 'requested'`,
		res.ReleaseID, e.project3)); n != 1 {
		t.Error("the user's release is not recorded as the user's")
	}
	if got := e.releaseEvent(e.project3, 1); got.Caller != "user" || got.Role != "" || got.From != "" ||
		got.Release != res.ReleaseID || got.SHA != "0123abcdef4567" || fmt.Sprint(got.Issues) != "[12]" {
		t.Errorf("the user's event = %+v", got)
	}

	// A second request on the project while the release is live.
	if code, data := e.ask(e.secrets["alice"], "k2", releaseBody); code != http.StatusConflict || !strings.Contains(data, fmt.Sprintf("release %d of the project is live", res.ReleaseID)) {
		t.Errorf("a second request = %d %s, want 409 naming release %d", code, data, res.ReleaseID)
	}
}

// scanText is a view that reads one text column.
func scanText(query string, dest *string) func(tx *sql.Tx) error {
	return func(tx *sql.Tx) error { return tx.QueryRow(query).Scan(dest) }
}

// releaseEventPayload is a release_requested event's payload.
type releaseEventPayload struct {
	Caller  string  `json:"caller"`
	Role    string  `json:"role"`
	RoleID  int64   `json:"role_id"`
	From    string  `json:"from"`
	Release int64   `json:"release"`
	SHA     string  `json:"sha"`
	Issues  []int64 `json:"issue_numbers"`
}

// releaseEvent reads the project's latest release_requested event, of the
// count it must hold.
func (e *authorityEnv) releaseEvent(project int64, count int) releaseEventPayload {
	e.t.Helper()
	where := fmt.Sprintf("FROM events WHERE kind = 'release_requested' AND project_id = %d", project)
	if n := e.count(e.t, "SELECT COUNT(*) "+where); n != count {
		e.t.Fatalf("release_requested events = %d, want %d", n, count)
	}
	var raw string
	if err := e.st.View(e.ctx, scanText("SELECT payload "+where+" ORDER BY id DESC LIMIT 1", &raw)); err != nil {
		e.t.Fatal(err)
	}
	var p releaseEventPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// TestReleaseDecisionRoutes: the user's approve and reject answer 409 on
// a release that is not held, 404 on an unknown one, and decide a held
// one; a foreman token is refused both decisions.
func TestReleaseDecisionRoutes(t *testing.T) {
	e := releaseEnv(t)
	code, data := e.ask(e.secrets["alice"], "k1", releaseBody)
	if code != http.StatusOK {
		t.Fatalf("the request = %d %s", code, data)
	}
	id := decode[engine.ReleaseRequested](t, []byte(data)).ReleaseID
	post := func(secret string, release int64, verb string) (int, string) {
		t.Helper()
		code, _, data, err := e.call(http.MethodPost, fmt.Sprintf("/v1/releases/%d/%s", release, verb), "Bearer "+secret, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return code, string(data)
	}
	e.exec("UPDATE releases SET state = 'held'")
	for _, verb := range []string{"approve", "reject"} {
		if code, data := post(e.secrets["foreman1"], id, verb); code != http.StatusForbidden {
			t.Errorf("%s by a foreman = %d %s, want 403", verb, code, data)
		}
		if code, data := post(e.secrets["alice"], id+1, verb); code != http.StatusNotFound || !strings.Contains(data, "there is no release") {
			t.Errorf("%s of an unknown release = %d %s, want 404", verb, code, data)
		}
	}
	if code, data := post(e.secrets["alice"], id, "approve"); code != http.StatusOK || !strings.Contains(data, `"state":"pushing"`) {
		t.Fatalf("approve = %d %s, want 200", code, data)
	}
	if code, data := post(e.secrets["alice"], id, "reject"); code != http.StatusConflict || !strings.Contains(data, "it is pushing") {
		t.Errorf("reject of an approved release = %d %s, want 409", code, data)
	}
	e.exec("UPDATE releases SET state = 'held'")
	if code, data := post(e.secrets["alice"], id, "reject"); code != http.StatusOK || !strings.Contains(data, `"outcome":"rejected"`) {
		t.Errorf("reject = %d %s, want 200", code, data)
	}
}
