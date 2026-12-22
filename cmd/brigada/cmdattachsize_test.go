package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/fake"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/runner"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// The attach prompt-size tests drive runAttachSession directly, with no
// engine process: a temp state directory holds the real MCP config, the
// hold's release routes are stubs recording which one ran, and the
// attached CLI is a shell script taking its prompt as one argument.

type attachSizeAdapter struct {
	adapter.Adapter
	attach func(job adapter.Job, workdir, resume, newID string) (*exec.Cmd, error)
}

func (a *attachSizeAdapter) AttachCommand(job adapter.Job, workdir, resume, newID string) (*exec.Cmd, error) {
	return a.attach(job, workdir, resume, newID)
}

// attachSizeSession is one runAttachSession call and what it recorded.
type attachSizeSession struct {
	stateDir  string
	script    string
	mark      string
	released  []string
	unstarted []string
	code      int
	stdout    string
	stderr    string
}

// runSizeSession runs an attach of subject with the adapter that builds
// cmd for a prompt, returning the recorded releases, exit code and output.
func runSizeSession(t *testing.T, subject, harness, model, sessionID, prompt string, attach func(script, mark, prompt, resume string) (*exec.Cmd, error)) *attachSizeSession {
	t.Helper()
	script := filepath.Join(t.TempDir(), "stand-in-cli")
	mark := filepath.Join(t.TempDir(), "started")
	offerAttachSizeAdapter(t, script, mark, attach)
	s := &attachSizeSession{stateDir: t.TempDir(), script: script, mark: mark}
	var mu sync.Mutex
	out, errOut := &syncBuffer{}, &syncBuffer{}
	workdir := t.TempDir()
	s.code = runAttachSession(context.Background(), attachSession{
		harness: harness, model: model, prompt: prompt,
		sessionID: sessionID, holdID: 7, token: "attach-size-token",
		subject:    subject,
		switchHint: "switch harness",
		banner:     func(sid string) string { return "attached: " + sid },
		prepare:    func(context.Context, string) (string, string, error) { return workdir, prompt, nil },
		beat:       func(context.Context, int64) (engine.Answer, error) { return engine.AnsOK, nil },
		release: func(_ context.Context, hold int64, sid string, _ engine.ChatEnd) (engine.Released, error) {
			mu.Lock()
			defer mu.Unlock()
			s.released = append(s.released, fmt.Sprintf("%d:%s", hold, sid))
			return engine.Released{Answer: engine.AnsOK}, nil
		},
		releaseUnstarted: func(_ context.Context, hold int64) (engine.Answer, error) {
			mu.Lock()
			defer mu.Unlock()
			s.unstarted = append(s.unstarted, fmt.Sprint(hold))
			return engine.AnsOK, nil
		},
	}, &runtime{stateDir: s.stateDir}, out, errOut)
	mu.Lock()
	defer mu.Unlock()
	s.stdout, s.stderr = out.String(), errOut.String()
	return s
}

func offerAttachSizeAdapter(t *testing.T, script, mark string, attach func(script, mark, prompt, resume string) (*exec.Cmd, error)) {
	t.Helper()
	orig := adapterForAttach
	adapterForAttach = func(harness string) (adapter.Adapter, bool) {
		if harness != "fake" {
			return nil, false
		}
		return &attachSizeAdapter{
			Adapter: &fake.Adapter{Script: script},
			attach: func(job adapter.Job, workdir, resume, _ string) (*exec.Cmd, error) {
				cmd, err := attach(script, mark, job.Prompt, resume)
				if cmd != nil {
					cmd.Dir = workdir
				}
				return cmd, err
			},
		}, true
	}
	t.Cleanup(func() { adapterForAttach = orig })
}

// assertNoConfig checks that no MCP config was left in the state directory.
func (s *attachSizeSession) assertNoConfig(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.stateDir, "runner", "mcp"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read the MCP config directory: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("MCP configs left behind: %v", entries)
	}
}

