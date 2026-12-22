package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

// planCreateArgs is the plan_create tool's arguments (§6.2, §12.2): the
// plan's title and its tasks, each title, name, spec, check, class
// and the names of the tasks it depends on.
type planCreateArgs struct {
	Title string        `json:"title"`
	Tasks []planTaskArg `json:"tasks"`
}

type planTaskArg struct {
	Tier   string         `json:"tier,omitempty"`
	Effort string         `json:"effort,omitempty"`
	Caps   map[string]int `json:"caps,omitempty"`
	// ReviewTier and ReviewEffort as plan_create's schema says.
	ReviewTier   string   `json:"review_tier,omitempty"`
	ReviewEffort string   `json:"review_effort,omitempty"`
	Title        string   `json:"title"`
	Name         string   `json:"name"`
	Deps         []string `json:"deps"`
	Base         string   `json:"base,omitempty"`
	Continue     string   `json:"continue,omitempty"`
	Spec         string   `json:"spec"`
	Check        string   `json:"check"`
	Class        string   `json:"class"`
	// ExtraRepos (§5.8): absent inherits the project default, a list (even
	// []) replaces it. No omitempty, so [] and absent hash differently.
	ExtraRepos []extraRepoArg `json:"extra_repos"`
	// Skills (§5.10) names, in order, the project's imported skills the
	// task's prompts carry; absent or empty = none.
	Skills []string `json:"skills,omitempty"`
	// WaitLanded marks a dependent whose release waits for landing, not
	// mere completion (§6.1); default false.
	WaitLanded bool `json:"wait_landed,omitempty"`
	// ToolGrants (§6.1) are the Claude Code permission patterns the task
	// grants its worker, each one of the allowlist; absent or empty =
	// none.
	ToolGrants []string `json:"tool_grants,omitempty"`
	// Closes and Refs (§6.1) are the issue numbers the task's work
	// finishes and does part of; absent or empty = none. A number that is
	// not a positive integer, one in both lists, or more than 10 in the
	// two together refuses the whole call, naming the field.
	Closes []int64 `json:"closes,omitempty"`
	Refs   []int64 `json:"refs,omitempty"`
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string `json:"commit_lines,omitempty"`
	// Retro marks the task a retro (§14.1): the one task of a plan
	// answering the open retro offer; default false.
	Retro bool `json:"retro,omitempty"`
}

// extraRepoArg is one read-only extra repository of a task (§5.8).
type extraRepoArg struct {
	Name string `json:"name"`
	Repo string `json:"repo"`
	Ref  string `json:"ref,omitempty"`
}

// extraRepos maps the tool's argument to the API's shape, keeping the
// difference between absent (nil) and empty.
func extraRepos(in []extraRepoArg) []engine.ExtraRepo {
	if in == nil {
		return nil
	}
	out := make([]engine.ExtraRepo, len(in))
	for i, x := range in {
		out[i] = engine.ExtraRepo{Name: x.Name, Repo: x.Repo, Ref: x.Ref}
	}
	return out
}

// callPlanCreate runs the plan_create tool (§6.2, §12.2): the plan and
// its tasks through /v1/plans, rendered as text naming the plan, its
// tasks and their queued jobs (none for a task waiting on dependencies),
// and ending with the plan's kept shape as JSON. The bridge mints the idempotency key per
// logical call (§12.1) — the model never supplies it — so a repeated
// call replays the first answer instead of planning twice.
// canonical returns the call's arguments with their defaults applied
// (§12.1): the shape one logical call hashes as, so an explicit default
// and an omitted one mint the same key.
func (a planCreateArgs) canonical() planCreateArgs {
	for i := range a.Tasks {
		if a.Tasks[i].Tier == "" {
			a.Tasks[i].Tier = "standard"
		}
		if a.Tasks[i].Class == "" {
			a.Tasks[i].Class = "implement"
		}
	}
	return a
}

