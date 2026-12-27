package main

// These tests pin the exact stdout, stderr and exit code of runInit for the
// paths the phase-split slices of runInit must not change: the whole --help
// text, the flag validation refusals, and the non-interactive --yes/--probe
// runs that stop before any daemon starts. The expected strings are literals
// captured from the pre-split base; a failing case means a slice changed
// init's user-visible behavior. Every case runs in-process against test
// state directories and a faked PATH: never the real state directory, never
// a real engine or runner, no network.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// initDiffCase is one pinned runInit invocation: its arguments, the exit
// code and the exact bytes runInit writes to stdout and stderr.
type initDiffCase struct {
	name     string
	args     []string
	wantCode int
	wantOut  string
	wantErr  string
}

// runInitDiff runs runInit in-process with empty stdin and returns its exit
// code and output streams.
func runInitDiff(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := runInit(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// checkInitDiff compares one case against its pinned bytes.
func checkInitDiff(t *testing.T, tc initDiffCase) {
	t.Helper()
	code, out, errOut := runInitDiff(tc.args...)
	if code != tc.wantCode || out != tc.wantOut || errOut != tc.wantErr {
		t.Errorf("runInit(%q)\ncode = %d, want %d\nstdout = %q\nwant   = %q\nstderr = %q\nwant   = %q",
			tc.args, code, tc.wantCode, out, tc.wantOut, errOut, tc.wantErr)
	}
}

// TestInitDiffHelp pins the complete init --help output byte for byte: the
// synopsis, the description and every flag line with its help text.
func TestInitDiffHelp(t *testing.T) {
	for _, tc := range []initDiffCase{
		{
			name:     "help",
			args:     []string{"--help"},
			wantCode: 0,
			wantOut: "Usage: brigada init [--probe | --yes] [--verbose] [--now] [options] (inside one repository, or in a folder holding several: then --all selects them)\n" +
				"\n" +
				"Probe and confirm setup of one repository or a folder of repositories.\n" +
				"\n" +
				"Flags:\n" +
				"  -accept-limited\n" +
				"    \tacknowledge fewer than two review families; matters only under review.family=require, where reviews wait for another family; under the default prefer it changes nothing\n" +
				"  -agent value\n" +
				"    \t--agent once per harness and model, same complete syntax and model defaults as brigada runner\n" +
				"  -all\n" +
				"    \tin a folder that is not a repository: register every new repository found, without asking\n" +
				"  -base string\n" +
				"    \twhat a new project's role files hold: default writes rules-only files and sets instructions_base: default for the four roles; none writes the complete default text into each file and sets none (a project that already has role files keeps its setting) (default \"default\")\n" +
				"  -check string\n" +
				"    \tdefault check command, or none / - for no check (never executed by init)\n" +
				"  -config string\n" +
				"    \tconfig file (default: $XDG_CONFIG_HOME/brigada/config, else ~/.config/brigada/config)\n" +
				"  -foreman string\n" +
				"    \tchoose the foreman, a signed-in claude, codex, opencode or qwen-code model, as harness/model[@effort]; without @effort an interactive run asks for the effort\n" +
				"  -no-wiring\n" +
				"    \tin a parent folder, skip the coordinator's wiring; in a repository, leave the harness untouched: init writes no harness wiring, and an older init's stays\n" +
				"  -now\n" +
				"    \trestart the runner at once when its agents change, cutting its running jobs; without it the restart waits out running jobs (not used in a parent folder)\n" +
				"  -overwrite-config\n" +
				"    \treplace config caps and saved agent lines that already hold another value; without it init adds only missing keys and reports each value it keeps and changes (not used in a parent folder)\n" +
				"  -parallel int\n" +
				"    \ttasks at once on this machine (1..64; default: the saved choice, else half the cores, at most 4)\n" +
				"  -probe\n" +
				"    \tprint the plan only; write nothing and start nothing\n" +
				"  -remote string\n" +
				"    \tgit remote to use as the project's repository\n" +
				"  -repo string\n" +
				"    \trepository URL or canonical identity to register instead of the selected remote\n" +
				"  -signed-in value\n" +
				"    \tconfirm an installed harness is authenticated (repeatable or comma-separated); local only\n" +
				"  -state-dir string\n" +
				"    \tstate directory (default: $XDG_STATE_HOME/brigada, else ~/.local/state/brigada)\n" +
				"  -take-default string\n" +
				"    \treset one role file or default skill (a role: foreman, plan_review, worker, reviewer; or a skill name) to the new default under a fresh header; touches that file and, when project.yaml lacks the role's key, that one map line\n" +
				"  -tools string\n" +
				"    \tdeprecated: worker scope in runner tools= syntax; reaches claude work and fix jobs only (opencode takes the agent's permission=)\n" +
				"  -verbose\n" +
				"    \talso print the full contents of new repository setup files (not used in a parent folder)\n" +
				"  -yes\n" +
				"    \tapply the displayed plan without prompting (does not confirm authentication)\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkInitDiff(t, tc)
		})
	}
}

// TestInitDiffFlagRefusals pins the validation errors of init's flags: an
// unknown flag, a malformed --agent spec, a bad permission= or read-scope=
// value inside an --agent spec, and the mutually exclusive --yes/--probe
// pair. All stop before any repository or state directory is touched.
func TestInitDiffFlagRefusals(t *testing.T) {
	for _, tc := range []initDiffCase{
		{
			name:     "unknown flag",
			args:     []string{"--bad-flag"},
			wantCode: 2,
			wantErr:  "brigada: flag provided but not defined: -bad-flag\nRun 'brigada init --help' for usage.\n",
		},
		{
			name:     "agent spec",
			args:     []string{"--agent", "bogus"},
			wantCode: 2,
			wantErr: "brigada: invalid value \"bogus\" for flag -agent: --agent \"bogus\": want harness=<h>[,model=<m>][,classes=<c1>+<c2>|none][,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,tools=<p1>+<p2>|none][,permission=<rule>][,read-scope=<scope>]\n" +
				"Run 'brigada init --help' for usage.\n",
		},
		{
			name:     "permission value",
			args:     []string{"--agent", "harness=claude,permission=a b"},
			wantCode: 2,
			wantErr: "brigada: invalid value \"harness=claude,permission=a b\" for flag -agent: --agent \"harness=claude,permission=a b\": permission: want one permission mode without spaces or commas, got \"a b\"\n" +
				"Run 'brigada init --help' for usage.\n",
		},
		{
			name:     "read-scope value",
			args:     []string{"--agent", "harness=claude,read-scope=perhaps"},
			wantCode: 2,
			wantErr: "brigada: invalid value \"harness=claude,read-scope=perhaps\" for flag -agent: --agent \"harness=claude,read-scope=perhaps\": read-scope: want true or false, got \"perhaps\"\n" +
				"Run 'brigada init --help' for usage.\n",
		},
		{
			name:     "yes and probe",
			args:     []string{"--yes", "--probe"},
			wantCode: 1,
			wantErr:  "brigada: --yes and --probe are mutually exclusive\nRun 'brigada init --help' for usage.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkInitDiff(t, tc)
		})
	}
}

