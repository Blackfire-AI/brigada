package testsupport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// NewBareRepo makes a local bare repository whose HEAD names head
// (`git init --bare -b head`), seeded by one push of one commit to each
// of branches. With no branches the repository has no commits. It
// returns the repository's path, removed with the test.
func NewBareRepo(t testing.TB, head string, branches ...string) string {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "bare.git")
	gitIn(t, root, "init", "--bare", "-q", "-b", head, bare)
	if len(branches) == 0 {
		return bare
	}
	work := filepath.Join(root, "work")
	gitIn(t, root, "init", "-q", "-b", branches[0], work)
	if err := os.WriteFile(filepath.Join(work, "f"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "f")
	gitIn(t, work, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "seed")
	args := []string{"push", "-q", bare}
	for _, b := range branches {
		args = append(args, "HEAD:refs/heads/"+b)
	}
	gitIn(t, work, args...)
	return bare
}

// DetachBareHead points a bare repository's HEAD at a commit, so HEAD
// names no branch.
func DetachBareHead(t testing.TB, bare, branch string) {
	t.Helper()
	sha := strings.TrimSpace(gitIn(t, bare, "rev-parse", "refs/heads/"+branch))
	gitIn(t, bare, "update-ref", "--no-deref", "HEAD", sha)
}

func gitIn(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
