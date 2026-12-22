package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// handlePlanCreate is the foreman's plan_create behind the API (§6.2,
// §12.1, §12.2): one plan with its tasks, active from the start,
// the work job of every task without dependencies queued. A foreman token names no project — its own
// is the only one it may plan in, and a repo URL that says otherwise is
// a 403 — while a client or admin must name the project's repo URL. The
// idempotency wrapper around it replays a repeated call's first answer
// (§12.1).
func (s *Server) handlePlanCreate(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req planCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var project int64
	if id.walled() {
		project = id.project
		if req.RepoURL != "" {
			named, ok, err := s.projectOfRepo(r.Context(), req.RepoURL)
			if errors.Is(err, engine.ErrInvalidRepoURL) {
				writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
				return
			}
			if err != nil {
				s.writeInternal(w, r, "resolve the repo", err)
				return
			}
			if !ok || named != project {
				writeError(w, http.StatusForbidden, codeForbidden,
					"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
				return
			}
		}
	} else {
		if req.RepoURL == "" {
			writeError(w, http.StatusBadRequest, codeBadRequest,
				"repo_url is required: name the project's repo URL")
			return
		}
		named, ok, err := s.projectOfRepo(r.Context(), req.RepoURL)
		if errors.Is(err, engine.ErrInvalidRepoURL) {
			writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
			return
		}
		if err != nil {
			s.writeInternal(w, r, "resolve the repo", err)
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, codeNotFound,
				"no project for repo "+engine.RedactRepoURL(req.RepoURL))
			return
		}
		project = named
	}
	tasks := make([]engine.PlanTask, len(req.Tasks))
	for i, t := range req.Tasks {
		tasks[i] = engine.PlanTask{Title: t.Title, Name: t.Name, Deps: t.Deps, Base: t.Base, Continue: t.Continue, Spec: t.Spec, Check: t.Check, Class: t.Class, Tier: t.Tier, Effort: t.Effort, ReviewTier: t.ReviewTier, ReviewEffort: t.ReviewEffort, Caps: t.Caps, ExtraRepos: t.ExtraRepos, Skills: t.Skills, WaitLanded: t.WaitLanded, ToolGrants: t.ToolGrants, Closes: t.Closes, Refs: t.Refs, CommitLines: t.CommitLines, Retro: t.Retro}
	}
	res, err := s.eng.CreatePlanWith(r.Context(), project, req.Title, tasks, engine.CreatePlanOptions{})
	if err != nil {
		// Like the task submit: a plan the engine will not take — no
		// title, no tasks, a dependency cycle — is the caller's
		// mistake, not the engine's failure.
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	out := planCreateResponse{
		Answer:  string(res.Answer),
		PlanID:  res.PlanID,
		TaskID:  res.TaskID,
		JobID:   res.JobID,
		State:   res.State,
		Reasons: res.Reasons,
		Shape:   res.Shape,
	}
	for _, t := range res.Tasks {
		out.Tasks = append(out.Tasks, planCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	writeJSON(w, http.StatusOK, out)
}

// projectOfRepo resolves the project a repo URL names (product §5 rule
// 6): repos are addressed by URL, so the URL is the caller's only way
// to point at a project. ok=false means no project carries the repo.
func (s *Server) projectOfRepo(ctx context.Context, repo string) (int64, bool, error) {
	var project int64
	err := s.st.View(ctx, func(tx *sql.Tx) error {
		var err error
		project, err = engine.LookupProjectTx(tx, repo)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return 0, false, fmt.Errorf("read the project of %s: %w", engine.RedactRepoURL(repo), err)
	}
	return project, project != 0, nil
}

// planCreateRequest is the plan_create body (§6.1, §6.2): the plan's
// title and its tasks. A foreman caller may leave repo_url out — its
// token names the project — and any repo_url it sends must agree with
// that token; every other role must send it.
type planCreateRequest struct {
	RepoURL string         `json:"repo_url"`
	Title   string         `json:"title"`
	Tasks   []planTaskBody `json:"tasks"`
}

// planTaskBody is one task of the plan as the body carries it (§6.1):
// title, name, spec, check, class and the names of the tasks it
// depends on.
type planTaskBody struct {
	Tier   string `json:"tier,omitempty"`
	Effort string `json:"effort,omitempty"`
	// ReviewTier and ReviewEffort are the task's own tier and effort for
	// its reviews (§7, §8); empty = the engine default.
	ReviewTier   string         `json:"review_tier,omitempty"`
	ReviewEffort string         `json:"review_effort,omitempty"`
	Caps         map[string]int `json:"caps,omitempty"`
	Title        string         `json:"title"`
	Name         string         `json:"name,omitempty"`
	Deps         []string       `json:"deps,omitempty"`
	// Base names the one of Deps whose result branch the work starts
	// from; '' = the only dep, or the continued dep when Continue names
	// one, else the default branch.
	Base string `json:"base,omitempty"`
	// Continue names the one of Deps whose author's session the task's
	// first work job resumes (§6.1); '' = start fresh. The continued
	// dep is the task's base: a Base naming another dep is refused.
	Continue string `json:"continue,omitempty"`
	Spec     string `json:"spec"`
	Check    string `json:"check"`
	Class    string `json:"class"`
	// ExtraRepos (§5.8): absent or null inherits the project default; a
	// list, even [], replaces it. No omitempty: [] must survive the trip.
	ExtraRepos []engine.ExtraRepo `json:"extra_repos"`
	// Skills (§5.10) names, in order, the project's imported skills the
	// task's prompts carry; absent or empty = none. An unknown or
	// repeated name refuses the whole call.
	Skills []string `json:"skills,omitempty"`
	// WaitLanded marks a dependent whose release waits for landing, not
	// mere completion (§6.1); default false.
	WaitLanded bool `json:"wait_landed,omitempty"`
	// ToolGrants (§6.1) are the Claude Code permission patterns the task
	// grants its worker; absent or empty = none. A pattern outside the
	// allowlist refuses the whole call, named.
	ToolGrants []string `json:"tool_grants,omitempty"`
	// Closes and Refs (§6.1) are the issue numbers the task's work
	// finishes and does part of; absent or empty = none.
	Closes []int64 `json:"closes,omitempty"`
	Refs   []int64 `json:"refs,omitempty"`
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string `json:"commit_lines,omitempty"`
	// Retro marks the task a retro (§14.1): plan_create takes it only as
	// the one task of a plan answering the open retro offer, and
	// plan_amend refuses it.
	Retro bool `json:"retro,omitempty"`
}

// planCreateResponse names what the call created: the plan, the
// first ready task with its queued work job to wait on, every task, and
// the plan's kept shape.
type planCreateResponse struct {
	Answer string            `json:"answer"`
	PlanID int64             `json:"plan_id"`
	TaskID int64             `json:"task_id"`
	JobID  int64             `json:"job_id"`
	Tasks  []planCreatedTask `json:"tasks,omitempty"`
	// State is the plan's, and Reasons why it waits when the approval
	// limit holds it (§6.3): the foreman tells the user.
	State   string   `json:"state,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
	// Shape is the plan's kept shape (§6.2 "Plan shape"), the twelve
	// summary fields, an unknown estimate left out rather than zeroed.
	Shape engine.PlanShape `json:"shape"`
}

// handleRetroDecline is the foreman's retro_decline behind the API
// (§12.2, §14.1): the open offer of the token's own project is declined
// with the reason. The engine's refusals — an empty reason, no open
// offer, an offer that already has a task — are a 400.
func (s *Server) handleRetroDecline(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req retroDeclineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	tasks, err := s.eng.DeclineRetroOffer(r.Context(), id.project, req.Reason)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, retroDeclineResponse{Tasks: tasks})
}

// retroDeclineRequest is the retro_decline body, and
// retroDeclineResponse names the declined offer's tasks in the order
// they settled.
type retroDeclineRequest struct {
	Reason string `json:"reason"`
}

type retroDeclineResponse struct {
	Tasks []int64 `json:"tasks"`
}

// handleRetroMark is the foreman's retro_mark behind the API (§12.2,
// §14.1): a task of the token's own project is marked for a retro with
// the reason. The engine's refusals — an empty or over-long reason, a
// fourth mark, a task that is unknown, of another project, no implement
// task, a retro, or settled at or before the cursor — are a 400 with
// their words.
func (s *Server) handleRetroMark(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req retroMarkRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.eng.RetroMark(r.Context(), id.project, req.Task, req.Reason); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, retroMarkResponse{Task: req.Task})
}

// retroMarkRequest is the retro_mark body, and retroMarkResponse names
// the marked task.
type retroMarkRequest struct {
	Task   int64  `json:"task"`
	Reason string `json:"reason"`
}

type retroMarkResponse struct {
	Task int64 `json:"task"`
}

// handlePlanDecision is the user's yes or no on a plan awaiting approval
// (§6.3): approve queues its first wave, reject cancels its tasks.
// Client and admin tokens only — the foreman never confirms its own
// plans. A plan that is not there is a 404, one not awaiting a 409.
func (s *Server) handlePlanDecision(approve bool) handler {
	return func(w http.ResponseWriter, r *http.Request, _ identity) {
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		planID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, codeBadRequest, "plan id must be an integer")
			return
		}
		// The body is optional: the CLI sends none that matters. A
		// coordinator names the project and the plan version the user was
		// shown (§4.6).
		var req planDecisionRequest
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeError(w, http.StatusBadRequest, codeBadRequest, "malformed JSON body: "+err.Error())
				return
			}
		}
		var project int64
		if req.RepoURL != "" {
			named, found, err := s.projectOfRepo(r.Context(), req.RepoURL)
			if errors.Is(err, engine.ErrInvalidRepoURL) {
				writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
				return
			}
			if err != nil {
				s.writeInternal(w, r, "resolve the repo", err)
				return
			}
			if !found {
				writeError(w, http.StatusNotFound, codeNotFound, "no project for repo "+engine.RedactRepoURL(req.RepoURL))
				return
			}
			project = named
		}
		// The route checked the role; the decision runs as asked.
		var res engine.PlanDecision
		if approve {
			res, err = s.eng.ApprovePlanVersion(r.Context(), project, planID, req.Version, req.AndStopAsking)
		} else {
			res, err = s.eng.RejectPlanVersion(r.Context(), project, planID, req.Version)
		}
		switch {
		case errors.Is(err, engine.ErrNoPlan):
			writeError(w, http.StatusNotFound, codeNotFound, err.Error())
			return
		case errors.Is(err, engine.ErrPlanVersionStale):
			writeError(w, http.StatusConflict, codeStalePlan, err.Error())
			return
		case errors.Is(err, engine.ErrPlanNotAwaiting):
			writeError(w, http.StatusConflict, codeConflict, err.Error())
			return
		case err != nil:
			s.writeInternal(w, r, "decide the plan", err)
			return
		}
		writeJSON(w, http.StatusOK, planDecisionBody(res))
	}
}

// planDecisionBody is the engine's decision as the API answers it.
func planDecisionBody(res engine.PlanDecision) planDecisionResponse {
	out := planDecisionResponse{PlanID: res.PlanID, State: res.State, Settings: res.Settings, Unchanged: res.Unchanged}
	for _, t := range res.Tasks {
		out.Tasks = append(out.Tasks, planCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	for _, h := range res.Held {
		out.Held = append(out.Held, planHeldTask{TaskID: h.TaskID, Name: h.Name, Reason: h.Reason})
	}
	return out
}

// planDecisionRequest is the optional approve/reject body (§4.6):
// the project the plan must belong to and the plan version the user was
// shown. A version that is not the plan's current one is refused whole
// (code stale_plan); both omitted checks nothing, as the CLI does.
// AndStopAsking (approve only) also changes the one setting each hold
// reason maps to (§6.3), through the `brigada project set` path.
type planDecisionRequest struct {
	RepoURL       string `json:"repo_url,omitempty"`
	Version       int64  `json:"version,omitempty"`
	AndStopAsking bool   `json:"and_stop_asking,omitempty"`
}

// planDecisionResponse names the plan's new state and, for an approval,
// the first wave's tasks with their queued jobs, the key=value pairs
// a stop-asking approval changed and, in Unchanged, one line per
// released hold whose setting it left alone, saying why. Only the
// user's approve with and_stop_asking carries Unchanged.
type planDecisionResponse struct {
	PlanID    int64             `json:"plan_id"`
	State     string            `json:"state"`
	Tasks     []planCreatedTask `json:"tasks,omitempty"`
	Held      []planHeldTask    `json:"held,omitempty"`
	Settings  []string          `json:"settings_changed,omitempty"`
	Unchanged []string          `json:"unchanged,omitempty"`
}

// handlePlanAmend is the foreman's plan_amend behind the API (§12.2):
// tasks added, tasks cancelled, a waiting task's dependencies re-pointed,
// in one transaction. The plan's id names it: a foreman token is walled
// into its own project, a client or admin reaches every project's plans.
// A plan that is not there is a 404, one that is done or cancelled a 409,
// and an amendment the engine refuses — a cycle, an unknown name — a 400.
// Idempotent like the other foreman writes.
func (s *Server) handlePlanAmend(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	planID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "plan id must be an integer")
		return
	}
	var req planAmendRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var project int64
	err = s.st.View(r.Context(), func(tx *sql.Tx) error {
		var err error
		project, err = engine.PlanProjectIDTx(tx, planID)
		return err
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, codeNotFound, "no such plan "+strconv.FormatInt(planID, 10))
		return
	case err != nil:
		s.writeInternal(w, r, "resolve the plan", err)
		return
	}
	if !id.mayTouchProject(project) {
		writeError(w, http.StatusForbidden, codeForbidden,
			"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
		return
	}
	// Only a user's token can attest that the user approved the skips;
	// the foreman's own cancellations are never approved. The caller
	// recorded with each cancel is the one that asked, as a retire's is.
	user := id.role != roleForeman
	am := engine.PlanAmendment{SkipApproved: user, Caller: id.caller()}
	for _, c := range req.Cancel {
		am.Cancel = append(am.Cancel, engine.PlanCancel{Task: c.Task, Reason: c.Reason})
	}
	for _, t := range req.Add {
		am.Add = append(am.Add, engine.PlanTask{Title: t.Title, Name: t.Name, Deps: t.Deps, Base: t.Base, Continue: t.Continue, Spec: t.Spec, Check: t.Check, Class: t.Class, Tier: t.Tier, Effort: t.Effort, ReviewTier: t.ReviewTier, ReviewEffort: t.ReviewEffort, Caps: t.Caps, ExtraRepos: t.ExtraRepos, Skills: t.Skills, WaitLanded: t.WaitLanded, ToolGrants: t.ToolGrants, Closes: t.Closes, Refs: t.Refs, CommitLines: t.CommitLines, Retro: t.Retro})
	}
	for _, rt := range req.Retarget {
		am.Retarget = append(am.Retarget, engine.PlanRetarget{Task: rt.Task, Deps: rt.Deps, Base: rt.Base, Continue: rt.Continue})
	}
	for _, rt := range req.Retier {
		am.Retier = append(am.Retier, engine.PlanRetier{Task: rt.Task, Tier: rt.Tier, Effort: rt.Effort, ReviewTier: rt.ReviewTier, ReviewEffort: rt.ReviewEffort, Caps: rt.Caps, Skills: rt.Skills})
	}
	for _, rs := range req.Respec {
		am.Respec = append(am.Respec, engine.PlanRespec{Task: rs.Task, Spec: rs.Spec, Mode: rs.Mode, Skills: rs.Skills, ToolGrants: rs.ToolGrants, Closes: rs.Closes, Refs: rs.Refs, CommitLines: rs.CommitLines})
	}
	for _, n := range req.Note {
		am.Note = append(am.Note, engine.PlanNote{Task: n.Task, Note: n.Note})
	}
	res, err := s.eng.AmendPlan(r.Context(), project, planID, am)
	switch {
	case errors.Is(err, engine.ErrNoPlan):
		writeError(w, http.StatusNotFound, codeNotFound, err.Error())
		return
	case errors.Is(err, engine.ErrPlanNotLive):
		writeError(w, http.StatusConflict, codeConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	out := planAmendResponse{
		PlanID:     res.PlanID,
		State:      res.State,
		Cancelled:  res.Cancelled,
		Retargeted: res.Retargeted,
		Retiered:   res.Retiered,
		Respecced:  res.Respecced,
		Noted:      res.Noted,
		Reasons:    res.Reasons,
		Shape:      res.Shape,
		Growth:     res.Growth,
	}
	for _, t := range res.Added {
		out.Added = append(out.Added, planCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	for _, t := range res.Started {
		out.Started = append(out.Started, planCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	for _, h := range res.Held {
		out.Held = append(out.Held, planHeldTask{TaskID: h.TaskID, Name: h.Name, Reason: h.Reason})
	}
	writeJSON(w, http.StatusOK, out)
}

// planAmendRequest is the plan_amend body (§12.2): tasks to add (deps
// name tasks of the plan, by name or id), tasks to cancel, and waiting
// tasks whose whole dependency set is replaced.
type planAmendRequest struct {
	Add      []planTaskBody     `json:"add,omitempty"`
	Cancel   []planCancelBody   `json:"cancel,omitempty"`
	Retarget []planRetargetBody `json:"retarget,omitempty"`
	Retier   []planRetierBody   `json:"retier,omitempty"`
	Respec   []planRespecBody   `json:"respec,omitempty"`
	Note     []planNoteBody     `json:"note,omitempty"`
}

// planNoteBody is one note entry (§6.2): the task, by name or id, and the
// note its next job carries; an empty note clears the pending one. No
// omitempty on Note: "" must survive the trip.
type planNoteBody struct {
	Task string `json:"task"`
	Note string `json:"note"`
}

// planCancelBody is one cancel entry (§6.2): the task, by name or id,
// and an optional reason recorded verbatim on its cancellation. The
// legacy entry — a bare name or a numeric id — still decodes, to the
// task with no reason.
type planCancelBody struct {
	Task   string `json:"task"`
	Reason string `json:"reason,omitempty"`
}

func (c *planCancelBody) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*c = planCancelBody{Task: s}
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*c = planCancelBody{Task: n.String()}
		return nil
	}
	type plain planCancelBody
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return fmt.Errorf("a cancel entry is a task name, an id or {task, reason}, got %s", b)
	}
	*c = planCancelBody(p)
	return nil
}

type planRespecBody struct {
	Task string `json:"task"`
	Spec string `json:"spec"`
	Mode string `json:"mode,omitempty"`
	// Skills (§5.10) replaces the task's recorded skills, in order, when
	// the task has not started; absent keeps them, [] clears them. No
	// omitempty: [] must survive the trip.
	Skills []string `json:"skills"`
	// ToolGrants (§6.1) replaces the task's tool grants; absent keeps
	// them, [] clears them. No omitempty: [] must survive the trip.
	ToolGrants []string `json:"tool_grants"`
	// Closes and Refs (§6.1) replace the task's issue numbers; absent
	// keeps each list, [] clears it.
	Closes []int64 `json:"closes"`
	Refs   []int64 `json:"refs"`
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string `json:"commit_lines"`
}

type planRetierBody struct {
	Task         string         `json:"task"`
	Tier         string         `json:"tier,omitempty"`
	Effort       string         `json:"effort,omitempty"`
	ReviewTier   string         `json:"review_tier,omitempty"`
	ReviewEffort string         `json:"review_effort,omitempty"`
	Caps         map[string]int `json:"caps,omitempty"`
	// Skills (§5.10) replaces the recorded skills of a task that has not
	// started; absent keeps them, [] clears them. No omitempty: [] must
	// survive the trip.
	Skills []string `json:"skills"`
}

type planRetargetBody struct {
	Task string   `json:"task"`
	Deps []string `json:"deps"`
	// Base names the one of the new Deps whose result branch the work
	// starts from; '' = the default rule: the only dep, or the continued
	// dep when Continue names one, else the default branch.
	Base string `json:"base,omitempty"`
	// Continue names the one of the new Deps whose author's session the
	// task continues (§6.1); '' = the earlier continued dep goes with the
	// earlier dependencies. The continued dep is the task's base: a Base
	// naming another dep is refused.
	Continue string `json:"continue,omitempty"`
}

// planAmendResponse names what the amendment did, the kept shape it leaves
// the plan with, and that shape's growth against the plan's approved
// shape.
type planAmendResponse struct {
	PlanID     int64             `json:"plan_id"`
	State      string            `json:"state"`
	Added      []planCreatedTask `json:"added,omitempty"`
	Cancelled  []int64           `json:"cancelled,omitempty"`
	Retargeted []int64           `json:"retargeted,omitempty"`
	Retiered   []int64           `json:"retiered,omitempty"`
	Respecced  []int64           `json:"respecced,omitempty"`
	Noted      []int64           `json:"noted,omitempty"`
	Started    []planCreatedTask `json:"started,omitempty"`
	Held       []planHeldTask    `json:"held,omitempty"`
	Reasons    []string          `json:"reasons,omitempty"`
	// Shape is the kept shape the amendment leaves (§6.2 "Plan shape"),
	// and Growth its compact growth summary (§6.3 "Summaries and
	// invariants"): baseline, current and exceeded, exceeded an empty list
	// and never null.
	Shape  engine.PlanShape     `json:"shape"`
	Growth engine.GrowthSummary `json:"growth"`
}

// planHeldTask is one added or respecified task a plan rule held, with the rule's name.
type planHeldTask struct {
	TaskID int64  `json:"task_id"`
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// handlePlanAccept is the foreman's plan_accept behind the API (§6.2,
// §12.2): a plan its review parked at needs_foreman is accepted as
// reviewed, with the required reason recorded, and proceeds as a spent
// round's verdict does. A plan that is not there is a 404, one not
// parked a 409, a missing reason a 400.
func (s *Server) handlePlanAccept(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	planID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "plan id must be an integer")
		return
	}
	var req planAcceptRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var project int64
	err = s.st.View(r.Context(), func(tx *sql.Tx) error {
		var err error
		project, err = engine.PlanProjectIDTx(tx, planID)
		return err
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, codeNotFound, "no such plan "+strconv.FormatInt(planID, 10))
		return
	case err != nil:
		s.writeInternal(w, r, "resolve the plan", err)
		return
	}
	if !id.mayTouchProject(project) {
		writeError(w, http.StatusForbidden, codeForbidden,
			"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
		return
	}
	res, err := s.eng.AcceptPlan(r.Context(), project, planID, req.Reason)
	switch {
	case errors.Is(err, engine.ErrNoPlan):
		writeError(w, http.StatusNotFound, codeNotFound, err.Error())
		return
	case errors.Is(err, engine.ErrPlanNotParked):
		writeError(w, http.StatusConflict, codeConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	out := planDecisionResponse{PlanID: res.PlanID, State: res.State}
	for _, t := range res.Tasks {
		out.Tasks = append(out.Tasks, planCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	writeJSON(w, http.StatusOK, out)
}

// planAcceptRequest is the plan_accept body (§12.2): the reason the
// foreman accepts the plan as reviewed, required and bounded like other
// notes.
type planAcceptRequest struct {
	Reason string `json:"reason"`
}

// planCreatedTask is one task the plan made: its id, name and work job
// (0 while it waits on dependencies).
type planCreatedTask struct {
	TaskID int64  `json:"task_id"`
	Name   string `json:"name,omitempty"`
	JobID  int64  `json:"job_id"`
}
