package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releaseE2EStatus is one commit status of the fake forge, in the shape
// a Gitea-compatible forge's combined status endpoint sends (one job is
// skipped beside the two required successful ones).
type releaseE2EStatus struct {
	ID        int64  `json:"id"`
	State     string `json:"status"`
	Context   string `json:"context"`
	TargetURL string `json:"target_url"`
}

// releaseE2EForge serves the combined status of a commit: page 1 holds the
// three statuses and every later page is empty, so giteaCommitCI's read
// loop ends after one page.
type releaseE2EForge struct {
	srv      *httptest.Server
	mu       sync.Mutex
	state    string
	statuses []releaseE2EStatus
	reads    int
}

func newReleaseE2EForge(t *testing.T) *releaseE2EForge {
	t.Helper()
	f := &releaseE2EForge{state: "pending"}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/repos/acme/widget/commits/") || !strings.HasSuffix(r.URL.Path, "/status") {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Query().Get("page") == "1" {
			f.reads++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": f.state, "total_count": len(f.statuses), "statuses": f.statuses,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": f.state, "total_count": len(f.statuses), "statuses": []releaseE2EStatus{},
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *releaseE2EForge) answer(state string, statuses ...releaseE2EStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state, f.statuses = state, statuses
}

// green is the project's real CI shape: build and race succeed, the macOS
// job is skipped, and the run links are hostless paths.
func (f *releaseE2EForge) green() {
	f.answer("success",
		releaseE2EStatus{ID: 3, State: "skipped", Context: "ci / test-macos (push)", TargetURL: "/acme/widget/actions/runs/57/jobs/2"},
		releaseE2EStatus{ID: 2, State: "success", Context: "ci / race (push)", TargetURL: "/acme/widget/actions/runs/57/jobs/1"},
		releaseE2EStatus{ID: 1, State: "success", Context: "ci / build (push)", TargetURL: "/acme/widget/actions/runs/57/jobs/0"},
	)
}

func (f *releaseE2EForge) pending() {
	f.answer("pending",
		releaseE2EStatus{ID: 2, State: "pending", Context: "ci / race (push)", TargetURL: "/acme/widget/actions/runs/57/jobs/1"},
		releaseE2EStatus{ID: 1, State: "pending", Context: "ci / build (push)", TargetURL: "/acme/widget/actions/runs/57/jobs/0"},
	)
}

func (f *releaseE2EForge) red(target string) {
	f.answer("failure",
		releaseE2EStatus{ID: 2, State: "success", Context: "ci / race (push)", TargetURL: "/acme/widget/actions/runs/57/jobs/1"},
		releaseE2EStatus{ID: 1, State: "failure", Context: "ci / build (push)", TargetURL: target},
	)
}

// releaseE2E wires one project with a forge-shaped repo URL and a test-only
// GIT_CONFIG_GLOBAL mapping that URL to the local bare remote.
type releaseE2E struct {
	env     *testEnv
	repo    *releaseRepo
	forge   *releaseE2EForge
	clock   *manualClock
	repoURL string
}

func newReleaseE2E(t *testing.T, repo *releaseRepo, gate string, extra map[string]string) *releaseE2E {
	t.Helper()
	forge := newReleaseE2EForge(t)
	forge.pending()
	repoURL := forge.srv.URL + "/acme/widget"

	cfgPath := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("[url %s]\n\tinsteadOf = %s\n", strconv.Quote(repo.remote), repoURL)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfgPath)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	clk := newManualClock()
	e := newTestEnv(t, engine.Config{
		Now:          clk.Now,
		TrackerHTTP:  forge.srv.Client(),
		TrackerToken: func(string) (string, bool, error) { return "e2e-forge-token", true, nil },
	})
	e.seedProject(repoURL)
	x := &releaseE2E{env: e, repo: repo, forge: forge, clock: clk, repoURL: repoURL}
	settings := map[string]string{
		"tracker":                 "gitea",
		"tracker_url":             forge.srv.URL,
		"land_target":             "staging",
		"gate_release":            gate,
		"release_required_checks": "ci / build (push)+ci / race (push)",
	}
	for k, v := range extra {
		settings[k] = v
	}
	if _, err := e.eng.SetProjectSettings(e.ctx, repoURL, settings); err != nil {
		t.Fatalf("set project settings: %v", err)
	}
	return x
}

