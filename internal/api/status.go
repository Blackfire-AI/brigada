package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// handleStatus reads the engine's own state (§13): which process it is,
// since when, and the jobs by status — plus the plans and the "needs
// you" queue (§10), which a foreman caller reads scoped to its own
// project (§12.1): the token's project is the scope the engine filters
// by, and a client or admin reads every project. One of the two places
// a client learns the engine is alive besides /v1/health, and the one
// with content. The plans list keeps every live plan and the newest
// finished ones; `all` lists every finished plan (§10). `plan` narrows
// the answer to one plan: its tasks and what belongs to them, with its
// spend, land head and recent timeline, and none of the global sections.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	project, err := queryInt64(w, r, "project")
	if err != nil {
		return
	}
	if id.walled() {
		if project != 0 && !id.mayTouchProject(project) {
			writeError(w, http.StatusForbidden, codeForbidden, "foreman token is scoped to its project")
			return
		}
		project = id.project
	}
	plan, err := queryInt64(w, r, "plan")
	if err != nil {
		return
	}
	if plan != 0 {
		st, err := s.eng.StatusForPlan(r.Context(), project, plan)
		if errors.Is(err, engine.ErrNoPlan) {
			writeError(w, http.StatusNotFound, codeNotFound, err.Error())
			return
		}
		if err != nil {
			s.writeInternal(w, r, "read plan status", err)
			return
		}
		if id.role != roleForeman {
			st.SplitForemanHolds()
		}
		writeJSON(w, http.StatusOK, st)
		return
	}
	// `agents` adds the broken agents' entries to a project's needs-you
	// queue (§10), so `brigada top --project` reads them in its one status
	// call; an unscoped view lists them anyway. A walled caller's view
	// stays its project's.
	opts := engine.StatusOptions{
		Instructions: r.URL.Query().Get("instructions") != "",
		All:          r.URL.Query().Get("all") != "",
		Agents:       r.URL.Query().Get("agents") != "" && !id.walled(),
	}
	st, err := s.eng.StatusWith(r.Context(), project, opts)
	if err != nil {
		s.writeInternal(w, r, "read status", err)
		return
	}

	// The queue holds only what a rule or the foreman gave the user
	// (§10): the tasks the foreman holds move to their own list for
	// every caller but the foreman, whose status tool renders the same
	// sections and reads the whole queue.
	if id.role != roleForeman {
		st.SplitForemanHolds()
	}

	// reports_since asks for the whole foreman reports after an event
	// id (§10): what an operator's watcher relays, without the cut the
	// report block makes.
	if raw, ok := r.URL.Query()["reports_since"]; ok && len(raw) > 0 {
		since, err := strconv.ParseInt(raw[0], 10, 64)
		if err != nil || since < 0 {
			writeError(w, http.StatusBadRequest, codeBadRequest, "reports_since must be a non-negative integer")
			return
		}
		if st.Reports, err = s.eng.ReportsSince(r.Context(), project, since); err != nil {
			s.writeInternal(w, r, "read the foreman reports", err)
			return
		}
	}

	// A digest belongs to one project; never apply it to an unscoped view.
	if project != 0 {
		digests := make(map[string]string)
		for _, role := range engine.RoleKeys {
			if values, ok := r.URL.Query()["digest_"+role]; ok && len(values) > 0 {
				digests[role] = values[0]
			}
		}
		st.CompareInstructionFileDigests(project, digests)
		skills := make(map[string]engine.SkillFileDigest)
		for key, values := range r.URL.Query() {
			if len(values) == 0 {
				continue
			}
			if name, ok := strings.CutPrefix(key, "skilltree_"); ok {
				d := skills[name]
				d.Tree = values[0]
				skills[name] = d
			} else if name, ok := strings.CutPrefix(key, "skill_"); ok {
				d := skills[name]
				d.Digest = values[0]
				skills[name] = d
			}
		}
		st.CompareSkillFileDigests(project, skills)
	}
	writeJSON(w, http.StatusOK, st)
}

// handleTaskSubmit is the debug submit path (§12.1: tasks, create) until
// the foreman's plan tools exist in the next phase: one task, created
// whole, with its first work job already queued. Like the job submit it
// is the admin's to call.
func (s *Server) handleTaskSubmit(w http.ResponseWriter, r *http.Request, _ identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req taskSubmitRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.eng.SubmitTask(r.Context(), engine.TaskParams{
		RepoURL:    req.RepoURL,
		BaseRef:    req.BaseRef,
		Title:      req.Title,
		Spec:       req.Spec,
		CheckCmd:   req.CheckCmd,
		Class:      req.Class,
		Harness:    req.Harness,
		Labels:     nonNil(req.Labels),
		Skills:     req.Skills,
		ToolGrants: req.ToolGrants,
	})
	if err != nil {
		// Like the job submit: a task the engine will not take is the
		// caller's mistake, not the engine's failure.
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, taskSubmitResponse{
		Answer:    string(res.Answer),
		ProjectID: res.ProjectID,
		TaskID:    res.TaskID,
		JobID:     res.JobID,
		Run:       res.Run,
	})
}

// taskSubmitRequest is the debug task submit's body (§12.1): the repo
// and base ref of the workspace (§5.1), the spec verbatim (§1.4), and
// the check the runner runs after a done (§5.5). The worker prompt is
// the engine's to compose (§1.4), never the caller's to send.
type taskSubmitRequest struct {
	RepoURL  string   `json:"repo_url"`
	BaseRef  string   `json:"base_ref"`
	Title    string   `json:"title"`
	Spec     string   `json:"spec"`
	CheckCmd string   `json:"check_cmd"`
	Class    string   `json:"class"`
	Harness  string   `json:"harness"`
	Labels   []string `json:"labels"`
	// Skills (§5.10) names, in order, the project's imported skills the
	// task's prompts carry; absent or empty = none.
	Skills []string `json:"skills,omitempty"`
	// ToolGrants (§6.1) are the Claude Code permission patterns the task
	// grants its worker, each one of the allowlist; absent or empty =
	// none.
	ToolGrants []string `json:"tool_grants,omitempty"`
}

// taskSubmitResponse names what the submit created: the project it
// found or made, the task, and the queued job to wait on.
type taskSubmitResponse struct {
	Answer    string `json:"answer"`
	ProjectID int64  `json:"project_id"`
	TaskID    int64  `json:"task_id"`
	JobID     int64  `json:"job_id"`
	Run       int    `json:"run"`
}

// handleStats reads what the outcome record has learned (§8): per
// project, every agent's attempts, successes and score per class, the
// registered-but-unrecorded ones at attempts 0. Scoped like status: a
// client or admin reads every project, or one with ?project=; a
// foreman token is walled into its own project (§12.1) — an explicit
// ask for another is refused, no ask means its own.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	project, err := queryInt64(w, r, "project")
	if err != nil {
		return
	}
	if id.role == roleForeman {
		if project != 0 && !id.mayTouchProject(project) {
			writeError(w, http.StatusForbidden, codeForbidden,
				"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
			return
		}
		project = id.project
	}
	stats, err := s.eng.Stats(r.Context(), project)
	if err != nil {
		s.writeInternal(w, r, "read stats", err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}
