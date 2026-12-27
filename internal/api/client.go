package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// VersionHeader carries the client's version on every call (§12.3). An
// older engine ignores an unknown header, so a newer runner beside it is
// not refused; the engine reads it on runner calls.
const VersionHeader = "X-Brigada-Version"

// Client is the engine API's client side, the one callers run: the
// runner speaks the runner protocol (§12.3) through it over the Unix
// socket, authenticating with a runner token. The engine's protocol
// answers — ok, lost, gone, cancelled, stale_epoch — come back as
// engine.Answer values, not errors: they are outcomes the caller branches
// on. Errors are the transport and the API's own refusals.
type Client struct {
	http        *http.Client
	token       string
	readProject int64
	// refuseWrites, when set, is the answer to every call that is not a
	// GET; nothing is sent.
	refuseWrites error
	// busyBudget overrides keyedBusyBudget; a test shortens it.
	busyBudget time.Duration
	// defaultBranch, when set, rides every call that can create a project
	// (foreman, settings, import, role instructions, wake budget): the
	// branch a new project records. See WithDefaultBranch.
	defaultBranch string
}

// NewClient builds a client for the engine's Unix socket, bearing the
// given bearer token.
func NewClient(socketPath, token string) *Client {
	return &Client{
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
				DisableKeepAlives: false,
			},
		},
		token: token,
	}
}

// NewClientWithHTTPClient uses a supplied transport, including an in-process
// handler transport. The HTTP client must route http://brigada to the API.
func NewClientWithHTTPClient(client *http.Client, token string) *Client {
	return &Client{http: client, token: token}
}

// CloseIdleConnections closes the client's idle keep-alive connections,
// for a caller that builds a client per use and would otherwise leave
// each one's socket open until the engine's idle timeout.
func (c *Client) CloseIdleConnections() {
	c.http.CloseIdleConnections()
}

// WithDefaultBranch returns a copy of the client whose project-creating
// calls send branch as the default branch a new project records; the
// engine ignores it for a project that exists. Empty sends none.
func (c *Client) WithDefaultBranch(branch string) *Client {
	cp := *c
	cp.defaultBranch = branch
	return &cp
}

// ProjectReader returns a copy of the client whose reads — status,
// history, stats — name one project, for a caller whose token is not
// scoped to it (the coordinator's client token).
func (c *Client) ProjectReader(project int64) *Client {
	cp := *c
	cp.readProject = project
	return &cp
}

// RefuseWrites returns a copy of the client that answers every call whose
// method is not GET with err and sends nothing: the job guard's client
// (§5.8).
func (c *Client) RefuseWrites(err error) *Client {
	cp := *c
	cp.refuseWrites = err
	return &cp
}

// refused is the refusal of one call by its method, nil when it may go.
func (c *Client) refused(method string) error {
	if method == http.MethodGet {
		return nil
	}
	return c.refuseWrites
}

// Agent is one advertised agent as the client sends it (§5.1): an
// (adapter, harness, model) combination with its family, account label
// and the classes it can take. The account labels the login whose quota
// the agent spends (§8: quota cooling covers the whole account); the
// runner's default is the harness name.
type Agent struct {
	Adapter string   `json:"adapter"`
	Harness string   `json:"harness"`
	Model   string   `json:"model"`
	Family  string   `json:"family"`
	Account string   `json:"account"`
	Classes []string `json:"classes"`
	// QuotaScope is the quota pool the agent cools with (§8): empty for an
	// older runner that does not advertise one, which the engine treats as
	// the account.
	QuotaScope string `json:"quota_scope,omitempty"`
	// Effort is the agent's reasoning-effort level; empty when unset.
	Effort string `json:"effort,omitempty"`
	// Tools is a claude worker's tool scope (§5.2), "+"-joined or
	// "none"; empty for a harness brigada does not scope.
	Tools string `json:"tools,omitempty"`
	// Permission is the agent's resolved permission= value (§5.2): the mode
	// its job grants hand the harness. Empty for a harness with none to set.
	Permission string `json:"permission,omitempty"`
}

// CapabilityRetro is the capability a runner advertises at register when
// it does a retro's runner work (§14.3).
const CapabilityRetro = engine.CapabilityRetro

// CapabilityRelease is the capability a runner advertises at register when
// it runs release jobs (§7.1).
const CapabilityRelease = engine.CapabilityRelease

// processStart is when this process began: Register reports it, so the
// engine can tell a restarted runner from a re-poll of the same process.
var processStart = time.Now()