// requestByUser asks through the API handler with the admin token.
func (x *releaseE2E) requestByUser(t *testing.T, sha string) int64 {
	t.Helper()
	var res engine.ReleaseRequested
	x.env.doJSON(http.MethodPost, "/v1/releases", "root", fmt.Sprintf(`{"repo_url":%q,"sha":%q}`, x.repoURL, sha), &res)
	return res.ReleaseID
}

func (x *releaseE2E) decide(t *testing.T, id int64, verb string) {
	t.Helper()
	var res engine.ReleaseDecided
	x.env.doJSON(http.MethodPost, fmt.Sprintf("/v1/releases/%d/%s", id, verb), "root", "", &res)
}

func (x *releaseE2E) startRunner(t *testing.T) *runnerProc {
	t.Helper()
	return x.env.startLandRunner(t, reviewScript(reviewApproveResult))
}

// sweepCI moves the engine clock a minute past the last read and runs one
// sweep, waiting for the CI read it starts to finish.
func (x *releaseE2E) sweepCI(t *testing.T) {
	t.Helper()
	x.clock.Advance(time.Minute)
	if _, err := x.env.eng.Sweep(x.env.ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	x.env.eng.WaitReleaseCI()
}

func (x *releaseE2E) state(id int64) string {
	x.env.t.Helper()
	return x.env.strOf("SELECT state FROM releases WHERE id = ?", id)
}

func (x *releaseE2E) waitCIWait(t *testing.T, id int64) string {
	t.Helper()
	x.env.waitUntil("the merge phase to reach ci_wait", func() bool { return x.state(id) == "ci_wait" })
	m := x.env.strOf("SELECT candidate_commit FROM releases WHERE id = ?", id)
	if m == "" || remoteBranchCommit(t, x.repo.remote, engine.ReleaseBranch(id)) != m {
		t.Fatalf("candidate commit = %q on the row and %q on the remote", m, remoteBranchCommit(t, x.repo.remote, engine.ReleaseBranch(id)))
	}
	return m
}

func (x *releaseE2E) waitSettled(t *testing.T, id int64, outcome string) {
	t.Helper()
	x.env.waitUntil("the release to settle as "+outcome, func() bool {
		return x.state(id) == "settled" && x.env.strOf("SELECT outcome FROM releases WHERE id = ?", id) == outcome
	})
	// No release job may still be finishing its clone when the test ends.
	x.env.waitUntil("the release jobs to finish", func() bool {
		return x.env.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'release' AND status IN ('queued', 'leased', 'running')") == 0
	})
}

func (x *releaseE2E) needsYou(t *testing.T, id int64) *engine.NeedsYouItem {
	t.Helper()
	info, err := x.env.eng.Status(x.env.ctx, x.env.project)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range info.NeedsYou {
		if it.Kind == "release" && it.ID == id {
			return &it
		}
	}
	return nil
}

// releaseEvents returns the release event kinds recorded for id in the
// timeline's order (docs/design/09-history.md).
func (x *releaseE2E) releaseEvents(t *testing.T, id int64) []string {
	t.Helper()
	page, err := x.env.eng.History(x.env.ctx, engine.HistoryQuery{ProjectID: x.env.project, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, it := range page.Items {
		if it.Type != "event" || !strings.HasPrefix(it.Kind, "release_") {
			continue
		}
		var p struct {
			Release int64 `json:"release"`
		}
		if err := json.Unmarshal(it.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.Release == id {
			kinds = append(kinds, it.Kind)
		}
	}
	return kinds
}

func assertEventOrder(t *testing.T, x *releaseE2E, id int64, want ...string) {
	t.Helper()
	if got := x.releaseEvents(t, id); !slices.Equal(got, want) {
		t.Errorf("release events = %v, want %v", got, want)
	}
}

func assertParents(t *testing.T, repo *releaseRepo, m, first, second string) {
	t.Helper()
	if got := repo.bare("log", "-1", "--format=%P", m); got != first+" "+second {
		t.Errorf("candidate parents = %q, want %s and %s", got, first, second)
	}
}

// deployCommit lands a script on staging that appends the checked-out
// commit to a file outside every clone.
func deployCommit(t *testing.T, repo *releaseRepo) (script, marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "after-ran")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$(git rev-parse HEAD)\" >> %s\n", strconv.Quote(marker))
	repo.commit("staging", "deploy.sh", body, "add the deploy script")
	return "sh ./deploy.sh", marker
}

func readMarker(t *testing.T, marker string) []string {
	t.Helper()
	data, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// TestReleaseE2EAuto lets a user release under gate_release auto go
// through all three phases with the real CI read against the fake forge.
func TestReleaseE2EAuto(t *testing.T) {
	repo := newReleaseRepo(t)
	script, marker := deployCommit(t, repo)
	asked := repo.commit("staging", "d.txt", "d\n", "fourth landing")
	mainHead := remoteBranchCommit(t, repo.remote, "main")

	x := newReleaseE2E(t, repo, "auto", map[string]string{
		"after_release": script,
	})
	id := x.requestByUser(t, asked)
	runner := x.startRunner(t)
	defer runner.stop(t)

	m := x.waitCIWait(t, id)
	assertParents(t, repo, m, mainHead, asked)
	x.sweepCI(t)
	if got := x.state(id); got != "ci_wait" {
		t.Fatalf("after a pending CI answer the release is %s, want ci_wait", got)
	}
	if got := x.env.strOf("SELECT ci_result FROM releases WHERE id = ?", id); got != "pending" {
		t.Errorf("ci_result = %q, want pending", got)
	}
	if n := x.env.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'release_ci'"); n != 0 {
		t.Errorf("%d release_ci events on pending, want none", n)
	}
	if got := remoteBranchCommit(t, repo.remote, "main"); got != mainHead {
		t.Errorf("main moved while CI was pending: %s", got)
	}
	if got := readMarker(t, marker); len(got) != 0 {
		t.Errorf("after_release ran before the push: %v", got)
	}

	x.forge.green()
	x.sweepCI(t)
	x.waitSettled(t, id, "released")

	if got := remoteBranchCommit(t, repo.remote, "main"); got != m {
		t.Errorf("main = %s, want M %s", got, m)
	}
	assertParents(t, repo, m, mainHead, asked)
	if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(id)); got != "" {
		t.Errorf("the candidate branch still stands at %s", got)
	}
	if got := readMarker(t, marker); !slices.Equal(got, []string{m}) {
		t.Errorf("after_release ran at %v, want once at %s", got, m)
	}
	if got := x.env.strOf("SELECT after_release FROM releases WHERE id = ?", id); got != "passed" {
		t.Errorf("after_release result = %q, want passed", got)
	}
	assertEventOrder(t, x, id, "release_requested", "release_merge_made", "release_ci", "release_merged", "release_after", "release_settled")
}

// TestReleaseE2EAsk holds a user release by changing its gate to never
// before green CI, then approves or rejects it through the API handler.
func TestReleaseE2EAsk(t *testing.T) {
	for _, verb := range []string{"approve", "reject"} {
		t.Run(verb, func(t *testing.T) {
			repo := newReleaseRepo(t)
			asked := remoteBranchCommit(t, repo.remote, "staging")
			mainHead := remoteBranchCommit(t, repo.remote, "main")
			x := newReleaseE2E(t, repo, "auto", nil)
			id := x.requestByUser(t, asked)
			runner := x.startRunner(t)
			defer runner.stop(t)

			m := x.waitCIWait(t, id)
			x.sweepCI(t)
			if got := x.state(id); got != "ci_wait" || x.needsYou(t, id) != nil {
				t.Fatalf("pending CI left the release %s with needs-you %+v", got, x.needsYou(t, id))
			}
			if _, err := x.env.eng.SetProjectSettings(x.env.ctx, x.repoURL, map[string]string{"gate_release": "never"}); err != nil {
				t.Fatalf("change the release gate: %v", err)
			}
			x.forge.green()
			x.sweepCI(t)
			x.env.waitUntil("green CI to hold the release", func() bool { return x.state(id) == "held" })
			if got := remoteBranchCommit(t, repo.remote, "main"); got != mainHead {
				t.Errorf("main moved before the decision: %s", got)
			}
			it := x.needsYou(t, id)
			if it == nil || it.State != "held" {
				t.Fatalf("held release needs-you = %+v", it)
			}
			for _, cmd := range []string{
				fmt.Sprintf("brigada release approve %d", id),
				fmt.Sprintf("brigada release reject %d", id),
			} {
				if !strings.Contains(it.Reason, cmd) {
					t.Errorf("needs-you line %q lacks %q", it.Reason, cmd)
				}
			}

			x.decide(t, id, verb)
			if x.needsYou(t, id) != nil {
				t.Error("the needs-you entry outlived the decision")
			}
			if verb == "approve" {
				x.waitSettled(t, id, "released")
				if got := remoteBranchCommit(t, repo.remote, "main"); got != m {
					t.Errorf("main = %s, want the held candidate %s", got, m)
				}
				if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(id)); got != "" {
					t.Errorf("the candidate branch still stands at %s", got)
				}
				assertEventOrder(t, x, id, "release_requested", "release_merge_made", "release_ci", "release_held", "release_approved", "release_merged", "release_settled")
				return
			}
			x.waitSettled(t, id, "rejected")
			if got := remoteBranchCommit(t, repo.remote, "main"); got != mainHead {
				t.Errorf("reject moved main to %s", got)
			}
			if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(id)); got != m {
				t.Errorf("reject deleted the candidate branch: %q", got)
			}
			assertEventOrder(t, x, id, "release_requested", "release_merge_made", "release_ci", "release_held", "release_rejected", "release_settled")
		})
	}
}

