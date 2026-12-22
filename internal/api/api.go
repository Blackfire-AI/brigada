package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/store"
)

// Server is the engine's HTTP API (design §12.1, §12.3): JSON over a
// Unix socket (Listen). A remote TLS listener is backlog.
// Clients, the foreman's MCP tools and runners reach the engine only
// through here, authenticating with bearer tokens in the roles of
// client, foreman (scoped to one project), runner and admin.
type Server struct {
	eng       *engine.Engine
	st        *store.Store
	log       *slog.Logger
	tokens    []token
	idemLocks keyLocks
	// idemBusy overrides idemBusyBudget; a test shortens it.
	idemBusy time.Duration
	inFlight atomic.Int64
	// patterns are the mux patterns Handler registered, in order.
	patterns []string
}

// New builds the API server: it loads the token file — refusing one
// looser than mode 0600 — and re-syncs the sha256 hashes into the
// store's tokens table (§6.4: the secrets stay in the file, the store
// keeps only hashes). The store is also where idempotency responses
// live (§12.1).
func New(ctx context.Context, st *store.Store, eng *engine.Engine, log *slog.Logger, tokenFile string) (*Server, error) {
	tokens, err := loadTokenFile(tokenFile)
	if err != nil {
		return nil, err
	}
	if err := syncTokens(ctx, st, tokens); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	return &Server{eng: eng, st: st, log: log, tokens: tokens}, nil
}

