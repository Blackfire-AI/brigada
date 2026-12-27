package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// handleTaskAnswer is the foreman's answer behind the API (§3, §12.1,
// §12.2): the task's id names it — a foreman token may answer only its
// own project's tasks, and the engine refuses a task that is not parked
// by its worker's question. The idempotency wrapper around it replays a
// repeated call's first answer (§12.1).
func (s *Server) handleTaskAnswer(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	var req taskAnswerRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	project, ok := s.taskProject(w, r, id, taskID)
	if !ok {
		return
	}
	res, err := s.eng.Answer(r.Context(), project, taskID, req.Text)
	if err != nil {
		// The engine's refusals — no text, a task not parked, a task parked
		// by something other than a question — are the caller's mistakes,
		// not the engine's failures.
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, taskAnswerResponse{
		Answer:     string(res.Answer),
		QuestionID: res.QuestionID,
		JobID:      res.JobID,
		Run:        res.Run,
	})
}

// handleTaskRestart is the foreman's task_restart behind the API (§3,
// §5.6, §12.1, §12.2): a fresh work attempt for a task parked at
// needs_foreman, any parker, the foreman's note as the worker's
// feedback. With stop_running a task whose job is live is restarted too:
// a queued job is replaced now, a running one is asked to stop and push,
// answering pending. With continue_stopped a task a time-capped or
// stalled run, or a check that could not run, parked restarts from that
// run's pushed branch instead of the base; any other task is refused. Scoped and idempotent like the
// answer.
func (s *Server) handleTaskRestart(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	var req taskRestartRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	project, ok := s.taskProject(w, r, id, taskID)
	if !ok {
		return
	}
	if req.Continue && req.StopRunning {
		writeError(w, http.StatusBadRequest, codeBadRequest, "continue_stopped and stop_running cannot be combined: continue_stopped takes a task a time-capped or stalled run or a check that could not run already parked, stop_running one whose job is still live")
		return
	}
	// The caller recorded on task_restarted is the one that asked (§9):
	// the foreman's task_restart, a role's (its role:<id> name), or the
	// user's `brigada task restart`.
	res, err := s.eng.RestartTaskWith(r.Context(), project, taskID, req.Note, engine.RestartOptions{
		Continue: req.Continue, StopRunning: req.StopRunning, Caller: id.caller(),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, taskRestartResponse{
		Answer: string(res.Answer),
		JobID:  res.JobID,
		Run:    res.Run,
	})
}

// handleTaskLandRetry is the foreman's land_retry behind the API (#133):
// the land rule run again for a task parked by a rejected push, an
// environment failure or a failed land check, every gate still applying.
// Scoped and idempotent like the restart. Each of the engine's four
// outcomes — queued, held, stale_base, refused — answers 200 with the
// outcome named, a refusal's reason included: the caller renders each one,
// and since the 200 is replayed under its key, the bridge mints a fresh
// key per call.
func (s *Server) handleTaskLandRetry(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	project, ok := s.taskProject(w, r, id, taskID)
	if !ok {
		return
	}
	res, err := s.eng.RetryLanding(r.Context(), project, taskID)
	if err != nil {
		s.writeInternal(w, r, "retry the landing", err)
		return
	}
	writeJSON(w, http.StatusOK, taskLandRetryResponse{
		TaskID:  res.TaskID,
		Outcome: res.Outcome,
		JobID:   res.JobID,
		Reason:  res.Reason,
	})
}

// handleTaskCommitMessage is the foreman's task_commit_message behind the
// API (§7.1): the commit message of a task parked for a missing or
// incomplete one, recorded and its landing queued through the land rule.
// A refusal is a 400 naming the state or the missing lines. Scoped and
// idempotent like the restart.
func (s *Server) handleTaskCommitMessage(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	var req taskCommitMessageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	project, ok := s.taskProject(w, r, id, taskID)
	if !ok {
		return
	}
	res, err := s.eng.SetCommitMessage(r.Context(), project, taskID, req.Message)
	var refusal engine.CommitMessageRefusal
	if errors.As(err, &refusal) {
		writeError(w, http.StatusBadRequest, codeBadRequest, refusal.Reason)
		return
	}
	if err != nil {
		s.writeInternal(w, r, "record the commit message", err)
		return
	}
	writeJSON(w, http.StatusOK, taskCommitMessageResponse{
		TaskID:  res.TaskID,
		Outcome: res.Outcome,
		JobID:   res.JobID,
		Reason:  res.Reason,
	})
}

// handleTaskWait is the foreman's task_wait behind the API (§6.1,
// §12.2): it sets the link of a task parked at needs_foreman to the task
// it waits for, or clears it with waits_on 0. A refusal is a 400 naming
// why. Scoped and idempotent like the restart.
func (s *Server) handleTaskWait(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	var req taskWaitRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	project, ok := s.taskProject(w, r, id, taskID)
	if !ok {
		return
	}
	err := s.eng.SetTaskWait(r.Context(), project, taskID, req.WaitsOn)
	var refusal engine.TaskWaitRefusal
	if errors.As(err, &refusal) {
		writeError(w, http.StatusBadRequest, codeBadRequest, refusal.Reason)
		return
	}
	if err != nil {
		s.writeInternal(w, r, "set the task's wait", err)
		return
	}
	writeJSON(w, http.StatusOK, taskWaitResponse{TaskID: taskID, WaitsOn: req.WaitsOn})
}

// handleTaskRetire is the retire behind the API (§6.2, §12.1): tasks
// named by id, retired whole with the reason verbatim — the foreman's
// task_retire tool and the user's `brigada task retire` both land here.
// The caller recorded with each retirement is the role that asked: the
// foreman for a foreman token, the user for a client or admin one.
// Scoped and idempotent like the answer.
func (s *Server) handleTaskRetire(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req taskRetireRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Tasks) == 0 {
		writeError(w, http.StatusBadRequest, codeBadRequest, "tasks is required: the ids of the tasks to retire")
		return
	}
	var project int64
	for _, taskID := range req.Tasks {
		p, ok := s.taskProject(w, r, id, taskID)
		if !ok {
			return
		}
		if project == 0 {
			project = p
		} else if project != p {
			writeError(w, http.StatusBadRequest, codeBadRequest, "the tasks belong to more than one project; retire each project's tasks in its own call")
			return
		}
	}
	caller := "user"
	if id.role == roleForeman {
		caller = "foreman"
	}
	res, err := s.eng.Retire(r.Context(), project, req.Tasks, req.Reason, caller)
	if err != nil {
		// The engine's refusals — a landed, cancelled or retired task, a
		// dependent that blocks — are the caller's mistakes.
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// taskRetireRequest is the retire body: the task ids and the reason,
// recorded verbatim.
type taskRetireRequest struct {
	Tasks  []int64 `json:"tasks"`
	Reason string  `json:"reason"`
}

// taskProject resolves the project a task belongs to and checks the
// caller's reach (§12.1): the task's id names the project — no repo URL
// to send — so a foreman token is simply walled into its own, while a
// client or admin may reach every project's tasks. ok=false means the
// answer is already written: a 404 for a task that is not there, a 403
// for a foreman outside its project.
func (s *Server) taskProject(w http.ResponseWriter, r *http.Request, id identity, taskID int64) (int64, bool) {
	var project int64
	err := s.st.View(r.Context(), func(tx *sql.Tx) error {
		var err error
		project, err = engine.TaskProjectIDTx(tx, taskID)
		return err
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, codeNotFound,
			"no such task "+strconv.FormatInt(taskID, 10))
		return 0, false
	case err != nil:
		s.writeInternal(w, r, "resolve the task", err)
		return 0, false
	}
	if !id.mayTouchProject(project) {
		writeError(w, http.StatusForbidden, codeForbidden,
			"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
		return 0, false
	}
	return project, true
}

// handleTaskGet reads one task (§12.1): its repo, base ref, result
// branch and latest job — what a client needs to find the change. A
// foreman token is walled into its own project's tasks.
func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	if _, ok := s.taskProject(w, r, id, taskID); !ok {
		return
	}
	task, err := s.eng.Task(r.Context(), taskID)
	if err != nil {
		s.writeInternal(w, r, "read task", err)
		return
	}
	if task == nil {
		writeError(w, http.StatusNotFound, codeNotFound, "no such task "+strconv.FormatInt(taskID, 10))
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// handleTaskLand reads what `brigada land` needs of a task (§7.1): the
// spec, dependencies, approval and the author's summary and family. A
// client or admin token only: land is the user's command, never the
// foreman's.
func (s *Server) handleTaskLand(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	taskID, ok := parseTaskID(w, r)
	if !ok {
		return
	}
	info, err := s.eng.TaskLand(r.Context(), taskID)
	if err != nil {
		s.writeInternal(w, r, "read task landing data", err)
		return
	}
	if info == nil {
		writeError(w, http.StatusNotFound, codeNotFound, "no such task "+strconv.FormatInt(taskID, 10))
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// parseTaskID reads the {id} path value as a task id.
func parseTaskID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "task id must be an integer")
		return 0, false
	}
	return taskID, true
}

// taskAnswerRequest is the answer body (§12.1: questions, answer): the
// answer text, verbatim — the engine composes the worker's prompt from
// it, never the caller.
type taskAnswerRequest struct {
	Text string `json:"text"`
}

// taskAnswerResponse names what the answer did: the questions row it
// filled and the job that carries the answer to its worker.
type taskAnswerResponse struct {
	Answer     string `json:"answer"`
	QuestionID int64  `json:"question_id"`
	JobID      int64  `json:"job_id"`
	Run        int    `json:"run"`
}

// taskRestartRequest is the task_restart body: the foreman's note for
// the worker's fresh attempt, verbatim, optional, and stop_running (§5.6),
// default false: true stops a task's live job keeping its branch and
// seeds the fresh attempt from it; and continue_stopped (§5.6), default
// false: true starts the fresh attempt from the pushed branch of the
// time-capped or stalled run, or the check that could not run, that
// parked the task, instead of the base, and is refused for any other park.
type taskRestartRequest struct {
	Note        string `json:"note"`
	StopRunning bool   `json:"stop_running,omitempty"`
	Continue    bool   `json:"continue_stopped,omitempty"`
}

// taskRestartResponse names what the restart did: the fresh work job,
// or — answer pending, under stop_running — the live job that is
// stopping, whose end queues the fresh attempt.
type taskRestartResponse struct {
	Answer string `json:"answer"`
	JobID  int64  `json:"job_id"`
	Run    int    `json:"run"`
}

// taskCommitMessageRequest is the body of a commit-message call.
type taskCommitMessageRequest struct {
	Message string `json:"message"`
}

// taskWaitRequest is the body of a wait call: the task the parked one
// waits for, 0 to clear the link.
type taskWaitRequest struct {
	WaitsOn int64 `json:"waits_on"`
}

// taskWaitResponse is the link the task stands with after the call, 0
// when cleared.
type taskWaitResponse struct {
	TaskID  int64 `json:"task_id"`
	WaitsOn int64 `json:"waits_on"`
}

// taskCommitMessageResponse names what the land rule did with the task
// once its message was recorded (engine.CommitMessageResult).
type taskCommitMessageResponse struct {
	TaskID  int64  `json:"task_id"`
	Outcome string `json:"outcome"`
	JobID   int64  `json:"job_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// taskLandRetryResponse names what the land retry did (#133): the
// outcome — queued, held, stale_base or refused — the land job a queued
// retry submitted, and the reason the others carry.
type taskLandRetryResponse struct {
	TaskID  int64  `json:"task_id"`
	Outcome string `json:"outcome"`
	JobID   int64  `json:"job_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}
