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
	inFlight  atomic.Int64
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
	mux.HandleFunc("/v1/health", s.handleHealth)
	mux.HandleFunc("/v1/status", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleStatus))
	mux.HandleFunc("/v1/stats", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleStats))
	// The retros group (§12.1, §14.5): read-only, behind `brigada retro`.
	mux.HandleFunc("/v1/retros", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleRetroList))
	mux.HandleFunc("/v1/retros/{id}", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleRetroGet))
	mux.HandleFunc("/v1/agents/reset", s.authed([]string{roleClient, roleAdmin}, s.handleAgentReset))
	mux.HandleFunc("/v1/capacity", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.handleCapacity))
	mux.HandleFunc("/v1/runner/register", s.authed([]string{roleRunner}, s.handleRegister))
	mux.HandleFunc("/v1/runner/lease", s.authed([]string{roleRunner}, s.withRunner(s.handleLease)))
	mux.HandleFunc("/v1/runner/heartbeat", s.authed([]string{roleRunner}, s.withRunner(s.handleHeartbeat)))
	mux.HandleFunc("/v1/runner/complete", s.authed([]string{roleRunner}, s.withRunner(s.handleComplete)))
	mux.HandleFunc("/v1/runner/release", s.authed([]string{roleRunner}, s.withRunner(s.handleRelease)))
	mux.HandleFunc("/v1/runner/land-progress", s.authed([]string{roleRunner}, s.withRunner(s.handleLandProgress)))
	mux.HandleFunc("/v1/runner/draining", s.authed([]string{roleRunner}, s.withRunner(s.handleDraining)))
	mux.HandleFunc("/v1/runner/artifacts", s.authed([]string{roleRunner}, s.withRunner(s.handleArtifactUpload)))
	mux.HandleFunc("/v1/runner/probes", s.authed([]string{roleRunner}, s.withRunner(s.handleProbes)))
	mux.HandleFunc("/v1/runner/probes/report", s.authed([]string{roleRunner}, s.withRunner(s.handleProbeReport)))
	// Landings detected from the default branch's trailers (§7.1): the
	// runner's headless foreman turn and the client's attach both refresh
	// the checkout and report here, so the runner and client roles share
	// it; the foreman has no shell to read the branch with, so its role
	// is not among them.
	mux.HandleFunc("/v1/landed", s.authed([]string{roleRunner, roleClient, roleAdmin}, s.handleLanded))
	mux.HandleFunc("/v1/synced", s.authed([]string{roleRunner, roleClient, roleAdmin}, s.handleSync))
	mux.HandleFunc("/v1/history", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleHistory))
	// The foreman's issue read (§12.1 issues, §12.2): GET alone, the
	// foreman role alone — the repository comes from the token's own
	// project, never from the call.
	mux.HandleFunc("/v1/issues/{number}", s.authed([]string{roleForeman}, s.handleIssueGet))
	mux.HandleFunc("/v1/artifacts/{id}", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleArtifactGet))
	mux.HandleFunc("/v1/jobs", s.authed([]string{roleAdmin}, s.idempotent(s.handleSubmit)))
	mux.HandleFunc("/v1/tasks", s.authed([]string{roleAdmin}, s.idempotent(s.handleTaskSubmit)))
	mux.HandleFunc("/v1/tasks/{id}", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.handleTaskGet))
	mux.HandleFunc("/v1/tasks/{id}/land", s.authed([]string{roleClient, roleAdmin}, s.handleTaskLand))
	// The user's decision on a land-gate hold, and on the push gate
	// (§6.3): client and admin tokens only — the foreman has no tool to
	// pass either gate, and no MCP set offers one.
	mux.HandleFunc("/v1/tasks/{id}/land/approve", s.authed([]string{roleClient, roleAdmin}, s.handleTaskLandDecision(true)))
	mux.HandleFunc("/v1/tasks/{id}/land/reject", s.authed([]string{roleClient, roleAdmin}, s.handleTaskLandDecision(false)))
	mux.HandleFunc("/v1/push/approve", s.authed([]string{roleClient, roleAdmin}, s.handlePushApprove))
	// The dispatch group (§8.3, §12.1): pause and resume, scoped to the
	// engine or to one project by its repo URL. Client and admin only,
	// as plan approval is: a foreman credential cannot call them.
	mux.HandleFunc("/v1/pause", s.authed([]string{roleClient, roleAdmin}, s.handlePause))
	mux.HandleFunc("/v1/resume", s.authed([]string{roleClient, roleAdmin}, s.handleResume))
	// Foreman mutations: a headless turn's lease token or an attached
	// chat's hold token, scoped to its project, needs nothing more.
	mux.HandleFunc("/v1/tasks/{id}/answer", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskAnswer)))
	mux.HandleFunc("/v1/tasks/{id}/restart", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskRestart)))
	mux.HandleFunc("/v1/tasks/{id}/land-retry", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskLandRetry)))
	mux.HandleFunc("/v1/tasks/retire", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handleTaskRetire)))
	mux.HandleFunc("/v1/plans", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handlePlanCreate)))
	mux.HandleFunc("/v1/plans/{id}/amend", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handlePlanAmend)))
	mux.HandleFunc("/v1/plans/{id}/accept", s.authed([]string{roleForeman, roleClient, roleAdmin}, s.idempotent(s.handlePlanAccept)))
	mux.HandleFunc("/v1/foreman/ask-user", s.authed([]string{roleForeman}, s.idempotent(s.handleAskUser)))
	// The foreman's retro_decline (§12.2, §14.1): the answer to its own
	// project's open offer, so the foreman token alone.
	mux.HandleFunc("/v1/foreman/retro-decline", s.authed([]string{roleForeman}, s.idempotent(s.handleRetroDecline)))
	// The foreman's retro_mark (§12.2, §14.1): a mark on a task of its
	// own project, so the foreman token alone.
	mux.HandleFunc("/v1/foreman/retro-mark", s.authed([]string{roleForeman}, s.idempotent(s.handleRetroMark)))
	// The user's yes or no on a plan over the approval limit (§6.3): no
	// foreman role, the foreman never confirms its own plans.
	mux.HandleFunc("/v1/plans/{id}/approve", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handlePlanDecision(true))))
	mux.HandleFunc("/v1/plans/{id}/reject", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handlePlanDecision(false))))
	// The attach hold (§4.2 item 1): the client or admin takes the
	// foreman for an attached chat, heartbeats and releases it; the
	// foreman role long-polls the project's events.
	mux.HandleFunc("/v1/foreman/attach", s.authed([]string{roleClient, roleAdmin}, s.handleForemanAttach))
	mux.HandleFunc("/v1/foreman/heartbeat", s.authed([]string{roleClient, roleAdmin}, s.handleForemanHeartbeat))
	mux.HandleFunc("/v1/foreman/release", s.authed([]string{roleClient, roleAdmin}, s.handleForemanRelease))
	mux.HandleFunc("/v1/foreman/messages", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleForemanAsk)))
	mux.HandleFunc("/v1/reviews", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleReview)))
	mux.HandleFunc("/v1/events", s.authed([]string{roleForeman}, s.handleForemanEvents))
	mux.HandleFunc("/v1/jobs/{id}", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.handleJobGet))
	mux.HandleFunc("/v1/jobs/{id}/cancel", s.authed([]string{roleClient, roleAdmin, roleForeman}, s.idempotent(s.handleJobCancel)))
	mux.HandleFunc("/v1/admin/fence-epoch", s.authed([]string{roleAdmin}, s.idempotent(s.handleFenceEpoch)))
	// The foreman's harness and model (§4.1): PUT chooses them, GET reads
	// them back; the role sets differ per method, so the handler checks.
	mux.HandleFunc("/v1/projects/archive", s.authed([]string{roleClient, roleAdmin}, s.handleProjectArchive))
	mux.HandleFunc("/v1/projects/foreman", s.authed(nil, s.handleProjectForeman))
	mux.HandleFunc("/v1/projects", s.authed([]string{roleClient, roleAdmin}, s.handleProjectList))
	// The project's editable settings (§6.3): PUT sets, GET reads.
	mux.HandleFunc("/v1/projects/settings", s.authed(nil, s.handleProjectSettings))
	// The foreman wake budget (§4.3): GET reads it, PUT sets it and
	// re-evaluates the waiting wake.
	mux.HandleFunc("/v1/budget", s.authed(nil, s.handleBudget))
	// Explicit import of the repo's .brigada/project.yaml (§13.1): the
	// client sends the file's content.
	mux.HandleFunc("/v1/projects/import", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleProjectImport)))
	// A local override of one role's instruction text (§5.9): the client
	// read the text; the engine never reads a path.
	mux.HandleFunc("/v1/projects/role-instructions", s.authed([]string{roleClient, roleAdmin}, s.idempotent(s.handleRoleInstructionsSet)))
	// The mux's own 404 is plain text; the API speaks JSON everywhere.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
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