// TestReleaseE2EDefaultMoved moves the default branch after green CI and
// before the push, then releases the next commit on top of it.
func TestReleaseE2EDefaultMoved(t *testing.T) {
	repo := newReleaseRepo(t)
	script, marker := deployCommit(t, repo)
	asked := remoteBranchCommit(t, repo.remote, "staging")
	x := newReleaseE2E(t, repo, "auto", map[string]string{
		"after_release": script,
	})
	id := x.requestByUser(t, asked)
	runner := x.startRunner(t)
	x.waitCIWait(t, id)
	runner.stop(t)

	x.forge.green()
	x.sweepCI(t)
	if got := x.state(id); got != "pushing" {
		t.Fatalf("green CI under auto left the release %s, want pushing", got)
	}
	outside := repo.commit("main", "outside.txt", "outside\n", "outside")
	runner2 := x.startRunner(t)
	defer runner2.stop(t)
	x.waitSettled(t, id, "default_moved")

	if got := remoteBranchCommit(t, repo.remote, "main"); got != outside {
		t.Errorf("main = %s, want the outside commit %s", got, outside)
	}
	if got := readMarker(t, marker); len(got) != 0 {
		t.Errorf("after_release ran on default_moved: %v", got)
	}
	assertEventOrder(t, x, id, "release_requested", "release_merge_made", "release_ci", "release_settled")

	next := repo.commit("staging", "next.txt", "next\n", "next landing")
	id2 := x.requestByUser(t, next)
	x.waitCIWait(t, id2)
	x.sweepCI(t)
	x.waitSettled(t, id2, "released")
	m2 := remoteBranchCommit(t, repo.remote, "main")
	assertParents(t, repo, m2, outside, next)
	if !holds(t, repo.remote, m2, outside) {
		t.Errorf("the second release %s does not descend from the outside commit %s", m2, outside)
	}
	if got := readMarker(t, marker); !slices.Equal(got, []string{m2}) {
		t.Errorf("after_release of the second release ran at %v, want once at %s", got, m2)
	}
}

