package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// A re-review (§7) is the review that follows a fix round which answered a
// changes verdict: it resumes the session of the reviewer that wrote the
// verdict, on the same agent, and is shown the fix round alone. Every way
// it cannot be had falls back to the fresh review a first review is, which
// keeps the merged head the round named when a conflict round merged since
// that verdict (§7.1).

// pickResumed is the pick the job_agent_picked and task_reviewing events
// record for a re-review: the agent and the session were the previous
// review's, nothing was ranked.
const pickResumed = "resumed"

// priorReview is the review a re-review answers: the task's latest changes
// verdict after its latest work job.
type priorReview struct {
	id      int64  // the review job
	agent   int64  // the agent the review ran on; 0 for an agent-less runner
	session string // the harness session the review ended on; "" when unknown
	head    string // the branch head the review judged, from its author's result; "" when unknown
}

// storedResult is the shape completeTx keeps a job's result in: the
// worker's or reviewer's block as a string beside the session id.
type storedResult struct {
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
}

// headField is the one field of a worker's result block a re-review reads:
// the head the runner pushed, which it sets itself.
type headField struct {
	Head string `json:"head"`
}

// priorChangesReviewTx finds the review a re-review would answer: the
// newest review of the task that ended done with a changes verdict and
// came after the task's latest work job. A work job — the first attempt,
// a restart, a tier bump, an automatic retry — begins a new attempt, whose
// first review starts cold. Reviews with no verdict, or that never ran,
// are no one's findings and are passed over. Nil when there is none.
func priorChangesReviewTx(tx *sql.Tx, taskID int64) (*priorReview, error) {
	var lastWork int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND kind = 'work'", taskID).Scan(&lastWork); err != nil {
		return nil, fmt.Errorf("read the latest work job of task %d: %w", taskID, err)
	}
	type row struct {
		id, agent int64
		result    string
	}
	rows, err := tx.Query(`SELECT id, COALESCE(agent_id, 0), COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind = 'review' AND status = ? AND id > ? ORDER BY id DESC`, taskID, statusDone, lastWork)
	if err != nil {
		return nil, fmt.Errorf("list the reviews of task %d: %w", taskID, err)
	}
	var reviews []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.agent, &r.result); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the reviews of task %d: %w", taskID, err)
		}
		reviews = append(reviews, r)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list the reviews of task %d: %w", taskID, err)
	}
	for _, r := range reviews {
		var stored storedResult
		var v verdictBlock
		if json.Unmarshal([]byte(r.result), &stored) != nil || json.Unmarshal([]byte(stored.Result), &v) != nil || v.Verdict != verdictChanges {
			continue
		}
		// The head the review judged is the one its author job pushed: the
		// latest work or fix job before it.
		var authored string
		err := tx.QueryRow(`SELECT COALESCE(result, '') FROM jobs
			WHERE task_id = ? AND kind IN ('work', 'fix') AND id < ? ORDER BY id DESC LIMIT 1`, taskID, r.id).Scan(&authored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read the author job before review %d: %w", r.id, err)
		}
		var head headField
		var author storedResult
		if json.Unmarshal([]byte(authored), &author) == nil {
			_ = json.Unmarshal([]byte(author.Result), &head)
		}
		return &priorReview{id: r.id, agent: r.agent, session: stored.SessionID, head: head.Head}, nil
	}
	return nil, nil
}

// conflictMergeSinceTx finds the conflict round merged into the task's
// branch since its last verdict (§7.1) — the one a fresh review of the task
// names. It measures from the attempt's latest review that ended done
// carrying a verdict, approve or changes, and from the attempt's work job
// when it carries none, as the re-review's lookup does: a failed, cancelled
// or unresumed re-review job sits above the round and says nothing about the
// change, so it must not hide the merge from the fresh review that replaces
// it, while a restart starts a new attempt whose rounds are not its own. Nil
// when no conflict round merged since.
func conflictMergeSinceTx(tx *sql.Tx, taskID int64) (*conflictMerge, error) {
	var lastWork int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(id), 0) FROM jobs WHERE task_id = ? AND kind = 'work'", taskID).Scan(&lastWork); err != nil {
		return nil, fmt.Errorf("read the latest work job of task %d: %w", taskID, err)
	}
	rows, err := tx.Query(`SELECT id, COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind = 'review' AND status = ? AND id > ? ORDER BY id DESC`, taskID, statusDone, lastWork)
	if err != nil {
		return nil, fmt.Errorf("list the reviews of task %d: %w", taskID, err)
	}
	since := lastWork
	for rows.Next() {
		var id int64
		var result string
		if err := rows.Scan(&id, &result); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list the reviews of task %d: %w", taskID, err)
		}
		var stored storedResult
		var v verdictBlock
		if json.Unmarshal([]byte(result), &stored) != nil || json.Unmarshal([]byte(stored.Result), &v) != nil ||
			(v.Verdict != verdictApprove && v.Verdict != verdictChanges) {
			continue
		}
		since = id
		break
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list the reviews of task %d: %w", taskID, err)
	}
	return mergeSinceReviewTx(tx, taskID, since)
}

