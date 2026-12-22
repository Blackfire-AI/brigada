package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// TestStandaloneReviewFailsWithoutItsLandTarget covers a standalone
// review whose land target the remote does not hold: it fails, naming
// the target and the repository, with no review against the default
// branch — also when the runner's mirror still holds the target.
func TestStandaloneReviewFailsWithoutItsLandTarget(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"staging", "brigada/landed"} {
		for _, stale := range []bool{false, true} {
			name := target
			if stale {
				name += "/stale mirror"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				remote := newRemote(t)
				path := strings.TrimPrefix(remote, "file://")
				git(t, path, "branch", "topic", "main")
				cfg := &Config{StateDir: t.TempDir()}
				grant := &api.JobGrant{
					JobID: 1, Attempt: 1, Kind: string(engine.KindReview), RepoURL: remote,
					BaseRef: target, DefaultBranch: "main", ReviewBranch: "topic",
				}
				if stale {
					// A first review leaves the target in the mirror.
					git(t, path, "branch", target, "main")
					ws, err := prepareWorkspace(ctx, cfg, grant)
					if err != nil {
						t.Fatalf("prepare with the target present: %v", err)
					}
					ws.remove(ctx)
					git(t, path, "branch", "-D", target)
				}
				ws, err := prepareWorkspace(ctx, cfg, grant)
				if err == nil {
					ws.remove(ctx)
					t.Fatal("the review was prepared without its land target")
				}
				var missing *missingLandTargetError
				if !errors.As(err, &missing) {
					t.Fatalf("error = %v, want the missing land target's", err)
				}
				for _, want := range []string{`"` + target + `"`, remote, "land_target", "brigada review"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %q, want it to name %s", err, want)
					}
				}
			})
		}
	}
}

// TestStandaloneReviewUsesItsBase: a land target the remote holds is
// the diff's base, and so is the default branch when it is the base.
func TestStandaloneReviewUsesItsBase(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"main", "staging", "brigada/landed"} {
		t.Run(base, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			remote := newRemote(t)
			dir := t.TempDir()
			git(t, dir, "clone", remote, "c")
			c := filepath.Join(dir, "c")
			commit := func(file string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(c, file), []byte(file+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				git(t, c, "add", "-A")
				git(t, c, "-c", "user.name=t", "-c", "user.email=t@brigada.invalid", "commit", "-m", file)
			}
			commit("onbase.txt")
			git(t, c, "push", "origin", "HEAD:refs/heads/"+base)
			commit("ontopic.txt")
			git(t, c, "push", "origin", "HEAD:refs/heads/topic")

			ws, err := prepareWorkspace(ctx, &Config{StateDir: t.TempDir()}, &api.JobGrant{
				JobID: 1, Attempt: 1, Kind: string(engine.KindReview), RepoURL: remote,
				BaseRef: base, DefaultBranch: "main", ReviewBranch: "topic",
			})
			if err != nil {
				t.Fatalf("prepare the review on %s: %v", base, err)
			}
			defer ws.remove(ctx)
			b, err := os.ReadFile(filepath.Join(ws.dir, prompt.ReviewDiffFile))
			if err != nil {
				t.Fatal(err)
			}
			if d := string(b); !strings.Contains(d, "ontopic.txt") || strings.Contains(d, "onbase.txt") {
				t.Errorf("diff against %s holds the wrong files:\n%s", base, d)
			}
		})
	}
}

// TestMissingLandTargetKeepsFallbackForOtherJobs: only a review with no
// task is held to its base.
func TestMissingLandTargetKeepsFallbackForOtherJobs(t *testing.T) {
	t.Parallel()
	for _, grant := range []api.JobGrant{
		{Kind: string(engine.KindWork), TaskID: 1},
		{Kind: string(engine.KindReview), TaskID: 1},
		{Kind: string(engine.KindForeman)},
		{Kind: string(engine.KindPlanReview)},
	} {
		grant.BaseRef, grant.DefaultBranch = "staging", "main"
		if strictReviewBase(&grant) {
			t.Errorf("%s of task %d is held to its base", grant.Kind, grant.TaskID)
		}
	}
}

