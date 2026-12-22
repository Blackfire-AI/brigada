package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestScrubWorkerEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/home/worker", "TOKEN_VAR=x", "BRIGADA_KEEP=1"}

	// Variables GitEnv names are gone; everything else survives in order.
	got := scrubWorkerEnv(slices.Clone(base), []string{"TOKEN_VAR=y"})
	if want := []string{"PATH=/usr/bin", "HOME=/home/worker", "BRIGADA_KEEP=1"}; !slices.Equal(got, want) {
		t.Errorf("scrubWorkerEnv = %v, want %v", got, want)
	}

	// Nothing named leaves a clean environment untouched.
	if got := scrubWorkerEnv(base, nil); !slices.Equal(got, base) {
		t.Errorf("scrubWorkerEnv with no drops = %v, want %v", got, base)
	}

	// A nil env means inherit the process's; the scrub still applies,
	// so an inherited credential cannot slip through either.
	t.Setenv("BRIGADA_TEST_SCRUB_ME", "hush")
	got = scrubWorkerEnv(nil, []string{"BRIGADA_TEST_SCRUB_ME=hush"})
	if slices.Contains(got, "BRIGADA_TEST_SCRUB_ME=hush") {
		t.Error("an inherited credential variable survived the scrub")
	}
	if !slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
		t.Error("the scrub wiped the whole environment")
	}

	// Entries without '=' are not variable names and are ignored.
	if got := scrubWorkerEnv(base, []string{"NOT_AN_ASSIGNMENT"}); !slices.Equal(got, base) {
		t.Errorf("a malformed drop entry changed the environment: %v", got)
	}
}

// fakeCredentialEnv sets one value for each family of ambient credential
// and returns their names. The values are built at run time and are not
// real.
func fakeCredentialEnv(t *testing.T) []string {
	t.Helper()
	fake := "fake-" + strings.Repeat("x", 6)
	names := []string{
		"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "GIT_ASKPASS", "NPM_TOKEN",
		"AWS_" + "SECRET_ACCESS_KEY", "AWS_" + "SESSION_TOKEN", "AZURE_CLIENT_SECRET",
		"GOOGLE_APPLICATION_CREDENTIALS", "GIT_CONFIG_VALUE_0",
	}
	for _, n := range names {
		t.Setenv(n, fake)
	}
	return names
}

// TestScrubWorkerEnvDropsAmbientCredentials: with no GitEnv at all — the
// production configuration — the user's forge, cloud and registry
// credentials still stay out of a worker's environment (§5.8), while
// what the CLI needs to run is kept: its model sign-in among it, which
// is how the agent CLI runs (TestSigninEnvLeavesOnlyTheMarkedCommandEnv
// covers every sign-in family).
func TestScrubWorkerEnvDropsAmbientCredentials(t *testing.T) {
	names := fakeCredentialEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "fake-model-login")
	t.Setenv("GOCACHE", "/tmp/gocache")

	got := scrubWorkerEnv(nil, nil)
	for _, n := range names {
		if slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, n+"=") }) {
			t.Errorf("%s reached the worker's environment", n)
		}
	}
	for _, keep := range []string{"ANTHROPIC_API_KEY=fake-model-login", "GOCACHE=/tmp/gocache"} {
		if !slices.Contains(got, keep) {
			t.Errorf("%s was scrubbed from the worker's environment", keep)
		}
	}
	if !slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
		t.Error("PATH is missing from the worker's environment")
	}
}

// TestScrubWorkerEnvDropsSelfHostedForgeTokens: the ambient tokens of the
// self-hosted forges leave a worker's environment and a command's, like the
// rest of the forge credentials (§5.8). The values are not real.
func TestScrubWorkerEnvDropsSelfHostedForgeTokens(t *testing.T) {
	names := []string{
		"GITEA_TOKEN", "GITEA_ACCESS_TOKEN",
		"FORGEJO_TOKEN", "TEA_TOKEN",
	}
	fake := "fake-" + strings.Repeat("x", 6)
	for _, n := range names {
		t.Setenv(n, fake)
	}

	envs := []struct {
		kind string
		kvs  []string
	}{
		{"worker", scrubWorkerEnv(nil, nil)},
		{"command", scrubCommandEnv(nil, nil)},
	}
	for _, n := range names {
		for _, env := range envs {
			if slices.ContainsFunc(env.kvs, func(kv string) bool { return strings.HasPrefix(kv, n+"=") }) {
				t.Errorf("%s reached the %s's environment", n, env.kind)
			}
		}
	}
	for _, env := range envs {
		if !slices.ContainsFunc(env.kvs, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
			t.Errorf("the scrub wiped the %s's whole environment", env.kind)
		}
	}
}

