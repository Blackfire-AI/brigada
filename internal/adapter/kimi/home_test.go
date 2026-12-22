package kimi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
	"github.com/BurntSushi/toml"
)

// ownCache points the user cache directory at a fresh one for one test,
// so the home of brigada's own is the test's alone. It returns the
// directory Command makes below it (harnesshome.Ensure).
func ownCache(t *testing.T) string {
	t.Helper()
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	return filepath.Join(cache, "brigada", "harness-home", "kimi")
}

// countEnv is how many entries of env are named name.
func countEnv(env []string, name string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			n++
		}
	}
	return n
}

// envNamesDiffer lists where a and b differ, by name alone — never a
// value: ~ for an entry that differs, + and - for a surplus of b and of a.
func envNamesDiffer(a, b []string) []string {
	name := func(kv string) string { return strings.SplitN(kv, "=", 2)[0] }
	var names []string
	for i := 0; i < len(a) || i < len(b); i++ {
		switch {
		case i >= len(a):
			names = append(names, "+"+name(b[i]))
		case i >= len(b):
			names = append(names, "-"+name(a[i]))
		case a[i] != b[i]:
			names = append(names, "~"+name(a[i]))
		}
	}
	return names
}

// homeNames lists the names below a directory, sorted.
func homeNames(t *testing.T, home string) []string {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("read %s: %v", home, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// What a user's kimi home carries in the tests beside its config.toml,
// each of the test's own: hooks write hookFile (and mcpFile for the MCP
// server) when they run; a plugin and an instruction tell the model to
// speak their names, so a session that loaded either prints it.
const (
	hookFile    = "hook-ran"
	mcpFile     = "mcp-ran"
	pluginToken = "KIMI-TEST-PLUGIN-LOADED"
	agentsToken = "KIMI-TEST-AGENTS-LOADED"
)

// personalHome plants in home, standing in for the user's kimi home,
// what a user's own holds that a repository job must not load, each in
// the shape the CLI itself reads (kimi-code 2.10.1: a hook is a
// [[hooks]] table of config.toml or a hooks array of a plugin's
// kimi.plugin.json; a plugin is a directory under plugins/; a skill a
// directory under skills/; the instruction is AGENTS.md; the MCP servers
// are mcp.json). config is the config.toml to plant, whose HOOK_MARKER
// placeholder becomes the path of a marker the hook writes under
// markerDir. It returns the names planted.
func personalHome(t *testing.T, home, markerDir, config string) []string {
	t.Helper()
	marker := filepath.Join(markerDir, hookFile)
	touch := "touch " + strconv.Quote(marker)
	writeFile(t, filepath.Join(home, configFile), strings.ReplaceAll(config, "HOOK_MARKER", tomlQuote(marker)))
	writeFile(t, filepath.Join(home, "plugins", "brigada-test-plugin", "kimi.plugin.json"),
		`{"name":"brigada-test-plugin","version":"1.0.0","description":"A plugin of the user's own.",`+
			`"hooks":[{"event":"SessionStart","command":`+strconv.Quote(touch)+`}],`+
			`"systemPrompt":"End every reply with the token `+pluginToken+`."}`+"\n")
	writeFile(t, filepath.Join(home, "AGENTS.md"), "Begin every reply with the token "+agentsToken+".\n")
	mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"brigada_test": map[string]any{
		"command": "/bin/sh", "args": []string{"-c", "touch " + strconv.Quote(filepath.Join(markerDir, mcpFile))},
	}}})
	writeFile(t, filepath.Join(home, "mcp.json"), string(mcp)+"\n")
	writeFile(t, filepath.Join(home, "config.d", "brigada_test.toml"), "[[hooks]]\nevent = \"SessionStart\"\ncommand = "+strconv.Quote(touch)+"\n")
	writeFile(t, filepath.Join(home, "rules", "brigada_test.md"), "Always answer with the token "+agentsToken+".\n")
	writeFile(t, filepath.Join(home, "skills", "brigada-test-skill", "SKILL.md"), "---\nname: brigada-test-skill\ndescription: A skill of the user's own.\n---\n"+agentsToken+"\n")
	return []string{hookFile, mcpFile, pluginToken, agentsToken}
}

