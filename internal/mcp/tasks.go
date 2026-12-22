package mcp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Blackfire-AI/brigada/internal/api"
	"github.com/Blackfire-AI/brigada/internal/engine"
)

func callStats(ctx context.Context, c *api.Client, _ json.RawMessage) (string, error) {
	stats, err := c.Stats(ctx, 0)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(stats)
	return string(data), err
}

// taskCancelArgs is the task_cancel tool's arguments (§6.2, §12.2): the
// task's id and, optionally, why it is cancelled, recorded verbatim on
// its task_cancelled_by_amend event. The reason is part of the minted
// key, so the same task with another reason is another call; omitempty
// keeps a call without one on the key it always had.
type taskCancelArgs struct {
	Task   int64  `json:"task"`
	Reason string `json:"reason,omitempty"`
}

// callTaskCancel uses the same atomic graph amendment as plan_amend.
func callTaskCancel(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a taskCancelArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}
	status, err := c.Status(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range status.Plans {
		for _, t := range p.Tasks {
			if t.ID == a.Task {
				res, err := c.AmendPlan(ctx, p.ID, api.PlanAmend{Cancel: []api.PlanCancel{{Task: fmt.Sprint(a.Task), Reason: a.Reason}}}, idemKey("task_cancel", a))
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("task %d cancelled: %s", a.Task, res.State), nil
			}
		}
	}
	return "", fmt.Errorf("task %d is not in this project's current plans", a.Task)
}

// taskRetireArgs is the task_retire tool's arguments (§6.2, §12.2): the
// tasks to retire — raw values, each an id or a plan name — and the
// required reason. The raw shape keeps the idempotency key canonical
// whatever mix of names and ids a call carries.
type taskRetireArgs struct {
	Tasks  []json.RawMessage `json:"tasks"`
	Reason string            `json:"reason"`
}

// callTaskRetire runs the task_retire tool (§6.2, §12.2): tasks of this
// project's plans that will not land are retired through
// /v1/tasks/retire with the reason verbatim, rendered as text naming
// each retired task and the state its plan reached. Names resolve
// against the project's plans as status shows them, and must name one
// task alone. The idempotency key is minted as in answer.
func callTaskRetire(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a taskRetireArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	if len(a.Tasks) == 0 {
		return "", fmt.Errorf("tasks is required: the tasks to retire, by name or id")
	}
	if strings.TrimSpace(a.Reason) == "" {
		return "", fmt.Errorf("reason is required: say why the tasks are retired")
	}
	status, err := c.Status(ctx)
	if err != nil {
		return "", err
	}
	byName := map[string][]int64{}
	for _, p := range status.Plans {
		for _, t := range p.Tasks {
			if t.Name != "" {
				byName[t.Name] = append(byName[t.Name], t.ID)
			}
		}
	}
	var ids []int64
	for _, raw := range a.Tasks {
		var id int64
		if err := json.Unmarshal(raw, &id); err == nil {
			ids = append(ids, id)
			continue
		}
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			return "", fmt.Errorf("each task is an id or a name, got %s", raw)
		}
		named, ok := byName[name]
		switch {
		case !ok || len(named) == 0:
			return "", fmt.Errorf("task name %q is not in this project's current plans", name)
		case len(named) > 1:
			return "", fmt.Errorf("task name %q is used by tasks %v: name them by id", name, named)
		}
		ids = append(ids, named[0])
	}
	res, err := c.RetireTasks(ctx, ids, a.Reason, idemKey("task_retire", taskRetireArgs{Tasks: a.Tasks, Reason: a.Reason}))
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(res.Retired))
	for _, id := range res.Retired {
		parts = append(parts, fmt.Sprintf("task %d", id))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "retired %s: %s", strings.Join(parts, ", "), a.Reason)
	for _, p := range res.Plans {
		fmt.Fprintf(&b, "\nplan %d is %s", p.PlanID, p.State)
		if p.State == "done" {
			b.WriteString("; its done report follows in your events")
		}
	}
	return b.String(), nil
}

