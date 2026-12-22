package runner

import (
	"crypto/sha1"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releaseRepo is a local bare remote with a landed staging branch, and the
// clone the tests move it from.
type releaseRepo struct {
	t             *testing.T
	remote, clone string
}

// newReleaseRepo has main with a commit staging lacks and staging with two
// landings of its own.
func newReleaseRepo(t *testing.T) *releaseRepo {
	t.Helper()
	r := &releaseRepo{t: t, remote: newRemote(t), clone: t.TempDir()}
	git(t, r.clone, "clone", r.remote, ".")
	git(t, r.clone, "config", "user.name", "s")
	git(t, r.clone, "config", "user.email", "s@brigada.invalid")
	r.commit("staging", "a.txt", "a\n", "first landing")
	r.commit("staging", "b.txt", "b\n", "second landing")
	r.commit("main", "hotfix.txt", "fix\n", "hotfix")
	return r
}

// commit adds a commit writing file to branch, pushes it and returns its id.
func (r *releaseRepo) commit(branch, file, body, msg string) string {
	r.t.Helper()
	git(r.t, r.clone, "checkout", "-q", "-B", branch)
	if remoteBranchCommit(r.t, r.remote, branch) != "" {
		git(r.t, r.clone, "fetch", "-q", "origin")
		git(r.t, r.clone, "reset", "-q", "--hard", "origin/"+branch)
	} else {
		git(r.t, r.clone, "reset", "-q", "--hard", "origin/main")
	}
	if err := os.WriteFile(filepath.Join(r.clone, file), []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
	git(r.t, r.clone, "add", "-A")
	git(r.t, r.clone, "commit", "-q", "-m", msg)
	git(r.t, r.clone, "push", "-q", "origin", branch)
	return remoteBranchCommit(r.t, r.remote, branch)
}

// branch points name at commit on the remote.
func (r *releaseRepo) branch(name, commit string) {
	r.t.Helper()
	git(r.t, r.clone, "push", "-q", "origin", commit+":refs/heads/"+name)
}

func (r *releaseRepo) drop(names ...string) {
	r.t.Helper()
	for _, n := range names {
		r.bare("update-ref", "-d", "refs/heads/"+n)
	}
}

func (r *releaseRepo) bare(args ...string) string {
	r.t.Helper()
	return strings.TrimSpace(git(r.t, "", append([]string{"--git-dir", strings.TrimPrefix(r.remote, "file://")}, args...)...))
}

// heads lists the remote's branches with their commits.
func (r *releaseRepo) heads() string {
	r.t.Helper()
	return r.bare("for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads")
}

// env is an engine whose project is the repository, by an https name of its
// own that only the engine knows, and allows releases from staging.
func (r *releaseRepo) env(t *testing.T) *testEnv {
	t.Helper()
	e := newTestEnv(t, engine.Config{})
	e.seedProject(r.remote)
	e.setProjectSettings(`{"gate_release":"auto","land_target":"staging"}`)
	e.mustExec("UPDATE projects SET repo_url = 'https://forge.invalid/acme/widget', transport_url = ? WHERE id = ?", r.remote, e.project)
	return e
}

func (e *testEnv) requestRelease(sha string) int64 {
	e.t.Helper()
	res, err := e.eng.RequestRelease(e.ctx, engine.ReleaseRequest{Project: e.project, SHA: sha})
	if err != nil {
		e.t.Fatalf("request the release of %s: %v", sha, err)
	}
	return res.ReleaseID
}

// releaseMoved waits until the release has left the merge phase and returns
// its state and outcome.
func (e *testEnv) releaseMoved(id int64) string {
	e.t.Helper()
	const q = "SELECT state || '|' || outcome FROM releases WHERE id = ?"
	e.waitUntil("the merge phase to answer", func() bool { return e.strOf(q, id) != "requested|" })
	return e.strOf(q, id)
}

// TestRunnerReleaseMakesTheCandidate: a commit asked for by 7 digits, not
// the target's head, ends in ci_wait with M, a true merge of it into the
// default branch, on the candidate branch; the default branch does not
// move, the settled release's stale candidate goes and no other branch
// does, and the issue its commits name is stored with them.
func TestRunnerReleaseMakesTheCandidate(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	hash := string('#')
	named := repo.commit("staging", "c.txt", "c\n", "third landing\n\nRefs acme/widget"+hash+"41\nCloses other/repo"+hash+"42\nRefs "+hash+"43")
	asked := repo.commit("staging", "d.txt", "d\n", "fourth landing")
	repo.commit("staging", "e.txt", "e\n", "not asked for")
	mainHead := remoteBranchCommit(t, repo.remote, "main")

	e := repo.env(t)
	e.mustExec(`INSERT INTO releases (id, project_id, requester, sha, land_target, default_branch, state, outcome, created_at, updated_at, settled_at)
		VALUES (4, ?, 'user', 'abcdef1', 'staging', 'main', 'settled', 'red', ?, ?, ?)`, e.project, e2eSeedTS, e2eSeedTS, e2eSeedTS)
	for _, b := range []string{"brigada/release/4", "brigada/release/44", "brigada/release/notes", "brigada/release-4", "brigada/task-4"} {
		repo.branch(b, named)
	}
	id := e.requestRelease(asked[:7])
	// A host that logs merged subjects into merge messages changes nothing.
	e.startLandRunner(t, reviewScript(reviewApproveResult), func(c *Config) {
		c.GitEnv = append(c.GitEnv, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=merge.log", "GIT_CONFIG_VALUE_0=true")
	})
	if got := e.releaseMoved(id); got != "ci_wait|" {
		t.Fatalf("release = %s, reason %q; want it waiting for CI", got, e.strOf("SELECT reason FROM releases WHERE id = ?", id))
	}

	m := remoteBranchCommit(t, repo.remote, engine.ReleaseBranch(id))
	row := e.strOf("SELECT resolved_sha || '|' || old_default_head || '|' || candidate_commit || '|' || candidate_branch FROM releases WHERE id = ?", id)
	if want := asked + "|" + mainHead + "|" + m + "|" + engine.ReleaseBranch(id); m == "" || row != want {
		t.Errorf("row = %q, want %q", row, want)
	}
	if parents := repo.bare("log", "-1", "--format=%P", m); parents != mainHead+" "+asked {
		t.Errorf("the candidate's parents = %s, want the default head and the commit asked for", parents)
	}
	if msg, want := repo.bare("log", "-1", "--format=%B", m), fmt.Sprintf("Release staging@%s into main\n\nBrigada-Release: %d", asked[:12], id); msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	if got := remoteBranchCommit(t, repo.remote, "main"); got != mainHead {
		t.Errorf("the default branch moved to %s", got)
	}
	if remoteBranchCommit(t, repo.remote, "brigada/release/4") != "" {
		t.Error("the settled release's candidate branch stands")
	}
	for _, b := range []string{"brigada/release/44", "brigada/release/notes", "brigada/release-4", "brigada/task-4", "staging"} {
		if remoteBranchCommit(t, repo.remote, b) == "" {
			t.Errorf("the branch %s was deleted", b)
		}
	}
	if got, want := e.strOf("SELECT commit_issues FROM releases WHERE id = ?", id),
		fmt.Sprintf(`{"issues":[{"number":41,"commits":[{"sha":%q,"subject":"third landing"}]}],"left_out":0}`, named[:12]); got != want {
		t.Errorf("commit_issues = %s, want %s", got, want)
	}
	e.waitUntil("the release clone to be removed", func() bool {
		_, err := os.Stat(filepath.Join(e.stateDir, "lands", fmt.Sprintf("release-%d", e.project)))
		return os.IsNotExist(err)
	})
}

// twins writes two commits on parent whose ids share their first 7 digits,
// and returns them.
func (r *releaseRepo) twins(parent string) (a, b string) {
	r.t.Helper()
	tree := strings.TrimSpace(git(r.t, r.clone, "rev-parse", parent+"^{tree}"))
	body := func(n int) string {
		return fmt.Sprintf("tree %s\nparent %s\nauthor s <s@brigada.invalid> 1700000000 +0000\ncommitter s <s@brigada.invalid> 1700000000 +0000\n\ntwin %d\n", tree, parent, n)
	}
	seen := map[string]int{}
	for n := range 1 << 20 {
		c := body(n)
		id := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("commit %d\x00%s", len(c), c))))
		first, ok := seen[id[:7]]
		if !ok {
			seen[id[:7]] = n
			continue
		}
		write := func(n int) string {
			cmd := exec.Command("git", "hash-object", "-t", "commit", "-w", "--stdin")
			cmd.Dir, cmd.Stdin = r.clone, strings.NewReader(body(n))
			out, err := cmd.CombinedOutput()
			if err != nil {
				r.t.Fatalf("write a commit: %v\n%s", err, out)
			}
			return strings.TrimSpace(string(out))
		}
		return write(first), write(n)
	}
	r.t.Fatal("no two commits share 7 digits")
	return "", ""
}

