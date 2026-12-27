package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
	"github.com/Blackfire-AI/brigada/internal/caps"
	"github.com/Blackfire-AI/brigada/internal/store"
)

// LeaseGrant is a job plus the lease that took it: what a runner needs
// to run the job and to speak about it afterwards (§12.3). The task
// fields — RepoURL, BaseRef, CheckCmd — are what the runner's workspace
// and check are made of (§5.1, §5.5); Attempt is the lease count after
// this one, so a re-dispatched attempt can take a fresh branch name
// (§6.4).
type LeaseGrant struct {
	JobID      int64
	LeaseOwner int64 // the runner the lease belongs to
	ProjectID  int64
	TaskID     int64 // 0 for a foreman turn
	Kind       Kind
	Mode       Mode
	Key        string
	Prompt     string
	LeaseID    string
	// LeaseExpiresAt is when the lease lapses without a heartbeat.
	LeaseExpiresAt time.Time
	// TimeCap is the job kind's effective wall-time cap (§5.6): the
	// runner's cap for the kind, zero when the kind has none. The
	// runner's stall policy takes it when set, its own class cap
	// otherwise.
	TimeCap time.Duration
	// ForemanToken is the lease-scoped foreman token (§12.1, §12.2),
	// minted with the lease of a foreman turn and empty for every task
	// job. It is the secret's only appearance: it reaches the runner in
	// the grant and lives in the runner's memory alone — never a log,
	// an event or an error message, and the store keeps only its hash.
	ForemanToken string
	// Effort is the task job's mapped effort, with the agent default applied.
	Effort string
	// ForemanEffort is the project's chosen foreman effort level, set on a
	// foreman turn's grant only; '' = none chosen, the runner agent's own
	// effort stands.
	ForemanEffort string

	Harness string // the job's harness constraint; '' = any (§8)
	Agent   string // the harness of the agent the lease picked (§8); '' = none
	// AgentAdapter and AgentModel name the picked registration exactly for
	// every job kind; a harness alone can name several agents on a runner.
	AgentAdapter string
	AgentModel   string
	RepoURL      string // the task's own repo, else the project's (§6.1)
	BaseRef      string // the ref the worktree starts from; for a review, the diff's base end (§7)
	CheckCmd     string // the check the runner runs after a done (§5.5); '' = none — always for a review
	// Permission is the picked agent's resolved permission= value (§5.2), as
	// its runner advertised it: the harness's own permission mode, for every
	// job the agent runs, a review included; a foreman turn carries
	// none. '' = none to pass.
	Permission string
	// ToolGrants are the task's per-task tool grants (§6.1), the Claude
	// Code permission patterns its worker is granted; nil or empty when the
	// task grants none. The runner hands them to the adapter, which appends
	// them to a pattern-scoped claude agent's allowlist and leaves every
	// other scope unchanged (§5.2).
	ToolGrants []string
	// RetroFiles are, for a retro's work and fix jobs and the lead of a
	// land job's squash phase when it is a retro (§14.3), the files the
	// retro may change: its role files, then the pattern
	// <skills_dir>/*/SKILL.md. nil for every other grant.
	RetroFiles []string
	// Setup is the environment step the runner runs before the worker and
	// again before the check (§5.7); nil = the project had none.
	Setup *SetupSpec
	// CheckTimeoutMinutes is the project's check_timeout_minutes: the
	// bound on one check the runner runs. Zero from an older engine means
	// the default, 10.
	CheckTimeoutMinutes int
	// CheckMaxParallel is the project's check_max_parallel: how many of the
	// project's checks, the worker check and the land check, may run at
	// once on one runner. Zero means no cap of the project's own: unset,
	// or a grant from an older engine.
	CheckMaxParallel int
	// ExtraRepos are the read-only repositories the runner checks out
	// beside the worktree (§5.8): the task's recorded list, the project's
	// default for a task-less review.
	ExtraRepos []ExtraRepo
	// ReviewBranch is the task's result branch a review job reviews
	// (§7): the runner's worktree sits at it, fetched from the remote,
	// and it is all the review reads — never pushed, never re-made.
	// Empty for every kind but review: a work job's worktree makes its
	// own branch. BaseRef and ReviewBranch together name the diff the
	// review prompt tells the reviewer to run.
	ReviewBranch string
	// ReviewSince is, for a re-review (§7), the head the review it
	// resumes judged: the runner's diff file holds the commits since it.
	// Empty for every other job.
	ReviewSince string
	// ConflictRef is, for a conflict round's fix job (§7.1), the published
	// ref the landing's squash conflicted on — the land target, or the
	// waiting ref under the ask and never gates: the runner fetches it and
	// merges its head into the worktree before the worker starts. Empty for
	// every other job.
	ConflictRef string
	// SeedBranch is, for a restart's work job or an answer's fix job, the
	// stopped run's pushed branch, a continue restart's, or the asking
	// run's salvage (§5.6, §5.4): the worktree starts at its head instead of BaseRef's, while BaseRef
	// stays the task's base. Empty for every other job.
	SeedBranch string
	// IsAnswer marks the fix job that carries the foreman's answer (§3):
	// the runner runs its worker even when a conflict merge is clean, so
	// the answer reaches it. False on every other job.
	IsAnswer bool
	// AnswerMergeAborted says the asking run's salvage aborted an
	// unfinished merge, so the answer's prompt names the lost resolutions.
	AnswerMergeAborted bool
	// LandTarget is, for a land job (§7.1), the branch the task's diff is
	// squashed onto: land_target, or the project's default branch. Empty
	// for every other kind.
	LandTarget string
	// DefaultBranch is, for a land job (§7.1), the project's default
	// branch: the runner creates a land_target the remote does not have
	// yet from it. A foreman turn and a plan review carry it too: their
	// BaseRef is the land target, and the default branch is the fallback
	// when the remote lacks it (issue #122). A standalone review carries
	// it too, beside its BaseRef: the effective land target the reviewed
	// branch is diffed against. Empty for every other kind.
	DefaultBranch string
	// LandMessage is, for a land job's squash phase (§7.1), the task
	// data the squash commit message is built from, as the hand-driven
	// land builds it from the API. nil for the push phase and every
	// other kind.
	LandMessage *LandMessage
	// LandCommit is, for a land job's push phase (§7.1), the commit the
	// landing already recorded: the runner pushes exactly it, no new
	// squash. Empty for the squash phase and every other kind.
	LandCommit string
	// Push is true for a land job's push phase (§7.1): the squash and
	// check already happened, and the runner pushes the recorded commit,
	// then runs after_land. False for the squash phase and every other
	// kind.
	Push bool
	// GatePush is the project's push gate a land job reads (§6.3): auto
	// pushes, ask records waiting for the user, never records the exact
	// push command without pushing. Empty for every other kind.
	GatePush string
	// AfterLand is the repo-relative command the runner runs after the
	// push, or after the landing when gate_push is never (§6.3). Empty =
	// none.
	AfterLand string
	// LandReady is the repo-relative command the runner runs before
	// landing (issue #87). Empty = none.
	LandReady string
	// SkipLandReady is the engine's mark that the land_ready gate's hold
	// was already released by an approval (issue #87): the runner runs
	// no command and lands. False on every grant but a released hold's.
	SkipLandReady bool
	// LandRecheck is true for the engine's re-check of a squash-phase
	// land_ready hold (§7.1 "Deciding a batch hold"): a land job on the
	// held member's own key whose runner runs the command and lands
	// nothing — its exit 0 completes with OutcomeLandReady, and the
	// engine releases the member into one next batch with its gate
	// skipped. False on every other grant.
	LandRecheck bool
	// DropWaitingRef is true for a land job's squash phase (§7.1) when
	// the engine has marked the target's waiting ref stale (issue #205):
	// the landings that sat on it are forgotten, so their commits must
	// not be stacked on again — the runner deletes
	// refs/brigada/land/<target> before it stacks. False for the push
	// phase and every other kind.
	DropWaitingRef bool
	// DropWaitingCommit is the forgotten commit named by the stale-ref
	// mark. Empty for an unconditional mark.
	DropWaitingCommit string
	// LandBatch is true for a batch land job's squash phase (§7.1, §12.3):
	// LandMembers then names every member the batch owns, in batch order,
	// and the runner lands them as one stack with one push. The grant's
	// one-task fields describe the lead. False on every other grant.
	LandBatch bool
	// LandMembers is a batch grant's ordered member list (§12.3). Empty
	// for every other grant.
	LandMembers []LandMember
	// Release is, for a release job (§7.1), the release, its phase and its
	// commit; LandTarget and DefaultBranch are then the release's own, as
	// its request recorded them. nil for every other kind.
	Release *ReleaseGrant
	// SweepTaskIDs is, for a sweep job (§13.2), the exact set of task ids
	// whose branch families the runner may delete. Empty for every other kind.
	SweepTaskIDs []int64
	// Branch is the branch the engine names a work or fix job to work
	// on (§5.1): a work job makes it from the base ref, a fix round
	// continues the task's current branch, and the runner builds and
	// pushes exactly it — never a name of its own choosing. Named once,
	// at the job's first lease, and kept by every later lease of the
	// same job. Empty for a review, which reads ReviewBranch and moves
	// nothing, and for a foreman turn, which belongs to no task.
	Branch string
	// ApprovedHead is, for a land job's squash phase (§7.1), the head of
	// Branch the approving review judged, as the author job's result
	// recorded it: the runner refuses to land any other. Empty when the
	// result recorded none.
	ApprovedHead string
	// ApprovedCheck is, for a land job's squash phase (§7.1 "An identical
	// tree is not checked again"), the record of the job that pushed
	// ApprovedHead: its id and the digest of the check command and setup
	// its passing check ran. nil when that job recorded none — no check,
	// a check that did not pass, a job older than the record — or the
	// task has extra repositories; the landing then runs its check.
	ApprovedCheck *CheckedBy
	Attempt       int64 // leases taken on the job, this one included
	// ResumeSessionID is the harness session the key's last run ended
	// on (§4.2), for a session-mode job to resume; empty when the key
	// never ran or the job is fresh.
	ResumeSessionID string
	// FreshPrompt is a foreman turn's prompt with the digest, sent when the
	// turn resumes a session and holds inbox rows, for the runner to use
	// if the CLI refuses the resume. FreshErr says why composing it failed;
	// it stays in process and never goes over the wire.
	FreshPrompt string
	FreshErr    error
	// SessionGen is the task's session generation (§5.1): how many
	// restarts the task has had at this lease, which names the attempt
	// the job belongs to. Every job of one attempt — its work job, the
	// fix rounds that resume the author's session, its reviews — leases
	// under one generation, and a restart moves it, so the runner can
	// name a worktree path the session's whole round shares: a harness
	// session belongs to the directory it started in. 0 for a foreman
	// turn and a task-less review, which no resume ties to a task.
	SessionGen int64
}

