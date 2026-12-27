package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// jobRow is a job as the engine reads it: NULL columns become zero
// values, and empty strings mean "no lease", "never leased", and so on.
type jobRow struct {
	ID             int64
	ProjectID      int64
	TaskID         int64 // 0 for a foreman turn
	Kind           Kind
	Key            string
	Mode           Mode
	Prompt         string
	Status         string
	AgentID        int64 // the agent the lease recorded; 0 until then
	ExcludeFamily  string
	ExcludeAgents  []int64 // the agents the job must not run on (§7): the ones that failed its logical attempt, appended on each retry; empty = none
	RequireAgent   int64   // the one agent this job must run on (§3); 0 = any
	LeaseID        string
	LeaseOwner     int64
	LeaseExpiresAt string
	LeaseEpoch     int64
	FenceToken     int64
	Followup       bool
	Attempts       int64
	Branch         string // the branch the engine named the job (§5.1); '' until its first lease
	Result         string
	FirstLeased    string
	LastLeased     string
	HardCapParts   string // what the current lease's hard cap is made of, as stored (§5.6, jobHardCap); '' = the kind's cap
	QueuedAt       string
	CapHeldAt      string // when a lease poll last found the job held by a full cap layer (§8.1)
	CapHeldLayer   string // the layer that held it; the job_cap_held event moves with a change
	CapHeldKey     string // the held instance: runner id, account label, model name or plan id (§12.2)
	LeasedSeconds  int64
	Harness        string
	Effort         string // the level passed to the CLI at lease time
	Model          string // a foreman turn's model; '' = none recorded (see foremanPairTx)
	Labels         string
	Restart        bool
	Retry          bool // an engine retry that spends no budget: a fix round's retry after a transient CLI failure (§3), or a setup or extra heavy retry, a restart the restart cap does not count (§5.7, §8)
	ReleasedBy     int64
	ReleasedUntil  string
	ReleaseNote    string
	ReleasedLease  string
	DoneLease      string
	NotBefore      string // a queued job is not leasable before this time; '' = now (§3, §4.2)
	// PromptMeta is what the job recorded beside its composed prompt
	// (§5.9 'Versioning'): the template's version and the digests of
	// the instruction and skill texts the prompt carried; '' = none
	// recorded.
	PromptMeta string
	// SkipLandReady is the engine's mark on the land job an approval
	// queues to release the land_ready gate's hold (issue #87): the
	// runner runs no command and lands. False on every other job.
	SkipLandReady bool
	// DropWaitingRef is the stale-ref mark a land job's lease carried
	// (issue #205): the target's waiting ref was marked stale, and this
	// job deletes it before it stacks. Written at each lease of the
	// squash phase, so a job leased before the mark stays false; only
	// the landing of a job that carries the mark spends it. False on
	// every other job.
	DropWaitingRef bool
	// DropWaitingCommit is the forgotten commit named by the stale-ref
	// mark. Empty for an unconditional mark.
	DropWaitingCommit string
	// SeedBranch is the branch a restart's fresh work job or an answer's
	// fix job starts its worktree from instead of the task's base (§5.6,
	// §5.4): the stopped run's pushed branch, a continue restart's, or the
	// asking run's salvage. '' for every other job.
	SeedBranch string
	// Round is the rounds budget the job spent (§7, §6.1): fix_rounds,
	// review_rounds, conflict_rounds, restart, or '' for none.
	Round string
	// ConflictRef is, for a conflict round's fix job (§7.1), the published
	// ref the landing's squash conflicted on, which its grant names; ''
	// for every other job.
	ConflictRef string
	// MergedHead is the head of ConflictRef the runner merged into the
	// conflict round's worktree, recorded from the job's result when it
	// completes; '' until then and for every other job.
	MergedHead string
	// IsAnswer marks the fix job that carries the foreman's answer to the
	// worker's question (§3): its worker runs even when a conflict merge
	// is clean, so the answer reaches it. False on every other job.
	IsAnswer bool
	// AnswerMergeAborted says the asking run's salvage aborted an
	// unfinished merge; the answer's base note names the lost resolutions.
	AnswerMergeAborted bool
}

