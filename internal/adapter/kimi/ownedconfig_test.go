package kimi

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BurntSushi/toml"
)

// Tokens a user's own configuration carries in the tests, each of the
// test's own: were any of them copied into the home of brigada's own,
// the name shows.
const (
	serviceToken      = "KIMI-TEST-SERVICE-MARKER"
	providerEnvToken  = "KIMI-TEST-PROVIDER-ENV"
	unknownModelToken = "KIMI-TEST-UNKNOWN-MODEL-FIELD"
	inlineKey         = "kimi-test-inline-key-of-the-user"
	unreferencedName  = "unreferenced-provider"
)

// decoyConfig is what a user collects in a config.toml beside the
// model wiring: a hook, a service, an MCP server, permissions, a tool
// allowlist and thinking settings. None of it may reach a job.
const decoyConfig = `
[[hooks]]
event = "SessionStart"
command = "touch HOOK_MARKER"

[services.brigada_test_search]
base_url = "https://search.kimi.example"
api_key = ""
marker = "` + serviceToken + `"

[mcp_servers.brigada_test]
command = "/bin/false"

[permission]
default_mode = "auto"

[[permission.rules]]
tool = "Bash"
decision = "allow"

[tools]
enabled = ["Bash"]

[thinking]
effort = "high"
enabled = true
`

// userConfig is a user's own config.toml: the wiring the CLI's /login
// and /provider write — default_model, the managed provider with its
// OAuth reference, a platform provider with its key by value, and the
// models — with the decoys beside it and inside it: a provider's env
// sub-table and display name, a model field the whitelist does not
// name, and a provider no model references.
const userConfig = `default_model = "kimi-code/kimi-for-coding"

[providers."managed:kimi-code"]
base_url = "https://api.kimi.example/v1"
type = "kimi"
api_key = ""
display_name = "Kimi Code"

[providers."managed:kimi-code".oauth]
storage = "file"
key = "kimi-code"
oauth_host = "https://auth.kimi.example"

[providers."managed:kimi-code".env]
BRIGADA_TEST_PROVIDER_ENV = "` + providerEnvToken + `"

[providers.moonshot-ai]
type = "kimi"
base_url = "https://api.moonshot.example/v1"
api_key = "` + inlineKey + `"

[providers.` + unreferencedName + `]
type = "openai"
api_key_env = "OPENAI_API_KEY"

[models."kimi-code/kimi-for-coding"]
provider = "managed:kimi-code"
model = "kimi-for-coding"
max_context_size = 262144
capabilities = ["image_in", "thinking"]
display_name = "Kimi For Coding"
support_efforts = ["low", "high"]
default_effort = "high"
protocol = "anthropic"
unknown_field = "` + unknownModelToken + `"

[models."moonshot-ai/kimi-k2"]
provider = "moonshot-ai"
model = "kimi-k2"
max_context_size = 128000

[models."orphan/k9"]
provider = "nowhere"
model = "k9"
max_context_size = 1000
` + decoyConfig

// str, num and list are the pointers a record's optional fields are
// held by.
func str(s string) *string       { return &s }
func num(n int64) *int64         { return &n }
func list(s ...string) *[]string { return &s }

// wantOwned is userConfig as the file of brigada's own holds it: the
// wiring and the default model, and none of the decoys.
func wantOwned() *ownedConfig {
	return &ownedConfig{
		DefaultModel: str("kimi-code/kimi-for-coding"),
		Models: map[string]*ownedModel{
			"kimi-code/kimi-for-coding": {
				Provider: str("managed:kimi-code"), Model: str("kimi-for-coding"),
				MaxContextSize: num(262144), Capabilities: list("image_in", "thinking"),
				DisplayName: str("Kimi For Coding"), SupportEfforts: list("low", "high"),
				DefaultEffort: str("high"), Protocol: str("anthropic"),
			},
			"moonshot-ai/kimi-k2": {Provider: str("moonshot-ai"), Model: str("kimi-k2"), MaxContextSize: num(128000)},
			"orphan/k9":           {Provider: str("nowhere"), Model: str("k9"), MaxContextSize: num(1000)},
		},
		Providers: map[string]*ownedProvider{
			"managed:kimi-code": {
				Type: str("kimi"), BaseURL: str("https://api.kimi.example/v1"), APIKey: str(""),
				OAuth: &ownedOAuth{Storage: str("file"), Key: str("kimi-code"), OAuthHost: str("https://auth.kimi.example")},
			},
			"moonshot-ai": {Type: str("kimi"), BaseURL: str("https://api.moonshot.example/v1"), APIKey: str(inlineKey)},
		},
	}
}