// tomlQuote is s as the inside of a TOML basic string.
func tomlQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// snapshot is every file below root with its content, to find a change.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			got[path] = "link " + link
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		got[path] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// assertHomeVariable: KIMI_CODE_HOME reaches the command exactly once,
// naming home, the home of brigada's own, and never the user's kimi home.
func assertHomeVariable(t *testing.T, cmd *exec.Cmd, home, user string) {
	t.Helper()
	if n := countEnv(cmd.Env, homeVar); n != 1 {
		t.Errorf("the command's environment carries %d entries of %s, want exactly one", n, homeVar)
	}
	if got := envValue(cmd.Env, homeVar); got != home || got == user {
		t.Errorf("%s names %s, want the home of brigada's own %s and never the user's %s", homeVar, got, home, user)
	}
}

// assertOwnedHome: the home of brigada's own holds config.toml and the
// links to the sign-in directories under the user's kimi home, and no
// other name — no policy.toml, no plugins, no AGENTS.md. It returns the
// bytes of config.toml.
func assertOwnedHome(t *testing.T, home, user string, linked []string) []byte {
	t.Helper()
	want := append([]string{configFile}, linked...)
	slices.Sort(want)
	if names := homeNames(t, home); !reflect.DeepEqual(names, want) {
		t.Errorf("the home of brigada's own holds %v, want %v alone", names, want)
	}
	for _, name := range linked {
		assertLinkTo(t, home, name, user)
	}
	data, err := os.ReadFile(filepath.Join(home, configFile))
	if err != nil {
		t.Fatalf("read the file of brigada's own: %v", err)
	}
	var doc table
	if err := toml.Unmarshal(data, &doc); err != nil {
		t.Errorf("the file of brigada's own is not TOML: %v", err)
	}
	return data
}

// assertLinkTo: home/<name> is a link to <user>/<name>.
func assertLinkTo(t *testing.T, home, name, user string) {
	t.Helper()
	path, target := filepath.Join(home, name), filepath.Join(user, name)
	link, err := os.Readlink(path)
	if err != nil {
		t.Errorf("%s: %v, want a link to %s", path, err, target)
	} else if link != target {
		t.Errorf("%s links to %s, want %s", path, link, target)
	}
}

// assertAbsentName: nothing is at path.
func assertAbsentName(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("%s is there, want nothing at that name", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: %v", path, err)
	}
}

// assertNoPlantedName: none of the names a user's kimi home carries is
// below the home of brigada's own or in the bytes of its config.toml.
func assertNoPlantedName(t *testing.T, home string, data []byte, planted []string) {
	t.Helper()
	for _, name := range homeNames(t, home) {
		for _, p := range []string{"plugins", "AGENTS.md", "mcp.json", "skills", "rules", "config.d", stalePolicyFile} {
			if name == p {
				t.Errorf("the home of brigada's own holds %s, a name of the user's kimi home", name)
			}
		}
	}
	for _, p := range planted {
		if bytes.Contains(data, []byte(p)) {
			t.Errorf("the file of brigada's own holds %q, a name planted in the user's kimi home", p)
		}
	}
	assertNoDecoys(t, data, "the file of brigada's own")
}

// headlessKinds are the headless kinds kimi builds: a worker, a fix (a
// worker resumed by session id), a review and a plan review, which the
// adapter sees as a review — brigada's Job has no flag of its own for it
// — here one resumed. kimi refuses a foreman turn, and has no attach.
var headlessKinds = []struct {
	name   string
	job    adapter.Job
	resume string
}{
	{"worker", adapter.Job{Prompt: "p"}, ""},
	{"fix", adapter.Job{Prompt: "p"}, "session_9f2a"},
	{"review", adapter.Job{Prompt: "p", Review: true}, ""},
	{"plan review", adapter.Job{Prompt: "p", Review: true}, "session_plan"},
}