// Register registers the runner under its token's name with its
// advertised agents (§5.1, §12.3) and its own cap on parallel jobs
// (§8.1); maxParallel 0 means the runner advertised none. capabilities
// are what it can do beyond running agents (§12.3): CapabilityRetro for
// a runner that does a retro's runner work (§14.3), CapabilityRelease for
// one that runs release jobs (§7.1). A re-register
// replaces the runner's set and its capabilities.
func (c *Client) Register(ctx context.Context, agents []Agent, maxParallel int, capabilities ...string) error {
	body := advertiseRequest{MaxParallel: maxParallel, StartedAt: processStart.UTC().Format(time.RFC3339Nano), Agents: make([]agentAdvert, len(agents)), Capabilities: capabilities}
	for i, a := range agents {
		body.Agents[i] = agentAdvert{
			Adapter: a.Adapter, Harness: a.Harness, Model: a.Model,
			Family: a.Family, Account: a.Account, Classes: a.Classes,
			Effort: a.Effort, Tools: a.Tools, Permission: a.Permission,
			QuotaScope: a.QuotaScope,
		}
	}
	var out struct {
		RunnerID int64 `json:"runner_id"`
	}
	return c.call(ctx, http.MethodPost, "/v1/runner/register", body, &out)
}

// Draining tells the engine the runner has a restart drain pending: it
// takes no new lease and exits once its running jobs finish, so the
// status can say the runner is restarting (§5.1).
func (c *Client) Draining(ctx context.Context) error {
	return c.call(ctx, http.MethodPost, "/v1/runner/draining", struct{}{}, nil)
}

// Lease long-polls for a job the runner may take (§12.3): one whose
// harness constraint it satisfies — every harness in harnesses is
// offered — and whose labels it covers. nil comes back when the wait
// runs out with nothing to do.
func (c *Client) Lease(ctx context.Context, wait time.Duration, harnesses, labels []string) (*JobGrant, error) {
	body := advertiseRequest{
		WaitSeconds: wait.Seconds(),
		Harnesses:   harnesses,
		Labels:      labels,
	}
	var out struct {
		Job *jobGrant `json:"job"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/runner/lease", body, &out); err != nil {
		return nil, err
	}
	if out.Job == nil {
		return nil, nil
	}
	g := JobGrant(*out.Job)
	return &g, nil
}

// Heartbeat reports the runner is still on the job, carrying the
// worker's progress (§5.6).
func (c *Client) Heartbeat(ctx context.Context, jobID int64, leaseID string, prog Progress) (engine.Answer, time.Time, error) {
	req := heartbeatRequest{
		jobLeaseRequest: jobLeaseRequest{JobID: jobID, LeaseID: leaseID},
		Events:          prog.Events,
		Loop:            prog.Loop,
		LoopCall:        prog.LoopCall,
	}
	if !prog.LastProgressAt.IsZero() {
		req.LastProgressAt = prog.LastProgressAt.UTC().Format(time.RFC3339Nano)
	}
	if !prog.LastActivityAt.IsZero() {
		req.LastActivityAt = prog.LastActivityAt.UTC().Format(time.RFC3339Nano)
	}
	var out struct {
		Answer    string     `json:"answer"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/runner/heartbeat", req, &out); err != nil {
		return "", time.Time{}, err
	}
	var expires time.Time
	if out.ExpiresAt != nil {
		expires = *out.ExpiresAt
	}
	return engine.Answer(out.Answer), expires, nil
}

// Completion is a run's outcome as the client delivers it (§5.4, §5.5):
// exactly one of Result or Error, the check result when the runner ran
// the task's check, and the harness session the run ended on. Outcome,
// when set to stalled or time_cap, names a run the runner stopped
// itself (§5.6); held or not ready are the land_ready gate's answers
// (issue #87), a land job's alone. Either way it rides with the Result.
// Artifacts are not the completion's to name: the runner uploads them
// through UploadArtifact (§9), which stores them itself.
type Completion struct {
	Usage       *adapter.Usage
	WallSeconds *float64
	Result      string
	Error       string
	CheckResult string
	// CheckRecord is the digest of the check command and setup a passing
	// check ran (§7.1), set beside CheckResult.
	CheckRecord string
	SessionID   string
	Outcome     string
	// PushStarted and PushClear belong to a release's push phase: whether
	// git push started, and whether it gave the clear answer of an accepted
	// push or a refusal whose remote fetch succeeded.
	PushStarted bool
	PushClear   bool
	// ErrorKind sorts an Error: the adapter's kind for a CLI failure
	// ("limit", "auth"…), empty when the failure was none the CLI named.
	// LimitUntil is the reset time of a "limit" (RFC3339, best-effort):
	// empty means unknown. LimitModel is the model line its phrase named.
	ErrorKind  string
	LimitUntil string
	LimitModel string
	// PromptSize and PromptLimit ride with the error kind prompt_too_big
	// (§5.2), in bytes: the longest argument of the command, its closing
	// zero byte included, and the most the runner's system takes for one;
	// or, with no PromptLimit, the arguments and environment together. 0
	// on every other completion.
	PromptSize  int64
	PromptLimit int64
	// Branch and its size against the task's base (files changed, lines
	// added and removed) ride with the error kind check_env (§5.5): the
	// branch the runner published before the check that could not run.
	// Empty on every other completion, whose branch its Result names.
	Branch       string
	FilesChanged int64
	LinesAdded   int64
	LinesRemoved int64
	// StaleDropped names the target whose stale waiting ref a land job
	// deleted.
	StaleDropped string
}

