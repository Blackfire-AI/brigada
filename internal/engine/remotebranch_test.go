package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

func TestLookupRemoteBranch(t *testing.T) {
	t.Parallel()
	detached := testsupport.NewBareRepo(t, "main", "main")
	testsupport.DetachBareHead(t, detached, "main")
	cases := []struct {
		name    string
		remote  string
		want    string
		failed  bool
		noReply bool
	}{
		{name: "only master", remote: testsupport.NewBareRepo(t, "master", "master"), want: "master"},
		{name: "main present but HEAD on develop", remote: testsupport.NewBareRepo(t, "develop", "main", "develop"), want: "develop"},
		{name: "HEAD on main", remote: testsupport.NewBareRepo(t, "main", "main"), want: "main"},
		{name: "no commits", remote: testsupport.NewBareRepo(t, "main")},
		{name: "detached HEAD", remote: detached},
		{name: "unreachable", remote: t.TempDir() + "/missing.git", failed: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := LookupRemoteBranch(context.Background(), "", c.remote)
			if c.failed != (got.Err != nil) || got.Branch != c.want {
				t.Fatalf("LookupRemoteBranch = %+v, want branch %q, failed %v", got, c.want, c.failed)
			}
		})
	}
}

// A clone's own origin/HEAD can be out of date; the remote's word wins.
func TestLookupRemoteBranchIgnoresStaleOriginHead(t *testing.T) {
	t.Parallel()
	bare := testsupport.NewBareRepo(t, "main", "main", "develop")
	clone := t.TempDir() + "/clone"
	if out, err := exec.Command("git", "clone", "-q", bare, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", bare, "symbolic-ref", "HEAD", "refs/heads/develop").CombinedOutput(); err != nil {
		t.Fatalf("move HEAD: %v\n%s", err, out)
	}
	got := LookupRemoteBranch(context.Background(), clone, "origin")
	if got.Err != nil || got.Branch != "develop" {
		t.Fatalf("LookupRemoteBranch in a clone = %+v, want develop", got)
	}
}

func TestLookupRemoteBranchLeaksNoPassword(t *testing.T) {
	t.Parallel()
	const pw = "s3cr3tpassw0rd"
	for _, remote := range []string{
		"http://someone:" + pw + "@127.0.0.1:1/x.git",
		"ssh://someone:" + pw + "@127.0.0.1:1/x.git",
	} {
		got := LookupRemoteBranch(context.Background(), "", remote)
		if got.Err == nil {
			t.Fatalf("%s: lookup succeeded", RedactRepoURL(remote))
		}
		if strings.Contains(got.Err.Error(), pw) {
			t.Fatalf("the reason leaks the password: %v", got.Err)
		}
		if w := GuessedBranchWords(remote, got); strings.Contains(w, pw) || !strings.Contains(w, "main") || !strings.Contains(w, "brigada init") {
			t.Fatalf("words = %q", w)
		}
	}
}

