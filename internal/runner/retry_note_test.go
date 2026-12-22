package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter/codex"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/prompt"
)

const (
	retryNotePlain  = "Reconnecting... 1/5 (stream disconnected before completion)"
	retryNoteSecond = "Reconnecting... 2/5 (stream disconnected before completion)"
	retryNoteOutage = "Reconnecting... 1/5 (We’re currently experiencing high demand, which may cause temporary errors.)"
	retryNoteLimit  = "Reconnecting... 3/5 (You've hit your usage limit. Try again later.)"
)

// codexScript writes a fake codex CLI that consumes stdin and prints the
// given --json lines, then exits with exitCode.
func codexScript(t *testing.T, exitCode int, lines ...string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("cat > /dev/null\ncat <<'EOF'\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	b.WriteString("EOF\n")
	fmt.Fprintf(&b, "exit %d\n", exitCode)
	return writeWorkerScript(t, b.String())
}

func codexAgent(cfg *Config, script string) {
	cfg.Agents[0].Adapter = "codex"
	cfg.Agents[0].Harness = "codex"
	cfg.Agents[0].Model = "default"
	cfg.Adapters[0] = &codex.Adapter{Binary: script}
}

func codexTurnRun(t *testing.T, script string) (*jobRun, func() []sessionTurnCompletion) {
	t.Helper()
	r, completions := sessionTurnRun(t, "")
	codexAgent(r.cfg, script)
	return r, completions
}

func codexErrorLine(text string) string {
	data, _ := json.Marshal(map[string]string{"type": "error", "message": text})
	return string(data)
}

func codexMessageLine(text string) string {
	data, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]string{"type": "agent_message", "text": text},
	})
	return string(data)
}

// TestCodexRetryNoteThenGoodResultIsDone: a Reconnecting... n/m note
// after turn.started — outage, plain disconnect or limit wording — is a
// warning, so a run that then answers cleanly is done, for a worker and a
// review.
func TestCodexRetryNoteThenGoodResultIsDone(t *testing.T) {
	for _, note := range []string{retryNoteOutage, retryNotePlain, retryNoteLimit} {
		t.Run(note, func(t *testing.T) {
			e := newTestEnv(t, engine.Config{})
			e.seedProject(newRemote(t))
			task := e.seedTask("", `test "$(cat work.txt)" = hello`)
			job := e.submitWork(task, prompt.ComposeWorkerPrompt("Add work.txt.", "", ""))
			markerDir(t)
			script := writeWorkerScript(t, `cat > /dev/null
echo hello > work.txt
git add -A
git commit -qm 'fake work: add work.txt'
cat <<'EOF'
{"type":"thread.started","thread_id":"t1"}
{"type":"turn.started"}
`+codexErrorLine(note)+`
`+codexMessageLine(`{"status":"done","summary":"added work.txt"}`)+`
{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}
EOF
`)
			p := e.startRunner(script, 100*time.Millisecond, func(cfg *Config) { codexAgent(cfg, script) })
			defer p.stop(t)
			done := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
			if res := e.workerResult(done); res.Status != statusDone {
				t.Fatalf("worker result = %+v, want done after a retry note", res)
			}
			e.assertNoWorktrees()
		})
	}

	t.Run("review", func(t *testing.T) {
		verdict := `reviewed. {"verdict":"approve","findings":"all good"}`
		script := codexScript(t, 0,
			`{"type":"thread.started","thread_id":"t1"}`,
			`{"type":"turn.started"}`,
			codexErrorLine(retryNotePlain),
			codexMessageLine(verdict),
			`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`,
		)
		r, completions := codexTurnRun(t, script)
		exitErr := r.runWorker(context.Background(), &codex.Adapter{Binary: script}, "default", t.TempDir(), nil)
		r.finishReview(context.Background(), &codex.Adapter{Binary: script}, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error != "" || !strings.Contains(got[0].Result, `"approve"`) {
			t.Fatalf("review completions = %+v, want the verdict after a retry note", got)
		}
	})
}

// TestCodexRetryNoteThenTurnFailed: a retry note followed by turn.failed
// fails with the cause and kind of turn.failed, not the note.
func TestCodexRetryNoteThenTurnFailed(t *testing.T) {
	script := codexScript(t, 1,
		`{"type":"turn.started"}`,
		codexErrorLine(retryNotePlain),
		`{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again later."}}`,
	)
	r, completions := codexTurnRun(t, script)
	ad := &codex.Adapter{Binary: script}
	exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
	r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
	got := completions()
	if len(got) != 1 || got[0].ErrorKind != "limit" ||
		got[0].Error != "reviewer CLI failed (limit): You've hit your usage limit. Try again later." {
		t.Fatalf("completions = %+v, want the limit failure from turn.failed", got)
	}
}

// TestCodexRetryNoteDiesWithoutResultOrVerdict: a run whose stream named
// no failure (no cliError, no turn.failed) but ended after a retry note
// is no success: a worker without a result salvages its edits and names
// the note, a session turn fails even on exit 0 when nothing followed
// the note, and a review without a verdict fails with the note.
func TestCodexRetryNoteDiesWithoutResultOrVerdict(t *testing.T) {
	for _, code := range []int{1, 0} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			t.Run("worker", func(t *testing.T) {
				remote := newRemote(t)
				e := newTestEnv(t, engine.Config{})
				e.seedProject(remote)
				task := e.seedTask("", "true")
				job := e.submitWork(task, prompt.ComposeWorkerPrompt("Do something.", "", ""))
				markerDir(t)
				script := writeWorkerScript(t, fmt.Sprintf(`cat > /dev/null
echo edited > work.txt
cat <<'EOF'
{"type":"turn.started"}
%s
EOF
exit %d
`, codexErrorLine(retryNotePlain), code))
				p := e.startRunner(script, 100*time.Millisecond, func(cfg *Config) { codexAgent(cfg, script) })
				defer p.stop(t)
				failed := e.waitJob(job, func(j *engine.JobInfo) bool { return j.Status == "done" })
				res := e.workerResult(failed)
				if res.Status != statusFailed || res.Reason != reasonNoResult || !strings.Contains(res.Summary, retryNotePlain) {
					t.Errorf("worker result = %+v, want no-result naming the retry note", res)
				}
				if res.Summary == "" || !strings.Contains(res.Summary, "salvage") {
					t.Errorf("worker summary = %q, want the salvaged edits named", res.Summary)
				}
				if cooling := e.strOf("SELECT COALESCE(cooling_until, '') FROM agents WHERE id = (SELECT agent_id FROM jobs WHERE id = ?)", job); cooling != "" {
					t.Errorf("cooling_until = %q, want no cooling for a note's death", cooling)
				}
				e.assertNoWorktrees()
			})

			t.Run("review", func(t *testing.T) {
				script := codexScript(t, code,
					`{"type":"turn.started"}`,
					codexMessageLine("I read the diff, maybe fine"),
					codexErrorLine(retryNotePlain),
				)
				r, completions := codexTurnRun(t, script)
				ad := &codex.Adapter{Binary: script}
				exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
				r.finishReview(context.Background(), ad, exitErr)
				got := completions()
				if len(got) != 1 || got[0].Error == "" || got[0].ErrorKind != "" ||
					!strings.Contains(got[0].Error, "no verdict") || !strings.Contains(got[0].Error, retryNotePlain) {
					t.Fatalf("review completions = %+v, want an ordinary failure naming no verdict and the note", got)
				}
			})

			t.Run("session turn", func(t *testing.T) {
				script := codexScript(t, code,
					`{"type":"turn.started"}`,
					codexErrorLine(retryNotePlain),
				)
				r, completions := codexTurnRun(t, script)
				ad := &codex.Adapter{Binary: script}
				exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
				r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
				got := completions()
				if len(got) != 1 || got[0].Error == "" || got[0].ErrorKind != "" || !strings.Contains(got[0].Error, retryNotePlain) {
					t.Fatalf("turn completions = %+v, want an ordinary failure naming the note", got)
				}
			})
		})
	}
}

