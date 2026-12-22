package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/adapter/opencode"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
)

// opencodeHeadlessScript writes a fake opencode 2.x CLI that records its
// arguments and stdin and prints one result block as an opencode text event.
func opencodeHeadlessScript(t *testing.T, workerText string) (script, argsFile, stdinFile string) {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"type":      "text",
		"sessionID": "ses_note",
		"part":      map[string]any{"type": "text", "text": workerText},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	stdinFile = filepath.Join(dir, "stdin")
	script = writeWorkerScript(t, `if [ "$1" = --version ]; then echo 'opencode v2.4.2'; exit 0; fi
printf '%s\n' "$@" > '`+argsFile+`'
cat > '`+stdinFile+`'
cat <<'EOF_OPENCODE_TEXT'
`+string(line)+`
EOF_OPENCODE_TEXT
`)
	return script, argsFile, stdinFile
}

type headlessRunResult struct {
	comp    sessionTurnCompletion
	res     WorkerResult
	keys    []string
	args    string
	stdin   string
	ran     bool
	exitErr error
}

// runOpencodeHeadless drives runWorker and finish on one opencode job with
// no engine behind the completions (sessionTurnRun catches them on the wire).
func runOpencodeHeadless(t *testing.T, model, effort string, harnessEnv []string, setup func(t *testing.T), workerText string) headlessRunResult {
	t.Helper()
	clearOpencodeEnv(t)
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	if setup != nil {
		setup(t)
	}
	script, argsFile, stdinFile := opencodeHeadlessScript(t, workerText)
	r, completions := sessionTurnRun(t, script)
	ad := &opencode.Adapter{Binary: script}
	r.grant.Kind = string(engine.KindWork)
	r.grant.Mode = string(engine.ModeFresh)
	r.grant.Agent = "opencode"
	r.grant.AgentModel = model
	r.grant.Effort = effort
	r.grant.Permission = "allow"
	r.grant.Prompt = "headless prompt line one\nline two"
	if harnessEnv != nil {
		r.cfg.HarnessEnv = map[string][]string{"opencode": harnessEnv}
	}
	workdir := t.TempDir()
	exitErr := r.runWorker(context.Background(), ad, model, workdir, nil)
	r.finish(context.Background(), ad, cleanQuestionWorkspace(t, workdir), exitErr)

	out := headlessRunResult{exitErr: exitErr, ran: fileExists(argsFile)}
	got := completions()
	if len(got) != 1 {
		t.Fatalf("completions = %+v, want one", got)
	}
	out.comp = got[0]
	if got[0].Result != "" {
		if err := json.Unmarshal([]byte(got[0].Result), &out.res); err != nil {
			t.Fatalf("decode result %q: %v", got[0].Result, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(got[0].Result), &fields); err != nil {
			t.Fatalf("decode result fields %q: %v", got[0].Result, err)
		}
		for k := range fields {
			out.keys = append(out.keys, k)
		}
		slices.Sort(out.keys)
	}
	if data, err := os.ReadFile(argsFile); err == nil {
		out.args = string(data)
	}
	if data, err := os.ReadFile(stdinFile); err == nil {
		out.stdin = string(data)
	}
	return out
}

// cleanQuestionWorkspace gives finish a real, clean repository at its start
// commit, so a needs_help run has nothing to salvage and these tests stay
// about the command note rather than the worktree fixture.
func cleanQuestionWorkspace(t *testing.T, dir string) *workspace {
	t.Helper()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "-c", "user.name=test", "-c", "user.email=test@brigada.invalid", "commit", "--allow-empty", "-qm", "start")
	return &workspace{dir: dir, branch: "main", base: strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestHeadlessUncertainDropCarriesNoteInSummary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		model    string
		effort   string
		harness  []string
		setup    func(t *testing.T)
		wantReas string
	}{
		{
			name:   "ambient OPENCODE_CONFIG_CONTENT model",
			model:  "default",
			effort: "high",
			setup: func(t *testing.T) {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
			},
			wantReas: "OPENCODE_CONFIG_CONTENT model",
		},
		{
			name:     "configured env.opencode HOME",
			model:    "default",
			effort:   "high",
			harness:  []string{"HOME=" + t.TempDir()},
			wantReas: "env.opencode.HOME",
		},
		{
			// A headless job reads no config file of the user's, so a
			// configured content document is a source that still reaches
			// it and makes the default uncertain.
			name:     "configured OPENCODE_CONFIG_CONTENT without a model",
			model:    "default",
			effort:   "high",
			harness:  []string{`OPENCODE_CONFIG_CONTENT={"theme":"dark"}`},
			wantReas: "env.opencode.OPENCODE_CONFIG_CONTENT",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantReason := tc.wantReas
			out := runOpencodeHeadless(t, tc.model, tc.effort, tc.harness, tc.setup, `{"status":"needs_help","summary":"base summary","question":"which?"}`)
			if out.exitErr != nil || out.comp.Error != "" || out.comp.ErrorKind != "" {
				t.Fatalf("note failed or broke the job: exitErr=%v comp=%+v", out.exitErr, out.comp)
			}
			wantNote := "effort " + tc.effort + " isn't used: the default model is uncertain (" + wantReason + "), leaving model and effort to opencode"
			if wantSummary := "base summary; " + wantNote; out.res.Summary != wantSummary {
				t.Errorf("Summary = %q\nwant      %q", out.res.Summary, wantSummary)
			}
			if out.res.Status != statusNeedsHelp || out.res.Reason != "" || out.res.Question != "which?" {
				t.Errorf("result contract changed: %+v", out.res)
			}
			if strings.Contains(out.args, "-m\n") || strings.Contains(out.args, "#"+tc.effort) {
				t.Errorf("args = %q, want the effort dropped", out.args)
			}
			if wantPrompt := "headless prompt line one\nline two"; out.stdin != wantPrompt {
				t.Errorf("CLI stdin = %q, want the job prompt %q", out.stdin, wantPrompt)
			}
			if wantKeys := []string{"question", "status", "summary"}; !slices.Equal(out.keys, wantKeys) {
				t.Errorf("result JSON keys = %q, want %q (no new result field)", out.keys, wantKeys)
			}
			if strings.Contains(out.res.Summary, "\n") {
				t.Errorf("summary note spans lines, which history renders as extra lines: %q", out.res.Summary)
			}
			// Rendered from the completion's recorded result as history renders a worker_result message.
			var readable bytes.Buffer
			items := []history.Item{{Type: history.TypeMessage, Kind: "worker_result", Author: "worker", Content: out.comp.Result, CreatedAt: "2026-12-18T12:00:00Z"}}
			if err := history.RenderReadable(&readable, items, time.UTC); err != nil {
				t.Fatal(err)
			}
			wantHistory := "status=needs_help\n  summary=base summary; " + wantNote + "\n  question=which?\n"
			if !strings.Contains(readable.String(), wantHistory) {
				t.Errorf("rendered history %q, want it to contain %q", readable.String(), wantHistory)
			}
		})
	}
}