// assertUnstarted checks that the attach released its hold through the
// unstarted route alone and left no MCP config behind.
func (s *attachSizeSession) assertUnstarted(t *testing.T) {
	t.Helper()
	if len(s.unstarted) != 1 || s.unstarted[0] != "7" || len(s.released) != 0 {
		t.Errorf("releases = normal %v, unstarted %v; want one unstarted release of hold 7", s.released, s.unstarted)
	}
	s.assertNoConfig(t)
}

func onlyWithLinuxArgLimit(t *testing.T) {
	t.Helper()
	if goruntime.GOOS != "linux" || os.Getpagesize() != 4096 {
		t.Skip("the 131,072-byte limit on one argument is Linux's with 4 KiB pages")
	}
}

func writeStartedMarker(mark string) string {
	return "touch " + shellQuote(mark) + "\n"
}

// TestAttachOversizedPromptStartsNothing: for the foreman, an opening
// prompt over the argument limit fails the start,
// names the size, the limit, the harness and the model without a piece
// of the prompt, starts no process, and releases the hold unstarted and
// removes the MCP config.
func TestAttachOversizedPromptStartsNothing(t *testing.T) {
	onlyWithLinuxArgLimit(t)
	for _, tc := range []struct {
		subject, model, sessionID string
	}{
		{"the foreman", "fake-1", "old-session"},
	} {
		t.Run(tc.subject, func(t *testing.T) {
			prompt := "secret-prompt-" + strings.Repeat("x", 131072-len("secret-prompt-"))
			s := runSizeSession(t, tc.subject, "fake", tc.model, tc.sessionID, prompt, func(script, mark, prompt, _ string) (*exec.Cmd, error) {
				if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+writeStartedMarker(mark))); err != nil {
					return nil, err
				}
				return exec.Command(script, prompt), nil
			})
			agent := "fake"
			if tc.model != "" {
				agent += " (model " + tc.model + ")"
			}
			want := "brigada: start the fake session: the prompt is too big for " + agent + ": one argument of its command line takes 131,073 bytes with the closing zero byte, and this system allows 131,072\n"
			if s.code != 1 || s.stderr != want {
				t.Errorf("exit %d, stderr %q; want exit 1 and %q", s.code, s.stderr, want)
			}
			if strings.Contains(s.stderr, "secret-prompt") {
				t.Error("the error holds a piece of the prompt")
			}
			if s.stdout != "" {
				t.Errorf("stdout = %q, want no banner for a chat that never started", s.stdout)
			}
			if _, err := os.Stat(s.mark); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the CLI ran (stat mark: %v)", err)
			}
			s.assertUnstarted(t)
		})
	}
}

// TestAttachResumeFallbackOversizedPromptStartsNothing: a resume the CLI
// rejects falls back to a fresh session whose longer prompt (here with
// the digest) is over the limit; the fresh CLI is measured too and never
// starts, and the hold is released unstarted and the MCP config removed.
func TestAttachResumeFallbackOversizedPromptStartsNothing(t *testing.T) {
	onlyWithLinuxArgLimit(t)
	dir := t.TempDir()
	freshMark := filepath.Join(dir, "fresh-started")
	resumeMark := filepath.Join(dir, "resume-ran")
	freshPrompt := "digest-secret-" + strings.Repeat("y", 131072-len("digest-secret-"))
	s := runSizeSession(t, "the foreman", "fake", "fake-1", "stale-session", "short resume prompt", func(script, mark, _ string, resume string) (*exec.Cmd, error) {
		if resume != "" {
			body := fmt.Sprintf("#!/bin/sh\ntouch %s\necho 'No conversation found with session ID: %s' >&2\nexit 1\n", shellQuote(resumeMark), resume)
			if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
				return nil, err
			}
			return exec.Command(script, "short resume prompt"), nil
		}
		body := fmt.Sprintf("#!/bin/sh\ntouch %s\n", shellQuote(freshMark))
		if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
			return nil, err
		}
		return exec.Command(script, freshPrompt), nil
	})
	if _, err := os.Stat(resumeMark); err != nil {
		t.Fatalf("the resume was not attempted: %v", err)
	}
	if _, err := os.Stat(freshMark); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the oversized fresh CLI ran (stat mark: %v)", err)
	}
	wantTail := "brigada: start a fresh fake session: the prompt is too big for fake (model fake-1): one argument of its command line takes 131,073 bytes with the closing zero byte, and this system allows 131,072\n"
	if s.code != 1 || !strings.HasSuffix(s.stderr, wantTail) {
		t.Errorf("exit %d, stderr %q; want exit 1 and a stderr ending %q", s.code, s.stderr, wantTail)
	}
	if strings.Contains(s.stderr, "digest-secret") {
		t.Error("the error holds a piece of the fresh prompt")
	}
	s.assertUnstarted(t)
}

