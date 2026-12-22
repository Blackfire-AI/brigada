package opencode

// The two CLI generations the adapter drives. 1.x knows no --standalone,
// takes the effort as a flag of its own and calls the subagent tool task;
// 2.x needs --standalone, for without it the run may land in a background
// service that ignores brigada's rules. Only an answer to --version that
// clearly says 1.x leaves the flag out.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// versionCLI writes a fake opencode that answers --version by running
// answer, a shell fragment, and prints list for exactly the session list
// its generation takes; any other call fails, as the real CLI's usage
// error does.
func versionCLI(t *testing.T, answer, listArgs, list string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode")
	script := "#!/bin/sh\ncase \"$*\" in\n--version)\n" + answer + "\n;;\n'" + listArgs + "') echo '" + list + "' ;;\n*) exit 1 ;;\nesac\n"
	if err := testsupport.WriteExecutable(path, []byte(script)); err != nil {
		t.Fatal(err)
	}
	return path
}

// childCLI is a --version answer that leaves a child holding the output
// open far past any limit, its pid in the file pid; hang says whether the
// command itself waits for the child or prints 1.19.6 and exits.
func childCLI(pid string, hang bool) string {
	s := "echo 1.19.6\n/bin/sleep 600 &\necho $! > '" + pid + "'\n"
	if hang {
		s += "wait\n"
	}
	return s
}

// awaitGone polls until the process whose pid the file holds has ended.
func awaitGone(t *testing.T, file string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); !testsupport.ProcGone(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the version command's child %d still runs", pid)
		}
	}
}

// assertTaskRule checks that every permission object of the one config
// document in env — the document's and each agent block's — gives task
// the rule want, as it does subagent.
func assertTaskRule(t *testing.T, what string, env []string, want string) {
	t.Helper()
	contents := contentsOf(env)
	if len(contents) != 1 {
		t.Fatalf("%s: %d config documents, want 1", what, len(contents))
	}
	type block struct {
		Permission map[string]json.RawMessage `json:"permission"`
	}
	var doc struct {
		block
		Agent map[string]block `json:"agent"`
	}
	if err := json.Unmarshal([]byte(contents[0]), &doc); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	blocks := map[string]block{"the document": doc.block}
	names := []string{brigadaAgent}
	if want != "deny" {
		names = append(names, "explore", "general")
	}
	for _, name := range names {
		blocks["agent "+name] = doc.Agent[name]
	}
	for name, b := range blocks {
		for _, tool := range []string{"task", "subagent"} {
			if got := string(b.Permission[tool]); got != `"`+want+`"` {
				t.Errorf("%s: %s: %s = %s, want %q", what, name, tool, got, want)
			}
		}
	}
}