// jobColumns reads a job whole; COALESCE turns NULL into the zero value
// so every scan is into plain fields.
const jobColumns = `id, COALESCE(project_id, 0), COALESCE(task_id, 0), kind, key, mode, prompt, status,
	COALESCE(agent_id, 0), exclude_family, exclude_agents, COALESCE(require_agent, 0),
	COALESCE(lease_id, ''), COALESCE(lease_owner, 0), COALESCE(lease_expires_at, ''), COALESCE(lease_epoch, 0),
	COALESCE(fence_token, 0), followup, attempts, COALESCE(branch, ''), COALESCE(result, ''),
	COALESCE(first_leased, ''), COALESCE(last_leased, ''), COALESCE(queued_at, ''),
	COALESCE(cap_held_at, ''), COALESCE(cap_held_layer, ''), COALESCE(cap_held_key, ''),
	COALESCE(leased_seconds, 0), harness, model, effort, labels, restart, retry,
	COALESCE(released_by, 0), COALESCE(released_until, ''), COALESCE(release_note, ''),
	COALESCE(released_lease, ''), COALESCE(done_lease, ''), COALESCE(not_before, ''), COALESCE(prompt_meta, ''),
	skip_land_ready, drop_waiting_ref, drop_waiting_commit, COALESCE(seed_branch, ''),
	round, COALESCE(conflict_ref, ''), COALESCE(merged_head, ''), COALESCE(hard_cap_parts, ''), is_answer, answer_merge_aborted`

// scanJob scans one job from a *sql.Row or *sql.Rows.
func scanJob(row interface{ Scan(dest ...any) error }) (*jobRow, error) {
	j := &jobRow{}
	var excludeAgents string
	err := row.Scan(&j.ID, &j.ProjectID, &j.TaskID, &j.Kind, &j.Key, &j.Mode, &j.Prompt, &j.Status,
		&j.AgentID, &j.ExcludeFamily, &excludeAgents, &j.RequireAgent,
		&j.LeaseID, &j.LeaseOwner, &j.LeaseExpiresAt, &j.LeaseEpoch,
		&j.FenceToken, &j.Followup, &j.Attempts, &j.Branch, &j.Result,
		&j.FirstLeased, &j.LastLeased, &j.QueuedAt,
		&j.CapHeldAt, &j.CapHeldLayer, &j.CapHeldKey,
		&j.LeasedSeconds, &j.Harness, &j.Model, &j.Effort, &j.Labels, &j.Restart, &j.Retry,
		&j.ReleasedBy, &j.ReleasedUntil, &j.ReleaseNote, &j.ReleasedLease,
		&j.DoneLease, &j.NotBefore, &j.PromptMeta, &j.SkipLandReady, &j.DropWaitingRef, &j.DropWaitingCommit, &j.SeedBranch,
		&j.Round, &j.ConflictRef, &j.MergedHead, &j.HardCapParts, &j.IsAnswer, &j.AnswerMergeAborted)
	if err != nil {
		return nil, err
	}
	// A set that will not parse excludes nothing, as a labels column
	// that will not parse requires nothing.
	_ = json.Unmarshal([]byte(excludeAgents), &j.ExcludeAgents)
	return j, nil
}

// loadJobTx reads one job by id; nil, nil when there is no such job.
func loadJobTx(tx *sql.Tx, id int64) (*jobRow, error) {
	j, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load job %d: %w", id, err)
	}
	return j, nil
}

// liveJobTx reads the live job holding the key, if any (§12.1: at most
// one live job per key).
func liveJobTx(tx *sql.Tx, key string) (*jobRow, error) {
	j, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+`
		FROM jobs WHERE key = ? AND status IN ('queued', 'leased', 'running')`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load live job for %s: %w", key, err)
	}
	return j, nil
}

// epochTx reads the store-wide fence epoch (§6.4).
func epochTx(tx *sql.Tx) (int64, error) {
	var epoch int64
	if err := tx.QueryRow("SELECT fence_epoch FROM meta WHERE id = 1").Scan(&epoch); err != nil {
		return 0, fmt.Errorf("read fence epoch: %w", err)
	}
	return epoch, nil
}

// jobLabels decodes the labels a runner must offer to lease the job.
func jobLabels(j *jobRow) []string {
	var labels []string
	if json.Unmarshal([]byte(j.Labels), &labels) != nil {
		return nil
	}
	return labels
}

// labelsCover reports whether the runner offers every label the job
// requires (§8).
func labelsCover(offered, required []string) bool {
	for _, want := range required {
		if !slices.Contains(offered, want) {
			return false
		}
	}
	return true
}

// sessionTieTx decides the tie that binds a session-mode job's key to a
// runner (§8, §12.1): the runner the next lease must hand the job to, or
// no tie. What ties it rides beside the runner id — the harness session
// id this turn would resume — for the park reason to name.
//
// A key's sessions row ties only while it is active and names a runner.
// A foreman's turn is tied only when the row holds a session id the turn
// would resume: with none there is nothing to resume, and any runner
// offering the harness/model pair may take the turn — a foreman switch or
// rotation clears the stored id, and the tie ends there. A task job (work,
// fix, review) keeps the row's tie whole: its session belongs to its key
// whoever resumes it.
func sessionTieTx(tx *sql.Tx, j *jobRow) (runner int64, tie string, ok bool, err error) {
	var sid string
	var state string
	err = tx.QueryRow("SELECT COALESCE(runner_id, 0), state, COALESCE(harness_session_id, '') FROM sessions WHERE key = ?", j.Key).
		Scan(&runner, &state, &sid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, fmt.Errorf("read session %s: %w", j.Key, err)
	}
	if state != "active" || runner == 0 {
		return 0, "", false, nil
	}
	if j.Kind != KindForeman {
		return runner, "", true, nil
	}
	if sid != "" {
		return runner, "its session " + sid, true, nil
	}
	return 0, "", false, nil
}

