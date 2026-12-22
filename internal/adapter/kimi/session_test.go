package kimi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

const (
	genericLine = "error: failed to run prompt: Prompt turn ended with reason: failed"
	quotaText   = "You've reached your monthly usage limit for this billing cycle."
)

var runStart = time.Date(2026, 12, 16, 12, 0, 0, 500e6, time.UTC)

// kimiHome is a fixture kimi home with one work folder.
type kimiHome struct {
	t          *testing.T
	home, work string
}

func newKimiHome(t *testing.T) *kimiHome {
	return &kimiHome{t: t, home: t.TempDir(), work: t.TempDir()}
}

func (h *kimiHome) write(path, data string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		h.t.Fatal(err)
	}
}

func (h *kimiHome) wirePath(id string) string {
	return filepath.Join(h.home, "sessions", "wd_fixture", id, "agents", "main", "wire.jsonl")
}

// index adds one session of the folder work to the index.
func (h *kimiHome) index(id, work string) {
	h.t.Helper()
	line, err := json.Marshal(map[string]string{"sessionId": id,
		"sessionDir": filepath.Join(h.home, "sessions", "wd_fixture", id), "workDir": work})
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(filepath.Join(h.home, "session_index.jsonl"), string(line)+"\n")
}

// failed is a turn.ended line of a failed turn.
func failedTurn(at time.Time, name string, status int, message string) string {
	line, _ := json.Marshal(map[string]any{"type": "turn.ended", "reason": "failed", "time": at.UnixMilli(),
		"error": map[string]any{"code": "provider.api_error", "name": name, "message": message,
			"details": map[string]any{"statusCode": status}}})
	return string(line) + "\n"
}

func quotaTurn(at time.Time) string {
	return failedTurn(at, "APIProviderQuotaExhaustedError", 429, quotaText)
}

func (h *kimiHome) session(id, work, wire string) {
	h.t.Helper()
	h.index(id, work)
	h.write(h.wirePath(id), wire)
}

func (h *kimiHome) run(resume string) adapter.FailedRun {
	return adapter.FailedRun{WorkDir: h.work, ResumeSessionID: resume, Started: runStart,
		Env: []string{"KIMI_CODE_HOME=" + h.home}}
}

func genericEvent(t *testing.T) adapter.Event {
	t.Helper()
	ev, ok := (&Adapter{}).ParseErrEvent([]byte(genericLine))
	if !ok || ev.ErrorKind != adapter.ErrOther {
		t.Fatalf("generic line = %+v, %v; want other", ev, ok)
	}
	return ev
}

func fixNow(t *testing.T, at time.Time) {
	old := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = old })
}

func explain(t *testing.T, run adapter.FailedRun) (adapter.Event, error) {
	t.Helper()
	return (&Adapter{}).ExplainFailure(run, genericEvent(t))
}

func wantUnchanged(t *testing.T, run adapter.FailedRun) error {
	t.Helper()
	ev, err := explain(t, run)
	if ev != genericEvent(t) {
		t.Errorf("event = %+v, want it unchanged", ev)
	}
	return err
}

// T1, through the adapter, on the redacted 2.10.0 fixtures.
func TestQuotaReadFromTheSession(t *testing.T) {
	fixNow(t, runStart)
	h := newKimiHome(t)
	fill := func(name string) string {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer(
			"@SESSIONDIR@", filepath.Join(h.home, "sessions", "wd_fixture", "session_fixture"),
			"@WORKDIR@", h.work,
			"1111111111111", fmt.Sprint(runStart.UnixMilli())).Replace(string(data))
	}
	h.write(filepath.Join(h.home, "session_index.jsonl"), fill("session-index.jsonl"))
	h.write(h.wirePath("session_fixture"), fill("session-wire-quota.jsonl"))
	ev, err := explain(t, h.run(""))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ErrorKind != adapter.ErrLimit {
		t.Errorf("kind = %s, want limit", ev.ErrorKind)
	}
	for _, want := range []string{genericLine, quotaText, "APIProviderQuotaExhaustedError 429"} {
		if !strings.Contains(ev.Text, want) {
			t.Errorf("text %q lacks %q", ev.Text, want)
		}
	}
	for _, not := range []string{"redacted-trace-value", "redacted-request-value", "\n"} {
		if strings.Contains(ev.Text, not) {
			t.Errorf("text %q holds %q", ev.Text, not)
		}
	}
	if want := runStart.Add(8 * 24 * time.Hour).Format(time.RFC3339); ev.LimitUntil != want {
		t.Errorf("LimitUntil = %q, want %q", ev.LimitUntil, want)
	}
}