// TestAttachPromptJustUnderLimitStartsCLI: a prompt of 131,071 bytes
// (131,072 with its zero byte) passes the check and runs the stand-in
// CLI as before, writing the marker the failed starts check, and ends
// with the normal release.
func TestAttachPromptJustUnderLimitStartsCLI(t *testing.T) {
	onlyWithLinuxArgLimit(t)
	prompt := strings.Repeat("z", 131071)
	s := runSizeSession(t, "the foreman", "fake", "fake-1", "", prompt, func(script, mark, prompt, _ string) (*exec.Cmd, error) {
		body := "#!/bin/sh\n" + writeStartedMarker(mark) + "printf '%s' \"$1\" > " + shellQuote(filepath.Join(filepath.Dir(script), "got.txt")) + "\n"
		if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
			return nil, err
		}
		return exec.Command(script, prompt), nil
	})
	if s.code != 0 {
		t.Fatalf("exit %d, stderr %q; want 0", s.code, s.stderr)
	}
	if _, err := os.Stat(s.mark); err != nil {
		t.Fatalf("the stand-in CLI did not write the marker: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(filepath.Dir(s.script), "got.txt"))
	if err != nil {
		t.Fatalf("the stand-in CLI did not run: %v", err)
	}
	if len(got) != 131071 {
		t.Errorf("the CLI received %d prompt bytes, want 131071", len(got))
	}
	if !strings.HasPrefix(s.stdout, "attached: ") {
		t.Errorf("stdout = %q, want the attached banner", s.stdout)
	}
	if len(s.unstarted) != 0 || len(s.released) != 1 || !strings.HasPrefix(s.released[0], "7:") || strings.TrimPrefix(s.released[0], "7:") == "" {
		t.Errorf("releases = normal %v, unstarted %v; want one normal release with the minted session id", s.released, s.unstarted)
	}
	s.assertNoConfig(t)
}

// TestAttachStartE2BIGIsPromptTooBig: a start the system refuses with
// E2BIG although no argument is over the single-argument limit (an
// oversized variable in the environment here) gets the same failure and
// the total size; an error with the same words alone stays an ordinary
// start error.
func TestAttachStartE2BIGIsPromptTooBig(t *testing.T) {
	onlyWithLinuxArgLimit(t)
	s := runSizeSession(t, "the foreman", "fake", "fake-1", "sess", "short prompt", func(script, mark, prompt, _ string) (*exec.Cmd, error) {
		if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+writeStartedMarker(mark))); err != nil {
			return nil, err
		}
		cmd := exec.Command(script, prompt)
		cmd.Env = append(os.Environ(), "BIG="+strings.Repeat("v", 140000))
		return cmd, nil
	})
	if s.code != 1 || !strings.HasPrefix(s.stderr, "brigada: start the fake session: the prompt is too big for fake (model fake-1): its arguments and environment take ") ||
		!strings.HasSuffix(s.stderr, " bytes together, more than this system allows\n") {
		t.Errorf("exit %d, stderr %q; want the prompt-too-big total text", s.code, s.stderr)
	}
	if _, err := os.Stat(s.mark); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the CLI ran (stat mark: %v)", err)
	}
	s.assertUnstarted(t)

	cmd := exec.Command("true", "ab")
	words := errors.New("fork/exec true: argument list too long")
	got := attachStartError("start the fake session", "fake", "fake-1", runner.StartError(cmd, words))
	if !errors.Is(got, words) {
		t.Errorf("an error with the same words as E2BIG was taken for it: %v", got)
	}
}