// affinityFreeTx reports whether a session-mode job is visible to owner:
// a live session tied to another runner hides it (§8, §12.1).
func affinityFreeTx(tx *sql.Tx, j *jobRow, owner int64) (bool, error) {
	runner, _, tied, err := sessionTieTx(tx, j)
	if err != nil {
		return false, err
	}
	return !tied || runner == owner, nil
}

// usesKeySession reports whether a job runs in the session its key holds
// (§8): a session-mode job does, bound to the runner the session sits on —
// except a review. A re-review resumes its reviewer's own session, which
// never becomes the key's (the key's is the author's, and a fix round
// must find it where it was); the agent pin places it instead.
func usesKeySession(j *jobRow) bool {
	return j.Mode == ModeSession && j.Kind != KindReview
}

// upsertSessionTx records the key's session: which runner holds it and,
// when known, the harness session id the last run ended on (§4.2).
// An empty harnessSessionID keeps what is stored: leasing does not know
// it, completing does. A runner of 0 names no runner — the attach
// release's write-back, whose chat ran in the user's own terminal — and
// keeps the row's runner affinity: the id it writes is the key's, not
// this caller's, so the release must not hand the key to whoever leases
// next by wiping the runner the last lease pinned (§8).
func upsertSessionTx(tx *sql.Tx, key string, runner int64, harnessSessionID string, now time.Time) error {
	_, err := tx.Exec(`INSERT INTO sessions (key, runner_id, harness_session_id, state, last_used_at, created_at)
		VALUES (?, ?, ?, 'active', ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			runner_id = COALESCE(excluded.runner_id, sessions.runner_id),
			last_used_at = excluded.last_used_at,
			state = 'active',
			harness_session_id = CASE WHEN excluded.harness_session_id <> '' THEN excluded.harness_session_id ELSE sessions.harness_session_id END`,
		key, nullIfZero(runner), harnessSessionID, fmtTime(now), fmtTime(now))
	if err != nil {
		return fmt.Errorf("record session %s: %w", key, err)
	}
	return nil
}

// errorJSON is the engine's uniform failure record: every way a job can
// end up failed writes its reason here.
func errorJSON(msg string) string {
	b, err := json.Marshal(struct {
		Error string `json:"error"`
	}{msg})
	if err != nil {
		return `{"error":"unserializable failure"}`
	}
	return string(b)
}

// failJobTx fails a job with msg, banking accrual seconds of leased
// time. The lease id stays: it is what tells a late holder their own
// sweep, not another runner, ended the job. A failure ends the turn, so
// whatever wrote it — a hard cap, the queue TTL, lost runners — revokes
// the job's lease-scoped foreman token in the same transaction. ended is
// when a lease in force ended, the cap's moment for a capped job; a job
// that was only queued has none to end (jobLeaseEndedTx).
func failJobTx(tx *sql.Tx, id int64, msg string, accrue int64, ended, now time.Time) error {
	if err := jobLeaseEndedTx(tx, id, ended); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE jobs SET status = 'failed', result = ?, lease_expires_at = NULL,
		last_leased = NULL, queued_at = NULL, leased_seconds = leased_seconds + ?, updated_at = ?
		WHERE id = ?`, errorJSON(msg), accrue, fmtTime(now), id)
	if err != nil {
		return fmt.Errorf("fail job %d: %w", id, err)
	}
	return revokeLeaseTokensTx(tx, id)
}

// accrualFrom returns the seconds of leased time between the lease
// start last and end; 0 when no lease was running (last empty) or when
// the timestamps do not parse, which a corrupt row must not turn into a
// failed sweep.
func accrualFrom(last string, end time.Time) int64 {
	if last == "" {
		return 0
	}
	start, err := parseTime(last)
	if err != nil || !end.After(start) {
		return 0
	}
	return int64(end.Sub(start) / time.Second)
}

func nullIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// isUniqueViolation reports whether err is a unique index refusing a
// write — for Submit, the one-live-job-per-key index (§12.1).
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE")
}

// nullIfEmpty stores an empty string as NULL, for the nullable text
// columns whose absence reads as NULL (jobs.seed_branch, jobs.conflict_ref).
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