// leaseDeadline bounds one lease poll's transaction, which does not
// follow its request's cancellation (heartbeatDeadline's twin).
const leaseDeadline = 30 * time.Second

// Lease hands the caller the oldest queued job it may run, or nil when
// there is none (§12.3, §8). A job is offered to owner only if the
// owner offers its harness and all its labels, is not the runner that
// just released it (until the exclusion lapses), and — for a
// session-mode job — is not a different runner than the one the key's
// live session sits on. A job whose path is full at a concurrency cap
// is skipped and stays queued, waiting for a slot (§8.1). A pending
// foreman turn outranks every queued task job (§8.1): turns come
// first, oldest first among themselves, and the layers a held turn
// waits on are closed to task jobs for the rest of the call.
func (e *Engine) Lease(ctx context.Context, owner int64, harnesses, labels []string) (*LeaseGrant, error) {
	return e.lease(ctx, owner, harnesses, labels, true)
}

// LeaseAgain is a long poll asking again after its first Lease came
// back empty (§12.3). It walks the queue without the arrival — the
// runner seen, its offer recorded, the sweep — which the poll's first
// call did and its next poll does again: a retry that redid it would
// sweep the store five times a second for every idle runner. Only a
// lease that has lapsed since brings the arrival back, so the sweep
// requeues the job and the polling runner can take it over at once.
func (e *Engine) LeaseAgain(ctx context.Context, owner int64, harnesses, labels []string) (*LeaseGrant, error) {
	lapsed, err := e.anyLeaseLapsed(ctx)
	if err != nil {
		return nil, err
	}
	return e.lease(ctx, owner, harnesses, labels, lapsed)
}