// Complete delivers the run's outcome (§12.3).
func (c *Client) Complete(ctx context.Context, jobID int64, leaseID string, comp Completion) (engine.Answer, error) {
	req := completeRequest{
		jobLeaseRequest: jobLeaseRequest{JobID: jobID, LeaseID: leaseID},
		Usage:           comp.Usage,
		WallSeconds:     comp.WallSeconds,
		Result:          comp.Result,
		Error:           comp.Error,
		CheckResult:     comp.CheckResult,
		CheckRecord:     comp.CheckRecord,
		SessionID:       comp.SessionID,
		Outcome:         comp.Outcome,
		PushStarted:     comp.PushStarted,
		PushClear:       comp.PushClear,
		ErrorKind:       comp.ErrorKind,
		LimitUntil:      comp.LimitUntil,
		LimitModel:      comp.LimitModel,
		PromptSize:      comp.PromptSize,
		PromptLimit:     comp.PromptLimit,
		Branch:          comp.Branch,
		FilesChanged:    comp.FilesChanged,
		LinesAdded:      comp.LinesAdded,
		LinesRemoved:    comp.LinesRemoved,
		StaleDropped:    comp.StaleDropped,
	}
	return c.answer(ctx, "/v1/runner/complete", req)
}

// Release gives a job back (§12.3): queued again for the next runner,
// with the reason kept.
func (c *Client) Release(ctx context.Context, jobID int64, leaseID, reason string) (engine.Answer, error) {
	req := releaseRequest{
		jobLeaseRequest: jobLeaseRequest{JobID: jobID, LeaseID: leaseID},
		Reason:          reason,
	}
	return c.answer(ctx, "/v1/runner/release", req)
}

// ReleaseCut gives back a job the runner's own shutdown cut (§5.1):
// queued again at once, with no exclusion window, so the runner that
// starts next takes it without waiting for the lease to lapse.
func (c *Client) ReleaseCut(ctx context.Context, jobID int64, leaseID, reason string) (engine.Answer, error) {
	req := releaseRequest{
		jobLeaseRequest: jobLeaseRequest{JobID: jobID, LeaseID: leaseID},
		Reason:          reason,
		Cut:             true,
	}
	return c.answer(ctx, "/v1/runner/release", req)
}

// LandProgress reports a batch land job's per-member progress (§7.1):
// each entry one member's settled outcome or pre-push intent, encoded as
// the completion's member records are.
func (c *Client) LandProgress(ctx context.Context, jobID int64, leaseID string, members []json.RawMessage) (engine.Answer, error) {
	return c.answer(ctx, "/v1/runner/land-progress", landProgressRequest{
		jobLeaseRequest: jobLeaseRequest{JobID: jobID, LeaseID: leaseID},
		Members:         members,
	})
}

// RecordLanded reports landings detected from the project's default
// branch (§7.1): each entry is one candidate commit carrying a task's
// Brigada-Task trailer, newest first per task, with the trailer's branch
// and head. The engine records the ones that belong to repoURL's
// project, match the task's own recorded branch and approved head, and
// have no landing yet.
func (c *Client) RecordLanded(ctx context.Context, repoURL, branch string, landed []engine.LandedCommit) error {
	body := struct {
		RepoURL string                `json:"repo_url"`
		Branch  string                `json:"branch"`
		Landed  []engine.LandedCommit `json:"landed"`
	}{repoURL, branch, landed}
	return c.call(ctx, http.MethodPost, "/v1/landed", body, nil)
}