// Every call that can create a project records the branch it is given,
// main without one, and leaves an existing project's alone; a name git
// refuses creates nothing. The skills and role-file cases are the
// import's own steps, which create the project when a repo has none.
func TestCreatingCallsRecordDefaultBranch(t *testing.T) {
	t.Parallel()
	skills := []Skill{{Name: "s1", Description: "d", Text: "text"}}
	calls := map[string]func(ctx context.Context, e *env, repo string) error{
		"foreman": func(ctx context.Context, e *env, repo string) error {
			_, err := e.eng.SetProjectForemanEffort(ctx, repo, "claude", "sonnet", "")
			return err
		},
		"settings": func(ctx context.Context, e *env, repo string) error {
			_, err := e.eng.SetProjectSettings(ctx, repo, map[string]string{SettingInstructions: "hi"})
			return err
		},
		"wake budget": func(ctx context.Context, e *env, repo string) error {
			_, err := e.eng.SetWakeBudget(ctx, repo, 5)
			return err
		},
		"import": func(ctx context.Context, e *env, repo string) error {
			canon, _ := Canonicalize(repo)
			_, err := e.eng.ImportProject(ctx, repo, []byte("schema: 1\nrepo: "+canon+"\n"), nil, nil, nil, true)
			return err
		},
		"import with a role": func(ctx context.Context, e *env, repo string) error {
			canon, _ := Canonicalize(repo)
			_, err := e.eng.ImportProject(ctx, repo, []byte("schema: 1\nrepo: "+canon+"\n"), nil, map[string]string{RoleReviewer: "r"}, nil, true)
			return err
		},
		"skills": func(ctx context.Context, e *env, repo string) error {
			return e.importSkillsStep(ctx, repo, skills)
		},
		"role instruction": func(ctx context.Context, e *env, repo string) error {
			_, err := e.eng.SetRoleInstruction(ctx, repo, RoleReviewer, "text")
			return err
		},
		"role file": func(ctx context.Context, e *env, repo string) error {
			_, err := e.importRoleStep(ctx, repo, RoleReviewer, "text")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			branchOf := func(repo string) string {
				canon, _ := Canonicalize(repo)
				return e.str("SELECT COALESCE((SELECT default_branch FROM projects WHERE repo_url = ?), '')", canon)
			}
			const withField = "https://example.invalid/with.git"
			if err := call(WithDefaultBranch(e.ctx, "master"), e, withField); err != nil {
				t.Fatalf("with the field: %v", err)
			}
			if got := branchOf(withField); got != "master" {
				t.Errorf("with the field: branch %q, want master", got)
			}
			const without = "https://example.invalid/without.git"
			if err := call(e.ctx, e, without); err != nil {
				t.Fatalf("without the field: %v", err)
			}
			if got := branchOf(without); got != "main" {
				t.Errorf("without the field: branch %q, want main", got)
			}
			if err := call(WithDefaultBranch(e.ctx, "develop"), e, withField); err != nil {
				t.Fatalf("on an existing project: %v", err)
			}
			if got := branchOf(withField); got != "master" {
				t.Errorf("an existing project's branch became %q, want master kept", got)
			}
			const refused = "https://example.invalid/refused.git"
			if err := call(WithDefaultBranch(e.ctx, "bad name~"), e, refused); err == nil {
				t.Errorf("a refused branch name was accepted")
			}
			if got := branchOf(refused); got != "" {
				t.Errorf("a refused name left a project with branch %q", got)
			}
		})
	}
}

func TestRecoverPlansAsksTheRemoteForTheBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	bare := testsupport.NewBareRepo(t, "master", "master")
	missing := t.TempDir() + "/missing.git"
	_, warns, err := e.eng.RecoverPlans(e.ctx, []string{bare, missing})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	branchOf := func(repo string) string {
		canon, _ := Canonicalize(repo)
		return e.str("SELECT default_branch FROM projects WHERE repo_url = ?", canon)
	}
	if got := branchOf(bare); got != "master" {
		t.Errorf("recovered repo's branch = %q, want master", got)
	}
	if got := branchOf(missing); got != "main" {
		t.Errorf("unreachable repo's branch = %q, want main", got)
	}
	guesses := 0
	for _, w := range warns {
		if strings.Contains(w, "this is a guess") {
			guesses++
			if strings.Contains(w, bare) {
				t.Errorf("the guess warning names the wrong repo: %s", w)
			}
		}
	}
	if guesses != 1 {
		t.Errorf("guess warnings = %d, want 1: %v", guesses, warns)
	}
}

// isolateGit gives the test a git configuration of its own, global and
// system, and none of the host's ssh choices.
func isolateGit(t *testing.T) {
	t.Helper()
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, k := range []string{"GIT_SSH_COMMAND", "GIT_SSH", "GIT_SSH_VARIANT", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE"} {
		t.Setenv(k, "") // Setenv restores the host's value afterwards
		os.Unsetenv(k)
	}
}

