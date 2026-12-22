package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// RemoteBranchTimeout bounds one lookup on a remote.
const RemoteBranchTimeout = 20 * time.Second

// lookupWaitDelay bounds the wait, past git's end or kill, for a process
// git left behind (an ssh program at a prompt) to close git's output.
const lookupWaitDelay = time.Second

// RemoteBranch is what asking a remote for its default branch came to.
// Exactly one of three answers holds: Branch is set (HEAD names it);
// Branch is empty and Err is nil (the remote answered but HEAD names no
// branch: no commits, a detached HEAD); or Err is set (the remote could
// not be asked, and Err says why, with no credential of the URL in it).
type RemoteBranch struct {
	Branch string
	Err    error
}

// LookupRemoteBranch asks the remote itself, `git ls-remote --symref
// <remote> HEAD`, which branch its HEAD names. The clone's remote-tracking
// HEAD is never read: it can be out of date. The user's own ssh command,
// core.sshCommand included, is used; neither git nor ssh prompts for a
// credential, and the lookup gives up after RemoteBranchTimeout. lsRemote
// holds the rules in full.
func LookupRemoteBranch(ctx context.Context, dir, remote string) RemoteBranch {
	out, err := lsRemote(ctx, dir, remote, "--symref", remote, "HEAD")
	if err != nil {
		return RemoteBranch{Err: err}
	}
	return RemoteBranch{Branch: ParseSymrefHead(out)}
}

// LookupRemoteHasBranch asks the remote itself whether it has the branch,
// for `brigada init` to check a project's recorded default branch before
// correcting it. True: the remote has it. False with no error: the remote
// answered and has no such branch (a remote with no commits included). An
// error: the remote could not be asked. lsRemote holds the rules of the
// lookup.
func LookupRemoteHasBranch(ctx context.Context, dir, remote, branch string) (bool, error) {
	ref := "refs/heads/" + branch
	out, err := lsRemote(ctx, dir, remote, "--heads", remote, ref)
	if err != nil {
		return false, err
	}
	// ls-remote matches its pattern against the end of a ref name.
	for _, l := range strings.Split(out, "\n") {
		if _, name, ok := strings.Cut(l, "\t"); ok && name == ref {
			return true, nil
		}
	}
	return false, nil
}

// lsRemote runs `git ls-remote` with args and returns its output. Git
// never prompts for a credential itself; the ssh command is the user's
// own (lookupSSHEnv), and only ssh is told not to prompt. The call gives
// up after RemoteBranchTimeout (or when ctx ends), also while an ssh
// program is still running. dir, when not empty, is where git runs, so a
// command inside a clone gets that clone's own git configuration. An
// error carries no credential of remote's URL.
func lsRemote(ctx context.Context, dir, remote string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, RemoteBranchTimeout)
	defer cancel()
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true")
	env = lookupSSHEnv(ctx, dir, env)
	stdout, stderr, err := runLookupGit(ctx, dir, env, append([]string{"ls-remote"}, args...)...)
	if err != nil {
		why := strings.TrimSpace(stderr)
		if ctx.Err() != nil {
			why = fmt.Sprintf("no answer within %s", RemoteBranchTimeout)
		} else if why == "" {
			why = err.Error()
		}
		return "", errors.New(scrubRemote(why, remote))
	}
	return stdout, nil
}

// runLookupGit runs one git command of a lookup, bounded by ctx and
// lookupWaitDelay.
func runLookupGit(ctx context.Context, dir string, env []string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = lookupWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	// Git itself succeeded and only a process it left behind held a
	// pipe: its answer is complete.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return stdout.String(), stderr.String(), err
}

