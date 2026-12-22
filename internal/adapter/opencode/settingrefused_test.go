package opencode

// An OPENCODE_CONFIG_CONTENT the merge cannot read refuses the job before
// the CLI starts, from the environment and from env.opencode alike: the
// typed error's Text leads with the way back, then the detail and the
// place the value came from, and never prints the value. Empty or only
// spaces counts as not set.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// unreadableValues are OPENCODE_CONFIG_CONTENT values the merge refuses,
// each with the detail a refusal names. "topsecret9" marks what the Text
// must never print.
var unreadableValues = []struct {
	name, value, detail string
}{
	{"comment", "// mine\n{\"provider\":{\"key\":\"topsecret9\"}}", "not valid JSON (comments and trailing commas are not accepted)"},
	{"trailing comma", "{\"provider\":{\"key\":\"topsecret9\"},}", "not valid JSON (comments and trailing commas are not accepted)"},
	{"cut short", "{\"provider\":", "not valid JSON (comments and trailing commas are not accepted)"},
	{"null", "null", "not a JSON object"},
	{"list", "[\"a\"]", "not a JSON object"},
	{"number", "7", "not a JSON object"},
	{"boolean", "true", "not a JSON object"},
	{"string", "\"deny\"", "not a JSON object"},
}

// refusedKinds are the headless job kinds built through Command; the
// attached chat is covered through AttachCommand below.
func refusedKinds(config string) []struct {
	name string
	job  adapter.Job
} {
	return []struct {
		name string
		job  adapter.Job
	}{
		{"worker", adapter.Job{Permission: "allow"}},
		{"review", adapter.Job{Review: true, Permission: "ask"}},
		{"foreman", adapter.Job{Kind: adapter.JobForeman, MCPConfig: config}},
	}
}

// wantSettingError asserts err is the refusal of OPENCODE_CONFIG_CONTENT
// with exactly the Text wanted, and that the Text never prints the value.
func wantSettingError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("no refusal")
	}
	var se *adapter.SettingError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want a SettingError", err)
	}
	if se.Var != "OPENCODE_CONFIG_CONTENT" || se.Text != want {
		t.Errorf("refusal = %q, %q\nwant %q, %q", se.Var, se.Text, "OPENCODE_CONFIG_CONTENT", want)
	}
	if strings.Contains(se.Text, "topsecret9") {
		t.Errorf("the Text prints the value: %q", se.Text)
	}
}

// TestCommandRefusesUnreadableConfigContent: a value from the environment
// that is not a JSON object as the merge reads it — a comment or a
// trailing comma that opencode itself accepts, null, a scalar, a list —
// refuses every kind of job before the CLI starts, the way back first and
// under 40 bytes, the detail after it, the environment named.
func TestCommandRefusesUnreadableConfigContent(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	if len(wayBackJob) >= 40 {
		t.Fatalf("the way back %q is not under 40 bytes", wayBackJob)
	}
	for _, tc := range unreadableValues {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENCODE_CONFIG_CONTENT", tc.value)
			for _, kind := range refusedKinds(config) {
				t.Run(kind.name, func(t *testing.T) {
					_, err := (&Adapter{}).Command(kind.job, t.TempDir(), "")
					wantSettingError(t, err, wayBackJob+tc.detail+", "+sourceEnv)
				})
			}
		})
	}
}

// TestCommandEmptyConfigContentCountsAsNotSet: empty or only spaces is
// not set — the job builds, and the document carries no ambient keys.
func TestCommandEmptyConfigContentCountsAsNotSet(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	for _, value := range []string{"", "   ", "\n\t "} {
		t.Setenv("OPENCODE_CONFIG_CONTENT", value)
		cmd, err := (&Adapter{}).Command(adapter.Job{Permission: "allow"}, t.TempDir(), "")
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		allowScope := workerScope("allow", `"deny"`)
		want := contentJSON(workerAgentsJSON(allowScope), allowScope, "")
		if got := contentsOf(cmd.Env); !slices.Equal(got, []string{want}) {
			t.Errorf("%q: content = %q, want %q", value, got, want)
		}
	}
}

// TestMergeHarnessEnvRefusesUnreadableConfigContent: a configured value
// (env.opencode.OPENCODE_CONFIG_CONTENT) that cannot be read refuses the
// job the same way, naming the machine configuration as its place — even
// when the environment built a good document.
func TestMergeHarnessEnvRefusesUnreadableConfigContent(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	for _, tc := range unreadableValues {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range refusedKinds(config) {
				t.Run(kind.name, func(t *testing.T) {
					a := &Adapter{}
					cmd, err := a.Command(kind.job, t.TempDir(), "")
					if err != nil {
						t.Fatal(err)
					}
					_, err = a.MergeHarnessEnv(kind.job, cmd.Env, []string{"OPENCODE_CONFIG_CONTENT=" + tc.value})
					wantSettingError(t, err, wayBackJob+tc.detail+", "+sourceConfigured)
				})
			}
		})
	}
}

