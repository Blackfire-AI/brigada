// Package kimi drives the Kimi Code CLI headless (design §5.2): one run
// per job, `kimi -p` with stream-json output, resumed by session id
// when the job carries one. A headless job runs in a home of brigada's
// own (KIMI_CODE_HOME; internal/adapter/harnesshome) that holds a
// config.toml of brigada's own — the model and sign-in wiring of the
// user's config.toml, and nothing of its hooks, plugins, rules, MCP
// servers, services, permissions or instructions — and links to the
// user's sign-in directories, so the user's own configuration is out of
// reach of a repository job. The sign-in is still the user's: the linked
// directories, or the key variables of the ambient environment. brigada
// writes no policy.toml: in a kimi home it is inert.
package kimi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/adapter/harnesshome"
)

// Adapter drives the kimi CLI (2.1.x) in its headless prompt mode: -p
// runs non-interactively without approval prompts, which is how a
// production fleet runs it; its permission mechanism is that approve-all
// mode (--yolo), which job.Permission may name. The zero value runs `kimi` from PATH; the
// fields carry what the agent's configuration passes through.
type Adapter struct {
	// Binary is the CLI to run; "kimi" when empty.
	Binary string

	// AgentFile is --agent-file for a fresh run: the agent definition
	// the session is created under. A resumed session keeps the agent it
	// was created with — the CLI refuses --agent-file beside --session —
	// so the field is read only when the run is fresh.
	AgentFile string

	// ExtraArgs are further flags the agent's configuration passes
	// through, appended verbatim after the adapter's own. Empty adds
	// nothing.
	ExtraArgs []string
}

var (
	_ adapter.Adapter          = (*Adapter)(nil)
	_ adapter.FailureExplainer = (*Adapter)(nil)
)

// DefaultModel is the agent's name for the CLI's own default model: the
// one the CLI picks when no -m names another. The runner offers it when
// the agent's configuration sets no --model, and the adapter's answer
// to it is no -m flag at all.
const DefaultModel = "default"

// Name implements adapter.Adapter: the harness this adapter drives,
// which the runner's advertisement pairs it with (§5.1).
func (a *Adapter) Name() string { return "kimi" }

// ProbeCommand implements adapter.Adapter: `kimi --version`, a cheap
// command that answers when the CLI is well (§8 "Health"), bound to ctx
// so a hung CLI is killed and reads as a failing probe.
func (a *Adapter) ProbeCommand(ctx context.Context) *exec.Cmd {
	binary := a.Binary
	if binary == "" {
		binary = "kimi"
	}
	return exec.CommandContext(ctx, binary, "--version")
}