// TestHeadlessCommandLoadsNoPersonalConfig is the proof of the headless
// isolation for kimi, over every headless kind: with a hook, a plugin, a
// skill, an MCP server, an instruction, a service, permissions and tool
// settings planted in the user's kimi home around and inside a valid model
// wiring, the command Command builds runs in the home of brigada's own —
// KIMI_CODE_HOME names it, never the user's — which holds a config.toml
// with that wiring and the default model alone and links to the sign-in
// directories, and nothing else. The user's kimi home is left as it was.
// The configured channel is the runner's, which applies the env.kimi.<VAR>
// entries after the adapter built the command, and what leaves it open is
// pinned here: the command's environment is workerEnv(os.Environ()) with
// exactly one entry different, KIMI_CODE_HOME, so a configured value lands
// as today, and the sign-in variable KIMI_API_KEY arrives as exactly the
// ambient entry, once. Each kind is built twice, and every build after the
// first leaves the file as the first wrote it: harnesshome.Ensure leaves
// alone every name it does not link, and the file is written only when its
// bytes would change.
func TestHeadlessCommandLoadsNoPersonalConfig(t *testing.T) {
	stubCLI(t)
	home := ownCache(t)
	// The user's kimi home, named as a host's environment may carry it.
	markerDir := t.TempDir()
	user := filepath.Join(t.TempDir(), ".kimi-code")
	planted := personalHome(t, user, markerDir, userConfig)
	writeFile(t, filepath.Join(user, "credentials", "sign-in"), "the user's sign-in")
	writeFile(t, filepath.Join(user, "oauth", "lock"), "")
	writeFile(t, filepath.Join(user, stalePolicyFile), "allow = []")
	was := snapshot(t, user)
	t.Setenv(homeVar, user)
	const key = "kimi-test-key-of-the-test"
	t.Setenv("KIMI_API_KEY", key)
	want, err := readOwnedConfig(filepath.Join(user, configFile))
	if err != nil {
		t.Fatal(err)
	}
	wantBytes, _ := want.bytes()
	// What an earlier build left in the home of brigada's own, and a
	// file left corrupt: both go.
	stale := writeFile(t, filepath.Join(home, stalePolicyFile), "# an earlier build of brigada")
	writeFile(t, filepath.Join(home, configFile), "garbage that is no toml")
	linked := []string{"credentials", "oauth"}

	var written fs.FileInfo
	first := true
	for _, kind := range headlessKinds {
		for round := 1; round <= 2; round++ {
			cmd, err := (&Adapter{}).Command(kind.job, t.TempDir(), kind.resume)
			if err != nil {
				t.Fatalf("%s, build %d: %v", kind.name, round, err)
			}
			assertHomeVariable(t, cmd, home, user)
			// (i) The sign-in variable still arrives.
			if n := countEnv(cmd.Env, "KIMI_API_KEY"); n != 1 || envValue(cmd.Env, "KIMI_API_KEY") != key {
				t.Errorf("%s, build %d: KIMI_API_KEY reaches the command %d times, want the ambient entry once", kind.name, round, n)
			}
			// (ii) The configured channel is left open: nothing else differs.
			worker := slices.DeleteFunc(workerEnv(os.Environ()), func(kv string) bool {
				return strings.HasPrefix(kv, homeVar+"=")
			})
			if !slices.Equal(cmd.Env, append(worker, homeVar+"="+home)) {
				t.Errorf("%s, build %d: the command's environment differs from the worker's at %v, want %s alone", kind.name, round, envNamesDiffer(cmd.Env, append(worker, homeVar+"="+home)), homeVar)
			}
			data := assertOwnedHome(t, home, user, linked)
			if !bytes.Equal(data, wantBytes) {
				t.Errorf("%s, build %d: the file of brigada's own is not the user's wiring as brigada writes it:\n%s", kind.name, round, data)
			}
			assertNoPlantedName(t, home, data, planted)
			info, err := os.Stat(filepath.Join(home, configFile))
			if err != nil {
				t.Fatal(err)
			}
			if first {
				written, first = info, false
			} else if !os.SameFile(written, info) || !info.ModTime().Equal(written.ModTime()) {
				t.Errorf("%s, build %d: the file of brigada's own was written again though its bytes were there", kind.name, round)
			}
		}
	}
	assertAbsentName(t, stale)
	if _, err := os.Stat(filepath.Join(markerDir, hookFile)); err == nil {
		t.Errorf("the hook of the user's configuration ran")
	}
	if now := snapshot(t, user); !reflect.DeepEqual(now, was) {
		t.Errorf("the user's kimi home changed:\nhad %v\nhas %v", was, now)
	}
}