func callPlanCreate(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a planCreateArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	a = a.canonical()
	p := api.PlanCreate{Title: a.Title, Tasks: make([]api.PlanTask, len(a.Tasks))}
	for i, t := range a.Tasks {
		p.Tasks[i] = api.PlanTask{Title: t.Title, Name: t.Name, Deps: t.Deps, Base: t.Base, Continue: t.Continue, Spec: t.Spec, Check: t.Check, Class: t.Class, Tier: t.Tier, Effort: t.Effort, ReviewTier: t.ReviewTier, ReviewEffort: t.ReviewEffort, Caps: t.Caps, ExtraRepos: extraRepos(t.ExtraRepos), Skills: t.Skills, WaitLanded: t.WaitLanded, ToolGrants: t.ToolGrants, Closes: t.Closes, Refs: t.Refs, CommitLines: t.CommitLines, Retro: t.Retro}
	}
	res, err := c.CreatePlan(ctx, p, idemKey("plan_create", a))
	if err != nil {
		return "", err
	}
	// The kept shape (§6.2 "Plan shape") rides on every answer (§6.3
	// "Summaries and invariants"), as the JSON the API sends it in.
	shape := "\n" + summaryLine("shape", res.Shape)
	if res.State == "pending_approval" {
		// Over the approval limit (§6.3): nothing queued, and only the
		// user's `brigada plan approve` starts it — the foreman has no
		// tool for that. Tell the user why it waits.
		text := fmt.Sprintf("plan %d %q: awaiting approval (state pending_approval), %d tasks, no work job queued. Why: %s. Tell the user: `brigada plan approve %d` starts it, `brigada plan reject %d` cancels it.",
			res.PlanID, a.Title, len(res.Tasks), strings.Join(res.Reasons, "; "), res.PlanID, res.PlanID)
		for i, t := range res.Tasks {
			if suffix := taskTierEffort(a.Tasks[i].Tier, a.Tasks[i].Effort); suffix != "" {
				text += fmt.Sprintf("\ntask #%d %s%s", t.TaskID, t.Name, suffix)
			}
		}
		return text + shape, nil
	}
	if res.State == "reviewing" {
		// The plan review (§6.2): one plan_review job, no work
		// queued. The verdict starts the plan, holds it for the user,
		// or comes back as changes the foreman answers with plan_amend
		// (round 2) or plan_accept (as reviewed, with a reason).
		text := fmt.Sprintf("plan %d %q: reviewing (round 1), %d tasks, no work job queued; a plan_review job reviews the plan before any work starts. The plan_reviewed event carries the verdict: on changes, the plan parks at needs_foreman — amend it to answer the findings, or accept it as reviewed with plan_accept and a reason.",
			res.PlanID, a.Title, len(res.Tasks))
		for i, t := range res.Tasks {
			if suffix := taskTierEffort(a.Tasks[i].Tier, a.Tasks[i].Effort); suffix != "" {
				text += fmt.Sprintf("\ntask #%d %s%s", t.TaskID, t.Name, suffix)
			}
		}
		return text + shape, nil
	}
	if len(res.Tasks) == 1 && taskTierEffort(a.Tasks[0].Tier, a.Tasks[0].Effort) != "" {
		t := res.Tasks[0]
		label := fmt.Sprintf("task %d", t.TaskID)
		if t.Name != "" {
			label += " " + t.Name
		}
		return fmt.Sprintf("plan %d %q: %s%s, work job %d %s", res.PlanID, a.Title, label, taskTierEffort(a.Tasks[0].Tier, a.Tasks[0].Effort), res.JobID, res.Answer) + shape, nil
	}
	if len(res.Tasks) <= 1 {
		return fmt.Sprintf("plan %d %q: task %d, work job %d %s",
			res.PlanID, a.Title, res.TaskID, res.JobID, res.Answer) + shape, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "plan %d %q: %d tasks", res.PlanID, a.Title, len(res.Tasks))
	for i, t := range res.Tasks {
		label := fmt.Sprintf("task %d", t.TaskID)
		if t.Name != "" {
			label += " " + t.Name
		}
		label += taskTierEffort(a.Tasks[i].Tier, a.Tasks[i].Effort)
		if t.JobID == 0 {
			fmt.Fprintf(&b, "\n%s: waiting on dependencies", label)
		} else {
			fmt.Fprintf(&b, "\n%s: work job %d", label, t.JobID)
		}
	}
	return b.String() + shape, nil
}

