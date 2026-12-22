package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/version"
)

// statusFinishedKeep is how many finished plans the default status
// lists (§10): the newest done or cancelled ones — enough to see what
// landed lately — while the rest stay behind the all view, counted in
// one summary line. A foreman's session is resumed on every wake, so
// an unbounded list would grow its transcript without end.
const statusFinishedKeep = 3

// needsYouReasonLimit is the most a needs-you entry's reason line
// carries (§10): one line, about this many bytes, never a paragraph.
const needsYouReasonLimit = 160

// lastEventLimit is the most a running job's last event carries in the
// status views (§10): one line, about this many bytes.
const lastEventLimit = 120

// statusReportLines is how much of the latest foreman report the status
// shows (§10): the first few lines, the rest left to the history.
// statusReportBytes is the most report text the block carries: about
// what the event's old shared 500-byte bound kept, so even a report of
// one long line stays as short as it always was. The event keeps the
// report whole within its own bound (boundReport); the cut happens
// here, at render time, and a cut text ends with the pointer to the
// history (§9).
const (
	statusReportLines = 5
	statusReportBytes = 500
)

// reportPointer is what a cut view of a long text ends with — a foreman
// report, a review's findings: the command that shows the whole of it
// (§9).
func reportPointer(job int64) string {
	return fmt.Sprintf("… (full: brigada history --job %d)", job)
}

// statusReportView cuts the report to its first statusReportLines lines
// and about statusReportBytes — one long line is cut too — and, when it
// cut and the report names its job, ends the text with the pointer to
// the history (§9): the status block stays short while the event keeps
// the whole report.
func statusReportView(report string, job int64) string {
	text := cutRune(firstLines(report, statusReportLines), statusReportBytes)
	if text != report && job > 0 {
		return text + reportPointer(job)
	}
	return text
}

// StatusInfo is the engine's own state as the API shows it (§13): which
// process is the engine, since when, the jobs by status — and the plans
// (§6.1, §6.2) with the latest foreman report (§3, §10) and the "needs
// you" queue (§10): the tasks parked for a person and the plans waiting
// for approval. The pid and start are what the lifecycle recorded
// (RecordInstance); a store no engine of this binary has recorded shows
// zero values.
type StatusInfo struct {
	Pid       int64  `json:"pid"`
	StartedAt string `json:"started_at"`
	// EngineVersion is the version of the running engine's binary — what
	// `brigada version` prints for it (version.String()). An older engine
	// omits the field; a client reads that as "doesn't report its version".
	EngineVersion string `json:"engine_version,omitempty"`
	// RunnerVersions lists the connected runners whose version this engine
	// knows (§12.3): their last_seen_at is within RunnerStale and they have
	// called this engine since it started. Version is "" when the runner's
	// call carried no version header. A runner the engine has not heard
	// from, or one unseen past RunnerStale, is left out.
	RunnerVersions []RunnerVersion `json:"runner_versions,omitempty"`
	Jobs           map[string]int  `json:"jobs"`
	Running        []StatusJob     `json:"running"`
	// RunnerDraining is true while a runner has a restart drain pending
	// (§5.1): it finishes its running jobs and exits, and the status
	// renders the restart that waits behind them.
	RunnerDraining bool `json:"runner_draining,omitempty"`
	// ForemanMessages counts the user's messages waiting in the foreman
	// inbox (§4.2 item 3): queued while a chat is attached, a turn runs,
	// or the wake cannot happen; delivered ones are not counted.
	ForemanMessages int `json:"foreman_messages"`
	// Slots is who holds the foreman's live slot, per project (§4.6):
	// free, a headless turn or an attach, with the holder's label and
	// since when.
	Slots []Slot       `json:"slots"`
	Plans []StatusPlan `json:"plans"`
	// HiddenFinishedPlans counts the finished plans — done or
	// cancelled — the plans list left out (§10): the default keeps the
	// newest statusFinishedKeep, the all view lists every one. The
	// status views render it as the one summary line that says the
	// rest exist.
	HiddenFinishedPlans int           `json:"hidden_finished_plans,omitempty"`
	Report              *StatusReport `json:"report,omitempty"`
	// Reports are the foreman reports after the reports_since id a
	// caller passed (§10), oldest first and whole; absent when it passed
	// none. Status itself never fills it: the API does (ReportsSince).
	Reports  []StatusReport `json:"reports,omitempty"`
	NeedsYou []NeedsYouItem `json:"needs_you"`
	// ForemanHolds lists the needs-you entries the foreman holds (§10),
	// split out of NeedsYou for a caller that is not the foreman: the
	// engine's own Status keeps every entry in NeedsYou, and the API
	// moves the held ones here (SplitForemanHolds).
	ForemanHolds []NeedsYouItem `json:"foreman_holds,omitempty"`
	// Cooling lists the agents held back for quota (§8, §10): shown
	// beside the running jobs, never in the needs-you queue.
	Cooling []CoolingAgent `json:"cooling,omitempty"`
	// Held lists the queued jobs a full cap layer holds (§8.1); the
	// runner layer's are jobs waiting for a runner slot. A queued job of
	// a paused scope is never listed here: Pauses counts it.
	Held []HeldJob `json:"held,omitempty"`
	// Pauses lists the dispatch pauses that stand (§8.3), the engine's
	// first: each with its scope, start and origin, the scope's jobs
	// still draining (leased or running) and the queued jobs it holds. A
	// foreman caller sees the engine's pause and its own project's.
	Pauses []LivePause `json:"pauses,omitempty"`
	// Retries lists the queued jobs waiting out an infrastructure
	// backoff (§5.1): the job's not-before and the failure's words.
	Retries []InfraRetry `json:"retries,omitempty"`
	// Instructions lists the projects in scope that have project
	// instructions (§5.9): source, version, size and digest; the text only
	// from StatusWithInstructions.
	Instructions     []StatusInstructions     `json:"instructions,omitempty"`
	RoleInstructions []StatusRoleInstructions `json:"role_instructions,omitempty"`
	Skills           []StatusSkill            `json:"skills,omitempty"`
	// LandSyncs lists the projects whose land target lags the default
	// branch (§7.1): one entry per project with a land target set and a
	// count above zero. Rendered on the project's line.
	LandSyncs []StatusLandSync `json:"land_syncs,omitempty"`
	// RetroOffers lists the open retro offer of each project in scope
	// (§14.5): the offer with its tasks and their flags.
	RetroOffers []StatusRetroOffer `json:"retro_offers,omitempty"`
	// Releases lists the live releases in scope (§7.1), each with its state
	// and, when held, why; absent when there is none.
	Releases []StatusRelease `json:"releases,omitempty"`
	// PlanScope is set only on a plan-scoped status (StatusForPlan).
	PlanScope *PlanScope `json:"plan_scope,omitempty"`
}

// RunnerVersion is one connected runner's version in the status answer
// (§12.3): its name and the version text it last reported, "" when its
// latest call carried no version header.
type RunnerVersion struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// SkillFileDigest is a client's current digests of one skill directory: of
// its SKILL.md and of the whole tree (§5.10), each over the file text
// without the version header.
type SkillFileDigest struct {
	Digest string `json:"digest"`
	Tree   string `json:"tree,omitempty"`
}

// CompareSkillFileDigests applies skill digests supplied by a client to a
// single project's status. A skill the client sent no digest for stays
// unknown; the stored snapshot is never touched.
func (s *StatusInfo) CompareSkillFileDigests(project int64, digests map[string]SkillFileDigest) {
	for i := range s.Skills {
		sk := &s.Skills[i]
		if sk.ProjectID != project {
			continue
		}
		if d, ok := digests[sk.Name]; ok {
			changed := d.Digest != sk.Digest || (d.Tree != "" && d.Tree != sk.TreeDigest)
			sk.ChangedSinceImport = &changed
		}
	}
}

// CompareInstructionFileDigests applies file digests supplied by a client to
// a single project's status. Missing digests and roles neither imported
// nor stored by a retro remain unknown.
func (s *StatusInfo) CompareInstructionFileDigests(project int64, digests map[string]string) {
	for i := range s.RoleInstructions {
		role := &s.RoleInstructions[i]
		if role.ProjectID != project || (role.Source != SourceImported && role.Source != SourceRetro) {
			continue
		}
		if digest, ok := digests[role.Role]; ok {
			changed := digest != role.Digest
			role.ChangedSinceImport = &changed
		}
	}
}

