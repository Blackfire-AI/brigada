package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// The prompt-too-big tests run the three places that answer a command
// that could not start (a work job, a review and a session turn) by
// hand, with a fake CLI that takes its prompt as one argument, and catch
// the completion on the wire.

// startPlaces are the three places, each run to its completion.
var startPlaces = []struct {
	name string
	kind engine.Kind
	// start is how the place's error text begins.
	start string
}{
	{"work", engine.KindWork, "start the worker: "},
	{"review", engine.KindReview, "start the reviewer: "},
	{"session turn", engine.KindForeman, "start the reviewer CLI: "},
}

// runStartPlace runs one job of the kind with the prompt as an argument
// of script and returns its one completion.
func runStartPlace(t *testing.T, kind engine.Kind, script, prompt string, adjust ...func(*Config)) sessionTurnCompletion {
	t.Helper()
	r, completions := sessionTurnRun(t, script)
	r.cfg.Adapters = []adapter.Adapter{&fake.Adapter{Script: script, PromptArg: true}}
	for _, f := range adjust {
		f(r.cfg)
	}
	r.grant.Kind = string(kind)
	r.grant.Prompt = prompt
	if kind == engine.KindForeman {
		c := reviewerCaller(t.TempDir(), t.TempDir())
		c.checkoutNote = keepPrompt
		r.runSessionTurn(context.Background(), c)
	} else {
		r.grant.Mode = string(engine.ModeFresh)
		r.runJob(context.Background(), &workspace{dir: t.TempDir()}, make(chan struct{}))
	}
	got := completions()
	if len(got) != 1 {
		t.Fatalf("completions = %+v, want one", got)
	}
	return got[0]
}

// startedScript is a fake CLI that leaves a file when it runs and fails
// nothing else.
func startedScript(t *testing.T) (script string, started func() bool) {
	t.Helper()
	mark := filepath.Join(t.TempDir(), "started")
	return writeWorkerScript(t, "touch '"+mark+"'\n"), func() bool {
		_, err := os.Stat(mark)
		return err == nil
	}
}

// onlyWithArgLimit skips a test on a system with no limit on a single
// argument, and where the page size makes the limit another number.
func onlyWithArgLimit(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" || os.Getpagesize() != 4096 {
		t.Skip("the 131,072-byte limit on one argument is Linux's with 4 KiB pages")
	}
}

// TestOversizedPromptIsNotAnInfraFailure: a prompt one byte over the
// limit on an argument ends the job with the kind of its own, the sizes
// in the text and as numbers, no piece of the prompt, and no process.
func TestOversizedPromptIsNotAnInfraFailure(t *testing.T) {
	t.Parallel()
	onlyWithArgLimit(t)
	for _, p := range startPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			script, started := startedScript(t)
			got := runStartPlace(t, p.kind, script, strings.Repeat("secret! ", 131072/8))
			if got.ErrorKind != "prompt_too_big" {
				t.Errorf("error kind = %q, want prompt_too_big", got.ErrorKind)
			}
			want := p.start + "the prompt is too big for fake (model fake-1): one argument of its command line takes 131,073 bytes with the closing zero byte, and this system allows 131,072"
			if got.Error != want {
				t.Errorf("error = %q\nwant    %q", got.Error, want)
			}
			if got.PromptSize != 131073 || got.PromptLimit != 131072 {
				t.Errorf("size, limit = %d, %d, want 131073, 131072", got.PromptSize, got.PromptLimit)
			}
			if started() {
				t.Error("the CLI ran")
			}
		})
	}
}

// TestPromptAtTheArgumentLimitRuns: one byte less starts the CLI in each
// of the three places, so the check refuses nothing the system takes.
func TestPromptAtTheArgumentLimitRuns(t *testing.T) {
	t.Parallel()
	onlyWithArgLimit(t)
	for _, p := range startPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			script, started := startedScript(t)
			got := runStartPlace(t, p.kind, script, strings.Repeat("x", 131071))
			if !started() {
				t.Errorf("the CLI did not run: %s", got.Error)
			}
			if got.ErrorKind != "" || got.PromptSize != 0 || got.PromptLimit != 0 {
				t.Errorf("completion = %+v, want no kind and no numbers", got)
			}
		})
	}
}