// summaryLine renders a planning tool's summary object (§6.3 "Summaries
// and invariants") — a plan's kept shape, or an amendment's growth — as
// one `name: ` line of JSON, the form the API sends it in, where an
// unknown estimate is left out rather than zeroed: the bridge speaks
// text alone, so the answer carries the object as its JSON.
func summaryLine(name string, v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		// Unreachable: a shape and a growth summary hold numbers and
		// strings.
		raw = []byte(fmt.Sprintf("%+v", v))
	}
	return name + ": " + string(raw)
}

// taskRef names a task of a plan — by name or by id — as the model writes
// it: a string, or a bare number for an id.
type taskRef string

func (r *taskRef) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*r = taskRef(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("a task is named by a string or an id, got %s", b)
	}
	*r = taskRef(n.String())
	return nil
}

// cancelArg is one plan_amend cancel item (§6.2, §12.2) as the model
// writes it: a bare task reference — a name, or a number for an id — or
// an object naming the task and, optionally, why it is cancelled. Any
// other type is refused.
type cancelArg struct {
	Task   taskRef `json:"task"`
	Reason string  `json:"reason,omitempty"`
}

func (c *cancelArg) UnmarshalJSON(b []byte) error {
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '{' {
		type plain cancelArg
		var p plain
		if err := json.Unmarshal(t, &p); err != nil {
			return fmt.Errorf("a cancel item is a task or {task, reason}: %w", err)
		}
		if p.Task == "" {
			return fmt.Errorf("a cancel item {task, reason} needs its task, got %s", b)
		}
		*c = cancelArg(p)
		return nil
	}
	var r taskRef
	if err := r.UnmarshalJSON(b); err != nil {
		return fmt.Errorf("a cancel item is a task, by name or id, or {task, reason}, got %s", b)
	}
	*c = cancelArg{Task: r}
	return nil
}

// MarshalJSON writes an item with no reason as its bare reference, so a
// call made in the old shape mints the idempotency key it always did.
func (c cancelArg) MarshalJSON() ([]byte, error) {
	if c.Reason == "" {
		return json.Marshal(string(c.Task))
	}
	type plain cancelArg
	return json.Marshal(plain(c))
}

func refStrings(refs []taskRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = string(r)
	}
	return out
}

// planAmendArgs is the plan_amend tool's arguments (§12.2).
type planAmendArgs struct {
	Plan     int64             `json:"plan"`
	Add      []planAddArg      `json:"add"`
	Cancel   []cancelArg       `json:"cancel"`
	Retarget []planRetargetArg `json:"retarget"`
	Retier   []planRetierArg   `json:"retier"`
	Respec   []planRespecArg   `json:"respec"`
	Note     []planNoteArg     `json:"note"`
}

// planNoteArg is one note item (§6.2): the task and the note its next job
// carries; an empty note clears the pending one.
type planNoteArg struct {
	Task taskRef `json:"task"`
	Note string  `json:"note"`
}

type planRespecArg struct {
	Task taskRef `json:"task"`
	Spec string  `json:"spec"`
	Mode string  `json:"mode,omitempty"`
	// Skills (§5.10) replaces the task's recorded skills, in order;
	// absent keeps them, [] clears them. No omitempty, so the two hash
	// differently.
	Skills []string `json:"skills"`
	// ToolGrants (§6.1) replaces the task's tool grants; absent keeps
	// them, [] clears them. No omitempty, so the two hash differently.
	ToolGrants []string `json:"tool_grants"`
	// Closes and Refs (§6.1) replace the task's issue numbers; absent
	// keeps each list, [] clears it. No omitempty: [] must survive.
	Closes []int64 `json:"closes"`
	Refs   []int64 `json:"refs"`
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string `json:"commit_lines"`
}

