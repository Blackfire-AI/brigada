package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

type attachRoundTrip func(*http.Request) (*http.Response, error)

func (f attachRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// attachFreshRun drives runAttachedSession against a stand-in CLI taking
// its prompt as an argument, with no engine: each invocation writes its
// prompt to <dir>/prompt-N, and a rejected resume falls back to a fresh
// run. It returns the recorded prompts, the release bodies and the output.
func attachFreshRun(t *testing.T, res api.AttachResult, rejectResume bool, sizeMark string) (prompts []string, released []map[string]any, unstarted []int64, code int, stderr string) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "cli")
	body := `#!/bin/sh
n=$(cat "$LOG_DIR/n" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$LOG_DIR/n"
printf '%s' "$1" > "$LOG_DIR/prompt-$n"
`
	if rejectResume {
		body += `if [ -n "$BRIGADA_FAKE_RESUME" ]; then
  echo "No conversation found with session ID: $BRIGADA_FAKE_RESUME" >&2
  exit 1
fi
`
	}
	if sizeMark != "" {
		body += "touch " + shellQuote(sizeMark) + "\n"
	}
	if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	offerAttachSizeAdapter(t, script, sizeMark, func(script, _, prompt, resume string) (*exec.Cmd, error) {
		cmd := exec.Command(script, prompt)
		cmd.Env = append(os.Environ(), "LOG_DIR="+dir, "BRIGADA_FAKE_RESUME="+resume)
		return cmd, nil
	})

	var mu sync.Mutex
	client := api.NewClientWithHTTPClient(&http.Client{Transport: attachRoundTrip(func(req *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(req.Body)
		mu.Lock()
		defer mu.Unlock()
		if req.URL.Path == "/v1/foreman/release" {
			var rel map[string]any
			_ = json.Unmarshal(data, &rel)
			if rel["unstarted"] == true {
				unstarted = append(unstarted, int64(rel["hold_id"].(float64)))
			} else {
				released = append(released, rel)
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"answer":"ok"}`)), Header: make(http.Header)}, nil
	})}, "client-token")
	res.Harness, res.Model, res.RepoURL, res.DefaultBranch = "fake", "fake-1", testsupport.NewGitRemote(t), "main"
	res.HoldID, res.ForemanToken = 7, "hold-token"
	var errOut syncBuffer
	code = runAttachedSession(context.Background(), &runtime{stateDir: t.TempDir()}, client, 1, res, &syncBuffer{}, &errOut)
	n := 0
	for {
		p, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("prompt-%d", n+1)))
		if err != nil {
			break
		}
		n++
		prompts = append(prompts, string(p))
	}
	return prompts, released, unstarted, code, errOut.String()
}

// TestAttachFreshFallbackOpensWithDigest: a foreman attach whose CLI
// refuses the resumed session opens the fresh chat with the second
// prompt — digest, event and user message once each, with the checkout
// note — and writes the fresh session id back.
func TestAttachFreshFallbackOpensWithDigest(t *testing.T) {
	digest := "<digest>\nPlans active, reviewing, parked or awaiting approval: 1\n- plan 1 \"the export\": active\n  - task 1 \"export the ledger as csv\": ready\n\nNeeds you: 0\n\nLatest history, newest last (0 events):\n</digest>\n\n<event>\ntask_failed task 0 : the export worker lost its database\n</event>\n\n<user-message>\n1. from cli:\ninclude the totals row too\n</user-message>"
	prompts, released, unstarted, code, stderr := attachFreshRun(t, api.AttachResult{
		SessionID:   "stale-sess",
		Prompt:      "<event>\ntask_failed task 0 : the export worker lost its database\n</event>\n\n<user-message>\n1. from cli:\ninclude the totals row too\n</user-message>",
		FreshPrompt: digest,
	}, true, "")
	if code != 0 || len(prompts) != 2 {
		t.Fatalf("exit %d, %d runs (%v); want 0 and the resume plus the fresh run", code, len(prompts), stderr)
	}
	fresh := prompts[1]
	if !strings.HasPrefix(fresh, digest+"\nProject checkout (read-only; refreshed before this session):") {
		t.Errorf("fresh prompt does not open with the second prompt plus the checkout note:\n%s", fresh)
	}
	for _, want := range []string{"<digest>\nPlans active", "export the ledger as csv", "include the totals row too"} {
		if strings.Count(fresh, want) != 1 {
			t.Errorf("fresh prompt holds %q %d times, want once", want, strings.Count(fresh, want))
		}
	}
	if strings.Count(fresh, "<event>\ntask_failed task 0 : the export worker lost its database\n</event>") != 1 {
		t.Errorf("fresh prompt does not hold the event once:\n%s", fresh)
	}
	if len(released) != 1 || len(unstarted) != 0 {
		t.Fatalf("releases = %v unstarted %v; want one started release", released, unstarted)
	}
	if sid, _ := released[0]["session_id"].(string); !uuidRe.MatchString(sid) {
		t.Errorf("released session id = %v, want the fresh minted UUID", released[0]["session_id"])
	}
}

// TestAttachAcceptedResumeIgnoresFreshPrompt: when the CLI accepts the
// resume, the chat opens with the first prompt as today, byte for byte.
func TestAttachAcceptedResumeIgnoresFreshPrompt(t *testing.T) {
	prompts, _, _, code, stderr := attachFreshRun(t, api.AttachResult{
		SessionID: "sess-1", Prompt: "opening wake", FreshPrompt: "<digest>second prompt</digest>",
	}, false, "")
	if code != 0 || len(prompts) != 1 {
		t.Fatalf("exit %d, %d runs (%v); want one resumed run", code, len(prompts), stderr)
	}
	if !strings.HasPrefix(prompts[0], "opening wake\nProject checkout (read-only; refreshed before this session):") ||
		!strings.HasSuffix(prompts[0], "The snapshot may lag the remote by one fetch. Never edit or push this checkout.\n") ||
		strings.Contains(prompts[0], "<digest>") {
		t.Errorf("resumed prompt = %q; want the first prompt with only the checkout note", prompts[0])
	}
}

// TestAttachWithoutFreshPromptFallbackKeepsFirstPrompt: an answer without
// fresh_prompt (an older engine) opens the fresh fallback with the first
// prompt, with the checkout note, as today.
func TestAttachWithoutFreshPromptFallbackKeepsFirstPrompt(t *testing.T) {
	prompts, _, _, code, stderr := attachFreshRun(t, api.AttachResult{SessionID: "stale-sess", Prompt: "first prompt"}, true, "")
	if code != 0 || len(prompts) != 2 {
		t.Fatalf("exit %d, %d runs (%v)", code, len(prompts), stderr)
	}
	if !strings.HasPrefix(prompts[1], "first prompt\nProject checkout (read-only; refreshed before this session):") {
		t.Errorf("fresh prompt = %q; want the first prompt with the checkout note", prompts[1])
	}
}

// TestAttachFreshFallbackOversizedSecondPromptStartsNothing: the fresh
// command is measured on the second prompt, so a second prompt over the
// argument limit starts nothing and releases the hold as never started.
func TestAttachFreshFallbackOversizedSecondPromptStartsNothing(t *testing.T) {
	onlyWithLinuxArgLimit(t)
	mark := filepath.Join(t.TempDir(), "started")
	prompts, released, unstarted, code, stderr := attachFreshRun(t, api.AttachResult{
		SessionID:   "stale-sess",
		Prompt:      "short resume prompt",
		FreshPrompt: "digest-secret-" + strings.Repeat("y", 131072-len("digest-secret-")),
	}, true, mark)
	if len(prompts) != 1 || code != 1 || !strings.Contains(stderr, "start a fresh fake session: the prompt is too big for fake (model fake-1)") {
		t.Errorf("runs %d, exit %d, stderr %q; want the fresh command refused for its size", len(prompts), code, stderr)
	}
	if len(released) != 0 || len(unstarted) != 1 {
		t.Errorf("releases = %v unstarted %v; want one unstarted release", released, unstarted)
	}
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Errorf("the oversized fresh CLI ran: %v", err)
	}
}

// TestAttachCommandFreshFallbackCarriesDigest runs the whole attach command
// against an engine (lifecycle.Run in-process): a stored session the CLI
// refuses, an event and a user message waiting, and the fresh chat's prompt
// carries the digest and both inbox rows.
func TestAttachCommandFreshFallbackCarriesDigest(t *testing.T) {
	remote := testsupport.NewGitRemote(t)
	cloneRemote(t, remote)
	e := newAttachEnv(t, remote, "fake", "fake-1")
	now := time.Now().UTC().Format(engine.TimeLayout)
	if err := e.st.Update(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, 'stale-sess', 'active', ?)`, fmt.Sprintf("foreman:%d", e.project), now); err != nil {
			return err
		}
		for _, ev := range []struct{ kind, payload string }{
			{"task_failed", `{"reason":"the export worker lost its database"}`},
			{"user_message", `{"text":"include the totals row too","source":"cli"}`},
		} {
			res, err := tx.Exec("INSERT INTO events (kind, project_id, payload, created_at) VALUES (?, ?, ?, ?)", ev.kind, e.project, ev.payload, now)
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			if _, err := tx.Exec("INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (?, ?, 'pending')", id, e.project); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "attach.sh")
	body := `#!/bin/sh
n=$(cat "$LOG_DIR/n" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$LOG_DIR/n"
printf '%s' "$BRIGADA_FAKE_PROMPT" > "$LOG_DIR/prompt-$n"
if [ -n "$BRIGADA_FAKE_RESUME" ]; then
  echo "No conversation found with session ID: $BRIGADA_FAKE_RESUME" >&2
  exit 1
fi
printf '%s' "$BRIGADA_FAKE_SESSION" > fresh.txt
`
	if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
		t.Fatal(err)
	}
	orig := adapterForAttach
	adapterForAttach = func(h string) (adapter.Adapter, bool) {
		if h == "fake" {
			return &envPromptAdapter{Adapter: &fake.Adapter{Script: script}, dir: dir}, true
		}
		return nil, false
	}
	t.Cleanup(func() { adapterForAttach = orig })
	_, errOut, done := e.runAttachCmd(t)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("attach exit %d: %s", code, errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("attach did not end")
	}
	fresh, err := os.ReadFile(filepath.Join(dir, "prompt-2"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<digest>\n", "include the totals row too"} {
		if strings.Count(string(fresh), want) != 1 {
			t.Errorf("fresh chat prompt holds %q %d times, want once:\n%s", want, strings.Count(string(fresh), want), fresh)
		}
	}
	if strings.Count(string(fresh), "<event>\ntask_failed task 0 : the export worker lost its database\n</event>") != 1 {
		t.Errorf("fresh chat prompt does not hold the event once:\n%s", fresh)
	}
	if sid := e.queryRow1(t, "SELECT harness_session_id FROM sessions WHERE key = ?", fmt.Sprintf("foreman:%d", e.project)); !uuidRe.MatchString(sid) {
		t.Errorf("stored session = %q, want the fresh UUID", sid)
	}
}

type envPromptAdapter struct {
	adapter.Adapter
	dir string
}

func (a *envPromptAdapter) AttachCommand(job adapter.Job, workdir, resume, newID string) (*exec.Cmd, error) {
	cmd, err := a.Adapter.(adapter.Interactive).AttachCommand(job, workdir, resume, newID)
	if cmd != nil {
		cmd.Env = append(cmd.Env, "LOG_DIR="+a.dir)
	}
	return cmd, err
}