// anyLeaseLapsed reports whether a leased or running job's lease has
// expired, which only the sweep requeues.
func (e *Engine) anyLeaseLapsed(ctx context.Context) (bool, error) {
	var lapsed bool
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM jobs
			WHERE status IN ('leased', 'running') AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?)`,
			fmtTime(e.cfg.Now())).Scan(&lapsed)
	})
	if err != nil {
		return false, fmt.Errorf("look for lapsed leases: %w", err)
	}
	return lapsed, nil
}

func (e *Engine) lease(ctx context.Context, owner int64, harnesses, labels []string, arrival bool) (*LeaseGrant, error) {
	var grant *LeaseGrant
	// A poll that began is finished on a context of its own: a request
	// that gives up mid-poll — a client timeout under load, a caller
	// shutting down — must not roll the transaction back while its
	// statements still run, or every later step of the poll fails on a
	// transaction already ended. The deadline keeps a wedged store from
	// holding the call forever.
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseDeadline)
	defer cancel()
	// Under load, polls and writes cross: the store's busy timeout waits
	// one crossing out, and this bounded backoff rides out the rest
	// instead of failing the runner's poll. A retried poll starts clean:
	// the failed transaction rolled back, grant included.
	err := store.RetryBusy(tctx, func() error {
		grant = nil
		if arrival {
			if err := e.leaseArrival(tctx, owner, harnesses, labels); err != nil {
				return err
			}
			if e.betweenLeaseTx != nil {
				e.betweenLeaseTx()
			}
		}
		return e.store.Update(tctx, func(tx *sql.Tx) error {
			// The walk is stamped with its own time: a write that
			// committed between the two transactions carries a later
			// time than the arrival's, and a lease stamped earlier
			// would read as recorded before the job it leases.
			g, err := e.leaseTx(tx, owner, harnesses, labels, e.cfg.Now())
			if err != nil {
				return fmt.Errorf("lease for runner %d: %w", owner, err)
			}
			// A caller that is gone takes no grant: the response would go
			// nowhere, and the job would sit leased to a runner that is not
			// listening until its lease lapsed. Failing here rolls the grant
			// back with the transaction, so the job stays queued for the
			// runners that are still polling.
			if g != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			grant = g
			return nil
		})
	})
	return grant, err
}

// leaseArrival is a poll's first transaction: the runner's arrival — seen,
// its offer recorded, the sweep run with both in effect.
//
// The poll runs in two short write transactions, not one long one: first
// the arrival, then the queue walk. Each holds the write lock only for its
// own work, so a poll never sits on the lock through the walk while a
// heartbeat or an upload waits. The lease semantics are unchanged: the
// arrival still lands atomically with the sweep that reads it, the walk
// still sees the sweep's requeues committed, and every state the walk
// reads it reads fresh under the write lock — the same contract two
// concurrent polls already keep between each other, now also between one
// poll's own halves.
func (e *Engine) leaseArrival(ctx context.Context, owner int64, harnesses, labels []string) error {
	now := e.cfg.Now()
	return e.store.Update(ctx, func(tx *sql.Tx) error {
		// A poll shows the runner is here, before the sweep can call it
		// stale (§8 "Health").
		if err := e.runnerSeenTx(tx, owner, now); err != nil {
			return err
		}
		// What it offers is what the sweep's busy-runner rule reads to
		// tell whether it could take a labelled job.
		offered := labels
		if offered == nil {
			offered = []string{}
		}
		labelsJSON, err := json.Marshal(offered)
		if err != nil {
			return fmt.Errorf("encode labels: %w", err)
		}
		offeredHarnesses := harnesses
		if offeredHarnesses == nil {
			offeredHarnesses = []string{}
		}
		harnessesJSON, err := json.Marshal(offeredHarnesses)
		if err != nil {
			return fmt.Errorf("encode harnesses: %w", err)
		}
		if _, err := tx.Exec("UPDATE runners SET labels = ?, harnesses = ? WHERE id = ?",
			string(labelsJSON), string(harnessesJSON), owner); err != nil {
			return fmt.Errorf("record the offer of runner %d: %w", owner, err)
		}
		_, err = e.sweepPolledTx(tx, now, owner)
		return err
	})
}

func (e *Engine) leaseTx(tx *sql.Tx, owner int64, harnesses, labels []string, now time.Time) (*LeaseGrant, error) {
	p := leasePass{e: e, tx: tx, owner: owner, harnesses: harnesses, labels: labels, now: now}
	held, err := p.prepareTx()
	if err != nil {
		return nil, err
	}
	if held {
		return nil, nil
	}
	for _, j := range p.ordered {
		choice, skip, err := p.evaluateCandidateTx(j)
		if err != nil {
			return nil, err
		}
		if skip {
			continue
		}
		return p.leaseChosenTx(j, choice)
	}
	return nil, nil // nothing this runner may take
}

// capReservation is what one lease poll holds back for waiting foreman
// turns (§8.1): the layer instances at which a queued foreman job this
// runner could take is held. It lives in memory for the current
// leaseTx call alone — the next poll recomputes it from the store —
// and while a layer instance stays reserved, no task job in the same
// call may lease through it, or it would fill the slot the turn is
// waiting for.
type capReservation struct {
	global  bool            // a turn is held at the global cap
	runner  bool            // a turn is held at this runner's own cap
	account map[string]bool // by account label: a turn held at that account's cap
}

// reserve adds the layer a foreman turn was held at. Room holds a turn
// only at the layers it counts toward (§8.1) — runner, account and
// global — so any other layer reserves nothing.
func (r *capReservation) reserve(layer, account string) {
	switch layer {
	case caps.LayerGlobal:
		r.global = true
	case caps.LayerRunner:
		r.runner = true
	case caps.LayerAccount:
		if r.account == nil {
			r.account = map[string]bool{}
		}
		r.account[account] = true
	}
}

// layer reports the first reserved layer instance the dispatch would
// run through, in the order Room names layers full (§8.1), and whether
// there is one. A reserved runner layer is always the polling runner's
// own: a lease in this call would run on no other.
func (r capReservation) layer(job caps.Job) (string, bool) {
	switch {
	case r.runner:
		return caps.LayerRunner, true
	case job.Account != "" && r.account[job.Account]:
		return caps.LayerAccount, true
	case r.global:
		return caps.LayerGlobal, true
	}
	return "", false
}

// The rank choices a lease records (§8): the agent came from the sampled,
// cost-weighted ranking, or the job named it (a fix round, a pinned restart)
// and nothing was ranked.
const (
	pickSampled = "sampled"
	pickPinned  = "pinned"
)

// defaultTaskEffort is the effort a task job runs at when neither the task
// nor its agent names one, in brigada's task vocabulary (§8).
const defaultTaskEffort = "medium"

// agentCand is one eligible agent of the lease's ranking (§8): its
// harness rides beside the id so the grant can name it, its score is the
// outcome record's for the job's (repo, class), and rank is its place in
// the ranking, 0 the first to try.
type agentCand struct {
	id       int64
	adapter  string // the adapter the agent was registered under: with the model, its identity on its runner
	harness  string
	score    float64
	rank     int
	attempts int
	success  int
	account  string
	weight   int     // the configured cost weight of the agent's (harness, model)
	draw     float64 // p, the sampled success rate the ranking used; 0 when unsampled
	tie      float64 // the further draw that breaks exact ties

	tierAsked  string
	tierServed string

	// family is the agent's model family and runner the runner that
	// advertised it: what the review placement's family steps (issue
	// #126) sort every runner's candidates by, before the polling
	// runner's own filter runs.
	family string
	runner int64

	// Filled for every lookup, but read only for the agents that cannot
	// take the job yet (qualifyingAgentsTx): model, health, and the
	// cooling deadline — the later of the agent's account cooling_until
	// and its class-scoped reliability cooldown for the job's class
	// (class_cooldown, §8), so a quarantined agent reads as cooling.
	model   string
	health  string
	cooling string
}

// rankAgents orders the candidates for a pick (§8). Each draws p from
// Beta(successes + 0.5, failures + 0.5), its outcome record for the job's
// (repo, class); they rank by weight / p, lowest first. A weight of 0
// ranks before every positive weight, and among zero weights the higher p
// goes first. Exact ties break by a further draw, so no agent wins them by
// id alone. A nil rnd leaves the candidates in id order, undrawn.
func rankAgents(cands []agentCand, rnd func() float64) {
	if rnd != nil {
		for i := range cands {
			c := &cands[i]
			c.draw = betaDraw(rnd, float64(c.success)+0.5, float64(c.attempts-c.success)+0.5)
			c.tie = rnd()
		}
		sort.SliceStable(cands, func(x, y int) bool { return ranksBefore(&cands[x], &cands[y]) })
	}
	for i := range cands {
		cands[i].rank = i
	}
}

// ranksBefore is rankAgents' order.
func ranksBefore(a, b *agentCand) bool {
	switch {
	case (a.weight == 0) != (b.weight == 0):
		return a.weight == 0
	case a.weight == 0 && a.draw != b.draw:
		return a.draw > b.draw
	case a.weight != 0:
		if ka, kb := float64(a.weight)/a.draw, float64(b.weight)/b.draw; ka != kb {
			return ka < kb
		}
	}
	return a.tie < b.tie
}

// leaseAgentsTx ranks the agents the lease may pick from (§8, §8.1): the
// runner's agents matching the job's harness constraint, ready and out
// of cooling at now, not capped at exactly 0 for the job's kind (the
// account cap, and the model cap for all but a foreman turn — issue
// #195), offering the job kind's class, and passing the
// review family rule when the job carries one (§7, §8) — cross-family
// alone under review.family=require, the family steps of issue #126
// under prefer — sampled by
// rankAgents from the outcome record of the job's (repo, class) and the
// configured cost weights. A job that requires an agent (§3) — a
// fix round resuming the author's session — has its list named
// outright: that agent or none, never ranked against another. Empty
// when the runner advertises no such agent — the caller then refuses
// the lease, unless the runner advertises nothing at all.
func leaseAgentsTx(tx *sql.Tx, cfg *Config, rnd func() float64, runner int64, j *jobRow, now string) ([]agentCand, []Removed, error) {
	return eligibleAgentsTx(tx, cfg, rnd, runner, j, kindClass(j.Kind), now)
}

// eligibleAgentsTx shares eligibility and ranking with automatic retries,
// whose candidate lookup uses the task's class rather than the job kind's.
// Runner 0 ranks all registered agents for an automatic restart's pin. A
// caller that only asks who qualifies passes a nil rnd and gets id order.
// A review under review.family=prefer is placed by the family order within
// the capability floor (issue #126, #263). An agent capped at exactly 0 for
// the job's kind is never returned (issue #195), so an automatic retry
// never pins one.
func eligibleAgentsTx(tx *sql.Tx, cfg *Config, rnd func() float64, runner int64, j *jobRow, class, now string) ([]agentCand, []Removed, error) {
	return qualifyingAgentsTx(tx, cfg, rnd, runner, j, class, now, false)
}

// qualifyingAgentsTx is eligibleAgentsTx's lookup: the one placement
// pipeline for work, fix, task review, plan review and foreman jobs (§8,
// issue #263), in stages. Structural eligibility first — the registered
// class, the harness/model/runner/label constraints, an explicit pin,
// session affinity, the family rule where family matters and the logical
// attempt's exclusion (qualifyingAgentRowsTx) — then the cap-0 drop
// (zeroCapLayer, issue #195): an agent whose account, or for any kind but a
// foreman turn whose model, is capped at exactly 0, configured or
// headroom-zeroed for a task job (§8.2), can never take the job, so it is
// not a candidate, an automatic retry's pin or what the cooling hold waits
// on; a merely full cap is the lease's cap gate, as before. Current
// availability next: broken, auth-failed, cooling and class-quarantined
// agents are left out of the pick — the reliability cooldown on the job's
// class reads as cooling (§8), so a quarantined agent never wins a lease
// whatever its cost weight, yet stays in the unavailable lookup the
// cooling hold and the park reasons read. The capability floor then
// fixes the served tier — the asked tier is a minimum, climbed but never
// stepped down — and the declared preference orders the candidates
// within it: a prefer review's family
// groups (issue #126), else the cost-weighted sampling alone. Capacity is
// the lease's cap gate over the ordered candidates.
//
// With unavailable true the lookup also returns the agents that are broken
// or cooling at now — those that qualify structurally but cannot take the
// job yet — with their model, health and cooling deadline filled in: what
// the cooling hold (§8.1) and the queue-TTL park reason read. The tier and
// preference choice reads every runner's agents together; the polling
// runner's filter runs last. A review retry's agent exclusion is applied as
// the preference it is (§7): the lift is decided inside
// qualifyingAgentRowsTx, so the tier choice, the candidates and the hold
// all read the same exclusion.
func qualifyingAgentsTx(tx *sql.Tx, cfg *Config, rnd func() float64, runner int64, j *jobRow, class, now string, unavailable bool) ([]agentCand, []Removed, error) {
	limits := cfg.Caps
	foreman, err := foremanAccountSetTx(tx, limits, j.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	// The tier the job asks for (§8): the task's effective tier for a work
	// or fix job, the review tier for a review (jobTierTx); a plan review
	// (§6.2) has no task, so the project's plan_review.tier asks. Foreman
	// turns and pinned jobs rank no tier.
	asked := ""
	if j.TaskID != 0 && j.Kind != KindForeman {
		if asked, err = jobTierTx(tx, cfg.Review, j); err != nil {
			return nil, nil, err
		}
	} else if j.Kind == KindPlanReview {
		if asked, err = planReviewTierTx(tx, cfg, j); err != nil {
			return nil, nil, err
		}
	}
	rows, removed, err := qualifyingAgentRowsTx(tx, cfg.Review.Family, 0, j, class, now)
	if err != nil {
		return nil, nil, err
	}
	var dropped []Removed
	rows, dropped = dropZeroCapped(limits, foreman, j.Kind, rows)
	removed = append(removed, dropped...)

	prefer := familyPrefer(cfg.Review.Family) && (j.Kind == KindReview || j.Kind == KindPlanReview)
	var author int64
	var authorFamily string
	if prefer {
		if author, authorFamily, err = reviewAuthorKnownFamilyTx(tx, j); err != nil {
			return nil, nil, err
		}
	}
	// The capability floor, then the declared preference, pick the served
	// tier. A pinned job names its agent and is never moved to another tier.
	served := ""
	if j.RequireAgent == 0 && asked != "" {
		if prefer {
			served = preferServedTier(limits, foreman, rows, author, authorFamily, asked, now)
		} else {
			served = tierServedRows(limits, foreman, rows, asked, now)
		}
	}
	var cands []agentCand
	for _, c := range rows {
		tier := limits.TierOf(c.harness, c.model)
		if served != "" && tier != served {
			removed = append(removed, Removed{Agent: c.id, Reason: "tier " + tier + " (served " + served + ")"})
			continue
		}
		if !unavailable && (c.health != "ready" || c.cooling > now) {
			reason := "broken"
			if c.health == "ready" {
				reason = "cooling until " + c.cooling
			}
			removed = append(removed, Removed{Agent: c.id, Reason: reason})
			continue
		}
		if runner != 0 && c.runner != runner {
			continue // another runner's agent: not offered here, not removed
		}
		if asked != "" {
			c.tierAsked, c.tierServed = asked, tier
		}
		c.weight = limits.CostOf(c.harness, c.model)
		cands = append(cands, c)
	}
	if j.RequireAgent != 0 {
		rnd = nil // a pinned job names its agent: nothing to rank or draw
	}
	if prefer {
		cands = orderPreferCandidates(cands, rnd, author, authorFamily)
		// The family order is judged over every runner: a polling runner
		// whose best family group here is below the winning one gets nothing
		// — the winning group's runner leases it. Only a winning group that
		// is present here but cap-full falls through to the next family group
		// at the same tier (the cap gate walks the order). The cooling hold's
		// unavailable lookup keeps its agents whatever the family order.
		if !unavailable && authorFamily != "" && len(cands) > 0 {
			win := preferWinningClass(limits, rows, author, authorFamily, served, now)
			if preferFamilyClass(cands[0].id, cands[0].family, author, authorFamily) != win {
				cands = nil
			}
		}
	} else {
		rankAgents(cands, rnd)
	}
	return cands, removed, nil
}

// tierServedRows picks the served tier over a given set of qualifying
// agents. An agent counts as available for its tier only when it is ready
// and not cooling at all: an agent whose cooling_until is ahead of now,
// whatever the distance to the reset, is unavailable, like a broken one. A
// model or account capped at exactly 0 — configured, or headroom-zeroed for
// a task job (§8.2) — can never take a job, so its agents do not count as
// ready; a cap that is merely full still waits (§8). Other caps are applied
// later, after the tier is fixed. The asked tier is a floor — prefer it,
// then climb to the next tier up, never step down (issue #263). With no
// ready agent at or above the floor, the tier of the agent that resets
// first among those tiers is served, so the job waits for the earliest
// reset the floor allows, never a lower tier's. The prefer placement
// (issue #126) applies its family order within the same floor.
func tierServedRows(limits caps.Limits, foreman map[string]bool, agents []agentCand, asked, now string) string {
	floor := slices.Index(adapter.Tiers, asked)
	hasReady := map[string]bool{}
	var soonest string
	soonestTiers := map[string]bool{}
	for _, a := range agents {
		if a.health != "ready" || cappedAtZero(limits, foreman, a.account, a.model) {
			continue
		}
		tier := limits.TierOf(a.harness, a.model)
		if floor >= 0 && slices.Index(adapter.Tiers, tier) < floor {
			continue // below the floor: never served, never waited on
		}
		if a.cooling <= now {
			hasReady[tier] = true
			continue
		}
		switch {
		case soonest == "" || a.cooling < soonest:
			soonest, soonestTiers = a.cooling, map[string]bool{tier: true}
		case a.cooling == soonest:
			soonestTiers[tier] = true
		}
	}
	if len(hasReady) == 0 {
		hasReady = soonestTiers
	}
	return tierServed(asked, hasReady)
}

// headroomZeroed reports whether the headroom rule (§8.2) zeroes the
// account's cap for a task job: headroom on, the account one of the
// project's foreman accounts, and HeadroomCap of its configured cap 0. An
// account with no configured cap is never headroom-zeroed.
func headroomZeroed(limits caps.Limits, foreman map[string]bool, account string) bool {
	if limits.NoHeadroom || !foreman[account] {
		return false
	}
	n, ok := limits.Account[account]
	return ok && caps.HeadroomCap(n) == 0
}

// cappedAtZero reports whether the model's cap or the account's cap is
// configured as exactly 0 (§8.1), or the account's cap is headroom-zeroed
// for a task job (§8.2). Its callers place task jobs alone.
func cappedAtZero(limits caps.Limits, foreman map[string]bool, account, model string) bool {
	if n, ok := limits.Model[model]; ok && n == 0 {
		return true
	}
	n, ok := limits.Account[account]
	return ok && (n == 0 || headroomZeroed(limits, foreman, account))
}

// zeroCapLayer names the cap layer — caps.LayerAccount or
// caps.LayerModel — that is configured as exactly 0 on an agent's path
// for a job of the given kind, or "" when none is (§8.1, issue #195). A
// headroom-zeroed account counts as capped at 0 for every kind but a
// foreman turn (§8.2). It follows caps.Room's exemptions: a foreman turn
// ignores the model cap, so only an account capped at 0 shuts an agent
// out of one; every other kind is shut out by either. An agent so capped
// can never take the job, so the placement drops it outright: it is
// neither a candidate nor an agent the cooling hold waits on.
func zeroCapLayer(limits caps.Limits, foreman map[string]bool, kind Kind, account, model string) string {
	if n, ok := limits.Account[account]; ok && (n == 0 || (kind != KindForeman && headroomZeroed(limits, foreman, account))) {
		return caps.LayerAccount
	}
	if kind != KindForeman {
		if n, ok := limits.Model[model]; ok && n == 0 {
			return caps.LayerModel
		}
	}
	return ""
}

// dropZeroCapped removes the agents zeroCapLayer shuts out of a job of
// the given kind, keeping the rest in order, and reports each removal and
// the layer that caused it.
func dropZeroCapped(limits caps.Limits, foreman map[string]bool, kind Kind, rows []agentCand) ([]agentCand, []Removed) {
	kept := rows[:0:0]
	var removed []Removed
	for _, c := range rows {
		if layer := zeroCapLayer(limits, foreman, kind, c.account, c.model); layer != "" {
			removed = append(removed, Removed{Agent: c.id, Reason: "capped at 0 at the " + layer + " layer"})
			continue
		}
		kept = append(kept, c)
	}
	return kept, removed
}

// tierServed prefers the asked tier, then climbs to the next tier up. The
// asked tier is a floor, so it never steps down (issue #263). hasReady
// names the tiers with an agent that is ready, not capped at 0 and not
// cooling. With none at or above the floor, retain the asked tier.
func tierServed(asked string, hasReady map[string]bool) string {
	at := slices.Index(adapter.Tiers, asked)
	if at < 0 || hasReady[asked] {
		return asked
	}
	for _, tier := range adapter.Tiers[at+1:] {
		if hasReady[tier] {
			return tier
		}
	}
	return asked
}

// qualifyingAgentRowsTx applies the shared pin, harness/model, class,
// family and exclusion filters, without health, cooling or tier. The
// family rule follows the review.family setting (issue #126): require
// keeps the cross-family-only rule of §7 and §8; prefer lets every step
// of the ladder through at once — a known different family, the author's
// own on another agent, the author's own agent — and the lease's step
// choice sorts them. The job's exclusion set (§7) holds for its whole
// logical attempt: the agents that failed it never qualify again, so
// the lease's candidates, the tier choice and the structural reviewer
// checks all read the same set. Structural reviewer checks also use
// this: broken or cooling reviewers still exist.
func qualifyingAgentRowsTx(tx *sql.Tx, reviewFamily string, runner int64, j *jobRow, class, now string) ([]agentCand, []Removed, error) {
	author, err := reviewAuthorTx(tx, j)
	if err != nil {
		return nil, nil, err
	}
	// A foreman turn runs on the harness AND model its project chose: only
	// an agent offering exactly that pair qualifies, and a turn whose pair
	// cannot be resolved has no agent at all.
	harness, model := j.Harness, ""
	if j.Kind == KindForeman {
		pair, err := foremanPairTx(tx, j)
		if err != nil {
			return nil, nil, err
		}
		if !pair.ok() {
			return nil, nil, nil
		}
		harness, model = pair.harness, pair.model
	}
	query := `SELECT a.id, a.family, a.harness, a.classes, a.model, a.health, COALESCE(a.cooling_until, ''), COALESCE(o.attempts, 0), COALESCE(o.successes, 0), a.adapter, a.account, a.runner_id, COALESCE(cc.cooling_until, '')
		FROM agents a LEFT JOIN (SELECT agent_id, SUM(attempts) AS attempts, SUM(successes) AS successes
			FROM outcomes WHERE project_id = ? AND class = ? GROUP BY agent_id) o ON o.agent_id = a.id
		LEFT JOIN class_cooldown cc ON cc.agent_id = a.id AND cc.class = ?
		WHERE 1 = 1`
	args := []any{j.ProjectID, class, class}
	if runner != 0 {
		query += " AND a.runner_id = ?"
		args = append(args, runner)
	}
	if harness != "" {
		query += " AND a.harness = ?"
		args = append(args, harness)
	}
	if model != "" {
		query += " AND a.model = ?"
		args = append(args, model)
	}
	if j.RequireAgent != 0 {
		query += " AND a.id = ?"
		args = append(args, j.RequireAgent)
	}
	rows, err := tx.Query(query+" ORDER BY a.id", args...)
	if err != nil {
		return nil, nil, fmt.Errorf("pick the agent of runner %d: %w", runner, err)
	}
	defer rows.Close()
	authorFamily := ""
	if familyPrefer(reviewFamily) && (j.ExcludeFamily != "" || j.Kind == KindReview || j.Kind == KindPlanReview) {
		if _, authorFamily, err = reviewAuthorKnownFamilyTx(tx, j); err != nil {
			return nil, nil, err
		}
	}
	var cands []agentCand
	var removed []Removed
	for rows.Next() {
		var id int64
		var attempts, successes int
		var family, harness, classes, model, health, cooling, adapterName, account, classCooling string
		var runnerID int64
		if err := rows.Scan(&id, &family, &harness, &classes, &model, &health, &cooling, &attempts, &successes, &adapterName, &account, &runnerID, &classCooling); err != nil {
			return nil, nil, fmt.Errorf("pick the agent of runner %d: %w", runner, err)
		}
		// The class-scoped reliability cooldown (§8) reads as cooling:
		// the agent cannot take this class until the later of its
		// account reset and its quarantine expiry, and the hold waits
		// for exactly that deadline.
		if classCooling > cooling {
			cooling = classCooling
		}
		// Ordinary work and fix leases use the implement class. A pinned
		// work restart already qualified against the task's class when
		// the retry was queued; do not reject that pin for lacking implement.
		pinnedRetry := j.Kind == KindWork && j.Restart && j.RequireAgent != 0
		if class != "" && j.Kind != KindForeman && !pinnedRetry && !agentOffersClass(classes, class) {
			removed = append(removed, Removed{Agent: id, Reason: "class " + class + " not offered"})
			continue
		}
		if slices.Contains(j.ExcludeAgents, id) {
			removed = append(removed, Removed{Agent: id, Reason: "excluded: failed the attempt"})
			continue
		}
		if j.ExcludeFamily != "" || j.Kind == KindReview || j.Kind == KindPlanReview {
			switch {
			case j.RequireAgent != 0 && id == j.RequireAgent:
				// A pinned job (a re-review on its reviewer's session)
				// keeps its agent whatever the family: the pin is the
				// placement.
			case familyPrefer(reviewFamily):
				if !reviewAgentQualifiesPrefer(id, family, classes, authorFamily, author) {
					removed = append(removed, Removed{Agent: id, Reason: "author"})
					continue
				}
			case !reviewAgentQualifies(id, family, classes, j.ExcludeFamily, j.ExcludeAgents, author):
				reason := "family (review.family=require)"
				if id == author {
					reason = "author"
				}
				removed = append(removed, Removed{Agent: id, Reason: reason})
				continue
			}
		}
		cands = append(cands, agentCand{id: id, adapter: adapterName, harness: harness, model: model, health: health, cooling: cooling,
			family: family, runner: runnerID, account: account, attempts: attempts, success: successes, score: Score(attempts, successes)})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("pick the agent of runner %d: %w", runner, err)
	}
	for i := range cands {
		cands[i].rank = i
	}
	return cands, removed, nil
}

// kindClass is the dispatch class for ordinary leases (§8): work and fix
// use implement regardless of the task's class; review and foreman jobs
// use review and answer respectively for the outcomes join. A plan
// review (§6.2) is placed like a review. Foreman turns are exempt
// from the advertised-class filter: their pair is the constraint.
//
// These are agent classes picked by job kind, not a task's class, so
// they read no column of the class table (class.go), only its names.
func kindClass(k Kind) string {
	switch k {
	case KindWork, KindFix:
		return classImplement
	case KindReview, KindPlanReview:
		return classReview
	case KindForeman:
		return classAnswer
	}
	return ""
}

// runnerHasAgentsTx reports whether the runner advertised any agents at
// all. The lease's refusal rule turns on it: a runner with agents that
// offers none for a job does not take it, while a runner with no
// advertisement leases with nothing recorded, as it always has.
func runnerHasAgentsTx(tx *sql.Tx, runner int64) (bool, error) {
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM agents WHERE runner_id = ?", runner).Scan(&n); err != nil {
		return false, fmt.Errorf("count the agents of runner %d: %w", runner, err)
	}
	return n > 0, nil
}

// reviewAgentQualifies is the require placement's agent test (§7, §8):
// when a family is excluded, the agent needs a known different family;
// it must also offer review and differ from the author and the excluded
// agents. The exclusions name the author, its family and the agents that
// failed the job's logical attempt; empty values exclude nothing.
func reviewAgentQualifies(id int64, family, classes, excludeFamily string, excludeAgents []int64, author int64) bool {
	switch {
	case slices.Contains(excludeAgents, id) || id == author:
		return false
	case excludeFamily != "" && (family == "" || family == excludeFamily):
		return false
	}
	return agentOffersClass(classes, string(KindReview))
}

// reviewAgentQualifiesPrefer is the prefer placement's structural agent
// test (issue #126): every family step of the ladder qualifies at once —
// a known different family, the author's own on another agent, the
// author's own agent — and the lease's step choice sorts them. An author
// of unknown family keeps today's rule, any review-class agent but the
// author's own: "any available review-class agent ... as today" keeps
// the author out, and the ladder's own-agent step is reached through a
// known family alone — a choice, so the author never reviews its own
// work unnamed by any family. An agent of unknown family never serves an
// author of a known one, so no unknown relationship is ever a placement.
func reviewAgentQualifiesPrefer(id int64, family, classes, authorFamily string, author int64) bool {
	switch {
	case !agentOffersClass(classes, string(KindReview)):
		return false
	case authorFamily == "":
		return id != author
	default:
		return family != ""
	}
}

// agentOffersClass reports whether the agent's advertised classes (§5.1,
// a JSON array) include class. A classes column that will not parse
// offers nothing.
func agentOffersClass(classes, class string) bool {
	var offered []string
	if json.Unmarshal([]byte(classes), &offered) != nil {
		return false
	}
	return slices.Contains(offered, class)
}

// holdAtCapTx records that a full cap layer holds a queued job (§8.1).
// cap_held_at is stamped on every hold — the queue TTL counts from the
// later of queued_at and it, so a job runners keep finding cap-blocked
// waits as long as it takes — while the job_cap_held event lands only
// when the hold starts or moves to another layer, never per poll.
// cap_held_layer names the layer kind and cap_held_key the held instance
// — the polling runner's id, the account label, the model name or the
// plan id, empty for a global hold — so the capacity snapshot attributes
// the queued job to exactly the instance that had no room, never to a
// guess from the job's harness (§12.2).
func holdAtCapTx(tx *sql.Tx, j *jobRow, job caps.Job, layer string, now time.Time) error {
	nowStr := fmtTime(now)
	if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?, cap_held_layer = ?, cap_held_key = ?, slot_hold = 0, updated_at = ? WHERE id = ?`,
		nowStr, layer, holdKey(layer, job), nowStr, j.ID); err != nil {
		return fmt.Errorf("hold job %d at the %s cap: %w", j.ID, layer, err)
	}
	if j.CapHeldLayer == layer {
		return nil
	}
	if _, err := appendEventTx(tx, evJobCapHeld, j.ProjectID, j.TaskID, j.ID,
		eventPayload{Layer: layer, Key: holdKey(layer, job)}, now); err != nil {
		return err
	}
	return nil
}

