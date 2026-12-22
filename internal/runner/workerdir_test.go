package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// TestTaskJobPromptNamesItsOwnDirectory: every task job that is not a
// review is told the directory it runs in, absolute even under a relative
// state directory, so a session that began elsewhere does its work here.
func TestTaskJobPromptNamesItsOwnDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	remote := newRemote(t)
	published := batchMember(t, remote, 60, "main", nil, map[string]string{"README.md": "# task\n"})
	conflicting := batchMember(t, remote, 61, "main", nil, map[string]string{"README.md": "# other\n"})
	pushToMain(t, remote, "README.md", "# main\n")
	cfg := &Config{StateDir: "state"}

	work := func(job, task int64) *api.JobGrant {
		return &api.JobGrant{JobID: job, TaskID: task, Attempt: 1, Kind: string(engine.KindWork), RepoURL: remote, BaseRef: "main"}
	}
	fix := conflictFixGrant(remote, published.Branch, "", 60)
	answer := conflictFixGrant(remote, published.Branch, "", 60)
	answer.Mode, answer.ResumeSessionID = string(engine.ModeSession), "hs-1"
	retry := work(62, 62)
	retry.SessionGen = 1

	for _, tc := range []struct {
		name   string
		grant  *api.JobGrant
		review bool
	}{
		{name: "first work job", grant: work(63, 63)},
		{name: "fix round", grant: fix},
		{name: "job with an answer", grant: answer},
		{name: "conflict round", grant: conflictFixGrant(remote, conflicting.Branch, "main", 61)},
		{name: "retry or restart", grant: retry},
		{name: "review", review: true, grant: &api.JobGrant{
			JobID: 64, TaskID: 60, Attempt: 1, Kind: string(engine.KindReview), RepoURL: remote,
			BaseRef: "main", ReviewBranch: published.Branch,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.grant.Prompt = "the prompt\n"
			ws, err := prepareWorkspace(ctx, cfg, tc.grant)
			if err != nil {
				t.Fatalf("prepare the workspace: %v", err)
			}
			defer ws.remove(ctx)
			if tc.review {
				if strings.Contains(tc.grant.Prompt, "directory is") {
					t.Errorf("a review's prompt carries a directory note: %q", tc.grant.Prompt)
				}
				return
			}
			dir, err := filepath.Abs(worktreeDir(cfg.StateDir, tc.grant))
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf("This job's directory is %q. Do the work there", dir); !strings.Contains(tc.grant.Prompt, want) {
				t.Errorf("prompt = %q, want it to say %q", tc.grant.Prompt, want)
			}
		})
	}
}