// TestReleaseE2ERedCI settles a release with the failing status's URL and
// never touches the default branch.
func TestReleaseE2ERedCI(t *testing.T) {
	repo := newReleaseRepo(t)
	script, marker := deployCommit(t, repo)
	asked := remoteBranchCommit(t, repo.remote, "staging")
	mainHead := remoteBranchCommit(t, repo.remote, "main")
	x := newReleaseE2E(t, repo, "auto", map[string]string{
		"after_release": script,
	})
	id := x.requestByUser(t, asked)
	runner := x.startRunner(t)
	defer runner.stop(t)

	x.waitCIWait(t, id)
	target := "/acme/widget/actions/runs/57/jobs/0"
	x.forge.red(target)
	x.sweepCI(t)
	x.waitSettled(t, id, "red")

	page := x.forge.srv.URL + target
	if got := remoteBranchCommit(t, repo.remote, "main"); got != mainHead {
		t.Errorf("red CI moved main to %s", got)
	}
	if got := readMarker(t, marker); len(got) != 0 {
		t.Errorf("after_release ran on red CI: %v", got)
	}
	if reason := x.env.strOf("SELECT reason FROM releases WHERE id = ?", id); !strings.Contains(reason, page) || !strings.Contains(reason, "ci / build (push): failure") {
		t.Errorf("red reason = %q, want %s and the failing context", reason, page)
	}
	if n := x.env.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'release'"); n != 1 {
		t.Errorf("%d release jobs, want only the merge phase", n)
	}
	assertEventOrder(t, x, id, "release_requested", "release_merge_made", "release_ci", "release_settled")
}

