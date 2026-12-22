package runner

import (
	"context"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// missingDefaultBranch asks the remote, after a fetch or a look-up that
// involved the default branch failed, whether it holds no
// refs/heads/<defaultBranch>. Only a clean answer without the branch
// counts; a remote that cannot be asked returns nil, keeping today's
// error and retry. A healthy run never calls it.
func missingDefaultBranch(ctx context.Context, repoURL, defaultBranch string, runGit func(context.Context, ...string) ([]byte, error)) error {
	if defaultBranch == "" {
		return nil
	}
	out, err := runGit(ctx, "ls-remote", "--heads", "origin", "refs/heads/"+defaultBranch)
	if err != nil || strings.TrimSpace(string(out)) != "" {
		return nil
	}
	return &engine.MissingDefaultBranchError{RepoURL: repoURL, Branch: defaultBranch}
}