// MarkBehindRetro applies §14.4's precedence to a single project's role
// and skill lines of a status once the client knows its file digests and, through has,
// whether the working copy's HEAD has a retro's commit among its
// ancestors: a role file or skill whose stored text a retro wrote and
// whose file still holds the text the retro replaced, in a working copy
// without the commit, is behind the retro, shown in place of changed
// since import. So is a skill a retro added (no replaced digest) whose
// file the working copy lacks, when skills is not nil — the client read
// the skills directory — and the commit is absent.
func MarkBehindRetro(roleLines []StatusRoleInstructions, skillLines []StatusSkill, project int64, roles map[string]string, skills map[string]SkillFileDigest, has func(commit string) bool) {
	for i := range roleLines {
		role := &roleLines[i]
		if role.ProjectID != project || role.Source != SourceRetro {
			continue
		}
		if digest, ok := roles[role.Role]; ok && RetroPrecedence(role.Digest, role.ReplacedDigest, digest, has(role.RetroCommit)) == RetroBehind {
			role.BehindRetro, role.ChangedSinceImport = true, nil
		}
	}
	for i := range skillLines {
		sk := &skillLines[i]
		if sk.ProjectID != project || sk.Source != SourceRetro {
			continue
		}
		d, ok := skills[sk.Name]
		switch {
		case ok && RetroPrecedence(sk.Digest, sk.ReplacedDigest, d.Digest, has(sk.RetroCommit)) == RetroBehind,
			!ok && skills != nil && sk.ReplacedDigest == "" && !has(sk.RetroCommit):
			sk.BehindRetro, sk.ChangedSinceImport = true, nil
		}
	}
}

// InfraRetry is one queued work or fix job held out of leasing by the
// infra backoff (§5.1): NotBefore is when it may be leased, Reason the
// infrastructure failure's words, flattened to one line.
type InfraRetry struct {
	ID        int64  `json:"id"`
	TaskID    int64  `json:"task_id,omitempty"`
	Kind      string `json:"kind"`
	NotBefore string `json:"not_before"`
	Reason    string `json:"reason,omitempty"`
}

// StatusJob is one job a runner holds right now (§10): which job, for
// which task, of what kind, on which agent, since when, and the
// worker's latest progress event — what it is doing, in one line. A
// foreman turn has no task; an agent-less runner's job names no agent.
type StatusJob struct {
	ID        int64  `json:"id"`
	TaskID    int64  `json:"task_id,omitempty"`
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Harness   string `json:"harness,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"` // the agent's effort level; shown as model@effort
	LeasedAt  string `json:"leased_at,omitempty"`
	LastEvent string `json:"last_event,omitempty"`
}

// StatusReport is the latest foreman report the status shows (§3, §10):
// the final message of the project's last done foreman turn — when it
// ended, and the first lines of what it said. A cut Text ends with
// `… (full: brigada history --job N)`, naming the job whose history
// holds the whole report (§9). The foreman token's scope is one
// project; a caller reading every project sees the latest report among
// them, the project named by its id.
type StatusReport struct {
	ProjectID int64 `json:"project_id"`
	JobID     int64 `json:"job_id"`
	// EventID is the report's foreman_report event: report ids grow with
	// time across projects, so a reader that keeps the highest one it has
	// seen asks for the newer ones with reports_since (§10).
	EventID   int64  `json:"event_id,omitempty"`
	CreatedAt string `json:"created_at"`
	Text      string `json:"text"`
}

// StatusPlan is one plan the status lists (§6.1, §6.2, §10): every
// live plan — active, reviewing, parked for the foreman, or waiting for
// the user's approval — and the newest finished ones, done or
// cancelled. The repo URL names whose plan it is; the tasks are the
// plan's, each with the state and branch the graph is in.
type StatusPlan struct {
	ID      int64  `json:"id"`
	RepoURL string `json:"repo_url"`
	Title   string `json:"title"`
	State   string `json:"state"`
	// Version is the plan's version, which an amendment bumps (§6.1).
	Version int64 `json:"version,omitempty"`
	// HasHeldTasks is true while a plan rule holds tasks of the plan
	// alone (§6.3).
	HasHeldTasks bool `json:"has_held_tasks,omitempty"`
	// ReviewRound, ReviewVerdict and ReviewFindings are the plan review's
	// state (§6.2): the round under way while the plan reviews, and
	// the latest verdict and findings once a round has ended. The
	// findings are the event's whole text; the short views that render
	// them cut at their own bound and point to ReviewJob's history.
	ReviewRound    int    `json:"review_round,omitempty"`
	ReviewVerdict  string `json:"review_verdict,omitempty"`
	ReviewFindings string `json:"review_findings,omitempty"`
	ReviewJob      int64  `json:"review_job,omitempty"`
	// ReviewPlacement is the leased plan review's placement kind (issue
	// #126) when it is not cross_family: same_family, same_agent or
	// unknown. Empty for cross_family (the default, left unsaid), for a
	// plan not under review and for a review no reviewer has leased yet.
	ReviewPlacement string `json:"review_placement,omitempty"`
	// WaitingAmendment is true while the plan reviews with waiting
	// amendment work (§6.2): tasks an amendment added or respecified
	// under the running round, pending its verdict, which queues the
	// next round over them.
	WaitingAmendment bool         `json:"waiting_amendment,omitempty"`
	Tasks            []StatusTask `json:"tasks"`
}

// StatusTask is one task of a status plan (§6.1).
type StatusTask struct {
	Tier          string `json:"tier,omitempty"`
	EffectiveTier string `json:"effective_tier,omitempty"`
	Effort        string `json:"effort,omitempty"`
	// EffectiveEffort is the effort the escalation ladder runs the task
	// at (§8); it equals Effort until an effort step.
	EffectiveEffort string `json:"effective_effort,omitempty"`
	// ReviewTier and ReviewEffort are the task's own tier and effort for its
	// reviews (§7, §8); empty = the engine default (review.tier,
	// review.effort), which status leaves unsaid.
	ReviewTier   string `json:"review_tier,omitempty"`
	ReviewEffort string `json:"review_effort,omitempty"`
	// ReviewPlacement is the placement kind (issue #126) of the task's
	// latest review job while the task reviews, when that job was leased
	// and the kind is not cross_family: same_family, same_agent or
	// unknown. Empty otherwise: a review no reviewer has leased names
	// its unservable reason, never a placement.
	ReviewPlacement string `json:"review_placement,omitempty"`
	// Caps are the task's own round-cap overrides (§6.1); absent keys run
	// at the engine default.
	Caps map[string]int `json:"caps,omitempty"`
	ID   int64          `json:"id"`
	// Name is the task's plan name (§6.1), empty when it has none: the
	// short handle the plan tools name tasks by, shown so a tool's
	// caller can carry it back.
	Name   string `json:"name,omitempty"`
	Title  string `json:"title"`
	Class  string `json:"class"`
	State  string `json:"state"`
	Branch string `json:"branch"` // empty while the task has no result branch yet
	// Landed is true when the task's landing is recorded and not waiting
	// at the push gate (§7.1): the land job squashed it, or a Brigada-Task
	// trailer on the default branch was detected and recorded.
	Landed bool `json:"landed,omitempty"`
	// LandedCommit is the commit the task landed as on its target
	// (§7.1), from its landing record; empty when it has none.
	LandedCommit string `json:"landed_commit,omitempty"`
	// LandReady is the land_ready gate's target state for a done task
	// (issue #87): "ready" when its land job is queued or running,
	// "held by rule land_ready: <line>" when the gate's exit 1 held the
	// landing, and "waiting (retry at <time>, last exit <n>)" when the
	// gate answered not ready and the landing is requeued on the backoff.
	// Empty when the task is not done, not implement, already landed, or
	// held by another rule.
	LandReady string `json:"land_ready,omitempty"`
	// WaitingOn names the unfinished dependencies of a task that waits
	// on them (§6.1): each by its plan name, or "#id" when unnamed.
	WaitingOn []string `json:"waiting_on,omitempty"`
	// Continues names the dependency whose author's session the task's
	// first work job resumes (§6.1), by plan name or "#id"; empty when
	// the task continues none.
	Continues string `json:"continues,omitempty"`
	// Skills names the skills the task recorded (§5.10), in order.
	Skills []string `json:"skills,omitempty"`
	// WaitLanded is true when the task's release waits for landing, not
	// mere completion (§6.1): it stays pending until every implement
	// dependency has actually landed on the target.
	WaitLanded bool `json:"wait_landed,omitempty"`
	// Marked is true when the foreman marked the task for a retro with
	// retro_mark (§14.1).
	Marked bool `json:"marked,omitempty"`
	// Note is the task's pending note (§6.2), verbatim: left by plan_amend
	// for the task's next job, gone from here once a job carries it.
	Note string `json:"note,omitempty"`
	// WaitsOn is the task a task parked at needs_foreman waits for, its
	// park's link (§6.1); 0 when the park carries none.
	WaitsOn int64 `json:"waits_on,omitempty"`
	// WaitOver is the wait_over of the standing link (§6.1) once the
	// awaited task got a landing record or ended; nil while it has not.
	WaitOver *StatusWaitOver `json:"wait_over,omitempty"`
}

// StatusWaitOver is a parked task's wait_over (§6.1): its event id, which
// `brigada wait` reports once, and how the awaited task ended — landed,
// cancelled, failed or retired.
type StatusWaitOver struct {
	Event int64  `json:"event"`
	Ended string `json:"ended"`
}