// TestRunnerReleaseSettlesWithoutACandidate: every answer but a candidate
// settles the release once, retries nothing, leaves the remote's branches
// as they were and lets a new request in.
func TestRunnerReleaseSettlesWithoutACandidate(t *testing.T) {
	t.Parallel()
	const initHint = "`brigada init`"
	for _, c := range []struct {
		name    string
		prepare func(r *releaseRepo) (sha string)
		outcome string
		full    bool // whether the full id is stored
		words   []string
		never   string
	}{
		{"not on the target", func(r *releaseRepo) string { return r.commit("feature", "f.txt", "f\n", "unlanded") },
			"not_on_target", true, []string{"not in the land target staging"}, ""},
		{"already in the default branch", func(r *releaseRepo) string {
			git(r.t, r.clone, "fetch", "-q", "origin")
			return strings.TrimSpace(git(r.t, r.clone, "merge-base", "origin/main", "origin/staging"))
		}, "already_released", true, []string{"already in the default branch main"}, ""},
		{"a conflict", func(r *releaseRepo) string {
			r.commit("main", "a.txt", "main's\n", "another a")
			return r.commit("staging", "z.txt", "z\n", "last landing")
		}, "conflict", true, []string{"the merge conflicts in a.txt"}, ""},
		{"an unknown commit", func(r *releaseRepo) string {
			r.branch("deadbee", remoteBranchCommit(r.t, r.remote, "staging"))
			return "deadbee" // a branch of that name is not the commit
		}, "not_on_target", false, []string{"deadbee names no commit"}, ""},
		{"an ambiguous commit", func(r *releaseRepo) string {
			a, b := r.twins(remoteBranchCommit(r.t, r.remote, "staging"))
			r.branch("staging", a)
			r.branch("other", b)
			return a[:7]
		}, "not_on_target", false, []string{"is ambiguous: it names 2 commits"}, ""},
		{"no default branch", func(r *releaseRepo) string {
			r.branch("old/main", remoteBranchCommit(r.t, r.remote, "main")) // a name git's pattern would match
			r.drop("main")
			return remoteBranchCommit(r.t, r.remote, "staging")
		}, "error", false, []string{"the default branch main is not on the remote", initHint}, ""},
		{"no land target", func(r *releaseRepo) string {
			sha := remoteBranchCommit(r.t, r.remote, "staging")
			r.branch("old/staging", sha)
			r.drop("staging")
			return sha
		}, "error", false, []string{"the land target staging is not on the remote"}, initHint},
		{"neither branch", func(r *releaseRepo) string {
			sha := remoteBranchCommit(r.t, r.remote, "staging")
			r.drop("main", "staging")
			return sha
		}, "error", false, []string{"the default branch main and the land target staging are not on the remote"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			repo := newReleaseRepo(t)
			sha := c.prepare(repo)
			before := repo.heads()
			e := repo.env(t)
			id := e.requestRelease(sha)
			e.startLandRunner(t, reviewScript(reviewApproveResult))
			if got := e.releaseMoved(id); got != "settled|"+c.outcome {
				t.Fatalf("release = %s, want it settled as %s", got, c.outcome)
			}
			reason := e.strOf("SELECT reason FROM releases WHERE id = ?", id)
			for _, w := range c.words {
				if !strings.Contains(reason, w) {
					t.Errorf("reason = %q, want %q in it", reason, w)
				}
			}
			if c.never != "" && strings.Contains(reason, c.never) {
				t.Errorf("reason = %q, want no %q in it", reason, c.never)
			}
			want := ""
			if c.full {
				want = sha
			}
			if got := e.strOf("SELECT resolved_sha FROM releases WHERE id = ?", id); got != want {
				t.Errorf("resolved_sha = %q, want %q", got, want)
			}
			if after := repo.heads(); after != before {
				t.Errorf("the remote's branches moved:\n%s\nwant\n%s", after, before)
			}
			if jobs, settled := e.int64Of("SELECT COUNT(*) FROM jobs WHERE kind = 'release'"), e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'release_settled'"); jobs != 1 || settled != 1 {
				t.Errorf("%d release jobs and %d release_settled events, want 1 and 1: nothing is retried", jobs, settled)
			}
			e.requestRelease(sha)
		})
	}
}

