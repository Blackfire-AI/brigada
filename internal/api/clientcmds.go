package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/foreman"
)

// Health probes /v1/health (§12.1): the one unauthenticated endpoint,
// "is the engine up" and nothing more. nil means an engine answered.
func (c *Client) Health(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/v1/health", nil, nil)
}

// Task reads one task (§12.1): its repo, base ref, result branch and
// latest job. A task that is not there is a *StatusError with 404.
func (c *Client) Task(ctx context.Context, id int64) (engine.TaskInfo, error) {
	var t engine.TaskInfo
	if err := c.call(ctx, http.MethodGet, "/v1/tasks/"+strconv.FormatInt(id, 10), nil, &t); err != nil {
		return engine.TaskInfo{}, err
	}
	return t, nil
}

// TaskLand reads what `brigada land` needs of a task (§7.1). A task
// that is not there is a *StatusError with 404.
func (c *Client) TaskLand(ctx context.Context, id int64) (engine.TaskLandInfo, error) {
	var t engine.TaskLandInfo
	if err := c.call(ctx, http.MethodGet, "/v1/tasks/"+strconv.FormatInt(id, 10)+"/land", nil, &t); err != nil {
		return engine.TaskLandInfo{}, err
	}
	return t, nil
}

// LandApprove releases a task's land-gate hold (§6.3): the landing is
// re-evaluated and, when nothing else trips, its land job queues.
// andStopAsking also changes the one setting each hold reason maps to,
// through the `brigada project set` path.
func (c *Client) LandApprove(ctx context.Context, id int64, andStopAsking bool) (engine.LandDecision, error) {
	var out engine.LandDecision
	path := "/v1/tasks/" + strconv.FormatInt(id, 10) + "/land/approve"
	if err := c.call(ctx, http.MethodPost, path, landDecisionRequest{AndStopAsking: andStopAsking}, &out); err != nil {
		return engine.LandDecision{}, err
	}
	return out, nil
}

// landDecisionRequest is the land decision body (§6.3): the and_stop_asking
// an approval may carry.
type landDecisionRequest struct {
	AndStopAsking bool `json:"and_stop_asking,omitempty"`
}

// LandReject cancels a task's landing (§6.3): the branch stays, nothing
// is squashed or pushed, and the rejection is recorded.
func (c *Client) LandReject(ctx context.Context, id int64) (engine.LandDecision, error) {
	var out engine.LandDecision
	path := "/v1/tasks/" + strconv.FormatInt(id, 10) + "/land/reject"
	if err := c.call(ctx, http.MethodPost, path, landDecisionRequest{}, &out); err != nil {
		return engine.LandDecision{}, err
	}
	return out, nil
}

// PushApprove releases the push gate for the repo's waiting landings
// (§6.3): each gets a push job, the land job reused as its push phase.
func (c *Client) PushApprove(ctx context.Context, repoURL string) (engine.PushApproveResult, error) {
	var out engine.PushApproveResult
	if err := c.call(ctx, http.MethodPost, "/v1/push/approve", struct {
		RepoURL string `json:"repo_url"`
	}{repoURL}, &out); err != nil {
		return engine.PushApproveResult{}, err
	}
	return out, nil
}

// Pause pauses dispatch for one scope (§8.3): the whole engine with an
// empty repoURL, one project with it. origin is engine.PauseOriginUser
// for the caller's own pause or engine.PauseOriginDrain for
// `stop --engine --drain`; the engine settles the origin an already
// paused scope keeps.
func (c *Client) Pause(ctx context.Context, repoURL, origin string) (engine.PauseResult, error) {
	var res engine.PauseResult
	if err := c.call(ctx, http.MethodPost, "/v1/pause", pauseRequest{RepoURL: repoURL, Origin: origin}, &res); err != nil {
		return engine.PauseResult{}, err
	}
	return res, nil
}

// Resume lifts the pause of one scope and no other (§8.3): the engine's
// with an empty repoURL, one project's with it.
func (c *Client) Resume(ctx context.Context, repoURL string) (engine.ResumeResult, error) {
	var res engine.ResumeResult
	if err := c.call(ctx, http.MethodPost, "/v1/resume", resumeRequest{RepoURL: repoURL}, &res); err != nil {
		return engine.ResumeResult{}, err
	}
	return res, nil
}

// ResumeDrain is the lift `brigada start` makes (§8.3): the engine's
// pause only when a drain set it — a resume, with the resume evaluation
// of the held wakes — and a user's pause alone stands.
func (c *Client) ResumeDrain(ctx context.Context) (engine.ResumeResult, error) {
	var res engine.ResumeResult
	if err := c.call(ctx, http.MethodPost, "/v1/resume", resumeRequest{DrainOnly: true}, &res); err != nil {
		return engine.ResumeResult{}, err
	}
	return res, nil
}

// Job reads one job (§12.1): its status, and the ids of its transcript
// and check log artifacts. A job that is not there is a *StatusError
// with 404.
func (c *Client) Job(ctx context.Context, id int64) (engine.JobInfo, error) {
	var j engine.JobInfo
	if err := c.call(ctx, http.MethodGet, "/v1/jobs/"+strconv.FormatInt(id, 10), nil, &j); err != nil {
		return engine.JobInfo{}, err
	}
	return j, nil
}

