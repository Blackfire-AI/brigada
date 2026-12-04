package runner

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The conflict round's runner side (§7.1): the pre-worker merge of the
// published ref the landing conflicted on, the conflicts left for the
// worker, and the clean merge that commits and publishes with no worker.
// The workspace tests drive prepareWorkspace and the merge-commit path
// directly; the no-worker tests run a whole jobRun against a capturing
// client, with a scripted worker that would leave a marker had it run.

// conflictFixGrant is a conflict round's fix grant: the task's result
// branch and the published ref its landing conflicted on.
func conflictFixGrant(remote, branch, ref string, task int64) *api.JobGrant {
	return &api.JobGrant{
		JobID: task, TaskID: task, Attempt: 1, RepoURL: remote, BaseRef: "main",
		Kind: string(engine.KindFix), Branch: branch, ConflictRef: ref,
	}
}

// TestConflictRoundMergeLeavesConflictsForWorker: the pre-worker merge of
// a ref that collides with the branch leaves the conflict in place,
// unstaged, with the merged head recorded; the worker's resolution is
// then committed as the two-parent merge and pushed.
func TestConflictRoundMergeLeavesConflictsForWorker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 40, "main", nil, map[string]string{"README.md": "# task\n"})
	pushToMain(t, remote, "README.md", "# main\n")
	mainHead := remoteBranchCommit(t, remote, "main")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, conflictFixGrant(remote, m.Branch, "main", 40))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)

	if ws.conflictClean {
		t.Fatal("a conflicting merge read as clean")
	}
	if ws.conflictHead != mainHead {
		t.Errorf("merged head = %s, want the conflict ref's head %s", ws.conflictHead, mainHead)
	}
	if merging, _ := ws.merging(ctx); !merging {
		t.Error("no merge in progress after the pre-worker merge")
	}
	if unmerged, _ := ws.unmergedPaths(ctx); len(unmerged) != 1 || unmerged[0] != "README.md" {
		t.Errorf("unmerged = %v, want README.md left for the worker", unmerged)
	}
	if !slices.Equal(ws.conflictPaths, []string{"README.md"}) {
		t.Errorf("recorded merge conflicts = %v, want README.md for the review to name", ws.conflictPaths)
	}
	if data, _ := os.ReadFile(filepath.Join(ws.dir, "README.md")); !hasConflictMarkers(data) {
		t.Error("the conflicted file carries no markers for the worker to resolve")
	}

	// The worker resolves and stages it; the runner commits the merge.
	if err := os.WriteFile(filepath.Join(ws.dir, "README.md"), []byte("# merged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws.dir, "add", "README.md")
	if err := ws.ensurePushed(ctx); err != nil {
		t.Fatalf("commit and push the resolved merge: %v", err)
	}
	sha := remoteBranchCommit(t, remote, m.Branch)
	bare := strings.TrimPrefix(remote, "file://")
	if parents := strings.Fields(git(t, "", "--git-dir", bare, "show", "-s", "--format=%P", sha)); len(parents) != 2 {
		t.Errorf("merge commit %s has %d parents, want a two-parent merge", sha, len(parents))
	}
	if got := git(t, "", "--git-dir", bare, "show", sha+":README.md"); got != "# merged\n" {
		t.Errorf("merged README.md = %q, want the worker's resolution", got)
	}
}

// TestConflictRoundLeftoverUnmergedFails: a conflict round whose worker
// left an unmerged entry fails the job naming the file, nothing pushed.
func TestConflictRoundLeftoverUnmergedFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 41, "main", nil, map[string]string{"README.md": "# task\n"})
	pushToMain(t, remote, "README.md", "# main\n")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, conflictFixGrant(remote, m.Branch, "main", 41))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)

	err = ws.ensurePushed(ctx)
	if err == nil || !strings.Contains(err.Error(), "unfinished merge") || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("ensurePushed = %v, want an unfinished-merge refusal naming README.md", err)
	}
	if got := remoteBranchCommit(t, remote, m.Branch); got != m.ApprovedHead {
		t.Errorf("the branch moved to %s, want it left at the pre-merge head %s", got, m.ApprovedHead)
	}
}

