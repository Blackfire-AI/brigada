package runner

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/claude"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// seedForemanEvent leaves a judgment event pending in the foreman's inbox.
func seedForemanEvent(t *testing.T, e *testEnv, reason string) {
	t.Helper()
	err := e.update(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO events (kind, project_id, payload, created_at)
			VALUES ('task_failed', ?, ?, ?)`, e.project, `{"reason":`+strconv.Quote(reason)+`}`, e2eSeedTS)
		if err != nil {
			return err
		}
		evID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO foreman_inbox (event_id, project_id, state) VALUES (?, ?, 'pending')`, evID, e.project)
		return err
	})
	if err != nil {
		t.Fatalf("seed the pending event: %v", err)
	}
}

// TestRunnerForemanTurnFreshFallbackCarriesDigest: a turn resumed on a
// stored session whose CLI refuses it starts fresh with the grant's second
// prompt, carrying the digest, the waiting event and the user message.
func TestRunnerForemanTurnFreshFallbackCarriesDigest(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject("")
	e.setForeman("claude", "sonnet")
	key := "foreman:" + strconv.FormatInt(e.project, 10)
	if err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, 'ses_0123456789abcdefghijklmnop', 'active', ?)`, key, e2eSeedTS)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seedForemanEvent(t, e, "the export worker lost its database")
	asked, err := e.eng.AskForeman(e.ctx, "", "include the totals row too", "cli")
	if err != nil || asked.Outcome != engine.WakeWoken {
		t.Fatalf("ask the foreman = %+v, %v; want a turn", asked, err)
	}
	jobID := e.int64Of("SELECT id FROM jobs WHERE key = ? AND status = 'queued'", key)

	worker := `
resume=
prev=
for arg in "$@"; do
  if [ "$prev" = "--resume" ]; then resume=$arg; fi
  prev=$arg
done
if [ -n "$resume" ]; then
  cat > prompt-resumed.txt
  echo 'Error: --resume requires a valid session ID or session title when used with --print.' >&2
  exit 1
