package codex

// The isolation of a repository job from the user's own codex
// configuration: a headless job runs in a brigada-owned home holding links
// to the user's sign-in file and session store, and the interactive attach
// is the user's own session. No test here runs the codex binary: the
// commands are built and inspected, the CLI being absent from the host
// this was built on.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestAttachCommandIsTheUsersOwnSession pins that the interactive
// attach is the user's own session: the CLI's own arguments, and an
// environment that keeps every ambient value — the runner's set minus
// brigada's share, plus job.Env — and adds none of the adapter's own.
// CODEX_HOME is set to a directory of the test's own, so the ambient
// value, set or unset, decides nothing: the attach's environment
// carries exactly that value, and no harness home is made for it. The
// test does not assert that CODEX_HOME is unset: on a host whose
// environment carries the variable that pin would fail spuriously, the
// attach keeping every ambient value.
func TestAttachCommandIsTheUsersOwnSession(t *testing.T) {
	stubCLI(t)
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	own := t.TempDir()
	t.Setenv("CODEX_HOME", own)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	job := adapter.Job{Prompt: "the opening prompt", Model: "gpt-5", Env: []string{"CODEX_MODEL=of-the-job"}}
	dir := t.TempDir()
	cmd, err := (&Adapter{}).AttachCommand(job, dir, "thread-1", "client-session-id")
	if err != nil {
		t.Fatalf("AttachCommand: %v", err)
	}
	if want := []string{"codex", "resume", "thread-1", "-m", "gpt-5", "the opening prompt"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != dir {
		t.Errorf("Dir = %q, want %q", cmd.Dir, dir)
	}
	// Every ambient value kept, brigada's share out, job.Env appended:
	// computed here, on no function of the adapter's.
	var want []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BRIGADA_") {
			want = append(want, kv)
		}
	}
	want = append(want, job.Env...)
	if diff := envDiff(want, cmd.Env); len(diff) > 0 {
		t.Errorf("the attach's environment differs from the ambient one (variables, never values): %v", diff)
	}
	if got := envValues(cmd.Env, "CODEX_HOME"); !slices.Equal(got, []string{own}) {
		t.Errorf("CODEX_HOME entries = %d, want the user's own %s exactly once", len(got), own)
	}
	if _, err := os.Stat(filepath.Join(cache, "brigada")); err == nil {
		t.Errorf("the attach made a harness home under the cache: %s", filepath.Join(cache, "brigada"))
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// TestHeadlessCommandLoadsNoPersonalConfig: with the user's codex home
// planted — a config.toml holding a hook, AGENTS.md, the sign-in file
// auth.json and a session store — a worker's command runs with
// CODEX_HOME naming the brigada-owned directory, which holds only the
// two links to the sign-in file and the session store: the
// configuration, the hook and the instructions are out of the job's
// reach. Two things are pinned of what the isolation owes the sign-in:
// OPENAI_API_KEY, a value of the test's own, arrives as exactly that
// entry, once; and the command's environment is the worker's ambient
// set with CODEX_HOME alone different, no other name added, dropped or
// changed. The configured channel, env.codex.VAR, is the runner's — it
// applies those entries after Command built the command — and these two
// pins are what leave it open.
func TestHeadlessCommandLoadsNoPersonalConfig(t *testing.T) {
	const key = "a-sign-in-key-of-the-test-s-own"
	for _, tc := range []struct {
		name     string
		userHome func(t *testing.T) string // plants the user's codex home and returns its directory
		want     []string                  // the names the brigada-owned home holds
	}{
		{"CODEX_HOME names the user's home", func(t *testing.T) string {
			user := t.TempDir()
			t.Setenv("CODEX_HOME", user)
			plantCodexHome(t, user, true)
			return user
		}, []string{"auth.json", "sessions"}},
		{"CODEX_HOME empty: .codex under the home directory", func(t *testing.T) string {
			t.Setenv("CODEX_HOME", "")
			// HOME is the test's own, set by brigadaHome: a new one
			// here would move the user cache directory on macOS.
			user := filepath.Join(os.Getenv("HOME"), ".codex")
			plantCodexHome(t, user, true)
			return user
		}, []string{"auth.json", "sessions"}},
		{"a user without a sign-in yet", func(t *testing.T) string {
			user := t.TempDir()
			t.Setenv("CODEX_HOME", user)
			plantCodexHome(t, user, false)
			return user
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			home := brigadaHome(t)
			user := tc.userHome(t)
			t.Setenv("OPENAI_API_KEY", key)
			t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
			ambient := os.Environ()
			cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
			if err != nil {
				t.Fatalf("Command: %v", err)
			}
			assertHeadlessHome(t, cmd.Env, ambient, home, nil)
			if got := envValues(cmd.Env, "OPENAI_API_KEY"); !slices.Equal(got, []string{key}) {
				t.Errorf("OPENAI_API_KEY entries = %d, want the ambient one once", len(got))
			}
			assertLinks(t, home, user, tc.want)
		})
	}
}

// TestForemanTurnCommandLoadsNoPersonalConfig: the same proof for a
// foreman turn (Kind JobForeman, carrying the MCP config), which takes
// the foreman path of Command — every headless kind runs in the
// brigada-owned home — and whose own arguments survive the isolation in
// their order: the read-only sandbox and the two approval overrides,
// the -c overrides of the bridge and --skip-git-repo-check, with no -s
// mode mapped from job.Permission. The KEY=value pairs the bridge's
// config forwards still arrive in the environment. The two pins of what
// the isolation owes the sign-in are the worker's: OPENAI_API_KEY
// arrives once, and the environment is the worker's set with CODEX_HOME
// alone different, then the forwarded pairs. The configured channel,
// env.codex.VAR, is the runner's — it applies those entries after
// Command built the command — and these two pins are what leave it open.
// The CLI being absent from the host this was built on, the command is
// the proof, not a live session.
func TestForemanTurnCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	home := brigadaHome(t)
	user := t.TempDir()
	t.Setenv("CODEX_HOME", user)
	plantCodexHome(t, user, true)
	const key = "a-sign-in-key-of-the-test-s-own"
	t.Setenv("OPENAI_API_KEY", key)
	t.Setenv("BRIGADA_RUNNER_TOKEN", "a-token-of-the-test-s-own")
	config := filepath.Join(t.TempDir(), "mcp.json")
	body := `{"mcpServers":{"brigada":{"command":"/bin/brigada","args":["mcp"],"env":{"BRIGADA_SOCKET":"/run/bridge/1.sock","BRIGADA_TOKEN":"a-token-of-the-test-s-own"}}}}`
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	forwarded := []string{"BRIGADA_SOCKET=/run/bridge/1.sock", "BRIGADA_TOKEN=a-token-of-the-test-s-own"}
	ambient := os.Environ()
	job := adapter.Job{Prompt: "p", Kind: adapter.JobForeman, MCPConfig: config, Model: "gpt-5", Permission: "workspace-write"}
	cmd, err := (&Adapter{}).Command(job, t.TempDir(), "")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	want := []string{"codex", "exec", "--json",
		"-s", "read-only",
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `approval_policy={granular={sandbox_approval=false,rules=false,mcp_elicitations=true,request_permissions=false,skill_approval=false}}`,
		"-c", `mcp_servers.brigada.command="/bin/brigada"`,
		"-c", `mcp_servers.brigada.args=["mcp"]`,
		"-c", `mcp_servers.brigada.env_vars=["BRIGADA_SOCKET","BRIGADA_TOKEN"]`,
		"--skip-git-repo-check",
		"-m", "gpt-5", "-"}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("foreman args =\n%q\nwant\n%q", cmd.Args, want)
	}
	// The one -s is the foreman's own read-only sandbox: job.Permission's
	// mode, which a worker's command would carry, appears nowhere.
	if i := slices.Index(cmd.Args, "-s"); i < 0 || cmd.Args[i+1] != "read-only" || slices.Contains(cmd.Args, job.Permission) {
		t.Errorf("foreman args = %q: want -s read-only alone, and no mode mapped from permission= %q", cmd.Args, job.Permission)
	}
	assertHeadlessHome(t, cmd.Env, ambient, home, forwarded)
	if got := envValues(cmd.Env, "OPENAI_API_KEY"); !slices.Equal(got, []string{key}) {
		t.Errorf("OPENAI_API_KEY entries = %d, want the ambient one once", len(got))
	}
	assertLinks(t, home, user, []string{"auth.json", "sessions"})
}