// RecordSync reports sync merges detected from the project's landing
// branch's Brigada-Sync trailer (§7.1): each entry is one commit
// carrying a Brigada-Sync trailer, newest first, with the trailer's
// default branch and head. The engine clears a waiting merge whose
// recorded commit and trailer match.
func (c *Client) RecordSync(ctx context.Context, repoURL, branch string, sync []engine.SyncCommit) error {
	body := struct {
		RepoURL string              `json:"repo_url"`
		Branch  string              `json:"branch"`
		Sync    []engine.SyncCommit `json:"sync"`
	}{repoURL, branch, sync}
	return c.call(ctx, http.MethodPost, "/v1/synced", body, nil)
}

// DueProbes lists the runner's due broken-agent probes (§8 "Health"):
// the failure-broken agents whose next probe is due, for the runner to
// probe and report.
func (c *Client) DueProbes(ctx context.Context) ([]engine.Probe, error) {
	var out struct {
		Probes []engine.Probe `json:"probes"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/runner/probes", struct{}{}, &out); err != nil {
		return nil, err
	}
	return out.Probes, nil
}

// ReportProbe delivers one probe's result (§8 "Health"): ok is whether
// the agent's CLI answered.
func (c *Client) ReportProbe(ctx context.Context, agentID int64, ok bool) error {
	req := struct {
		AgentID int64 `json:"agent_id"`
		OK      bool  `json:"ok"`
	}{agentID, ok}
	return c.call(ctx, http.MethodPost, "/v1/runner/probes/report", req, nil)
}

// UploadArtifact uploads one artifact blob of a run the caller holds
// (§9, §12.3): the session's transcript or the check's log, keyed by
// job and lease and fenced like a complete. The engine caps the blob
// and stores it content-addressed; the same content for the same job
// and kind answers already with the first row's id.
func (c *Client) UploadArtifact(ctx context.Context, jobID int64, leaseID, kind string, data []byte) (engine.Answer, int64, error) {
	req := artifactUploadRequest{
		jobLeaseRequest: jobLeaseRequest{JobID: jobID, LeaseID: leaseID},
		Kind:            kind,
		Content:         base64.StdEncoding.EncodeToString(data),
	}
	var out struct {
		Answer     string `json:"answer"`
		ArtifactID int64  `json:"artifact_id"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/runner/artifacts", req, &out); err != nil {
		return "", 0, err
	}
	return engine.Answer(out.Answer), out.ArtifactID, nil
}

// HistoryQuery is one page of the timeline as the client asks for it
// (§9): the filters, the cursor the previous page ended on, and the
// page size. Last asks for the newest page instead of the next one; it
// cannot be combined with Since.
type HistoryQuery struct {
	ProjectID int64
	TaskID    int64
	JobID     int64
	PlanID    int64
	Since     string
	Limit     int
	Last      bool
}

// History reads one page of the timeline (§9): events and messages
// merged, oldest first. With Last it is the newest page.
func (c *Client) History(ctx context.Context, q HistoryQuery) (history.Page, error) {
	if q.ProjectID == 0 {
		q.ProjectID = c.readProject
	}
	vals := make(url.Values)
	add := func(name string, n int64) {
		if n != 0 {
			vals.Set(name, strconv.FormatInt(n, 10))
		}
	}
	add("project", q.ProjectID)
	add("task", q.TaskID)
	add("job", q.JobID)
	add("plan", q.PlanID)
	if q.Since != "" {
		vals.Set("since", q.Since)
	}
	if q.Limit > 0 {
		vals.Set("limit", strconv.Itoa(q.Limit))
	}
	if q.Last {
		vals.Set("last", "1")
	}
	var page history.Page
	path := "/v1/history"
	if enc := vals.Encode(); enc != "" {
		path += "?" + enc
	}
	if err := c.call(ctx, http.MethodGet, path, nil, &page); err != nil {
		return history.Page{}, err
	}
	return page, nil
}

// Artifact fetches one artifact's blob (§9): the transcript or check
// log a run left behind.
func (c *Client) Artifact(ctx context.Context, id int64) ([]byte, error) {
	return c.raw(ctx, http.MethodGet, "/v1/artifacts/"+strconv.FormatInt(id, 10))
}

// Progress is what a heartbeat carries besides its hold (§5.6).
type Progress struct {
	LastProgressAt time.Time
	LastActivityAt time.Time
	Events         []string
	// Loop reports the worker repeating the same tool call (§5.6);
	// LoopCall names the call. The signal rides every beat once it
	// trips; nothing is stopped for it.
	Loop     bool
	LoopCall string
}

