package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// afterQueued makes a release whose after job is queued, at main's head,
// as a successful push leaves it.
func (e *testEnv) afterQueued(repo *releaseRepo, command string) (id int64, m string) {
	e.t.Helper()
	e.setProjectSettings(`{"gate_release":"auto","land_target":"staging","after_release":` + string(mustJSON(e.t, command)) + `}`)
	id, m = e.requestRelease(remoteBranchCommit(e.t, repo.remote, "staging")), remoteBranchCommit(e.t, repo.remote, "main")
	e.mustExec("UPDATE jobs SET prompt = ? WHERE kind = 'release'", string(mustJSON(e.t, map[string]any{"release": id, "phase": engine.ReleasePhaseAfter})))
	e.mustExec("UPDATE releases SET state = 'after_release', candidate_commit = ?, after_release_job = candidate_job WHERE id = ?", m, id)
	return id, m
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (e *testEnv) afterResult(id int64) string {
	e.t.Helper()
	e.waitUntil("the release to settle", func() bool { return e.strOf("SELECT state FROM releases WHERE id = ?", id) == "settled" })
	return e.strOf("SELECT outcome || '|' || after_release FROM releases WHERE id = ?", id)
}

// leasedRun leases the queued release job as the runner r2 would, and
// returns a run of it that the test drives.
func (e *testEnv) leasedRun(repo *releaseRepo) *jobRun {
	e.t.Helper()
	client := api.NewClient(e.socket, e.secrets["r2"])
	if err := client.Register(e.ctx, nil, 0, engine.CapabilityRelease); err != nil {
		e.t.Fatal(err)
	}
	grant, err := client.Lease(e.ctx, 10*time.Second, nil, []string{"git"})
	if err != nil || grant == nil || grant.Release == nil {
		e.t.Fatalf("lease the release job = %+v, %v", grant, err)
	}
	r := releaseRun(e.t, repo, grant.Release.ID, grant.Release.SHA)
	r.cfg.Clock.fill()
	r.cfg.HeartbeatEvery = 50 * time.Millisecond
	r.client, r.grant = client, grant
	return r
}

// TestRunnerReleaseAfter runs all three phases against an engine: the push
// queues the command, which runs in a clone at M, and its success, failure
// or timeout settles the release as released with main still at M.
func TestRunnerReleaseAfter(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ script, want string }{
		"passed":    {`test "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" && test -f a.txt && test -f hotfix.txt`, "released|passed"},
		"failed":    {"echo no route; exit 3", "released|failed: exit 3: no route"},
		"timed out": {"sleep 600", "released|failed: timed out after 2s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newReleaseRepo(t)
			repo.commit("staging", "deploy.sh", c.script+"\n", "the deploy")
			e := repo.env(t)
			e.setProjectSettings(`{"gate_release":"auto","land_target":"staging","after_release":"sh ./deploy.sh"}`)
			id := e.requestRelease(remoteBranchCommit(t, repo.remote, "staging"))
			e.startLandRunner(t, reviewScript(reviewApproveResult), func(cfg *Config) {
				if name == "timed out" {
					cfg.CheckTimeout = 2 * time.Second
				}
			})
			e.pushQueued(id)
			if got := e.afterResult(id); got != c.want {
				t.Errorf("release = %s, want %s", got, c.want)
			}
			if main, m := remoteBranchCommit(t, repo.remote, "main"), e.strOf("SELECT candidate_commit FROM releases WHERE id = ?", id); main != m {
				t.Errorf("main = %s, want M %s", main, m)
			}
			if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'release'"); n != 3 {
				t.Errorf("%d release jobs, want one for each phase", n)
			}
		})
	}
}