// resumedReview is the placement of a re-review.
type resumedReview struct {
	agent   int64
	harness string
	since   string // the head the previous review judged
	// merge is the conflict round merged into the branch since that
	// review, nil when none was: the re-review then judges the whole
	// change against its merged head (§7.1).
	merge *conflictMerge
}

// conflictMerge is a conflict round's merge as the re-review names it
// (§7.1): the head of the conflict ref the runner merged, and the paths
// the merge left unmerged for the author, none for a clean merge.
type conflictMerge struct {
	head     string
	unmerged []string
}

// mergeSinceReviewTx finds the conflict round merged into the task's
// branch after the review job reviewID (§7.1): the newest done conflict fix
// job above it whose result names a merged head. A no-round size retry still
// names its conflict_ref, so it remains visible here without spending another
// round. A since-diff from that review's head would carry the target's own
// changes, so the re-review judges against the merged head instead. Nil
// when no conflict round ran since the review.
func mergeSinceReviewTx(tx *sql.Tx, taskID, reviewID int64) (*conflictMerge, error) {
	var head, result string
	err := tx.QueryRow(`SELECT merged_head, COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind = 'fix' AND (round = ? OR COALESCE(conflict_ref, '') <> '') AND status = ? AND id > ?
			AND COALESCE(merged_head, '') <> ''
		ORDER BY id DESC LIMIT 1`, taskID, roundConflict, statusDone, reviewID).Scan(&head, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the conflict round of task %d since review %d: %w", taskID, reviewID, err)
	}
	m := &conflictMerge{head: head}
	var stored storedResult
	var fields struct {
		MergeConflicts []string `json:"merge_conflicts"`
	}
	if json.Unmarshal([]byte(result), &stored) == nil && json.Unmarshal([]byte(stored.Result), &fields) == nil {
		m.unmerged = fields.MergeConflicts
	}
	return m, nil
}

// resumedReviewTx decides whether the review that follows the author job
// is a re-review (§7). It is when the job is a fix round and a changes
// verdict stands before it, and the reviewer of that verdict can still be
// had: its session id and the head it judged are known, its agent is
// ready and not cooling, and it still passes the
// review rules against the author of this round — under require a
// different family, the review class, not the author itself; under prefer
// the review class and a family the steps admit, the author's own agent
// included (issue #126). why says, for the fresh review that
// results when a verdict stood but the reviewer could not be had, what
// stopped the resume; it is empty when nothing could have been resumed.
func (e *Engine) resumedReviewTx(tx *sql.Tx, job *jobRow, excludeFamily string, now time.Time) (rr *resumedReview, why string, err error) {
	if job.Kind != KindFix || job.TaskID == 0 {
		return nil, "", nil
	}
	prior, err := priorChangesReviewTx(tx, job.TaskID)
	if err != nil || prior == nil {
		return nil, "", err
	}
	switch {
	case prior.agent == 0:
		// An agent-less runner, or an agent a re-register has since dropped.
		return nil, "the previous reviewer's agent is gone", nil
	case prior.session == "":
		return nil, "the previous reviewer's session id is unknown", nil
	case prior.head == "":
		return nil, "the head the previous review judged is unknown", nil
	}
	var family, harness, classes, health, cooling string
	err = tx.QueryRow("SELECT family, harness, classes, health, COALESCE(cooling_until, '') FROM agents WHERE id = ?", prior.agent).
		Scan(&family, &harness, &classes, &health, &cooling)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "the previous reviewer's agent is gone", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read agent %d: %w", prior.agent, err)
	}
	// Under review.family=prefer (issue #126) the reviewer qualifies as
	// the family steps admit it, whatever its family — the author's own
	// agent included: the reviewer keeps its own session, never the
	// author's. Under require the family rule stands as before.
	qualifies := reviewAgentQualifies(prior.agent, family, classes, excludeFamily, nil, job.AgentID)
	if familyPrefer(e.cfg.Review.Family) {
		qualifies = reviewAgentQualifiesPrefer(prior.agent, family, classes, excludeFamily, job.AgentID)
	}
	switch {
	case health != "ready":
		return nil, "the previous reviewer's agent is " + health, nil
	case cooling > fmtTime(now):
		return nil, "the previous reviewer's agent is cooling until " + cooling, nil
	case !qualifies:
		return nil, "the previous reviewer's agent no longer qualifies for this change", nil
	}
	merge, err := mergeSinceReviewTx(tx, job.TaskID, prior.id)
	if err != nil {
		return nil, "", err
	}
	return &resumedReview{agent: prior.agent, harness: harness, since: prior.head, merge: merge}, "", nil
}