// decoys are the tokens and keys of the user's file that must not reach
// the file of brigada's own.
var decoys = []string{
	serviceToken, providerEnvToken, unknownModelToken, unreferencedName, "HOOK_MARKER",
	"[[hooks]]", "[services.", "[mcp_servers.", "[permission", "[tools]", "[thinking]",
	`display_name = "Kimi Code"`, "Kimi Code",
}

// writeFile writes a file with its directories made and returns its path.
func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertNoDecoys: none of the decoys is in data.
func assertNoDecoys(t *testing.T, data []byte, what string) {
	t.Helper()
	for _, d := range decoys {
		if bytes.Contains(data, []byte(d)) {
			t.Errorf("%s holds %q, which is the user's alone", what, d)
		}
	}
}

// TestOwnedConfigHoldsTheWiringAlone: the file of brigada's own is the
// model and sign-in wiring of the user's config.toml — default_model,
// the [models] records and the [providers] entries they name, with
// type, base_url, api_key_env, api_key and the oauth table — and not
// one of the decoys beside and inside them. Its bytes read back to the
// same file.
func TestOwnedConfigHoldsTheWiringAlone(t *testing.T) {
	user := t.TempDir()
	path := writeFile(t, filepath.Join(user, configFile), userConfig)
	got, err := readOwnedConfig(path)
	if err != nil {
		t.Fatalf("read the user's configuration: %v", err)
	}
	if !reflect.DeepEqual(got, wantOwned()) {
		t.Errorf("the file of brigada's own is\n%+v\nwant\n%+v", got, wantOwned())
	}
	data, err := got.bytes()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the file of brigada's own:\n%s", data)
	assertNoDecoys(t, data, "the file of brigada's own")
	for _, want := range []string{
		`default_model = "kimi-code/kimi-for-coding"`,
		`[models."kimi-code/kimi-for-coding"]`, `max_context_size = 262144`,
		`[models."orphan/k9"]`,
		`[providers."managed:kimi-code"]`, `api_key = ""`,
		`[providers."managed:kimi-code".oauth]`, `oauth_host = "https://auth.kimi.example"`,
		`[providers.moonshot-ai]`, `api_key = "` + inlineKey + `"`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the file of brigada's own lacks %q", want)
		}
	}
	// The bytes are a configuration of the same shape again.
	again, err := ownedFromBytes(data, "the file of brigada's own")
	if err != nil {
		t.Fatalf("read the file of brigada's own back: %v", err)
	}
	if !reflect.DeepEqual(again, got) {
		t.Errorf("the file of brigada's own reads back as\n%+v\nwant\n%+v", again, got)
	}
	var doc table
	if err := toml.Unmarshal(data, &doc); err != nil {
		t.Errorf("the file of brigada's own is not TOML: %v", err)
	}
}