type planAddArg struct {
	Tier   string         `json:"tier,omitempty"`
	Effort string         `json:"effort,omitempty"`
	Caps   map[string]int `json:"caps,omitempty"`
	// ReviewTier and ReviewEffort as planTaskArg's.
	ReviewTier   string    `json:"review_tier,omitempty"`
	ReviewEffort string    `json:"review_effort,omitempty"`
	Title        string    `json:"title"`
	Name         string    `json:"name"`
	Deps         []taskRef `json:"deps"`
	Base         taskRef   `json:"base,omitempty"`
	Continue     taskRef   `json:"continue,omitempty"`
	Spec         string    `json:"spec"`
	Check        string    `json:"check"`
	Class        string    `json:"class"`
	// ExtraRepos as planTaskArg's.
	ExtraRepos []extraRepoArg `json:"extra_repos"`
	// Skills as planTaskArg's.
	Skills []string `json:"skills,omitempty"`
	// WaitLanded as planTaskArg's.
	WaitLanded bool `json:"wait_landed,omitempty"`
	// ToolGrants as planTaskArg's.
	ToolGrants []string `json:"tool_grants,omitempty"`
	// Closes and Refs as planTaskArg's.
	Closes []int64 `json:"closes,omitempty"`
	Refs   []int64 `json:"refs,omitempty"`
	// CommitLines are the task's required commit lines (§6.1).
	CommitLines []string `json:"commit_lines,omitempty"`
}

type planRetierArg struct {
	Task         taskRef        `json:"task"`
	Tier         string         `json:"tier,omitempty"`
	Effort       string         `json:"effort,omitempty"`
	ReviewTier   string         `json:"review_tier,omitempty"`
	ReviewEffort string         `json:"review_effort,omitempty"`
	Caps         map[string]int `json:"caps,omitempty"`
	// Skills (§5.10) replaces the recorded skills of a task that has not
	// started; absent keeps them, [] clears them. No omitempty, so the
	// two hash differently.
	Skills []string `json:"skills"`
}

type planRetargetArg struct {
	Task     taskRef   `json:"task"`
	Deps     []taskRef `json:"deps"`
	Base     taskRef   `json:"base,omitempty"`
	Continue taskRef   `json:"continue,omitempty"`
}

