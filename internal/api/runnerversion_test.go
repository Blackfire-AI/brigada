package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// TestClientSendsVersionHeaderOnEveryCall pins that both request paths of
// the client (call/send and raw) carry X-Brigada-Version = version.String()
// beside Authorization, so a runner tells the engine its build on every
// call and an older engine simply ignores the header.
func TestClientSendsVersionHeaderOnEveryCall(t *testing.T) {
	var paths []string
	transport := funcTransport(func(r *http.Request) (*http.Response, error) {
		if got, want := r.Header.Get("Authorization"), "Bearer runner-secret"; got != want {
			t.Errorf("%s Authorization = %q, want %q", r.URL.Path, got, want)
		}
		if got := r.Header.Get(VersionHeader); got != version.String() {
			t.Errorf("%s %s = %q, want %q", r.Method, r.URL.Path, got, version.String())
		}
		paths = append(paths, r.URL.Path)
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/v1/artifacts/") {
			_, _ = w.Write([]byte("blob"))
			return w.Result(), nil
		}
		_, _ = w.Write([]byte(`{"answer":"ok"}`))
		return w.Result(), nil
	})
	c := NewClientWithHTTPClient(&http.Client{Transport: transport}, "runner-secret")
	if _, err := c.Status(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Register(t.Context(), nil, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Heartbeat(t.Context(), 1, "lease-1", Progress{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Artifact(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 4 {
		t.Fatalf("made %d requests (%v), want 4", len(paths), paths)
	}
}

// versionRequest performs one request against an in-process API handler.
// version, when non-nil, is sent as X-Brigada-Version; nil sends no header
// (an older runner, or one that does not report its version).
func versionRequest(t *testing.T, h http.Handler, method, path, secret string, ver *string, body string) (int, []byte) {
	t.Helper()
	var req *http.Request
	var err error
	if body == "" {
		req, err = http.NewRequest(method, "http://brigada"+path, nil)
	} else {
		req, err = http.NewRequest(method, "http://brigada"+path, strings.NewReader(body))
	}
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if ver != nil {
		req.Header.Set(VersionHeader, *ver)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

func strPtr(s string) *string { return &s }

func registerRunnerVersion(t *testing.T, h http.Handler, token, secret string, ver *string) int64 {
	t.Helper()
	code, data := versionRequest(t, h, http.MethodPost, "/v1/runner/register", secret, ver,
		`{"max_parallel":1,"harnesses":["claude"],"labels":["linux"]}`)
	if code != http.StatusOK {
		t.Fatalf("register %s: %d %s", token, code, data)
	}
	return decode[struct {
		RunnerID int64 `json:"runner_id"`
	}](t, data).RunnerID
}

func statusRunnerVersions(t *testing.T, h http.Handler, secret string) ([]engine.RunnerVersion, string) {
	t.Helper()
	code, data := versionRequest(t, h, http.MethodGet, "/v1/status", secret, nil, "")
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, data)
	}
	st := decode[Status](t, data)
	return st.RunnerVersions, st.EngineVersion
}

// TestStatusRunnerVersionsRules covers which runners `runner_versions`
// names and what the one extra line says about them: only
// runners both within RunnerStale and heard from by this engine, the
// latest header value with "" for a call without it, and equal version
// texts adding nothing.
func TestStatusRunnerVersionsRules(t *testing.T) {
	t.Run("a runner the engine has no memory of is not named", func(t *testing.T) {
		e := newEnv(t)
		// A runner row with a fresh last_seen_at that never made an HTTP
		// call to this engine: in the store, absent from the map.
		if _, err := e.eng.Register(e.ctx, "r1", 1, nil); err != nil {
			t.Fatal(err)
		}
		rvs, _ := statusRunnerVersions(t, e.api.Handler(), e.secrets["alice"])
		if len(rvs) != 0 {
			t.Fatalf("runner_versions = %+v, want none for a runner not heard from", rvs)
		}
	})

	t.Run("registration without the header and latest value per runner", func(t *testing.T) {
		e := newEnv(t)
		h := e.api.Handler()
		id := registerRunnerVersion(t, h, "r1", e.secrets["r1"], nil)
		rvs, engineVersion := statusRunnerVersions(t, h, e.secrets["alice"])
		if len(rvs) != 1 || rvs[0].Name != "r1" || rvs[0].Version != "" {
			t.Fatalf("runner_versions after header-less register = %+v, want r1 with empty version", rvs)
		}
		line := AnotherBuildLine(engineVersion, version.String(), rvs...)
		if line == "" || !strings.Contains(line, "r1") || !strings.Contains(line, "doesn't report its version") ||
			!strings.Contains(line, version.String()) || strings.Contains(line, "\n") {
			t.Errorf("line for runner without version = %q, want one line naming r1 and doesn't report its version", line)
		}
		if strings.Contains(line, "older") || strings.Contains(line, "newer") {
			t.Errorf("line says older/newer: %q", line)
		}

		// A later call through withRunner replaces the remembered version.
		code, data := versionRequest(t, h, http.MethodPost, "/v1/runner/lease", e.secrets["r1"], strPtr("other-1.4.1"), `{"wait":0}`)
		if code != http.StatusOK {
			t.Fatalf("lease: %d %s", code, data)
		}
		if rvs, _ = statusRunnerVersions(t, h, e.secrets["alice"]); len(rvs) != 1 || rvs[0].Version != "other-1.4.1" {
			t.Fatalf("runner_versions after lease with header = %+v, want other-1.4.1", rvs)
		}
		// Another runner whose version text equals this command's is not named
		// in the line, and a header-less call records "" again.
		code, data = versionRequest(t, h, http.MethodPost, "/v1/runner/draining", e.secrets["r1"], nil, `{}`)
		if code != http.StatusOK {
			t.Fatalf("draining: %d %s", code, data)
		}
		if rvs, _ = statusRunnerVersions(t, h, e.secrets["alice"]); len(rvs) != 1 || rvs[0].Version != "" {
			t.Fatalf("runner_versions after header-less draining = %+v, want empty version again", rvs)
		}
		if id == 0 {
			t.Fatal("register returned runner id 0")
		}
	})

	t.Run("a runner past RunnerStale is not named", func(t *testing.T) {
		e := newEnv(t)
		h := e.api.Handler()
		other := "other-version"
		registerRunnerVersion(t, h, "r1", e.secrets["r1"], &other)
		registerRunnerVersion(t, h, "r2", e.secrets["r2"], &other)
		staleAt := e.clock.Now().Add(-16 * time.Minute).UTC().Format(engine.TimeLayout)
		if err := e.st.Update(e.ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'r1'`, staleAt)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		rvs, _ := statusRunnerVersions(t, h, e.secrets["alice"])
		if len(rvs) != 1 || rvs[0].Name != "r2" {
			t.Fatalf("runner_versions = %+v, want only the still-seen r2", rvs)
		}
	})

	t.Run("engine same build, runner another -> status names the runner", func(t *testing.T) {
		e := newEnv(t)
		h := e.api.Handler()
		registerRunnerVersion(t, h, "r1", e.secrets["r1"], strPtr("1.4.1"))
		registerRunnerVersion(t, h, "r2", e.secrets["r2"], strPtr(version.String()))
		rvs, engineVersion := statusRunnerVersions(t, h, e.secrets["alice"])
		if len(rvs) != 2 {
			t.Fatalf("runner_versions = %+v, want both connected runners", rvs)
		}
		line := AnotherBuildLine(engineVersion, version.String(), rvs...)
		if line == "" || !strings.Contains(line, "runner r1") || !strings.Contains(line, "1.4.1") ||
			!strings.Contains(line, version.String()) || !strings.Contains(line, "another build") {
			t.Fatalf("line = %q, want it to name r1, its version and this command's version", line)
		}
		if strings.Contains(line, "runner r2") || strings.Contains(line, "\n") ||
			strings.Contains(line, "older") || strings.Contains(line, "newer") {
			t.Errorf("line names an equal-version runner or breaks rules: %q", line)
		}
		for _, want := range []string{"start your own runner instead of `brigada start`", "`brigada resume`"} {
			if !strings.Contains(line, want) {
				t.Errorf("line %q lacks the hand-started runner way out %q", line, want)
			}
		}
		// An equal-version runner alone gives no line.
		if got := AnotherBuildLine(version.String(), version.String(), engine.RunnerVersion{Name: "r2", Version: version.String()}); got != "" {
			t.Errorf("equal engine and runner versions gave line %q, want none", got)
		}
	})
}

// TestRunnerVersionAfterEngineReplacementBusySlots: the engine is replaced
// on the same store while all the runner's slots are busy and no lease
// poll runs or fails. Before the runner's next call the new engine knows
// nothing of its version and names it nowhere; after that one call — a
// heartbeat — the status names it and the extra line appears, both for a
// runner sending another version and for one sending no version header.
func TestRunnerVersionAfterEngineReplacementBusySlots(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nextHeader *string
		wantInLine string
	}{
		{"runner sending another version", strPtr("other-runner-build"), "another build"},
		{"runner sending no version header", nil, "doesn't report its version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			h1 := e.api.Handler()
			runnerID := registerRunnerVersion(t, h1, "r1", e.secrets["r1"], strPtr(version.String()))
			if rvs, _ := statusRunnerVersions(t, h1, e.secrets["alice"]); len(rvs) != 1 {
				t.Fatalf("before replacement runner_versions = %+v, want r1", rvs)
			}
			e.submitWork()
			code, data := versionRequest(t, h1, http.MethodPost, "/v1/runner/lease", e.secrets["r1"], strPtr(version.String()), `{"wait":0}`)
			if code != http.StatusOK {
				t.Fatalf("lease: %d %s", code, data)
			}
			grant := decode[struct {
				Job *jobGrant `json:"job"`
			}](t, data).Job
			if grant == nil {
				t.Fatal("lease granted no job for the busy-slot scenario")
			}

			// Replace the engine on the same store: a fresh Engine and API
			// Server over the same store handle and token secrets.
			tokens := filepath.Join(t.TempDir(), "tokens")
			if err := os.WriteFile(tokens, []byte(tokenFileBody), 0o600); err != nil {
				t.Fatal(err)
			}
			eng2 := engine.New(e.st, engine.Config{Now: e.clock.Now, PlanReview: &planReviewOff, IssueFetch: issueFetchStub})
			srv2, err := New(e.ctx, e.st, eng2, nil, tokens)
			if err != nil {
				t.Fatal(err)
			}
			h2 := srv2.Handler()

			// All of the runner's slots are busy (max_parallel 1, one job held),
			// and the new engine has not heard from it yet.
			var maxParallel int
			if err := e.st.View(e.ctx, func(tx *sql.Tx) error {
				return tx.QueryRow(`SELECT max_parallel FROM runners WHERE id = ?`, runnerID).Scan(&maxParallel)
			}); err != nil || maxParallel != 1 {
				t.Fatalf("runner max_parallel = %d, err = %v, want 1", maxParallel, err)
			}
			rvs, engineVersion := statusRunnerVersions(t, h2, e.secrets["alice"])
			if len(rvs) != 0 {
				t.Fatalf("new engine named an unheard runner: %+v", rvs)
			}
			if line := AnotherBuildLine(engineVersion, version.String(), rvs...); line != "" {
				t.Fatalf("before the runner's next call the line = %q, want none", line)
			}

			// The runner's next call is a heartbeat, not a poll or a register.
			code, data = versionRequest(t, h2, http.MethodPost, "/v1/runner/heartbeat", e.secrets["r1"], tc.nextHeader,
				fmt.Sprintf(`{"job_id":%d,"lease_id":%q}`, grant.JobID, grant.LeaseID))
			if code != http.StatusOK {
				t.Fatalf("heartbeat on new engine: %d %s", code, data)
			}
			rvs, engineVersion = statusRunnerVersions(t, h2, e.secrets["alice"])
			wantVersion := ""
			if tc.nextHeader != nil {
				wantVersion = *tc.nextHeader
			}
			if len(rvs) != 1 || rvs[0].Name != "r1" || rvs[0].Version != wantVersion {
				t.Fatalf("after the heartbeat runner_versions = %+v, want r1 with version %q", rvs, wantVersion)
			}
			line := AnotherBuildLine(engineVersion, version.String(), rvs...)
			if line == "" || !strings.Contains(line, "runner r1") || !strings.Contains(line, tc.wantInLine) ||
				!strings.Contains(line, version.String()) || strings.Contains(line, "\n") {
				t.Fatalf("after the heartbeat line = %q, want one line naming r1 and %q", line, tc.wantInLine)
			}
			if wantVersion != "" && !strings.Contains(line, wantVersion) {
				t.Errorf("line %q does not name the runner's version %q", line, wantVersion)
			}
			if strings.Contains(line, "older") || strings.Contains(line, "newer") {
				t.Errorf("line says older/newer: %q", line)
			}
		})
	}
}

// TestStatusJSONCarriesRunnerVersions pins the wire names `runner_versions`,
// `name` and `version` on GET /v1/status and the client Status decoding.
func TestStatusJSONCarriesRunnerVersions(t *testing.T) {
	e := newEnv(t)
	h := e.api.Handler()
	registerRunnerVersion(t, h, "r1", e.secrets["r1"], strPtr("1.2.3"))
	code, data := versionRequest(t, h, http.MethodGet, "/v1/status", e.secrets["alice"], nil, "")
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, data)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	list, ok := raw["runner_versions"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("runner_versions JSON = %v, want one entry", raw["runner_versions"])
	}
	entry := list[0].(map[string]any)
	if entry["name"] != "r1" || entry["version"] != "1.2.3" {
		t.Errorf("runner_versions entry = %v, want name r1 and version 1.2.3", entry)
	}
}
