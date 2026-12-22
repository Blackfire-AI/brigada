package runner

// A session the real opencode adapter is refused: the turn runs again
// without -s in the same job and stores the new chat's id.

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// refusedUUID is an id a client made up, as `brigada attach` writes back
// when it could not name the chat's own session (warnUnnamed): the next
// headless turn is refused it and starts fresh.
const refusedUUID = "5f0c2a4e-9d3b-4c61-8a57-2b1e6f7d9c10"

const opencodeModel = "opencode-go/glm-5.3"

func TestOpencodeRefusedSessionStartsFresh(t *testing.T) {
	for _, name := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, cli := range []struct{ name, version, redirect, refusal string }{
		{"1.19.6", "1.19.6", ">&2", "\x1b[91m\x1b[1mError: \x1b[0mSession not found\n"},
		{"2.4.2", "opencode v2.4.2", "", `{"type":"error","timestamp":1797471929395,"sessionID":"","error":{"type":"unknown","message":"Expected a string starting with \"ses\"\n  at [\"sessionID\"]"}}` + "\n"},
	} {
		{
			t.Run(cli.name, func(t *testing.T) {
				dir := t.TempDir()
				refusal := filepath.Join(dir, "refusal")
				if err := os.WriteFile(refusal, []byte(cli.refusal), 0o600); err != nil {
					t.Fatal(err)
				}
				resumes := filepath.Join(dir, "resumes")
				script := writeWorkerScript(t, `
case "$*" in
--version) echo '`+cli.version+`'; exit 0 ;;
esac
resume=
prev=
for arg in "$@"; do
  [ "$arg" = "--" ] && break
  [ "$prev" = "-s" ] && resume=$arg
  prev=$arg
done
printf '%s\n' "$resume" >> '`+resumes+`'
if [ -n "$resume" ]; then
  cat '`+refusal+`' `+cli.redirect+`
  exit 1
fi
echo '{"type":"step_start","sessionID":"ses_new","part":{"type":"step-start"}}'
echo '{"type":"text","sessionID":"ses_new","part":{"type":"text","text":"started fresh"}}'
echo '{"type":"step_finish","sessionID":"ses_new","part":{"type":"step-finish","reason":"stop","tokens":{"input":1,"output":1}}}'
`)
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
						VALUES (?, ?, 'active', '2026-01-01T00:00:00Z')`, key, refusedUUID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				job := e.submitForemanTurn("a wake with a made-up session id stored").JobID
				done := e.waitJob(job, func(j *engine.JobInfo) bool {
					return j.Status == "done" || j.Status == "failed" || j.Status == "stalled"
				})
				if done.Status != "done" {
					t.Fatalf("turn = %s result=%s; want done after starting fresh in place", done.Status, done.Result)
				}
				data, err := os.ReadFile(resumes)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"); !slices.Equal(got, []string{refusedUUID, ""}) {
					t.Errorf("resume ids tried = %q, want the stored UUID, then none", got)
				}
				// The key's id is the one the completion carried.
				if got := e.strOf("SELECT harness_session_id FROM sessions WHERE key = ?", key); got != "ses_new" {
					t.Errorf("stored session = %q, want ses_new", got)
				}
			})
		}
	}
}
