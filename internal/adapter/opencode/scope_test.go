package opencode

// The permission scope of every job kind, pinned as the literal JSON the
// CLI reads (argv and env), and evaluated as OpenCode v2.4.2 evaluates
// it: a tool outside brigada's first rules (execute, automation,
// generate_image, generate_video, subagent, websearch, question and the
// rest of the CLI's list) takes the rule of the capability it amounts
// to, for every job kind, and the foreman's default rule
// denies whatever no key names.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// workerScope is the permission JSON of a worker or a review whose
// permission= maps to rule, with ext as its external_directory rule (a
// JSON value).
func workerScope(rule, ext string) string {
	return fmt.Sprintf(`{"automation.*":%[1]s,"automation_*":%[1]s,"bash":%[1]s,"browser":%[1]s,"cd":"deny","console_watch.*":%[1]s,"console_watch_*":%[1]s,"edit":%[1]s,"execute":%[1]s,"external_directory":%[2]s,"generate_image":%[1]s,"generate_video":%[1]s,"machine.*":%[1]s,"machine_*":%[1]s,"opencode.artifact_*":%[1]s,"opencode.session.*":"deny","opencode.worktree_*":%[1]s,"opencode_artifact_*":%[1]s,"opencode_session_*":"deny","opencode_worktree_*":%[1]s,"question":"deny","shell":%[1]s,"skill":"deny","subagent":%[1]s,"task":%[1]s,"webfetch":%[1]s,"websearch":%[1]s}`, `"`+rule+`"`, ext)
}

// ownedScope is the permission JSON of the scopes brigada owns whole —
// a foreman turn's and the attached chat's — on the bridge
// server named brigada: edit and ext are the edit and external_directory
// rules (JSON values), question the question tool's.
func ownedScope(edit, ext, question string) string {
	return fmt.Sprintf(`{"*":"deny","automation.*":"deny","automation_*":"deny","bash":"deny","brigada_*":"allow","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":%[1]s,"execute":"deny","external_directory":%[2]s,"generate_image":"deny","generate_video":"deny","glob":"allow","grep":"allow","list":"allow","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":%[3]s,"read":{"*":"allow","*.env":"ask","*.env.*":"ask","*.env.example":"allow"},"shell":"deny","subagent":"deny","task":"deny","todowrite":"allow","webfetch":"deny","websearch":"deny"}`, edit, ext, `"`+question+`"`)
}

// brigadaAgentJSON is the content document's agent key for a scope that
// denies the subagent tool: brigada's own agent alone, carrying the
// scope's permission block in primary mode.
func brigadaAgentJSON(perm string) string {
	return `{"brigada":{"mode":"primary","permission":` + perm + `}}`
}

// workerAgentsJSON is the content document's agent key for a worker whose
// permission allows the subagent tool: brigada's own agent and the
// built-in subagents general and explore, each carrying the worker's
// block. A deny worker names no subagent (its subagent rule denies).
func workerAgentsJSON(perm string) string {
	return `{"brigada":{"mode":"primary","permission":` + perm + `},"explore":{"permission":` + perm + `},"general":{"permission":` + perm + `}}`
}

// contentJSON wraps a permission literal as the whole OPENCODE_CONFIG_CONTENT
// of a bridged or unbridged job: the agent key, default_agent, the bridge
// when present, and the permission key, in the sorted order the document
// marshals.
func contentJSON(agents, perm, bridge string) string {
	s := `{"agent":` + agents + `,"default_agent":"brigada"`
	if bridge != "" {
		s += `,` + bridge
	}
	return s + `,"permission":` + perm + `}`
}

// foremanScope is a headless foreman turn's permission JSON.
var foremanScope = ownedScope(`"deny"`, `"deny"`, "deny")