// TestCodexRetryNoteFollowedByMessageOrSecondNote: on exit 0 a session
// turn that spoke or used tokens after the note is done; two notes name
// the last one in the failure.
func TestCodexRetryNoteFollowedByMessageOrSecondNote(t *testing.T) {
	t.Run("message after note on exit 0", func(t *testing.T) {
		script := codexScript(t, 0,
			`{"type":"turn.started"}`,
			codexErrorLine(retryNotePlain),
			codexMessageLine("recovered and answered"),
			`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`,
		)
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error != "" || !strings.Contains(got[0].Result, "recovered and answered") {
			t.Fatalf("completions = %+v, want done when a message followed the note", got)
		}
	})

	t.Run("last of two notes", func(t *testing.T) {
		script := codexScript(t, 1,
			`{"type":"turn.started"}`,
			codexErrorLine(retryNotePlain),
			codexErrorLine(retryNoteSecond),
		)
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || !strings.Contains(got[0].Error, retryNoteSecond) || strings.Contains(got[0].Error, retryNotePlain) {
			t.Fatalf("completions = %+v, want only the last retry note", got)
		}
	})
}

// TestCodexRetryNoteWithTrailingWarningOrUsage: on exit 0 a warning or
// error after a retry note does not hide it, while a message or usage
// after it makes the turn done.
func TestCodexRetryNoteWithTrailingWarningOrUsage(t *testing.T) {
	t.Run("error item after note on exit 0", func(t *testing.T) {
		script := codexScript(t, 0,
			`{"type":"turn.started"}`,
			codexErrorLine(retryNotePlain),
			`{"type":"item.completed","item":{"type":"error","message":"something odd"}}`,
		)
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error == "" || got[0].ErrorKind != "" || !strings.Contains(got[0].Error, retryNotePlain) {
			t.Fatalf("completions = %+v, want an ordinary failure naming the retry note", got)
		}
	})

	t.Run("stderr error after note on exit 0", func(t *testing.T) {
		r, completions := codexTurnRun(t, codexScript(t, 0))
		ad := &codex.Adapter{}
		feedCodex(r, ad, `{"type":"turn.started"}`, codexErrorLine(retryNotePlain))
		r.recordEvent(ad, []byte(`{"type":"error","message":"something odd"}`), true)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, nil)
		got := completions()
		if len(got) != 1 || got[0].Error == "" || got[0].ErrorKind != "" || !strings.Contains(got[0].Error, retryNotePlain) {
			t.Fatalf("completions = %+v, want an ordinary failure naming the retry note", got)
		}
	})

	t.Run("error item then message", func(t *testing.T) {
		script := codexScript(t, 0,
			`{"type":"turn.started"}`,
			codexErrorLine(retryNotePlain),
			`{"type":"item.completed","item":{"type":"error","message":"something odd"}}`,
			codexMessageLine("recovered and answered"),
		)
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error != "" || !strings.Contains(got[0].Result, "recovered and answered") {
			t.Fatalf("completions = %+v, want done when a message followed the note", got)
		}
	})

	t.Run("usage only after note", func(t *testing.T) {
		script := codexScript(t, 0,
			`{"type":"turn.started"}`,
			codexErrorLine(retryNotePlain),
			`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`,
		)
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error != "" || !strings.Contains(got[0].Result, statusDone) {
			t.Fatalf("completions = %+v, want done when usage followed the note", got)
		}
	})
}

