package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/lifecycle"
)

// scanRelease is a view that reads one text column.
func scanRelease(query string, dest *string) func(tx *sql.Tx) error {
	return func(tx *sql.Tx) error { return tx.QueryRow(query).Scan(dest) }
}

// captureRequests answers the release commands' calls in place of the
// engine, keeping the body sent.
func captureRequests(t *testing.T, sent *[]byte) {
	t.Helper()
	old := connectGate
	connectGate = func(_ context.Context, rt *runtime, role string, _ bool, stderr io.Writer) (*api.Client, int) {
		_, secret, err := lifecycle.TokenForRole(lifecycle.PathsOf(rt.stateDir).Tokens, role)
		if err != nil {
			return nil, fail(stderr, err)
		}
		answer := releaseTransport(func(r *http.Request) (*http.Response, error) {
			var err error
			if *sent, err = io.ReadAll(r.Body); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
				Body: io.NopCloser(bytes.NewReader([]byte(`{"release_id":1,"state":"requested"}`)))}, nil
		})
		return api.NewClientWithHTTPClient(&http.Client{Transport: answer}, secret), 0
	}
	t.Cleanup(func() { connectGate = old })
}

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// releaseCLI is a gate CLI whose project allows releases.
func releaseCLI(t *testing.T) *gateCLI {
	t.Helper()
	g := newGateCLI(t)
	g.seed("active")
	g.exec(`UPDATE projects SET settings = '{"gate_release":"ask","land_target":"staging","tracker":"none"}'`)
	return g
}

// TestReleaseRequestCommand: the command sends the commit and every --issue,
// whatever their order, and prints a refusal's words.
func TestReleaseRequestCommand(t *testing.T) {
	g := releaseCLI(t)
	code, out, errs := g.cli("release", "request", "--repo", gateRepo, "0123abcdef", "--issue", "12", "--issue", "14")
	// tracker none reads no issue, so the engine refuses them in words.
	if code != 1 || out != "" || !strings.Contains(errs, "release refused: the tracker could not be read") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	code, out, errs = g.cli("release", "request", "--repo", gateRepo, "0123abcdef")
	if code != 0 || out != "release 1: requested\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	var sha string
	if err := g.st.View(t.Context(), scanRelease("SELECT sha FROM releases", &sha)); err != nil || sha != "0123abcdef" {
		t.Errorf("sha = %q, %v", sha, err)
	}
}

// TestReleaseRequestSendsEveryIssue: the body carries the commit and each
// --issue in order.
func TestReleaseRequestSendsEveryIssue(t *testing.T) {
	var sent []byte
	g := releaseCLI(t)
	captureRequests(t, &sent)
	code, out, errs := g.cli("release", "request", "0123abcdef", "--issue", "12", "--repo", gateRepo, "--issue", "14")
	var body struct {
		RepoURL string `json:"repo_url"`
		SHA     string `json:"sha"`
		Issues  []int  `json:"issues"`
	}
	if err := json.Unmarshal(sent, &body); err != nil {
		t.Fatalf("body %q: %v (exit %d, stdout %q, stderr %q)", sent, err, code, out, errs)
	}
	if body.RepoURL != gateRepo || body.SHA != "0123abcdef" || len(body.Issues) != 2 || body.Issues[0] != 12 || body.Issues[1] != 14 {
		t.Errorf("sent %+v", body)
	}
}

// TestReleaseDecisionCommands: approve and reject decide a held release and
// print the refusal's words otherwise.
func TestReleaseDecisionCommands(t *testing.T) {
	for verb, want := range map[string]string{"approve": "release 1: pushing\n", "reject": "release 1: settled (rejected)\n"} {
		g := releaseCLI(t)
		if code, _, errs := g.cli("release", "request", "--repo", gateRepo, "0123abcdef"); code != 0 {
			t.Fatalf("request: exit %d, stderr %q", code, errs)
		}
		if code, _, errs := g.cli("release", verb, "1"); code != 1 || !strings.Contains(errs, "release 1 is not held: it is requested") {
			t.Errorf("%s of a requested release: exit %d, stderr %q", verb, code, errs)
		}
		g.exec("UPDATE releases SET state = 'held'")
		if code, out, errs := g.cli("release", verb, "1"); code != 0 || out != want {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", verb, code, out, errs)
		}
	}
}