// T2.
func TestResumedSessionUsesTheNewFailure(t *testing.T) {
	old := failedTurn(runStart.Add(-time.Hour), "APIError", 401, "old login failure")
	h := newKimiHome(t)
	h.session("session_a", t.TempDir(), old+quotaTurn(runStart.Add(time.Second)))
	ev, err := explain(t, h.run("session_a"))
	if err != nil || ev.ErrorKind != adapter.ErrLimit || strings.Contains(ev.Text, "old login") {
		t.Errorf("got %+v, %v; want the new quota error", ev, err)
	}

	h = newKimiHome(t)
	h.session("session_a", h.work, old)
	wantUnchanged(t, h.run("session_a"))
}

// The turn's end is compared at the millisecond kimi writes.
func TestTurnEndingAtTheStart(t *testing.T) {
	h := newKimiHome(t)
	h.session("session_a", h.work, quotaTurn(runStart))
	run := h.run("")
	run.Started = runStart.Add(900 * time.Microsecond)
	if ev, err := explain(t, run); ev.ErrorKind != adapter.ErrLimit {
		t.Errorf("got %+v, %v; want limit", ev, err)
	}
}

// T3.
func TestOtherSessionsAreNotUsed(t *testing.T) {
	h := newKimiHome(t)
	h.session("session_old", h.work, quotaTurn(runStart.Add(-time.Hour)))
	wantUnchanged(t, h.run(""))

	h = newKimiHome(t)
	h.session("session_b", t.TempDir(), quotaTurn(runStart.Add(time.Second)))
	h.session("session_c", t.TempDir(), quotaTurn(runStart.Add(time.Second)))
	wantUnchanged(t, h.run(""))
}