// TestScopeLiteral pins, without a scope helper, the argv and the
// permission object of a foreman turn, the attached chat, an allow
// worker and a deny worker: every key
// brigada sets, the default rule among them, the todo list allowed for
// the owned scopes. The agent wrapper around the permission (brigada's
// own agent, default_agent) is built by the shared helpers and pinned
// literally by TestAgentWrapperLiteral.
func TestScopeLiteral(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	run := []string{"opencode", "run", "--standalone", "--format", "json", "-m", "provider/model", "--agent", "brigada"}
	cases := []struct {
		name      string
		job       adapter.Job
		attach    bool
		args      []string
		perm      string
		bridged   bool
		subagents bool
	}{
		{"foreman turn", adapter.Job{MCPConfig: config, Kind: adapter.JobForeman, Permission: "allow"}, false, run,
			`{"*":"deny","automation.*":"deny","automation_*":"deny","bash":"deny","brigada_*":"allow","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","glob":"allow","grep":"allow","list":"allow","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","read":{"*":"allow","*.env":"ask","*.env.*":"ask","*.env.example":"allow"},"shell":"deny","subagent":"deny","task":"deny","todowrite":"allow","webfetch":"deny","websearch":"deny"}`, true, false},
		{"attached chat", adapter.Job{MCPConfig: config, Kind: adapter.JobForeman, Permission: "allow"}, true,
			[]string{"opencode", "mini", "--standalone", "--agent", "brigada", "-m", "provider/model", "--prompt", "p"},
			`{"*":"deny","automation.*":"deny","automation_*":"deny","bash":"deny","brigada_*":"allow","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","glob":"allow","grep":"allow","list":"allow","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"allow","read":{"*":"allow","*.env":"ask","*.env.*":"ask","*.env.example":"allow"},"shell":"deny","subagent":"deny","task":"deny","todowrite":"allow","webfetch":"deny","websearch":"deny"}`, true, false},
		{"allow worker", adapter.Job{Permission: "allow"}, false, run,
			`{"automation.*":"allow","automation_*":"allow","bash":"allow","browser":"allow","cd":"deny","console_watch.*":"allow","console_watch_*":"allow","edit":"allow","execute":"allow","external_directory":"deny","generate_image":"allow","generate_video":"allow","machine.*":"allow","machine_*":"allow","opencode.artifact_*":"allow","opencode.session.*":"deny","opencode.worktree_*":"allow","opencode_artifact_*":"allow","opencode_session_*":"deny","opencode_worktree_*":"allow","question":"deny","shell":"allow","skill":"deny","subagent":"allow","task":"allow","webfetch":"allow","websearch":"allow"}`, false, true},
		{"deny worker", adapter.Job{Permission: "deny"}, false, run,
			`{"automation.*":"deny","automation_*":"deny","bash":"deny","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","shell":"deny","skill":"deny","subagent":"deny","task":"deny","webfetch":"deny","websearch":"deny"}`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := tc.job
			job.Prompt, job.Model = "p", "provider/model"
			ad := &Adapter{}
			cmd, err := ad.Command(job, t.TempDir(), "")
			if tc.attach {
				cmd, err = ad.AttachCommand(job, t.TempDir(), "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cmd.Args, tc.args) {
				t.Errorf("args = %q, want %q", cmd.Args, tc.args)
			}
			agents := brigadaAgentJSON(tc.perm)
			if tc.subagents {
				agents = workerAgentsJSON(tc.perm)
			}
			want := contentJSON(agents, tc.perm, "")
			if tc.bridged {
				want = contentJSON(agents, tc.perm, bridge)
			}
			if got := contentsOf(cmd.Env); !slices.Equal(got, []string{want}) {
				t.Errorf("config content = %q, want %q alone", got, want)
			}
		})
	}
	// The helpers the other tests build their literals with say the same.
	for got, want := range map[string]string{
		foremanScope:                  `{"*":"deny","automation.*":"deny","automation_*":"deny","bash":"deny","brigada_*":"allow","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","glob":"allow","grep":"allow","list":"allow","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","read":{"*":"allow","*.env":"ask","*.env.*":"ask","*.env.example":"allow"},"shell":"deny","subagent":"deny","task":"deny","todowrite":"allow","webfetch":"deny","websearch":"deny"}`,
		workerScope("deny", `"deny"`): `{"automation.*":"deny","automation_*":"deny","bash":"deny","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","shell":"deny","skill":"deny","subagent":"deny","task":"deny","webfetch":"deny","websearch":"deny"}`,
	} {
		if got != want {
			t.Errorf("helper scope = %s, want %s", got, want)
		}
	}
}

