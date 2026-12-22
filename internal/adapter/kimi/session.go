package kimi

// Kimi 2.10.0 prints only "Prompt turn ended with reason: failed" for a
// failure whose reason it records in the session's own files:
// <home>/session_index.jsonl names each session's directory and work
// folder, and agents/main/wire.jsonl there holds a turn.ended line with
// the error. Session files hold prompts and code, so nothing but the
// error's name, message and status code leaves them. The error's code is
// read too, only to sort the failure, and does not leave them.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// Bounds of what is read, and of what is kept of a recorded error.
const (
	// indexTailBytes and wireTailBytes bound how much of the end of the
	// session index and of a session's wire.jsonl is read.
	indexTailBytes = 4 << 20
	wireTailBytes  = 4 << 20
	// maxLineBytes is the longest line that is parsed.
	maxLineBytes = 1 << 20
	// maxSessions bounds the sessions of one work folder that are read,
	// the newest in the index first.
	maxSessions = 8

	maxErrorName    = 64
	maxErrorMessage = 400
)

// quotaErrorName is the recorded name of a spent quota.
const quotaErrorName = "APIProviderQuotaExhaustedError"

// Why a failure's reason was not read. The runner logs them, so they
// quote nothing from the files.
var (
	errNoHome       = errors.New("unknown kimi home")
	errNoIndex      = errors.New("index not readable")
	errNoSession    = errors.New("no matching session")
	errNoFile       = errors.New("session file not readable")
	errNoFailedTurn = errors.New("no failed turn of this run")
)

// genericRe matches the failure line that names no cause.
var genericRe = regexp.MustCompile(`(?i)^` + errorLine + `\s*prompt turn ended with reason:\s*[\w-]*\.?\s*$`)

const (
	overloadedErrorName = "APIProviderOverloadedError"
	timeoutErrorName    = "APITimeoutError"
	connectionErrorName = "APIConnectionError"
)

// recordedError is what is read of a failed turn.
type recordedError struct {
	ended   int64 // unix milliseconds
	name    string
	message string
	status  int
	// rateLimited says the error's code is rateLimitCode.
	rateLimited bool
	ids         []string // request and trace ids, to strike from the message
}

// ExplainFailure implements adapter.FailureExplainer: for the line that
// names no cause, the error of this run's failed turn, read from the
// session's files, sorts the event and joins its text.
func (a *Adapter) ExplainFailure(run adapter.FailedRun, ev adapter.Event) (adapter.Event, error) {
	if ev.Kind != adapter.EvError || !genericRe.MatchString(ev.Text) {
		return ev, nil
	}
	home := kimiHomeOf(run)
	if home == "" {
		return ev, errNoHome
	}
	rec, err := failedTurnOf(home, run)
	if err != nil {
		return ev, err
	}

	kind, until := sortRecorded(rec)
	ev.ErrorKind = kind
	ev.LimitUntil = until
	detail := cut(identifier(rec.name), maxErrorName)
	if rec.status != 0 {
		detail = strings.TrimSpace(fmt.Sprintf("%s %d", detail, rec.status))
	}
	if msg := cut(clean(rec, home, envValue(run.Env, "HOME")), maxErrorMessage); msg != "" {
		detail += ": " + msg
	}
	ev.Text += ": " + strings.TrimPrefix(detail, ": ")
	return ev, nil
}