// StatusError is the API refusing a call: the transport worked, the
// engine answered, and the answer was no. Callers branch on Status —
// a 4xx is the caller's own mistake and will not heal with retries,
// while anything else (the store behind the engine, a socket that
// vanished mid-request) may.
type StatusError struct {
	Method  string
	Path    string
	Status  int
	APICode string // the API's own error code, e.g. unknown_runner
	Message string
	// Body is the refusal's raw body, kept for the callers that read a
	// structured refusal the plain message cannot carry — the attach's
	// busy answer names the turn or hold that made it busy.
	Body []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: %d %s: %s", e.Method, e.Path, e.Status, e.APICode, e.Message)
}

// IsClientError reports whether the refusal is the caller's: a 4xx
// names a mistake in the call itself, permanent until the caller
// changes, so retrying it is noise.
func (e *StatusError) IsClientError() bool {
	return e.Status >= 400 && e.Status < 500
}

// JobGrant is a lease grant as the runner receives it: the job to run,
// the lease to speak about it, and the task's workspace fields.
type JobGrant jobGrant

// call performs one POST with the client's token, decoding a 200 into
// out and turning every other status into an error that names the API's
// own message.
func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	return c.callKeyed(ctx, method, path, "", body, out)
}

// callKeyed is call with one extra request header: the idempotency key
// a mutating call rides (§12.1), minted by whoever knows what makes the
// call one logical call — the bridge, for a tool call — and never the
// model. A keyed call answered 503 is repeated with the same key, which
// the key makes safe, for up to keyedBusyBudget and never past ctx.
func (c *Client) callKeyed(ctx context.Context, method, path, idemKey string, body, out any) error {
	var encoded []byte
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			return fmt.Errorf("%s %s: encode body: %w", method, path, err)
		}
	}
	budget := c.busyBudget
	if budget == 0 {
		budget = keyedBusyBudget
	}
	deadline := time.Now().Add(budget)
	backoff := keyedFirstBackoff
	for {
		retryAfter, err := c.send(ctx, method, path, idemKey, encoded, out)
		var se *StatusError
		if idemKey == "" || !errors.As(err, &se) || se.Status != http.StatusServiceUnavailable {
			return err
		}
		wait := retryAfter
		if wait <= 0 {
			wait = backoff
			backoff = min(2*backoff, keyedMaxWait)
		}
		wait = min(wait, keyedMaxWait)
		if time.Until(deadline) <= wait {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// keyedBusyBudget is how long a keyed call keeps repeating a 503;
// keyedFirstBackoff is where the doubling wait starts when the answer
// names none, and keyedMaxWait caps every wait, a Retry-After's too.
const (
	keyedBusyBudget   = 5 * time.Minute
	keyedFirstBackoff = 250 * time.Millisecond
	keyedMaxWait      = 30 * time.Second
)

// send is one attempt of callKeyed; it also returns the answer's
// Retry-After, zero when there is none in seconds.
func (c *Client) send(ctx context.Context, method, path, idemKey string, encoded []byte, out any) (time.Duration, error) {
	if err := c.refused(method); err != nil {
		return 0, err
	}
	var rd io.Reader
	if encoded != nil {
		rd = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://brigada"+path, rd)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(VersionHeader, version.String())
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("%s %s: read response: %w", method, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		var eb struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		json.Unmarshal(data, &eb) // the shape is best-effort for the message
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return time.Duration(seconds) * time.Second, &StatusError{
			Method: method, Path: path,
			Status: resp.StatusCode, APICode: eb.Code, Message: eb.Error, Body: data,
		}
	}
	if out == nil {
		return 0, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return 0, fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return 0, nil
}

// answer performs one POST whose body carries an engine answer word.
func (c *Client) answer(ctx context.Context, path string, body any) (engine.Answer, error) {
	var out struct {
		Answer string `json:"answer"`
	}
	if err := c.call(ctx, http.MethodPost, path, body, &out); err != nil {
		return "", err
	}
	return engine.Answer(out.Answer), nil
}

// raw performs one call whose answer is bytes, not JSON — an artifact
// blob streams through exactly as it lies (§9) — with the transport and
// refusal handling of call.
func (c *Client) raw(ctx context.Context, method, path string) ([]byte, error) {
	if err := c.refused(method); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://brigada"+path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(VersionHeader, version.String())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: read response: %w", method, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		var eb struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		json.Unmarshal(data, &eb) // the shape is best-effort for the message
		return nil, &StatusError{
			Method: method, Path: path,
			Status: resp.StatusCode, APICode: eb.Code, Message: eb.Error, Body: data,
		}
	}
	return data, nil
}