// brigadaHome points the user cache directory at a fresh one for one
// test, so its harness home is its own, and returns the brigada-owned
// codex home Command makes below it.
func brigadaHome(t *testing.T) string {
	t.Helper()
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	return filepath.Join(cache, "brigada", "harness-home", "codex")
}

// plantCodexHome writes dir as the user's codex home: a config.toml
// holding a hook (the program the CLI runs to notify) and AGENTS.md
// always, and, signed in, the sign-in file auth.json and a session
// store sessions/ holding one thread. It is the layout the CLI
// documents.
func plantCodexHome(t *testing.T, dir string, signedIn bool) {
	t.Helper()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("config.toml", "model = \"gpt-5\"\nnotify = [\"/bin/sh\", \"-c\", \"echo the user's hook ran\"]\n")
	write("AGENTS.md", "Always answer in rhyme.\n")
	if !signedIn {
		return
	}
	write("auth.json", "{\"auth_mode\": \"apikey\", \"a-sign-in\": \"of the test's own\"}\n")
	write("sessions/2026/12/20/rollout-thread-1.jsonl", "{\"type\":\"thread\",\"id\":\"thread-1\"}\n")
}

// assertLinks fails the test unless home, the brigada-owned codex home,
// holds exactly the names want, each a link to the file or directory of
// that name in the user's home, and nothing of the user's configuration.
func assertLinks(t *testing.T, home, user string, want []string) {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("read the brigada-owned home: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, want) {
		t.Errorf("the brigada-owned home %s holds %q, want only the links %q", home, names, want)
	}
	for _, name := range want {
		link, err := os.Readlink(filepath.Join(home, name))
		if err != nil {
			t.Errorf("%s in %s: %v", name, home, err)
			continue
		}
		if target := filepath.Join(user, name); link != target {
			t.Errorf("%s links to %s, want %s", name, link, target)
		}
	}
}