// Command implements adapter.Adapter: the fresh or resume invocation of
// the CLI, running in workdir. The prompt is -p's argument, verbatim —
// the engine's product (§1.4), not the adapter's to edit. The
// environment is the runner's ambient set minus brigada's own share of
// it (§5.1): every BRIGADA_-prefixed variable is dropped, so no runner
// token or engine secret rides along. A headless job — a worker, a fix,
// a review or a plan review, all built here — runs in a home of
// brigada's own that internal/adapter/harnesshome makes and
// KIMI_CODE_HOME names: the variable is appended once after that set, in
// place of the ambient entry. The user's kimi home is the directory a
// non-empty ambient KIMI_CODE_HOME names, else <HOME>/.kimi-code, read
// from the environment the command is built in before that variable is
// replaced; the home is ensured and its file written before the
// environment is built, and an error names the path.
//
// The home holds one file of brigada's own and two links. The links,
// credentials and oauth, lead to the user's kimi home while their
// targets exist: the sign-in is the user's, through them or through the
// key variables of the ambient environment. The file, config.toml, is
// built from the user's own config.toml and holds its model and sign-in
// wiring alone — default_model, the [models] records and the
// [providers] entries they name, with type, base_url, api_key_env,
// api_key and the oauth table — never a hook, a service, an MCP server,
// a permission, a plugin, an instruction or any other setting. The
// CLI runs no session without that wiring, which its /login writes into
// the user's file. default_model is the user's, copied when it names a
// copied record and omitted otherwise: brigada chooses no model, so a
// job without a model= is refused by the CLI as on the user's own file,
// and the job's model still rides -m, which the CLI resolves against the
// copied [models] and refuses when the alias is not there. The bytes
// depend on the user's file alone, and the file is rewritten atomically
// whenever they differ from what is there. brigada writes no
// policy.toml — kimi 2.10.1 reads one from its managed root alone, so in
// a home it is inert — and removes the one an earlier build wrote.
func (a *Adapter) Command(job adapter.Job, workdir, resumeSessionID string) (*exec.Cmd, error) {
	// The CLI has no MCP-config flag, so a job that carries one — a
	// foreman turn with the `brigada mcp` bridge (§12.2) — cannot run
	// here: refusing beats silently dropping the bridge the turn needs.
	if job.MCPConfig != "" {
		return nil, errors.New("kimi: the CLI has no MCP-config flag; a job carrying an MCP config cannot run on it")
	}
	if err := adapter.ValidateEffort("kimi", job.Effort); err != nil {
		return nil, fmt.Errorf("kimi: %w", err)
	}
	binary := a.Binary
	if binary == "" {
		binary = "kimi"
	}
	args := []string{
		"-p", job.Prompt,
		"--output-format", "stream-json",
	}
	if job.Model != "" && job.Model != DefaultModel {
		args = append(args, "-m", job.Model)
	}
	permArgs, err := permissionArgs(job.Permission)
	if err != nil {
		return nil, err
	}
	args = append(args, permArgs...)
	if resumeSessionID != "" {
		args = append(args, "--session", resumeSessionID)
	} else if a.AgentFile != "" {
		args = append(args, "--agent-file", a.AgentFile)
	}
	args = append(args, a.ExtraArgs...)
	cmd := exec.Command(binary, args...)
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	cmd.Dir = workdir
	// The user's kimi home is read from the environment as it stands,
	// since the variable that may name it is replaced in the command's
	// own; the home of brigada's is made before that environment is
	// built.
	user := kimiHomeOf(adapter.FailedRun{Env: os.Environ(), WorkDir: workdir})
	if user == "" {
		return nil, errNoUserHome
	}
	links := make(harnesshome.Links, len(signInDirs))
	for _, name := range signInDirs {
		links[name] = filepath.Join(user, name)
	}
	home, err := harnesshome.Ensure("kimi", links)
	if err != nil {
		return nil, fmt.Errorf("kimi: %w", err)
	}
	if err := writeOwnedHome(home, user); err != nil {
		return nil, fmt.Errorf("kimi: %w", err)
	}
	cmd.Env = withHome(workerEnv(os.Environ()), home)
	return cmd, nil
}

// errNoUserHome is the failure of a Command built where no environment
// names the user's home: there is no sign-in to link.
var errNoUserHome = errors.New("kimi: the user's kimi home is unknown: neither KIMI_CODE_HOME nor HOME names a directory")

// homeVar is the variable the CLI takes its configuration directory
// from. kimi 2.10.1 has no flag or variable that stops its hooks, its
// memory loader or its plugin loader, and none that names one file of
// its configuration: KIMI_CODE_HOME moves them all together — by the
// count of an audit of the CLI, config.toml, config.d/, rules/, policy.toml,
// mcp.json, plugins/, AGENTS.md, credentials/ and oauth/ — so a job
// gets a home of brigada's own, and what crosses into it is the sign-in
// and the model wiring of the user's config.toml.
const homeVar = "KIMI_CODE_HOME"

// signInDirs are the directories of a kimi home that hold a sign-in and
// nothing else: the CLI keeps its tokens under credentials/
// (FileTokenStorage(join(homeDir, "credentials"))) and its refresh locks
// under oauth/. The home of brigada's links to each while it exists.
var signInDirs = []string{"credentials", "oauth"}

// withHome returns env with homeVar set to dir: the ambient entry of
// that name is dropped and the adapter's own appended once, so the
// command's environment carries exactly one.
func withHome(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, homeVar+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, homeVar+"="+dir)
}

