package opencode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestSessionGone: only the CLI's SessionNotFoundError for the very id,
// with an exit that isn't 0, says a session is gone.
func TestSessionGone(t *testing.T) {
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const id = "ses_1"
	notFound := func(id string) string {
		return `{"_tag":"SessionNotFoundError","sessionID":"` + id + `","message":"Session not found"}`
	}
	for _, tc := range []struct {
		name, version, id, answer string // answer is the shell of `api get`
		want, checked             bool
	}{
		{"gone", "opencode v2.4.2", id, `echo '` + notFound(id) + `'; echo 'HTTP 404 Not Found' >&2; exit 1`, true, true},
		{"known", "opencode v2.4.2", id, `echo '{"data":{"id":"ses_1"}}'; exit 0`, false, true},
		{"not found, exit 0", "opencode v2.4.2", id, `echo '` + notFound(id) + `'`, false, true},
		{"another error", "opencode v2.4.2", id, `echo '{"_tag":"UnauthorizedError","sessionID":"ses_1"}'; exit 1`, false, true},
		{"broken JSON", "opencode v2.4.2", id, `echo '{"_tag":"SessionNotFoundError",'; exit 1`, false, true},
		{"another id", "opencode v2.4.2", id, `echo '` + notFound("ses_2") + `'; exit 1`, false, true},
		{"no api command", "opencode v2.4.2", id, `echo 'Unknown command: api' >&2; exit 1`, false, true},
		{"1.x", "1.19.6", id, `echo '` + notFound(id) + `'; exit 1`, false, false},
		{"a UUID", "opencode v2.4.2", "5f0c2a4e-9d3b-4c61-8a57-2b1e6f7d9c10", `exit 1`, false, false},
		// The CLI and a child of its own outlive the limit.
		{"time-out", "opencode v2.4.2", id, `sleep 600 & echo $! > child; echo '` + notFound(id) + `'; wait; exit 1`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, work := t.TempDir(), t.TempDir()
			script := filepath.Join(dir, "cli")
			body := "#!/bin/sh\ncase \"$*\" in\n--version) echo '" + tc.version + "'; exit 0 ;;\nesac\n" +
				"printf '%s|%s|%s' \"$*\" \"$PROBE_VAR\" \"$OPENCODE_CONFIG_CONTENT\" > '" + dir + "/seen'\n" + tc.answer + "\n"
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				t.Fatal(err)
			}
			a := &Adapter{Binary: script}
			job := adapter.Job{Prompt: "p", Kind: adapter.JobForeman}
			cmd, err := a.Command(job, work, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			cmd.Env, err = a.MergeHarnessEnv(job, cmd.Env, []string{"PROBE_VAR=configured"})
			if err != nil {
				t.Fatal(err)
			}
			before := strings.Join(cmd.Env, "\n")
			if got := a.SessionGone(context.Background(), cmd, tc.id); got != tc.want {
				t.Errorf("SessionGone = %t, want %t", got, tc.want)
			}
			if after := strings.Join(cmd.Env, "\n"); after != before || !strings.Contains(after, "OPENCODE_CONFIG_CONTENT={") {
				t.Errorf("the command's environment changed or lost its config document:\n%s", after)
			}
			seen, err := os.ReadFile(filepath.Join(dir, "seen"))
			switch {
			case !tc.checked && !os.IsNotExist(err):
				t.Errorf("a check ran: %q, %v", seen, err)
			case tc.checked && string(seen) != "--standalone api get /api/session/"+tc.id+"|configured|":
				t.Errorf("the check saw %q, %v", seen, err)
			}
			if tc.name == "time-out" {
				childGone(t, filepath.Join(work, "child"))
			}
		})
	}
}

// childGone waits for the process whose id path holds to die: gone, or a
// zombie nobody has reaped yet.
func childGone(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		stat, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if len(stat) == 0 || stat[0] == 'Z' {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the check's child %d is still alive", pid)
		}
	}
}