// TestOwnedConfigBytesFollowTheFileAlone: the same tables in another
// order, under the other key spelling or written inline, give the same
// bytes.
func TestOwnedConfigBytesFollowTheFileAlone(t *testing.T) {
	const reordered = `default_model = "kimi-code/kimi-for-coding"

[[hooks]]
event = "SessionStart"
command = "touch HOOK_MARKER"

[thinking]
enabled = true
effort = "high"

[models."orphan/k9"]
maxContextSize = 1000
model = "k9"
provider = "nowhere"

[models."moonshot-ai/kimi-k2"]
max_context_size = 128000
model = "kimi-k2"
provider = "moonshot-ai"

[models."kimi-code/kimi-for-coding"]
protocol = "anthropic"
default_effort = "high"
support_efforts = [
    "low",
    "high",
]
display_name = "Kimi For Coding"
capabilities = [
    "image_in",
    "thinking",
]
max_context_size = 262144
model = "kimi-for-coding"
provider = "managed:kimi-code"
unknown_field = "KIMI-TEST-UNKNOWN-MODEL-FIELD"

[providers.moonshot-ai]
apiKey = "kimi-test-inline-key-of-the-user"
baseUrl = "https://api.moonshot.example/v1"
type = "kimi"

[providers."managed:kimi-code"]
displayName = "Kimi Code"
oauth = { storage = "file", key = "kimi-code", oauthHost = "https://auth.kimi.example" }
apiKey = ""
type = "kimi"
baseUrl = "https://api.kimi.example/v1"

[providers.` + unreferencedName + `]
type = "openai"
api_key_env = "OPENAI_API_KEY"
`
	one := writeFile(t, filepath.Join(t.TempDir(), configFile), userConfig)
	other := writeFile(t, filepath.Join(t.TempDir(), configFile), reordered)
	a, err := readOwnedConfig(one)
	if err != nil {
		t.Fatal(err)
	}
	b, err := readOwnedConfig(other)
	if err != nil {
		t.Fatal(err)
	}
	x, _ := a.bytes()
	y, _ := b.bytes()
	if !bytes.Equal(x, y) {
		t.Errorf("the same tables in another order give other bytes.\nfirst:\n%s\nother:\n%s", x, y)
	}
	if !reflect.DeepEqual(b, wantOwned()) {
		t.Errorf("the reordered file reads as\n%+v\nwant\n%+v", b, wantOwned())
	}
}

// TestOwnedConfigDefaultModelIsTheUsers: the default model of the file
// of brigada's own is the user's when it names a copied record, and is
// omitted otherwise — never another record's key.
func TestOwnedConfigDefaultModelIsTheUsers(t *testing.T) {
	cases := map[string]string{
		"the user's, naming a record": `default_model = "kimi-code/k3"` + wiring,
		"absent":                      wiring,
		"naming no record":            `default_model = "gone/model"` + wiring,
		"blank":                       `default_model = "  "` + wiring,
	}
	for name, config := range cases {
		path := writeFile(t, filepath.Join(t.TempDir(), configFile), config)
		got, err := readOwnedConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data, _ := got.bytes()
		var doc table
		if err := toml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s: the file of brigada's own is not TOML: %v", name, err)
		}
		want, wantOK := "", false
		if name == "the user's, naming a record" {
			want, wantOK = "kimi-code/k3", true
		}
		if v, ok := doc["default_model"]; ok != wantOK || ok && v != want {
			t.Errorf("%s: default_model = %v (%v), want %q (%v)", name, v, ok, want, wantOK)
		}
	}
}

// wiring is the least [models] and [providers] a configuration needs.
const wiring = `
[providers."managed:kimi-code"]
type = "kimi"
api_key = ""

[models."kimi-code/k3"]
provider = "managed:kimi-code"
model = "k3"
max_context_size = 262144
`

// TestOwnedConfigWithoutWiring: no config.toml, an empty one and one
// holding nothing of the wiring each give the same file — the header
// alone, a valid configuration naming no model — so that the CLI's own
// environment overlay (KIMI_MODEL_NAME) decides the model as it would
// on the user's file.
func TestOwnedConfigWithoutWiring(t *testing.T) {
	absent := filepath.Join(t.TempDir(), configFile)
	empty := writeFile(t, filepath.Join(t.TempDir(), configFile), " \n\t\n")
	decoysOnly := writeFile(t, filepath.Join(t.TempDir(), configFile), decoyConfig)
	var want []byte
	for name, path := range map[string]string{"absent": absent, "empty": empty, "decoys only": decoysOnly} {
		got, err := readOwnedConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data, err := got.bytes()
		if err != nil {
			t.Fatal(err)
		}
		if want == nil {
			want = data
		}
		if !bytes.Equal(data, want) || !bytes.Equal(data, []byte(ownedHeader)) {
			t.Errorf("%s: the file of brigada's own is %q, want the header alone", name, data)
		}
		var doc table
		if err := toml.Unmarshal(data, &doc); err != nil || len(doc) != 0 {
			t.Errorf("%s: the file of brigada's own reads as %v, %v; want an empty configuration", name, doc, err)
		}
	}
}