// callPlanAmend runs the plan_amend tool (§12.2): the amendment through
// /v1/plans/{id}/amend, rendered as text naming what changed, what
// started and the plan's state, and ending with the kept shape the
// amendment leaves and its growth summary as JSON. The idempotency key is
// minted from the arguments, as plan_create's is.
func callPlanAmend(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a planAmendArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	if a.Plan == 0 {
		return "", fmt.Errorf("plan is required: the id of the plan to amend")
	}
	for i := range a.Add {
		if a.Add[i].Tier == "" {
			a.Add[i].Tier = "standard"
		}
		if a.Add[i].Class == "" {
			a.Add[i].Class = "implement"
		}
	}
	am := api.PlanAmend{}
	for _, c := range a.Cancel {
		am.Cancel = append(am.Cancel, api.PlanCancel{Task: string(c.Task), Reason: c.Reason})
	}
	for _, t := range a.Add {
		am.Add = append(am.Add, api.PlanTask{Title: t.Title, Name: t.Name, Deps: refStrings(t.Deps), Base: string(t.Base), Continue: string(t.Continue), Spec: t.Spec, Check: t.Check, Class: t.Class, Tier: t.Tier, Effort: t.Effort, ReviewTier: t.ReviewTier, ReviewEffort: t.ReviewEffort, Caps: t.Caps, ExtraRepos: extraRepos(t.ExtraRepos), Skills: t.Skills, WaitLanded: t.WaitLanded, ToolGrants: t.ToolGrants, Closes: t.Closes, Refs: t.Refs, CommitLines: t.CommitLines})
	}
	for _, rt := range a.Retarget {
		am.Retarget = append(am.Retarget, api.PlanRetarget{Task: string(rt.Task), Deps: refStrings(rt.Deps), Base: string(rt.Base), Continue: string(rt.Continue)})
	}
	for _, rt := range a.Retier {
		am.Retier = append(am.Retier, api.PlanRetier{Task: string(rt.Task), Tier: rt.Tier, Effort: rt.Effort, ReviewTier: rt.ReviewTier, ReviewEffort: rt.ReviewEffort, Caps: rt.Caps, Skills: rt.Skills})
	}
	for _, rs := range a.Respec {
		am.Respec = append(am.Respec, api.PlanRespec{Task: string(rs.Task), Spec: rs.Spec, Mode: rs.Mode, Skills: rs.Skills, ToolGrants: rs.ToolGrants, Closes: rs.Closes, Refs: rs.Refs, CommitLines: rs.CommitLines})
	}
	for _, n := range a.Note {
		am.Note = append(am.Note, api.PlanNote{Task: string(n.Task), Note: n.Note})
	}
	res, err := c.AmendPlan(ctx, a.Plan, am, idemKey("plan_amend", a))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "plan %d amended: state %s", res.PlanID, res.State)
	label := func(t api.PlanCreatedTask) string {
		s := fmt.Sprintf("task %d", t.TaskID)
		if t.Name != "" {
			s += " " + t.Name
		}
		return s
	}
	for i, t := range res.Added {
		fmt.Fprintf(&b, "\nadded %s%s", label(t), taskTierEffort(a.Add[i].Tier, a.Add[i].Effort))
	}
	for _, id := range res.Cancelled {
		fmt.Fprintf(&b, "\ncancelled task %d", id)
	}
	for _, id := range res.Retargeted {
		fmt.Fprintf(&b, "\nre-pointed task %d", id)
	}
	for _, id := range res.Retiered {
		fmt.Fprintf(&b, "\nretiered task %d", id)
	}
	for _, id := range res.Respecced {
		fmt.Fprintf(&b, "\nrespecified task %d", id)
	}
	for _, id := range res.Noted {
		fmt.Fprintf(&b, "\nnoted task %d", id)
	}
	for _, t := range res.Started {
		fmt.Fprintf(&b, "\n%s: work job %d queued", label(t), t.JobID)
	}
	for _, h := range res.Held {
		heldLabel := fmt.Sprintf("task %d", h.TaskID)
		if h.Name != "" {
			heldLabel += " " + h.Name
		}
		fmt.Fprintf(&b, "\n%s held at the plan gate: %s", heldLabel, h.Reason)
	}
	switch {
	case res.State == "pending_approval":
		fmt.Fprintf(&b, "\nawaiting approval, no new work queued. Why: %s. Tell the user: `brigada plan approve %d` starts it, `brigada plan reject %d` cancels it.",
			strings.Join(res.Reasons, "; "), res.PlanID, res.PlanID)
	case res.State == "reviewing":
		// The amendment's plan review (§6.2): the added and edited
		// tasks wait pending for the verdict; on changes the next
		// plan_reviewed event carries the findings to answer.
		b.WriteString("\nthe amendment is under plan review: the added and edited tasks stay pending until the verdict, no work queued for them")
	case res.State == "done":
		b.WriteString("\nthe amendment closed the plan; its done report follows in your events")
	}
	// The kept shape the amendment leaves and its growth against the
	// plan's approved shape (§6.3 "Summaries and invariants") ride as the
	// JSON the API sends them in: exceeded is a list, empty when nothing
	// is over, and never null.
	b.WriteString("\n" + summaryLine("shape", res.Shape))
	b.WriteString("\n" + summaryLine("growth", res.Growth))
	return b.String(), nil
}

// planAcceptArgs is the plan_accept tool's arguments (§6.2, §12.2): the
// parked plan and the required reason.
type planAcceptArgs struct {
	Plan   int64  `json:"plan"`
	Reason string `json:"reason"`
}