// Status is the engine's own state as the client reads it (§13): the
// pid, the start, the engine's version, the jobs by status — and the plans with their tasks,
// the latest foreman report (§3, §10) and the "needs you" queue (§10),
// scoped by the token: a foreman token reads its own project, a client
// or admin every project.
type Status struct {
	Pid       int64  `json:"pid"`
	StartedAt string `json:"started_at"`
	// EngineVersion is the running engine's version (engine_version); an
	// older engine omits it, read as "doesn't report its version".
	EngineVersion string `json:"engine_version,omitempty"`
	// RunnerVersions lists the connected runners whose version the engine
	// knows (runner_versions); an older engine omits it. Version is "" when
	// the runner reported none.
	RunnerVersions []engine.RunnerVersion `json:"runner_versions,omitempty"`
	Jobs           map[string]int         `json:"jobs"`
	Running        []engine.StatusJob     `json:"running"`
	// RunnerDraining is true while a runner has a restart drain pending
	// (§5.1): it finishes its running jobs and exits, and the rendered
	// status says the runner is restarting behind them.
	RunnerDraining bool `json:"runner_draining,omitempty"`
	// ForemanMessages counts the user's messages waiting for the
	// foreman (§4.2 item 3).
	ForemanMessages int `json:"foreman_messages"`
	// Slots is who holds the foreman's slot per project (§4.6).
	Slots []engine.Slot       `json:"slots"`
	Plans []engine.StatusPlan `json:"plans"`
	// HiddenFinishedPlans counts the finished plans the plans list left
	// out (§10): the default keeps the newest few, `all` lists every
	// one. Rendered as the one summary line.
	HiddenFinishedPlans int                  `json:"hidden_finished_plans,omitempty"`
	Report              *engine.StatusReport `json:"report,omitempty"`
	// Reports are the whole foreman reports after the id StatusSince
	// passed (§10), oldest first; absent from every other read.
	Reports  []engine.StatusReport `json:"reports,omitempty"`
	NeedsYou []engine.NeedsYouItem `json:"needs_you"`
	// ForemanHolds lists the tasks and plans the foreman handles (§10): out of
	// needs_you for a caller that is not the foreman, kept apart so the
	// plan tree still shows the worker's question beside the task.
	ForemanHolds []engine.NeedsYouItem `json:"foreman_holds,omitempty"`
	// Cooling lists the agents held back for quota (§8, §10).
	Cooling []engine.CoolingAgent `json:"cooling,omitempty"`
	// Held lists the queued jobs a full cap layer holds (§8.1); a paused
	// scope's queued jobs are never among them.
	Held []engine.HeldJob `json:"held,omitempty"`
	// Pauses lists the dispatch pauses that stand (§8.3): scope, start,
	// origin, the jobs still draining and the queued jobs each holds.
	Pauses []engine.LivePause `json:"pauses,omitempty"`
	// Retries lists the queued jobs waiting out an infrastructure
	// backoff (§5.1): rendered as `retry in 5m: <failure>`.
	Retries []engine.InfraRetry `json:"retries,omitempty"`
	// Instructions names the projects with project instructions (§5.9):
	// source, version, size and digest; the text only when asked for.
	Instructions     []engine.StatusInstructions     `json:"instructions,omitempty"`
	RoleInstructions []engine.StatusRoleInstructions `json:"role_instructions,omitempty"`
	Skills           []engine.StatusSkill            `json:"skills,omitempty"`
	// LandSyncs lists the projects whose land target lags the default
	// branch (§7.1), rendered on the project's line.
	LandSyncs []engine.StatusLandSync `json:"land_syncs,omitempty"`
	// RetroOffers lists each project's open retro offer with its tasks
	// and flags (§14.5), rendered after the plans.
	RetroOffers []engine.StatusRetroOffer `json:"retro_offers,omitempty"`
	// Releases lists the live releases in scope with their state and,
	// when held, why (§7.1), rendered after the plans.
	Releases []engine.StatusRelease `json:"releases,omitempty"`
	// PlanScope is set when the status was asked for one plan: its
	// spend, land head, newest timeline items and the remaining scope's
	// shape.
	PlanScope *engine.PlanScope `json:"plan_scope,omitempty"`
}

// Status reads the engine's own state (§13): which process it is, since
// when, and the jobs by status. The plans list keeps every live plan
// and the newest finished ones only.
func (c *Client) Status(ctx context.Context) (Status, error) {
	return c.status(ctx, false, false)
}

// StatusWithInstructions is Status with the full project instruction
// text (§5.9), for the foreman's status tool.
func (c *Client) StatusWithInstructions(ctx context.Context) (Status, error) {
	return c.status(ctx, true, false)
}

// StatusWithAgents is Status with the broken agents' needs-you entries
// added to a project reader's queue (`agents` on /v1/status): what
// `brigada top --project` shows beside the project's own entries, in one
// status call. An unscoped reader's queue lists them anyway.
func (c *Client) StatusWithAgents(ctx context.Context) (Status, error) {
	return c.statusQuery(ctx, false, false, "agents=1")
}

// StatusAll is Status with every finished plan listed, not only the
// newest few (§10): `all` on /v1/status — the MCP status tool's all
// parameter, `brigada status --all`. withText is
// StatusWithInstructions's flag.
func (c *Client) StatusAll(ctx context.Context, withText bool) (Status, error) {
	return c.status(ctx, withText, true)
}

// StatusPlan is the status narrowed to one plan (§10): `plan` on
// /v1/status — `brigada status --plan`, the MCP status tool's plan
// argument. Its PlanScope is set; the global sections are empty.
func (c *Client) StatusPlan(ctx context.Context, plan int64) (Status, error) {
	var st Status
	path := "/v1/status?plan=" + strconv.FormatInt(plan, 10)
	if c.readProject != 0 {
		path += "&project=" + strconv.FormatInt(c.readProject, 10)
	}
	if err := c.call(ctx, http.MethodGet, path, nil, &st); err != nil {
		return Status{}, err
	}
	return st, nil
}

// StatusSince is Status (StatusAll with all) with the whole foreman
// reports whose event id is above since in Reports (§10): `brigada
// status --json --reports-since`, and `brigada wait`'s one read per poll.
func (c *Client) StatusSince(ctx context.Context, all bool, since int64) (Status, error) {
	return c.statusQuery(ctx, false, all, "reports_since="+strconv.FormatInt(since, 10))
}

func (c *Client) status(ctx context.Context, withText, all bool) (Status, error) {
	return c.statusQuery(ctx, withText, all, "")
}

