package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestReviewRouteNamesTheBase: /v1/reviews answers with the branch the
// review diffs against, `base_ref` on the wire — the project's land
// target here — for a review it queues and for a repeat that coalesces
// behind it, and the client's ReviewBranch hands the same field back.
// The trailers are injected so no test reaches the network.
func TestReviewRouteNamesTheBase(t *testing.T) {
	e := newEnvTokensConfig(t, tokenFileBody, func(c *engine.Config) {
		c.BranchTrailers = func(context.Context, string, string, string) (string, error) {
			return "Claude <noreply@anthropic.com>\n", nil
		}
	})
	if _, err := e.eng.SetProjectSettings(e.ctx, repo1, map[string]string{engine.SettingLandTarget: "brigada/landed"}); err != nil {
		t.Fatalf("set land_target: %v", err)
	}
	if _, err := e.eng.Register(e.ctx, "reviewer", 0, []engine.AgentAdvert{{
		Adapter: "codex", Harness: "codex", Model: "gpt-5", Family: "openai", Account: "openai", Classes: []string{"review"},
	}}); err != nil {
		t.Fatalf("register the reviewer: %v", err)
	}

	body := attachBody(map[string]any{"repo_url": repo1, "branch": "feature/x"})
	code, _, data := e.do(http.MethodPost, "/v1/reviews", "alice", "", body)
	if code != http.StatusOK {
		t.Fatalf("review = %d %s, want 200", code, data)
	}
	first := decode[struct {
		Answer  string `json:"answer"`
		JobID   int64  `json:"job_id"`
		BaseRef string `json:"base_ref"`
	}](t, data)
	if first.Answer != string(engine.AnsCreated) || first.JobID == 0 || first.BaseRef != "brigada/landed" {
		t.Errorf("first answer = %+v, want a created review against brigada/landed", first)
	}

	code, _, data = e.do(http.MethodPost, "/v1/reviews", "alice", "", body)
	if code != http.StatusOK {
		t.Fatalf("review again = %d %s, want 200", code, data)
	}
	if again := decode[engine.ReviewBranchResult](t, data); again.Answer != engine.AnsPending || again.JobID != first.JobID || again.BaseRef != "brigada/landed" {
		t.Errorf("repeat = %+v, want pending on job %d with base brigada/landed", again, first.JobID)
	}

	res, err := e.roleClient("alice").ReviewBranch(e.ctx, repo1, "feature/x", "")
	if err != nil {
		t.Fatalf("client review: %v", err)
	}
	if res.Answer != engine.AnsPending || res.JobID != first.JobID || res.BaseRef != "brigada/landed" {
		t.Errorf("client = %+v, want pending on job %d with base brigada/landed", res, first.JobID)
	}
}