// TestRunnerReleaseRetriesAnUnreachableRemote: a remote that cannot be
// asked says nothing of a branch or a commit: the phase is queued again.
func TestRunnerReleaseRetriesAnUnreachableRemote(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	e := repo.env(t)
	e.mustExec("UPDATE projects SET transport_url = ? WHERE id = ?", repo.remote+"-gone", e.project)
	id := e.requestRelease("deadbee") // unknown too: a failed fetch is no answer to that
	first := e.int64Of("SELECT candidate_job FROM releases WHERE id = ?", id)
	e.startLandRunner(t, reviewScript(reviewApproveResult))
	e.waitUntil("the retry to be queued", func() bool {
		return e.int64Of("SELECT candidate_job FROM releases WHERE id = ?", id) != first
	})
	if got := e.strOf(`SELECT r.state || '|' || j.status || '|' || (j.not_before > j.created_at) FROM releases r JOIN jobs j ON j.id = r.candidate_job WHERE r.id = ?`, id); got != "requested|queued|1" {
		t.Errorf("release and retry = %s, want the release live and the retry waiting", got)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'release_settled'"); n != 0 {
		t.Errorf("%d release_settled events, want none", n)
	}
}

// releaseRun is a job run of release id for the commit sha, outside an
// engine.
func releaseRun(t *testing.T, repo *releaseRepo, id int64, sha string) *jobRun {
	t.Helper()
	var identity []string
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		identity = append(identity, k+"_NAME=release test", k+"_EMAIL=release@brigada.invalid")
	}
	return &jobRun{
		cfg: &Config{StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), GitEnv: identity},
		grant: &api.JobGrant{JobID: 7, ProjectID: 3, Kind: string(engine.KindRelease), RepoURL: repo.remote, LandTarget: "staging", DefaultBranch: "main",
			Release: &engine.ReleaseGrant{ID: id, Phase: engine.ReleasePhaseMerge, SHA: sha, StaleBranches: []string{"main", "staging", "feature", engine.ReleaseBranch(id)}}},
	}
}

