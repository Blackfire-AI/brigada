package runner

// opencode 2.x opens an empty session under an id it does not know, so a
// foreman turn asks it for its stored session first.

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// SessionGone passes the optional adapter.SessionChecker through startRunner's
// wrapper, as ExplainFailure does adapter.FailureExplainer.
func (a envAdapter) SessionGone(ctx context.Context, cmd *exec.Cmd, sessionID string) bool {
	c, ok := a.Adapter.(adapter.SessionChecker)
	return ok && c.SessionGone(ctx, cmd, sessionID)
}

const lostSession = "ses_0123456789abcdefghijklmnop"

// lostAnswer and failedAnswer are the shell of the stand-in's `api get`:
// a session the CLI does not know, and a check that fails otherwise.
const (
	lostAnswer   = `printf '{"_tag":"SessionNotFoundError","sessionID":"` + lostSession + `","message":"Session not found"}'; exit 1`
	failedAnswer = `printf '{"_tag":"ServiceUnavailableError"}'; exit 1`
)

// lostCLI writes a stand-in 2.x whose `api get` is answer. In dir it
// appends a line to "checks" per check and the resumed id to "runs" per
// run, and leaves the run's prompt in "prompt".
func lostCLI(t *testing.T, dir, answer string) string {
	t.Helper()
	return writeWorkerScript(t, `
case "$*" in
--version) echo 'opencode v2.4.2'; exit 0 ;;
'--standalone api get '*) echo "$4" >> '`+dir+`/checks'; `+answer+` ;;
esac
resume=
prev=
for arg in "$@"; do
  [ "$prev" = "-s" ] && resume=$arg
  prev=$arg
done
cat > '`+dir+`/prompt'
printf '%s\n' "$resume" >> '`+dir+`/runs'
id=${resume:-ses_new}
echo '{"type":"step_start","sessionID":"'$id'","part":{"type":"step-start"}}'
echo '{"type":"text","sessionID":"'$id'","part":{"type":"text","text":"done"}}'
echo '{"type":"step_finish","sessionID":"'$id'","part":{"type":"step-finish","reason":"stop","tokens":{"input":1,"output":1}}}'
`)
}

func clearOpencodeEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func readLines(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestOpencodeLostSessionTurn(t *testing.T) {
	clearOpencodeEnv(t)
	for _, tc := range []struct{ name, answer, ran, stored string }{
		{"lost", lostAnswer, "\n", "ses_new"},
		{"failing check", failedAnswer, lostSession + "\n", lostSession},
	} {
		{
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				script := lostCLI(t, dir, tc.answer)
				e := newTestEnv(t, engine.Config{})
				remote := newRemote(t)
				e.seedProject(remote)
				e.setForeman("opencode", opencodeModel)
				p := e.startRunner("", 100*time.Millisecond, func(cfg *Config) {
					cfg.Agents = []api.Agent{{Adapter: "opencode", Harness: "opencode", Model: opencodeModel, Family: "testfam", Account: "acct-1", Classes: []string{"implement", "review", "answer"}}}
					cfg.Adapters = []adapter.Adapter{&opencode.Adapter{Binary: script}}
				})
				defer p.stop(t)
				e.waitUntil("the agent to register", func() bool { return e.int64Of("SELECT COUNT(*) FROM agents") == 1 })

				key := "foreman:" + strconv.FormatInt(e.project, 10)
				if err := e.update(func(tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO sessions (key, harness_session_id, state, created_at)
						VALUES (?, ?, 'active', ?)`, key, lostSession, e2eSeedTS)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				seedForemanEvent(t, e, "the export worker lost its database")
				asked, err := e.eng.AskForeman(e.ctx, "", "include the totals row too", "cli")
				if err != nil || asked.Outcome != engine.WakeWoken {
					t.Fatalf("ask the foreman = %+v, %v; want a turn", asked, err)
				}
				job := e.int64Of("SELECT id FROM jobs WHERE key = ? AND status = 'queued'", key)
				done := e.waitJob(job, func(j *engine.JobInfo) bool {
					return j.Status == "done" || j.Status == "failed" || j.Status == "stalled"
				})
				if done.Status != "done" {
					t.Fatalf("turn = %s result=%s; want done", done.Status, done.Result)
				}
				if got := readLines(t, filepath.Join(dir, "runs")); got != tc.ran {
					t.Errorf("the CLI ran with resume ids %q, want %q", got, tc.ran)
				}
				if got := readLines(t, filepath.Join(dir, "checks")); got != "/api/session/"+lostSession+"\n" {
					t.Errorf("checks = %q, want one of the stored session", got)
				}
				if tc.name == "lost" {
					if prompt := readLines(t, filepath.Join(dir, "prompt")); !strings.Contains(prompt, "<digest>\n") ||
						!strings.Contains(prompt, "include the totals row too") || !strings.Contains(prompt, "the export worker lost its database") {
						t.Errorf("the fresh prompt lacks the digest, user message or event:\n%s", prompt)
					}
				}
				if got := e.strOf("SELECT harness_session_id FROM sessions WHERE key = ?", key); got != tc.stored {
					t.Errorf("stored session = %q, want %q", got, tc.stored)
				}
			})
		}
	}
}

// TestOpencodeFixRoundMakesNoSessionCheck: a fix round carries its whole
// spec, and resumes as it is.
func TestOpencodeFixRoundMakesNoSessionCheck(t *testing.T) {
	clearOpencodeEnv(t)
	dir := t.TempDir()
	cfg := &Config{}
	cfg.Clock.fill()
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &jobRun{cfg: cfg, grant: &api.JobGrant{Kind: "fix", Agent: "opencode", Prompt: "p", Permission: "deny",
		Mode: string(engine.ModeSession), ResumeSessionID: lostSession}}
	if err := r.runWorker(context.Background(), &opencode.Adapter{Binary: lostCLI(t, dir, lostAnswer)}, "m", dir, nil); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, filepath.Join(dir, "runs")); got != lostSession+"\n" {
		t.Errorf("the CLI ran with resume ids %q, want the stored one", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "checks")); !os.IsNotExist(err) {
		t.Errorf("a check was made: %v", err)
	}
}