// sortRecorded is a recorded error's kind and, for a limit, its
// LimitUntil. A reset is read from the recorded message alone.
func sortRecorded(rec recordedError) (adapter.ErrorKind, string) {
	at := now()
	reset := limitUntil(rec.message, at)
	throttled := at.Add(throttleCooldown).Format(time.RFC3339)
	switch {
	case rec.name == quotaErrorName:
		return adapter.ErrLimit, reset
	case rec.rateLimited:
		return adapter.ErrLimit, cmp.Or(reset, throttled)
	case rec.status == 429:
		if namesWindow(rec.message) {
			return adapter.ErrLimit, reset
		}
		return adapter.ErrLimit, cmp.Or(reset, throttled)
	}

	text := rec.message
	if rec.status != 0 {
		text = fmt.Sprintf("%d %s", rec.status, text)
	}
	// With no reset reader, the event's time is the row's RetryAfter.
	kind, until := adapter.ErrOther, ""
	if ev, ok := phraseEvent(text, nil); ok {
		kind, until = ev.ErrorKind, ev.LimitUntil
	}
	// A recorded error is never ErrResumeFailed: a provider's message
	// may hold that phrase, and the kind would start a fresh run.
	if kind == adapter.ErrResumeFailed {
		kind = adapter.ErrOther
	}
	if kind == adapter.ErrOther || kind == adapter.ErrInfra {
		// The record names an outage by the error's name and status
		// (https://github.com/MoonshotAI/kimi-code/blob/main/packages/core/src/llm/response.ts,
		// read 2026-12-16), with the kinds the printed codes have.
		switch {
		case rec.name == overloadedErrorName || rec.status == 529:
			kind = adapter.ErrLimit
			until = at.Add(overloadCooldown).Format(time.RFC3339)
		case rec.name == timeoutErrorName || rec.name == connectionErrorName || rec.status >= 500:
			kind = adapter.ErrInfra
		}
	}
	if kind != adapter.ErrLimit {
		return kind, ""
	}
	return kind, cmp.Or(reset, until)
}

// envValue is name's value in env; the last one wins, as it does for the
// process.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value = v
		}
	}
	return value
}

// kimiHomeOf is the run's kimi home: $KIMI_CODE_HOME, else
// $HOME/.kimi-code, both from the command's own environment.
func kimiHomeOf(run adapter.FailedRun) string {
	home := envValue(run.Env, "KIMI_CODE_HOME")
	if home == "" {
		user := envValue(run.Env, "HOME")
		if user == "" {
			return ""
		}
		home = filepath.Join(user, ".kimi-code")
	}
	if !filepath.IsAbs(home) {
		home = filepath.Join(run.WorkDir, home)
	}
	return home
}

// resolve is path cleaned, with symlinks resolved where it exists.
func resolve(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}

// failedTurnOf finds the newest failed turn of the run's sessions that
// ended at or after the run's start: the resumed session's, else that of
// any session of the work folder.
func failedTurnOf(home string, run adapter.FailedRun) (recordedError, error) {
	dirs, err := sessionDirs(home, run)
	if err != nil {
		return recordedError{}, err
	}
	var newest recordedError
	found, read := false, false
	for _, dir := range dirs {
		lines, err := tailLines(home, filepath.Join(dir, "agents", "main", "wire.jsonl"), wireTailBytes)
		if err != nil {
			continue
		}
		read = true
		for _, line := range lines {
			if rec, ok := failedTurnLine(line); ok && (!found || rec.ended >= newest.ended) {
				newest, found = rec, true
			}
		}
	}
	switch {
	case !read:
		return recordedError{}, errNoFile
	case !found || newest.ended < run.Started.UnixMilli():
		return recordedError{}, errNoFailedTurn
	}
	return newest, nil
}

// sessionDirs lists the directories of the run's sessions from the index,
// the newest first.
func sessionDirs(home string, run adapter.FailedRun) ([]string, error) {
	lines, err := tailLines(home, filepath.Join(home, "session_index.jsonl"), indexTailBytes)
	if err != nil {
		return nil, errNoIndex
	}
	work := resolve(run.WorkDir)
	var dirs []string
	seen := map[string]bool{}
	for i := len(lines) - 1; i >= 0 && len(dirs) < maxSessions; i-- {
		var entry struct {
			SessionID  string `json:"sessionId"`
			SessionDir string `json:"sessionDir"`
			WorkDir    string `json:"workDir"`
		}
		if json.Unmarshal(lines[i], &entry) != nil || !filepath.IsAbs(entry.SessionDir) || seen[entry.SessionDir] {
			continue
		}
		if run.ResumeSessionID != "" {
			if entry.SessionID != run.ResumeSessionID {
				continue
			}
		} else if entry.WorkDir == "" || resolve(entry.WorkDir) != work {
			continue
		}
		seen[entry.SessionDir] = true
		dirs = append(dirs, entry.SessionDir)
	}
	if len(dirs) == 0 {
		return nil, errNoSession
	}
	return dirs, nil
}