// TestRefusalNamesTheRightPlaceWhenBothAreSet: an unreadable value in the
// environment is refused by Command — which cannot see the configured
// value that would take its place — and names the environment; a good
// environment with an unreadable configured value is refused by
// MergeHarnessEnv and names the machine configuration. An empty or
// whitespace configured value counts as not set and leaves the
// environment's document in force, with brigada's rules.
func TestRefusalNamesTheRightPlaceWhenBothAreSet(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	const good = `{"provider":{"p":{}},"permission":{"read":"allow"}}`
	a := &Adapter{}
	worker := adapter.Job{Permission: "allow"}

	t.Setenv("OPENCODE_CONFIG_CONTENT", "{\"provider\":{\"key\":\"topsecret9\"},}")
	_, err := a.Command(worker, t.TempDir(), "")
	wantSettingError(t, err, wayBackJob+"not valid JSON (comments and trailing commas are not accepted), "+sourceEnv)

	t.Setenv("OPENCODE_CONFIG_CONTENT", good)
	cmd, err := a.Command(worker, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.MergeHarnessEnv(worker, cmd.Env, []string{"OPENCODE_CONFIG_CONTENT=null"})
	wantSettingError(t, err, wayBackJob+"not a JSON object, "+sourceConfigured)

	merged, err := a.MergeHarnessEnv(worker, cmd.Env, []string{"OTHER=1", "OPENCODE_CONFIG_CONTENT=", "OPENCODE_CONFIG_CONTENT=   "})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := contentsOf(merged), contentsOf(cmd.Env); !slices.Equal(got, want) || !slices.Contains(merged, "OTHER=1") {
		t.Errorf("content = %q, want Command's document alone with OTHER=1 among %q", got, merged)
	}
}

// wrongPermissions are permission values a worker's or a review's merge
// refuses: anything but one of the three rule names or an object of
// rules.
var wrongPermissions = []string{`"yolo"`, `["allow"]`, `7`, `true`}

// permissionDetail is the refusal detail of a wrong permission value.
const permissionDetail = `permission is not "allow", "ask", "deny" or an object of rules`

// TestWorkerReviewRefuseWrongPermission: inside the value, a permission
// that is not "allow", "ask", "deny" or an object of rules — an unknown
// string, a list, a number, a boolean — refuses a worker and a review,
// from the environment and from the configuration alike, the way back
// first; null counts as not set and the job builds.
func TestWorkerReviewRefuseWrongPermission(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	for _, place := range []struct {
		name       string
		apply      func(t *testing.T, a *Adapter, job adapter.Job, value string) error
		wantSource string
	}{
		{"environment", func(t *testing.T, a *Adapter, job adapter.Job, value string) error {
			t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":`+value+`}`)
			_, err := a.Command(job, t.TempDir(), "")
			return err
		}, sourceEnv},
		{"configured", func(t *testing.T, a *Adapter, job adapter.Job, value string) error {
			cmd, err := a.Command(job, t.TempDir(), "")
			if err != nil {
				return err
			}
			_, err = a.MergeHarnessEnv(job, cmd.Env, []string{`OPENCODE_CONFIG_CONTENT={"permission":` + value + `}`})
			return err
		}, sourceConfigured},
	} {
		t.Run(place.name, func(t *testing.T) {
			for _, job := range []struct {
				name string
				job  adapter.Job
			}{
				{"worker", adapter.Job{Permission: "allow"}},
				{"review", adapter.Job{Review: true, Permission: "allow"}},
			} {
				t.Run(job.name, func(t *testing.T) {
					for _, value := range wrongPermissions {
						err := place.apply(t, &Adapter{}, job.job, value)
						wantSettingError(t, err, wayBackJob+permissionDetail+", "+place.wantSource)
					}
					if err := place.apply(t, &Adapter{}, job.job, "null"); err != nil {
						t.Fatalf("permission null: %v", err)
					}
				})
			}
		})
	}
}

// TestPermissionStringShorthandOrder: "allow", "ask" and "deny" read as
// {"*": ...}, placed before brigada's own keys — a named tool takes the
// job's rule, any other tool the shorthand's — from the environment and
// from the configuration alike.
func TestPermissionStringShorthandOrder(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	allowScope := workerScope("allow", `"deny"`)
	mergedWant := `{"*":"%s",` + strings.TrimPrefix(allowScope, "{")
	for _, place := range []struct {
		name string
		env  func(t *testing.T, value string) []string
	}{
		{"environment", func(t *testing.T, value string) []string {
			t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":"`+value+`"}`)
			cmd, err := (&Adapter{}).Command(adapter.Job{Permission: "allow"}, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			return cmd.Env
		}},
		{"configured", func(t *testing.T, value string) []string {
			a := &Adapter{}
			cmd, err := a.Command(adapter.Job{Permission: "allow"}, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			env, err := a.MergeHarnessEnv(adapter.Job{Permission: "allow"}, cmd.Env, []string{`OPENCODE_CONFIG_CONTENT={"permission":"` + value + `"}`})
			if err != nil {
				t.Fatal(err)
			}
			return env
		}},
	} {
		t.Run(place.name, func(t *testing.T) {
			for _, rule := range []string{"allow", "ask", "deny"} {
				content := contentMap(t, place.env(t, rule))
				if got := string(content["permission"]); got != fmt.Sprintf(mergedWant, rule) {
					t.Errorf("%s: permission = %s, want the shorthand first", rule, got)
				}
				rules := append(slices.Clone(buildAgentRules), scopeRules(t, string(content["permission"]))...)
				if got := scopeEffect(rules, "shell", "*"); got != "allow" {
					t.Errorf("%s: shell = %s, want the job's allow as the last match", rule, got)
				}
				if got := scopeEffect(rules, "zzz", "*"); got != rule {
					t.Errorf("%s: zzz = %s, want the shorthand", rule, got)
				}
			}
		})
	}
}

// TestOwnedKindsDropWrongPermission: for a foreman turn and an attached
// chat, whatever stands at permission inside the value is dropped
// on purpose, whatever its shape — no refusal, the scope brigada's own.
func TestOwnedKindsDropWrongPermission(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	chatScope := ownedScope(`"deny"`, `"deny"`, "allow")
	for _, value := range append(slices.Clone(wrongPermissions), "null") {
		for _, kind := range []struct {
			name string
			job  adapter.Job
		}{
			{"foreman", adapter.Job{Kind: adapter.JobForeman, MCPConfig: config}},
		} {
			t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":`+value+`,"provider":{"p":{}}}`)
			cmd, err := (&Adapter{}).Command(kind.job, t.TempDir(), "")
			if err != nil {
				t.Fatalf("%s %s: %v", kind.name, value, err)
			}
			var content map[string]json.RawMessage
			if err := json.Unmarshal([]byte(contentsOf(cmd.Env)[0]), &content); err != nil {
				t.Fatal(err)
			}
			if got := string(content["permission"]); got != foremanScope {
				t.Errorf("%s %s: permission = %s, want brigada's own", kind.name, value, got)
			}
			if got := string(content["provider"]); got != `{"p":{}}` {
				t.Errorf("%s %s: provider = %s, want it kept", kind.name, value, got)
			}
		}
		// The attached chat: dropped as well.
		t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":`+value+`}`)
		cmd, err := (&Adapter{}).AttachCommand(adapter.Job{Kind: adapter.JobForeman, MCPConfig: config}, t.TempDir(), "", "")
		if err != nil {
			t.Fatalf("attach %s: %v", value, err)
		}
		var content map[string]json.RawMessage
		if err := json.Unmarshal([]byte(contentsOf(cmd.Env)[0]), &content); err != nil {
			t.Fatal(err)
		}
		if got := string(content["permission"]); got != chatScope {
			t.Errorf("attach %s: permission = %s, want the chat scope", value, got)
		}
	}
}

// TestAttachRefusesUnreadableConfigContent: an attach reads the user's
// own shell when it starts, so its refusal names no restart: the Text
// holds the detail alone. Empty counts as not set and the chat builds.
func TestAttachRefusesUnreadableConfigContent(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	chat := adapter.Job{Kind: adapter.JobForeman, MCPConfig: config}
	for _, tc := range unreadableValues {
		t.Setenv("OPENCODE_CONFIG_CONTENT", tc.value)
		_, err := (&Adapter{}).AttachCommand(chat, t.TempDir(), "", "")
		wantSettingError(t, err, tc.detail+", "+sourceEnv)
		if err != nil && strings.Contains(err.Error(), "restart") {
			t.Errorf("the attach's Text names a restart: %v", err)
		}
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", "  ")
	if _, err := (&Adapter{}).AttachCommand(chat, t.TempDir(), "", ""); err != nil {
		t.Fatalf("empty: %v", err)
	}
}