// Handler returns the API's routes behind authentication, so the same
// mux is served on a Unix socket (Listen).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Every pattern is recorded as it is registered, so the authority
	// table's test can tell a route with no entry (authority.go).
	s.patterns = s.patterns[:0]
	handle := func(pattern string, h http.HandlerFunc) {
		s.patterns = append(s.patterns, pattern)
		mux.HandleFunc(pattern, h)
	}
	handle("/v1/health", s.handleHealth)
	handle("/v1/status", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleStatus))
	// Who the caller is (§12.1): every token the API knows but a
	// runner's; the MCP bridge reads it to tell the identities apart.
	handle("/v1/whoami", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleWhoami))
	handle("/v1/stats", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleStats))
	// The retros group (§12.1, §14.5): read-only, behind `brigada retro`.
	handle("/v1/retros", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleRetroList))
	handle("/v1/retros/{id}", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleRetroGet))
	handle("/v1/agents/reset", s.authed([]string{roleClient, roleAdmin}, s.handleAgentReset))
	// A release of the land target to the default branch (§7.1): the
	// client or admin token asks as the user.
	handle("/v1/releases", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleReleaseRequest)))
	// The user's decision on a held release (§7.1): client and admin only,
	// never the foreman.
	handle("/v1/releases/{id}/approve", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleReleaseDecision(true))))
	handle("/v1/releases/{id}/reject", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleReleaseDecision(false))))
	handle("/v1/capacity", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.handleCapacity))
	handle("/v1/runner/register", s.authed([]string{roleRunner}, s.handleRegister))
	handle("/v1/runner/lease", s.authed([]string{roleRunner}, s.withRunner(s.handleLease)))
	handle("/v1/runner/heartbeat", s.authed([]string{roleRunner}, s.withRunner(s.handleHeartbeat)))
	handle("/v1/runner/complete", s.authed([]string{roleRunner}, s.withRunner(s.handleComplete)))
	handle("/v1/runner/release", s.authed([]string{roleRunner}, s.withRunner(s.handleRelease)))
	handle("/v1/runner/land-progress", s.authed([]string{roleRunner}, s.withRunner(s.handleLandProgress)))
	handle("/v1/runner/draining", s.authed([]string{roleRunner}, s.withRunner(s.handleDraining)))
	handle("/v1/runner/artifacts", s.authed([]string{roleRunner}, s.withRunner(s.handleArtifactUpload)))
	handle("/v1/runner/probes", s.authed([]string{roleRunner}, s.withRunner(s.handleProbes)))
	handle("/v1/runner/probes/report", s.authed([]string{roleRunner}, s.withRunner(s.handleProbeReport)))
	// Landings detected from the default branch's trailers (§7.1): the
	// runner's headless foreman turn and the client's attach both refresh
	// the checkout and report here, so the runner and client roles share
	// it; the foreman has no shell to read the branch with, so its role
	// is not among them.
	handle("/v1/landed", s.authed([]string{roleRunner, roleClient, roleAdmin}, s.handleLanded))
	handle("/v1/synced", s.authed([]string{roleRunner, roleClient, roleAdmin}, s.handleSync))
	handle("/v1/history", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleHistory))
	// The foreman's issue read (§12.1 issues, §12.2): GET alone, the
	// foreman role alone — the repository comes from the token's own
	// project, never from the call.
	handle("/v1/issues/{number}", s.authed([]string{roleForeman}, s.handleIssueGet))
	handle("/v1/artifacts/{id}", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleArtifactGet))
	handle("/v1/jobs", s.authed([]string{roleAdmin}, s.idempotent(s.handleSubmit)))
	handle("/v1/tasks", s.authed([]string{roleAdmin}, s.idempotent(s.handleTaskSubmit)))
	handle("/v1/tasks/{id}", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.handleTaskGet))
	handle("/v1/tasks/{id}/land", s.authed([]string{roleClient, roleAdmin}, s.handleTaskLand))
	// The user's decision on a land-gate hold, and on the push gate
	// (§6.3): client and admin tokens only — the foreman has no tool to
	// pass either gate, and no MCP set offers one.
	handle("/v1/tasks/{id}/land/approve", s.authed([]string{roleClient, roleAdmin}, s.handleTaskLandDecision(true)))
	handle("/v1/tasks/{id}/land/reject", s.authed([]string{roleClient, roleAdmin}, s.handleTaskLandDecision(false)))
	handle("/v1/push/approve", s.authed([]string{roleClient, roleAdmin}, s.handlePushApprove))
	// The dispatch group (§8.3, §12.1): pause and resume, scoped to the
	// engine or to one project by its repo URL. Client and admin only,
	// as plan approval is: a foreman credential cannot call them.
	handle("/v1/pause", s.authed([]string{roleClient, roleAdmin}, s.handlePause))
	handle("/v1/resume", s.authed([]string{roleClient, roleAdmin}, s.handleResume))
	// Foreman mutations: a headless turn's lease token or an attached
	// chat's hold token, scoped to its project, needs nothing more.
	handle("/v1/tasks/{id}/answer", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskAnswer)))
	handle("/v1/tasks/{id}/restart", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskRestart)))
	handle("/v1/tasks/{id}/land-retry", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskLandRetry)))
	handle("/v1/tasks/{id}/commit-message", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskCommitMessage)))
	handle("/v1/tasks/{id}/wait", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskWait)))
	handle("/v1/tasks/retire", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskRetire)))
	handle("/v1/plans", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handlePlanCreate)))
	handle("/v1/plans/{id}/amend", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handlePlanAmend)))
	handle("/v1/plans/{id}/accept", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handlePlanAccept)))
	handle("/v1/foreman/ask-user", s.authed([]string{roleForeman}, s.idempotent(s.handleAskUser)))
	// The foreman's retro_decline (§12.2, §14.1): the answer to its own
	// project's open offer, so the foreman token alone.
	handle("/v1/foreman/retro-decline", s.authed([]string{roleForeman}, s.idempotent(s.handleRetroDecline)))
	// The foreman's retro_mark (§12.2, §14.1): a mark on a task of its
	// own project, so the foreman token alone.
	handle("/v1/foreman/retro-mark", s.authed([]string{roleForeman}, s.idempotent(s.handleRetroMark)))
	// The user's yes or no on a plan over the approval limit (§6.3): no
	// foreman role, the foreman never confirms its own plans.
	handle("/v1/plans/{id}/approve", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handlePlanDecision(true))))
	handle("/v1/plans/{id}/reject", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handlePlanDecision(false))))
	// The attach hold (§4.2 item 1): the client or admin takes the
	// foreman for an attached chat, heartbeats and releases it; the
	// foreman role long-polls the project's events.
	handle("/v1/foreman/attach", s.authed([]string{roleClient, roleAdmin}, s.handleForemanAttach))
	handle("/v1/foreman/heartbeat", s.authed([]string{roleClient, roleAdmin}, s.handleForemanHeartbeat))
	handle("/v1/foreman/release", s.authed([]string{roleClient, roleAdmin}, s.handleForemanRelease))
	handle("/v1/foreman/messages", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleForemanAsk)))
	handle("/v1/reviews", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleReview)))
	handle("/v1/events", s.authed([]string{roleForeman}, s.handleForemanEvents))
	handle("/v1/jobs/{id}", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleJobGet))
	handle("/v1/jobs/{id}/cancel", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.idempotent(s.handleJobCancel)))
	handle("/v1/admin/fence-epoch", s.authed([]string{roleAdmin}, s.idempotent(s.handleFenceEpoch)))
	// The foreman's harness and model (§4.1): PUT chooses them, GET reads
	// them back; the role sets differ per method, so the handler checks.
	handle("/v1/projects/archive", s.authed([]string{roleClient, roleAdmin}, s.handleProjectArchive))
	handle("/v1/projects/foreman", s.authed(nil, s.handleProjectForeman))
	handle("/v1/projects", s.authed([]string{roleClient, roleAdmin}, s.handleProjectList))
	// The correction of a recorded default branch (§7.1): client and admin
	// tokens only, for it moves where approved work lands.
	handle("/v1/projects/default-branch", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleDefaultBranchCorrect)))
	// The project's editable settings (§6.3): PUT sets, GET reads.
	handle("/v1/projects/settings", s.authed(nil, s.handleProjectSettings))
	// The foreman wake budget (§4.3): GET reads it, PUT sets it and
	// re-evaluates the waiting wake.
	handle("/v1/budget", s.authed(nil, s.handleBudget))
	// Explicit import of the repo's .brigada/project.yaml (§13.1): the
	// client sends the file's content.
	handle("/v1/projects/import", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleProjectImport)))
	// A local override of one role's instruction text (§5.9): the client
	// read the text; the engine never reads a path.
	handle("/v1/projects/role-instructions", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleRoleInstructionsSet)))
	// The mux's own 404 is plain text; the API speaks JSON everywhere.
	handle("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, codeNotFound, "no such endpoint")
	})
	return s.counting(mux)
}