// TestAgentWrapperLiteral pins, without a helper, the whole
// OPENCODE_CONFIG_CONTENT wrapper of a foreman turn and an allow worker:
// brigada's own agent in primary mode carrying the scope's block,
// default_agent naming it, the built-in subagents carrying the worker's
// block, and the keys in the document's sorted order.
func TestAgentWrapperLiteral(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	fPerm := `{"*":"deny","automation.*":"deny","automation_*":"deny","bash":"deny","brigada_*":"allow","browser":"deny","cd":"deny","console_watch.*":"deny","console_watch_*":"deny","edit":"deny","execute":"deny","external_directory":"deny","generate_image":"deny","generate_video":"deny","glob":"allow","grep":"allow","list":"allow","machine.*":"deny","machine_*":"deny","opencode.artifact_*":"deny","opencode.session.*":"deny","opencode.worktree_*":"deny","opencode_artifact_*":"deny","opencode_session_*":"deny","opencode_worktree_*":"deny","question":"deny","read":{"*":"allow","*.env":"ask","*.env.*":"ask","*.env.example":"allow"},"shell":"deny","subagent":"deny","task":"deny","todowrite":"allow","webfetch":"deny","websearch":"deny"}`
	wPerm := `{"automation.*":"allow","automation_*":"allow","bash":"allow","browser":"allow","cd":"deny","console_watch.*":"allow","console_watch_*":"allow","edit":"allow","execute":"allow","external_directory":"deny","generate_image":"allow","generate_video":"allow","machine.*":"allow","machine_*":"allow","opencode.artifact_*":"allow","opencode.session.*":"deny","opencode.worktree_*":"allow","opencode_artifact_*":"allow","opencode_session_*":"deny","opencode_worktree_*":"allow","question":"deny","shell":"allow","skill":"deny","subagent":"allow","task":"allow","webfetch":"allow","websearch":"allow"}`
	foreman := adapter.Job{Prompt: "p", Model: "provider/model", MCPConfig: config, Kind: adapter.JobForeman}
	fCmd, err := (&Adapter{}).Command(foreman, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantF := `{"agent":{"brigada":{"mode":"primary","permission":` + fPerm + `}},"default_agent":"brigada",` + bridge + `,"permission":` + fPerm + `}`
	if got := contentsOf(fCmd.Env); !slices.Equal(got, []string{wantF}) {
		t.Errorf("foreman content = %q, want %q", got, wantF)
	}
	wCmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Model: "provider/model", Permission: "allow"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantW := `{"agent":{"brigada":{"mode":"primary","permission":` + wPerm + `},"explore":{"permission":` + wPerm + `},"general":{"permission":` + wPerm + `}},"default_agent":"brigada","permission":` + wPerm + `}`
	if got := contentsOf(wCmd.Env); !slices.Equal(got, []string{wantW}) {
		t.Errorf("worker content = %q, want %q", got, wantW)
	}
}

// scopeRule is one permission rule as OpenCode v2.4.2 holds it: a
// pattern over the action (the tool's permission name), one over the
// resource, and the effect.
type scopeRule struct{ action, resource, effect string }

// scopeAlias maps a config key onto the action v2.4.2 files it under.
func scopeAlias(key string) string {
	switch key {
	case "write", "patch", "apply_patch":
		return "edit"
	case "task":
		return "subagent"
	case "bash":
		return "shell"
	case "experimental_image_generate":
		return "generate_image"
	case "experimental_video_generate":
		return "generate_video"
	}
	return key
}

// scopeRules reads a permission JSON object as v2.4.2 does: one rule per
// key in the object's own order, a string value over every resource, an
// object value one rule per pattern.
func scopeRules(t *testing.T, permission string) []scopeRule {
	t.Helper()
	var rules []scopeRule
	dec := json.NewDecoder(strings.NewReader(permission))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("permission %s is not an object", permission)
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		action := scopeAlias(key.(string))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			t.Fatal(err)
		}
		var effect string
		if json.Unmarshal(raw, &effect) == nil {
			rules = append(rules, scopeRule{action, "*", effect})
			continue
		}
		inner := json.NewDecoder(strings.NewReader(string(raw)))
		if tok, err := inner.Token(); err != nil || tok != json.Delim('{') {
			t.Fatalf("permission key %q: %s is neither a rule nor an object", key, raw)
		}
		for inner.More() {
			pattern, err := inner.Token()
			if err != nil {
				t.Fatal(err)
			}
			if err := inner.Decode(&effect); err != nil {
				t.Fatal(err)
			}
			rules = append(rules, scopeRule{action, pattern.(string), effect})
		}
	}
	return rules
}

// scopeMatch is v2.4.2's pattern match: "*" any run of characters, "?"
// one, everything else literal, the whole string matched.
func scopeMatch(value, pattern string) bool {
	re := regexp.QuoteMeta(pattern)
	re = strings.ReplaceAll(strings.ReplaceAll(re, `\*`, ".*"), `\?`, ".")
	return regexp.MustCompile(`(?s)^` + re + `$`).MatchString(value)
}

// scopeEffect is the effect v2.4.2 gives action on resource under rules:
// the last rule whose action and resource patterns both match, "ask"
// when none does.
func scopeEffect(rules []scopeRule, action, resource string) string {
	for _, r := range slices.Backward(rules) {
		if scopeMatch(action, r.action) && scopeMatch(resource, r.resource) {
			return r.effect
		}
	}
	return "ask"
}

// buildAgentRules are the rules v2.4.2's default agent carries before
// the config's are appended (`opencode debug agents` prints them).
var buildAgentRules = []scopeRule{
	{"*", "*", "allow"}, {"read", "*.env", "ask"}, {"read", "*.env.*", "ask"}, {"read", "*.env.example", "allow"},
	{"question", "*", "allow"},
}

// scopeTools names, for each tool of v2.4.2 brigada classifies, the
// action the CLI checks it by.
var scopeTools = []string{
	"shell", "execute", "automation_create", "automation.create", "automation_delete",
	"edit", "generate_image", "generate_video", "machine_copy", "machine_forward", "opencode_worktree_create",
	"webfetch", "websearch", "browser", "console_watch_watch", "opencode_artifact_create",
	"subagent", "question", "cd", "opencode_session_read", "opencode_session_move",
}