// initDiffRepo sets up the environment the non-interactive cases share: a
// git repository with the template origin, a PATH holding only the named
// fake harness CLIs, a fixed CPU count (the default tasks-at-once derives
// from it) and a HOME-relative state directory (so the plan renders its
// paths as ~). It returns the state directory to pass to
// runInitDiffStdin.
func initDiffRepo(t *testing.T, harnesses ...string) (state string) {
	t.Helper()
	importRepo(t)
	if err := os.WriteFile("go.mod", []byte("module example.invalid/test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fakeInitPATH(t, harnesses...)
	t.Setenv("HOME", testsupport.ShortStateDir(t))
	oldCPUCount := initCPUCount
	initCPUCount = func() int { return 14 }
	t.Cleanup(func() { initCPUCount = oldCPUCount })
	return filepath.Join(os.Getenv("HOME"), ".local", "state", "brigada")
}

// runInitDiffStdin runs init through run() with the given state directory
// and stdin, returning the exit code and both streams.
func runInitDiffStdin(state, stdin string, args ...string) (int, string, string) {
	old := projectStdin
	projectStdin = bytes.NewBufferString(stdin)
	defer func() { projectStdin = old }()
	var out, errOut bytes.Buffer
	code := run(context.Background(), append([]string{"init", "--state-dir", state}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

// TestInitDiffYesRefusal pins the non-interactive setup refusal: --yes with
// no usable agent stops with exit 1 after printing the detected CLIs, before
// anything is written or started.
func TestInitDiffYesRefusal(t *testing.T) {
	state := initDiffRepo(t)
	code, out, errOut := runInitDiffStdin(state, "", "--yes")
	wantOut := "brigada init: set up example.invalid/imported\n" +
		"\n" +
		"Agent CLIs found:\n" +
		"  claude    not installed\n" +
		"  codex     not installed\n" +
		"  kimi      not installed\n" +
		"  opencode  not installed\n" +
		"  dsh (experimental) not installed\n" +
		"  qwen-code (experimental) not installed\n" +
		"\n"
	wantErr := "brigada: zero usable agents; install and sign in to a supported harness, then name it with --agent and confirm authentication with --signed-in; nothing written or started\n"
	if code != 1 || out != wantOut || errOut != wantErr {
		t.Errorf("runInit(--yes)\ncode = %d, want 1\nstdout = %q\nwant   = %q\nstderr = %q\nwant   = %q",
			code, out, wantOut, errOut, wantErr)
	}
}

// TestInitDiffProbe pins a complete non-interactive --probe plan: the
// detected CLIs, the plan table and the file list, ending in the probe-only
// notice. Nothing is written or started.
func TestInitDiffProbe(t *testing.T) {
	state := initDiffRepo(t, "claude", "codex", "kimi", "opencode")
	writeInitCodexScript(t, "  debug  Diagnostic tools", "  models  Render the raw model catalog as JSON", "      --bundled  Skip refresh", initCodexCatalogCommand, initCodexCatalogCommand)
	code, out, errOut := runInitDiffStdin(state, "",
		"--probe",
		"--agent", "harness=claude,model=sonnet",
		"--agent", "harness=codex,model=gpt-5",
		"--signed-in", "claude,codex")
	wantOut := "brigada init: set up example.invalid/imported\n" +
		"\n" +
		"Agent CLIs found:\n" +
		"  claude    sign-in can't be checked\n" +
		"  codex     sign-in can't be checked\n" +
		"  kimi      sign-in can't be checked\n" +
		"  opencode  signed in to 2 providers (opencode providers list)\n" +
		"  dsh (experimental) not installed\n" +
		"  qwen-code (experimental) not installed\n" +
		"\n" +
		"Plan\n" +
		"  Foreman: claude/sonnet\n" +
		"  Agents (every model of each CLI; the foreman picks the tier per task):\n" +
		"    claude    sonnet  Anthropic  standard  writes code, reviews\n" +
		"    codex     gpt-5   OpenAI     standard  writes code, reviews\n" +
		"  Reviews: 2 model families, so every task can get a reviewer of another one.\n" +
		"  At once: 4 tasks on this machine; per account: claude 3, codex 2 (change:\n" +
		"    brigada config)\n" +
		"  Check: go test ./... (init doesn't run it; change it later in\n" +
		"    .brigada/project.yaml)\n" +
		"  Default branch: main (a guess, the remote could not be asked; no engine is\n" +
		"    running; a new project records it)\n" +
		"  What workers may do:\n" +
		"    claude    edit files and run commands under permission bypassPermissions\n" +
		"    codex     edit files and run commands inside codex's sandbox\n" +
		"  Files in this repository (brigada never commits them):\n" +
		"    new        .brigada/project.yaml                        the settings above\n" +
		"    new        .brigada/instructions/foreman.md             rules for foreman\n" +
		"                                                            (on base: default)\n" +
		"    new        .brigada/instructions/plan_review.md         rules for\n" +
		"                                                            plan_review (on\n" +
		"                                                            base: default)\n" +
		"    new        .brigada/instructions/worker.md              rules for worker\n" +
		"                                                            (on base: default)\n" +
		"    new        .brigada/instructions/reviewer.md            rules for reviewer\n" +
		"                                                            (on base: default)\n" +
		"    new        .brigada/skills/bugfix/SKILL.md              default skill\n" +
		"                                                            bugfix\n" +
		"    new        .brigada/skills/cli-flag/SKILL.md            default skill\n" +
		"                                                            cli-flag\n" +
		"    new        .brigada/skills/config-setting/SKILL.md      default skill\n" +
		"                                                            config-setting\n" +
		"    new        .brigada/skills/dependency/SKILL.md          default skill\n" +
		"                                                            dependency\n" +
		"    new        .brigada/skills/docs-change/SKILL.md         default skill\n" +
		"                                                            docs-change\n" +
		"    new        .brigada/skills/early-verification/SKILL.md  default skill\n" +
		"                                                            early-verification\n" +
		"    new        .brigada/skills/refactor/SKILL.md            default skill\n" +
		"                                                            refactor\n" +
		"    new        .brigada/skills/schema-migration/SKILL.md    default skill\n" +
		"                                                            schema-migration\n" +
		"    new        .brigada/skills/surface-parity/SKILL.md      default skill\n" +
		"                                                            surface-parity\n" +
		"    new        .brigada/skills/verify/SKILL.md              default skill\n" +
		"                                                            verify\n" +
		"    unchanged  .git/info/exclude                            removes the exclude\n" +
		"                                                            line that hid the\n" +
		"                                                            private Claude Code\n" +
		"                                                            settings\n" +
		"    (show full contents: --verbose)\n" +
		"  Operator skill: your own coding agent works with brigada through the\n" +
		"    brigada-operator skill, which init does not install. Add -g to install it\n" +
		"    globally; npx skills update advances it. Install it with:\n" +
		"    npx skills add Blackfire-AI/brigada --skill brigada-operator\n" +
		"  Push probe: push a scratch ref to origin and delete it, to verify the push\n" +
		"    path before anything is written\n" +
		"  In the background: a runner starts now and keeps going (log:\n" +
		"    ~/.local/state/brigada/runner.log; stop it with: brigada stop). The engine\n" +
		"    starts when needed and stops after 30 idle minutes.\n" +
		"\n" +
		"Probe only; nothing written or started. Re-run without --probe to confirm, or\n" +
		"  with --yes to apply.\n"
	if code != 0 || out != wantOut || errOut != "" {
		t.Errorf("runInit(--probe...)\ncode = %d, want 0\nstdout = %q\nwant   = %q\nstderr = %q\nwant   = %q",
			code, out, wantOut, errOut, "")
	}
}