// reReviewPrompt composes the re-review's prompt from the fix round's
// result: its summary, and the check the runner ran on the round. After a
// conflict round it is the merged-head case (§7.1): the whole change
// against the merged head, naming it and the merge's unmerged paths. The
// task's given notes ride it from the reviewer guidance (§6.2) — the
// re-review template carries no role text or skill, so only the notes are
// taken from it — a plain note that already stands as the round's worker
// feedback left out so the returning reviewer does not read it twice.
func reReviewPrompt(wr workerResultFields, checkJSON, base, branch string, rr *resumedReview, guidance []prompt.Option, feedback string) string {
	opts := append(append([]prompt.Option{}, guidance...), prompt.WithReviewFeedback(feedback))
	if rr.merge != nil {
		return prompt.ComposeMergedReReviewPrompt(wr.Summary, checkJSON, base, branch, rr.merge.head, rr.merge.unmerged, opts...)
	}
	return prompt.ComposeReReviewPrompt(wr.Summary, checkJSON, base, branch, rr.since, opts...)
}

// freshReviewPromptTx is the prompt of a fresh review of the task as it
// stands, with the meta the job records beside it: the one a retry or a
// requeue of a re-review asks, since the re-review's own prompt is
// meant for the session it resumes. It is composed as queueReviewTx
// composes a first review's, from the task's latest work or fix job, and
// names the conflict round's merged head the same way (§7.1).
func freshReviewPromptTx(tx *sql.Tx, taskID int64) (string, string, error) {
	var authorPrompt, checkJSON string
	if err := tx.QueryRow(`SELECT prompt, COALESCE(check_result, '') FROM jobs
		WHERE task_id = ? AND kind IN ('work', 'fix') ORDER BY id DESC LIMIT 1`, taskID).Scan(&authorPrompt, &checkJSON); err != nil {
		return "", "", fmt.Errorf("read the author job of task %d: %w", taskID, err)
	}
	var branch string
	if err := tx.QueryRow("SELECT COALESCE(branch, '') FROM tasks WHERE id = ?", taskID).Scan(&branch); err != nil {
		return "", "", fmt.Errorf("read the branch of task %d: %w", taskID, err)
	}
	spec, base, err := taskSpecAndBaseTx(tx, taskID)
	if err != nil {
		return "", "", err
	}
	guidance, meta, err := taskReviewerGuidanceTx(tx, taskID)
	if err != nil {
		return "", "", err
	}
	merge, err := conflictMergeSinceTx(tx, taskID)
	if err != nil {
		return "", "", err
	}
	if merge != nil {
		guidance = append(guidance, prompt.WithConflictMerge(merge.head, merge.unmerged))
	}
	return prompt.ComposeReviewPrompt(spec, prompt.WorkerFeedback(authorPrompt), checkJSON, base, branch, guidance...), meta, nil
}

// retryPromptTx is the prompt and its meta a retry or a requeue of the
// review job carries: the job's own, which asks the same question of
// the next reviewer — except for a re-review, whose prompt speaks to a
// session no other agent has, so the next reviewer gets the fresh
// review instead.
func retryPromptTx(tx *sql.Tx, job *jobRow) (string, string, error) {
	if job.Mode != ModeSession {
		return job.Prompt, job.PromptMeta, nil
	}
	return freshReviewPromptTx(tx, job.TaskID)
}

// reReviewLeaseTx reads what a re-review's lease needs from the store: the
// session of the review it resumes and the head the runner's diff file
// starts from — the head that review judged, or, when a conflict round
// merged the land target into the branch since (§7.1), the merged head,
// so the file holds the whole change against it. Zero values when the
// task has no such review — the lease then resumes nothing.
func reReviewLeaseTx(tx *sql.Tx, j *jobRow) (session, since string, err error) {
	prior, err := priorChangesReviewTx(tx, j.TaskID)
	if err != nil || prior == nil {
		return "", "", err
	}
	merge, err := mergeSinceReviewTx(tx, j.TaskID, prior.id)
	if err != nil {
		return "", "", err
	}
	if merge != nil {
		return prior.session, merge.head, nil
	}
	return prior.session, prior.head, nil
}