// standInSSH writes a script that stands in for ssh. It answers git's
// `-G` question about its kind and then runs body.
func standInSSH(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stand-in")
	script := "#!/bin/sh\nfor a; do [ \"$a\" = -G ] && exit 0; done\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// killAtEnd kills, when the test ends, the processes whose ids a stand-in
// script wrote to pidFile.
func killAtEnd(t *testing.T, pidFile string) {
	t.Helper()
	t.Cleanup(func() {
		out, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		for _, f := range strings.Fields(string(out)) {
			if pid, err := strconv.Atoi(f); err == nil {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})
}

// sshClone makes a clone whose own core.sshCommand is command and whose
// origin is an ssh URL of a host that does not exist.
func sshClone(t *testing.T, command string) string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "clone")
	for _, args := range [][]string{
		{"init", "-q", clone},
		{"-C", clone, "remote", "add", "origin", "ssh://git@host.invalid/repo.git"},
		{"-C", clone, "config", "core.sshCommand", command},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return clone
}

func TestLookupRemoteBranchUsesCoreSSHCommand(t *testing.T) {
	isolateGit(t)
	bare := testsupport.NewBareRepo(t, "master", "master")
	clone := sshClone(t, standInSSH(t, "exec git upload-pack '"+bare+"'"))
	got := LookupRemoteBranch(context.Background(), clone, "origin")
	if got.Err != nil || got.Branch != "master" {
		t.Fatalf("LookupRemoteBranch = %+v, want master", got)
	}
}

// The ssh program outlives the git that started it and holds its output;
// the lookup must not wait for it. The bound is far above the deadline
// and far below the script's sleep, so only that wait trips it.
func TestLookupRemoteBranchReturnsWhileSSHStillRuns(t *testing.T) {
	isolateGit(t)
	pids := filepath.Join(t.TempDir(), "pids")
	killAtEnd(t, pids)
	t.Setenv("GIT_SSH_COMMAND", standInSSH(t, "echo $$ >>'"+pids+"'\nexec sleep 60"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	got := LookupRemoteBranch(ctx, "", "ssh://git@host.invalid/repo.git")
	if got.Err == nil || !strings.Contains(got.Err.Error(), "no answer within") {
		t.Fatalf("LookupRemoteBranch = %+v, want no answer", got)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("the lookup waited %s for the ssh program", took)
	}
}

// The ssh program outlives the deadline for the other lookup too.
func TestLookupRemoteHasBranchReturnsWhileSSHStillRuns(t *testing.T) {
	isolateGit(t)
	pids := filepath.Join(t.TempDir(), "pids")
	killAtEnd(t, pids)
	t.Setenv("GIT_SSH_COMMAND", standInSSH(t, "echo $$ >>'"+pids+"'\nexec sleep 60"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	has, err := LookupRemoteHasBranch(ctx, "", "ssh://git@host.invalid/repo.git", "main")
	if has || err == nil || !strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("LookupRemoteHasBranch = %v, %v, want no answer", has, err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("the lookup waited %s for the ssh program", took)
	}
}

// Git succeeded and only a process it left behind holds its output: the
// answer is good.
func TestLookupRemoteBranchKeepsAnswerWhenAProcessLingers(t *testing.T) {
	isolateGit(t)
	bare := testsupport.NewBareRepo(t, "master", "master")
	pids := filepath.Join(t.TempDir(), "pids")
	killAtEnd(t, pids)
	clone := sshClone(t, standInSSH(t, "sleep 60 </dev/null >/dev/null &\necho $! >>'"+pids+"'\nexec git upload-pack '"+bare+"'"))
	got := LookupRemoteBranch(context.Background(), clone, "origin")
	if got.Err != nil || got.Branch != "master" {
		t.Fatalf("LookupRemoteBranch = %+v, want master", got)
	}
}

func TestLookupRemoteHasBranch(t *testing.T) {
	isolateGit(t)
	const pw = "s3cr3tpassw0rd"
	there := testsupport.NewBareRepo(t, "main", "main", "release/1.0")
	cases := []struct {
		name   string
		remote string
		branch string
		want   bool
		failed bool
	}{
		{name: "there", remote: there, branch: "main", want: true},
		{name: "there, with a slash", remote: there, branch: "release/1.0", want: true},
		{name: "not there", remote: there, branch: "develop"},
		{name: "only the end of a name", remote: there, branch: "1.0"},
		{name: "only a name ending in the full ref", remote: testsupport.NewBareRepo(t, "x/refs/heads/main", "x/refs/heads/main"), branch: "main"},
		{name: "no commits", remote: testsupport.NewBareRepo(t, "main"), branch: "main"},
		{name: "unreachable", remote: "http://someone:" + pw + "@127.0.0.1:1/x.git", branch: "main", failed: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := LookupRemoteHasBranch(context.Background(), "", c.remote, c.branch)
			if got != c.want || c.failed != (err != nil) {
				t.Fatalf("LookupRemoteHasBranch = %v, %v, want %v, failed %v", got, err, c.want, c.failed)
			}
			if err != nil && strings.Contains(err.Error(), pw) {
				t.Fatalf("the reason leaks the password: %v", err)
			}
		})
	}
}

func TestLookupRemoteHasBranchUsesCoreSSHCommand(t *testing.T) {
	isolateGit(t)
	bare := testsupport.NewBareRepo(t, "master", "master")
	clone := sshClone(t, standInSSH(t, "exec git upload-pack '"+bare+"'"))
	for branch, want := range map[string]bool{"master": true, "main": false} {
		got, err := LookupRemoteHasBranch(context.Background(), clone, "origin", branch)
		if err != nil || got != want {
			t.Errorf("LookupRemoteHasBranch(%s) = %v, %v, want %v", branch, got, err, want)
		}
	}
}

func TestLookupSSHEnv(t *testing.T) {
	const unset = "(unset)"
	cases := []struct {
		name    string
		command string // GIT_SSH_COMMAND
		config  string // core.sshCommand
		gitSSH  string // GIT_SSH
		want    string // the GIT_SSH_COMMAND git gets
	}{
		{name: "the variable wins over the setting", command: "ssh -i /a", config: "ssh -i /b", gitSSH: "/opt/plink", want: "ssh -i /a -o BatchMode=yes"},
		{name: "the setting", command: unset, config: "ssh -i /home/u/key", gitSSH: "/opt/plink", want: "ssh -i /home/u/key -o BatchMode=yes"},
		{name: "a path to ssh", command: unset, config: "/usr/local/bin/ssh -i /b", gitSSH: unset, want: "/usr/local/bin/ssh -i /b -o BatchMode=yes"},
		{name: "another program in the setting", command: unset, config: "plink -batch", gitSSH: unset, want: "plink -batch"},
		{name: "another program in the variable", command: "/opt/wrap-ssh -v", gitSSH: unset, want: "/opt/wrap-ssh -v"},
		{name: "a quoted first word", command: unset, config: `"/opt/my tools/ssh" -v`, gitSSH: unset, want: `"/opt/my tools/ssh" -v`},
		{name: "GIT_SSH alone", command: unset, gitSSH: "/opt/plink", want: unset},
		{name: "GIT_SSH and an empty variable", command: "", gitSSH: "/usr/bin/ssh", want: unset},
		{name: "an empty variable beside the setting", command: "", config: "ssh -i /b", gitSSH: unset, want: "ssh -i /b -o BatchMode=yes"},
		{name: "empty values", command: "", gitSSH: "", want: "ssh -o BatchMode=yes"},
		{name: "nothing set", command: unset, gitSSH: unset, want: "ssh -o BatchMode=yes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateGit(t)
			for k, v := range map[string]string{"GIT_SSH_COMMAND": c.command, "GIT_SSH": c.gitSSH} {
				if v != unset {
					t.Setenv(k, v)
				}
			}
			if c.config != "" {
				if out, err := exec.Command("git", "config", "--global", "core.sshCommand", c.config).CombinedOutput(); err != nil {
					t.Fatalf("set core.sshCommand: %v\n%s", err, out)
				}
			}
			got := unset
			for _, kv := range lookupSSHEnv(context.Background(), t.TempDir(), os.Environ()) {
				k, v, _ := strings.Cut(kv, "=")
				switch {
				case k == "GIT_SSH_COMMAND":
					got = v
				case k == "GIT_SSH" && v == "":
					t.Errorf("an empty GIT_SSH reaches git")
				}
			}
			if got != c.want {
				t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, c.want)
			}
		})
	}
}
