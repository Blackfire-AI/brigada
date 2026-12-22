package lifecycle

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const fakeValue = "value-from-file"

func writeRefFile(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ref")
	if err := os.WriteFile(path, []byte(fakeValue+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolveHarnessEnvFile(t *testing.T) {
	path := writeRefFile(t, 0o600)
	refs := map[string]map[string]string{"dsh": {"SOME_VAR": "file:" + path}}
	got, err := ResolveHarnessEnv(refs, []string{"dsh"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got["dsh"]) != 1 || got["dsh"][0] != "SOME_VAR="+fakeValue {
		t.Errorf("resolved = %v", got)
	}
}

func TestResolveHarnessEnvFileModeRefused(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640, 0o400, 0o666} {
		path := writeRefFile(t, mode)
		refs := map[string]map[string]string{"dsh": {"SOME_VAR": "file:" + path}}
		_, err := ResolveHarnessEnv(refs, []string{"dsh"}, nil)
		if err == nil {
			t.Fatalf("mode %04o accepted", mode)
		}
		if !strings.Contains(err.Error(), "0600") || strings.Contains(err.Error(), fakeValue) {
			t.Errorf("mode %04o error = %q", mode, err)
		}
	}
}

func TestResolveHarnessEnvMissingFile(t *testing.T) {
	refs := map[string]map[string]string{"dsh": {"SOME_VAR": "file:/no/such/file"}}
	if _, err := ResolveHarnessEnv(refs, []string{"dsh"}, nil); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestResolveHarnessEnvKeychain(t *testing.T) {
	var gotName string
	var gotArgs []string
	run := func(name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return []byte("value-from-keychain\n"), nil
	}
	refs := map[string]map[string]string{"dsh": {"SOME_VAR": "keychain:brigada-item"}}
	got, err := ResolveHarnessEnv(refs, []string{"dsh"}, run)
	if err != nil {
		t.Fatal(err)
	}
	if got["dsh"][0] != "SOME_VAR=value-from-keychain" {
		t.Errorf("resolved = %v", got)
	}
	if gotName != "security" || !strings.Contains(strings.Join(gotArgs, " "), "-s brigada-item") {
		t.Errorf("ran %s %v", gotName, gotArgs)
	}
}

func TestResolveHarnessEnvKeychainFailureHasNoValue(t *testing.T) {
	run := func(string, ...string) ([]byte, error) {
		return []byte("value-from-keychain"), errors.New("exit 44 value-from-keychain")
	}
	refs := map[string]map[string]string{"dsh": {"SOME_VAR": "keychain:brigada-item"}}
	_, err := ResolveHarnessEnv(refs, []string{"dsh"}, run)
	if err == nil {
		t.Fatal("failure swallowed")
	}
	if strings.Contains(err.Error(), "value-from-keychain") {
		t.Errorf("error carries the value: %q", err)
	}
	if !strings.Contains(err.Error(), "brigada-item") {
		t.Errorf("error does not name the item: %q", err)
	}
}

func TestResolveHarnessEnvScopedToHarness(t *testing.T) {
	path := writeRefFile(t, 0o600)
	refs := map[string]map[string]string{
		"dsh":   {"SOME_VAR": "file:" + path},
		"codex": {"OTHER_VAR": "file:/no/such/file"},
	}
	got, err := ResolveHarnessEnv(refs, []string{"dsh"}, nil)
	if err != nil {
		t.Fatalf("a harness not offered was resolved: %v", err)
	}
	if _, ok := got["codex"]; ok || len(got["dsh"]) != 1 {
		t.Errorf("resolved = %v", got)
	}
}

func TestConfigEnvKeys(t *testing.T) {
	dir := t.TempDir()
	write := func(line string) string {
		p := filepath.Join(dir, "config")
		if err := os.WriteFile(p, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := LoadConfigFile(write("env.dsh.SOME_VAR = keychain:brigada-item"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env["dsh"]["SOME_VAR"] != "keychain:brigada-item" {
		t.Errorf("env = %v", cfg.Env)
	}
	cfg, err = LoadConfigFile(write("env.qwen-code.SOME_VAR = keychain:brigada-item"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env["qwen-code"]["SOME_VAR"] != "keychain:brigada-item" {
		t.Errorf("env = %v", cfg.Env)
	}
	// OPENCODE_CONFIG_CONTENT is the user's to set (provider config): the
	// adapter merges it under brigada's rules rather than the key being
	// refused.
	cfg, err = LoadConfigFile(write("env.opencode.OPENCODE_CONFIG_CONTENT = keychain:brigada-item"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env["opencode"]["OPENCODE_CONFIG_CONTENT"] != "keychain:brigada-item" {
		t.Errorf("env = %v", cfg.Env)
	}
	// A value in place of a reference, an unknown harness or a bad name is
	// refused, and the refusal never echoes the value. The variables a
	// repository job's isolation stands on are refused like the pinned
	// ones (TestConfigEnvRefusesTheIsolationVariables pins the message).
	refused := []string{
		"env.dsh.SOME_VAR = literal-not-a-reference",
		"env.nobody.SOME_VAR = keychain:x",
		"env.dsh.bad-name = keychain:x",
		"env.dsh.SOME_VAR = file:",
		"env.dsh.PWD = keychain:x",
		"env.dsh.DSH_PERMISSION_MODE = keychain:x",
		"env.dsh.BRIGADA_TOKEN = keychain:x",
		"env.dsh.DSH_TELEMETRY_MODE = keychain:x",
		"env.opencode.OPENCODE_PERMISSION = keychain:x",
		"env.opencode.OPENCODE_DISABLE_PROJECT_CONFIG = keychain:x",
		"env.opencode.OPENCODE_CONFIG_PROJECT_DISABLE = keychain:x",
	}
	for _, name := range envIsolationVars {
		refused = append(refused, "env.claude."+name+" = keychain:x")
	}
	for _, line := range refused {
		_, err := LoadConfigFile(write(line))
		if err == nil {
			t.Errorf("%q accepted", line)
			continue
		}
		if strings.Contains(err.Error(), "literal-not-a-reference") {
			t.Errorf("%q: error echoes the value: %v", line, err)
		}
	}
}

// TestConfigEnvRefusesTheIsolationVariables: an env.<harness>.<VAR> entry
// naming a variable the isolation of a repository job stands on is refused
// for every harness with the message the other reserved names get — the
// adapters set theirs for a job and a configured value would ride over
// them, and a configured HOME or XDG directory would move the user's own
// under a job; the adapter sets OPENCODE_DISABLE_CLAUDE_CODE,
// OPENCODE_DISABLE_CLAUDE_CODE_SKILLS and
// OPENCODE_DISABLE_CLAUDE_CODE_PROMPT to keep the user's ~/.claude
// compatibility files out of a job, and a configured value would load them
// again; and the CLI merges the file a configured OPENCODE_CONFIG names
// whole into its config, plugins, hooks and instructions included, where
// brigada's rules never go — and the older reserved names keep that
// message. A name that only starts like one is still the user's to set:
// the reservation is by whole name.
func TestConfigEnvRefusesTheIsolationVariables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	write := func(line string) {
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reserved := []string{
		"PWD", "DSH_PERMISSION_MODE", "DSH_TELEMETRY_MODE", "OPENCODE_PERMISSION",
		"OPENCODE_DISABLE_PROJECT_CONFIG", "OPENCODE_CONFIG_PROJECT_DISABLE", "BRIGADA_TOKEN",
	}
	reserved = append(reserved, envIsolationVars...)
	for _, harness := range []string{"claude", "codex", "kimi", "opencode", "dsh", "qwen-code"} {
		for _, name := range reserved {
			write("env." + harness + "." + name + " = keychain:x")
			_, err := LoadConfigFile(path)
			want := name + " is set by the runner or the adapter and cannot be configured"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("env.%s.%s: err = %v, want %q", harness, name, err, want)
			}
		}
	}
	for _, name := range []string{"HOME_DIR", "XDG_CONFIG_DIRS", "CODEX_HOME_BACKUP", "MY_CLAUDE_CONFIG_DIR",
		"OPENCODE_CONFIG_FILE", "OPENCODE_DISABLE_CLAUDE_CODE_MANUAL"} {
		write("env.claude." + name + " = keychain:x")
		if cfg, err := LoadConfigFile(path); err != nil || cfg.Env["claude"][name] != "keychain:x" {
			t.Errorf("env.claude.%s: env = %v, %v; want it accepted", name, cfg.Env, err)
		}
	}
}

// TestConfigTrackerTokenKeys covers tracker.<host>.token: the reference
// forms are kept as written under the lowercased host[:port], and a
// value, an empty reference or a host that is not one is refused without
// echoing the value.
func TestConfigTrackerTokenKeys(t *testing.T) {
	dir := t.TempDir()
	write := func(lines string) string {
		p := filepath.Join(dir, "config")
		if err := os.WriteFile(p, []byte(lines+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := LoadConfigFile(write("tracker.Git.Example.invalid:3000.token = keychain:brigada-forge\n" +
		"tracker.codeberg.example.token = file:/etc/brigada/forge-token\n" +
		"tracker.[::1]:3000.token = keychain:local"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"git.example.invalid:3000": "keychain:brigada-forge",
		"codeberg.example":         "file:/etc/brigada/forge-token",
		"[::1]:3000":               "keychain:local",
	}
	if len(cfg.TrackerTokens) != len(want) {
		t.Errorf("tracker tokens = %v, want %v", cfg.TrackerTokens, want)
	}
	for host, ref := range want {
		if cfg.TrackerTokens[host] != ref {
			t.Errorf("tracker.%s.token = %q, want %q", host, cfg.TrackerTokens[host], ref)
		}
	}
	if cfg, err := LoadConfigFile(write("notify = none")); err != nil || cfg.TrackerTokens != nil {
		t.Errorf("unset: tracker tokens = %v, %v; want none", cfg.TrackerTokens, err)
	}
	for _, line := range []string{
		"tracker.git.example.invalid.token = literal-not-a-reference",
		"tracker.git.example.invalid.token = keychain:",
		"tracker.git.example.invalid.token = file:",
		"tracker.git.example.invalid.token = env:FORGE_TOKEN",
		"tracker.git.example.invalid = keychain:x",
		"tracker..token = keychain:x",
		"tracker.token = keychain:x",
		"tracker.https://git.example.invalid.token = keychain:x",
		"tracker.user@git.example.invalid.token = keychain:x",
		"tracker.git.example.invalid/forge.token = keychain:x",
		"tracker.git.example.invalid:port.token = keychain:x",
	} {
		_, err := LoadConfigFile(write(line))
		if err == nil {
			t.Errorf("%q accepted", line)
			continue
		}
		if strings.Contains(err.Error(), "literal-not-a-reference") {
			t.Errorf("%q: error echoes the value: %v", line, err)
		}
	}
}

// TestResolveTrackerToken covers the resolver the engine calls at fetch
// time: a host with no key is no token, a file and a keychain reference
// resolve, and a failure names the key and the reference, never a value.
func TestResolveTrackerToken(t *testing.T) {
	path := writeRefFile(t, 0o600)
	refs := map[string]string{
		"git.example.invalid:3000": "file:" + path,
		"keys.example.invalid":     "keychain:brigada-forge",
		"gone.example.invalid":     "file:" + filepath.Join(t.TempDir(), "missing"),
	}
	if tok, ok, err := ResolveTrackerToken(refs, "other.example.invalid", nil); tok != "" || ok || err != nil {
		t.Errorf("unconfigured host: %q, %v, %v", tok, ok, err)
	}
	if tok, ok, err := ResolveTrackerToken(nil, "git.example.invalid:3000", nil); tok != "" || ok || err != nil {
		t.Errorf("no keys: %q, %v, %v", tok, ok, err)
	}
	fileTok, ok, err := ResolveTrackerToken(refs, "Git.Example.invalid:3000", nil)
	if err != nil || !ok || fileTok == "" || strings.ContainsAny(fileTok, "\r\n") {
		t.Fatalf("file reference: %q, %v, %v", fileTok, ok, err)
	}
	run := func(name string, args ...string) ([]byte, error) {
		if name != "security" || args[len(args)-1] != "brigada-forge" {
			t.Errorf("ran %s %v", name, args)
		}
		return []byte("token-from-keychain\n"), nil
	}
	if tok, ok, err := ResolveTrackerToken(refs, "keys.example.invalid", run); tok != "token-from-keychain" || !ok || err != nil {
		t.Errorf("keychain reference: %q, %v, %v", tok, ok, err)
	}
	failing := func(string, ...string) ([]byte, error) {
		return []byte("token-from-keychain"), errors.New("exit 44 token-from-keychain")
	}
	_, _, err = ResolveTrackerToken(refs, "keys.example.invalid", failing)
	if err == nil || !strings.Contains(err.Error(), "tracker.keys.example.invalid.token = keychain:brigada-forge") {
		t.Errorf("keychain failure: err = %v, want it to name the key and the reference", err)
	} else if strings.Contains(err.Error(), "token-from-keychain") {
		t.Errorf("keychain failure echoes a value: %v", err)
	}
	_, _, err = ResolveTrackerToken(refs, "gone.example.invalid", nil)
	if err == nil || !strings.Contains(err.Error(), "tracker.gone.example.invalid.token = file:") {
		t.Errorf("missing file: err = %v, want it to name the key and the reference", err)
	}
}

// TestConfigTrackerWriteTokenKeys covers tracker.<host>.write_token: it
// parses beside tracker.<host>.token, resolves on its own, and a value
// written where a reference belongs is refused without echoing it.
func TestConfigTrackerWriteTokenKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config")
	write := func(lines string) {
		if err := os.WriteFile(p, []byte(lines+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ref := "file:" + writeRefFile(t, 0o600)
	write("tracker.Git.Example.invalid:3000.write_token = " + ref + "\n" +
		"tracker.read.example.invalid.token = keychain:read")
	cfg, err := LoadConfigFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TrackerWriteTokens) != 1 || cfg.TrackerWriteTokens["git.example.invalid:3000"] != ref || len(cfg.TrackerTokens) != 1 {
		t.Errorf("write tokens = %v, tokens = %v", cfg.TrackerWriteTokens, cfg.TrackerTokens)
	}
	if tok, ok, err := ResolveTrackerWriteToken(cfg.TrackerWriteTokens, "git.example.invalid:3000", nil); tok == "" || !ok || err != nil {
		t.Errorf("resolve: %q, %v, %v", tok, ok, err)
	}
	// The read token never serves a write.
	if _, ok, err := ResolveTrackerWriteToken(cfg.TrackerWriteTokens, "read.example.invalid", nil); ok || err != nil {
		t.Errorf("read host: %v, %v", ok, err)
	}
	missing := map[string]string{"gone.example.invalid": "file:" + filepath.Join(t.TempDir(), "missing")}
	if _, _, err := ResolveTrackerWriteToken(missing, "gone.example.invalid", nil); err == nil || !strings.Contains(err.Error(), "tracker.gone.example.invalid.write_token = file:") {
		t.Errorf("missing file: err = %v", err)
	}
	for _, line := range []string{
		"tracker.git.example.invalid.write_token = literal-not-a-reference",
		"tracker..write_token = keychain:x",
		"tracker.write_token = keychain:x",
	} {
		write(line)
		if _, err := LoadConfigFile(p); err == nil || strings.Contains(err.Error(), "literal-not-a-reference") {
			t.Errorf("%q: err = %v, want a refusal that does not echo the value", line, err)
		}
	}
}

// TestConfigTrackerRoleWriteTokenKeys covers
// tracker.<host>.write_token.<login> — it takes a reference
// under the lowercased host and login, cut at the first .write_token. so
// a login may hold '.' and '_'; it refuses a value without echoing it
// and a login of another form; it is never taken for
// tracker.<host>.token, which parses as before beside
// tracker.<host>.write_token; and its resolver names the key.
func TestConfigTrackerRoleWriteTokenKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config")
	write := func(lines string) {
		if err := os.WriteFile(p, []byte(lines+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ref := "file:" + writeRefFile(t, 0o600)
	write("tracker.Git.Example.invalid:3000.write_token.Alice.B_c = " + ref + "\n" +
		"tracker.git.example.invalid:3000.write_token.bob = keychain:bob-forge\n" +
		"tracker.git.example.invalid:3000.write_token.x.token = keychain:x-token\n" +
		"tracker.git.example.invalid:3000.write_token.y.Write_Token = keychain:y-write\n" +
		"tracker.git.example.invalid:3000.write_token = keychain:host-write\n" +
		"tracker.git.example.invalid:3000.token = keychain:host-read")
	cfg, err := LoadConfigFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{"git.example.invalid:3000": {"alice.b_c": ref, "bob": "keychain:bob-forge",
		"x.token": "keychain:x-token", "y.write_token": "keychain:y-write"}}
	if !reflect.DeepEqual(cfg.TrackerRoleWriteTokens, want) {
		t.Errorf("role write tokens = %v, want %v", cfg.TrackerRoleWriteTokens, want)
	}
	if !reflect.DeepEqual(cfg.TrackerWriteTokens, map[string]string{"git.example.invalid:3000": "keychain:host-write"}) ||
		!reflect.DeepEqual(cfg.TrackerTokens, map[string]string{"git.example.invalid:3000": "keychain:host-read"}) {
		t.Errorf("write tokens = %v, tokens = %v", cfg.TrackerWriteTokens, cfg.TrackerTokens)
	}
	if tok, ok, err := ResolveTrackerRoleWriteToken(cfg.TrackerRoleWriteTokens, "GIT.example.invalid:3000", "ALICE.b_c", nil); tok != fakeValue || !ok || err != nil {
		t.Errorf("resolve: %q, %v, %v", tok, ok, err)
	}
	for _, miss := range [][2]string{{"git.example.invalid:3000", "carol"}, {"other.example.invalid", "alice.b_c"}, {"git.example.invalid:3000", ""}} {
		if tok, ok, err := ResolveTrackerRoleWriteToken(cfg.TrackerRoleWriteTokens, miss[0], miss[1], nil); tok != "" || ok || err != nil {
			t.Errorf("%v: %q, %v, %v", miss, tok, ok, err)
		}
	}
	run := func(name string, args ...string) ([]byte, error) {
		return []byte("token-from-keychain"), errors.New("exit 44 token-from-keychain")
	}
	_, _, err = ResolveTrackerRoleWriteToken(cfg.TrackerRoleWriteTokens, "git.example.invalid:3000", "bob", run)
	if err == nil || !strings.Contains(err.Error(), "tracker.git.example.invalid:3000.write_token.bob = keychain:bob-forge") {
		t.Errorf("keychain failure: err = %v, want it to name the key and the reference", err)
	} else if strings.Contains(err.Error(), "token-from-keychain") {
		t.Errorf("keychain failure echoes a value: %v", err)
	}
	missing := map[string]map[string]string{"gone.example.invalid": {"alice": "file:" + filepath.Join(t.TempDir(), "missing")}}
	if _, _, err := ResolveTrackerRoleWriteToken(missing, "gone.example.invalid", "alice", nil); err == nil || !strings.Contains(err.Error(), "tracker.gone.example.invalid.write_token.alice = file:") {
		t.Errorf("missing file: err = %v", err)
	}
	for line, wantErr := range map[string]string{
		"tracker.git.example.invalid.write_token.alice = literal-not-a-reference":              "want a reference",
		"tracker.git.example.invalid.write_token.-alice = keychain:x":                          "a forge login",
		"tracker.git.example.invalid.write_token.alice- = keychain:x":                          "a forge login",
		"tracker.git.example.invalid.write_token. = keychain:x":                                "a forge login",
		"tracker.git.example.invalid.write_token.a/b = keychain:x":                             "a forge login",
		"tracker.git.example.invalid.write_token." + strings.Repeat("a", 41) + " = keychain:x": "a forge login",
		"tracker.git_x.example.write_token.alice = keychain:x":                                 "the host[:port]",
		"tracker..write_token.alice = keychain:x":                                              "the host[:port]",
	} {
		write(line)
		_, err := LoadConfigFile(p)
		if err == nil || !strings.Contains(err.Error(), wantErr) || strings.Contains(err.Error(), "literal-not-a-reference") ||
			(wantErr != "want a reference" && !strings.Contains(err.Error(), "tracker.<host>.write_token.<login>")) {
			t.Errorf("%q: err = %v, want a refusal naming %q and the key's form, never the value", line, err, wantErr)
		}
	}
	// An unknown key's refusal names the new key among the accepted.
	write("trackers.x = 1")
	if _, err := LoadConfigFile(p); err == nil || !strings.Contains(err.Error(), "a tracker.<host>.write_token.<login>") {
		t.Errorf("unknown key: err = %v", err)
	}
}