// LandedLabel words the task's landing state for the per-task lines the
// foreman reads — the status views and the digest's plan lines (§7.1,
// §10): `landed@<sha>` for a done implement task whose landing is
// recorded, `not landed` for a done implement task without one, "" for
// everything else — a task of a class that never lands, or one not done
// yet. A done task that has not landed must read differently from a
// landed one.
func (t StatusTask) LandedLabel() string {
	// The view's class is read as the class table's row by exact name: a
	// view with no class (one not read from a task) shows no label, and a
	// stored class outside the table never lands, as answer's row.
	if c, ok := lookupClass(t.Class); t.State != taskDone || !ok || !c.Lands {
		return ""
	}
	if t.Landed && t.LandedCommit != "" {
		return "landed@" + t.LandedCommit
	}
	if t.Landed {
		return "landed"
	}
	return "not landed"
}

// NeedsYouItem is one entry of the "needs you" queue (§10): something a
// person must look at — a task parked at needs_foreman or needs_user, a
// plan waiting for approval, or a plan its review parked for the
// foreman (§6.2). Kind is "task" or "plan"; Reason is what the parked
// task's latest event said, flattened to one short line —
// the worker's question for a needs_help, the review's findings for
// review changes, the check's tail or the failure's words for the rest.
type NeedsYouItem struct {
	Kind   string `json:"kind"` // "task", "plan", "foreman" (a held foreman, §4.4; ID is the project's, Title its repo URL) "agent" (a broken one, §8; ID is the agent's, Title harness/model), "release" (a held one, or a settled one whose after_release failed or is unknown, §7.1; Title is the project's repo URL, Reason the whole line) or "engine" (its abandoned drain, §8.3; ID is the pause's)
	ID     int64  `json:"id"`
	State  string `json:"state"`
	Title  string `json:"title"`
	Reason string `json:"reason,omitempty"`
	PlanID int64  `json:"plan_id,omitempty"` // the task's plan, when the entry is a task
	// ForemanHolds is true for a task or plan parked at needs_foreman that the
	// foreman will handle (§10): a live turn carries
	// its event, or an attached chat holds the project. The user's queue
	// leaves such an entry out; the foreman's list keeps it.
	ForemanHolds bool `json:"foreman_holds,omitempty"`
	// A plan awaiting approval also carries what a coordinator shows the
	// user and quotes back (§4.6): the project's repo URL, the
	// plan's version — an amendment bumps it — and its tasks.
	RepoURL string       `json:"repo_url,omitempty"`
	Version int64        `json:"version,omitempty"`
	Tasks   []StatusTask `json:"tasks,omitempty"`
}

// JobStatuses is the job statuses' fixed vocabulary, in the order the
// plain-text renderings print them: live first, then terminal. Status
// zero-fills its counts over it, and the renderers — the client's
// status command, the MCP bridge's status tool — share the order.
var JobStatuses = []string{
	statusQueued, statusLeased, statusRunning,
	statusDone, statusFailed, statusCancelled, statusStalled,
}

// Status reads the engine's own state (§13, §10). It sweeps first when a
// sweep is due (statusSweepDueTx), so the counts are the rules' current
// word: a lease a dead runner left is expired here, not counted as work.
// The sweep, when due, is its own short write transaction; the view is
// then built on a deferred, read-only snapshot, so however long it takes
// the read never holds the store's write lock. project scopes
// the plans and the needs-you queue to one project; 0 names every
// project — the API passes a foreman caller's own project, and client or
// admin callers read all of them. The plans list carries every live plan
// and only the newest statusFinishedKeep finished ones; StatusAll lists
// every finished one.
func (e *Engine) Status(ctx context.Context, project int64) (StatusInfo, error) {
	return e.status(ctx, project, StatusOptions{})
}

// StatusWithInstructions is Status with the full project instruction text
// in StatusInfo.Instructions (§5.9): the foreman reads it as data before
// it plans. Plain Status names source, version, size and digest only.
func (e *Engine) StatusWithInstructions(ctx context.Context, project int64) (StatusInfo, error) {
	return e.status(ctx, project, StatusOptions{Instructions: true})
}

// StatusAll is Status with every finished plan listed, not only the
// newest statusFinishedKeep (§10): the status tools' all view — the
// MCP status tool's all parameter, `brigada status --all`. withText is
// StatusWithInstructions's flag.
func (e *Engine) StatusAll(ctx context.Context, project int64, withText bool) (StatusInfo, error) {
	return e.status(ctx, project, StatusOptions{Instructions: withText, All: true})
}

// StatusOptions are the flags of one status read (§10): Instructions is
// StatusWithInstructions's full text, All is StatusAll's every finished
// plan, and Agents adds the broken agents' needs-you entries to a
// project's view, which lists none of its own since agents belong to no
// project — what `brigada top --project` shows beside the project's
// queue, read in the same call. An unscoped view lists them anyway.
type StatusOptions struct {
	Instructions bool
	All          bool
	Agents       bool
}

// StatusWith is Status with the flags opts names.
func (e *Engine) StatusWith(ctx context.Context, project int64, opts StatusOptions) (StatusInfo, error) {
	return e.status(ctx, project, opts)
}