fi
cat > prompt-fresh.txt
echo '{"type":"system","subtype":"init","session_id":"fresh-claude-sess"}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"started fresh with the digest","session_id":"fresh-claude-sess"}'
`
	script := writeWorkerScript(t, worker)
	p := e.startRunner(script, 100*time.Millisecond, func(cfg *Config) {
		cfg.Agents[0].Adapter = "claude"
		cfg.Agents[0].Harness = "claude"
		cfg.Agents[0].Model = "sonnet"
		cfg.Adapters[0] = &claude.Adapter{Binary: script}
	})
	defer p.stop(t)
	done := e.waitJob(jobID, func(j *engine.JobInfo) bool {
		return j.Status == "done" || j.Status == "failed"
	})
	if done.Status != "done" {
		t.Fatalf("foreman turn = %+v result=%s; want done", done, done.Result)
	}
	prompt := e.scratchFile("prompt-fresh.txt")
	for _, want := range []string{"<digest>\n", "include the totals row too"} {
		if strings.Count(prompt, want) != 1 {
			t.Errorf("fresh prompt holds %q %d times, want once:\n%s", want, strings.Count(prompt, want), prompt)
		}
	}
	if strings.Count(prompt, "<event>\ntask_failed task 0 : the export worker lost its database\n</event>") != 1 {
		t.Errorf("fresh prompt does not hold the waiting event once:\n%s", prompt)
	}
	if sid := e.strOf("SELECT harness_session_id FROM sessions WHERE key = ?", key); sid != "fresh-claude-sess" {
		t.Errorf("stored session = %q, want fresh-claude-sess", sid)
	}
}

// TestRunnerForemanTurnAfterFreshFallbackResumesWithoutDigest: after a
// refused resume fell back to the second prompt and stored the new id,
// the next turn resumes that session and gets no digest again.
func TestRunnerForemanTurnAfterFreshFallbackResumesWithoutDigest(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject("")
	e.setForeman("fake", "fake-1")
	key := "foreman:" + strconv.FormatInt(e.project, 10)
	if err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, 'stale-sess', 'active', ?)`, key, e2eSeedTS)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	worker := `
n=$(cat "$PWD/../turn-no" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "$PWD/../turn-no"
cat > "$PWD/../prompt-$n.txt"
printf '%s\n' "$BRIGADA_FAKE_RESUME" >> "$PWD/../resumes.txt"
if [ "$n" -eq 1 ]; then
  echo "No conversation found with session ID: $BRIGADA_FAKE_RESUME" >&2
  exit 1
fi
echo '{"type":"system_init","session_id":"fresh-sess"}'
echo '{"type":"result","text":"turn done"}'
`
	p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
	defer p.stop(t)

	seedForemanEvent(t, e, "the export worker lost its database")
	asked, err := e.eng.AskForeman(e.ctx, "", "first wake", "cli")
	if err != nil || asked.Outcome != engine.WakeWoken {
		t.Fatalf("ask the foreman = %+v, %v; want a turn", asked, err)
	}
	firstID := e.int64Of("SELECT id FROM jobs WHERE key = ? AND status = 'queued'", key)
	e.waitJob(firstID, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if sid := e.strOf("SELECT harness_session_id FROM sessions WHERE key = ?", key); sid != "fresh-sess" {
		t.Fatalf("stored session after the fallback = %q, want fresh-sess", sid)
	}
	second := e.submitForemanTurn("second wake")
	e.waitJob(second.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })

	data, err := os.ReadFile(filepath.Join(e.foremanScratch(), "resumes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"); !slices.Equal(got, []string{"stale-sess", "", "fresh-sess"}) {
		t.Errorf("resume ids tried = %q, want the stale one, none on the fallback, then fresh-sess", got)
	}
	fallback, err := os.ReadFile(filepath.Join(e.foremanScratch(), "prompt-2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fallback), "<digest>\n") || !strings.Contains(string(fallback), "the export worker lost its database") ||
		!strings.Contains(string(fallback), "first wake") {
		t.Errorf("the fallback run's prompt lacks the digest or the first wake's inbox:\n%s", fallback)
	}
	next, err := os.ReadFile(filepath.Join(e.foremanScratch(), "prompt-3.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(next), "<digest>") || !strings.Contains(string(next), "second wake") {
		t.Errorf("the turn after the fallback = %q; want the second wake without a digest", next)
	}
}

// TestRunnerSessionTurnAcceptedResumeKeepsPromptByteForByte: when the
// CLI accepts the resumed session, the grant's second prompt is ignored
// and the CLI gets the first prompt with the checkout note, byte for byte.
func TestRunnerSessionTurnAcceptedResumeKeepsPromptByteForByte(t *testing.T) {
	t.Parallel()
	script := writeWorkerScript(t, `cat > prompt.txt
printf '%s' "$BRIGADA_FAKE_RESUME" > resume.txt
`+fakeResultScript("accepted"))
	run := func(fresh string) {
		t.Helper()
		checkout := t.TempDir()
		r, completions := sessionTurnRun(t, script)
		r.grant.ResumeSessionID = "sess-1"
		r.grant.FreshPrompt = fresh
		r.runSessionTurn(context.Background(), reviewerCaller(t.TempDir(), checkout))
		if got := completions(); len(got) != 1 || got[0].Error != "" {
			t.Fatalf("completions = %+v, want one clean completion", got)
		}
		data, err := os.ReadFile(filepath.Join(checkout, "prompt.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if want := "wake\nreviewer checkout: " + checkout; string(data) != want {
			t.Errorf("accepted resume prompt = %q, want %q", data, want)
		}
		if res, _ := os.ReadFile(filepath.Join(checkout, "resume.txt")); string(res) != "sess-1" {
			t.Errorf("resumed session = %q, want sess-1", res)
		}
	}
	run("")
	run("<digest>fresh prompt with note</digest>")
}

// TestRunnerForemanTurnManualJobRejectedResumeKeepsOwnText: a foreman job
// submitted by hand holds no inbox rows and so gets no second prompt; if
// the CLI refuses its resume, the fresh run still gets its own text.
func TestRunnerForemanTurnManualJobRejectedResumeKeepsOwnText(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, engine.Config{})
	e.seedProject("")
	e.setForeman("fake", "fake-1")
	key := "foreman:" + strconv.FormatInt(e.project, 10)
	if err := e.update(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, 'stale-sess', 'active', ?)`, key, e2eSeedTS)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e.eng.Submit(e.ctx, engine.SubmitParams{
		Key: key, ProjectID: e.project, Kind: engine.KindForeman, Mode: engine.ModeSession, Prompt: "manual instructions",
	})
	if err != nil || res.JobID == 0 {
		t.Fatalf("submit manual foreman job = %+v, %v", res, err)
	}
	worker := `
cat > prompt.txt
if [ -n "$BRIGADA_FAKE_RESUME" ]; then
  echo "No conversation found with session ID: $BRIGADA_FAKE_RESUME" >&2
  exit 1
fi
echo '{"type":"system_init","session_id":"fresh-sess"}'
echo '{"type":"result","text":"manual done"}'
`
	p := e.startRunner(writeWorkerScript(t, worker), 100*time.Millisecond)
	defer p.stop(t)

	done := e.waitJob(res.JobID, func(j *engine.JobInfo) bool { return j.Status == "done" })
	if got := e.workerResult(done).Summary; got != "manual done" {
		t.Fatalf("manual turn summary = %q, want manual done", got)
	}
	head := strings.TrimSpace(git(t, e.foremanCheckout(), "rev-parse", "HEAD"))
	want := foreman.WithCheckout("manual instructions", foreman.Checkout{Path: e.foremanCheckout(), Branch: "main", Commit: head})
	if got := e.scratchFile("prompt.txt"); got != want {
		t.Errorf("fresh run prompt = %q, want the manual text with the checkout note %q", got, want)
	}
}

// TestRunnerForemanTurnFreshFallbackTooBigHoldsForeman: when the resumed
// prompt fits the argument limit but the second prompt's digest pushes
// it over, the fresh run is refused as prompt_too_big before it starts;
// the hold stands, the rows go back uncounted and the stored session id
// stays in place.
func TestRunnerForemanTurnFreshFallbackTooBigHoldsForeman(t *testing.T) {
	t.Parallel()
	onlyWithArgLimit(t)
	clk := newManualClock()
	e := newTestEnv(t, engine.Config{Now: clk.Now})
	e.seedProject("")
	e.setForeman("opencode", "oc-1")
	// The built-in instructions are in the prompt too, so the filler gives
	// way as they grow and the prompt keeps its size.
	filler := strings.Repeat("i", 122779-len(foreman.Instructions()))
	if err := e.update(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO role_instructions (project_id, role, text, source, updated_at)
			VALUES (?, 'foreman', ?, 'local', ?)`, e.project, filler, e2eSeedTS); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
			VALUES (?, 'stale-sess', 'active', ?)`, "foreman:"+strconv.FormatInt(e.project, 10), e2eSeedTS)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	asked, err := e.eng.AskForeman(e.ctx, "", "wake for the export "+strings.Repeat("x", 6500), "cli")
	if err != nil || asked.Outcome != engine.WakeWoken {
		t.Fatalf("ask the foreman = %+v, %v; want a turn", asked, err)
	}
	turnID := e.int64Of("SELECT id FROM jobs WHERE key = ? AND status = 'queued'", "foreman:"+strconv.FormatInt(e.project, 10))
	if n := len(e.strOf("SELECT prompt FROM jobs WHERE id = ?", turnID)); n < 128000 || n > 130500 {
		t.Fatalf("queued prompt = %d bytes, want it just under the 131,072-byte argument limit", n)
	}
	worker := writeWorkerScript(t, `
if [ -n "$BRIGADA_FAKE_RESUME" ]; then
  echo "No conversation found with session ID: $BRIGADA_FAKE_RESUME" >&2
  exit 1
fi
echo '{"type":"system_init","session_id":"held-sess-1"}'
echo '{"type":"result","text":"read it all"}'
`)
	p := e.startRunner(worker, 100*time.Millisecond, func(c *Config) {
		c.Agents = []api.Agent{{Adapter: "fake", Harness: "opencode", Model: "oc-1", Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}}
		c.Adapters = []adapter.Adapter{&fake.Adapter{Script: worker, PromptArg: true}}
	})
	defer p.stop(t)
	job := e.waitJob(turnID, ended)
	if job.Status != "failed" || !strings.Contains(e.errorResult(job), "the prompt is too big for opencode") {
		t.Fatalf("turn = %s: %s; want prompt_too_big on the second prompt", job.Status, e.errorResult(job))
	}
	if n := e.int64Of("SELECT COUNT(*) FROM events WHERE kind = 'foreman_prompt_too_big'"); n != 1 {
		t.Errorf("foreman_prompt_too_big events = %d, want 1", n)
	}
	if n := e.int64Of("SELECT COUNT(*) FROM foreman_inbox WHERE state = 'pending' AND attempts = 0"); n != 1 {
		t.Errorf("pending rows uncounted = %d, want 1", n)
	}
	if sid := e.strOf("SELECT harness_session_id FROM sessions WHERE key = ?", "foreman:"+strconv.FormatInt(e.project, 10)); sid != "stale-sess" {
		t.Errorf("stored session = %q, want stale-sess kept", sid)
	}
	if got := e.needs("foreman"); len(got) != 1 || !strings.Contains(got[0].Reason, "the prompt is too big") {
		t.Errorf("needs-you = %+v, want the foreman prompt hold", got)
	}
}
