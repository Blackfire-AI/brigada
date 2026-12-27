package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The calls that can create a project take default_branch: a new project
// records it, main without one; an existing project keeps its branch; a
// name git refuses is a 400 and leaves no project. GET /v1/projects
// shows the branch.
func TestCreatingCallsTakeDefaultBranch(t *testing.T) {
	e := newEnv(t)
	handler := e.api.Handler()
	base := &Client{token: "alice-secret-1", http: &http.Client{Transport: funcTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}}
	ctx := context.Background()
	file := func(repo string) []byte {
		canon, err := engine.Canonicalize(repo)
		if err != nil {
			t.Fatal(err)
		}
		return []byte("schema: 1\nrepo: " + canon + "\n")
	}
	calls := map[string]func(c *Client, repo string) error{
		"foreman": func(c *Client, repo string) error {
			_, err := c.SetProjectForeman(ctx, repo, "claude", "sonnet", "")
			return err
		},
		"settings": func(c *Client, repo string) error {
			_, err := c.SetProjectSettings(ctx, repo, map[string]string{"instructions": "hi"})
			return err
		},
		"import": func(c *Client, repo string) error {
			_, err := c.ImportProjectConfig(ctx, repo, file(repo), true)
			return err
		},
		"role instructions": func(c *Client, repo string) error {
			return c.SetRoleInstructions(ctx, repo, map[string]string{"reviewer": "text"})
		},
		"wake budget": func(c *Client, repo string) error {
			_, err := c.SetWakeBudget(ctx, repo, 5)
			return err
		},
	}
	branches := func() map[string]string {
		t.Helper()
		list, err := base.Projects(ctx)
		if err != nil {
			t.Fatalf("list projects: %v", err)
		}
		out := map[string]string{}
		for _, p := range list {
			out[p.RepoURL] = p.DefaultBranch
		}
		return out
	}
	for name, call := range calls {
		repo := func(kind string) string {
			return "example.invalid/" + strings.ReplaceAll(name, " ", "-") + "-" + kind
		}
		url := func(kind string) string { return "https://" + repo(kind) }
		if err := call(base.WithDefaultBranch("master"), url("with")); err != nil {
			t.Fatalf("%s with the field: %v", name, err)
		}
		if err := call(base, url("without")); err != nil {
			t.Fatalf("%s without the field: %v", name, err)
		}
		if err := call(base.WithDefaultBranch("develop"), url("with")); err != nil {
			t.Fatalf("%s on an existing project: %v", name, err)
		}
		err := call(base.WithDefaultBranch("no good~name"), url("refused"))
		var apiErr *StatusError
		if err == nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Errorf("%s with a refused name: err = %v, want a 400", name, err)
		}
		got := branches()
		if got[repo("with")] != "master" || got[repo("without")] != "main" {
			t.Errorf("%s: branches = %v, want master for with, main for without", name, got)
		}
		if _, ok := got[repo("refused")]; ok {
			t.Errorf("%s: a refused name created a project", name)
		}
	}
}

// Correcting a recorded default branch: the client's call changes it and
// names who asked; an old branch that is no longer the recorded one
// answers the branch recorded now; what the caller got wrong is a 4xx that
// changes nothing.
func TestCorrectDefaultBranchCall(t *testing.T) {
	e := newEnv(t)
	c := e.roleClient("alice")
	ctx := context.Background()
	const repo = "https://example.invalid/one.git"
	recorded := func() string {
		t.Helper()
		return e.str("SELECT default_branch FROM projects WHERE id = ?", e.project1)
	}
	corrections := func() int {
		t.Helper()
		return e.count(t, "SELECT COUNT(*) FROM events WHERE kind = 'default_branch_corrected'")
	}

	for _, bad := range []struct {
		name, repo, from, to string
		status               int
	}{
		{"a name git refuses", repo, "main", "no good~name", http.StatusBadRequest},
		{"no old branch", repo, "", "master", http.StatusBadRequest},
		{"no repo", "", "main", "master", http.StatusBadRequest},
		{"an unknown repo", "https://example.invalid/none.git", "main", "master", http.StatusNotFound},
	} {
		_, err := c.CorrectDefaultBranch(ctx, bad.repo, bad.from, bad.to)
		var se *StatusError
		if !errors.As(err, &se) || se.Status != bad.status {
			t.Errorf("%s: err = %v, want a %d", bad.name, err, bad.status)
		}
	}
	if got := recorded(); got != "main" || corrections() != 0 {
		t.Fatalf("after the refusals: branch %q, %d events, want main and none", got, corrections())
	}

	res, err := c.CorrectDefaultBranch(ctx, repo, "main", "master")
	if err != nil || !res.Corrected || res.DefaultBranch != "master" {
		t.Fatalf("correct = %+v, %v", res, err)
	}
	if got := e.str("SELECT payload FROM events WHERE kind = 'default_branch_corrected'"); !strings.Contains(got, `"branch":"master"`) ||
		!strings.Contains(got, `"from_branch":"main"`) || !strings.Contains(got, `"caller":"alice"`) {
		t.Errorf("event payload = %s, want main to master by alice", got)
	}
	res, err = e.roleClient("root").CorrectDefaultBranch(ctx, repo, "main", "trunk")
	if err != nil || res.Corrected || res.DefaultBranch != "master" {
		t.Errorf("a stale correction = %+v, %v, want master named and nothing corrected", res, err)
	}
	if got := recorded(); got != "master" || corrections() != 1 {
		t.Errorf("after both: branch %q, %d events, want master and one", got, corrections())
	}
}

// A foreman's and a runner's token are refused the correction and
// change nothing; so is another method.
func TestCorrectDefaultBranchTokens(t *testing.T) {
	e := newAuthorityEnv(t)
	turn := e.submitTurn(e.project1)
	e.registerForeman("r2")
	foremanTurn := e.leaseTurnBy("r2")
	if foremanTurn.JobID != turn || foremanTurn.ForemanToken == "" {
		t.Fatalf("leased %+v, want the foreman turn %d with its token", foremanTurn, turn)
	}
	body := []byte(`{"repo_url":"https://example.invalid/one.git","old_branch":"main","new_branch":"master"}`)
	for name, secret := range map[string]string{
		"a foreman's token": e.secrets["foreman1"],
		"a foreman turn's":  foremanTurn.ForemanToken,
		"a runner's":        e.secrets["r1"],
	} {
		code, _, data, err := e.call(http.MethodPut, "/v1/projects/default-branch", "Bearer "+secret, "", body)
		if err != nil || code != http.StatusForbidden {
			t.Errorf("%s = %d %s (%v), want 403", name, code, data, err)
		}
	}
	if code, _, data := e.do(http.MethodPost, "/v1/projects/default-branch", "alice", "", body); code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d %s, want 405", code, data)
	}
	if got := e.str("SELECT default_branch FROM projects WHERE id = ?", e.project1); got != "main" {
		t.Errorf("recorded branch = %q, want main", got)
	}
}