// TestReleaseE2EAfterReleaseFails leaves a pushed release released with a
// failed after_release and raises its needs-you entry.
func TestReleaseE2EAfterReleaseFails(t *testing.T) {
	repo := newReleaseRepo(t)
	repo.commit("staging", "deploy.sh", "#!/bin/sh\necho deploy broke\nexit 3\n", "add a failing deploy")
	asked := remoteBranchCommit(t, repo.remote, "staging")
	x := newReleaseE2E(t, repo, "auto", map[string]string{
		"after_release": "sh ./deploy.sh",
	})
	id := x.requestByUser(t, asked)
	runner := x.startRunner(t)
	defer runner.stop(t)

	m := x.waitCIWait(t, id)
	x.forge.green()
	x.sweepCI(t)
	x.waitSettled(t, id, "released")

	if got := remoteBranchCommit(t, repo.remote, "main"); got != m {
		t.Errorf("main = %s, want M %s", got, m)
	}
	if got := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(id)); got != "" {
		t.Errorf("the candidate branch still stands at %s", got)
	}
	const wantAfter = "failed: exit 3: deploy broke"
	if got := x.env.strOf("SELECT after_release FROM releases WHERE id = ?", id); got != wantAfter {
		t.Errorf("after_release = %q, want %q", got, wantAfter)
	}
	it := x.needsYou(t, id)
	wantLine := fmt.Sprintf("release %d: after_release %s", id, wantAfter)
	if it == nil || it.State != "settled" || it.Reason != wantLine {
		t.Errorf("needs-you entry = %+v, want state settled and %q", it, wantLine)
	}
	assertEventOrder(t, x, id, "release_requested", "release_merge_made", "release_ci", "release_merged", "release_after", "release_settled")
}