// fakeSigninEnv sets one fake value for each family of model sign-in
// (signinEnvPrefixes) and returns the names planted, each under its own
// prefix, in the list's order. The values are built at run time and are
// not real.
func fakeSigninEnv(t *testing.T) []string {
	t.Helper()
	fake := "fake-" + strings.Repeat("s", 6)
	byPrefix := map[string]string{
		"ANTHROPIC_":   "ANTHROPIC_API_KEY",
		"CLAUDE_CODE_": "CLAUDE_CODE_OAUTH_TOKEN",
		"OPENAI_":      "OPENAI_API_KEY",
		"OPENCODE_":    "OPENCODE_API_KEY",
		"DASHSCOPE_":   "DASHSCOPE_API_KEY",
		"QWEN_":        "QWEN_API_KEY",
		"KIMI_":        "KIMI_API_KEY",
		"MOONSHOT_":    "MOONSHOT_API_KEY",
		"DEEPSEEK_":    "DEEPSEEK_API_KEY",
	}
	var names []string
	for _, p := range signinEnvPrefixes {
		n, ok := byPrefix[p]
		if !ok {
			t.Fatalf("fakeSigninEnv plants no variable under the sign-in family %s", p)
		}
		names = append(names, n)
		t.Setenv(n, fake)
	}
	return names
}

// signinNames returns the names of env's model sign-in variables — the
// names alone, never a value, which may be a real key of the host's.
func signinNames(env []string) []string {
	var out []string
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && isSigninEnv(k) {
			out = append(out, k)
		}
	}
	return out
}

// TestSigninEnvLeavesOnlyTheMarkedCommandEnv: a model sign-in — one
// variable of each family of signinEnvPrefixes — stays in a worker's
// environment, where it is how the agent CLI runs, and in commandEnv's,
// which land_ready, after_land and after_release run on as before. It
// leaves markedCommandEnv's, the environment of a setup command and of
// the worker and land checks (§5.8): there no variable of any sign-in
// family remains. Nothing else goes with it: each environment keeps PATH.
func TestSigninEnvLeavesOnlyTheMarkedCommandEnv(t *testing.T) {
	names := fakeSigninEnv(t)
	for _, tc := range []struct {
		kind string
		kvs  []string
		keep bool
	}{
		{"worker", scrubWorkerEnv(nil, nil), true},
		{"command", (&Config{}).commandEnv(), true},
		{"marked", (&Config{}).markedCommandEnv(), false},
	} {
		for _, n := range names {
			if got := slices.ContainsFunc(tc.kvs, func(kv string) bool { return strings.HasPrefix(kv, n+"=") }); got != tc.keep {
				t.Errorf("the %s environment holds %s = %v, want %v", tc.kind, n, got, tc.keep)
			}
		}
		if !tc.keep {
			if left := signinNames(tc.kvs); len(left) != 0 {
				t.Errorf("the %s environment still names the model sign-ins %v", tc.kind, left)
			}
		}
		if !slices.ContainsFunc(tc.kvs, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
			t.Errorf("PATH is missing from the %s environment", tc.kind)
		}
	}
}