func (c *Client) statusQuery(ctx context.Context, withText, all bool, extra string) (Status, error) {
	var st Status
	path := "/v1/status"
	sep := "?"
	if c.readProject != 0 {
		path += sep + "project=" + strconv.FormatInt(c.readProject, 10)
		sep = "&"
	}
	if withText {
		path += sep + "instructions=1"
		sep = "&"
	}
	if all {
		path += sep + "all=1"
		sep = "&"
	}
	if extra != "" {
		path += sep + extra
	}
	if err := c.call(ctx, http.MethodGet, path, nil, &st); err != nil {
		return Status{}, err
	}
	return st, nil
}

// Stats reads the outcome record per project (§8) through /v1/stats:
// each agent's attempts, successes and score per class, the
// registered-but-unrecorded ones at attempts 0. projectID names one
// project; 0 names none, which for a foreman token means its own
// project (§12.1) and for a client or admin every project.
func (c *Client) Stats(ctx context.Context, projectID int64) ([]engine.ProjectStats, error) {
	if projectID == 0 {
		projectID = c.readProject
	}
	path := "/v1/stats"
	if projectID != 0 {
		path += "?project=" + strconv.FormatInt(projectID, 10)
	}
	var out []engine.ProjectStats
	if err := c.call(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Capacity reads the capacity snapshot (§12.2) through /v1/capacity:
// per agent the effective cap, the layer that sets it, the running
// jobs, the quota state and the cost weight; per layer — each runner,
// each account, each capped model, each active plan of the project and
// global — the cap, the use and the queue depth. projectID limits the
// plan layer to one project's active plans; 0 names none, which for a
// foreman token means its own project (§12.1) and for a client or
// admin means every project's.
func (c *Client) Capacity(ctx context.Context, projectID int64) (engine.CapacitySnapshot, error) {
	if projectID == 0 {
		projectID = c.readProject
	}
	path := "/v1/capacity"
	if projectID != 0 {
		path += "?project=" + strconv.FormatInt(projectID, 10)
	}
	var snap engine.CapacitySnapshot
	if err := c.call(ctx, http.MethodGet, path, nil, &snap); err != nil {
		return engine.CapacitySnapshot{}, err
	}
	return snap, nil
}

// TaskSubmit is one task submitted whole, as the debug path sends it
// (§12.1): the repo and base ref, the spec verbatim, and the check. The
// worker prompt is the engine's to compose (§1.4), never the caller's.
type TaskSubmit struct {
	RepoURL  string
	BaseRef  string
	Title    string
	Spec     string
	CheckCmd string
	Class    string
	Harness  string
	Labels   []string
	// Skills names, in order, the project's imported skills the task's
	// prompts carry (§5.10); nil or empty = none.
	Skills []string
	// ToolGrants are the Claude Code permission patterns the task grants
	// its worker (§6.1), each one of engine.ToolGrantAllowlist; nil or
	// empty = none.
	ToolGrants []string
}

// TaskSubmitResult names what the submit created.
type TaskSubmitResult struct {
	Answer    engine.Answer
	ProjectID int64
	TaskID    int64
	JobID     int64
	Run       int
}

// SubmitTask creates one task with its first work job queued (§12.1, the
// debug path until the foreman's plan tools exist).
func (c *Client) SubmitTask(ctx context.Context, t TaskSubmit) (TaskSubmitResult, error) {
	body := taskSubmitRequest{
		RepoURL:    t.RepoURL,
		BaseRef:    t.BaseRef,
		Title:      t.Title,
		Spec:       t.Spec,
		CheckCmd:   t.CheckCmd,
		Class:      t.Class,
		Harness:    t.Harness,
		Labels:     t.Labels,
		Skills:     t.Skills,
		ToolGrants: t.ToolGrants,
	}
	var out taskSubmitResponse
	if err := c.call(ctx, http.MethodPost, "/v1/tasks", body, &out); err != nil {
		return TaskSubmitResult{}, err
	}
	return TaskSubmitResult{
		Answer:    engine.Answer(out.Answer),
		ProjectID: out.ProjectID,
		TaskID:    out.TaskID,
		JobID:     out.JobID,
		Run:       out.Run,
	}, nil
}

// PlanCreate is a plan_create call as the bridge sends it (§6.2, §12.1,
// §12.2): the plan's title, its tasks — each may depend on
// others of the plan by name — and, for a caller that is not the project's foreman,
// the repo URL naming the project. A foreman token's own project is the
// only one it may plan in, so it leaves RepoURL empty.
type PlanCreate struct {
	RepoURL string
	Title   string
	Tasks   []PlanTask
}

// PlanTask is one task of the plan (§6.1): title, name, spec,
// check, class and dependencies; an empty class means implement.
type PlanTask struct {
	Tier   string `json:"tier,omitempty"`
	Effort string `json:"effort,omitempty"`
	// ReviewTier and ReviewEffort are the task's own tier and effort for
	// its reviews (§7, §8); empty = the engine default.
	ReviewTier   string `json:"review_tier,omitempty"`
	ReviewEffort string `json:"review_effort,omitempty"`
	// Caps overrides the round caps (fix_rounds, review_rounds, restart);
	// absent keys keep the engine default.
	Caps  map[string]int `json:"caps,omitempty"`
	Title string
	Name  string   // the handle other tasks name in Deps; '' = unnamed
	Deps  []string // names of tasks of the same plan this one waits for
	Base  string   // the one of Deps whose branch the work starts from; '' = the default rule
	// Continue names the one of Deps whose author's session the task's
	// first work job resumes (§6.1); '' = start fresh.
	Continue string
	Spec     string
	Check    string
	Class    string
	// ExtraRepos are read-only repositories for the task (§5.8): nil
	// inherits the project default, a non-nil list (even empty) replaces
	// it.
	ExtraRepos []engine.ExtraRepo
	// Skills names, in order, the project's imported skills the task's
	// prompts carry (§5.10); nil or empty = none.
	Skills []string `json:"skills,omitempty"`
	// WaitLanded marks a dependent whose release waits for landing, not
	// mere completion (§6.1); default false.
	WaitLanded bool `json:"wait_landed,omitempty"`
	// ToolGrants are the Claude Code permission patterns the task grants
	// its worker (§6.1), each one of engine.ToolGrantAllowlist; nil or
	// empty = none.
	ToolGrants []string `json:"tool_grants,omitempty"`
	// Closes and Refs (§6.1) are the issue numbers the task's work
	// finishes and does part of; absent or empty = none.
	Closes []int64 `json:"closes,omitempty"`
	Refs   []int64 `json:"refs,omitempty"`
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string `json:"commit_lines,omitempty"`
	// Retro marks the task a retro (§14.1): plan_create takes it only as
	// the one task of a plan answering the open retro offer, and
	// plan_amend never adds one.
	Retro bool `json:"retro,omitempty"`
}

// PlanCreateResult names what the call created: the plan, the first
// ready task with its queued work job, every task, and the plan's kept
// shape.
type PlanCreateResult struct {
	Answer engine.Answer
	PlanID int64
	TaskID int64
	JobID  int64
	Tasks  []PlanCreatedTask
	// State and Reasons: the plan's state, and why it waits when the
	// approval limit holds it (§6.3).
	State   string
	Reasons []string
	// Shape is the plan's kept shape (§6.2 "Plan shape"), the twelve
	// summary fields; an unknown estimate stays nil, never zero.
	Shape engine.PlanShape
}

// PlanCreatedTask is one task the plan made; JobID is 0 while the task
// waits on its dependencies.
type PlanCreatedTask struct {
	TaskID int64
	Name   string
	JobID  int64
}

// CreatePlan creates a plan with its tasks and the work job of each
// task without dependencies queued
// (§6.2, §12.1). idemKey is the call's idempotency key, minted per
// logical call by the caller that knows what makes one — the bridge
// hashes the tool call's arguments — so a repeated call replays the
// first answer instead of planning twice.
func (c *Client) CreatePlan(ctx context.Context, p PlanCreate, idemKey string) (PlanCreateResult, error) {
	body := planCreateRequest{RepoURL: p.RepoURL, Title: p.Title, Tasks: make([]planTaskBody, len(p.Tasks))}
	for i, t := range p.Tasks {
		body.Tasks[i] = planTaskBody{Title: t.Title, Name: t.Name, Deps: t.Deps, Base: t.Base, Continue: t.Continue, Spec: t.Spec, Check: t.Check, Class: t.Class, Tier: t.Tier, Effort: t.Effort, ReviewTier: t.ReviewTier, ReviewEffort: t.ReviewEffort, Caps: t.Caps, ExtraRepos: t.ExtraRepos, Skills: t.Skills, WaitLanded: t.WaitLanded, ToolGrants: t.ToolGrants, Closes: t.Closes, Refs: t.Refs, CommitLines: t.CommitLines, Retro: t.Retro}
	}
	var out planCreateResponse
	if err := c.callKeyed(ctx, http.MethodPost, "/v1/plans", idemKey, body, &out); err != nil {
		return PlanCreateResult{}, err
	}
	res := PlanCreateResult{
		Answer:  engine.Answer(out.Answer),
		PlanID:  out.PlanID,
		TaskID:  out.TaskID,
		JobID:   out.JobID,
		State:   out.State,
		Reasons: out.Reasons,
		Shape:   out.Shape,
	}
	for _, t := range out.Tasks {
		res.Tasks = append(res.Tasks, PlanCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	return res, nil
}

// DeclineRetroOffer declines the open retro offer of the foreman
// token's project with a reason (§12.2, §14.1) and returns the declined
// tasks. It sends no idempotency key: the call acts on the offer open
// now, and the engine refuses a repeat ("no retro offer is open") instead
// of replaying the first answer.
func (c *Client) DeclineRetroOffer(ctx context.Context, reason string) ([]int64, error) {
	var out retroDeclineResponse
	if err := c.callKeyed(ctx, http.MethodPost, "/v1/foreman/retro-decline", "", retroDeclineRequest{Reason: reason}, &out); err != nil {
		return nil, err
	}
	return out.Tasks, nil
}

// RetroMark marks a task of the foreman token's project for a retro
// with a reason (§12.2, §14.1). A repeat under the same idempotency key
// returns the first call's result and records no second mark.
func (c *Client) RetroMark(ctx context.Context, task int64, reason, key string) error {
	var out retroMarkResponse
	return c.callKeyed(ctx, http.MethodPost, "/v1/foreman/retro-mark", key, retroMarkRequest{Task: task, Reason: reason}, &out)
}

// PlanAmend is a plan_amend call as the bridge sends it (§12.2): tasks to
// add, tasks to cancel, and waiting tasks whose dependencies are
// re-pointed, tier or effort changes for waiting or parked tasks, and spec
// edits of pending tasks.
// Tasks and dependencies name tasks of the plan by name, or
// by id as a decimal.
type PlanAmend struct {
	Add      []PlanTask
	Cancel   []PlanCancel
	Retarget []PlanRetarget
	Retier   []PlanRetier
	Respec   []PlanRespec
	Note     []PlanNote
}

// PlanNote sets the pending note of a task (§6.2): the words its next
// worker job carries in its prompt. An empty Note clears the pending one.
type PlanNote struct {
	Task string
	Note string
}

// PlanCancel names one task to cancel, by name or by id as a decimal,
// with an optional reason recorded verbatim on its cancellation.
type PlanCancel struct {
	Task   string
	Reason string
}

// PlanRespec edits the spec of a pending task: Mode replace (the default)
// or append. Skills, when not nil, replaces the task's recorded skills.
// ToolGrants, when not nil, replaces the task's tool grants (§6.1).
type PlanRespec struct {
	Task       string
	Spec       string
	Mode       string
	Skills     []string
	ToolGrants []string
	// Closes and Refs replace the task's issue numbers (§6.1); nil keeps
	// each list, an empty one clears it.
	Closes []int64
	Refs   []int64
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string
}

// PlanRetier changes a waiting or parked task's tier, effort, review tier or
// review effort; empty keeps it. Skills, when not nil, replaces the
// recorded skills of a task that has not started.
type PlanRetier struct {
	Task         string
	Tier         string
	Effort       string
	ReviewTier   string
	ReviewEffort string
	Caps         map[string]int // merged key by key into the task's caps
	Skills       []string       // nil keeps the recorded skills
}

// PlanRetarget replaces one waiting task's whole dependency set.
type PlanRetarget struct {
	Task string
	Deps []string
	Base string
	// Continue names the one of Deps whose author's session the task
	// continues (§6.1); '' = the default rule.
	Continue string
}

// PlanAmendResult names what the amendment did: the plan's state after it,
// the added tasks, the ids cancelled and re-pointed, the tasks it started
// (a work job queued), the added or respecified tasks a plan rule held, why the plan
// waits for approval if it does, and the kept shape the amendment leaves
// with its growth against the plan's approved shape.
type PlanAmendResult struct {
	PlanID     int64
	State      string
	Added      []PlanCreatedTask
	Cancelled  []int64
	Retargeted []int64
	Retiered   []int64
	Respecced  []int64
	Noted      []int64
	Started    []PlanCreatedTask
	Held       []PlanHeldTask
	Reasons    []string
	// Shape is the kept shape the amendment leaves (§6.2 "Plan shape"),
	// and Growth its compact growth summary (§6.3 "Summaries and
	// invariants"): Baseline, null for a plan that was never active;
	// Current, the projected shape's five fields; and Exceeded, the
	// dimensions over their limits, an empty list and never null.
	Shape  engine.PlanShape
	Growth engine.GrowthSummary
}

// PlanHeldTask is one added or respecified task a plan rule held, with the rule's name.
type PlanHeldTask struct {
	TaskID int64
	Name   string
	Reason string
}

// AmendPlan amends a live plan (§12.2). idemKey is the call's
// idempotency key, minted per logical call by the bridge.
func (c *Client) AmendPlan(ctx context.Context, plan int64, a PlanAmend, idemKey string) (PlanAmendResult, error) {
	var body planAmendRequest
	for _, c := range a.Cancel {
		body.Cancel = append(body.Cancel, planCancelBody{Task: c.Task, Reason: c.Reason})
	}
	for _, t := range a.Add {
		body.Add = append(body.Add, planTaskBody{Title: t.Title, Name: t.Name, Deps: t.Deps, Base: t.Base, Continue: t.Continue, Spec: t.Spec, Check: t.Check, Class: t.Class, Tier: t.Tier, Effort: t.Effort, ReviewTier: t.ReviewTier, ReviewEffort: t.ReviewEffort, Caps: t.Caps, ExtraRepos: t.ExtraRepos, Skills: t.Skills, WaitLanded: t.WaitLanded, ToolGrants: t.ToolGrants, Closes: t.Closes, Refs: t.Refs, CommitLines: t.CommitLines, Retro: t.Retro})
	}
	for _, rt := range a.Retarget {
		body.Retarget = append(body.Retarget, planRetargetBody{Task: rt.Task, Deps: rt.Deps, Base: rt.Base, Continue: rt.Continue})
	}
	for _, rt := range a.Retier {
		body.Retier = append(body.Retier, planRetierBody{Task: rt.Task, Tier: rt.Tier, Effort: rt.Effort, ReviewTier: rt.ReviewTier, ReviewEffort: rt.ReviewEffort, Caps: rt.Caps, Skills: rt.Skills})
	}
	for _, rs := range a.Respec {
		body.Respec = append(body.Respec, planRespecBody{Task: rs.Task, Spec: rs.Spec, Mode: rs.Mode, Skills: rs.Skills, ToolGrants: rs.ToolGrants, Closes: rs.Closes, Refs: rs.Refs, CommitLines: rs.CommitLines})
	}
	for _, n := range a.Note {
		body.Note = append(body.Note, planNoteBody{Task: n.Task, Note: n.Note})
	}
	var out planAmendResponse
	path := "/v1/plans/" + strconv.FormatInt(plan, 10) + "/amend"
	if err := c.callKeyed(ctx, http.MethodPost, path, idemKey, body, &out); err != nil {
		return PlanAmendResult{}, err
	}
	res := PlanAmendResult{PlanID: out.PlanID, State: out.State, Cancelled: out.Cancelled, Retargeted: out.Retargeted, Retiered: out.Retiered, Respecced: out.Respecced, Noted: out.Noted, Reasons: out.Reasons, Shape: out.Shape, Growth: out.Growth}
	for _, t := range out.Added {
		res.Added = append(res.Added, PlanCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	for _, t := range out.Started {
		res.Started = append(res.Started, PlanCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	for _, h := range out.Held {
		res.Held = append(res.Held, PlanHeldTask{TaskID: h.TaskID, Name: h.Name, Reason: h.Reason})
	}
	return res, nil
}

// PlanDecisionResult is what approving or rejecting a plan did (§6.3):
// the plan's new state, for an approval the first wave's tasks with
// their queued work jobs — for an active plan's held tasks, the ones
// released, and in Held those the plan budget held again — and the
// key=value pairs a stop-asking approval changed, and in Unchanged one
// line per released hold whose setting it left alone, saying why.
type PlanDecisionResult struct {
	PlanID    int64
	State     string
	Tasks     []PlanCreatedTask
	Held      []PlanHeldTask
	Settings  []string
	Unchanged []string
}

// ApprovePlan is the user's yes (§6.3): the plan's first wave queues.
// andStopAsking also changes the one setting each hold reason maps to,
// through the `brigada project set` path. A plan that is not there is
// the API's not-found error, one not awaiting approval its conflict.
func (c *Client) ApprovePlan(ctx context.Context, plan int64, andStopAsking bool) (PlanDecisionResult, error) {
	return c.decidePlanBody(ctx, plan, "approve", planDecisionRequest{AndStopAsking: andStopAsking})
}

// RejectPlan is the user's no (§6.3): the plan's tasks are cancelled.
func (c *Client) RejectPlan(ctx context.Context, plan int64) (PlanDecisionResult, error) {
	return c.decidePlan(ctx, plan, "reject")
}

// ApprovePlanVersion is ApprovePlan for the plan version the user was
// shown (§4.6): the plan must belong to repoURL's project and
// still be at version, else the API refuses with its stale_plan 409 and
// nothing is applied. andStopAsking is ApprovePlan's.
func (c *Client) ApprovePlanVersion(ctx context.Context, repoURL string, plan, version int64, andStopAsking bool) (PlanDecisionResult, error) {
	return c.decidePlanBody(ctx, plan, "approve", planDecisionRequest{RepoURL: repoURL, Version: version, AndStopAsking: andStopAsking})
}

// RejectPlanVersion is RejectPlan for the plan version the user was
// shown; see ApprovePlanVersion.
func (c *Client) RejectPlanVersion(ctx context.Context, repoURL string, plan, version int64) (PlanDecisionResult, error) {
	return c.decidePlanBody(ctx, plan, "reject", planDecisionRequest{RepoURL: repoURL, Version: version})
}

func (c *Client) decidePlan(ctx context.Context, plan int64, verb string) (PlanDecisionResult, error) {
	return c.decidePlanBody(ctx, plan, verb, planDecisionRequest{})
}

func (c *Client) decidePlanBody(ctx context.Context, plan int64, verb string, body planDecisionRequest) (PlanDecisionResult, error) {
	var out planDecisionResponse
	path := "/v1/plans/" + strconv.FormatInt(plan, 10) + "/" + verb
	if err := c.call(ctx, http.MethodPost, path, body, &out); err != nil {
		return PlanDecisionResult{}, err
	}
	return out.result(), nil
}

// result is the answer as the client returns it.
func (out planDecisionResponse) result() PlanDecisionResult {
	res := PlanDecisionResult{PlanID: out.PlanID, State: out.State, Settings: out.Settings, Unchanged: out.Unchanged}
	for _, t := range out.Tasks {
		res.Tasks = append(res.Tasks, PlanCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	for _, h := range out.Held {
		res.Held = append(res.Held, PlanHeldTask{TaskID: h.TaskID, Name: h.Name, Reason: h.Reason})
	}
	return res
}

// TaskAnswerResult names what an answer did: the questions row it
// filled and the job that carries the answer to its worker.
type TaskAnswerResult struct {
	Answer     engine.Answer
	QuestionID int64
	JobID      int64
	Run        int
}

// AcceptPlan accepts a plan its review parked at needs_foreman as
// reviewed, with the reason recorded (§6.2, §12.2); the plan proceeds as
// a spent round's verdict does. idemKey is the call's idempotency key,
// minted per logical call by the bridge (§12.1). A plan that is not
// there is the API's not-found error, one not parked its conflict.
func (c *Client) AcceptPlan(ctx context.Context, plan int64, reason, idemKey string) (PlanDecisionResult, error) {
	var out planDecisionResponse
	path := "/v1/plans/" + strconv.FormatInt(plan, 10) + "/accept"
	if err := c.callKeyed(ctx, http.MethodPost, path, idemKey, planAcceptRequest{Reason: reason}, &out); err != nil {
		return PlanDecisionResult{}, err
	}
	res := PlanDecisionResult{PlanID: out.PlanID, State: out.State}
	for _, t := range out.Tasks {
		res.Tasks = append(res.Tasks, PlanCreatedTask{TaskID: t.TaskID, Name: t.Name, JobID: t.JobID})
	}
	return res, nil
}

// Answer answers a task worker's question (§3, §12.1, §12.2): the task
// must be parked at needs_foreman by its question; the answer resumes
// the author's session, verbatim. idemKey is the call's idempotency
// key, minted per logical call by the bridge (§12.1).
func (c *Client) Answer(ctx context.Context, task int64, text, idemKey string) (TaskAnswerResult, error) {
	var out taskAnswerResponse
	path := "/v1/tasks/" + strconv.FormatInt(task, 10) + "/answer"
	if err := c.callKeyed(ctx, http.MethodPost, path, idemKey, taskAnswerRequest{Text: text}, &out); err != nil {
		return TaskAnswerResult{}, err
	}
	return TaskAnswerResult{
		Answer:     engine.Answer(out.Answer),
		QuestionID: out.QuestionID,
		JobID:      out.JobID,
		Run:        out.Run,
	}, nil
}

// TaskRestartResult names what a task_restart did: the fresh work job,
// or — Answer pending, under stop_running — the live job that is
// stopping, whose end queues the fresh attempt.
type TaskRestartResult struct {
	Answer engine.Answer
	JobID  int64
	Run    int
}

// RestartTask restarts a parked task (§3, §5.6, §12.1, §12.2): a fresh
// work attempt from the task's base, the note handed to the worker
// verbatim when there is one. stopRunning also restarts a task whose job
// is live: a running job stops keeping its branch, and its end queues
// the fresh attempt seeded from it. continueStopped starts the fresh
// attempt from the pushed branch of the time-capped or stalled run, or
// of the check that could not run, that parked the task, and is refused
// for any other park. idemKey as in Answer.
func (c *Client) RestartTask(ctx context.Context, task int64, note string, stopRunning, continueStopped bool, idemKey string) (TaskRestartResult, error) {
	var out taskRestartResponse
	path := "/v1/tasks/" + strconv.FormatInt(task, 10) + "/restart"
	if err := c.callKeyed(ctx, http.MethodPost, path, idemKey, taskRestartRequest{Note: note, StopRunning: stopRunning, Continue: continueStopped}, &out); err != nil {
		return TaskRestartResult{}, err
	}
	return TaskRestartResult{
		Answer: engine.Answer(out.Answer),
		JobID:  out.JobID,
		Run:    out.Run,
	}, nil
}

// LandRetryResult names what a land_retry did (#133): Outcome is one of
// engine.LandRetryQueued (JobID the land job), LandRetryHeld,
// LandRetryStaleBase or LandRetryRefused (Reason says why).
type LandRetryResult struct {
	TaskID  int64
	Outcome string
	JobID   int64
	Reason  string
}

// RetryLanding runs the land rule again for a task parked by a rejected
// push, an environment failure or a failed land check (#133). A refusal
// is an outcome, not an error, and it is replayed under idemKey like any
// answer: a key must not outlive the park it was minted for.
func (c *Client) RetryLanding(ctx context.Context, task int64, idemKey string) (LandRetryResult, error) {
	var out taskLandRetryResponse
	path := "/v1/tasks/" + strconv.FormatInt(task, 10) + "/land-retry"
	if err := c.callKeyed(ctx, http.MethodPost, path, idemKey, struct{}{}, &out); err != nil {
		return LandRetryResult{}, err
	}
	return LandRetryResult{TaskID: out.TaskID, Outcome: out.Outcome, JobID: out.JobID, Reason: out.Reason}, nil
}

// SetCommitMessage records the commit message of a task parked for a
// missing or incomplete one (§7.1) and reports what the land rule then
// did. idemKey as in Answer.
func (c *Client) SetCommitMessage(ctx context.Context, task int64, message, idemKey string) (engine.CommitMessageResult, error) {
	var out taskCommitMessageResponse
	path := "/v1/tasks/" + strconv.FormatInt(task, 10) + "/commit-message"
	if err := c.callKeyed(ctx, http.MethodPost, path, idemKey, taskCommitMessageRequest{Message: message}, &out); err != nil {
		return engine.CommitMessageResult{}, err
	}
	return engine.CommitMessageResult{TaskID: out.TaskID, Outcome: out.Outcome, JobID: out.JobID, Reason: out.Reason}, nil
}

// SetTaskWait sets the link of a task parked at needs_foreman to the task
// it waits for, or clears it with waitsOn 0 (§6.1, §12.2). idemKey as in
// Answer.
func (c *Client) SetTaskWait(ctx context.Context, task, waitsOn int64, idemKey string) error {
	var out taskWaitResponse
	path := "/v1/tasks/" + strconv.FormatInt(task, 10) + "/wait"
	return c.callKeyed(ctx, http.MethodPost, path, idemKey, taskWaitRequest{WaitsOn: waitsOn}, &out)
}

// RetireTasks retires tasks that will not land (§6.2, §12.1): their live
// jobs stop, their land holds drop, their branches stay untouched and
// their plans close over them, each retirement recorded with the reason
// verbatim. idemKey as in Answer.
func (c *Client) RetireTasks(ctx context.Context, tasks []int64, reason, idemKey string) (engine.RetireResult, error) {
	var out engine.RetireResult
	if err := c.callKeyed(ctx, http.MethodPost, "/v1/tasks/retire", idemKey, taskRetireRequest{Tasks: tasks, Reason: reason}, &out); err != nil {
		return engine.RetireResult{}, err
	}
	return out, nil
}

// CancelJob stops a live job (§12.1). The engine's answers — ok, already,
// gone — come back as engine answers, not errors.
func (c *Client) CancelJob(ctx context.Context, jobID int64) (engine.Answer, error) {
	var out struct {
		Answer string `json:"answer"`
	}
	path := "/v1/jobs/" + strconv.FormatInt(jobID, 10) + "/cancel"
	if err := c.call(ctx, http.MethodPost, path, struct{}{}, &out); err != nil {
		return "", err
	}
	return engine.Answer(out.Answer), nil
}

// ResetAgent clears broken and cooling (§8) on the agents of a harness
// and model through /v1/agents/reset; it returns how many agents
// matched. An unknown pair is the API's not-found error.
func (c *Client) ResetAgent(ctx context.Context, harness, model string) (int, error) {
	body := agentResetRequest{Harness: harness, Model: model}
	var out struct {
		Reset int `json:"reset"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/agents/reset", body, &out); err != nil {
		return 0, err
	}
	return out.Reset, nil
}

// ForemanEvents long-polls the token's project for pending judgment
// events (§4.2, §12.2): the events tool's call, and a headless turn's
// token may use it too. wait bounds the long-poll; the engine caps it.
// The events come back rendered exactly as the wake prompt renders them,
// consumed by the read — an empty answer says "no new events".
func (c *Client) ForemanEvents(ctx context.Context, wait time.Duration) (engine.ForemanInbox, error) {
	body := struct {
		WaitSeconds float64 `json:"wait_seconds"`
	}{wait.Seconds()}
	var out engine.ForemanInbox
	if err := c.call(ctx, http.MethodPost, "/v1/events", body, &out); err != nil {
		return engine.ForemanInbox{}, err
	}
	if out.UserMessages == nil {
		out.UserMessages = []foreman.UserMessage{}
	}
	return engine.ForemanInbox{Events: nonNil(out.Events), UserMessages: out.UserMessages}, nil
}

// Issue reads one issue or pull request of the token's own project
// (§12.1 issues, §12.2 issue_read): number names it on the project's
// own repository, which the token's project alone picks — never an
// argument — and comments asks for the comments too. A refusal carries
// the reason in its message: the repository is not on GitHub and the
// project sets no tracker (tracker=gitea and tracker_url name a Gitea
// forge), the tracker is none, gh is missing or not logged in, the
// number does not exist.
func (c *Client) Issue(ctx context.Context, number int, comments bool) (engine.Issue, error) {
	path := "/v1/issues/" + strconv.Itoa(number)
	if comments {
		path += "?comments=1"
	}
	var out engine.Issue
	if err := c.call(ctx, http.MethodGet, path, nil, &out); err != nil {
		return engine.Issue{}, err
	}
	return out, nil
}

// AttachResult is the attach answer as the client reads it (§4.2 item
// 1): a created hold carries everything the attached session needs;
// the busy answer carries what made it busy — the live turn's job id,
// or the live hold's id — so the caller can wait one out and refuse
// the other without parsing words.
type AttachResult struct {
	Answer        engine.Answer
	HoldID        int64 // the created hold; a busy answer names the live hold
	JobID         int64 // a busy answer names the live foreman turn; 0 otherwise
	ForemanToken  string
	RepoURL       string
	DefaultBranch string
	LandTarget    string // the effective land target; the default branch when unset
	Harness       string
	Model         string
	Effort        string // the foreman's reasoning-effort level; '' = unset
	SessionID     string // the key's current harness session id; '' = none
	Prompt        string // the opening prompt
	FreshPrompt   string // the opening prompt with the digest; '' = none
	ExpiresAt     time.Time
}

// Attach takes the foreman's key for an attached chat (§4.2 item 1),
// naming the project by its repo URL the way every caller does (§12.1).
// force cancels a live foreman turn rather than waiting it out. A busy
// answer — a live turn, or a second live attach — is not an error: it
// comes back with Answer busy and the id that made it busy, for the
// caller to branch on.
func (c *Client) Attach(ctx context.Context, repoURL string, force bool) (AttachResult, error) {
	var out attachResponse
	err := c.call(ctx, http.MethodPost, "/v1/foreman/attach", attachRequest{RepoURL: repoURL, Force: force}, &out)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusConflict {
			var busy attachConflict
			if json.Unmarshal(se.Body, &busy) == nil {
				return AttachResult{Answer: engine.AnsBusy, JobID: busy.JobID, HoldID: busy.HoldID}, nil
			}
		}
		return AttachResult{}, err
	}
	return AttachResult{
		Answer:        engine.Answer(out.Answer),
		HoldID:        out.HoldID,
		ForemanToken:  out.ForemanToken,
		RepoURL:       out.RepoURL,
		DefaultBranch: out.DefaultBranch,
		LandTarget:    out.LandTarget,
		Harness:       out.Harness,
		Model:         out.Model,
		Effort:        out.Effort,
		SessionID:     out.SessionID,
		Prompt:        out.Prompt,
		FreshPrompt:   out.FreshPrompt,
		ExpiresAt:     out.ExpiresAt,
	}, nil
}

// AttachHeartbeat extends a live attach hold (§4.2 item 1), the way the
// runner's heartbeat extends a lease. The engine's answers — ok, gone —
// ride in the return, not as errors.
func (c *Client) AttachHeartbeat(ctx context.Context, holdID int64) (engine.Answer, error) {
	var out struct {
		Answer string `json:"answer"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/foreman/heartbeat", holdRequest{HoldID: holdID}, &out); err != nil {
		return "", err
	}
	return engine.Answer(out.Answer), nil
}

// ReleaseAttach ends an attached chat (§4.2 item 1), carrying the
// harness session id the chat ended on: a resume forks session ids,
// and the key's row must carry the id the chat reached. The engine's
// answers — ok; expired for a late release whose hold lapsed; gone —
// ride in the return; what the engine withheld or kept back is zero from
// an engine that does not know the fields.
func (c *Client) ReleaseAttach(ctx context.Context, holdID int64, sessionID string, end engine.ChatEnd) (engine.Released, error) {
	return c.releaseAttach(ctx, "/v1/foreman/release", releaseAttachRequest{HoldID: holdID, SessionID: sessionID, chatEndFields: endFields(end)})
}

// releaseAttach is the call both started releases share.
func (c *Client) releaseAttach(ctx context.Context, path string, body any) (engine.Released, error) {
	var out releaseAttachResponse
	err := c.call(ctx, http.MethodPost, path, body, &out)
	return engine.Released{Answer: engine.Answer(out.Answer), NotStored: out.SessionNotStored, Returned: out.Returned, SessionKept: out.SessionKept}, err
}

// ReleaseUnstartedAttach releases an attach hold whose CLI never started
// a chat (§4.2 item 1): the events it took return to pending uncounted
// and the key's session row stays as it was.
func (c *Client) ReleaseUnstartedAttach(ctx context.Context, holdID int64) (engine.Answer, error) {
	return c.answer(ctx, "/v1/foreman/release", releaseAttachRequest{HoldID: holdID, Unstarted: true})
}

// HealthTimeout bounds one Health probe when a caller polls for the
// engine to come up (§13): short, because a socket that is not there
// refuses at once and a live engine answers in milliseconds.
const HealthTimeout = 500 * time.Millisecond

// HealthProbe is one health probe on a short timeout, the start-on-
// demand loop's single step (§13).
func (c *Client) HealthProbe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, HealthTimeout)
	defer cancel()
	return c.Health(ctx)
}

// AskForeman sends the user's message to a project's foreman (§4.2
// item 3) through /v1/foreman/messages and returns what it did: the
// project, the event that holds it, and the wake's outcome. An empty
// repoURL names the engine's only project; idemKey, when set, makes a
// retried call send one message (§12.1).
func (c *Client) AskForeman(ctx context.Context, repoURL, text, idemKey string) (engine.AskResult, error) {
	var res engine.AskResult
	if err := c.callKeyed(ctx, http.MethodPost, "/v1/foreman/messages", idemKey, askRequest{RepoURL: repoURL, Text: text}, &res); err != nil {
		return engine.AskResult{}, err
	}
	return res, nil
}