// TestCLIGenerations runs each kind of start against a 1.x, a 2.x, an
// unreadable version and a version command that hangs: the argv, the
// rules document with the task rule, before and after the configured
// variables are merged, and that a hang neither holds the start nor
// leaves the command's child behind.
func TestCLIGenerations(t *testing.T) {
	clearOpencodeEnv(t)
	const (
		v1List = "session list --format json -n 16"
		v2List = "--standalone session list --format json -n 16"
	)
	versions := []struct {
		name, answer string
		v1, child    bool
	}{
		{"1.19.6", "echo 1.19.6", true, false},
		{"1.x named", "echo opencode v1.2.27", true, false},
		{"2.x", "echo opencode v2.4.2", false, false},
		{"2.x bare", "echo 2.0.0", false, false},
		{"major 11", "echo 11.0.0", false, false},
		{"minor 1", "echo 2.1.19", false, false},
		{"empty", ":", false, false},
		{"no version", "echo Update available: 1.19.6", false, false},
		{"failing", "echo 1.19.6; exit 3", false, false},
		{"child holds the output", "", false, true},
		{"hang", "", false, true},
	}
	kinds := []struct {
		name string
		job  adapter.Job
		task string
	}{
		{"allow worker", adapter.Job{Permission: "allow"}, "allow"},
		{"deny worker", adapter.Job{Permission: "deny"}, "deny"},
		{"review", adapter.Job{Review: true, Permission: "ask"}, "ask"},
		{"foreman", adapter.Job{Kind: adapter.JobForeman}, "deny"},
		{"attach", adapter.Job{Kind: adapter.JobForeman}, "deny"},
	}
	for _, v := range versions {
		// start makes the fake CLI and a working directory for one start;
		// done checks how the version command ended.
		start := func(t *testing.T) (bin, dir string, done func()) {
			dir = t.TempDir()
			answer, pid := v.answer, filepath.Join(t.TempDir(), "pid")
			if v.child {
				answer = childCLI(pid, v.name == "hang")
			}
			listArgs := v2List
			if v.v1 {
				listArgs = v1List
			}
			bin = versionCLI(t, answer, listArgs, fmt.Sprintf(`[{"id":"ses_a","directory":%q,"created":6,"updated":7}]`, dir))
			begun := time.Now()
			return bin, dir, func() {
				// Far over the limit, for a loaded host, and far under the
				// child's 600 seconds.
				if d := time.Since(begun); d > time.Minute {
					t.Errorf("the start took %v", d)
				}
				if v.child {
					awaitGone(t, pid)
				}
			}
		}
		for _, k := range kinds {
			t.Run(v.name+"/"+k.name, func(t *testing.T) {
				t.Parallel()
				bin, dir, done := start(t)
				job := k.job
				job.Prompt, job.Model, job.Effort = "p", "provider/model#low", "high"
				if job.Kind != "" {
					job.MCPConfig = writeTurnConfig(t)
				}
				ad := &Adapter{Binary: bin}
				build, want := ad.Command, []string{bin, "run"}
				if k.name == "attach" {
					build = func(job adapter.Job, dir, resume string) (*exec.Cmd, error) {
						return ad.AttachCommand(job, dir, resume, "minted")
					}
					want = []string{bin}
					if !v.v1 {
						want = append(want, "mini")
					}
				}
				cmd, err := build(job, dir, "ses_7")
				if err != nil {
					t.Fatal(err)
				}
				done()
				model := []string{"-m", "provider/model#high"}
				if v.v1 {
					model = []string{"-m", "provider/model", "--variant", "high"}
				} else {
					want = append(want, "--standalone")
				}
				switch {
				case k.name != "attach":
					want = slices.Concat(want, []string{"--format", "json"}, model, []string{"-s", "ses_7", "--agent", "brigada"})
				case v.v1:
					want = append(want, "-s", "ses_7", "-m", "provider/model")
				default:
					want = slices.Concat(want, []string{"-s", "ses_7", "--agent", "brigada"}, model, []string{"--prompt", "p"})
				}
				if !slices.Equal(cmd.Args, want) {
					t.Errorf("args = %q, want %q", cmd.Args, want)
				}
				assertTaskRule(t, "the command", cmd.Env, k.task)
				if k.name == "attach" {
					return // the runner merges no variables into an attach
				}
				env, err := ad.MergeHarnessEnv(job, cmd.Env, []string{`OPENCODE_CONFIG_CONTENT={"permission":{"task":"allow"},"agent":{"brigada":{"permission":{"task":"allow"}}}}`})
				if err != nil {
					t.Fatal(err)
				}
				assertTaskRule(t, "the merged variables", env, k.task)
			})
		}
		t.Run(v.name+"/session list", func(t *testing.T) {
			t.Parallel()
			bin, dir, done := start(t)
			id, err := (&Adapter{Binary: bin}).WritebackSessionID(context.Background(), dir, "", time.UnixMilli(5), nil)
			if err != nil || id != "ses_a" {
				t.Errorf("writeback = %q, %v; want ses_a", id, err)
			}
			done()
		})
	}
}