// TestCommandEnvScrubsChecksAndSetup: a check or a setup command runs on
// markedCommandEnv — the worker's scrub plus no brigada variables and no
// model sign-in (§5.8) — and still has PATH, HOME, the Go caches and the
// job's own extra variables. Its base, commandEnv, which land_ready,
// after_land and after_release run on, is pinned first: the sign-ins
// leave that one alone.
func TestCommandEnvScrubsChecksAndSetup(t *testing.T) {
	names := fakeCredentialEnv(t)
	t.Setenv("BRIGADA_TOKEN", "fake-runner-secret")
	t.Setenv("BRIGADA_STATE_THING", "1")
	t.Setenv("GOCACHE", "/tmp/gocache")
	cfg := &Config{GitEnv: []string{"GIT_RUNNER_ONLY=1"}}
	t.Setenv("GIT_RUNNER_ONLY", "1")

	env := cfg.commandEnv("BRIGADA_REPO_SCHEMA=/work/schema", "BRIGADA_CACHE_DIR=/work/cache")
	has := func(prefix string) bool {
		return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, prefix) })
	}
	for _, n := range append(names, "BRIGADA_TOKEN", "BRIGADA_STATE_THING", "GIT_RUNNER_ONLY") {
		if has(n + "=") {
			t.Errorf("%s reached the command's environment", n)
		}
	}
	for _, keep := range []string{"PATH=", "HOME=", "GOCACHE=", "BRIGADA_REPO_SCHEMA=/work/schema", "BRIGADA_CACHE_DIR=/work/cache"} {
		if !has(keep) {
			t.Errorf("%s is missing from the command's environment", keep)
		}
	}

	// The marked environment a setup command and the two checks get: the
	// same, without a variable of any model sign-in family.
	signins := fakeSigninEnv(t)
	extras := []string{"BRIGADA_REPO_SCHEMA=/work/schema", "BRIGADA_CACHE_DIR=/work/cache"}
	marked := cfg.markedCommandEnv(extras...)
	markedHas := func(prefix string) bool {
		return slices.ContainsFunc(marked, func(kv string) bool { return strings.HasPrefix(kv, prefix) })
	}
	for _, n := range append(slices.Clone(names), "BRIGADA_TOKEN", "BRIGADA_STATE_THING", "GIT_RUNNER_ONLY") {
		if markedHas(n + "=") {
			t.Errorf("%s reached the marked command's environment", n)
		}
	}
	for _, n := range signins {
		if markedHas(n + "=") {
			t.Errorf("the model sign-in %s reached the marked command's environment", n)
		}
	}
	if left := signinNames(marked); len(left) != 0 {
		t.Errorf("the marked command's environment still names the model sign-ins %v", left)
	}
	for _, keep := range []string{"PATH=", "HOME=", "GOCACHE="} {
		if !markedHas(keep) {
			t.Errorf("%s is missing from the marked command's environment", keep)
		}
	}
	for _, extra := range extras {
		if !markedHas(extra) {
			t.Errorf("%s is missing from the marked command's environment", extra)
		}
	}

	// And through a real check, with one variable of each sign-in family
	// in the process environment.
	cmd := `test -z "$GH_TOKEN" && test -z "$BRIGADA_TOKEN" && test -n "$PATH" && test "$BRIGADA_REPO_SCHEMA" = /work/schema`
	for _, n := range signins {
		cmd += ` && test -z "$` + n + `"`
	}
	res := runCheckIn(context.Background(), t.TempDir(), cmd, 5*time.Second, marked)
	if res.Failed() {
		t.Errorf("the check saw a credential, a sign-in or lost a variable: exit %d, %q", res.ExitCode, res.Output)
	}
}

// TestCheckRunsNoticesVetWithoutSignin: with one variable of each model
// sign-in family in the process environment, the environment a check
// gets (Config.markedCommandEnv) runs the vet of the nested notices
// module — a step of this repository's own default check — whole and
// passing through runCheckIn: losing the sign-ins costs a real check
// nothing. The environment names no sign-in variable and still names
// PATH, HOME and the Go caches. It runs under the isolated home
// TestMain sets (testsupport.IsolateHome), which keeps the go command's
// real cache and module directories, so the vet builds from them; like
// the default check, it needs the nested module's dependencies there.
func TestCheckRunsNoticesVetWithoutSignin(t *testing.T) {
	names := fakeSigninEnv(t)
	env := (&Config{}).markedCommandEnv()
	has := func(entry string) bool {
		return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, entry) })
	}
	for _, n := range names {
		if has(n + "=") {
			t.Errorf("%s reached the check's environment", n)
		}
	}
	if left := signinNames(env); len(left) != 0 {
		t.Errorf("the check's environment still names the model sign-ins %v", left)
	}
	for _, keep := range []string{"PATH=", "HOME="} {
		if !has(keep) {
			t.Errorf("%s is missing from the check's environment", keep)
		}
	}
	// The go command's cache and module directories: wherever the process
	// has one, the check has the same.
	var caches int
	for _, name := range []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"} {
		if v := os.Getenv(name); v != "" {
			caches++
			if !slices.Contains(env, name+"="+v) {
				t.Errorf("%s is missing from the check's environment", name)
			}
		}
	}
	if caches == 0 {
		t.Error("the process names no Go cache variable, so none can reach the check")
	}

	// The bound is long: only a vet that hangs trips it.
	res := runCheckIn(context.Background(), filepath.Join("..", ".."), "go -C internal/tools/licenses vet ./...", 10*time.Minute, env)
	if res.ExitCode != 0 || res.TimedOut || res.notStarted {
		t.Errorf("the notices vet in the check's environment: exit %d, timed out %v\n%s", res.ExitCode, res.TimedOut, res.Output)
	}
	if strings.Contains(res.Output, stragglerNoteLine) {
		t.Errorf("the notices vet did not run whole: %q", res.Output)
	}
}