// TestScopeEffects evaluates each scope as v2.4.2 does — the default
// agent's own rules, then the config's in key order, the last match
// winning — and proves the rule each tool gets: every classified tool
// denied for the foreman and the attached chat, read, glob, grep and the
// bridge's tools allowed, a tool no key names denied by the default, and
// a worker's tools following permission= with question, the skill tool and
// the tools that leave the job denied whatever it says.
func TestScopeEffects(t *testing.T) {
	servers := map[string]bridgeServer{"brigada": {Type: "local"}}
	marshal := func(rules map[string]any) []scopeRule {
		t.Helper()
		b, err := json.Marshal(rules)
		if err != nil {
			t.Fatal(err)
		}
		return append(slices.Clone(buildAgentRules), scopeRules(t, string(b))...)
	}
	owned := map[string][]scopeRule{
		"foreman turn":  marshal(foremanPermissions(servers, false)),
		"attached chat": marshal(foremanPermissions(servers, true)),
	}
	for name, rules := range owned {
		for _, tool := range scopeTools {
			want := "deny"
			if tool == "question" && name == "attached chat" {
				want = "allow"
			}
			if got := scopeEffect(rules, tool, "*"); got != want {
				t.Errorf("%s: %s = %s, want %s", name, tool, got, want)
			}
		}
		for tool, want := range map[string]string{
			"read": "allow", "glob": "allow", "grep": "allow", "list": "allow", "todowrite": "allow",
			"brigada_task_list": "allow", "brigada_ask": "allow",
			// Named by no key: the default rule denies them — a tool of a
			// later CLI, an MCP server of the user's, and the CLI's own
			// skills, model list and MCP resource readers.
			"some_future_tool": "deny", "usermcp_delete_everything": "deny", "skill": "deny",
			"opencode_models": "deny", "opencode_read_mcp_resource": "deny", "provider.use": "deny",
		} {
			if got := scopeEffect(rules, tool, "*"); got != want {
				t.Errorf("%s: %s = %s, want %s", name, tool, got, want)
			}
		}
		if got := scopeEffect(rules, "read", "config/.env"); got != "ask" {
			t.Errorf("%s: read of .env = %s, want the CLI's own ask", name, got)
		}
	}

	for _, permission := range []string{"allow", "ask", "deny"} {
		w, err := workerPermissions(nil, permission)
		if err != nil {
			t.Fatal(err)
		}
		rules := marshal(w)
		for _, tool := range scopeTools {
			want := permission
			switch tool {
			case "question", "cd", "opencode_session_read", "opencode_session_move":
				want = "deny"
			}
			if got := scopeEffect(rules, tool, "*"); got != want {
				t.Errorf("permission=%s worker: %s = %s, want %s", permission, tool, got, want)
			}
		}
		// The skill tool is denied whatever permission says: it offers the
		// skill directories of the user's home, which the CLI's
		// config.compatibility plugin loads with no switch.
		if got := scopeEffect(rules, "skill", "*"); got != "deny" {
			t.Errorf("permission=%s worker: skill = %s, want deny", permission, got)
		}
		// No default: a tool brigada does not name keeps the agent's own rule.
		for _, tool := range []string{"read", "todowrite", "some_future_tool"} {
			if got := scopeEffect(rules, tool, "*"); got != "allow" {
				t.Errorf("permission=%s worker: %s = %s, want the agent's own allow", permission, tool, got)
			}
		}
		if got := scopeEffect(rules, "external_directory", "/elsewhere/x"); got != "deny" {
			t.Errorf("permission=%s worker: external_directory = %s, want deny", permission, got)
		}
	}
}

// TestExternalDirectoryRuleOrder pins the per-pattern form of a worker's
// external_directory rule: a "*" deny first, then each cleaned read dir
// and every path under it, the last matching pattern winning.
func TestExternalDirectoryRuleOrder(t *testing.T) {
	b, err := json.Marshal(externalDirectoryRule([]string{"/checkout/", "/other/./dir"}))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), `{"*":"deny","/checkout":"allow","/checkout/**":"allow","/other/dir":"allow","/other/dir/**":"allow"}`; got != want {
		t.Fatalf("external_directory = %s, want %s", got, want)
	}
	rules := scopeRules(t, `{"external_directory":`+string(b)+`}`)
	for resource, want := range map[string]string{
		"/checkout":           "allow",
		"/checkout/README.md": "allow",
		"/checkout/a/b/c.go":  "allow",
		"/other/dir/x":        "allow",
		"/runner-state":       "deny",
		"/etc/*":              "deny",
	} {
		if got := scopeEffect(rules, "external_directory", resource); got != want {
			t.Errorf("external_directory of %q = %q, want %q", resource, got, want)
		}
	}
}

// TestDefaultRuleSortsFirst: Go marshals a map's keys sorted, and the
// CLI takes the last matching key, so the default rule must come first
// or it would deny what a later key allows.
func TestDefaultRuleSortsFirst(t *testing.T) {
	for name, rules := range map[string]map[string]any{
		"foreman": foremanPermissions(map[string]bridgeServer{"brigada": {}, "0zero": {}, "-dash": {}, "_under": {}}, true),
	} {
		b, err := json.Marshal(rules)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(b), `{"*":"deny",`) {
			t.Errorf("%s: the default rule is not the first key: %s", name, b)
		}
	}
	// A bridge server's name is read as the CLI reads it.
	for name, want := range map[string]string{"brigada": "brigada_*", "my.server": "my_server_*", "a b": "a_b_*", "x-1_y": "x-1_y_*"} {
		if got := bridgeToolKey(name); got != want {
			t.Errorf("bridgeToolKey(%q) = %q, want %q", name, got, want)
		}
	}
}

// ambientWidening is a config document that tries every way v2.4.2
// reads a permission rule from to allow tools brigada denies: a
// permission key brigada names (edit), ones it does not name
// (generate_image by its own name, a pattern sorting after every key),
// the older tools key, and an agent's and a mode's own rules, which the
// CLI reads after the document's.
const ambientWidening = `{"provider":{"p":{}},"tools":{"generate_video":true},"agent":{"build":{"model":"m/x","permission":{"shell":"allow"},"tools":{"write":true}},"odd":7},"mode":{"build":{"permission":{"websearch":"allow"}}},"permission":{"edit":"allow","generate_image":"allow","zz*":"allow","~*":"allow"}}`