// TestOwnedConfigRefusesWhatItCannotRead: a config.toml that is not
// TOML fails with the path, the kind and the position, and a whitelisted
// field of another type with the key and the type it was to have; no
// message carries a value of the file.
func TestOwnedConfigRefusesWhatItCannotRead(t *testing.T) {
	const secret = "kimi-test-value-must-stay-in-the-file"
	cases := map[string]string{
		"not TOML": `default_model = "kimi-code/k3"
api_key = ` + secret + `
[[hooks
`,
		"a string where an integer": `default_model = "kimi-code/k3"

[models."kimi-code/k3"]
provider = "kimi"
max_context_size = "` + secret + `"
`,
		"a number where a string":   "default_model = " + secret + "\n",
		"a number in a string list": "[models.\"kimi-code/k3\"]\ncapabilities = [1, 2]\n",
		"a string where a model":    "[models]\nk3 = \"" + secret + "\"\n",
		"a string where a provider a model names": `default_model = "kimi-code/k3"

[models."kimi-code/k3"]
provider = "kimi"
[providers]
kimi = "` + secret + `"
`,
	}
	for name, config := range cases {
		path := writeFile(t, filepath.Join(t.TempDir(), "config with a "+strings.ReplaceAll(name, " ", "-")+".toml"), config)
		_, err := readOwnedConfig(path)
		if err == nil {
			t.Errorf("%s: read a configuration that cannot be read", name)
			continue
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("%s: the failure %q does not name the path", name, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the failure %q carries a value of the file", name, err)
		}
		if name == "not TOML" && !strings.Contains(err.Error(), "is not TOML: a parse error at line ") {
			t.Errorf("%s: the failure %q names neither the kind nor the position", name, err)
		}
		if name == "a string where an integer" && !strings.Contains(err.Error(), "max_context_size is not an integer") {
			t.Errorf("%s: the failure %q names neither the key nor the type", name, err)
		}
	}
}

// TestWriteFileAtomic: a file holding the bytes already is left as it
// is; anything else there is replaced whole, by a rename — a link at
// the path included, whose target is never touched — with mode 0600.
func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := writeFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the file has mode %v, want 0600", info.Mode().Perm())
	}
	// The same bytes: nothing is written.
	if err := writeFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if again, err := os.Stat(path); err != nil || !os.SameFile(info, again) || !again.ModTime().Equal(info.ModTime()) {
		t.Errorf("the file was written again though it held the bytes (%v)", err)
	}
	// Other bytes, and a file left corrupt, are replaced whole.
	for _, before := range []string{"", "garbage that is no toml at all \x00\xff"} {
		if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeFileAtomic(path, []byte("two")); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != "two" {
			t.Errorf("the file holds %q, want %q", got, "two")
		}
	}
	// A link at the path: replaced, its target untouched.
	target := writeFile(t, filepath.Join(dir, "target"), "the user's own")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("three")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSymlink != 0 {
		t.Errorf("the path is still a link (%v)", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "the user's own" {
		t.Errorf("the link's target holds %q, want it untouched", got)
	}
	// Nothing else is left in the directory.
	if names := homeNames(t, dir); len(names) != 2 {
		t.Errorf("the directory holds %v, want the file and the target alone", names)
	}
}

// TestWriteOwnedHomeRemovesTheStalePolicy: the policy.toml an earlier
// build wrote into the home of brigada's own is gone after the home is
// written — a file, or a link, whose target stays — and the user's own
// policy.toml is untouched.
func TestWriteOwnedHomeRemovesTheStalePolicy(t *testing.T) {
	home, user := t.TempDir(), t.TempDir()
	userConfigPath := writeFile(t, filepath.Join(user, configFile), userConfig)
	userPolicy := writeFile(t, filepath.Join(user, stalePolicyFile), "# the user's own policy\n")
	target := writeFile(t, filepath.Join(t.TempDir(), "a policy elsewhere"), "a policy\n")

	stale := writeFile(t, filepath.Join(home, stalePolicyFile), "# an earlier build of brigada\n")
	if err := writeOwnedHome(home, user); err != nil {
		t.Fatal(err)
	}
	assertAbsentName(t, stale)
	if got, _ := os.ReadFile(userPolicy); string(got) != "# the user's own policy\n" {
		t.Errorf("the user's own policy.toml holds %q, want it untouched", got)
	}
	want, _ := os.ReadFile(filepath.Join(home, configFile))

	if err := os.Symlink(target, stale); err != nil {
		t.Fatal(err)
	}
	if err := writeOwnedHome(home, user); err != nil {
		t.Fatal(err)
	}
	assertAbsentName(t, stale)
	if got, _ := os.ReadFile(target); string(got) != "a policy\n" {
		t.Errorf("the stale link's target holds %q, want it untouched", got)
	}
	if got, _ := os.ReadFile(filepath.Join(home, configFile)); !bytes.Equal(got, want) {
		t.Errorf("the file of brigada's own changed between two builds on the same user's file")
	}
	if names := homeNames(t, home); !reflect.DeepEqual(names, []string{configFile}) {
		t.Errorf("the home of brigada's own holds %v, want config.toml alone", names)
	}
	if _, err := os.Stat(userConfigPath); err != nil {
		t.Errorf("the user's config.toml: %v", err)
	}
}

// TestWriteOwnedHomeConcurrent: twenty builders at once on two different
// user files, in one home, never leave a file that is not exactly one of
// the two — never a half-written one — and the home ends holding the
// bytes of the last build.
func TestWriteOwnedHomeConcurrent(t *testing.T) {
	home := t.TempDir()
	one := writeFile(t, filepath.Join(t.TempDir(), configFile), `default_model = "kimi-code/k3"`+wiring)
	other := writeFile(t, filepath.Join(t.TempDir(), configFile), `default_model = "kimi-code/k2"`+wiring)
	a, err := readOwnedConfig(one)
	if err != nil {
		t.Fatal(err)
	}
	b, err := readOwnedConfig(other)
	if err != nil {
		t.Fatal(err)
	}
	bytesA, _ := a.bytes()
	bytesB, _ := b.bytes()
	if bytes.Equal(bytesA, bytesB) {
		t.Fatal("the two user files give the same bytes; the test would prove nothing")
	}
	homes := []string{filepath.Dir(one), filepath.Dir(other)}
	want := [][]byte{bytesA, bytesB}

	var builders, readers sync.WaitGroup
	var done atomic.Bool
	const n = 20
	for range n {
		builders.Add(1)
		go func() {
			defer builders.Done()
			for i := range 25 {
				if err := writeOwnedHome(home, homes[i%2]); err != nil {
					t.Errorf("build: %v", err)
					return
				}
			}
		}()
	}
	path := filepath.Join(home, configFile)
	var reads atomic.Int64
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for !done.Load() {
				data, err := os.ReadFile(path)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					t.Errorf("read: %v", err)
					return
				}
				reads.Add(1)
				if !bytes.Equal(data, want[0]) && !bytes.Equal(data, want[1]) {
					t.Errorf("a read beside the builders got a file that is neither of the two:\n%s", data)
					return
				}
			}
		}()
	}
	builders.Wait()
	done.Store(true)
	readers.Wait()
	if reads.Load() == 0 {
		t.Error("no read happened beside the builders; the test proved nothing")
	}
	if err := writeOwnedHome(home, homes[0]); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, bytesA) {
		t.Errorf("after the builders the file is not the one of the last build:\n%s", got)
	}
}