// TestConflictRoundLeftoverMarkerFails: a conflict round whose worker
// staged a conflicted file without resolving it fails the job naming the
// file, nothing pushed.
func TestConflictRoundLeftoverMarkerFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 42, "main", nil, map[string]string{"README.md": "# task\n"})
	pushToMain(t, remote, "README.md", "# main\n")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, conflictFixGrant(remote, m.Branch, "main", 42))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)

	git(t, ws.dir, "add", "README.md") // staged with its markers still in it
	err = ws.ensurePushed(ctx)
	if err == nil || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("ensurePushed = %v, want a refusal naming README.md", err)
	}
	if got := remoteBranchCommit(t, remote, m.Branch); got != m.ApprovedHead {
		t.Errorf("the branch moved to %s, want it left at the pre-merge head %s", got, m.ApprovedHead)
	}
}

// cleanMergeRun runs a whole conflict-round jobRun whose pre-worker merge
// is clean, against a capturing client and a scripted worker that would
// leave a marker had it run. It returns the completed result and the
// markers directory the worker would have written.
func cleanMergeRun(t *testing.T, remote, branch string, task int64, check string) (WorkerResult, string) {
	t.Helper()
	markers := t.TempDir()
	workerBody := "echo ran > '" + markers + "/worker-ran'\n" +
		fakeResultScript(`{"status":"done","summary":"the worker ran","branch":"`+branch+`"}`)
	var rec bodyRecorder
	r := &jobRun{
		cfg: &Config{
			StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Clock: realClock(), HeartbeatEvery: 50 * time.Millisecond, CheckTimeout: 5 * time.Second,
			Agents:   []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1", Family: "testfam", Classes: []string{"implement"}}},
			Adapters: []adapter.Adapter{&fake.Adapter{Script: writeWorkerScript(t, workerBody)}},
		},
		client: rec.client(),
		grant: &api.JobGrant{
			JobID: task, TaskID: task, Attempt: 1, RepoURL: remote, BaseRef: "main",
			Kind: string(engine.KindFix), Branch: branch, ConflictRef: "main", CheckCmd: check,
			Agent: "fake", AgentAdapter: "fake", AgentModel: "fake-1", Mode: "fresh", LeaseID: "lease",
		},
	}
	r.execute(context.Background())
	var res WorkerResult
	found := false
	bodies := rec.bodies()
	for _, b := range bodies {
		if !strings.Contains(b, `"result"`) {
			continue
		}
		var comp struct {
			Result string `json:"result"`
		}
		if err := json.Unmarshal([]byte(b), &comp); err != nil {
			t.Fatalf("decode the completion %s: %v", b, err)
		}
		if err := json.Unmarshal([]byte(comp.Result), &res); err != nil {
			t.Fatalf("decode the result %s: %v", comp.Result, err)
		}
		found = true
	}
	if !found {
		t.Fatalf("the job never completed; bodies: %v", bodies)
	}
	if _, err := os.Stat(filepath.Join(r.cfg.StateDir, "records", "job-"+strconv.FormatInt(task, 10)+"-check.log")); err != nil {
		t.Errorf("the clean merge never ran its check: %v", err)
	}
	return res, markers
}

// TestConflictRoundCleanMergeNoWorker: a merge that leaves no unmerged
// path is committed and published with no worker run at all — the job
// goes straight to its check, and the result reports the merge commit as
// the head and the merged ref head.
func TestConflictRoundCleanMergeNoWorker(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	m := batchMember(t, remote, 50, "main", nil, map[string]string{"task.txt": "task\n"})
	pushToMain(t, remote, "main.txt", "main\n")
	mainHead := remoteBranchCommit(t, remote, "main")

	res, markers := cleanMergeRun(t, remote, m.Branch, 50, `test -f task.txt && test -f main.txt`)
	if res.Status != statusDone {
		t.Fatalf("clean merge result = %+v, want done", res)
	}
	if _, err := os.Stat(filepath.Join(markers, "worker-ran")); err == nil {
		t.Error("the clean merge ran a worker")
	}
	if res.MergedHead != mainHead {
		t.Errorf("merged_head = %s, want the conflict ref's head %s", res.MergedHead, mainHead)
	}
	if len(res.MergeConflicts) != 0 {
		t.Errorf("merge_conflicts = %v, want none for a clean merge", res.MergeConflicts)
	}
	head := remoteBranchCommit(t, remote, m.Branch)
	if res.Head != head {
		t.Errorf("result head = %s, want the pushed merge commit %s", res.Head, head)
	}
	bare := strings.TrimPrefix(remote, "file://")
	if parents := strings.Fields(git(t, "", "--git-dir", bare, "show", "-s", "--format=%P", head)); len(parents) != 2 {
		t.Errorf("merge commit %s has %d parents, want a two-parent merge", head, len(parents))
	}
	if got := git(t, "", "--git-dir", bare, "show", head+":main.txt"); got != "main\n" {
		t.Errorf("the merge lacks the target's main.txt: %q", got)
	}
}