// permissionArgs maps a job's permission= onto kimi's own permission
// mechanism. Its only one headless is approve-all: -p already runs without
// approval prompts (what a production fleet relies on), and `--yolo` names
// that mode explicitly. kimi has no read-only or edits-only mode on its
// command line, so a permission= that asks for one is refused with the value
// named — never accepted and ignored. A reviewer therefore gets no
// brigada-made read-only policy from this adapter. The deprecated tools=
// alias, a tool scope, is refused too.
func permissionArgs(permission string) ([]string, error) {
	switch permission {
	case "":
		return nil, nil
	case "yolo":
		return []string{"--yolo"}, nil
	}
	return nil, fmt.Errorf("kimi: permission %q is not one kimi can honour: its headless mode approves everything (yolo) and the CLI has no narrower mode", permission)
}

// envPrefix marks brigada's own variables: the runner's token, the
// engine's socket and anything else the orchestrator rides in its
// environment. None of it is the worker's to see.
const envPrefix = "BRIGADA_"

// workerEnv is the ambient environment minus everything brigada-prefixed.
// What is left is the machine's — PATH, HOME, the vendor's key
// variables — which the worker needs to run and to push (§5.3). The
// CLI's configuration is not the ambient environment's to give: a
// headless job reads it from the home of brigada's own that Command
// names in KIMI_CODE_HOME (internal/adapter/harnesshome), which holds a
// config.toml of brigada's own and links to the user's sign-in
// directories, so the variable is set in Command's environment and
// never here.
func workerEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, envPrefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// lineJSON is one line of the CLI's stream-json output: one JSON object
// per line, whose role says what it carries. Only the fields the
// adapter reads are declared; the rest of each line is ignored where it
// stands.
type lineJSON struct {
	Usage      json.RawMessage `json:"usage"`
	Role       string          `json:"role"`
	Type       string          `json:"type"`
	SessionID  string          `json:"session_id"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []toolCallJSON  `json:"tool_calls"`
}

// toolCallJSON is one call of an assistant line's tool_calls. The
// function's arguments are a JSON string the adapter never needs to
// open: the call's name is the progress it makes.
type toolCallJSON struct {
	Type     string       `json:"type"`
	ID       string       `json:"id"`
	Function functionJSON `json:"function"`
}

// functionJSON names the called function.
type functionJSON struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// partJSON is one part of a list-shaped content. The types this adapter
// reads: "text"; other part types carry nothing it reads.
type partJSON struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// contentText reads one line's content, which the CLI prints either as
// one string or as a list of {"type":"text","text":…} parts. Text parts
// join with newlines; a content that is neither shape reads as empty.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []partJSON
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// ParseEvent implements adapter.Adapter: one line of the CLI's
// stream-json turned into one progress event.
//
//	assistant tool_calls → tool-call start (the first call's function
//	                      name; the runner tracks progress, not the call
//	                      graph, so parallel calls collapse to their first)
//	role "tool"          → tool-call end (the call id it answers)
//	assistant text only  → assistant message
//	meta resume_hint     → session id, of which the last one wins
//	error: failed to run prompt: … → an error event, sorted by its reason
//
// An assistant line that both speaks and calls tools is its tool call:
// the prose riding beside a call ("Let me look at the tests") is
// mid-turn narration, never the final answer — the answer is a line
// that only speaks after the last tool call, which is where ResultText
// reads. Unknown and malformed lines are ignored, never fatal — the
// version banner, a blank line, a log hint — so a stray line cannot
// fail an otherwise good run.
func (a *Adapter) ParseEvent(line []byte) (adapter.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return adapter.Event{}, false
	}
	var lj lineJSON
	if err := json.Unmarshal(trimmed, &lj); err != nil {
		// Not the CLI's JSON: a failure line, or noise. Only the
		// failure-line shape is an event; noise names nothing to act on.
		return errorFromText(string(trimmed))
	}
	switch {
	case lj.Role == "assistant":
		ev, ok := assistantEvent(lj)
		ev.Usage = adapter.ParseUsage(lj.Usage, "input_tokens", "output_tokens", "cached_input_tokens", "reasoning_tokens", "")
		// Each assistant line that reports usage is one model request.
		if ev.Usage != nil {
			ev.Usage.Add(adapter.Calls(1))
		}
		if !ok && ev.Usage != nil {
			ev.Kind, ok = adapter.EvUsage, true
		}
		return ev, ok
	case lj.Role == "tool":
		return adapter.Event{Kind: adapter.EvToolEnd, Text: lj.ToolCallID}, true
	case lj.Role == "meta" && lj.Type == "session.resume_hint":
		if lj.SessionID == "" {
			return adapter.Event{}, false
		}
		return adapter.Event{Kind: adapter.EvSession, SessionID: lj.SessionID}, true
	default:
		return adapter.Event{}, false
	}
}

// ParseErrEvent implements adapter.Adapter: one line of the CLI's
// stderr, parsed exactly as a stdout line. The CLI prints its failures
// to either stream in the same shapes — a plain `error: failed to run
// prompt: …` line, then a log hint — and its noise is the same on both:
// the `See log:` hint and a telemetry note carry nothing to act on
// wherever they appear.
func (a *Adapter) ParseErrEvent(line []byte) (adapter.Event, bool) {
	return a.ParseEvent(line)
}

// assistantEvent reads one assistant line: its first tool call when it
// makes one, else its text. A line that only speaks and says nothing is
// not an event.
func assistantEvent(lj lineJSON) (adapter.Event, bool) {
	if len(lj.ToolCalls) > 0 {
		return adapter.Event{Kind: adapter.EvToolStart, Text: lj.ToolCalls[0].Function.Name,
			Args: lj.ToolCalls[0].Function.Arguments}, true
	}
	if text := contentText(lj.Content); text != "" {
		return adapter.Event{Kind: adapter.EvMessage, Text: text}, true
	}
	return adapter.Event{}, false
}

// errorLine is how every failure the CLI prints begins, on stdout and
// stderr alike: a plain line, not JSON, and the process exits. The
// reason that follows is what the phrase table sorts.
const errorLine = "error: failed to run prompt:"

// errorPhrases sorts a failure's reason, printed or recorded in the
// session. Resume sorts first: a
// session id is hex digits, and nothing in it may give a gone session
// another kind. The phrases that name a limit come next, ahead of the auth ones: the CLI prefixes a quota
// message with the provider's error code (`provider.auth_error: 403
// You've reached your 5-hour usage limit…`), and the code must not
// outvote what the message says. Among the limit rows, those that name a
// window, a usage limit or a quota stand before the throttle rows, so a
// text that reaches those names none: a throttle lasts throttleCooldown,
// the others have no known end. provider.rate_limit is a throttle whatever
// else its text says, and stays first.
var errorPhrases = []adapter.ErrorPhrase{
	// A resume that cannot happen: the session --session named is gone
	// (§5.6), and the answer is a fresh run in place, not another
	// resume.
	{Kind: adapter.ErrResumeFailed, Phrase: `" not found`},
	// The account's quota window (§8): the account cools, the job moves.
	// "usage limit" and "5-hour" are from a real capture (kimi 2.1.1);
	// the rest is the vocabulary other limit messages are expected to
	// carry. "provider.rate_limit" is kimi-code's own code
	// (https://github.com/MoonshotAI/kimi-code/blob/main/packages/agent-core-v2/src/features/providerCatalog/catalog/protocol/errors.ts,
	// read 2026-12-16: retryable, action "Retry after the provider rate
	// limit resets."); its underscore keeps "rate limit" from matching.
	{Kind: adapter.ErrLimit, Phrase: rateLimitCode, RetryAfter: throttleCooldown},
	// The provider overloaded
	// (https://github.com/MoonshotAI/kimi-code/blob/main/packages/agent-core-v2/src/features/providerCatalog/catalog/protocol/errors.ts,
	// read 2026-12-16: 'provider.overloaded', action "Retry after the
	// provider recovers from overload."): it asks to wait, so it cools half
	// an hour.
	{Kind: adapter.ErrLimit, Phrase: "provider.overloaded", RetryAfter: overloadCooldown},
	{Kind: adapter.ErrLimit, Phrase: "usage limit"},
	{Kind: adapter.ErrLimit, Phrase: "quota"},
	{Kind: adapter.ErrLimit, Phrase: "5-hour"},
	{Kind: adapter.ErrLimit, Phrase: "reset window"},
	{Kind: adapter.ErrLimit, Phrase: "rate limit", RetryAfter: throttleCooldown},
	// The CLI's login (§8): the agent is broken until a probe passes.
	{Kind: adapter.ErrAuth, Phrase: "authorization grant is invalid"},
	{Kind: adapter.ErrAuth, Phrase: "no credential configured"},
	{Kind: adapter.ErrAuth, Phrase: "unauthorized"},
	// The vendor not answering, retried as infra with no strike.
	// "provider.connection_error" is the code of a failed connection and of
	// a time-out (https://github.com/MoonshotAI/kimi-code/blob/main/packages/agent-core-v2/src/_base/errors/serialize.ts,
	// read 2026-12-16). A 5xx that is no overload is "provider.api_error",
	// printed as "<code>: <message>"
	// (https://github.com/MoonshotAI/kimi-code/blob/main/apps/kimi-code/src/cli/v2/run-v2-print.ts),
	// the message beginning with the status
	// (https://github.com/openai/openai-node/blob/master/src/core/error.ts,
	// read 2026-12-16: `${status} ${msg}`). These stand before the bare
	// status codes, which a request id can hold.
	{Kind: adapter.ErrInfra, Phrase: "provider.connection_error"},
	{Kind: adapter.ErrInfra, Phrase: "provider.api_error: 500"},
	{Kind: adapter.ErrInfra, Phrase: "provider.api_error: 502"},
	{Kind: adapter.ErrInfra, Phrase: "provider.api_error: 503"},
	{Kind: adapter.ErrInfra, Phrase: "provider.api_error: 504"},
	{Kind: adapter.ErrAuth, Phrase: "401", Number: true},
	// Bare status codes: a line that names no limit keeps the kind its
	// other words give it, and the status code outvotes the generic
	// provider-error words below it.
	{Kind: adapter.ErrLimit, Phrase: "429", Number: true, RetryAfter: throttleCooldown},
	{Kind: adapter.ErrLimit, Phrase: "too many requests", RetryAfter: throttleCooldown},
	{Kind: adapter.ErrAuth, Phrase: "auth_error"},
	{Kind: adapter.ErrAuth, Phrase: "invalid api key"},
}

// overloadCooldown is how long an overloaded provider cools the account.
const overloadCooldown = 30 * time.Minute

// rateLimitCode is kimi-code's code for a throttle.
const rateLimitCode = "provider.rate_limit"

// throttleCooldown is how long a throttle cools the account when its text
// names no reset time: a short window, not a quota window, and a
// performer change resolves nothing.
const throttleCooldown = 30 * time.Minute

// now is the clock limitReset reads; tests replace it.
var now = time.Now

// resetInstantRe finds a reset given as an instant, anywhere after the
// word "reset": "resets at 2026-10-15T18:40:00+03:00". The one real
// limit message captured gives no time at all, so this is the shape a
// message that does is expected to take.
var resetInstantRe = regexp.MustCompile(`(?i)reset.*?(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)

// resetClockRe finds a reset given as a wall-clock time in a named zone,
// the claude CLI's convention: "resets 6:40pm (Europe/Moscow)".
var resetClockRe = regexp.MustCompile(`(?i)resets\s+(\d{1,2})(?::(\d{2}))?\s*([ap])m\s*\(([^)]+)\)`)

// limitReset reads the reset time out of a limit message, as an RFC3339
// instant. Best effort: a message that gives no time, or one already
// past at, is "" (unknown) and the default cooling applies. A window
// length like "5-hour" is never a reset.
func limitReset(text string, at time.Time) string {
	if m := resetInstantRe.FindStringSubmatch(text); m != nil {
		t, err := time.Parse(time.RFC3339, m[1])
		if err != nil || !t.After(at) {
			return ""
		}
		return t.Format(time.RFC3339)
	}
	m := resetClockRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	hour, _ := strconv.Atoi(m[1])
	min := 0
	if m[2] != "" {
		min, _ = strconv.Atoi(m[2])
	}
	if hour < 1 || hour > 12 || min > 59 {
		return ""
	}
	hour %= 12
	if strings.EqualFold(m[3], "p") {
		hour += 12
	}
	loc, err := time.LoadLocation(strings.TrimSpace(m[4]))
	if err != nil {
		return ""
	}
	local := at.In(loc)
	t := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, loc)
	if !t.After(at) {
		t = time.Date(local.Year(), local.Month(), local.Day()+1, hour, min, 0, 0, loc)
	}
	return t.Format(time.RFC3339)
}

// errorFromText reads one plain line: a failure line is an error event
// sorted by what its reason names; any other line is not an event.
func errorFromText(text string) (adapter.Event, bool) {
	if !strings.HasPrefix(strings.ToLower(text), errorLine) {
		return adapter.Event{}, false
	}
	if ev, ok := phraseEvent(text, limitUntil); ok {
		return ev, true
	}
	return adapter.Event{Kind: adapter.EvError, ErrorKind: adapter.ErrOther, Text: text}, true
}

// phraseEvent is adapter.PhraseEvent over errorPhrases. The table's rows
// spell the window "5-hour"; a text that spells it another way must not
// be timed by a throttle row either.
func phraseEvent(text string, reset adapter.ResetReader) (adapter.Event, bool) {
	at := now()
	ev, ok := adapter.PhraseEvent(errorPhrases, text, at, reset)
	lower := strings.ToLower(text)
	if ok && fiveHourRe.MatchString(text) && limitUntil(text, at) == "" &&
		!strings.Contains(lower, rateLimitCode) && !strings.Contains(lower, "provider.overloaded") {
		ev.LimitUntil = ""
	}
	return ev, ok
}

// namesWindow reports whether text names a window, a usage limit or a
// quota and is no throttle by its code: a limit with no known end.
func namesWindow(text string) bool {
	lower := strings.ToLower(text)
	if strings.Contains(lower, rateLimitCode) {
		return false
	}
	return fiveHourRe.MatchString(lower) || strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "quota") || strings.Contains(lower, "reset window")
}

// monthlyHold is how far ahead a monthly limit that names no reset is
// held.
const monthlyHold = 8 * 24 * time.Hour

var (
	fiveHourRe = regexp.MustCompile(`(?i)\b5[- ]?hour`)
	// Up to three words may stand between "monthly" and what it limits.
	monthlyRe = regexp.MustCompile(`(?i)\bmonthly\s+(?:[\w-]+\s+){0,3}(?:limit|quota)|\bbilling[- ]cycle`)
)

// limitUntil is a limit message's LimitUntil: the reset it names, else,
// for a monthly limit, monthlyHold ahead. That is a bound and not a
// known reset: the account cools, and a foreman or a role is held, until
// then. A 5-hour limit wins over the words "monthly" and "billing cycle"
// in its advice.
func limitUntil(text string, at time.Time) string {
	if reset := limitReset(text, at); reset != "" {
		return reset
	}
	if fiveHourRe.MatchString(text) || !monthlyRe.MatchString(text) {
		return ""
	}
	return at.Add(monthlyHold).Format(time.RFC3339)
}

// ResultText implements adapter.Adapter: the run's final answer is the
// last assistant message that comes after the final tool call. Text
// from before a later tool call is mid-turn — "let me check…" is not
// the answer — so a tool event retires every message before it, and a
// stream that never spoke after its last tool call, or never spoke at
// all, has no answer.
func (a *Adapter) ResultText(events []adapter.Event) string {
	result := ""
	for _, e := range events {
		switch e.Kind {
		case adapter.EvToolStart, adapter.EvToolEnd:
			result = ""
		case adapter.EvMessage:
			if e.Text != "" {
				result = e.Text
			}
		}
	}
	return result
}