// TestReleaseMergeTwiceLeavesOneCandidate: the phase run again, the default
// branch moved meanwhile, replaces its own candidate and touches no other
// branch, not even one a wrong grant names for deletion.
func TestReleaseMergeTwiceLeavesOneCandidate(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	sha := remoteBranchCommit(t, repo.remote, "staging")
	repo.branch("feature", sha)
	repo.branch("brigada/release/8", sha)
	var last *engine.ReleaseMergeRecord
	for i := range 2 {
		mainHead := repo.commit("main", "m.txt", fmt.Sprint(i), "move main")
		rec, err := releaseRun(t, repo, 9, sha).releaseMerge(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if rec.Outcome != engine.ReleaseMerged || rec.OldDefaultHead != mainHead || remoteBranchCommit(t, repo.remote, "brigada/release/9") != rec.Commit {
			t.Errorf("run %d = %+v, want its candidate on the branch", i, rec)
		}
		if last != nil && last.Commit == rec.Commit {
			t.Error("the second run made no candidate of its own")
		}
		last = rec
	}
	var names []string
	for _, l := range strings.Split(repo.heads(), "\n") {
		names = append(names, strings.Fields(l)[0])
	}
	slices.Sort(names)
	if want := []string{"brigada/release/8", "brigada/release/9", "feature", "main", "staging"}; !reflect.DeepEqual(names, want) {
		t.Errorf("branches = %v, want %v", names, want)
	}
}

// TestRunReleaseJobRefusesWhatItDoesNotKnow: a phase of a newer engine is
// an error, before any git runs.
func TestRunReleaseJobRefusesWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()
	repo := newReleaseRepo(t)
	e := repo.env(t)
	before := repo.heads()
	e.requestRelease(remoteBranchCommit(t, repo.remote, "staging"))
	r := e.leasedRun(repo)
	r.grant.Release.Phase = "later"
	r.runReleaseJob(e.ctx)
	if got := e.strOf("SELECT COALESCE(MAX(result), '') FROM jobs WHERE kind = 'release' AND status = 'failed'"); !strings.Contains(got, "does not know the release phase") {
		t.Errorf("the job's result = %s", got)
	}
	if after := repo.heads(); after != before {
		t.Errorf("the remote's branches moved:\n%s", after)
	}
}
