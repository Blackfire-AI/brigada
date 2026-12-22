package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The conflict ref and the answer job on the runner side: a retried
// conflict round still merges the ref it was resolving against, and an
// answer job runs its worker even when the merge turned clean between the
// question and the answer.

// TestConflictRoundInfraRetryKeepsMergeInProgress: the first try fails on
// the network (the remote unreachable, an infra error); the retry carries
// the same conflict ref, and its worktree has the merge in progress.
func TestConflictRoundInfraRetryKeepsMergeInProgress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remote := newRemote(t)
	m := batchMember(t, remote, 70, "main", nil, map[string]string{"README.md": "# task\n"})
	pushToMain(t, remote, "README.md", "# main\n")
	cfg := &Config{StateDir: t.TempDir()}
	grant := conflictFixGrant(remote, m.Branch, "main", 70)

	// The first try: the remote is unreachable, so the clone fails as an
	// infrastructure (network) error.
	bare := strings.TrimPrefix(remote, "file://")
	away := bare + ".away"
	if err := os.Rename(bare, away); err != nil {
		t.Fatal(err)
	}
	_, err := prepareWorkspace(ctx, cfg, grant)
	if rerr := os.Rename(away, bare); rerr != nil {
		t.Fatal(rerr)
	}
	var infra *infraError
	if !errors.As(err, &infra) {
		t.Fatalf("first try err = %v, want an infra (network) failure", err)
	}

	// The retry carries the same conflict ref: its worktree has the merge
	// in progress, the conflicts left for the worker.
	ws, err := prepareWorkspace(ctx, cfg, grant)
	if err != nil {
		t.Fatalf("prepare the retry's workspace: %v", err)
	}
	defer ws.remove(ctx)
	if ws.conflictClean {
		t.Fatal("the retry's merge read as clean")
	}
	if merging, _ := ws.merging(ctx); !merging {
		t.Error("no merge in progress in the retry's worktree")
	}
	if !slices.Equal(ws.conflictPaths, []string{"README.md"}) {
		t.Errorf("retry conflict paths = %v, want README.md left for the worker", ws.conflictPaths)
	}
}

// answerMergeRun runs a whole answer jobRun (IsAnswer, a conflict ref)
// against a capturing client and a scripted worker that records the prompt
// it received and leaves a marker proving it ran. It returns the completed
// result, the markers directory and the prompt the worker was given.
func answerMergeRun(t *testing.T, remote, branch string, task int64, check, workerBody string) (WorkerResult, string, string) {
	t.Helper()
	markers := t.TempDir()
	body := "cat > '" + markers + "/prompt'\n" +
		"echo ran > '" + markers + "/worker-ran'\n" + workerBody
	var rec bodyRecorder
	r := &jobRun{
		cfg: &Config{
			StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Clock: realClock(), HeartbeatEvery: 50 * time.Millisecond, CheckTimeout: 5 * time.Second,
			Agents:   []api.Agent{{Adapter: "fake", Harness: "fake", Model: "fake-1", Family: "testfam", Classes: []string{"implement"}}},
			Adapters: []adapter.Adapter{&fake.Adapter{Script: writeWorkerScript(t, body)}},
		},
		client: rec.client(),
		grant: &api.JobGrant{
			JobID: task, TaskID: task, Attempt: 1, RepoURL: remote, BaseRef: "main",
			Kind: string(engine.KindFix), Branch: branch, ConflictRef: "main", CheckCmd: check,
			IsAnswer: true,
			Agent:    "fake", AgentAdapter: "fake", AgentModel: "fake-1", Mode: "fresh", LeaseID: "lease",
		},
	}
	r.execute(context.Background())
	var res WorkerResult
	found := false
	for _, b := range rec.bodies() {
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
		t.Fatalf("the job never completed; bodies: %v", rec.bodies())
	}
	prompt, err := os.ReadFile(filepath.Join(markers, "prompt"))
	if err != nil {
		t.Fatalf("the worker never received its prompt: %v", err)
	}
	return res, markers, string(prompt)
}

// TestAnswerConflictMergeInProgressRunsWorker: a question asked in a
// conflict round, then answered — the answer's merge still conflicts, the
// worker runs, the merge is in progress in its worktree, and its prompt says
// so.
func TestAnswerConflictMergeInProgressRunsWorker(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	m := batchMember(t, remote, 71, "main", nil, map[string]string{"README.md": "# task\n"})
	pushToMain(t, remote, "README.md", "# main\n")
	resolve := "printf '# merged\\n' > README.md\ngit add README.md\n" +
		fakeResultScript(`{"status":"done","summary":"resolved and answered","branch":"`+m.Branch+`"}`)
	res, markers, prompt := answerMergeRun(t, remote, m.Branch, 71, `test -f README.md`, resolve)
	if res.Status != statusDone {
		t.Fatalf("answer result = %+v, want done", res)
	}
	if _, err := os.Stat(filepath.Join(markers, "worker-ran")); err != nil {
		t.Error("the answer's worker did not run")
	}
	if !strings.Contains(prompt, "that merge is in progress") {
		t.Errorf("the answer prompt lacks the in-progress merge note:\n%s", prompt)
	}
	if res.MergedHead == "" {
		t.Error("the result names no merged head")
	}
	head := remoteBranchCommit(t, remote, m.Branch)
	bare := strings.TrimPrefix(remote, "file://")
	if parents := strings.Fields(git(t, "", "--git-dir", bare, "show", "-s", "--format=%P", head)); len(parents) != 2 {
		t.Errorf("the answer's merge commit %s has %d parents, want the in-progress merge committed as two", head, len(parents))
	}
}

// TestAnswerCleanMergeStillRunsWorker: a question asked in a conflict round,
// the target moves so the merge is clean, then the answer — the worker still
// runs and receives the answer, and its prompt does not claim a merge is in
// progress when it is already committed.
func TestAnswerCleanMergeStillRunsWorker(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	m := batchMember(t, remote, 72, "main", nil, map[string]string{"task.txt": "task\n"})
	pushToMain(t, remote, "main.txt", "main\n")
	body := fakeResultScript(`{"status":"done","summary":"the answer reached the worker","branch":"` + m.Branch + `"}`)
	res, markers, prompt := answerMergeRun(t, remote, m.Branch, 72, `test -f task.txt && test -f main.txt`, body)
	if res.Status != statusDone {
		t.Fatalf("answer result = %+v, want done", res)
	}
	if _, err := os.Stat(filepath.Join(markers, "worker-ran")); err != nil {
		t.Error("the clean merge skipped the answer's worker")
	}
	if strings.Contains(prompt, "that merge is in progress") {
		t.Errorf("the clean answer prompt claims a merge in progress:\n%s", prompt)
	}
	if !strings.Contains(prompt, "already committed") {
		t.Errorf("the clean answer prompt does not say the merge is committed:\n%s", prompt)
	}
	if res.MergedHead == "" {
		t.Error("the result names no merged head")
	}
}