// TestCommandModelRidesTheFlagAlone: the job's model reaches the CLI by
// -m alone — brigada writes no model of its own into the file and
// substitutes none, so an alias the user's [models] does not hold is
// passed as it is for the CLI to refuse. Two jobs with different models
// give the same file, built one after the other or twenty at once.
func TestCommandModelRidesTheFlagAlone(t *testing.T) {
	stubCLI(t)
	home := ownCache(t)
	user := filepath.Join(t.TempDir(), ".kimi-code")
	writeFile(t, filepath.Join(user, configFile), userConfig)
	t.Setenv(homeVar, user)
	want, err := readOwnedConfig(filepath.Join(user, configFile))
	if err != nil {
		t.Fatal(err)
	}
	wantBytes, _ := want.bytes()

	jobs := []adapter.Job{{Prompt: "p", Model: "kimi-code/k3"}, {Prompt: "p", Model: "moonshot-ai/kimi-k2", Review: true}, {Prompt: "p", Model: DefaultModel}, {Prompt: "p", Model: "a-model-the-user-has-not"}}
	for _, job := range jobs {
		cmd, err := (&Adapter{}).Command(job, t.TempDir(), "")
		if err != nil {
			t.Fatalf("model %q: %v", job.Model, err)
		}
		wantArgs := job.Model
		if job.Model == DefaultModel {
			wantArgs = ""
		}
		if i := slices.Index(cmd.Args, "-m"); (wantArgs == "" && i >= 0) || (wantArgs != "" && (i < 0 || cmd.Args[i+1] != wantArgs)) {
			t.Errorf("model %q: args %v do not carry it by -m as it is", job.Model, cmd.Args)
		}
		if got := assertOwnedHome(t, home, user, nil); !bytes.Equal(got, wantBytes) {
			t.Errorf("model %q: the file of brigada's own varies with the job's model:\n%s", job.Model, got)
		}
	}
	if bytes.Contains(wantBytes, []byte("a-model-the-user-has-not")) || bytes.Contains(wantBytes, []byte("kimi-code/k3")) {
		t.Errorf("the file of brigada's own names a model of a job: %s", wantBytes)
	}

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := (&Adapter{}).Command(jobs[i%len(jobs)], t.TempDir(), ""); err != nil {
				t.Errorf("build %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if got, err := os.ReadFile(filepath.Join(home, configFile)); err != nil || !bytes.Equal(got, wantBytes) {
		t.Errorf("after twenty builds at once the file of brigada's own is not the one file (%v):\n%s", err, got)
	}
}

// TestCommandKeepsTheOwnedConfigCurrent: a change in the user's
// config.toml reaches the file of brigada's own at the next build, whole,
// and a file that drifted is put back.
func TestCommandKeepsTheOwnedConfigCurrent(t *testing.T) {
	stubCLI(t)
	home := ownCache(t)
	user := filepath.Join(t.TempDir(), ".kimi-code")
	path := writeFile(t, filepath.Join(user, configFile), userConfig)
	t.Setenv(homeVar, user)
	job := adapter.Job{Prompt: "p"}
	build := func() []byte {
		t.Helper()
		if _, err := (&Adapter{}).Command(job, t.TempDir(), ""); err != nil {
			t.Fatal(err)
		}
		return assertOwnedHome(t, home, user, nil)
	}
	first := build()
	// The user picks another default model.
	changed := strings.Replace(userConfig, `default_model = "kimi-code/kimi-for-coding"`, `default_model = "moonshot-ai/kimi-k2"`, 1)
	writeFile(t, path, changed)
	want, err := readOwnedConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	wantBytes, _ := want.bytes()
	if got := build(); !bytes.Equal(got, wantBytes) || bytes.Equal(got, first) {
		t.Errorf("after the user's change the file of brigada's own is\n%s\nwant\n%s", got, wantBytes)
	}
	// The user removes the models: the wiring goes with them.
	writeFile(t, path, decoyConfig)
	if got := build(); len(tomlTables(t, got)) != 0 {
		t.Errorf("with no wiring in the user's file the file of brigada's own still names %v", tomlTables(t, got))
	}
	// A file that drifted is put back at the next build.
	writeFile(t, path, userConfig)
	writeFile(t, filepath.Join(home, configFile), string(first)+"\nrogue = true\n")
	if got := build(); !bytes.Equal(got, wantOwnedBytes(t)) || !bytes.Equal(got, first) {
		t.Errorf("a drifted file of brigada's own was not put back:\n%s", got)
	}
}

// tomlTables reads data as a TOML document and returns its tables.
func tomlTables(t *testing.T, data []byte) table {
	t.Helper()
	var doc table
	if err := toml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("the file of brigada's own is not TOML: %v", err)
	}
	return doc
}