// holdKey is the cap_held_key stamp for one hold (§12.2): the instance
// within the layer that had no room — the polling runner's id, the
// account label, the model name or the plan id. A global hold names no
// instance and stamps an empty key.
func holdKey(layer string, job caps.Job) string {
	switch layer {
	case caps.LayerRunner:
		return strconv.FormatInt(job.Runner, 10)
	case caps.LayerAccount:
		return job.Account
	case caps.LayerModel:
		return job.Model
	case caps.LayerPlan:
		return strconv.FormatInt(job.Plan, 10)
	default:
		return ""
	}
}

// taskInfoTx reads the workspace fields of a worker job's task: the
// repo URL (the task's own, else the project's, §6.1), the base ref,
// the check command the runner runs after a done (§5.5), and the
// result branch a review job reviews (§7). A foreman turn belongs to
// no task; its reading checkout uses the project repo and default branch.
func taskInfoTx(tx *sql.Tx, j *jobRow) (repoURL, baseRef, checkCmd, branch string, err error) {
	if j.TaskID == 0 {
		if j.Kind == KindForeman || j.Kind == KindPlanReview {
			repoURL, baseRef, err = standaloneReviewInfoTx(tx, j)
			return repoURL, baseRef, "", "", err
		}
		return "", "", "", "", nil
	}
	var override string
	err = tx.QueryRow(`SELECT COALESCE(t.repo_url, ''), COALESCE(NULLIF(p.transport_url, ''), p.repo_url), t.base_ref, COALESCE(t.check_cmd, ''), COALESCE(t.branch, '')
		FROM tasks t JOIN plans pl ON pl.id = t.plan_id JOIN projects p ON p.id = pl.project_id
		WHERE t.id = ?`, j.TaskID).
		Scan(&override, &repoURL, &baseRef, &checkCmd, &branch)
	if err != nil {
		return "", "", "", "", fmt.Errorf("read task %d: %w", j.TaskID, err)
	}
	if override != "" {
		// The task's own URL is the transport the runner fetches with
		// (§5.1), as given. A legacy override the canonical rules refuse
		// (an ambiguous or credential-looking form) is never handed on:
		// the grant carries no repo, so the runner fails the job with
		// "no repo URL" instead of a git error quoting the string into a
		// failure result and its event.
		if _, perr := Canonicalize(override); perr != nil {
			return "", baseRef, checkCmd, branch, nil
		}
		repoURL = override
	}
	return repoURL, baseRef, checkCmd, branch, nil
}