// TestReleaseAfterCarriesNoJobMark: the command's environment holds
// neither mark of the job guard and no credential, though the runner
// inherited both marks and has its own values for them.
func TestReleaseAfterCarriesNoJobMark(t *testing.T) {
	t.Setenv(JobStateDirVar, "/inherited")
	t.Setenv(JobConfigVar, "/inherited")
	t.Setenv("FORGEJO_TOKEN", "s3cret")
	repo := newReleaseRepo(t)
	seen := filepath.Join(t.TempDir(), "seen")
	r := releaseRun(t, repo, 31, remoteBranchCommit(t, repo.remote, "staging"))
	r.cfg.JobStateDir, r.cfg.JobConfig = "/shared/state", "/shared/config"
	r.grant.Release.Phase = engine.ReleasePhaseAfter
	r.grant.Release.Commit = remoteBranchCommit(t, repo.remote, "main")
	r.grant.Release.AfterRelease = `env > "` + seen + `"`
	rec, err := r.releaseAfter(t.Context())
	if err != nil || !rec.Ran || rec.Ended != engine.ReleaseAfterPassed || rec.Commit != r.grant.Release.Commit {
		t.Fatalf("after = %+v, %v", rec, err)
	}
	env, err := os.ReadFile(seen)
	if err != nil || !strings.Contains(string(env), "PATH=") {
		t.Fatalf("the command's environment = %q, %v", env, err)
	}
	for _, name := range []string{JobStateDirVar, JobConfigVar, "FORGEJO_TOKEN"} {
		if n, got := countVar(strings.Split(string(env), "\n"), name); n != 0 {
			t.Errorf("the command saw %q", got)
		}
	}
}

// TestReleaseAfterWithoutCommand: a grant of the phase with an empty
// command runs nothing and reports an error, of which the engine makes no
// success.
func TestReleaseAfterWithoutCommand(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	e := repo.env(t)
	id, _ := e.afterQueued(repo, "./deploy")
	r := e.leasedRun(repo)
	r.grant.Release.AfterRelease = ""
	r.runReleaseJob(e.ctx)
	if got := e.afterResult(id); !strings.HasPrefix(got, "released|unknown (job ") || !strings.Contains(got, "nothing ran") {
		t.Errorf("release = %s", got)
	}
	if _, err := os.Stat(releaseCloneDir(r.cfg.StateDir, r.grant)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a clone was made: %v", err)
	}
}

// TestReleaseAfterCutByShutdown: the runner's shutdown kills the command
// and gives the lease back, so the release ends as unknown at once, never
// as a failure, and the job is not queued again.
func TestReleaseAfterCutByShutdown(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	e := repo.env(t)
	started := filepath.Join(t.TempDir(), "started")
	id, _ := e.afterQueued(repo, `touch "`+started+`"; sleep 600`)
	r := e.leasedRun(repo)
	ctx, stop := context.WithCancel(e.ctx)
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); r.runReleaseJob(ctx) }()
	e.waitUntil("the command to start", func() bool { _, err := os.Stat(started); return err == nil })
	stop()
	<-done
	if got := e.afterResult(id); !strings.HasPrefix(got, "released|unknown (job ") || !strings.Contains(got, "ended without a result") || !strings.Contains(got, "runner shutting down") {
		t.Errorf("release = %s", got)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'release' AND status IN ('queued', 'leased', 'running')"); n != 0 {
		t.Errorf("%d live release jobs", n)
	}
}

// TestReleaseAfterNeedsItsCommit: a commit the remote does not have is an
// error before anything runs.
func TestReleaseAfterNeedsItsCommit(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	for _, commit := range []string{"", "abcdef1", strings.Repeat("d", 40)} {
		ran := filepath.Join(t.TempDir(), "ran")
		r := releaseRun(t, repo, 32, "abcdef1")
		r.grant.Release.Commit, r.grant.Release.AfterRelease = commit, `touch "`+ran+`"`
		if rec, err := r.releaseAfter(t.Context()); err == nil || rec != nil || !strings.Contains(err.Error(), "did not run") {
			t.Errorf("commit %q = %+v, %v", commit, rec, err)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("commit %q: the command ran", commit)
		}
	}
}