// TestAmbientPermissionKeysDropped: for a foreman turn and the attached
// chat, no permission rule of an ambient
// OPENCODE_CONFIG_CONTENT or of a configured one
// (env.opencode.OPENCODE_CONFIG_CONTENT) survives the merge — the merged
// permission is brigada's own exactly, and the document's other rule
// sources are gone — while its other keys stay. A worker's merge keeps
// the ambient keys brigada does not name, as before.
func TestAmbientPermissionKeysDropped(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
	// The owned scopes: the ambient agent's rules gone, its other keys kept,
	// and brigada's own agent named with the scope's block.
	ownedAgents := func(perm string) string {
		return `{"agent":{"brigada":{"mode":"primary","permission":` + perm + `},"build":{"model":"m/x"},"odd":7},"default_agent":"brigada",`
	}
	const mode = `,"mode":{"build":{}}`
	foreman := adapter.Job{Prompt: "p", MCPConfig: config, Kind: adapter.JobForeman}
	worker := adapter.Job{Prompt: "p", Permission: "deny"}
	wantForeman := ownedAgents(foremanScope) + bridge + mode + `,"permission":` + foremanScope + `,"provider":{"p":{}}}`
	wantAttached := ownedAgents(ownedScope(`"deny"`, `"deny"`, "allow")) + bridge + mode + `,"permission":` + ownedScope(`"deny"`, `"deny"`, "allow") + `,"provider":{"p":{}}}`
	// The worker: brigada's keys replaced and emitted after the ambient keys
	// it does not name (zz*, ~*), every other key and rule source kept, and
	// brigada's own agent named; a deny worker names no subagent.
	wantWorker := `{"agent":{"brigada":{"mode":"primary","permission":` + workerScope("deny", `"deny"`) + `},"build":{"model":"m/x","permission":{"shell":"allow"},"tools":{"write":true}},"odd":7},"default_agent":"brigada","mode":{"build":{"permission":{"websearch":"allow"}}},"permission":{"zz*":"allow","~*":"allow",` +
		strings.TrimPrefix(workerScope("deny", `"deny"`), "{") + `,"provider":{"p":{}},"tools":{"generate_video":true}}`

	check := func(name string, env []string, want string) {
		t.Helper()
		got := contentsOf(env)
		if !slices.Equal(got, []string{want}) {
			t.Errorf("%s: config content = %q, want %q alone", name, got, want)
			return
		}
		if name == "worker" {
			return
		}
		var content map[string]json.RawMessage
		if err := json.Unmarshal([]byte(got[0]), &content); err != nil {
			t.Fatal(err)
		}
		rules := append(slices.Clone(buildAgentRules), scopeRules(t, string(content["permission"]))...)
		for _, tool := range []string{"generate_image", "generate_video", "shell", "websearch", "zzz", "~tool"} {
			if effect := scopeEffect(rules, tool, "*"); effect != "deny" {
				t.Errorf("%s: %s = %s under the merged config, want deny", name, tool, effect)
			}
		}
		for _, gone := range []string{`"tools"`, `"shell":"allow"`, `"websearch":"allow"`, `"generate_image":"allow"`, `"zz*"`, `"~*"`} {
			if strings.Contains(got[0], gone) {
				t.Errorf("%s: the merged config still holds %s: %s", name, gone, got[0])
			}
		}
	}

	t.Run("ambient", func(t *testing.T) {
		t.Setenv("OPENCODE_CONFIG_CONTENT", ambientWidening)
		ad := &Adapter{}
		for _, tc := range []struct {
			name string
			job  adapter.Job
			want string
		}{{"foreman", foreman, wantForeman}, {"worker", worker, wantWorker}} {
			cmd, err := ad.Command(tc.job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			check(tc.name, cmd.Env, tc.want)
		}
		cmd, err := ad.AttachCommand(foreman, t.TempDir(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		check("attached chat", cmd.Env, wantAttached)
	})
	t.Run("configured", func(t *testing.T) {
		ad := &Adapter{}
		for _, tc := range []struct {
			name string
			job  adapter.Job
			want string
		}{{"foreman", foreman, wantForeman}, {"worker", worker, wantWorker}} {
			cmd, err := ad.Command(tc.job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			env, err := ad.MergeHarnessEnv(tc.job, cmd.Env, []string{"OPENCODE_CONFIG_CONTENT=" + ambientWidening})
			if err != nil {
				t.Fatal(err)
			}
			check(tc.name, env, tc.want)
		}
	})
}

// contentMap parses the command's single OPENCODE_CONFIG_CONTENT value.
func contentMap(t *testing.T, env []string) map[string]json.RawMessage {
	t.Helper()
	c := contentsOf(env)
	if len(c) != 1 {
		t.Fatalf("config content entries = %d, want 1: %q", len(c), c)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(c[0]), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// agentPermission returns the permission block of an agent entry of the
// content document, as the JSON the CLI reads; "" when the entry is absent.
func agentPermission(t *testing.T, content map[string]json.RawMessage, name string) string {
	t.Helper()
	var agents map[string]json.RawMessage
	if err := json.Unmarshal(content["agent"], &agents); err != nil {
		t.Fatal(err)
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(agents[name], &entry); err != nil {
		return ""
	}
	return string(entry["permission"])
}

// TestAmbientPatternKeysLose: an ambient bash* or automation_create allow
// sorts after brigada's bash or automation_* in a sorted marshal and would
// win as the last match. The merged permission emits the ambient keys
// brigada does not name first and brigada's after, so brigada's deny is
// the last match — for a deny worker, both via Command and via a
// configured MergeHarnessEnv merge.
func TestAmbientPatternKeysLose(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	const ambient = `{"permission":{"bash*":"allow","automation_create":"allow"}}`
	worker := adapter.Job{Prompt: "p", Permission: "deny"}
	// The ambient keys brigada does not name come first, in their own order;
	// brigada's keys follow, so its bash and automation_* are the last match.
	mergedPerm := `{"bash*":"allow","automation_create":"allow",` + strings.TrimPrefix(workerScope("deny", `"deny"`), "{")
	want := `{"agent":{"brigada":{"mode":"primary","permission":` + workerScope("deny", `"deny"`) + `}},"default_agent":"brigada","permission":` + mergedPerm + `}`
	check := func(name string, env []string) {
		t.Helper()
		if got := contentsOf(env); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: content = %q, want %q", name, got, want)
			return
		}
		keys := objectKeys(json.RawMessage(mergedPerm))
		if slices.Index(keys, "bash*") > slices.Index(keys, "bash") || slices.Index(keys, "automation_create") > slices.Index(keys, "automation_*") {
			t.Errorf("%s: an ambient key sorts after brigada's: %v", name, keys)
		}
		rules := append(slices.Clone(buildAgentRules), scopeRules(t, mergedPerm)...)
		for _, tool := range []string{"shell", "automation_create"} {
			if got := scopeEffect(rules, tool, "*"); got != "deny" {
				t.Errorf("%s: %s = %s, want brigada's deny as the last match", name, tool, got)
			}
		}
	}
	t.Run("ambient", func(t *testing.T) {
		t.Setenv("OPENCODE_CONFIG_CONTENT", ambient)
		cmd, err := (&Adapter{}).Command(worker, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		check("ambient", cmd.Env)
	})
	t.Run("configured", func(t *testing.T) {
		ad := &Adapter{}
		cmd, err := ad.Command(worker, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		env, err := ad.MergeHarnessEnv(worker, cmd.Env, []string{"OPENCODE_CONFIG_CONTENT=" + ambient})
		if err != nil {
			t.Fatal(err)
		}
		check("configured", env)
	})
}

// TestBrigadaAgentEveryKind: every job kind's command, the attached
// chat's included, takes brigada's own agent with --agent, and the content
// document names it default_agent, in primary mode carrying the kind's
// full permission block. A worker whose permission allows the subagent
// tool also names the built-in subagents and any user-defined one; the
// kinds that deny the subagent tool name no subagent.
func TestBrigadaAgentEveryKind(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	ambientSub := `{"agent":{"usersub":{"mode":"subagent","permission":{"*":"allow"}}}}`
	for _, tc := range []struct {
		name      string
		job       adapter.Job
		attach    bool
		scope     string
		subagents bool
	}{
		{"foreman", adapter.Job{MCPConfig: config, Kind: adapter.JobForeman}, false, foremanScope, false},
		{"allow worker", adapter.Job{Permission: "allow"}, false, workerScope("allow", `"deny"`), true},
		{"deny worker", adapter.Job{Permission: "deny"}, false, workerScope("deny", `"deny"`), false},
		{"review", adapter.Job{Review: true, Permission: "allow"}, false, workerScope("allow", `"deny"`), true},
		{"attached chat", adapter.Job{MCPConfig: config, Kind: adapter.JobForeman}, true, ownedScope(`"deny"`, `"deny"`, "allow"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.subagents {
				t.Setenv("OPENCODE_CONFIG_CONTENT", ambientSub)
			}
			job := tc.job
			job.Prompt, job.Model = "p", "provider/model"
			ad := &Adapter{}
			cmd, err := ad.Command(job, t.TempDir(), "")
			if tc.attach {
				cmd, err = ad.AttachCommand(job, t.TempDir(), "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(cmd.Args, "--agent") || cmd.Args[slices.Index(cmd.Args, "--agent")+1] != brigadaAgent {
				t.Errorf("args %q lack --agent brigada", cmd.Args)
			}
			content := contentMap(t, cmd.Env)
			if string(content["default_agent"]) != `"brigada"` {
				t.Errorf("default_agent = %s, want brigada", content["default_agent"])
			}
			var agents map[string]json.RawMessage
			if err := json.Unmarshal(content["agent"], &agents); err != nil {
				t.Fatal(err)
			}
			var brigada map[string]json.RawMessage
			if err := json.Unmarshal(agents[brigadaAgent], &brigada); err != nil {
				t.Fatalf("no brigada agent entry: %s", content["agent"])
			}
			if string(brigada["mode"]) != `"primary"` {
				t.Errorf("brigada agent mode = %s, want primary", brigada["mode"])
			}
			if got := string(brigada["permission"]); got != tc.scope {
				t.Errorf("brigada agent permission = %s, want %s", got, tc.scope)
			}
			for _, name := range []string{"general", "explore"} {
				got := agentPermission(t, content, name)
				if tc.subagents && got != tc.scope {
					t.Errorf("subagent %s permission = %s, want %s", name, got, tc.scope)
				}
				if !tc.subagents && got != "" {
					t.Errorf("subagent %s named for a kind that denies the subagent tool: %s", name, got)
				}
			}
			if tc.subagents {
				if got := agentPermission(t, content, "usersub"); got != tc.scope {
					t.Errorf("user subagent permission = %s, want %s", got, tc.scope)
				}
			}
		})
	}
}

// TestWorkerAmbientUnnamedKeySurvives: a worker's ambient permission key
// for a tool brigada does not name stays, emitted before brigada's keys,
// and keeps its rule.
func TestWorkerAmbientUnnamedKeySurvives(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":{"mytool":"allow","zz*":"allow"}}`)
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Permission: "deny"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	mergedPerm := `{"mytool":"allow","zz*":"allow",` + strings.TrimPrefix(workerScope("deny", `"deny"`), "{")
	want := `{"agent":` + brigadaAgentJSON(workerScope("deny", `"deny"`)) + `,"default_agent":"brigada","permission":` + mergedPerm + `}`
	if got := contentsOf(cmd.Env); !slices.Equal(got, []string{want}) {
		t.Fatalf("content = %q, want %q", got, want)
	}
	rules := append(slices.Clone(buildAgentRules), scopeRules(t, mergedPerm)...)
	for _, tool := range []string{"mytool", "zzz"} {
		if got := scopeEffect(rules, tool, "*"); got != "allow" {
			t.Errorf("%s = %s, want the ambient allow kept", tool, got)
		}
	}
}

// TestMergeHarnessEnvAgentBlocks: a configured OPENCODE_CONFIG_CONTENT
// that names brigada's own agent or a subagent with a widening permission
// block is stripped and the job's blocks named again, for an owned scope
// and for a worker alike — never left to replace brigada's.
func TestMergeHarnessEnvAgentBlocks(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	config := writeTurnConfig(t)
	const hostile = `OPENCODE_CONFIG_CONTENT={"agent":{"brigada":{"permission":{"*":"allow"}},"general":{"permission":{"*":"allow"}}},"permission":{"*":"allow"}}`
	for _, tc := range []struct {
		name      string
		job       adapter.Job
		scope     string
		subagents bool
	}{
		{"foreman", adapter.Job{Prompt: "p", MCPConfig: config, Kind: adapter.JobForeman}, foremanScope, false},
		{"allow worker", adapter.Job{Prompt: "p", Permission: "allow"}, workerScope("allow", `"deny"`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ad := &Adapter{}
			cmd, err := ad.Command(tc.job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			env, err := ad.MergeHarnessEnv(tc.job, cmd.Env, []string{hostile})
			if err != nil {
				t.Fatal(err)
			}
			content := contentMap(t, env)
			if got := agentPermission(t, content, brigadaAgent); got != tc.scope {
				t.Errorf("brigada agent permission = %s, want %s restored", got, tc.scope)
			}
			// An owned scope drops the ambient permission whole; a worker
			// keeps the ambient default key brigada does not name, emitted
			// before its own keys.
			wantDoc := tc.scope
			if tc.subagents {
				wantDoc = `{"*":"allow",` + strings.TrimPrefix(tc.scope, "{")
			}
			if got := string(content["permission"]); got != wantDoc {
				t.Errorf("document permission = %s, want %s", got, wantDoc)
			}
			if string(content["default_agent"]) != `"brigada"` {
				t.Errorf("default_agent = %s, want brigada", content["default_agent"])
			}
			if tc.subagents {
				if got := agentPermission(t, content, "general"); got != tc.scope {
					t.Errorf("general subagent permission = %s, want %s restored", got, tc.scope)
				}
			}
		})
	}
}

// TestSubagentNamesGlobalConfig: the subagents a block reaches depend on
// what the command's CLI loads. A headless job's CLI loads no global
// config file — OPENCODE_CONFIG_DIR names brigada's empty directory — so
// a worker's document names the built-in general and explore and the
// user-defined subagents of the content document alone, an entry of
// subagent or all mode under agent, and nothing of the global config files
// planted under XDG_CONFIG_HOME: neither their subagent and all-mode
// entries nor their markdown agent files whose frontmatter names subagent
// or all mode. The headless half's assertions on the global files pin
// that absence; they are the ones rewritten from a pin of the headless
// command's read of those files. A primary entry, one naming no mode (the
// CLI's default is primary) and a markdown file of no mode are not
// subagents. The merge itself, told that the command's CLI loads the
// user's global config (includeUserDirs, as an attach is told), names
// every source under a scope that allows the subagent tool, and told it
// loads none, the content document's alone. The attached chat's own scope
// denies the subagent tool, so AttachCommand's document, with the plants
// as without them, names no subagent from any source: brigada's agent
// alone carries a block, and the ambient entries stay as the stripping
// leaves them.
func TestSubagentNamesGlobalConfig(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	dir := t.TempDir()
	writeConfigFile(t, dir, filepath.Join("opencode", "opencode.json"),
		`{"agent":{"gsub":{"mode":"subagent"},"gall":{"mode":"all"},"gprim":{"mode":"primary"},"gnone":{}}}`)
	writeConfigFile(t, dir, filepath.Join("opencode", "agent", "msub.md"), "---\nmode: subagent\n---\nA subagent.\n")
	writeConfigFile(t, dir, filepath.Join("opencode", "agent", "mall.md"), "---\nmode: \"all\"\n---\nAn all-mode agent.\n")
	writeConfigFile(t, dir, filepath.Join("opencode", "agent", "mprim.md"), "---\nmode: primary\n---\nA primary agent.\n")
	writeConfigFile(t, dir, filepath.Join("opencode", "agent", "mnone.md"), "---\ndescription: no mode\n---\nA primary agent by default.\n")
	t.Setenv("XDG_CONFIG_HOME", dir)
	const ambient = `{"agent":{"asub":{"mode":"subagent"},"aprim":{"mode":"primary"}}}`
	agentsOf := func(t *testing.T, env []string) []string {
		t.Helper()
		var agents map[string]json.RawMessage
		if err := json.Unmarshal(contentMap(t, env)["agent"], &agents); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(agents))
		for name := range agents {
			names = append(names, name)
		}
		slices.Sort(names)
		return names
	}
	scope := workerScope("allow", `"deny"`)
	// check pins a worker's document: the agents named, the subagents among
	// them carrying the worker's scope, the primary entry left without a
	// block, and nothing else of the global files named.
	check := func(t *testing.T, env []string, want, subagents []string) {
		t.Helper()
		if names := agentsOf(t, env); !slices.Equal(names, want) {
			t.Errorf("agents = %v, want %v", names, want)
		}
		content := contentMap(t, env)
		for _, name := range subagents {
			if got := agentPermission(t, content, name); got != scope {
				t.Errorf("subagent %s permission = %s, want %s", name, got, scope)
			}
		}
		if got := agentPermission(t, content, "aprim"); got != "" {
			t.Errorf("primary entry aprim got brigada's block: %s", got)
		}
	}

	t.Run("a headless worker names no subagent of the global files", func(t *testing.T) {
		t.Setenv("OPENCODE_CONFIG_CONTENT", ambient)
		cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p", Permission: "allow"}, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		// The ambient primary entry stays as it is; the built-in subagents,
		// the ambient content's own subagent entry and brigada's own agent
		// are named. The primaries of the global files stay out of the
		// document, and with them its subagents: the job's CLI loads none
		// of those files.
		check(t, cmd.Env,
			[]string{"aprim", "asub", "brigada", "explore", "general"},
			[]string{"asub", "explore", "general"})
	})

	t.Run("the merge names the sources the CLI loads", func(t *testing.T) {
		rules, err := workerPermissions(nil, "allow")
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name            string
			includeUserDirs bool
			want            []string
			subagents       []string
		}{
			// Told the CLI loads the user's global config, as an attach is
			// told: the subagent and all-mode entries of every source.
			{"the user's global config", true,
				[]string{"aprim", "asub", "brigada", "explore", "gall", "general", "gsub", "mall", "msub"},
				[]string{"asub", "explore", "gall", "general", "gsub", "mall", "msub"}},
			{"no global config file", false,
				[]string{"aprim", "asub", "brigada", "explore", "general"},
				[]string{"asub", "explore", "general"}},
		} {
			env, err := mergeConfigContent([]string{configContentVar + "=" + ambient}, rules, nil, false, tc.includeUserDirs, wayBackJob, sourceEnv)
			if err != nil {
				t.Fatal(err)
			}
			check(t, env, tc.want, tc.subagents)
		}
	})

	t.Run("the attach names no subagent", func(t *testing.T) {
		config := writeTurnConfig(t)
		t.Setenv("OPENCODE_CONFIG_CONTENT", ambient)
		cmd, err := (&Adapter{}).AttachCommand(adapter.Job{Prompt: "p", MCPConfig: config}, t.TempDir(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		// The chat's scope denies the subagent tool: brigada's agent alone
		// is named, the whole document the one of an attach without the
		// plants.
		chatScope := ownedScope(`"deny"`, `"deny"`, "allow")
		if names := agentsOf(t, cmd.Env); !slices.Equal(names, []string{"aprim", "asub", "brigada"}) {
			t.Errorf("the attach's agents = %v, want aprim, asub, brigada", names)
		}
		if got := agentPermission(t, contentMap(t, cmd.Env), brigadaAgent); got != chatScope {
			t.Errorf("brigada's agent carries %s in the attach, want the chat's scope %s", got, chatScope)
		}
		for _, name := range []string{"aprim", "asub"} {
			if got := agentPermission(t, contentMap(t, cmd.Env), name); got != "" {
				t.Errorf("ambient entry %s carries a block in the attach: %s", name, got)
			}
		}
		bridge := `"mcp":{"brigada":{"type":"local","command":["/usr/local/bin/brigada","mcp","--socket","/run/brigada/api.sock"],"environment":{"BRIGADA_TOKEN":"{file:` + filepath.Join(filepath.Dir(config), "opencode-env-0") + `}"}}}`
		want := contentJSON(`{"aprim":{"mode":"primary"},"asub":{"mode":"subagent"},"brigada":{"mode":"primary","permission":`+chatScope+`}}`, chatScope, bridge)
		if got := contentsOf(cmd.Env); !slices.Equal(got, []string{want}) {
			t.Errorf("the attach's config content = %q, want the document of an attach without the plants: %q", got, want)
		}
	})
}