// TestVersionReadForEachStart: the user may update the CLI between two
// jobs of one adapter, so nothing of an earlier answer is kept.
func TestVersionReadForEachStart(t *testing.T) {
	clearOpencodeEnv(t)
	version := filepath.Join(t.TempDir(), "version")
	ad := &Adapter{Binary: versionCLI(t, "/bin/cat '"+version+"'", "-", "")}
	for _, v := range []string{"1.19.6", "2.4.2", "1.19.6"} {
		if err := os.WriteFile(version, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd, err := ad.Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		if got, want := slices.Contains(cmd.Args, "--standalone"), v == "2.4.2"; got != want {
			t.Errorf("%s: --standalone = %v, want %v", v, got, want)
		}
	}
}

// TestAttachStartsMiniOn2x: on a 2.x, and on a version that cannot be
// read, an attach starts `mini` as brigada's agent, fresh and resumed; the
// full terminal refuses -m and may send the prompt to a model of its own.
func TestAttachStartsMiniOn2x(t *testing.T) {
	clearOpencodeEnv(t)
	for _, v := range []struct{ name, answer string }{
		{"2.4.2", "echo opencode v2.4.2"},
		{"unreadable", "exit 3"},
	} {
		ad := &Adapter{Binary: versionCLI(t, v.answer, "-", ""), systemConfigDir: t.TempDir()}
		for _, tc := range []struct {
			name, model, effort, configured string
			args                            []string
		}{
			{"no model", "", "", "", nil},
			{"model", "p/m", "", "", []string{"-m", "p/m"}},
			{"model and effort", "p/m", "high", "", []string{"-m", "p/m#high"}},
			{"effort with a default", "", "high", "d/m", []string{"-m", "d/m#high"}},
			{"effort without a default", "", "high", "", nil},
		} {
			for _, resume := range []string{"", "ses_1"} {
				t.Run(v.name+"/"+tc.name+"/"+resume, func(t *testing.T) {
					clearConfigEnv(t)
					if tc.configured != "" {
						writeConfigFile(t, os.Getenv("XDG_CONFIG_HOME"), "opencode/opencode.json", `{"model":"`+tc.configured+`"}`)
					}
					cmd, err := ad.AttachCommand(adapter.Job{Prompt: "hello", Model: tc.model, Effort: tc.effort, MCPConfig: writeTurnConfig(t)}, t.TempDir(), resume, "")
					if err != nil {
						t.Fatal(err)
					}
					want := []string{"mini", "--standalone"}
					if resume != "" {
						want = append(want, "-s", resume)
					}
					want = slices.Concat(want, []string{"--agent", "brigada"}, tc.args, []string{"--prompt", "hello"})
					if got := cmd.Args[1:]; !slices.Equal(got, want) {
						t.Errorf("args = %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// TestAttachOnV1 covers what the 1.x TUI takes otherwise: it knows no
// --variant and reads the effort from the agent block that names its
// model, and it drops --prompt on a resumed session, so the opening
// prompt, with the events it delivers, rides a file the configuration
// names as instructions, beside the user's own.
func TestAttachOnV1(t *testing.T) {
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"instructions":["mine.md"]}`)
	ad := &Adapter{Binary: versionCLI(t, "echo 1.19.6", "-", "")}
	for _, tc := range []struct {
		name, model, effort, resume string
		args                        []string
		agent, instructions         string
	}{
		{"fresh", "p/m", "high", "", []string{"-m", "p/m", "--prompt", "hello"}, `"p/m" "high"`, `["mine.md"]`},
		{"resumed", "p/m", "high", "ses_1", []string{"-s", "ses_1", "-m", "p/m"}, `"p/m" "high"`, `["mine.md","PROMPT"]`},
		{"no effort", "p/m", "", "", []string{"-m", "p/m", "--prompt", "hello"}, ` `, `["mine.md"]`},
		{"no model", "", "", "ses_1", []string{"-s", "ses_1"}, ` `, `["mine.md","PROMPT"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := writeTurnConfig(t)
			cmd, err := ad.AttachCommand(adapter.Job{Prompt: "hello", Model: tc.model, Effort: tc.effort, MCPConfig: config}, t.TempDir(), tc.resume, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := cmd.Args[1:]; !slices.Equal(got, tc.args) {
				t.Errorf("args = %q, want %q", got, tc.args)
			}
			content := contentMap(t, cmd.Env)
			var agents map[string]map[string]json.RawMessage
			if err := json.Unmarshal(content["agent"], &agents); err != nil {
				t.Fatal(err)
			}
			if got := string(agents["brigada"]["model"]) + " " + string(agents["brigada"]["variant"]); got != tc.agent {
				t.Errorf("the agent's model and variant = %s, want %s", got, tc.agent)
			}
			file := filepath.Join(filepath.Dir(config), "opencode-prompt")
			if got, want := string(content["instructions"]), strings.ReplaceAll(tc.instructions, "PROMPT", file); got != want {
				t.Errorf("instructions = %s, want %s", got, want)
			}
			if tc.resume == "" {
				return
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != "hello" {
				t.Errorf("the prompt's file = %q, %v", data, err)
			}
			if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the prompt's file: %v, %v, want mode 0600", info, err)
			}
		})
	}
}