// TestCodexRunWithoutRetryNoteUnchanged: without a retry note, the three
// finish paths keep their old text and outcome.
func TestCodexRunWithoutRetryNoteUnchanged(t *testing.T) {
	t.Run("session turn exit", func(t *testing.T) {
		script := codexScript(t, 3, `{"type":"turn.started"}`)
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error != "reviewer CLI exited with exit status 3" {
			t.Fatalf("completions = %+v, want the plain exit failure", got)
		}
	})

	t.Run("review without verdict", func(t *testing.T) {
		script := codexScript(t, 0, codexMessageLine("all looked fine"))
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishReview(context.Background(), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Result != emptyVerdictBlock {
			t.Fatalf("completions = %+v, want the empty verdict", got)
		}
	})

	t.Run("another error after turn.started", func(t *testing.T) {
		script := codexScript(t, 1, `{"type":"turn.started"}`, codexErrorLine(retryNotePlain), codexErrorLine("something odd"))
		r, completions := codexTurnRun(t, script)
		ad := &codex.Adapter{Binary: script}
		exitErr := r.runWorker(context.Background(), ad, "default", t.TempDir(), nil)
		r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), ad, exitErr)
		got := completions()
		if len(got) != 1 || got[0].Error != "reviewer CLI failed (other): something odd" {
			t.Fatalf("completions = %+v, want the post-turn.started error", got)
		}
	})
}

// TestCodexEmptyStreamExitZero: a session turn whose CLI prints no
// events and exits 0 completes done, with no retry note to report.
func TestCodexEmptyStreamExitZero(t *testing.T) {
	t.Parallel()
	r, completions := codexTurnRun(t, codexScript(t, 0))
	r.finishSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()), &codex.Adapter{}, nil)
	got := completions()
	if len(got) != 1 || got[0].Error != "" || !strings.Contains(got[0].Result, statusDone) {
		t.Fatalf("completions = %+v, want done on an empty stream", got)
	}
}

// TestCodexResumeRejectedDropsFirstAttemptNote: when codex refuses the
// session resume, the turn starts fresh in place and a retry note from
// the refused attempt does not leak into the fresh run's record.
func TestCodexResumeRejectedDropsFirstAttemptNote(t *testing.T) {
	t.Parallel()
	script := writeWorkerScript(t, `cat > /dev/null
case " $* " in
  *" resume stale-thread "*)
    cat <<'EOF'
{"type":"thread.started","thread_id":"old"}
{"type":"turn.started"}
`+codexErrorLine(retryNotePlain)+`
{"type":"error","message":"session not found"}
EOF
    exit 1
    ;;
esac
cat <<'EOF'
{"type":"thread.started","thread_id":"fresh"}
{"type":"turn.started"}
`+codexMessageLine("started fresh")+`
EOF
`)
	r, completions := codexTurnRun(t, script)
	r.grant.Agent = "codex"
	r.grant.AgentModel = "default"
	r.grant.ResumeSessionID = "stale-thread"
	r.runSessionTurn(context.Background(), reviewerCaller(t.TempDir(), t.TempDir()))
	got := completions()
	if len(got) != 1 || got[0].Error != "" || !strings.Contains(got[0].Result, "started fresh") {
		t.Fatalf("completions = %+v, want a clean fresh start", got)
	}
	if strings.Contains(got[0].Result, "Reconnecting") {
		t.Errorf("the refused attempt's retry note leaked into the fresh run: %+v", got[0])
	}
}