// lookupSSHEnv returns env with the ssh command of a lookup, chosen in
// git's order: GIT_SSH_COMMAND, core.sshCommand as git reads it in dir,
// GIT_SSH, ssh. An empty value counts as not set, and an empty variable
// is dropped: git would take it as the command. A command that runs ssh
// gets BatchMode, so it never asks on a terminal; any other program stays
// as the user wrote it. Where GIT_SSH decides, git gets no
// GIT_SSH_COMMAND.
func lookupSSHEnv(ctx context.Context, dir string, env []string) []string {
	var out []string
	var command, gitSSH string
	for _, kv := range env {
		switch k, v, _ := strings.Cut(kv, "="); k {
		case "GIT_SSH_COMMAND":
			command = v
		case "GIT_SSH":
			gitSSH = v
			if v != "" {
				out = append(out, kv)
			}
		default:
			out = append(out, kv)
		}
	}
	if command == "" {
		// A value that can't be read counts as not set: the lookup
		// itself then reports what is wrong.
		if v, _, err := runLookupGit(ctx, dir, out, "config", "--get", "core.sshCommand"); err == nil {
			command = strings.TrimSuffix(v, "\n")
		}
	}
	if command == "" {
		if gitSSH != "" {
			return out
		}
		command = "ssh"
	}
	if runsSSH(command) {
		command += " -o BatchMode=yes"
	}
	return append(out, "GIT_SSH_COMMAND="+command)
}

// runsSSH reports whether the program of a shell command is ssh: its first
// word is `ssh` or a path that ends in `/ssh`. A first word that takes a
// shell to read (quotes, escapes, expansions, operators) is not.
func runsSSH(command string) bool {
	words := strings.Fields(command)
	if len(words) == 0 || strings.ContainsAny(words[0], "\"'\\`$;&|<>()") {
		return false
	}
	return words[0] == "ssh" || strings.HasSuffix(words[0], "/ssh")
}

// ParseSymrefHead reads the branch HEAD names off the output of `git
// ls-remote --symref <remote> HEAD`; empty when it names none.
func ParseSymrefHead(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(l, "ref: refs/heads/"); ok {
			if b, _, _ := strings.Cut(rest, "\t"); b != "" {
				return b
			}
		}
	}
	return ""
}

// scrubRemote replaces the URL in git's words with its redacted form, and
// any password or token of the URL wherever else it shows.
func scrubRemote(msg, remote string) string {
	shown := RedactRepoURL(remote)
	msg = strings.ReplaceAll(msg, remote, shown)
	if i := strings.Index(remote, "://"); i >= 0 {
		rest := remote[i+3:]
		if at := strings.LastIndex(rest, "@"); at > 0 {
			cred := rest[:at]
			if _, pw, ok := strings.Cut(cred, ":"); ok && pw != "" {
				msg = strings.ReplaceAll(msg, pw, "***")
			} else if cred != "" && !strings.Contains(shown, cred) {
				msg = strings.ReplaceAll(msg, cred, "***")
			}
		}
	}
	return msg
}

// GuessedBranchWords is the one wording for a default branch that could
// not be found out: main is recorded, as a guess, and why; the user
// reruns `brigada init` once the remote can answer. why is the lookup's
// reason, or empty when the remote answered but names no branch.
func GuessedBranchWords(repoURL string, answer RemoteBranch) string {
	reason := "its HEAD names no branch (a repository with no commits, or a detached HEAD)"
	if answer.Err != nil {
		reason = "the remote could not be asked: " + answer.Err.Error()
	}
	return fmt.Sprintf("%s: recorded %s as the default branch; this is a guess: %s; once the remote can answer, rerun `brigada init` to correct it",
		RedactRepoURL(repoURL), setupDefaultBranch, reason)
}

type defaultBranchKey struct{}

// WithDefaultBranch returns a context that carries the default branch a
// call that creates a project records; the engine ignores it for a
// project that exists. Empty means setupDefaultBranch.
func WithDefaultBranch(ctx context.Context, branch string) context.Context {
	return context.WithValue(ctx, defaultBranchKey{}, branch)
}

// createBranch is the default branch a project this call may create
// records: the one WithDefaultBranch carries, a name git takes, else
// setupDefaultBranch. A name git would refuse wraps invalid.
func createBranch(ctx context.Context, invalid error) (string, error) {
	b, _ := ctx.Value(defaultBranchKey{}).(string)
	if b == "" {
		return setupDefaultBranch, nil
	}
	if !validBranchName(b) {
		return "", fmt.Errorf("%w: default branch %q is not a branch name git takes", invalid, b)
	}
	return b, nil
}