// effectiveLandTargetTx is the project's land_target setting, or the
// given default branch when none is set (§6.3).
func effectiveLandTargetTx(tx *sql.Tx, project int64, defaultBranch string) (string, error) {
	s, err := projectApprovalTx(tx, project)
	if err != nil {
		return "", err
	}
	if s.LandTarget == "" {
		return defaultBranch, nil
	}
	return s.LandTarget, nil
}

// standaloneReviewInfoTx reads what a job with no task takes from the
// project (§7): its repo URL and its default branch. A standalone
// review's diff starts from the effective land target, which its grant
// resolves from that branch (lease_grant.go); foreman turns use the
// same project metadata for their reading checkout.
func standaloneReviewInfoTx(tx *sql.Tx, j *jobRow) (repoURL, baseRef string, err error) {
	if err := tx.QueryRow("SELECT COALESCE(NULLIF(transport_url, ''), repo_url), default_branch FROM projects WHERE id = ?", j.ProjectID).
		Scan(&repoURL, &baseRef); err != nil {
		return "", "", fmt.Errorf("read project %d: %w", j.ProjectID, err)
	}
	return repoURL, baseRef, nil
}

// jobBranchTx names the branch a work or fix job works on (§5.1, §5.6):
// the task's current branch for a fix round — the round continues the
// work the task's completion recorded — and for a work job a name of
// the task's own: brigada/task-<id> for its first attempt, and
// brigada/task-<id>-r<n> after the task's n-th restart, counted over
// the task's restart jobs, this one included, so each restart works on
// a branch no earlier attempt pushed to and its push from a fresh base
// is a fast-forward of its own branch. A fix round on a task that has
// no branch yet — nothing of its work completed to record one — takes
// the work rule's name: the branch its work starts on. A review reads
// the task's branch without moving it (§7) and a foreman turn belongs
// to no task; both name nothing.
func jobBranchTx(tx *sql.Tx, j *jobRow) (string, error) {
	if j.Kind != KindWork && j.Kind != KindFix {
		return "", nil
	}
	if j.Kind == KindFix {
		var branch string
		if err := tx.QueryRow("SELECT COALESCE(branch, '') FROM tasks WHERE id = ?", j.TaskID).
			Scan(&branch); err != nil {
			return "", fmt.Errorf("read the branch of task %d: %w", j.TaskID, err)
		}
		if branch != "" {
			return branch, nil
		}
	}
	var restarts int64
	if err := tx.QueryRow("SELECT COUNT(*) FROM jobs WHERE task_id = ? AND restart = 1", j.TaskID).
		Scan(&restarts); err != nil {
		return "", fmt.Errorf("count the restarts of task %d: %w", j.TaskID, err)
	}
	if restarts == 0 {
		return fmt.Sprintf("%s%d", taskBranchPrefix, j.TaskID), nil
	}
	return fmt.Sprintf("%s%d-r%d", taskBranchPrefix, j.TaskID, restarts), nil
}
