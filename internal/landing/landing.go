// Package landing is the git side of landing an approved task (§7.1),
// shared by `brigada land` and a runner's land job: the squash commit
// message, the task's own diff base...branch, applying that diff as one
// commit, and the conflicts that stop it. Functions take a repository
// directory and plain values, run git via os/exec, and return typed
// results and errors; none of it knows the user's working tree, the
// engine or the CLI.
package landing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Result is what Squash did.
type Result struct {
	SHA     string // the new commit's short sha; "" when Empty
	Empty   bool   // the patch changed nothing: no commit was made
	MsgPath string // the prepared message file; removed on success, left on a stop
}

// Conflict is a patch that did not apply cleanly three-way (§7.1):
// Files are the unmerged paths, Err is git's own words. The tree is
// left as git left it; nothing is resolved.
type Conflict struct {
	Files []string
	Err   error
}

func (c *Conflict) Error() string {
	if len(c.Files) > 0 {
		return fmt.Sprintf("does not apply cleanly: %s", strings.Join(c.Files, ", "))
	}
	return c.Err.Error()
}

func (c *Conflict) Unwrap() error { return c.Err }

// Diff is the task's own diff (§7.1): `git diff --binary base...branch`
// for its recorded base, so a task whose base was its dependency's
// branch diffs only its own work.
func Diff(ctx context.Context, dir, base, branch string, stderr io.Writer) ([]byte, error) {
	var out bytes.Buffer
	if err := run(ctx, dir, &out, stderr, "--no-pager", "diff", "--binary", base+"..."+branch); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// TreeDiff is the tree diff of branch against base (§7.1):
// `git diff --binary base branch`, no merge-base — the patch that,
// applied onto base's own tree, reproduces the branch's tree exactly.
// The landing's choice for a branch whose recorded base is a dependency
// that has already landed: its work is on the base the squash lands on,
// and the branch — still descending from the dependency's old lineage —
// diffs against that base directly, so the patch holds the task's own
// changes alone instead of every change the base made since the stale
// merge-base.
func TreeDiff(ctx context.Context, dir, base, branch string, stderr io.Writer) ([]byte, error) {
	var out bytes.Buffer
	if err := run(ctx, dir, &out, stderr, "--no-pager", "diff", "--binary", base, branch); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Squash applies patch three-way to dir's index and tree and commits it
// as one commit with msg, on whatever branch is checked out. The
// message is written to a file inside .git and committed with -F, never
// a shell string (§7.1). A patch that changes nothing makes no commit
// and reports Empty. A patch that does not apply cleanly returns a
// *Conflict, names the unmerged files and leaves the message file and
// the tree as they are, for the caller's user to resolve; a commit
// git or a hook rejects returns the error and leaves the message file
// too.
func Squash(ctx context.Context, dir string, id int64, msg string, patch []byte, stderr io.Writer) (Result, error) {
	var res Result
	if len(patch) == 0 {
		res.Empty = true
		return res, nil
	}
	gitDir, err := text(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return res, err
	}
	path := filepath.Join(strings.TrimSpace(gitDir), fmt.Sprintf("BRIGADA_LAND_MSG_%d", id))
	if err := os.WriteFile(path, []byte(msg), 0o600); err != nil {
		return res, fmt.Errorf("write the commit message: %w", err)
	}
	res.MsgPath = path
	if err := apply3way(ctx, dir, patch); err != nil {
		return res, &Conflict{Files: unmergedFiles(ctx, dir), Err: err}
	}
	if succeeds(ctx, dir, "diff", "--cached", "--quiet") {
		os.Remove(path)
		res.Empty = true
		return res, nil
	}
	if err := run(ctx, dir, nil, stderr, "commit", "--quiet", "-F", path); err != nil {
		return res, fmt.Errorf("commit: %w", err)
	}
	sha, _ := text(ctx, dir, "rev-parse", "--short", "HEAD")
	res.SHA = strings.TrimSpace(sha)
	os.Remove(path)
	return res, nil
}

// Landed reports whether a commit in the checked-out branch's history
// carries Brigada-Task: <id> (§7.1): how a landed dependency is
// recognized.
func Landed(ctx context.Context, dir string, id int64) (bool, error) {
	out, err := text(ctx, dir, "log", "-n1", "--format=%H", "-E",
		fmt.Sprintf("--grep=^Brigada-Task: %d$", id), "HEAD")
	if err != nil {
		// An unborn branch has no history to carry a trailer.
		if !succeeds(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD") {
			return false, nil
		}
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// LandedBranchHead is the head the branch of task id's landing had when
// it landed, read from the Brigada-Branch trailer of its squash commit
// on the checked-out history (§7.1, §13.2): the recorded tip of a
// dependency's branch that was pruned after it landed, which a
// dependent's landing diffs from while its branch still stacks on it.
// "" when no commit on the history carries the task's trailer or the
// trailer names no head.
func LandedBranchHead(ctx context.Context, dir string, id int64) (string, error) {
	out, err := text(ctx, dir, "log", "-n1", "--format=%(trailers:key=Brigada-Branch,valueonly)", "-E",
		fmt.Sprintf("--grep=^Brigada-Task: %d$", id), "HEAD")
	if err != nil {
		// An unborn branch has no history to carry a trailer.
		if !succeeds(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD") {
			return "", nil
		}
		return "", err
	}
	trailer := strings.TrimSpace(out)
	at := strings.LastIndexByte(trailer, '@')
	if at < 0 || at+1 == len(trailer) {
		return "", nil
	}
	return trailer[at+1:], nil
}

// LandedTip is the recorded tip a branch continues from (§7.1): of the
// landings on onto's history that branch's own history lacks — the
// commits of branch..onto carrying a Brigada-Task trailer — the newest
// whose Brigada-Branch trailer names a head that is an ancestor of
// branch, and that head. A task that continued another task's branch while
// its recorded base is the land target holds the other task's changes
// in its history, and the other task's squash holds them on onto: diffed
// or merged from the tip, the branch carries its own changes alone. ""
// when no such landing names a head the branch descends from.
func LandedTip(ctx context.Context, dir, onto, branch string) (string, error) {
	out, err := text(ctx, dir, "log", "--format=%(trailers:key=Brigada-Branch,valueonly)%x00",
		"-E", "--grep=^Brigada-Task: [0-9]+$", branch+".."+onto)
	if err != nil {
		return "", err
	}
	for _, rec := range strings.Split(out, "\x00") {
		trailer := strings.TrimSpace(rec)
		at := strings.LastIndexByte(trailer, '@')
		if at < 0 || at+1 == len(trailer) {
			continue
		}
		sha, err := text(ctx, dir, "rev-parse", "--verify", "--quiet", trailer[at+1:]+"^{commit}")
		if err != nil {
			continue // a head this clone never fetched is no ancestor of branch
		}
		sha = strings.TrimSpace(sha)
		if succeeds(ctx, dir, "merge-base", "--is-ancestor", sha, branch) {
			return sha, nil
		}
	}
	return "", nil
}

// LandedInHistory is the landing of task id that branch's own history
// holds as well as onto's (§7.1): the newest commit with Brigada-Task: id
// whose Brigada-Branch trailer names name and a head that is an ancestor
// of branch, and which is itself an ancestor of both branch and onto. A
// branch that merged the land target after its dependency landed holds
// that landing; the merge-base of onto and the branch then lies at or
// above it, so the three-dot diff from onto carries the task's own change
// alone. Every commit with the number is looked at, for a rebuilt store
// can reuse numbers: one naming another branch, or a head the branch does
// not descend from, is not the landing. A landing the branch holds only
// through a waiting ref whose commits were dropped and made again is not
// on onto's history and is not taken. "" when there is none.
func LandedInHistory(ctx context.Context, dir string, id int64, name, branch, onto string) (string, error) {
	all, err := LandedCommits(ctx, dir, onto)
	if err != nil {
		return "", err
	}
	for _, c := range all[id] {
		if c.Branch != name || c.Head == "" {
			continue
		}
		head, err := text(ctx, dir, "rev-parse", "--verify", "--quiet", c.Head+"^{commit}")
		if err != nil {
			continue // a head this clone never fetched is no ancestor of branch
		}
		if succeeds(ctx, dir, "merge-base", "--is-ancestor", strings.TrimSpace(head), branch) &&
			succeeds(ctx, dir, "merge-base", "--is-ancestor", c.SHA, branch) {
			return c.SHA, nil
		}
	}
	return "", nil
}

// Candidate is one commit carrying a task's Brigada-Task trailer (§7.1):
// its full sha, and the branch and head its Brigada-Branch trailer names
// in Message's `branch@head` form, split at the last '@' as
// LandedBranchHead does. Branch and Head are "" when the commit carries
// no Brigada-Branch trailer or the trailer names no head.
type Candidate struct {
	SHA    string
	Branch string
	Head   string
}

// LandedCommits maps each task id a commit in ref's history carries as a
// Brigada-Task trailer to every commit carrying it, newest first (§7.1):
// how the engine recognizes tasks landed outside the land job — a hand
// squash, or a brigada land in the user's clone — and, when a store
// rebuild reused the id over a history full of the previous store's
// trailers, picks the candidate that is the task's own work. Each
// candidate carries its commit's Brigada-Branch trailer. It is Landed's
// match run once for every task at once: the same -E grep over
// Brigada-Task, the values read from git's own trailer format, so the two
// stay one rule. A ref with no history maps nothing.
func LandedCommits(ctx context.Context, dir, ref string) (map[int64][]Candidate, error) {
	out, err := text(ctx, dir, "log",
		"--format=%H%x00%(trailers:key=Brigada-Task,valueonly)%x00%(trailers:key=Brigada-Branch,valueonly)%x01",
		"-E", "--grep=^Brigada-Task: [0-9]+$", ref)
	if err != nil {
		// An unborn branch has no history to carry a trailer.
		if !succeeds(ctx, dir, "rev-parse", "--verify", "--quiet", ref) {
			return nil, nil
		}
		return nil, err
	}
	landed := map[int64][]Candidate{}
	for _, rec := range strings.Split(out, "\x01") {
		sha, rest, ok := strings.Cut(rec, "\x00")
		if !ok {
			continue
		}
		val, branchVal, _ := strings.Cut(rest, "\x00")
		id, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		c := Candidate{SHA: strings.TrimSpace(sha)}
		trailer := strings.TrimSpace(branchVal)
		if at := strings.LastIndexByte(trailer, '@'); at >= 0 && at+1 < len(trailer) {
			c.Branch = trailer[:at]
			c.Head = trailer[at+1:]
		}
		// git log walks the history newest first, so the slice keeps that
		// order: the first candidate for an id is its newest commit.
		landed[id] = append(landed[id], c)
	}
	return landed, nil
}

// SyncCandidate is one commit carrying a sync merge's Brigada-Sync
// trailer (§7.1): its full sha, and the default branch and head the
// trailer names in its `default@head` form, split at the last '@' as
// LandedBranchHead does. Default and Head are "" when the commit carries
// no such trailer or the trailer names no head.
type SyncCandidate struct {
	SHA     string
	Default string
	Head    string
}

// SyncCommits lists the commits in ref's history that carry a
// Brigada-Sync trailer, newest first (§7.1): how the engine recognizes a
// sync merge the user pushed to the target by hand under gate_push never.
// Each candidate carries its commit's default branch and head, split at
// the last '@'. A ref with no history lists nothing.
func SyncCommits(ctx context.Context, dir, ref string) ([]SyncCandidate, error) {
	out, err := text(ctx, dir, "log",
		"--format=%H%x00%(trailers:key=Brigada-Sync,valueonly)%x01",
		"-E", "--grep=^Brigada-Sync: ", ref)
	if err != nil {
		// An unborn branch has no history to carry a trailer.
		if !succeeds(ctx, dir, "rev-parse", "--verify", "--quiet", ref) {
			return nil, nil
		}
		return nil, err
	}
	var syncs []SyncCandidate
	for _, rec := range strings.Split(out, "\x01") {
		sha, val, ok := strings.Cut(rec, "\x00")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		at := strings.LastIndexByte(val, '@')
		if at <= 0 || at+1 == len(val) {
			continue
		}
		syncs = append(syncs, SyncCandidate{
			SHA:     strings.TrimSpace(sha),
			Default: val[:at],
			Head:    val[at+1:],
		})
	}
	return syncs, nil
}

// apply3way applies a patch three-way to the index and the tree.
func apply3way(ctx context.Context, dir string, patch []byte) error {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "apply", "--3way", "--index", "-")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Stdin = bytes.NewReader(patch)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// unmergedFiles names the unmerged paths; none can be named when git
// itself cannot be asked.
func unmergedFiles(ctx context.Context, dir string) []string {
	out, err := text(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			files = append(files, l)
		}
	}
	return files
}

// text runs git in dir and returns its stdout.
func text(ctx context.Context, dir string, args ...string) (string, error) {
	var out bytes.Buffer
	if err := run(ctx, dir, &out, io.Discard, args...); err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out.String(), nil
}

// run runs git in dir with the given output sinks; a nil stdout
// discards it. A failure carries git's own words; on success git's
// stderr is forwarded to stderr when it is not nil.
func run(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if stdout != nil {
		cmd.Stdout = stdout
	}
	err := cmd.Run()
	if err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	if errb.Len() > 0 && stderr != nil {
		stderr.Write(errb.Bytes())
	}
	return nil
}

// succeeds reports whether git exits 0.
func succeeds(ctx context.Context, dir string, args ...string) bool {
	return exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Run() == nil
}