// The work folder is matched with symlinks resolved.
func TestWorkDirThroughASymlink(t *testing.T) {
	h := newKimiHome(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(h.work, link); err != nil {
		t.Fatal(err)
	}
	h.session("session_a", link+"/", quotaTurn(runStart.Add(time.Second)))
	if ev, err := explain(t, h.run("")); ev.ErrorKind != adapter.ErrLimit {
		t.Errorf("got %+v, %v; want limit", ev, err)
	}
}

// T4.
func TestSessionThatCannotBeRead(t *testing.T) {
	late := runStart.Add(time.Second)
	cases := []struct {
		name, why string
		set       func(h *kimiHome)
	}{
		{"no index", "index not readable", func(h *kimiHome) {}},
		{"no matching session", "no matching session", func(h *kimiHome) { h.session("session_a", "/nowhere", quotaTurn(late)) }},
		{"index of another shape", "no matching session", func(h *kimiHome) {
			h.write(filepath.Join(h.home, "session_index.jsonl"), "[1,2]\n{broken\n{\"workDir\":7}\n")
		}},
		{"no session file", "session file not readable", func(h *kimiHome) { h.index("session_a", h.work) }},
		{"session file is a directory", "session file not readable", func(h *kimiHome) {
			h.index("session_a", h.work)
			if err := os.MkdirAll(h.wirePath("session_a"), 0o755); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"session file without permission", "session file not readable", func(h *kimiHome) {
			if os.Getuid() == 0 {
				h.t.Skip("root reads any file")
			}
			h.session("session_a", h.work, quotaTurn(late))
			if err := os.Chmod(h.wirePath("session_a"), 0); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"session file outside the home", "session file not readable", func(h *kimiHome) {
			outside := filepath.Join(h.t.TempDir(), "wire.jsonl")
			h.write(outside, quotaTurn(late))
			h.index("session_a", h.work)
			h.write(filepath.Join(filepath.Dir(h.wirePath("session_a")), "x"), "")
			if err := os.Symlink(outside, h.wirePath("session_a")); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"broken JSON", "no failed turn of this run", func(h *kimiHome) {
			h.session("session_a", h.work, `{"type":"turn.ended","reason":"fai`+"\n")
		}},
		{"another shape", "no failed turn of this run", func(h *kimiHome) {
			h.session("session_a", h.work, `{"type":"turn.ended","reason":"failed","error":"quota","time":"later"}`+"\n")
		}},
		{"a turn without a time", "no failed turn of this run", func(h *kimiHome) {
			h.session("session_a", h.work, `{"type":"turn.ended","reason":"failed","error":{"message":"quota"}}`+"\n")
		}},
		{"failed turn before the tail", "no failed turn of this run", func(h *kimiHome) {
			filler := `{"type":"x","pad":"` + strings.Repeat("a", 1<<20) + `"}` + "\n"
			h.session("session_a", h.work, quotaTurn(late)+strings.Repeat(filler[:1000]+"\n", 9000))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newKimiHome(t)
			tc.set(h)
			if err := wantUnchanged(t, h.run("")); err == nil || err.Error() != tc.why {
				t.Errorf("error = %v, want %q", err, tc.why)
			}
		})
	}
	t.Run("unknown home", func(t *testing.T) {
		if err := wantUnchanged(t, adapter.FailedRun{WorkDir: t.TempDir(), Started: runStart}); err == nil || err.Error() != "unknown kimi home" {
			t.Errorf("error = %v, want unknown kimi home", err)
		}
	})
}

// T5: large files, with an over-long line among the last ones.
func TestLargeSessionFile(t *testing.T) {
	h := newKimiHome(t)
	filler := `{"type":"x","pad":"` + strings.Repeat("a", 4000) + `"}` + "\n"
	long := `{"type":"turn.ended","pad":"` + strings.Repeat("a", 2<<20) + `"}` + "\n"
	h.session("session_a", h.work, strings.Repeat(filler, 3000)+quotaTurn(runStart.Add(time.Second))+long+filler)
	if ev, err := explain(t, h.run("")); ev.ErrorKind != adapter.ErrLimit {
		t.Errorf("got %+v, %v; want limit", ev, err)
	}
}

// A line that names its reason is sorted as printed.
func TestPrintedReasonIsNotReadAgain(t *testing.T) {
	h := newKimiHome(t)
	h.session("session_a", h.work, quotaTurn(runStart.Add(time.Second)))
	for _, line := range []string{
		"error: failed to run prompt: provider.auth_error: 401 Invalid token",
		genericLine + ": the model gave up",
		"error: failed to run prompt: something else",
	} {
		ev, _ := errorFromText(line)
		got, err := (&Adapter{}).ExplainFailure(h.run(""), ev)
		if got != ev || err != nil {
			t.Errorf("%q: got %+v, %v; want it unchanged", line, got, err)
		}
	}
}

// T6, through the adapter: the cooling rules, for a printed message and
// a recorded one.
func TestMonthlyLimitCooling(t *testing.T) {
	fixNow(t, runStart)
	bound := runStart.Add(8 * 24 * time.Hour).Format(time.RFC3339)
	cases := []struct{ name, message, until string }{
		{"monthly", quotaText, bound},
		{"billing cycle", "usage limit of this billing cycle reached", bound},
		{"monthly limit", "monthly quota exceeded", bound},
		{"words before limit", "monthly API usage limit reached: rate limit", bound},
		{"a hyphenated word before limit", "monthly token-usage limit reached", bound},
		{"words before quota", "your monthly API token usage quota is spent", bound},
		{"monthly far from the limit", "monthly plans are on sale, and you hit a rate limit", runStart.Add(30 * time.Minute).Format(time.RFC3339)},
		{"5-hour beside words before limit", "5-hour limit reached; the monthly API usage limit is higher", ""},
		{"5-hour", "You've reached your 5-hour usage limit.", ""},
		{"5-hour advising a monthly plan", "You've reached your 5-hour usage limit. Upgrade your monthly plan.", ""},
		{"5 hour naming the billing cycle", "5 hour usage limit reached; see your billing cycle for the monthly limit", ""},
		{"a reset date", "monthly usage limit reached, resets at 2026-12-20T10:00:00Z", "2026-12-20T10:00:00Z"},
	}
	for _, tc := range cases {
		printed, _ := errorFromText("error: failed to run prompt: " + tc.message)
		h := newKimiHome(t)
		h.session("session_a", h.work, failedTurn(runStart.Add(time.Second), "APIError", 429, tc.message))
		recorded, err := explain(t, h.run(""))
		if err != nil {
			t.Fatal(err)
		}
		for how, ev := range map[string]adapter.Event{"printed": printed, "recorded": recorded} {
			if ev.ErrorKind != adapter.ErrLimit || ev.LimitUntil != tc.until {
				t.Errorf("%s, %s: %s until %q, want limit until %q", tc.name, how, ev.ErrorKind, ev.LimitUntil, tc.until)
			}
		}
	}
}

// fiveHourWindow is kimi's five-hour window message, its two sentences
// whole.
const fiveHourWindow = "You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."

// The five-hour window message names no clock. Printed behind the
// provider's code and status (the capture's line in failure-limit.txt),
// or recorded in a session file, it is a limit with no reset, and its
// text holds the two sentences whole in both forms. The capture holds no
// session file for it, so the recorded error takes the status-error
// name with the printed line's status.
func TestFiveHourWindowMessageHasNoReset(t *testing.T) {
	fixNow(t, runStart)
	data, err := os.ReadFile(filepath.Join("testdata", "failure-limit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	const code = "error: failed to run prompt: provider.auth_error: 403 "
	message, ok := strings.CutPrefix(line, code)
	if !ok {
		t.Fatalf("the capture's line = %q, want it to begin %q", line, code)
	}
	printed, ok := (&Adapter{}).ParseErrEvent([]byte(line))
	if !ok {
		t.Fatalf("the capture's line is no event")
	}
	h := newKimiHome(t)
	h.session("session_a", h.work, failedTurn(runStart.Add(time.Second), "APIStatusError", 403, message))
	recorded, err := explain(t, h.run(""))
	if err != nil {
		t.Fatal(err)
	}
	for how, ev := range map[string]adapter.Event{"printed": printed, "recorded": recorded} {
		if ev.ErrorKind != adapter.ErrLimit || ev.LimitUntil != "" {
			t.Errorf("%s: %s until %q, want a limit until none", how, ev.ErrorKind, ev.LimitUntil)
		}
		if !strings.Contains(ev.Text, fiveHourWindow) {
			t.Errorf("%s: text %q lacks the two sentences %q", how, ev.Text, fiveHourWindow)
		}
	}
	if want := code + message; printed.Text != want {
		t.Errorf("printed text = %q, want the whole line %q", printed.Text, want)
	}
	if want := genericLine + ": APIStatusError 403: " + message; recorded.Text != want {
		t.Errorf("recorded text = %q, want %q", recorded.Text, want)
	}
}

// T7.
func TestKimiHomeFromTheRunsEnvironment(t *testing.T) {
	h := newKimiHome(t)
	h.session("session_a", h.work, quotaTurn(runStart.Add(time.Second)))
	run := h.run("")
	other := t.TempDir()
	t.Setenv("KIMI_CODE_HOME", other)
	run.Env = []string{"HOME=" + other, "KIMI_CODE_HOME=" + other, "KIMI_CODE_HOME=" + h.home}
	if ev, err := explain(t, run); ev.ErrorKind != adapter.ErrLimit {
		t.Errorf("KIMI_CODE_HOME: got %+v, %v", ev, err)
	}

	user := t.TempDir()
	h.home = filepath.Join(user, ".kimi-code")
	h.session("session_a", h.work, quotaTurn(runStart.Add(time.Second)))
	run.Env = []string{"HOME=" + user}
	if ev, err := explain(t, run); ev.ErrorKind != adapter.ErrLimit {
		t.Errorf("HOME: got %+v, %v", ev, err)
	}
}

// TestOwnedHomeOfTheEnvironmentCommandBuilt: the home a run's
// environment names — what kimiHomeOf reads to find the session files
// of a failed run — is the home of brigada's own, never the user's: the
// CLI writes its session store under the home KIMI_CODE_HOME names, and
// the adapter reads it there.
func TestOwnedHomeOfTheEnvironmentCommandBuilt(t *testing.T) {
	stubCLI(t)
	home := ownCache(t)
	user := filepath.Join(t.TempDir(), ".kimi-code")
	writeFile(t, filepath.Join(user, configFile), userConfig)
	t.Setenv(homeVar, user)
	cmd, err := (&Adapter{}).Command(adapter.Job{Prompt: "p"}, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	run := adapter.FailedRun{WorkDir: cmd.Dir, Env: cmd.Env, Started: runStart}
	if got := kimiHomeOf(run); got != home || got == user {
		t.Errorf("the run's kimi home is %s, want the home of brigada's own %s", got, home)
	}
	if got := kimiHomeOf(adapter.FailedRun{WorkDir: cmd.Dir, Env: os.Environ()}); got != user {
		t.Errorf("the user's kimi home is %s, want %s", got, user)
	}
}

// T9, and a recorded error never asks for a fresh run.
func TestRecordedErrorKinds(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		message string
		kind    adapter.ErrorKind
	}{
		{"APIStatusError", 401, "Invalid token", adapter.ErrAuth},
		{"APIStatusError", 403, "Invalid API key", adapter.ErrAuth},
		{"APIStatusError", 404, "the model k9 is not supported", adapter.ErrModel},
		{"APIProviderQuotaExhaustedError", 0, "exhausted", adapter.ErrLimit},
		{"APIStatusError", 429, "slow down", adapter.ErrLimit},
		{"APIStatusError", 500, `resource "x" not found`, adapter.ErrInfra},
		{"APIStatusError", 500, "the upstream is unwell", adapter.ErrInfra},
		{"APIStatusError", 418, "the upstream is unwell", adapter.ErrOther},
		{"APITimeoutError", 0, "Request timed out.", adapter.ErrInfra},
		{"APIProviderOverloadedError", 529, "busy", adapter.ErrLimit},
	}
	for _, tc := range cases {
		h := newKimiHome(t)
		h.session("session_a", h.work, failedTurn(runStart.Add(time.Second), tc.name, tc.status, tc.message))
		ev, err := explain(t, h.run(""))
		if err != nil || ev.ErrorKind != tc.kind || !strings.Contains(ev.Text, tc.message) {
			t.Errorf("%d %s: got %+v, %v; want %s", tc.status, tc.message, ev, err, tc.kind)
		}
	}
}

// Item 4c and 4d: what leaves the file is one bounded line with no home
// path and no id.
func TestRecordedTextIsCleanedAndCut(t *testing.T) {
	h := newKimiHome(t)
	message := "cannot read " + h.home + "/credentials/x and /home/someone/y\n(request id: abc123def, trace_id=zz-99) " +
		"0f8fad5b-d9cb-469f-a165-70867728950e " + strings.Repeat("long ", 500)
	h.session("session_a", h.work, failedTurn(runStart.Add(time.Second), strings.Repeat("N", 500), 500, message))
	ev, err := explain(t, h.run(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, not := range []string{h.home, "/home/", "abc123def", "zz-99", "0f8fad5b", "\n", strings.Repeat("N", maxErrorName+1)} {
		if strings.Contains(ev.Text, not) {
			t.Errorf("text holds %q: %s", not, ev.Text)
		}
	}
	if n := len([]rune(ev.Text)); n > len(genericLine)+maxErrorName+maxErrorMessage+16 {
		t.Errorf("text is %d runes long", n)
	}
}