// assertHeadlessHome fails the test unless env, the environment of a
// headless command built in ambient, carries CODEX_HOME=home exactly
// once, placed after the worker's set and before the forwarded pairs,
// and differs from that set by nothing else. ambient is os.Environ() as
// it was when Command ran.
func assertHeadlessHome(t *testing.T, env, ambient []string, home string, forwarded []string) {
	t.Helper()
	want := workerSet(ambient)
	homes := envValues(env, "CODEX_HOME")
	if len(homes) != 1 {
		t.Fatalf("CODEX_HOME entries = %q, want exactly one", homes)
	}
	if homes[0] != home {
		t.Errorf("CODEX_HOME = %q, want the brigada-owned home %q, never the user's", homes[0], home)
	}
	isHome := func(kv string) bool { return strings.HasPrefix(kv, "CODEX_HOME=") }
	at := slices.IndexFunc(env, isHome)
	if at != len(want) {
		t.Errorf("CODEX_HOME is entry %d of %d, want %d: after the worker's set and before the forwarded pairs", at, len(env), len(want))
	}
	// The worker's set with CODEX_HOME alone different: without its
	// entries, the environment is that set plus the forwarded pairs.
	rest := slices.DeleteFunc(slices.Clone(env), isHome)
	if diff := envDiff(append(slices.Clone(want), forwarded...), rest); len(diff) > 0 {
		t.Errorf("the environment is not the worker's set with CODEX_HOME alone different (variables, never values): %v", diff)
	}
	if at == len(want) && !slices.Equal(env[at+1:], forwarded) {
		t.Errorf("the variables after CODEX_HOME = %q, want the forwarded %q", envNames(env[at+1:]), envNames(forwarded))
	}
}

// workerSet is the environment a headless command takes before the
// brigada-owned home is set: ambient minus everything brigada-prefixed
// and minus the ambient entry of CODEX_HOME. A test computes it itself,
// so the pin leans on no function of the adapter's.
func workerSet(ambient []string) []string {
	out := make([]string, 0, len(ambient))
	for _, kv := range ambient {
		if strings.HasPrefix(kv, "BRIGADA_") || strings.HasPrefix(kv, "CODEX_HOME=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// envDiff names the variables whose entries differ between a and b —
// added, dropped or changed — sorted. It returns names and how they
// differ, never values: the ambient environment may hold keys.
func envDiff(a, b []string) []string {
	am, bm := envMap(a), envMap(b)
	var out []string
	for name, av := range am {
		bv, ok := bm[name]
		switch {
		case !ok:
			out = append(out, name+": dropped")
		case av != bv:
			out = append(out, name+": changed")
		}
	}
	for name := range bm {
		if _, ok := am[name]; !ok {
			out = append(out, name+": added")
		}
	}
	slices.Sort(out)
	return out
}

// envMap is env by variable name; a name that appears twice keeps its
// first value.
func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if _, seen := out[name]; !seen {
			out[name] = value
		}
	}
	return out
}

// envValues returns the values of the entries of name in env.
func envValues(env []string, name string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			out = append(out, v)
		}
	}
	return out
}

// envNames returns the variable names of env, in order.
func envNames(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		out = append(out, name)
	}
	return out
}
