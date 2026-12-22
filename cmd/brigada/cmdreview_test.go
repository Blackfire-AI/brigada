package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

type stubReview struct {
	repo, branch string
	res          engine.ReviewBranchResult
	err          error
}

func (s *stubReview) ReviewBranch(_ context.Context, repo, branch, _ string) (engine.ReviewBranchResult, error) {
	s.repo, s.branch = repo, branch
	return s.res, s.err
}

// TestReviewSubmitsAndPrintsTheJobID: the command prints the job id,
// the branch it diffs against — the land target the engine names, for a
// review it queued and for one already queued or running — and an
// engine's error.
func TestReviewSubmitsAndPrintsTheJobID(t *testing.T) {
	stub := &stubReview{res: engine.ReviewBranchResult{Answer: engine.AnsCreated, JobID: 42, BaseRef: "brigada/landed"}}
	var out, errb bytes.Buffer
	if code := printReview(context.Background(), stub, "https://example.invalid/r.git", "feature/x", &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if stub.repo != "https://example.invalid/r.git" || stub.branch != "feature/x" {
		t.Errorf("client called with %q %q", stub.repo, stub.branch)
	}
	if got := out.String(); !strings.Contains(got, "review job 42 queued for feature/x against brigada/landed\n") {
		t.Errorf("stdout = %q, want the job id and the base", got)
	}

	out.Reset()
	stub.res = engine.ReviewBranchResult{Answer: engine.AnsPending, JobID: 41, BaseRef: "brigada/landed"}
	if code := printReview(context.Background(), stub, "", "feature/x", &out, &errb); code != 0 || !strings.Contains(out.String(), "review job 41 already queued or running for feature/x against brigada/landed\n") {
		t.Errorf("pending: exit %d, stdout %q", code, out.String())
	}

	// An engine older than the answer's base names none: the id alone.
	out.Reset()
	stub.res = engine.ReviewBranchResult{Answer: engine.AnsCreated, JobID: 40}
	if code := printReview(context.Background(), stub, "", "feature/x", &out, &errb); code != 0 || !strings.Contains(out.String(), "review job 40 queued for feature/x\n") {
		t.Errorf("no base: exit %d, stdout %q", code, out.String())
	}

	stub.res, stub.err = engine.ReviewBranchResult{BaseRef: "main"}, errors.New("no eligible reviewer")
	if code := printReview(context.Background(), stub, "", "feature/x", &out, &errb); code != 1 || !strings.Contains(errb.String(), "no eligible reviewer") {
		t.Errorf("error: exit %d, stderr %q", code, errb.String())
	}
}

func TestReviewUsage(t *testing.T) {
	for _, args := range [][]string{{"review"}, {"review", "feature/x"}, {"review", "--branch", "x", "extra"}} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "usage: brigada review --branch") {
			t.Errorf("%v: exit %d, want 2; stderr %q", args, code, errb.String())
		}
	}
	var out, errb bytes.Buffer
	run(context.Background(), []string{"help"}, &out, &errb)
	if !strings.Contains(out.String(), "review --branch") {
		t.Error("usage does not list the review command")
	}
}
