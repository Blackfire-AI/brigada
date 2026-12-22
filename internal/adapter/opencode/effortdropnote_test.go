package opencode

import (
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// commandNoteOf calls the adapter's optional headless note method through
// its structural type, so this defect test compiles and fails on behavior
// before the interface exists.
func commandNoteOf(ad *Adapter, cmd *exec.Cmd, job adapter.Job) (string, bool) {
	noter, ok := any(ad).(interface {
		CommandNote(*exec.Cmd, adapter.Job) string
	})
	if !ok {
		return "", false
	}
	return noter.CommandNote(cmd, job), true
}

func wantUncertainDropNote(effort, reason string) string {
	return "effort " + effort + " isn't used: the default model is uncertain (" + reason + "), leaving model and effort to opencode"
}

// TestCommandNoteNamesAnUncertainEffortDrop: a headless job whose default
// model is uncertain drops the effort, and its note names the source, read
// when the command was built and kept as it was. The sources are those
// that still reach a headless job — the content document, the configured
// variables, the system directory — a user's config file being out of its
// reach (Command).
func TestCommandNoteNamesAnUncertainEffortDrop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, ad *Adapter, job *adapter.Job)
		mutate  func(t *testing.T, ad *Adapter)
		reason  func(systemDir string) string
	}{
		{
			name: "content model",
			prepare: func(t *testing.T, _ *Adapter, _ *adapter.Job) {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
			},
			mutate: func(t *testing.T, _ *Adapter) {
				t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/changed"}`)
			},
			reason: func(string) string { return "OPENCODE_CONFIG_CONTENT model" },
		},
		{
			name: "configured XDG_CONFIG_HOME",
			prepare: func(t *testing.T, _ *Adapter, job *adapter.Job) {
				dir := t.TempDir()
				writeConfigFile(t, dir, "opencode/opencode.json", `{"model":"standin/configured"}`)
				job.Env = []string{"XDG_CONFIG_HOME=" + dir}
			},
			reason: func(string) string { return "env.opencode.XDG_CONFIG_HOME" },
		},
		{
			name: "unparseable system config",
			prepare: func(t *testing.T, ad *Adapter, _ *adapter.Job) {
				writeConfigFile(t, ad.systemConfigDir, "opencode.json", `{"model":`)
			},
			mutate: func(t *testing.T, ad *Adapter) {
				writeConfigFile(t, ad.systemConfigDir, "opencode.json", `{"model":"standin/fixed"}`)
			},
			reason: func(systemDir string) string {
				return filepath.Join(systemDir, "opencode.json") + ": not valid JSON"
			},
		},
		{
			name: "file substitution in the system config",
			prepare: func(t *testing.T, ad *Adapter, _ *adapter.Job) {
				writeConfigFile(t, ad.systemConfigDir, "opencode.json", `{"model":"{file:model.txt}"}`)
			},
			mutate: func(t *testing.T, ad *Adapter) {
				writeConfigFile(t, ad.systemConfigDir, "opencode.json", `{"model":"standin/fixed"}`)
			},
			reason: func(systemDir string) string {
				return filepath.Join(systemDir, "opencode.json") + ": model uses {file:...}"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			clearOpencodeEnv(t)
			clearConfigEnv(t)
			ad := &Adapter{systemConfigDir: t.TempDir()}
			job := adapter.Job{Prompt: "prompt line one\nline two", Model: DefaultModel, Effort: "high", Permission: "allow"}
			if tc.prepare != nil {
				tc.prepare(t, ad, &job)
			}
			cmd, err := ad.Command(job, t.TempDir(), "")
			if err != nil {
				t.Fatalf("Command failed a job for a non-fatal note: %v", err)
			}
			wantModelArgument(t, cmd.Args, "")
			wantReason := tc.reason(ad.systemConfigDir)
			if tc.mutate != nil {
				tc.mutate(t, ad)
			}
			got, ok := commandNoteOf(ad, cmd, job)
			if !ok {
				t.Fatal("adapter does not report a non-fatal note on the built headless command")
			}
			if want := wantUncertainDropNote("high", wantReason); got != want {
				t.Errorf("CommandNote = %q\nwant           %q", got, want)
			}
			if strings.Contains(got, "\n") {
				t.Errorf("note is not one line: %q", got)
			}
			// Reading the note must not consume or replace the prompt reader.
			stdin, err := io.ReadAll(cmd.Stdin)
			if err != nil {
				t.Fatalf("read cmd.Stdin: %v", err)
			}
			if string(stdin) != job.Prompt {
				t.Errorf("stdin after CommandNote = %q, want the prompt %q", stdin, job.Prompt)
			}
		})
	}
}