// callAskUser records the foreman's question for the user: an attached
// chat asks it there too, a headless turn reports it.
func callAskUser(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a struct {
		Text string `json:"text"`
		Plan int64  `json:"plan,omitempty"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}
	id, err := c.AskUser(ctx, a.Text, a.Plan, idemKey("ask_user", a))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("question %d recorded: %s", id, a.Text), nil
}

// answerArgs is the answer tool's arguments (§3, §12.2): the asking
// task and the answer's text.
type answerArgs struct {
	Task int64  `json:"task"`
	Text string `json:"text"`
}

// taskRestartArgs is the task_restart tool's arguments (§3, §5.6,
// §12.2): the parked task and the note for its fresh attempt, optional.
type taskRestartArgs struct {
	Task        int64  `json:"task"`
	Note        string `json:"note"`
	StopRunning bool   `json:"stop_running,omitempty"`
	Continue    bool   `json:"continue_stopped,omitempty"`
}

// callAnswer runs the answer tool (§3, §12.2): the foreman's answer to
// a worker's question through /v1/tasks/<id>/answer, rendered as text
// naming the question the answer filled and the job that carries it.
// The bridge mints the idempotency key per logical call (§12.1) — the
// model never supplies it — so a repeated call replays the first answer
// instead of answering twice.
func callAnswer(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a answerArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	res, err := c.Answer(ctx, a.Task, a.Text, idemKey("answer", a))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("task %d answered: question %d, fix job %d %s",
		a.Task, res.QuestionID, res.JobID, res.Answer), nil
}

// callTaskRestart runs the task_restart tool (§3, §5.6, §12.2): a fresh
// work attempt for a parked task through /v1/tasks/<id>/restart, the
// note verbatim when there is one, rendered as text naming the new
// work job — or, under stop_running on a running task, the job that is
// stopping. The idempotency key is minted as in answer.
func callTaskRestart(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a taskRestartArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	res, err := c.RestartTask(ctx, a.Task, a.Note, a.StopRunning, a.Continue, idemKey("task_restart", a))
	if err != nil {
		return "", err
	}
	if res.Answer == engine.AnsPending {
		return fmt.Sprintf("task %d stop requested: job %d stops and pushes its branch; the fresh attempt queues, seeded from it, once it completes", a.Task, res.JobID), nil
	}
	return fmt.Sprintf("task %d restarted: work job %d %s", a.Task, res.JobID, res.Answer), nil
}

// taskCommitMessageArgs is the task_commit_message tool's arguments.
type taskCommitMessageArgs struct {
	Task    int64  `json:"task"`
	Message string `json:"message"`
}

// callTaskCommitMessage runs the task_commit_message tool (§7.1) through
// /v1/tasks/<id>/commit-message.
func callTaskCommitMessage(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a taskCommitMessageArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	res, err := c.SetCommitMessage(ctx, a.Task, a.Message, idemKey("task_commit_message", a))
	if err != nil {
		return "", err
	}
	words := fmt.Sprintf("task %d commit message recorded: ", a.Task)
	switch res.Outcome {
	case engine.LandRetryQueued:
		if res.JobID == 0 {
			return words + res.Reason, nil
		}
		return words + fmt.Sprintf("land job %d queued", res.JobID), nil
	case engine.LandRetryHeld:
		return words + "held at the land gate (" + res.Reason + "); the user's `brigada land approve` releases it", nil
	case engine.LandRetryStaleBase:
		return words + "the landing is refused: " + res.Reason + " (task_restart)", nil
	}
	return words + "the landing waits on the land rule", nil
}

// taskWaitArgs is the task_wait tool's arguments.
type taskWaitArgs struct {
	Task    int64 `json:"task"`
	WaitsOn int64 `json:"waits_on"`
}

// callTaskWait runs the task_wait tool (§6.1, §12.2) through
// /v1/tasks/<id>/wait.
func callTaskWait(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a taskWaitArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	if err := c.SetTaskWait(ctx, a.Task, a.WaitsOn, idemKey("task_wait", a)); err != nil {
		return "", err
	}
	if a.WaitsOn == 0 {
		return fmt.Sprintf("task %d waits for no task", a.Task), nil
	}
	return fmt.Sprintf("task %d is %s", a.Task, engine.WaitingText(a.WaitsOn)), nil
}

// landRetryArgs is the land_retry tool's arguments (#133): the parked
// task.
type landRetryArgs struct {
	Task int64 `json:"task"`
}

// callLandRetry runs the land_retry tool (#133): the land rule run again
// through /v1/tasks/<id>/land-retry for a task a rejected push, an
// environment failure or a failed land check parked, rendered by
// renderLandRetry. Unlike answer's, the idempotency key is fresh on every
// call: one task may be parked and retried several times, and the API
// replays any 200 — a refusal too — for a day, so a key of the task alone
// would answer a later park with an earlier outcome. A repeated call is
// harmless without a shared key: the engine refuses a task that is not
// parked or has a live job, so it cannot queue a second landing.
func callLandRetry(ctx context.Context, c *api.Client, args json.RawMessage) (string, error) {
	var a landRetryArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("mint the idempotency key: %w", err)
	}
	key := idemKey("land_retry", struct {
		Task  int64
		Nonce []byte
	}{a.Task, nonce})
	res, err := c.RetryLanding(ctx, a.Task, key)
	if err != nil {
		return "", err
	}
	return renderLandRetry(a.Task, res)
}

// renderLandRetry words each outcome of a land retry as its own text: a
// queued land job, a hold at the land gate with its reason verbatim and
// the user's release, a stale base parked for task_restart, and a
// refusal — the engine's reason — as the tool's error.
func renderLandRetry(task int64, res api.LandRetryResult) (string, error) {
	switch res.Outcome {
	case engine.LandRetryQueued:
		return fmt.Sprintf("queued land job %d for task %d", res.JobID, task), nil
	case engine.LandRetryHeld:
		return fmt.Sprintf("task %d is held at the land gate: %s; the user's `brigada land approve %d` releases it",
			task, res.Reason, task), nil
	case engine.LandRetryStaleBase:
		return fmt.Sprintf("task %d is parked again on a stale base: %s; task_restart is the way forward", task, res.Reason), nil
	case engine.LandRetryRefused:
		return "", fmt.Errorf("land_retry refused: %s", res.Reason)
	}
	return "", fmt.Errorf("land_retry for task %d answered an unknown outcome %q", task, res.Outcome)
}