// failedTurnLine reads one wire.jsonl line: a failed turn.ended with its
// error and its own time. Any other line, or another shape, is not one.
func failedTurnLine(line []byte) (recordedError, bool) {
	if !bytes.Contains(line, []byte(`"turn.ended"`)) {
		return recordedError{}, false
	}
	var turn struct {
		Type      string `json:"type"`
		Reason    string `json:"reason"`
		Time      int64  `json:"time"`
		RequestID string `json:"requestId"`
		Error     *struct {
			// Code is any, so that another shape of it spoils nothing.
			Code    any    `json:"code"`
			Name    string `json:"name"`
			Message string `json:"message"`
			Details struct {
				StatusCode int    `json:"statusCode"`
				RequestID  string `json:"requestId"`
				TraceID    string `json:"traceId"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &turn) != nil || turn.Type != "turn.ended" || turn.Reason != "failed" ||
		turn.Time <= 0 || turn.Error == nil {
		return recordedError{}, false
	}
	e := turn.Error
	rec := recordedError{ended: turn.Time, name: e.Name, message: e.Message,
		rateLimited: e.Code == rateLimitCode,
		ids:         []string{turn.RequestID, e.Details.RequestID, e.Details.TraceID}}
	if s := e.Details.StatusCode; s >= 100 && s <= 599 {
		rec.status = s
	}
	if rec.name == "" && rec.message == "" && rec.status == 0 {
		return recordedError{}, false
	}
	return rec, true
}

// tailLines reads the whole lines within the last limit bytes of path, a
// regular file inside the kimi home. A line cut by the bound or longer
// than maxLineBytes is skipped.
func tailLines(home, path string, limit int64) ([][]byte, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(resolve(home), real)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("outside the kimi home")
	}
	// Non-blocking, so that opening a FIFO cannot hang the job.
	f, err := os.OpenFile(real, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	// One byte before the tail tells whether its first line is whole.
	offset := max(info.Size()-limit-1, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, offset, limit+1))
	if err != nil {
		return nil, err
	}
	lines := bytes.Split(data, []byte("\n"))
	if offset > 0 {
		lines = lines[1:]
	}
	out := lines[:0]
	for _, l := range lines {
		if len(l) > 0 && len(l) <= maxLineBytes {
			out = append(out, l)
		}
	}
	return out, nil
}

var (
	requestIDRe = regexp.MustCompile(`(?i)\b(?:x[-_])?(?:request|trace)[-_ ]?id\b["']?\s*(?:[:=]|is\b)?\s*["']?[\w.:-]*`)
	longIDRe    = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b|\b(?:req|trace|chatcmpl)[-_][\w-]{6,}|\b[0-9a-f]{16,}\b`)
	homePathRe  = regexp.MustCompile(`(?:~/|/home/|/Users/|/root\b)[^\s"'()]*`)
)

// clean is the recorded message as one line with no request or trace id
// and no path under a home directory.
func clean(rec recordedError, homes ...string) string {
	msg := strings.Join(strings.FieldsFunc(rec.message, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}), " ")
	for _, id := range rec.ids {
		if len(id) >= 6 {
			msg = strings.ReplaceAll(msg, id, "[id]")
		}
	}
	for _, home := range homes {
		if home == "" || filepath.Clean(home) == "/" {
			continue
		}
		for _, h := range []string{filepath.Clean(home), resolve(home)} {
			msg = regexp.MustCompile(regexp.QuoteMeta(h)+`[^\s"'()]*`).ReplaceAllString(msg, "[path]")
		}
	}
	msg = homePathRe.ReplaceAllString(msg, "[path]")
	msg = requestIDRe.ReplaceAllString(msg, "[id]")
	return longIDRe.ReplaceAllString(msg, "[id]")
}

// identifier keeps the characters an error's name is made of.
func identifier(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r == '.' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}

// cut is the first n runes of s.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