// counting tracks the requests currently being served, so the engine's
// idle rule (§13) can tell a quiet moment from a connected long-poll: a
// runner waiting on a lease holds a request open, and an engine with a
// listener occupied has work to do.
func (s *Server) counting(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.inFlight.Add(1)
		defer s.inFlight.Add(-1)
		h.ServeHTTP(w, r)
	})
}

// InFlight is the number of requests the API is serving right now —
// §13's "connected long-polls" as a number.
func (s *Server) InFlight() int {
	return int(s.inFlight.Load())
}

// handleHealth is the one endpoint without authentication (§12.1): a
// probe for "is the engine up", not a source of state.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
	}{true})
}

// handleSubmit is the admin submit, the debug path until the foreman's
// tools exist (§12.1). The engine's answers — created, pending, capped —
// ride in the response body, not the status code.
func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request, _ identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req submitRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := req.params()
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	res, err := s.eng.Submit(r.Context(), *p)
	if errors.Is(err, engine.ErrSlotHeld) {
		// A foreman turn only starts from a free slot (§4.6).
		writeError(w, http.StatusConflict, codeHoldBusy, err.Error())
		return
	}
	if err != nil {
		// Submit's errors are caller mistakes (an empty key, a kind that
		// needs no task, an unknown project or task), so they surface as
		// the client's, not the engine's.
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, submitResponse{
		Answer: string(res.Answer),
		JobID:  res.JobID,
		Run:    res.Run,
	})
}

// submitResponse is the submit's answer in the API's shape: the engine's
// answer word, the job to wait on and the key's run number.
type submitResponse struct {
	Answer string `json:"answer"`
	JobID  int64  `json:"job_id"`
	Run    int    `json:"run"`
}

// handleJobGet reads one job (§12.1). A foreman token may read only its
// own project's jobs (§12.1: foreman is scoped to its project).
func (s *Server) handleJobGet(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	jobID, ok := parseJobID(w, r)
	if !ok {
		return
	}
	job, err := s.eng.Job(r.Context(), jobID)
	if err != nil {
		s.writeInternal(w, r, "read job", err)
		return
	}
	if job == nil {
		writeError(w, http.StatusNotFound, codeNotFound, "no such job")
		return
	}
	if !id.mayTouchProject(job.ProjectID) {
		writeError(w, http.StatusForbidden, codeForbidden,
			"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// handleJobCancel stops a live job (§12.1). The engine's answers — ok,
// already, gone — ride in the response body; a foreman token may cancel
// only its own project's jobs.
func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	jobID, ok := parseJobID(w, r)
	if !ok {
		return
	}
	// The scope check needs the job's project, so a foreman token
	// cancelling a missing job hears not-found, not a scope error.
	job, err := s.eng.Job(r.Context(), jobID)
	if err != nil {
		s.writeInternal(w, r, "read job", err)
		return
	}
	if job == nil {
		writeError(w, http.StatusNotFound, codeNotFound, "no such job")
		return
	}
	if !id.mayTouchProject(job.ProjectID) {
		writeError(w, http.StatusForbidden, codeForbidden,
			"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
		return
	}
	ans, err := s.eng.Cancel(r.Context(), jobID)
	if err != nil {
		s.writeInternal(w, r, "cancel job", err)
		return
	}
	writeJSON(w, http.StatusOK, answerBody{Answer: string(ans)})
}

// handleFenceEpoch bumps the store-wide fence epoch (§6.4), for
// recover: leases from the older epoch are refused from here on.
func (s *Server) handleFenceEpoch(w http.ResponseWriter, r *http.Request, _ identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	epoch, err := s.eng.BumpFenceEpoch(r.Context())
	if err != nil {
		s.writeInternal(w, r, "bump fence epoch", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Epoch int `json:"epoch"`
	}{epoch})
}

// parseJobID reads the {id} path value as a job id.
func parseJobID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	jobID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "job id must be an integer")
		return 0, false
	}
	return jobID, true
}

// pollInterval is how often a long-polling lease re-asks the engine.
const pollInterval = 200 * time.Millisecond

// maxLeaseWait caps the client-given lease wait (§12.3).
const maxLeaseWait = 30 * time.Second