// TestConflictRoundUnionAttribute: a file the worktree's committed
// .gitattributes marks merge=union takes both sides' additions instead of
// conflicting, so the merge is clean and runs no worker.
func TestConflictRoundUnionAttribute(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	// The seed gains a union-merged file and the attribute that marks it.
	pushFilesToMain(t, remote, map[string]string{"list.txt": "base\n", ".gitattributes": "list.txt merge=union\n"})
	m := batchMember(t, remote, 60, "main", nil, map[string]string{"list.txt": "base\ntask\n"})
	pushFilesToMain(t, remote, map[string]string{"list.txt": "base\nmain\n"})
	mainHead := remoteBranchCommit(t, remote, "main")

	res, markers := cleanMergeRun(t, remote, m.Branch, 60, `test -f list.txt`)
	if res.Status != statusDone {
		t.Fatalf("union merge result = %+v, want done (no conflict)", res)
	}
	if _, err := os.Stat(filepath.Join(markers, "worker-ran")); err == nil {
		t.Error("the union merge ran a worker")
	}
	if res.MergedHead != mainHead {
		t.Errorf("merged_head = %s, want %s", res.MergedHead, mainHead)
	}
	head := remoteBranchCommit(t, remote, m.Branch)
	bare := strings.TrimPrefix(remote, "file://")
	got := git(t, "", "--git-dir", bare, "show", head+":list.txt")
	if !strings.Contains(got, "task") || !strings.Contains(got, "main") {
		t.Errorf("union-merged list.txt = %q, want both sides' additions", got)
	}
}

// TestConflictRoundWaitingRefGoneFallsBackToTarget: a conflict ref naming
// a waiting ref the remote no longer holds — its landings were pushed —
// merges the land target instead, as a waiting base falls back to it.
func TestConflictRoundWaitingRefGoneFallsBackToTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 43, "main", nil, map[string]string{"task.txt": "task\n"})
	pushToMain(t, remote, "main.txt", "main\n")
	mainHead := remoteBranchCommit(t, remote, "main")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, conflictFixGrant(remote, m.Branch, landWaitRef("main"), 43))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)
	if ws.conflictHead != mainHead {
		t.Errorf("merged head = %s, want the land target's head %s", ws.conflictHead, mainHead)
	}
	if !ws.conflictClean {
		t.Error("the fallback merge of the target was not clean")
	}
}