func TestCommandNoteReadsEachCommandItsOwnDropReason(t *testing.T) {
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	ad := &Adapter{systemConfigDir: t.TempDir()}
	jobA := adapter.Job{Prompt: "a", Model: "", Effort: "high", Permission: "allow"}
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/a"}`)
	cmdA, err := ad.Command(jobA, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	jobB := adapter.Job{Prompt: "b", Model: "default", Effort: "max", Permission: "allow", Env: []string{"HOME=" + t.TempDir()}}
	cmdB, err := ad.Command(jobB, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	// Read in the opposite order to catch a last-writer-wins slot on the adapter.
	gotB, okB := commandNoteOf(ad, cmdB, jobB)
	if !okB {
		t.Fatal("adapter does not report headless command notes")
	}
	gotA, _ := commandNoteOf(ad, cmdA, jobA)
	if want := wantUncertainDropNote("max", "env.opencode.HOME"); gotB != want {
		t.Errorf("cmdB note = %q, want %q", gotB, want)
	}
	if want := wantUncertainDropNote("high", "OPENCODE_CONFIG_CONTENT model"); gotA != want {
		t.Errorf("cmdA note = %q, want %q", gotA, want)
	}
}

func TestAttachEffortNoteNamesUncertainDefaultDropLikeHeadless(t *testing.T) {
	const (
		resume    = "ses_1"
		contentRe = "OPENCODE_CONFIG_CONTENT model"
	)
	for _, tc := range []struct {
		name   string
		model  string
		effort string
		resume string
		reason string
		setenv bool
	}{
		{"default model fresh", DefaultModel, "high", "", contentRe, true},
		{"empty model fresh", "", "high", "", contentRe, true},
		{"default model resumed", DefaultModel, "high", resume, contentRe, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			clearOpencodeEnv(t)
			clearConfigEnv(t)
			t.Setenv("OPENCODE_CONFIG_CONTENT", `{"model":"standin/content"}`)
			ad := &Adapter{systemConfigDir: t.TempDir()}
			hjob := adapter.Job{Prompt: "p", Model: tc.model, Effort: tc.effort, Permission: "allow"}
			hcmd, err := ad.Command(hjob, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			ajob := adapter.Job{Prompt: "p", Model: tc.model, Effort: tc.effort, MCPConfig: writeTurnConfig(t)}
			acmd, err := ad.AttachCommand(ajob, t.TempDir(), tc.resume, "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, acmd.Args, "")
			want := wantUncertainDropNote("high", contentRe)
			attachLine := adapter.EffortNoter(ad).EffortNote(acmd, ajob, tc.resume)
			if attachLine != want {
				t.Errorf("EffortNote = %q\nwant           %q", attachLine, want)
			}
			headNote, ok := commandNoteOf(ad, hcmd, hjob)
			if !ok {
				t.Fatal("adapter does not report headless command notes")
			}
			if headNote != attachLine {
				t.Errorf("headless note = %q, want it to say the same as attach %q", headNote, attachLine)
			}
		})
	}
}

// TestCommandNoteSilentWhenNoUncertainDrop: the note is silent where no
// uncertainty made the drop — a named model carrying the effort, no
// effort, no model found at all, and the user's config, which a headless
// job does not read: its default model names none, and the 1.x reads no
// variant off it either. The attach, the user's own session, still reads
// that config and names its model with the effort.
func TestCommandNoteSilentWhenNoUncertainDrop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		model  string
		effort string
		env    string // ambient OPENCODE_CONFIG_CONTENT
		cfg    string // user opencode.json content, "" for none
		v1     bool
		wantM  string // the headless command's -m argument; "" means no -m
		chatM  string // the attach's
	}{
		{"named model over uncertain content", "named/model", "high", `{"model":"standin/content"}`, "", false, "named/model#high", "named/model#high"},
		{"the user's default is not read", DefaultModel, "high", "", `{"model":"standin/global"}`, false, "", "standin/global#high"},
		{"no effort", DefaultModel, "", `{"model":"standin/content"}`, `{"model":"standin/global"}`, false, "", ""},
		{"no configured model is not uncertainty", DefaultModel, "high", "", "", false, "", ""},
		{"1.x reads no user config either", DefaultModel, "high", "", `{"model":"standin/global"}`, true, "", "standin/global"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCLI(t)
			clearOpencodeEnv(t)
			clearConfigEnv(t)
			if tc.env != "" {
				t.Setenv("OPENCODE_CONFIG_CONTENT", tc.env)
			}
			if tc.cfg != "" {
				writeDefaultConfig(t, tc.cfg)
			}
			ad := &Adapter{systemConfigDir: t.TempDir()}
			if tc.v1 {
				ad.Binary = versionCLI(t, "echo 1.19.6", "-", "")
			}
			job := adapter.Job{Prompt: "p", Model: tc.model, Effort: tc.effort, Permission: "allow"}
			cmd, err := ad.Command(job, t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, cmd.Args, tc.wantM)
			got, ok := commandNoteOf(ad, cmd, job)
			if !ok {
				t.Fatal("adapter does not report headless command notes")
			}
			if got != "" {
				t.Errorf("CommandNote = %q, want silence", got)
			}
			// The attach reads the user's config as before.
			job.Kind, job.MCPConfig = adapter.JobForeman, writeTurnConfig(t)
			chat, err := ad.AttachCommand(job, t.TempDir(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			wantModelArgument(t, chat.Args, tc.chatM)
			// A 2.x carries the effort on the model string; a 1.x has no
			// flag for it and reads it off brigada's agent block instead
			// (attachOnV1), so the arguments never name one.
			if slices.Contains(chat.Args, "--variant") {
				t.Errorf("attach args = %q, want no --variant flag", chat.Args)
			}
		})
	}

	// With no nameable model at all, attach keeps its existing no-model line.
	stubCLI(t)
	clearOpencodeEnv(t)
	clearConfigEnv(t)
	ad := &Adapter{systemConfigDir: t.TempDir()}
	ajob := adapter.Job{Prompt: "p", Model: DefaultModel, Effort: "high", MCPConfig: writeTurnConfig(t)}
	acmd, err := ad.AttachCommand(ajob, t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	const noModel = "effort high isn't used: no model is named and none was found in your opencode config"
	if got := adapter.EffortNoter(ad).EffortNote(acmd, ajob, ""); got != noModel {
		t.Errorf("no-model EffortNote = %q, want %q", got, noModel)
	}
}