func (e *Engine) status(ctx context.Context, project int64, opts StatusOptions) (StatusInfo, error) {
	withText, all := opts.Instructions, opts.All
	var info StatusInfo
	info.Running = []StatusJob{}
	info.Plans = []StatusPlan{}
	info.NeedsYou = []NeedsYouItem{}
	err := e.sweptView(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		var pid sql.NullInt64
		var started sql.NullString
		if err := tx.QueryRow("SELECT engine_pid, engine_started_at FROM meta WHERE id = 1").
			Scan(&pid, &started); err != nil {
			return fmt.Errorf("read the engine instance: %w", err)
		}
		info.Pid = pid.Int64
		info.StartedAt = started.String
		info.EngineVersion = version.String()
		query := "SELECT status, COUNT(*) FROM jobs WHERE " + statusJobsSQL("jobs")
		var args []any
		if project != 0 {
			query += " AND project_id = ?"
			args = append(args, project)
		}
		rows, err := tx.Query(query+" GROUP BY status", args...)
		if err != nil {
			return fmt.Errorf("count jobs by status: %w", err)
		}
		defer rows.Close()
		counts := make(map[string]int, len(JobStatuses))
		for rows.Next() {
			var status string
			var n int
			if err := rows.Scan(&status, &n); err != nil {
				return fmt.Errorf("count jobs by status: %w", err)
			}
			counts[status] = n
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("count jobs by status: %w", err)
		}
		for _, s := range JobStatuses {
			if _, ok := counts[s]; !ok {
				counts[s] = 0 // every status appears in the answer, at zero
			}
		}
		info.Jobs = counts
		if info.Running, err = statusRunningTx(tx, project); err != nil {
			return err
		}
		if info.ForemanMessages, err = pendingUserMessagesTx(tx, project); err != nil {
			return err
		}
		if info.Slots, err = statusSlotsTx(tx, project, now); err != nil {
			return err
		}
		if info.Plans, info.HiddenFinishedPlans, err = statusPlansTx(tx, project, all, now); err != nil {
			return err
		}
		if info.Report, err = statusReportTx(tx, project); err != nil {
			return err
		}
		if info.NeedsYou, err = statusNeedsYouTx(tx, e.cfg.Review.Family, project, now); err != nil {
			return err
		}
		// A wake the day's budget holds is its own entry (§4.3): the
		// limited-foreman line above says the CLI's limit; this one says
		// the budget spent, and what to do about it.
		budgetItems, err := e.statusWakeBudgetTx(tx, project, now)
		if err != nil {
			return err
		}
		info.NeedsYou = append(info.NeedsYou, budgetItems...)
		if opts.Agents && project != 0 {
			agents, err := brokenAgentItemsTx(tx)
			if err != nil {
				return err
			}
			info.NeedsYou = append(info.NeedsYou, agents...)
		}
		// The engine's own entry, in every view once (§8.3). It is added
		// here and not in statusNeedsYouTx, which counts per project for
		// `project list` and feeds a foreman's rotation digest.
		drain, err := abandonedDrainItemsTx(tx)
		if err != nil {
			return err
		}
		info.NeedsYou = append(info.NeedsYou, drain...)
		if info.Cooling, err = statusCoolingTx(tx, now); err != nil {
			return err
		}
		if info.Held, err = e.statusHeldTx(tx, project, now); err != nil {
			return err
		}
		if info.Pauses, err = livePausesViewTx(tx, project); err != nil {
			return err
		}
		if info.Retries, err = statusRetriesTx(tx, project, now); err != nil {
			return err
		}
		if info.RoleInstructions, info.Skills, err = statusGuidanceTx(tx, project, withText); err != nil {
			return err
		}
		if info.Instructions, err = statusInstructionsTx(tx, project, withText); err != nil {
			return err
		}
		if info.LandSyncs, err = statusLandSyncsTx(tx, project); err != nil {
			return err
		}
		if info.RetroOffers, err = statusRetroOffersTx(tx, project); err != nil {
			return err
		}
		if info.Releases, err = statusReleasesTx(tx, project); err != nil {
			return err
		}
		if info.RunnerVersions, err = e.statusRunnerVersionsTx(tx, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return StatusInfo{}, fmt.Errorf("read status: %w", err)
	}
	// The drain mark is the engine's memory, not store state (§5.1), so
	// it is read beside the store's answer, after it.
	info.RunnerDraining = e.runnerDraining()
	return info, nil
}

// statusRunnerVersionsTx lists the runners seen within RunnerStale whose
// version this engine has in memory, by name (§12.3). A runner past
// RunnerStale is not named even while its map entry remains, and one the
// engine has not heard from since it started is not named either.
func (e *Engine) statusRunnerVersionsTx(tx *sql.Tx, now time.Time) ([]RunnerVersion, error) {
	versions := e.runnerVersionsByID()
	rows, err := tx.Query(`SELECT id, name FROM runners
		WHERE last_seen_at IS NOT NULL AND last_seen_at > ? ORDER BY name, id`,
		fmtTime(now.Add(-e.cfg.RunnerStale)))
	if err != nil {
		return nil, fmt.Errorf("list the connected runners: %w", err)
	}
	defer rows.Close()
	out := []RunnerVersion{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("scan a connected runner: %w", err)
		}
		if version, ok := versions[id]; ok {
			out = append(out, RunnerVersion{Name: name, Version: version})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the connected runners: %w", err)
	}
	return out, nil
}

// statusRetriesTx lists the queued jobs still inside an infra backoff
// (§5.1), oldest first: each is the retry retryInfraFailureTx queued, so
// its task_infra_retry event carries the failure's words. A job whose
// not-before has passed is leasable and not listed.
func statusRetriesTx(tx *sql.Tx, project int64, now time.Time) ([]InfraRetry, error) {
	query := `SELECT j.id, COALESCE(j.task_id, 0), j.kind, j.not_before, e.payload
		FROM jobs j JOIN events e ON e.job_id = j.id AND e.kind = ?
		WHERE j.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)
		AND j.status = 'queued' AND j.not_before > ?`
	args := []any{evTaskInfraRetry, fmtTime(now)}
	if project != 0 {
		query += " AND j.project_id = ?"
		args = append(args, project)
	}
	rows, err := tx.Query(query+" ORDER BY j.id", args...)
	if err != nil {
		return nil, fmt.Errorf("list the infra retries: %w", err)
	}
	defer rows.Close()
	out := []InfraRetry{}
	for rows.Next() {
		var r InfraRetry
		var payload string
		if err := rows.Scan(&r.ID, &r.TaskID, &r.Kind, &r.NotBefore, &payload); err != nil {
			return nil, fmt.Errorf("list the infra retries: %w", err)
		}
		var p eventPayload
		if json.Unmarshal([]byte(payload), &p) == nil {
			r.Reason = oneLine(p.Reason, needsYouReasonLimit)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// statusSlotsTx lists the foreman slot of one project, or of every
// project with 0 (§4.6).
func statusSlotsTx(tx *sql.Tx, project int64, now time.Time) ([]Slot, error) {
	query := "SELECT id FROM projects WHERE archived_at IS NULL"
	var args []any
	if project != 0 {
		query += " AND id = ?"
		args = append(args, project)
	}
	rows, err := tx.Query(query+" ORDER BY id", args...)
	if err != nil {
		return nil, fmt.Errorf("list the projects for the slots: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the projects for the slots: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list the projects for the slots: %w", err)
	}
	rows.Close()
	slots := []Slot{}
	for _, id := range ids {
		s, err := slotTx(tx, id, now)
		if err != nil {
			return nil, err
		}
		slots = append(slots, s)
	}
	return slots, nil
}

// pendingUserMessagesTx counts the user's messages still pending in the
// foreman inbox (§4.2 item 3), for one project or, with 0, every one.
func pendingUserMessagesTx(tx *sql.Tx, project int64) (int, error) {
	query := `SELECT COUNT(*) FROM foreman_inbox i JOIN events e ON e.id = i.event_id
		WHERE i.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL) AND i.state = ? AND e.kind = ?`
	args := []any{inboxPending, evUserMessage}
	if project != 0 {
		query += " AND i.project_id = ?"
		args = append(args, project)
	}
	var n int
	if err := tx.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count the pending user messages: %w", err)
	}
	return n, nil
}

// statusRunningTx lists the jobs a runner holds (§10), oldest lease
// first: leased or running, with the agent they were dispatched to and
// the worker's latest progress event.
func statusRunningTx(tx *sql.Tx, project int64) ([]StatusJob, error) {
	query := `SELECT j.id, COALESCE(j.task_id, 0), j.kind, j.status,
			COALESCE(a.harness, ''), COALESCE(a.model, ''), COALESCE(a.effort, ''),
			COALESCE(j.last_leased, j.first_leased, ''), COALESCE(j.last_event, '')
		FROM jobs j LEFT JOIN agents a ON a.id = j.agent_id
		WHERE ` + statusJobsSQL("j") + ` AND j.status IN (?, ?)`
	args := []any{statusLeased, statusRunning}
	if project != 0 {
		query += " AND j.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY COALESCE(j.last_leased, j.first_leased, j.created_at), j.id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the running jobs: %w", err)
	}
	defer rows.Close()
	jobs := []StatusJob{}
	for rows.Next() {
		var j StatusJob
		if err := rows.Scan(&j.ID, &j.TaskID, &j.Kind, &j.Status, &j.Harness, &j.Model, &j.Effort, &j.LeasedAt, &j.LastEvent); err != nil {
			return nil, fmt.Errorf("list the running jobs: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the running jobs: %w", err)
	}
	return jobs, nil
}

// statusPlansTx lists the plans the status shows (§6.1, §6.2, §10):
// every live plan — active, reviewing, parked for the foreman (§6.2),
// or waiting for the user's approval — and the newest
// statusFinishedKeep finished ones, done or cancelled, by
// their updated_at: a finished plan's updated_at is the moment it
// finished, nothing else writes one after. all lists every finished
// plan instead; the second return is how many finished plans the list
// left out, the default view's one summary line.
func statusPlansTx(tx *sql.Tx, project int64, all bool, now time.Time) ([]StatusPlan, int, error) {
	scope := "pr.archived_at IS NULL"
	args := []any{}
	if project != 0 {
		scope += " AND p.project_id = ?"
		args = append(args, project)
	}
	var finished int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM plans p JOIN projects pr ON pr.id = p.project_id
		WHERE `+scope+` AND p.state IN ('done', 'cancelled')`, args...).Scan(&finished); err != nil {
		return nil, 0, fmt.Errorf("count the finished plans: %w", err)
	}
	// The review's latest job is where the history holds the verdict
	// whole (§9): the short views that cut the findings point at it.
	planCols := `p.id, pr.repo_url, p.title, p.state, p.version, p.review_round, p.review_verdict, p.review_findings,
		COALESCE((SELECT j.id FROM jobs j WHERE j.key = 'plan_review:' || p.id ORDER BY j.id DESC LIMIT 1), 0),
		COALESCE(p.amend_batch, '')`
	finishedQuery := `SELECT ` + planCols + `
		FROM plans p JOIN projects pr ON pr.id = p.project_id
		WHERE ` + scope + ` AND p.state IN ('done', 'cancelled')
		ORDER BY p.updated_at DESC, p.id DESC`
	if !all {
		finishedQuery += fmt.Sprintf(" LIMIT %d", statusFinishedKeep)
	}
	fin, err := statusPlanRows(tx, finishedQuery, args...)
	if err != nil {
		return nil, 0, err
	}
	live, err := statusPlanRows(tx, `SELECT `+planCols+`
		FROM plans p JOIN projects pr ON pr.id = p.project_id
		WHERE `+scope+` AND p.state IN ('active', 'reviewing', 'needs_foreman', 'pending_approval') ORDER BY p.id`, args...)
	if err != nil {
		return nil, 0, err
	}
	plans := append(fin, live...)
	sort.Slice(plans, func(i, j int) bool { return plans[i].ID < plans[j].ID })
	for i := range plans {
		if plans[i].Tasks, err = statusPlanTasksTx(tx, plans[i].ID, now); err != nil {
			return nil, 0, err
		}
		held, err := ruleHeldTasksTx(tx, plans[i].ID)
		if err != nil {
			return nil, 0, err
		}
		plans[i].HasHeldTasks = len(held) > 0
		if plans[i].State == planReviewing && plans[i].ReviewJob != 0 {
			if plans[i].ReviewPlacement, err = statusPlacementTx(tx, plans[i].ReviewJob); err != nil {
				return nil, 0, err
			}
		}
	}
	return plans, finished - len(fin), nil
}

// statusPlanRows reads the plan rows a status query selects, in the
// query's own order; the tasks are the caller's to load.
func statusPlanRows(tx *sql.Tx, query string, args ...any) ([]StatusPlan, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the status plans: %w", err)
	}
	defer rows.Close()
	plans := []StatusPlan{}
	for rows.Next() {
		var p StatusPlan
		var amendBatch string
		if err := rows.Scan(&p.ID, &p.RepoURL, &p.Title, &p.State, &p.Version, &p.ReviewRound, &p.ReviewVerdict, &p.ReviewFindings, &p.ReviewJob, &amendBatch); err != nil {
			return nil, fmt.Errorf("list the status plans: %w", err)
		}
		p.WaitingAmendment = amendBatch != ""
		plans = append(plans, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the status plans: %w", err)
	}
	return plans, nil
}

// statusPlanTasksTx reads one status plan's tasks, in id order.
func statusPlanTasksTx(tx *sql.Tx, plan int64, now time.Time) ([]StatusTask, error) {
	rows, err := tx.Query(`SELECT t.id, COALESCE(t.name, ''), t.title, t.class, t.state, COALESCE(t.branch, ''), t.tier, t.effective_tier, t.effort, t.effective_effort, t.review_tier, t.review_effort, t.caps, COALESCE(l.pushed, ''), COALESCE(l.commit_sha, ''), COALESCE(t.land_retry_at, ''), t.land_ready_exit, COALESCE(h.reason, ''), t.skills, t.wait_landed, COALESCE(t.note, ''), COALESCE(t.waits_on, 0),
			EXISTS (SELECT 1 FROM events e WHERE e.task_id = t.id AND e.kind = ?)
		FROM tasks t
		LEFT JOIN landings l ON l.task_id = t.id
		LEFT JOIN land_holds h ON h.task_id = t.id AND h.state = 'held'
		WHERE t.plan_id = ? ORDER BY t.id`, evRetroMarked, plan)
	if err != nil {
		return nil, fmt.Errorf("list the tasks of plan %d: %w", plan, err)
	}
	defer rows.Close()
	tasks := []StatusTask{}
	for rows.Next() {
		var t StatusTask
		var capsJSON, pushed, commit, retryAt, holdReason, skills string
		var exit sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &t.Title, &t.Class, &t.State, &t.Branch, &t.Tier, &t.EffectiveTier, &t.Effort, &t.EffectiveEffort, &t.ReviewTier, &t.ReviewEffort, &capsJSON, &pushed, &commit, &retryAt, &exit, &holdReason, &skills, &t.WaitLanded, &t.Note, &t.WaitsOn, &t.Marked); err != nil {
			return nil, fmt.Errorf("list the tasks of plan %d: %w", plan, err)
		}
		t.Caps = parseTaskCaps(capsJSON)
		t.Skills = taskSkillNames(skills)
		// A landing recorded as waiting sits at the push gate, not yet
		// landed (§7.1); every other landing record — pushed or local, by
		// the land job or a detected trailer — marks the task landed.
		t.Landed = pushed != "" && pushed != "waiting"
		t.LandedCommit = commit
		t.LandReady, err = landReadyState(tx, t.ID, t.State, t.Class, pushed, retryAt, holdReason, exit, now)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the tasks of plan %d: %w", plan, err)
	}
	rows.Close()
	for i := range tasks {
		if tasks[i].State == taskPending {
			if tasks[i].WaitingOn, err = statusWaitingOnTx(tx, tasks[i].ID); err != nil {
				return nil, err
			}
		}
		if tasks[i].WaitsOn != 0 {
			if tasks[i].WaitOver, err = statusWaitOverTx(tx, tasks[i].ID); err != nil {
				return nil, err
			}
		}
		if tasks[i].Continues, err = statusContinuesTx(tx, tasks[i].ID); err != nil {
			return nil, err
		}
		if tasks[i].State == taskReviewing {
			var job int64
			err := tx.QueryRow(`SELECT id FROM jobs WHERE task_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`,
				tasks[i].ID, KindReview).Scan(&job)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("read the review job of task %d: %w", tasks[i].ID, err)
			}
			if tasks[i].ReviewPlacement, err = statusPlacementTx(tx, job); err != nil {
				return nil, err
			}
		}
	}
	return tasks, nil
}

// statusPlacementTx reads the placement kind the lease recorded on a
// review job's job_agent_picked event (issue #126) and returns it when
// it is worth saying: same_family, same_agent or unknown. cross_family
// is the default and stays unsaid, and a job no lease picked an agent
// for has no event, so a waiting review shows no placement at all.
func statusPlacementTx(tx *sql.Tx, job int64) (string, error) {
	placement, err := jobPlacementTx(tx, job)
	if err != nil || placement == placeCrossFamily {
		return "", err
	}
	return placement, nil
}

// jobPlacementTx reads the placement kind the lease recorded on the
// job's job_agent_picked event (issue #126), whatever the kind; "" when
// no lease picked an agent for the job (a review waiting for a reviewer
// has none, so it is never given a label).
func jobPlacementTx(tx *sql.Tx, job int64) (string, error) {
	if job == 0 {
		return "", nil
	}
	var payload string
	err := tx.QueryRow(`SELECT payload FROM events WHERE job_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`,
		job, evJobAgentPicked).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the pick of job %d: %w", job, err)
	}
	var p eventPayload
	if json.Unmarshal([]byte(payload), &p) != nil {
		return "", nil
	}
	return p.Placement, nil
}

// placementNote words a review event's placement once (issue #126) for
// the needs-you reason and the foreman's wake text: empty for
// cross_family, the default, and for an event that carries none.
func placementNote(placement string) string {
	if placement == "" || placement == placeCrossFamily {
		return ""
	}
	return " (review placement: " + placement + ")"
}

// landReadyState words the land_ready gate's target state for one done
// implement task (issue #87): "ready" when its land job is queued or
// running, "held by rule land_ready: <line>" when the gate's exit 1 held
// the landing (the hold's stored reason), and "waiting (retry at <time>,
// last exit <n>)" when the gate answered not ready and the requeued
// landing still waits out its not-before backoff. "" when the task is
// not done, not implement, already landed, or held by another rule —
// whose needs-you entry names it — or still waiting on a dependency.
func landReadyState(tx *sql.Tx, taskID int64, state, class, pushed, retryAt, holdReason string, exit sql.NullInt64, now time.Time) (string, error) {
	if state != taskDone || !classOf(class).Lands {
		return "", nil
	}
	// A landed task (pushed or local) has no live hold: any row beside it
	// is stale, and the needs-you queue leaves it out too.
	if pushed == "pushed" || pushed == "local" {
		return "", nil
	}
	// The hold comes before the landing record: the gate's exit 1 holds
	// both the squash phase — no landing yet — and the push phase, whose
	// landing already waits at the push gate.
	if holdReason != "" {
		if landReadyHold(holdReason) {
			return holdReason, nil
		}
		return "", nil
	}
	if exit.Valid && retryAt != "" {
		if t, err := parseTime(retryAt); err == nil && t.After(now) {
			return fmt.Sprintf("waiting (retry at %s, last exit %d)", retryAt, exit.Int64), nil
		}
	}
	// A landing waiting at the push gate with no land_ready hold or
	// backoff has its own needs-you line ("waits to push"); nothing of
	// the land_ready gate names it here.
	if pushed == "waiting" {
		return "", nil
	}
	// A land job queued or running is the landing in flight; without one
	// the task still waits on a dependency and has no target state yet.
	live, err := liveLandJobTx(tx, taskID)
	if err != nil {
		return "", err
	}
	if live {
		return "ready", nil
	}
	return "", nil
}

// statusWaitingOnTx names the dependencies of a task that are not done
// yet, in id order: the plan name, or "#id" for a task without one.
func statusWaitingOnTx(tx *sql.Tx, task int64) ([]string, error) {
	rows, err := tx.Query(`SELECT x.id, x.name FROM task_deps d JOIN tasks x ON x.id = d.depends_on_task_id
		WHERE d.task_id = ? AND x.state <> ? ORDER BY x.id`, task, taskDone)
	if err != nil {
		return nil, fmt.Errorf("list what task %d waits on: %w", task, err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("list what task %d waits on: %w", task, err)
		}
		if name == "" {
			name = fmt.Sprintf("#%d", id)
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// statusContinuesTx names the dependency whose author's session the task
// continues (§6.1), by plan name or "#id"; "" when it continues none.
func statusContinuesTx(tx *sql.Tx, task int64) (string, error) {
	var id int64
	var name string
	err := tx.QueryRow(`SELECT x.id, x.name FROM task_deps d JOIN tasks x ON x.id = d.depends_on_task_id
		WHERE d.task_id = ? AND d.is_continue = 1`, task).Scan(&id, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read what task %d continues: %w", task, err)
	}
	if name == "" {
		name = fmt.Sprintf("#%d", id)
	}
	return name, nil
}

// statusReportTx reads the latest foreman report in scope (§3, §10):
// the newest foreman_report event of the project — of every project
// when the caller reads all — with the moment it landed and the first
// lines of its text. A scope with no report yet reads nil.
func statusReportTx(tx *sql.Tx, project int64) (*StatusReport, error) {
	query := `SELECT id, COALESCE(project_id, 0), COALESCE(job_id, 0), payload, created_at
		FROM events WHERE project_id IN (SELECT id FROM projects WHERE archived_at IS NULL) AND kind = ?`
	args := []any{evForemanReport}
	if project != 0 {
		query += " AND project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY id DESC LIMIT 1"
	var rep StatusReport
	var payload string
	err := tx.QueryRow(query, args...).Scan(&rep.EventID, &rep.ProjectID, &rep.JobID, &payload, &rep.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the latest foreman report: %w", err)
	}
	var p eventPayload
	if json.Unmarshal([]byte(payload), &p) == nil {
		rep.Text = statusReportView(p.Report, rep.JobID)
	}
	return &rep, nil
}

// ReportsSinceLimit is the most reports one reports_since read returns
// (§10): the oldest ones after the id, so a reader that keeps the
// highest id it has seen reads the rest on its next call.
const ReportsSinceLimit = 20

// ReportsSince reads the foreman reports in scope whose event id is
// above since (§10), oldest first, at most ReportsSinceLimit, each with
// its whole text as the event keeps it (boundReport): what an operator's
// watcher relays without parsing a cut status line. project scopes it
// like Status; 0 reads every project. It only reads.
func (e *Engine) ReportsSince(ctx context.Context, project, since int64) ([]StatusReport, error) {
	out := []StatusReport{}
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		query := `SELECT id, COALESCE(project_id, 0), COALESCE(job_id, 0), payload, created_at
			FROM events WHERE id > ? AND kind = ? AND project_id IN (SELECT id FROM projects WHERE archived_at IS NULL)`
		args := []any{since, evForemanReport}
		if project != 0 {
			query += " AND project_id = ?"
			args = append(args, project)
		}
		query += fmt.Sprintf(" ORDER BY id LIMIT %d", ReportsSinceLimit)
		rows, err := tx.Query(query, args...)
		if err != nil {
			return fmt.Errorf("list the foreman reports: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var rep StatusReport
			var payload string
			if err := rows.Scan(&rep.EventID, &rep.ProjectID, &rep.JobID, &payload, &rep.CreatedAt); err != nil {
				return err
			}
			var p eventPayload
			if json.Unmarshal([]byte(payload), &p) == nil {
				rep.Text = p.Report
			}
			out = append(out, rep)
		}
		return rows.Err()
	})
	return out, err
}

// firstLines keeps s's first max lines, the rest left to the history.
func firstLines(s string, max int) string {
	if max <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= max {
		return s
	}
	return strings.Join(lines[:max], "\n")
}

// SplitForemanHolds moves the held entries out of NeedsYou into
// ForemanHolds (§10): what a caller other than the foreman reads, since
// the queue holds only what a rule or the foreman gave the user.
func (s *StatusInfo) SplitForemanHolds() {
	kept := make([]NeedsYouItem, 0, len(s.NeedsYou))
	for _, it := range s.NeedsYou {
		if it.ForemanHolds {
			s.ForemanHolds = append(s.ForemanHolds, it)
			continue
		}
		kept = append(kept, it)
	}
	s.NeedsYou = kept
}

// needsYouEventKinds are the event kinds whose payload carries a parked
// task's reason (§10). The set is the queue's vocabulary: a task is in
// the queue because one of these parked it — except that
// task_check_failed and review_changes also land without parking, as
// the history's record of a failed check or a changes verdict that a
// fix round then answered (§3); the queue reads them only for a task
// already parked, whose latest of these kinds they may still be.
var needsYouEventKinds = []string{
	evTaskCheckFailed, evTaskNeedsHelp, evTaskFailed, evTaskOutOfRounds, evTaskLoop, evReviewChanges, evReviewNoVerdict, evTaskLandFailed, evTaskPlanHeld, evTaskBaseStale, evTaskNoCommitMessage,
}

// heldEventKinds are needsYouEventKinds with wait_over (§6.1, §10): the
// latest of them for a parked task is the event whose inbox row the hold
// rule reads, so once the task it waits for has ended, the wait_over's row
// decides whether the foreman still holds the task, and a done turn that
// leaves it parked raises one fresh task_unattended. A wait_over parks
// nothing, so the readers of what parked a task (parkingEventKinds, the
// hand-landing settlement) leave it out.
var heldEventKinds = append(slices.Clone(needsYouEventKinds), evWaitOver)

// statusOutageSpentQuery lists the projects whose last foreman outage
// event neither a woken turn nor a switch of the pair is newer than; the
// events index on kind and project (migration 0122) answers the lookups
// without a scan. Its arguments are the three kinds, then a project id
// twice, 0 for every project.
const statusOutageSpentQuery = `SELECT pr.id, pr.repo_url, e.payload FROM projects pr
		JOIN events e ON e.id = (
			SELECT MAX(e2.id) FROM events e2 WHERE e2.kind = ? AND e2.project_id = pr.id)
		WHERE pr.archived_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM events e3
			WHERE e3.kind = ? AND e3.project_id = pr.id AND e3.id > e.id)
		AND NOT EXISTS (SELECT 1 FROM events e4
			WHERE e4.kind = ? AND e4.project_id = pr.id AND e4.id > e.id
			AND json_extract(e4.payload, '$.performer_changed') = 1)
		AND (? = 0 OR pr.id = ?)
		ORDER BY pr.id`

// statusNeedsYouTx lists every "needs you" entry (§10): the tasks parked
// at needs_foreman or needs_user — each with what its latest parking
// event said — and plans waiting for approval or the foreman. The list is whole:
// an entry the foreman holds is marked ForemanHolds and stays in it, so
// the foreman's own view and the rotation digest read it all; the API
// moves the held entries out of a user's queue (SplitForemanHolds) and
// the project list counts only the rest. Entries read in id
// order; project scopes the queue to one project, 0 to all. A task an
// environmental land failure parked is not listed alone: its cause's one
// line, statusLandEnvCausesTx, lists every task it holds (issue #116).
func statusNeedsYouTx(tx *sql.Tx, reviewFamily string, project int64, now time.Time) ([]NeedsYouItem, error) {
	kinds := "'" + strings.Join(heldEventKinds, "', '") + "'"
	query := fmt.Sprintf(`SELECT t.id, t.plan_id, t.title, t.state, COALESCE(e.kind, ''), COALESCE(e.payload, ''), p.project_id, COALESCE(e.id, 0)
		FROM tasks t
		JOIN plans p ON p.id = t.plan_id
		LEFT JOIN events e ON e.id = (
			SELECT e2.id FROM events e2
			WHERE e2.task_id = t.id AND e2.kind IN (%s)
			ORDER BY e2.id DESC LIMIT 1)
		WHERE p.project_id IN (SELECT id FROM projects WHERE archived_at IS NULL) AND t.state IN ('needs_foreman', 'needs_user')
			AND NOT (t.state = 'needs_foreman' AND t.land_env_cause <> '')`, kinds)
	args := []any{}
	if project != 0 {
		query += " AND p.project_id = ?"
		args = append(args, project)
	}
	query += " ORDER BY t.id"
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list the needs-you tasks: %w", err)
	}
	items := []NeedsYouItem{}
	var projects, parks []int64
	for rows.Next() {
		var it NeedsYouItem
		var kind, payload string
		var proj, park int64
		if err := rows.Scan(&it.ID, &it.PlanID, &it.Title, &it.State, &kind, &payload, &proj, &park); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the needs-you tasks: %w", err)
		}
		it.Kind = "task"
		it.Reason = needsYouReason(kind, payload)
		items = append(items, it)
		projects = append(projects, proj)
		parks = append(parks, park)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("list the needs-you tasks: %w", err)
	}
	rows.Close()
	holds := newForemanHolds()
	for i := range items {
		if items[i].State != taskNeedsForeman {
			continue
		}
		held, err := holds.task(tx, projects[i], items[i].ID, parks[i], now)
		if err != nil {
			return nil, err
		}
		items[i].ForemanHolds = held
		// A task waiting on another reads as its wait (§10).
		awaited, err := waitingTx(tx, items[i].ID)
		if err != nil {
			return nil, err
		}
		if awaited != 0 {
			items[i].Reason = WaitingText(awaited)
		}
	}

	// A task whose review no agent could ever take waits at reviewing:
	// listed beside the parked tasks until a reviewer registers.
	noReviewer, err := statusNoReviewerTx(tx, reviewFamily, project)
	if err != nil {
		return nil, err
	}
	items = append(items, noReviewer...)

	// A task held at the land gate stays done; the hold's row is what
	// names it in the queue (§6.3).
	landHolds, err := statusLandHoldsTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, landHolds...)

	// A landing recorded as waiting stays done too; it waits at the push
	// gate until `brigada push approve` (§6.3).
	pushWaits, err := statusPushWaitsTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, pushWaits...)

	// A landing gate_push never recorded as local stays done too; its
	// push is the user's alone, so the queue carries the exact command
	// (§6.3).
	localLands, err := statusLocalLandsTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, localLands...)

	// A land-target sync whose merge waits at the push gate, or
	// conflicts, holds the gate until the user clears it (§7.1): one line
	// for the project, naming the merge or the conflicting files.
	syncWaits, err := statusSyncTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, syncWaits...)

	// A held release waits for the user's approve or reject (§7.1).
	releases, err := statusReleaseHoldsTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, releases...)

	// So does a release whose after_release failed or lost its result, until
	// the project's next release settles or 7 days passed (§7.1).
	afters, err := statusReleaseAfterTx(tx, project, now)
	if err != nil {
		return nil, err
	}
	items = append(items, afters...)

	// A blocked plan's stranded tasks stay done as well (§6.2): each
	// names the cancelled or failed dependency it can never land on.
	stranded, err := statusStrandedTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, stranded...)

	// A done task of a class that never lands whose done result changed
	// files (§6.2, §10): its line stays after the plan closes, until the
	// task runs again, is retired, or 7 days passed since it ended done.
	changed, err := statusChangedNeverLandsTx(tx, project, now)
	if err != nil {
		return nil, err
	}
	items = append(items, changed...)

	// A task an environmental land failure parked waits under its
	// cause's one line (issue #116), not alone: the line names the
	// environment and lists every task it holds.
	landEnv, err := statusLandEnvCausesTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, landEnv...)

	pquery := `SELECT p.id, p.title, p.version, pr.repo_url, p.state, p.project_id FROM plans p JOIN projects pr ON pr.id = p.project_id
		WHERE pr.archived_at IS NULL AND p.state IN ('pending_approval', 'needs_foreman')`
	pargs := []any{}
	if project != 0 {
		pquery += " AND p.project_id = ?"
		pargs = append(pargs, project)
	}
	pquery += " ORDER BY p.id"
	prows, err := tx.Query(pquery, pargs...)
	if err != nil {
		return nil, fmt.Errorf("list the plans awaiting a decision: %w", err)
	}
	defer prows.Close()
	var planProjects = make(map[int64]int64)
	for prows.Next() {
		var it NeedsYouItem
		var projectID int64
		if err := prows.Scan(&it.ID, &it.Title, &it.Version, &it.RepoURL, &it.State, &projectID); err != nil {
			return nil, fmt.Errorf("list the plans awaiting a decision: %w", err)
		}
		it.Kind = "plan"
		planProjects[it.ID] = projectID
		items = append(items, it)
	}
	if err := prows.Err(); err != nil {
		return nil, fmt.Errorf("list the plans awaiting a decision: %w", err)
	}
	prows.Close()
	// Why each waits (§6.3, §6.2): the awaiting plan's
	// plan_awaiting_approval event's words; the parked plan's findings,
	// cut to the queue's one line and, when the cut landed, pointing at
	// the history that holds them whole — headed, while a done turn
	// swallowed the verdict, by the turn that failed to act (§4.2).
	for i := range items {
		if items[i].Kind != "plan" {
			continue
		}
		if items[i].State == planNeedsForeman {
			items[i].ForemanHolds, err = holds.plan(tx, planProjects[items[i].ID], items[i].ID, now)
			if err != nil {
				return nil, err
			}
			items[i].Reason, err = parkedPlanNeedsYouReasonTx(tx, items[i].ID)
			if err != nil {
				return nil, err
			}
			continue
		}
		reason, err := awaitingReasonTx(tx, items[i].ID)
		if err != nil {
			return nil, err
		}
		items[i].Reason = oneLine(reason, needsYouReasonLimit)
		if items[i].Tasks, err = statusPlanTasksTx(tx, items[i].ID, now); err != nil {
			return nil, err
		}
	}

	// A limited foreman is waiting for the user's choice (§4.4): wait,
	// switch it, or let approved plans run without it. A reset time that
	// passed is not listed: the next sweep's resume round wakes the
	// foreman for what waited, and that wake clears the mark.
	lquery := `SELECT id, repo_url, foreman_limited FROM projects WHERE archived_at IS NULL AND foreman_limited IS NOT NULL`
	largs := []any{}
	if project != 0 {
		lquery += " AND id = ?"
		largs = append(largs, project)
	}
	lquery += " ORDER BY id"
	lrows, err := tx.Query(lquery, largs...)
	if err != nil {
		return nil, fmt.Errorf("list the limited foremen: %w", err)
	}
	defer lrows.Close()
	for lrows.Next() {
		var it NeedsYouItem
		var state string
		if err := lrows.Scan(&it.ID, &it.Title, &state); err != nil {
			return nil, fmt.Errorf("list the limited foremen: %w", err)
		}
		it.Kind = "foreman"
		it.State = "limited"
		if state == foremanLimitUnknown {
			it.Reason = "limited, reset time unknown"
		} else if t, err := parseTime(state); err == nil && t.After(now) {
			it.Reason = "limited until " + state
		} else {
			continue
		}
		items = append(items, it)
	}
	if err := lrows.Err(); err != nil {
		return nil, fmt.Errorf("list the limited foremen: %w", err)
	}
	lrows.Close()

	// The entries of a foreman that stopped (§10) come last of the
	// foreman's: a prompt too big, an outage, a stall.
	//
	// A foreman whose prompt was too big to start its CLI waits for
	// another pair or a shorter prompt (§4.4).
	tooBig, err := statusForemanPromptTx(tx, project)
	if err != nil {
		return nil, err
	}

	// A foreman whose turns failed on the infrastructure until the retry
	// window was spent (§5.1) waits for a person: the wake gave up and
	// the queue names the outage. A turn woken since — the outage over,
	// a user's ask — or a switch of the pair retires the entry.
	orows, err := tx.Query(statusOutageSpentQuery, evForemanOutageSpent, evForemanWoken, evProjectForemanSet, project, project)
	if err != nil {
		return nil, fmt.Errorf("list the foremen outspent by an outage: %w", err)
	}
	defer orows.Close()
	var outages []NeedsYouItem
	for orows.Next() {
		var it NeedsYouItem
		var payload string
		if err := orows.Scan(&it.ID, &it.Title, &payload); err != nil {
			return nil, fmt.Errorf("list the foremen outspent by an outage: %w", err)
		}
		it.Kind = "foreman"
		it.State = "outage"
		var p eventPayload
		if json.Unmarshal([]byte(payload), &p) == nil {
			it.Reason = oneLine(p.Reason, needsYouReasonLimit)
		}
		outages = append(outages, it)
	}
	if err := orows.Err(); err != nil {
		return nil, fmt.Errorf("list the foremen outspent by an outage: %w", err)
	}
	orows.Close()

	// Neither is shown while nothing waits on it: no row is pending, or
	// an attached chat reads them.
	named := map[int64]bool{}
	for _, it := range slices.Concat(tooBig, outages) {
		named[it.ID] = true
		waits, err := foremanWaitsTx(tx, holds, it.ID, now)
		if err != nil {
			return nil, err
		}
		if waits {
			items = append(items, it)
		}
	}
	stalls, err := statusForemanStallsTx(tx, holds, named, project, now)
	if err != nil {
		return nil, err
	}
	items = append(items, stalls...)

	// Two projects that name one repository were left apart at startup
	// (design §13.1); a person decides which stays.
	dups, err := duplicateProjectItemsTx(tx, project)
	if err != nil {
		return nil, err
	}
	items = append(items, dups...)

	// A broken agent takes nothing until it is cleared — a repeated
	// failure's probe, a runner's return, or the user's reset (§8
	// "Health"). Agents belong to no project, so only the unscoped view
	// lists them. Cooling is not here: it waits for a clock.
	if project == 0 {
		agents, err := brokenAgentItemsTx(tx)
		if err != nil {
			return nil, err
		}
		items = append(items, agents...)
	}
	return items, nil
}

// brokenAgentItemsTx lists the broken agents as needs-you entries (§8
// "Health"), in id order.
func brokenAgentItemsTx(tx *sql.Tx) ([]NeedsYouItem, error) {
	brows, err := tx.Query(`SELECT a.id, a.harness, a.model, a.health_reason, r.started_at
		FROM agents a JOIN runners r ON r.id = a.runner_id WHERE a.health = 'broken' ORDER BY a.id`)
	if err != nil {
		return nil, fmt.Errorf("list the broken agents: %w", err)
	}
	defer brows.Close()
	var items []NeedsYouItem
	for brows.Next() {
		var it NeedsYouItem
		var harness, model, started string
		if err := brows.Scan(&it.ID, &harness, &model, &it.Reason, &started); err != nil {
			return nil, fmt.Errorf("list the broken agents: %w", err)
		}
		it.Reason = brokenReason(it.Reason, harness, started)
		it.Kind = "agent"
		it.State = "broken"
		it.Title = harness + "/" + model
		items = append(items, it)
	}
	if err := brows.Err(); err != nil {
		return nil, fmt.Errorf("list the broken agents: %w", err)
	}
	return items, nil
}

// brokenReason is the needs-you reason for a broken agent. An auth break
// on a harness whose credential comes from the environment names the
// variable and the time the runner process started, so a runner started
// without the variable shows; a rejected model's reason points at
// `brigada agents`; every other reason, a refused setting's or an outdated
// CLI's with its own reset command included, is unchanged.
func brokenReason(reason, harness, started string) string {
	if isModelReason(reason) {
		// The user checks whether the model is still offered.
		return reason + "; check the model is still offered: `brigada agents`"
	}
	env := adapter.CredentialEnv(harness)
	if reason != brokenAuth || env == "" {
		return reason
	}
	out := reason + ": " + env + " is read from the runner's environment"
	if started == "" {
		return out + "; the runner has not reported its start"
	}
	return out + "; the runner started " + started
}

// awaitingReasonTx reads the reasons the plan's latest
// plan_awaiting_approval event gave (§6.3); "" for a plan with no such
// event.
func awaitingReasonTx(tx *sql.Tx, plan int64) (string, error) {
	rows, err := tx.Query(`SELECT payload FROM events WHERE kind = ? ORDER BY id DESC`, evPlanAwaitingApproval)
	if err != nil {
		return "", fmt.Errorf("read why plan %d awaits approval: %w", plan, err)
	}
	defer rows.Close()
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return "", fmt.Errorf("read why plan %d awaits approval: %w", plan, err)
		}
		var p eventPayload
		if json.Unmarshal([]byte(payload), &p) == nil && p.Plan == plan {
			return p.Reason, nil
		}
	}
	return "", rows.Err()
}

// parkedPlanReasonTx reads why a plan its review parked waits (§6.2):
// the findings of its latest plan_reviewed event, else the event's own
// reason, with the job whose history holds the verdict whole.
func parkedPlanReasonTx(tx *sql.Tx, plan int64) (reason string, job int64, err error) {
	var payload string
	var jobID sql.NullInt64
	err = tx.QueryRow(`SELECT payload, job_id FROM events
		WHERE kind = ? AND json_extract(payload, '$.plan') = ? ORDER BY id DESC LIMIT 1`,
		evPlanReviewed, plan).Scan(&payload, &jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("read why plan %d is parked: %w", plan, err)
	}
	var p eventPayload
	if json.Unmarshal([]byte(payload), &p) != nil {
		return "", jobID.Int64, nil
	}
	job = jobID.Int64
	if job == 0 {
		job = p.Job
	}
	reason = p.Findings
	if reason == "" {
		reason = p.Reason
	}
	return reason, job, nil
}

// parkedPlanNeedsYouReasonTx renders the parked plan's queue reason.
func parkedPlanNeedsYouReasonTx(tx *sql.Tx, plan int64) (string, error) {
	reason, job, err := parkedPlanReasonTx(tx, plan)
	if err != nil {
		return "", err
	}
	turn, swallowed, err := parkedPlanSwallowedTx(tx, plan)
	if err != nil {
		return "", err
	}
	if swallowed {
		note := fmt.Sprintf("foreman turn %d ended without answering the changes verdict", turn)
		if reason != "" {
			note += ": " + reason
		}
		reason = note
	}
	line := oneLine(reason, needsYouReasonLimit)
	if flat := strings.Join(strings.Fields(reason), " "); job > 0 && len(flat) > needsYouReasonLimit {
		line += reportPointer(job)
	}
	return line, nil
}

// parkedPlanSwallowedTx reads whether a plan its review parked on a
// `changes` verdict had it swallowed by a done foreman turn (issue
// #164): the verdict's row — the plan's latest plan_reviewed inbox row —
// is consumed, and its job_id names a foreman job that completed done,
// so a turn read the findings and answered nothing. The state comes
// from the live tables, so the entry reverts to the plain findings line
// once the plan is answered or the row returns to pending (a failed
// turn's rows, the start-up heal). A row whose job_id is NULL never
// counts: attach delivery clears it, and release and the events tool
// consume those rows — an attached foreman that read the verdict is not
// a turn that failed to act. The turn's id is what the entry names.
func parkedPlanSwallowedTx(tx *sql.Tx, plan int64) (turn int64, swallowed bool, err error) {
	var verdict string
	if err := tx.QueryRow(`SELECT review_verdict FROM plans WHERE id = ?`, plan).Scan(&verdict); err != nil {
		return 0, false, fmt.Errorf("read the review verdict of plan %d: %w", plan, err)
	}
	if verdict != verdictChanges {
		return 0, false, nil
	}
	var state string
	var job sql.NullInt64
	err = tx.QueryRow(`SELECT i.state, i.job_id FROM foreman_inbox i
		JOIN events e ON e.id = i.event_id
		WHERE e.kind = ? AND json_extract(e.payload, '$.plan') = ?
		ORDER BY i.event_id DESC LIMIT 1`, evPlanReviewed, plan).Scan(&state, &job)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the review row of plan %d: %w", plan, err)
	}
	if state != inboxConsumed || !job.Valid || job.Int64 == 0 {
		return 0, false, nil
	}
	var kind Kind
	var status string
	if err := tx.QueryRow(`SELECT kind, status FROM jobs WHERE id = ?`, job.Int64).Scan(&kind, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("read the turn that carried plan %d's verdict: %w", plan, err)
	}
	if kind != KindForeman || status != statusDone {
		return 0, false, nil
	}
	return job.Int64, true, nil
}

// needsYouReason renders one parked task's reason from its latest
// parking event's payload (§10): the worker's question for a needs_help,
// the review's findings for review changes, the named reason — the
// check's tail, the failure's words, the no-verdict's — for the rest,
// the event kind itself when the payload names nothing. A task with no
// parking event — a needs_user parked by a later path — shows no
// reason. The line flattens to one line of at most about
// needsYouReasonLimit bytes.
func needsYouReason(kind, payload string) string {
	if payload == "" {
		return ""
	}
	var p eventPayload
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return oneLine(kind, needsYouReasonLimit)
	}
	reason := p.Reason
	if text, ok := checkEventText(kind, p); ok {
		reason = text
	}
	switch kind {
	case evTaskNeedsHelp:
		reason = p.Question
	case evReviewChanges:
		reason = p.Findings
	case evWaitOver:
		reason = waitOverReason(p)
	}
	if reason == "" {
		reason = kind
	}
	if kind == evReviewChanges || kind == evReviewNoVerdict {
		// First, so the line's cut never drops it.
		if p.Placement != "" && p.Placement != placeCrossFamily {
			reason = "review placement " + p.Placement + ": " + reason
		}
	}
	return oneLine(reason, needsYouReasonLimit)
}

// oneLine flattens s to a single line of at most about max bytes:
// whitespace runs become one space — an event's tail may carry newlines
// — and the cut, when it lands inside the limit, backs off to a
// complete rune.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return cutRune(s, max)
}

// RecordInstance notes which process is the engine and since when
// (§13): the lifecycle writes it once it holds the single-instance lock,
// and `brigada status` reads it through the API. The start also takes down
// the abandoned drain's entry an earlier engine raised, which comes back
// only once this engine has been up its 5 minutes (§8.3).
func (e *Engine) RecordInstance(ctx context.Context, pid int64, started time.Time) error {
	return e.store.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE meta SET engine_pid = ?, engine_started_at = ? WHERE id = 1",
			pid, fmtTime(started)); err != nil {
			return fmt.Errorf("record the engine instance: %w", err)
		}
		if _, err := tx.Exec("UPDATE pauses SET abandoned_raised_at = NULL WHERE abandoned_raised_at IS NOT NULL"); err != nil {
			return fmt.Errorf("take down an earlier engine's abandoned drain entry: %w", err)
		}
		return nil
	})
}

// LiveJobs counts the live jobs — queued, leased and running — which is
// the §13 idle rule's "no live jobs": a job waiting for a runner counts
// as work exactly like one a runner holds.
func (e *Engine) LiveJobs(ctx context.Context) (int, error) {
	var n int
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE status IN ('queued', 'leased', 'running')").Scan(&n)
	})
	if err != nil {
		return 0, fmt.Errorf("count live jobs: %w", err)
	}
	return n, nil
}

// LiveAttaches counts the live attach holds (§4.2 item 1), which is the
// §13 idle rule's "attached sessions": a heartbeated hold is a user's
// open chat with the foreman, and the engine that served the attach
// stays — the hold's token, its events tool and its wake rule all
// answer on this engine's socket. A hold past its expiry is the sweep's
// to settle, not a session still attached.
func (e *Engine) LiveAttaches(ctx context.Context) (int, error) {
	var n int
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM attach_holds WHERE state = 'live' AND expires_at > ?",
			fmtTime(e.cfg.Now())).Scan(&n)
	})
	if err != nil {
		return 0, fmt.Errorf("count live attach holds: %w", err)
	}
	return n, nil
}

// ReleasesAwaitingCI counts the releases whose candidate still waits for
// a CI answer (§7.1), outside removed projects: the §13 idle rule's
// "release in ci_wait". No job is live during the wait, so without this
// count the idle exit would stop the reads. A release whose CI is green
// is left out: the engine has nothing more to wait for, for the gate has
// queued its push or holds it.
func (e *Engine) ReleasesAwaitingCI(ctx context.Context) (int, error) {
	var n int
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) " + releaseAwaitingCISQL).Scan(&n)
	})
	if err != nil {
		return 0, fmt.Errorf("count the releases in ci_wait: %w", err)
	}
	return n, nil
}