// TestAttachNoChatReleasesUnstarted: every other exit before a chat ran
// — a build refusal, a missing binary on the first start, and a fresh
// fallback whose binary is missing after a rejected resume — calls the
// unstarted release, while a fresh fallback that does start calls the
// normal release.
func TestAttachNoChatReleasesUnstarted(t *testing.T) {
	t.Run("build refusal", func(t *testing.T) {
		s := runSizeSession(t, "the foreman", "fake", "fake-1", "sess", "prompt", func(string, string, string, string) (*exec.Cmd, error) {
			return nil, errors.New("no such flag")
		})
		if s.code != 1 || !strings.Contains(s.stderr, "build the fake session: no such flag") {
			t.Errorf("exit %d, stderr %q; want the build failure", s.code, s.stderr)
		}
		s.assertUnstarted(t)
	})

	t.Run("missing binary on the first start", func(t *testing.T) {
		s := runSizeSession(t, "the foreman", "fake", "fake-1", "sess", "prompt", func(script, mark, prompt, _ string) (*exec.Cmd, error) {
			if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+writeStartedMarker(mark))); err != nil {
				return nil, err
			}
			return exec.Command(script+".missing", prompt), nil
		})
		if s.code != 1 || !strings.Contains(s.stderr, "start the fake session: fork/exec") {
			t.Errorf("exit %d, stderr %q; want the failed start", s.code, s.stderr)
		}
		if _, err := os.Stat(s.mark); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the CLI ran (stat mark: %v)", err)
		}
		s.assertUnstarted(t)
	})

	t.Run("missing binary on the fresh fallback", func(t *testing.T) {
		dir := t.TempDir()
		freshMark := filepath.Join(dir, "fresh-started")
		s := runSizeSession(t, "the foreman", "fake", "fake-1", "stale-session", "short resume prompt", func(script, mark, _ string, resume string) (*exec.Cmd, error) {
			if resume != "" {
				body := fmt.Sprintf("#!/bin/sh\ntouch %s\necho 'No conversation found with session ID: %s' >&2\nexit 1\n", shellQuote(mark), resume)
				if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
					return nil, err
				}
				return exec.Command(script, "short resume prompt"), nil
			}
			if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+writeStartedMarker(freshMark))); err != nil {
				return nil, err
			}
			return exec.Command(script+".missing", "fresh prompt"), nil
		})
		if s.code != 1 || !strings.Contains(s.stderr, "start a fresh fake session: fork/exec") {
			t.Errorf("exit %d, stderr %q; want the failed fresh start", s.code, s.stderr)
		}
		if _, err := os.Stat(freshMark); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the fresh CLI ran (stat mark: %v)", err)
		}
		s.assertUnstarted(t)
	})

	t.Run("fresh fallback starts", func(t *testing.T) {
		s := runSizeSession(t, "the foreman", "fake", "fake-1", "stale-session", "short resume prompt", func(script, mark, _ string, resume string) (*exec.Cmd, error) {
			if resume != "" {
				body := "#!/bin/sh\necho 'No conversation found with session ID: " + resume + "' >&2\nexit 1\n"
				if err := testsupport.WriteExecutable(script, []byte(body)); err != nil {
					return nil, err
				}
				return exec.Command(script, "short resume prompt"), nil
			}
			if err := testsupport.WriteExecutable(script, []byte("#!/bin/sh\n"+writeStartedMarker(mark))); err != nil {
				return nil, err
			}
			return exec.Command(script, "fresh prompt"), nil
		})
		if s.code != 0 {
			t.Fatalf("exit %d, stderr %q; want 0", s.code, s.stderr)
		}
		if _, err := os.Stat(s.mark); err != nil {
			t.Fatalf("the fresh CLI did not write the marker: %v", err)
		}
		if len(s.unstarted) != 0 || len(s.released) != 1 || !strings.HasPrefix(s.released[0], "7:") {
			t.Errorf("releases = normal %v, unstarted %v; want one normal release", s.released, s.unstarted)
		}
		s.assertNoConfig(t)
	})
}