func TestMissingLandTargetErrorIsBoundedAndRedacted(t *testing.T) {
	t.Parallel()
	msg := (&missingLandTargetError{
		repoURL: "https://alice:s3cret@example.invalid/" + strings.Repeat("group/", 100) + "repo.git?token=abc",
		branch:  "staging/" + strings.Repeat("ветка-", 100) + "end",
	}).Error()
	if len(msg) >= 500 || !utf8.ValidString(msg) {
		t.Errorf("message of %d bytes, valid UTF-8 %t; want under 500 and valid: %q", len(msg), utf8.ValidString(msg), msg)
	}
	for _, secret := range []string{"s3cret", "token=abc"} {
		if strings.Contains(msg, secret) {
			t.Errorf("message carries %q: %q", secret, msg)
		}
	}
	for _, want := range []string{`"staging/`, `end"`, "example.invalid", "repo.git", "change or clear `land_target`", "then run `brigada review` again"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message = %q, want it to hold %q", msg, want)
		}
	}
}

// TestRunnerStandaloneReviewMissingLandTarget runs the failure through
// the engine: the job completes as an infrastructure error, the message
// is the review_verdict event's reason, and the reviewer is not charged.
func TestRunnerStandaloneReviewMissingLandTarget(t *testing.T) {
	t.Parallel()
	remote := newRemote(t)
	git(t, strings.TrimPrefix(remote, "file://"), "branch", "topic", "main")
	e := newTestEnv(t, engine.Config{})
	e.seedProject(remote)
	e.setProjectSettings(`{"land_target":"brigada/landed"}`)
	markerDir(t)
	p := e.startReviewRunner(t, "topic", reviewScript(reviewApproveResult))
	defer p.stop(t)

	res, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key: "review:topic", ProjectID: e.project, Kind: engine.KindReview,
		Mode: engine.ModeFresh, Prompt: "review topic", Branch: "topic",
	})
	if err != nil || res.Answer != engine.AnsCreated {
		t.Fatalf("submit review: %+v, %v", res, err)
	}
	failed := e.waitJob(res.JobID, func(j *engine.JobInfo) bool { return j.Status == "failed" })
	want := (&missingLandTargetError{repoURL: remote, branch: "brigada/landed"}).Error()
	if got := e.errorResult(failed); got != want {
		t.Errorf("failure = %q, want %q", got, want)
	}
	if kind := e.strOf("SELECT error_kind FROM jobs WHERE id = ?", res.JobID); kind != engine.ErrorKindInfra {
		t.Errorf("the job's error kind = %q, want %q", kind, engine.ErrorKindInfra)
	}
	payload := e.strOf("SELECT payload FROM events WHERE kind = 'review_verdict' AND job_id = ?", res.JobID)
	var ev struct{ Status, Reason string }
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		t.Fatalf("event payload %s: %v", payload, err)
	}
	if ev.Status != "no_verdict" || ev.Reason != want {
		t.Errorf("review_verdict = %s, want no_verdict with the reason %q", payload, want)
	}
	// Neither the reliability record nor the health was charged.
	agent := e.int64Of("SELECT COALESCE(agent_id, 0) FROM jobs WHERE id = ?", res.JobID)
	if agent == 0 {
		t.Fatal("the review job recorded no agent")
	}
	if n := e.int64Of("SELECT COUNT(*) FROM outcomes WHERE agent_id = ?", agent); n != 0 {
		t.Errorf("the reviewer's outcome records = %d, want none", n)
	}
	if health := e.strOf("SELECT health FROM agents WHERE id = ?", agent); health != "ready" {
		t.Errorf("reviewer health = %q, want ready", health)
	}
	e.assertNoWorktrees()
}