func TestHeadlessNoteLeavesStatusesAndFieldSetUnchanged(t *testing.T) {
	const workerText = `{"status":"needs_help","summary":"base summary","question":"which?"}`
	type row struct {
		out      headlessRunResult
		wantArgs bool
	}
	rows := map[string]row{}
	for _, tc := range []struct {
		name     string
		model    string
		effort   string
		setup    func(t *testing.T)
		hasModel bool
	}{
		{
			name:   "uncertain drop has note",
			model:  "default",
			effort: "high",
			setup: func(t *testing.T) {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
			},
		},
		{
			name:   "named model holds effort",
			model:  "named/model",
			effort: "high",
			setup: func(t *testing.T) {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
			},
			hasModel: true,
		},
		{
			// The user's config names a default model, but a headless job
			// reads none of it: no model is named, and the drop is no
			// uncertainty, so no note.
			name:   "the user's default names no model",
			model:  "default",
			effort: "high",
			setup: func(t *testing.T) {
				dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "opencode.json"), []byte(`{"model":"standin/global"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "no effort",
			model:  "default",
			effort: "",
			setup: func(t *testing.T) {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
			},
		},
		{
			name:   "no configured model is not uncertain",
			model:  "default",
			effort: "high",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runOpencodeHeadless(t, tc.model, tc.effort, nil, tc.setup, workerText)
			if out.exitErr != nil || out.comp.Error != "" {
				t.Fatalf("run failed: exitErr=%v comp=%+v", out.exitErr, out.comp)
			}
			if out.res.Status != statusNeedsHelp || out.res.Question != "which?" {
				t.Errorf("status/question changed: %+v", out.res)
			}
			if wantKeys := []string{"question", "status", "summary"}; !slices.Equal(out.keys, wantKeys) {
				t.Errorf("result JSON keys = %q, want %q", out.keys, wantKeys)
			}
			effortHeld := strings.Contains(out.args, "-m\n")
			if effortHeld != tc.hasModel {
				t.Errorf("args = %q, want model passed = %v", out.args, tc.hasModel)
			}
			if tc.name == "uncertain drop has note" {
				if !strings.Contains(out.res.Summary, "base summary; ") || !strings.Contains(out.res.Summary, "OPENCODE_CONFIG_CONTENT model") {
					t.Errorf("Summary missing note: %q", out.res.Summary)
				}
			} else if out.res.Summary != "base summary" {
				t.Errorf("Summary = %q, want no note appended", out.res.Summary)
			}
			rows[tc.name] = row{out: out}
		})
	}
	withNote := rows["uncertain drop has note"].out
	withoutNote := rows["named model holds effort"].out
	if withNote.res.Status != withoutNote.res.Status || !slices.Equal(withNote.keys, withoutNote.keys) {
		t.Errorf("note changed status or field set: with %+v (%v), without %+v (%v)", withNote.res, withNote.keys, withoutNote.res, withoutNote.keys)
	}

	// A worker block that fails the contract keeps its own status and reason too.
	missing := runOpencodeHeadless(t, "default", "high", nil, func(t *testing.T) {
		t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
	}, "no result block here")
	if missing.res.Status != statusFailed || missing.res.Reason != reasonNoResult || !strings.Contains(missing.res.Summary, "OPENCODE_CONFIG_CONTENT model") {
		t.Errorf("no-result run with note = %+v, want failed/no-result carrying the note", missing.res)
	}

	// An adapter without the optional interface appends nothing.
	r, completions := sessionTurnRun(t, "")
	fakeScript := writeWorkerScript(t, fakeResultScript(`{"status":"needs_help","summary":"fake summary","question":"q"}`))
	fakeAd := &fake.Adapter{Script: fakeScript}
	workdir := t.TempDir()
	exitErr := r.runWorker(context.Background(), fakeAd, "fake-1", workdir, nil)
	r.finish(context.Background(), fakeAd, cleanQuestionWorkspace(t, workdir), exitErr)
	got := completions()
	if len(got) != 1 || got[0].Error != "" {
		t.Fatalf("fake adapter completions = %+v", got)
	}
	var fakeRes WorkerResult
	if err := json.Unmarshal([]byte(got[0].Result), &fakeRes); err != nil {
		t.Fatal(err)
	}
	if fakeRes.Summary != "fake summary" {
		t.Errorf("adapter without CommandNoter Summary = %q, want unchanged", fakeRes.Summary)
	}
}

// notingAdapter wraps a built command with a fixed CommandNote so the
// runner's generic interface capture is tested apart from opencode.
type notingAdapter struct {
	*fake.Adapter
	note string
}

func (a *notingAdapter) CommandNote(*exec.Cmd, adapter.Job) string { return a.note }

func TestRunnerAppendsOptionalCommandNoterNote(t *testing.T) {
	r, completions := sessionTurnRun(t, "")
	script := writeWorkerScript(t, fakeResultScript(`{"status":"needs_help","summary":"from worker","question":"q?"}`))
	ad := &notingAdapter{Adapter: &fake.Adapter{Script: script}, note: "custom command note"}
	workdir := t.TempDir()
	exitErr := r.runWorker(context.Background(), ad, "fake-1", workdir, nil)
	r.finish(context.Background(), ad, cleanQuestionWorkspace(t, workdir), exitErr)
	got := completions()
	if len(got) != 1 || got[0].Error != "" {
		t.Fatalf("completions = %+v", got)
	}
	var res WorkerResult
	if err := json.Unmarshal([]byte(got[0].Result), &res); err != nil {
		t.Fatal(err)
	}
	if res.Summary != "from worker; custom command note" {
		t.Errorf("Summary = %q, want %q", res.Summary, "from worker; custom command note")
	}
}

func TestRunnerSettingRefusalStillFatalWithEffort(t *testing.T) {
	clearOpencodeEnv(t)
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":"yolo"}`)
	script, argsFile, _ := opencodeHeadlessScript(t, `{"status":"needs_help","summary":"ran"}`)
	r, completions := sessionTurnRun(t, script)
	ad := &opencode.Adapter{Binary: script}
	r.grant.Kind, r.grant.Mode = string(engine.KindWork), string(engine.ModeFresh)
	r.grant.Agent = "opencode"
	r.grant.Permission = "allow"
	r.grant.Effort = "high"
	workdir := t.TempDir()
	exitErr := r.runWorker(context.Background(), ad, "default", workdir, nil)
	r.finish(context.Background(), ad, cleanQuestionWorkspace(t, workdir), exitErr)
	got := completions()
	if len(got) != 1 || got[0].ErrorKind != "setting" || !strings.Contains(got[0].Error, "unusable setting OPENCODE_CONFIG_CONTENT") {
		t.Fatalf("exitErr=%v completions = %+v, want fatal setting refusal", exitErr, got)
	}
	if fileExists(argsFile) {
		t.Fatal("CLI ran despite a fatal setting refusal")
	}
}
