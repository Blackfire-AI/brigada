package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// authorityEnv is an env with a third project that has no foreman, a
// plan and a task in it: the release and default-branch tests build on
// it.
type authorityEnv struct {
	*env
	project3, plan3, task3 int64
}

const project3URL = "https://example.invalid/three.git"

func newAuthorityEnv(t *testing.T) *authorityEnv {
	t.Helper()
	return newAuthorityEnvConfig(t, nil)
}

// newAuthorityEnvConfig is newAuthorityEnv with a tweak of the engine's
// config, as newEnvTokensConfig takes it.
func newAuthorityEnvConfig(t *testing.T, tweak func(*engine.Config)) *authorityEnv {
	t.Helper()
	return newAuthorityEnvTokens(t, tokenFileBody, tweak)
}

// newAuthorityEnvTokens is newAuthorityEnvConfig with its own token file.
func newAuthorityEnvTokens(t *testing.T, tokens string, tweak func(*engine.Config)) *authorityEnv {
	t.Helper()
	e := &authorityEnv{env: newEnvTokensConfig(t, tokens, tweak)}
	e.exec(`INSERT INTO projects (repo_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES (?, 'main', '{}', '', '', ?, ?)`, project3URL, seedTS, seedTS)
	e.project3 = int64(e.count(t, "SELECT id FROM projects WHERE repo_url = '"+project3URL+"'"))
	e.exec(`INSERT INTO plans (project_id, title, state, created_at, updated_at) VALUES (?, 'plan three', 'active', ?, ?)`,
		e.project3, seedTS, seedTS)
	e.plan3 = int64(e.count(t, "SELECT MAX(id) FROM plans"))
	e.exec(`INSERT INTO tasks (plan_id, title, spec, check_cmd, class, state, base_ref, caps, created_at, updated_at)
		VALUES (?, 'task three', 'the spec', 'true', 'implement', 'ready', 'main', '{}', ?, ?)`, e.plan3, seedTS, seedTS)
	e.task3 = int64(e.count(t, "SELECT MAX(id) FROM tasks"))
	return e
}

// TestWhoami answers each kind of identity: a foreman, a client and an
// admin, with its kind, name and project.
func TestWhoami(t *testing.T) {
	e := newAuthorityEnv(t)
	type answer struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		ProjectID int64  `json:"project_id"`
	}
	for _, c := range []struct {
		token, kind, name string
		project           int64
	}{
		{"foreman1", "foreman", "foreman1", e.project1},
		{"alice", "client", "alice", 0},
		{"root", "admin", "root", 0},
	} {
		code, _, data := e.do(http.MethodGet, "/v1/whoami", c.token, "", nil)
		if code != http.StatusOK {
			t.Fatalf("whoami as %s = %d %s", c.token, code, data)
		}
		got := decode[answer](t, data)
		if got.Kind != c.kind || got.Name != c.name || got.ProjectID != c.project {
			t.Errorf("whoami as %s = %+v, want kind %s name %s project %d", c.token, got, c.kind, c.name, c.project)
		}
		if strings.Contains(string(data), e.secrets[c.token]) {
			t.Errorf("whoami as %s reveals the secret", c.token)
		}
	}
	if code, _, data := e.do(http.MethodGet, "/v1/whoami", "r1", "", nil); code != http.StatusForbidden {
		t.Errorf("whoami as a runner = %d %s, want 403", code, data)
	}
}
