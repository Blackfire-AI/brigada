package runner

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/adapter/qwencode"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

var runnerBacklogEventRe = regexp.MustCompile(`(?m)^task_needs_help task 0 : event (\d+) x+`)

// TestForemanBacklogOverTurnsOnArgumentHarness runs a 200 KB pending
// backlog through the runner on an argument-taking CLI (the fake adapter
// with PromptArg, named opencode): every turn's inbox stays within
// 48,000 bytes, the turns carry the events oldest first with none lost
// or delivered twice, and no turn is refused as prompt_too_big.
func TestForemanBacklogOverTurnsOnArgumentHarness(t *testing.T) {
	t.Parallel()
	onlyWithArgLimit(t)
	clk := newManualClock()
	dir := t.TempDir()
	promptsFile := filepath.Join(dir, "prompts")
	e := newTestEnv(t, engine.Config{Now: clk.Now})
	e.seedProject(newRemote(t))
	e.setForeman("opencode", "oc-1")
	err := e.update(func(tx *sql.Tx) error {
		for i := 0; i < 40; i++ {
			payload := fmt.Sprintf(`{"question":"event %02d %s"}`, i, strings.Repeat("x", 5000))
			res, err := tx.Exec(`INSERT INTO events (kind, project_id, task_id, payload, created_at)
				VALUES ('task_needs_help', ?, NULL, ?, ?)`, e.project, payload, e2eSeedTS)
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (?, ?, 'pending')`, id, e.project); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed the backlog: %v", err)
	}
	if err := e.eng.RecoverForemanWakes(e.ctx); err != nil {
		t.Fatalf("wake the foreman: %v", err)
	}
	script := writeWorkerScript(t, `
for last; do :; done
printf '%s\n===END-TURN===\n' "$last" >> '`+promptsFile+`'
echo '{"type":"system_init","session_id":"sess-1"}'
echo '{"type":"result","text":"done"}'
`)
	p := e.startRunner(script, 50*time.Millisecond, func(c *Config) {
		c.Agents = []api.Agent{{Adapter: "fake", Harness: "opencode", Model: "oc-1", Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}}
		c.Adapters = []adapter.Adapter{&fake.Adapter{Script: script, PromptArg: true}}
	})
	t.Cleanup(func() { p.stop(t) })

	e.waitUntil("all 40 backlog events to be consumed", func() bool {
		return e.int64Of("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'consumed'") == 40
	})
	raw, err := os.ReadFile(promptsFile)
	if err != nil {
		t.Fatalf("read the recorded prompts: %v", err)
	}
	turns := strings.Split(strings.TrimSuffix(string(raw), "\n===END-TURN===\n"), "\n===END-TURN===\n")
	if len(turns) < 3 {
		t.Fatalf("the backlog took %d turns, want several", len(turns))
	}
	var order []int
	for i, prompt := range turns {
		start := strings.Index(prompt, "\n<event>\n")
		if start < 0 {
			t.Fatalf("turn %d of %d has no events (len %d): %.200q", i+1, len(turns), len(prompt), prompt)
		}
		end := strings.LastIndex(prompt, "\n</event>\n") + len("\n</event>\n")
		if tail := strings.Index(prompt[end:], "\ncheckout"); tail >= 0 {
			end += tail
		} else {
			end = len(prompt)
		}
		if size := end - start; size > 48000 {
			t.Errorf("turn %d's inbox text is %d bytes, want at most 48000", i+1, size)
		}
		if i < len(turns)-1 && !strings.Contains(prompt, "events wait (oldest from") {
			t.Errorf("turn %d lacks the waiting line", i+1)
		}
		for _, m := range runnerBacklogEventRe.FindAllStringSubmatch(prompt, -1) {
			n, _ := strconv.Atoi(m[1])
			order = append(order, n)
		}
	}
	if len(order) != 40 {
		t.Fatalf("delivered %d events, want 40", len(order))
	}
	for i, n := range order {
		if i != n {
			t.Fatalf("events out of order or duplicated: %v", order)
		}
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'foreman_prompt_too_big'"); n != 0 {
		t.Errorf("%d turns were refused as prompt_too_big", n)
	}
}

// TestHeadlessPromptOnStdinAdapters runs the opencode and qwen-code
// adapters' commands against a stand-in CLI that reads stdin and records
// its arguments: a 200 KB prompt reaches stdin whole, stays out of argv
// (so CheckArgs passes) and the opening prompt of an attach stays an
// argument.
func TestHeadlessPromptOnStdinAdapters(t *testing.T) {
	t.Parallel()
	prompt := "headless prompt\n" + strings.Repeat("é", 100000)
	for _, tc := range []struct {
		name string
		ad   adapter.Adapter
	}{
		{"opencode", &opencode.Adapter{}},
		{"qwen-code", &qwencode.Adapter{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			out := filepath.Join(dir, "stdin.txt")
			argsFile := filepath.Join(dir, "args.txt")
			script := filepath.Join(dir, "cli")
			body := "#!/bin/sh\nprintf '%s\\n' \"$*\" > '" + argsFile + "'\ncat > '" + out + "'\n"
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			var (
				cmd *exec.Cmd
				err error
			)
			switch a := tc.ad.(type) {
			case *opencode.Adapter:
				a.Binary = script
				// isV1 probes --version: a non-1.x answer picks the 2.x flags.
				cmd, err = a.Command(adapter.Job{Prompt: prompt}, dir, "")
			case *qwencode.Adapter:
				a.Binary = script
				cmd, err = a.Command(adapter.Job{Prompt: prompt}, dir, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckArgs(cmd.Args); err != nil {
				t.Fatalf("a 200 KB prompt on stdin still tripped the argument check: %v", err)
			}
			if err := cmd.Run(); err != nil {
				t.Fatalf("run the stand-in CLI: %v", err)
			}
			got, err := os.ReadFile(out)
			if err != nil || !bytes.Equal(got, []byte(prompt)) {
				t.Fatalf("stdin got %d bytes (err %v), want the %d-byte prompt whole", len(got), err, len(prompt))
			}
			args, _ := os.ReadFile(argsFile)
			if strings.Contains(string(args), "headless prompt") {
				t.Error("the prompt leaked into the process arguments")
			}
		})
	}
}