// TestLandBatchConflictOnWaitingRefNamesTheRef: under the ask gate a
// member whose squash conflicts on the waiting stack reports the waiting
// ref as its conflict_ref, not the target (§7.1).
func TestLandBatchConflictOnWaitingRefNamesTheRef(t *testing.T) {
	remote := newRemote(t)
	// A landing already waits on the ref, ahead of the target.
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	if err := os.WriteFile(filepath.Join(scratch, "README.md"), []byte("# waiting\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=w", "-c", "user.email=w@brigada.invalid", "commit", "-qm", "a waiting landing")
	git(t, scratch, "push", "-q", "origin", "HEAD:"+landWaitRef("main"))
	b := batchMember(t, remote, 2, "main", nil, map[string]string{"README.md": "# b\n"})
	members := []engine.LandMember{b}
	r, dir := batchRun(t, remote, engine.GateAsk, "", members...)

	settled, errMsg, _ := batchLoop(r, dir)
	if errMsg != "" {
		t.Fatalf("the batch stopped: %s", errMsg)
	}
	wantOutcomes(t, settled, members, "2:conflict")
	if ref := settled[2].Record.ConflictRef; ref != landWaitRef("main") {
		t.Errorf("conflict_ref = %q, want the waiting ref %s", ref, landWaitRef("main"))
	}
	if files := settled[2].Record.ConflictFiles; len(files) != 1 || files[0] != "README.md" {
		t.Errorf("the conflict's files = %v, want README.md", files)
	}
}

// pushFilesToMain pushes one commit carrying files onto the remote's main
// from a scratch clone, as another engineer's landing would, and returns
// main's new head.
func pushFilesToMain(t *testing.T, remote string, files map[string]string) string {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(scratch, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-qm", "another engineer's landing")
	git(t, scratch, "push", "-q", "origin", "main")
	return remoteBranchCommit(t, remote, "main")
}

// pushToBranch commits file with content on top of branch (created from
// main when the remote lacks it) and pushes it to the remote.
func pushToBranch(t *testing.T, remote, branch, file, content string) {
	t.Helper()
	scratch := t.TempDir()
	git(t, "", "clone", "-q", "--branch", "main", remote, scratch)
	if remoteBranchCommit(t, remote, branch) != "" {
		git(t, scratch, "fetch", "-q", "origin", "refs/heads/"+branch)
		git(t, scratch, "checkout", "-q", "FETCH_HEAD")
	}
	if err := os.WriteFile(filepath.Join(scratch, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, scratch, "add", "-A")
	git(t, scratch, "-c", "user.name=other", "-c", "user.email=other@brigada.invalid", "commit", "-qm", "land on "+branch)
	git(t, scratch, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
}

// staleLandTarget publishes a brigada/ land target, lets a mirror in the
// returned state dir take its copy, then moves the remote's head with a
// change that collides with the task branch's README.md. It returns the
// state dir and the remote's new head.
func staleLandTarget(t *testing.T, remote, target string) (string, string) {
	t.Helper()
	ctx := context.Background()
	cfg := &Config{StateDir: t.TempDir()}
	pushToBranch(t, remote, target, "other.txt", "first\n")
	ws, err := prepareWorkspace(ctx, cfg, &api.JobGrant{JobID: 900, TaskID: 900, Attempt: 1, RepoURL: remote, BaseRef: "main"})
	if err != nil {
		t.Fatalf("prepare the workspace that creates the mirror: %v", err)
	}
	defer ws.remove(ctx)
	if err := ws.fetchBranch(ctx, target); err != nil {
		t.Fatal(err)
	}
	pushToBranch(t, remote, target, "README.md", "# landed\n")
	return cfg.StateDir, remoteBranchCommit(t, remote, target)
}

// TestConflictRoundMergesRemoteHeadOfBrigadaTarget: a land target under
// brigada/ that the mirror holds a stale copy of is fetched from the
// remote before the merge, so the real conflict reaches the worker
// instead of a clean merge of the old head.
func TestConflictRoundMergesRemoteHeadOfBrigadaTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 43, "main", nil, map[string]string{"README.md": "# task\n"})
	state, head := staleLandTarget(t, remote, "brigada/landed")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: state}, conflictFixGrant(remote, m.Branch, "brigada/landed", 43))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)
	if ws.conflictClean {
		t.Fatal("the round merged a stale head and read as clean")
	}
	if ws.conflictHead != head {
		t.Errorf("merged head = %s, want the remote's head %s", ws.conflictHead, head)
	}
	if !slices.Equal(ws.conflictPaths, []string{"README.md"}) {
		t.Errorf("conflict paths = %v, want README.md left for the worker", ws.conflictPaths)
	}
}

// TestConflictRoundGoneWaitingRefMergesRemoteHeadOfBrigadaTarget: the
// fallback to the land target after the waiting ref is gone reads the
// remote's head of a brigada/ target too.
func TestConflictRoundGoneWaitingRefMergesRemoteHeadOfBrigadaTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 44, "main", nil, map[string]string{"README.md": "# task\n"})
	state, head := staleLandTarget(t, remote, "brigada/landed")

	ws, err := prepareWorkspace(ctx, &Config{StateDir: state}, conflictFixGrant(remote, m.Branch, landWaitRef("brigada/landed"), 44))
	if err != nil {
		t.Fatalf("prepare the conflict round's workspace: %v", err)
	}
	defer ws.remove(ctx)
	if ws.conflictClean || ws.conflictHead != head {
		t.Fatalf("clean = %v, merged head = %s, want a conflict on the remote's head %s", ws.conflictClean, ws.conflictHead, head)
	}
	if !slices.Equal(ws.conflictPaths, []string{"README.md"}) {
		t.Errorf("conflict paths = %v, want README.md left for the worker", ws.conflictPaths)
	}
}