// callPlanAccept runs the plan_accept tool (§6.2, §12.2): a plan its
// review parked at needs_foreman is accepted as reviewed through
// /v1/plans/{id}/accept, rendered as text naming the plan, the state it
// reached and the work its acceptance started. The idempotency key is
// minted from the arguments, as plan_amend's is.
func callPlanAccept(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a planAcceptArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	if a.Plan == 0 {
		return "", fmt.Errorf("plan is required: the id of the parked plan")
	}
	if strings.TrimSpace(a.Reason) == "" {
		return "", fmt.Errorf("reason is required: say why the plan is accepted as reviewed")
	}
	res, err := c.AcceptPlan(ctx, a.Plan, a.Reason, idemKey("plan_accept", a))
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("plan %d accepted as reviewed: state %s", res.PlanID, res.State)
	for _, t := range res.Tasks {
		label := fmt.Sprintf("task %d", t.TaskID)
		if t.Name != "" {
			label += " " + t.Name
		}
		text += fmt.Sprintf("\n%s: work job %d queued", label, t.JobID)
	}
	switch res.State {
	case "pending_approval":
		text += fmt.Sprintf("\nthe approval rules hold the plan for the user's yes. Tell the user: `brigada plan approve %d` starts it, `brigada plan reject %d` cancels it.", res.PlanID, res.PlanID)
	case "done":
		text += "\nthe acceptance closed the plan; its done report follows in your events"
	}
	return text, nil
}

// retroMarkArgs is the retro_mark tool's arguments (§12.2): the task and
// the required reason.
type retroMarkArgs struct {
	Task   int64  `json:"task"`
	Reason string `json:"reason"`
}

// callRetroMark runs the retro_mark tool (§12.2, §14.1): the task is
// marked for a retro through /v1/foreman/retro-mark. The idempotency
// key is derived from the arguments, so a repeated call records one mark.
func callRetroMark(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a retroMarkArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	if a.Task == 0 {
		return "", fmt.Errorf("task is required: the id of the task to mark")
	}
	if strings.TrimSpace(a.Reason) == "" {
		return "", fmt.Errorf("reason is required: say what the retro should read in task %d", a.Task)
	}
	if err := c.RetroMark(ctx, a.Task, a.Reason, idemKey("retro_mark", a)); err != nil {
		return "", err
	}
	return fmt.Sprintf("task #%d marked for a retro: it counts as flagged once it settles", a.Task), nil
}

// retroDeclineArgs is the retro_decline tool's arguments (§12.2): the
// required reason.
type retroDeclineArgs struct {
	Reason string `json:"reason"`
}

// callRetroDecline runs the retro_decline tool (§12.2, §14.1): the
// project's open retro offer is declined through
// /v1/foreman/retro-decline, rendered as text naming the declined tasks.
// It sends no idempotency key: the call must act on the offer open now,
// not replay an earlier decline over a newer offer, and the engine's own
// refusal ("no retro offer is open") covers a repeat.
func callRetroDecline(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a retroDeclineArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	if strings.TrimSpace(a.Reason) == "" {
		return "", fmt.Errorf("reason is required: say why the retro offer is declined")
	}
	tasks, err := c.DeclineRetroOffer(ctx, a.Reason)
	if err != nil {
		return "", err
	}
	ids := make([]string, len(tasks))
	for i, id := range tasks {
		ids[i] = fmt.Sprintf("#%d", id)
	}
	return fmt.Sprintf("retro offer declined: its tasks %s are never offered again", strings.Join(ids, ", ")), nil
}

// idemKey mints one logical call's idempotency key (§12.1): the tool's
// name plus a hash of its arguments, canonicalized through the parsed
// shape so two serializations of one call — the same fields in another
// order — hash alike. The key is scoped to the caller by the API, so
// the bridge's mint never crosses callers.
func idemKey(tool string, args any) string {
	canonical, err := json.Marshal(args)
	if err != nil {
		canonical = []byte(fmt.Sprintf("%v", args))
	}
	sum := sha256.Sum256(canonical)
	return tool + "-" + hex.EncodeToString(sum[:])
}

// taskTierEffort describes a task when either setting differs from defaults.
func taskTierEffort(tier, effort string) string {
	if tier == "" {
		tier = "standard"
	}
	if tier == "standard" && effort == "" {
		return ""
	}
	parts := []string{tier}
	if effort != "" {
		parts = append(parts, "effort "+effort)
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