// TestE2BIGWithoutABigArgumentNamesTheTotal: a start the system refuses
// for its size although no argument is over the limit (here one variable
// of the environment is too long) is the same failure; the text and the
// number are the total, and no limit is sent.
func TestE2BIGWithoutABigArgumentNamesTheTotal(t *testing.T) {
	t.Parallel()
	onlyWithArgLimit(t)
	for _, p := range startPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			script, started := startedScript(t)
			got := runStartPlace(t, p.kind, script, "a short prompt", func(c *Config) {
				c.HarnessEnv = map[string][]string{"fake": {"BIG=" + strings.Repeat("v", 200000)}}
			})
			if got.ErrorKind != "prompt_too_big" {
				t.Errorf("error kind = %q (%s), want prompt_too_big", got.ErrorKind, got.Error)
			}
			if got.PromptSize <= 200000 || got.PromptLimit != 0 {
				t.Errorf("size, limit = %d, %d, want the total over 200000 and no limit", got.PromptSize, got.PromptLimit)
			}
			want := p.start + "the prompt is too big for fake (model fake-1): its arguments and environment take " +
				groupThousands(got.PromptSize) + " bytes together, more than this system allows"
			if got.Error != want {
				t.Errorf("error = %q\nwant    %q", got.Error, want)
			}
			if started() {
				t.Error("the CLI ran")
			}
		})
	}
}

// TestMissingBinaryIsStillInfra: every other failure to start keeps the
// infra kind and carries no numbers.
func TestMissingBinaryIsStillInfra(t *testing.T) {
	t.Parallel()
	for _, p := range startPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			got := runStartPlace(t, p.kind, filepath.Join(t.TempDir(), "no-such-cli"), "wake")
			if got.ErrorKind != engine.ErrorKindInfra || !strings.HasPrefix(got.Error, p.start) || !strings.Contains(got.Error, "no such file") {
				t.Errorf("completion = %+v, want infra naming the missing binary", got)
			}
			if got.PromptSize != 0 || got.PromptLimit != 0 {
				t.Errorf("size, limit = %d, %d, want none", got.PromptSize, got.PromptLimit)
			}
		})
	}
}

// keepPrompt is a checkout note that adds nothing.
func keepPrompt(prompt string, _ foreman.Checkout) string { return prompt }

// TestArgumentLimitIsTheSystems starts a harmless program with a prompt
// at the limit and one byte over it, so CheckArgs says what the system
// does: 131,071 bytes of prompt pass, 131,072 do not.
func TestArgumentLimitIsTheSystems(t *testing.T) {
	t.Parallel()
	onlyWithArgLimit(t)
	for _, tc := range []struct {
		prompt int
		passes bool
	}{{131071, true}, {131072, false}} {
		cmd := exec.Command("true", strings.Repeat("x", tc.prompt))
		checked, ran := CheckArgs(cmd.Args), cmd.Run()
		if (ran == nil) != tc.passes || (ran != nil && !errors.Is(ran, syscall.E2BIG)) {
			t.Errorf("the system's answer to %d bytes = %v, want passes %t or E2BIG", tc.prompt, ran, tc.passes)
		}
		if (checked == nil) != tc.passes {
			t.Errorf("CheckArgs of %d bytes = %v, want passes %t", tc.prompt, checked, tc.passes)
		}
	}
}

// TestStartErrorGoesByTheErrorNotTheWords: only E2BIG itself is the
// too-big failure, on every system; words alike are any other failure.
func TestStartErrorGoesByTheErrorNotTheWords(t *testing.T) {
	cmd := exec.Command("true", "ab")
	cmd.Env = []string{"A=1"}
	var big *CommandTooBigError
	err := StartError(cmd, &os.PathError{Op: "fork/exec", Path: "true", Err: syscall.E2BIG})
	// The arguments and the environment as the command runs with them,
	// each with its zero byte.
	want := int64(len("true")+1+len("ab")+1) + int64(len(strings.Join(cmd.Environ(), "\x00"))+1)
	if !errors.As(err, &big) || big.Limit != 0 || big.Size != want {
		t.Errorf("StartError(E2BIG) = %#v, want the total %d and no limit", err, want)
	}
	if words := errors.New("fork/exec true: argument list too long"); StartError(cmd, words) != words {
		t.Error("an error with the same words was taken for E2BIG")
	}
}