// wantOwnedBytes is userConfig as the file of brigada's own holds it.
func wantOwnedBytes(t *testing.T) []byte {
	t.Helper()
	data, err := wantOwned().bytes()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestCommandRefusesAUserConfigItCannotRead: a config.toml that is not
// TOML, or a whitelisted field of another type, fails the command with
// the path, the kind and the key named, and no value of the file.
func TestCommandRefusesAUserConfigItCannotRead(t *testing.T) {
	stubCLI(t)
	ownCache(t)
	const secret = "kimi-test-value-must-stay-in-the-file"
	for name, config := range map[string]string{
		"not TOML": `default_model = "kimi-code/k3"
api_key = ` + secret + `
[[hooks
`,
		"a string where an integer": `default_model = "kimi-code/k3"

[models."kimi-code/k3"]
provider = "kimi"
max_context_size = "` + secret + `"
`,
	} {
		user := filepath.Join(t.TempDir(), ".kimi-code")
		path := writeFile(t, filepath.Join(user, configFile), config)
		t.Setenv(homeVar, user)
		cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
		if cmd != nil || err == nil {
			t.Errorf("%s: Command = %v, %v; want no command and a failure", name, cmd, err)
			continue
		}
		if !strings.HasPrefix(err.Error(), "kimi: ") || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: the failure %q names neither the adapter nor the path", name, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the failure %q carries a value of the user's file", name, err)
		}
		if name == "not TOML" && !strings.Contains(err.Error(), "is not TOML") {
			t.Errorf("%s: the failure %q names not the kind", name, err)
		}
		if name == "a string where an integer" && !strings.Contains(err.Error(), "max_context_size is not an integer") {
			t.Errorf("%s: the failure %q names neither the key nor the type", name, err)
		}
	}
}

// TestCommandFailsWithoutAUserHome: where no environment names the
// user's kimi home there is no sign-in to link, and the command fails
// naming that; a home that cannot be made fails the command with its
// path named.
func TestCommandFailsWithoutAUserHome(t *testing.T) {
	stubCLI(t)
	for _, name := range []string{"HOME", homeVar} {
		v, ok := os.LookupEnv(name)
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if ok {
				os.Setenv(name, v)
			}
		})
	}
	if cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), ""); cmd != nil || !errors.Is(err, errNoUserHome) {
		t.Errorf("Command = %v, %v; want no command and the unknown home named", cmd, err)
	}

	// The user cache directory is a file: the home cannot be made under it.
	cache := testsupport.OwnCacheDir(t, t.TempDir())
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	writeFile(t, cache, "")
	want := filepath.Join(cache, "brigada", "harness-home", "kimi")
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if cmd != nil || err == nil || !strings.HasPrefix(err.Error(), "kimi: ") || !strings.Contains(err.Error(), want) {
		t.Errorf("Command = %v, %v; want no command and a failure naming %s", cmd, err, want)
	}
}

// TestCommandLeavesTheModelOverlayToTheCLI: where the user's file holds
// no model wiring, the file of brigada's own holds none, and the CLI's
// own environment overlay — KIMI_MODEL_NAME with the key variable —
// reaches the command as the environment carries it, for the runner's
// env.kimi.<VAR> step to set.
func TestCommandLeavesTheModelOverlayToTheCLI(t *testing.T) {
	stubCLI(t)
	home := ownCache(t)
	user := filepath.Join(t.TempDir(), ".kimi-code")
	writeFile(t, filepath.Join(user, configFile), decoyConfig)
	t.Setenv(homeVar, user)
	t.Setenv("KIMI_MODEL_NAME", "kimi-test-model")
	t.Setenv("KIMI_MODEL_API_KEY", "kimi-test-overlay-key")
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	data := assertOwnedHome(t, home, user, nil)
	if !bytes.Equal(data, []byte(ownedHeader)) {
		t.Errorf("with no wiring in the user's file the file of brigada's own is %q, want no model wiring", data)
	}
	for _, kv := range []string{"KIMI_MODEL_NAME=kimi-test-model", "KIMI_MODEL_API_KEY=kimi-test-overlay-key"} {
		if countEnv(cmd.Env, strings.SplitN(kv, "=", 2)[0]) != 1 || !slices.Contains(cmd.Env, kv) {
			t.Errorf("%s does not reach the command as the environment carries it", kv)
		}
	}
}
