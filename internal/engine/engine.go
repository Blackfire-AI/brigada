package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	mrand "math/rand"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/caps"
	"github.com/Blackfire-AI/brigada/internal/store"
)

// Kind is the dispatch class of a job (design §11): the three worker
// kinds, which belong to a task, and the foreman turn, which belongs to
// a project alone.
type Kind string

const (
	KindWork       Kind = "work"
	KindFix        Kind = "fix"
	KindReview     Kind = "review"
	KindForeman    Kind = "foreman"
	KindLand       Kind = "land"        // a landing (§7.1): no worker, a runner with git
	KindPlanReview Kind = "plan_review" // a plan review (§6.2): no task, an agent of a family other than the foreman's
	KindSweep      Kind = "sweep"       // dead task branches (§13.2): no task or worker, a runner with git
	KindSync       Kind = "sync"        // the land-target sync (§7.1): no task or worker, a runner with git
	KindRole       Kind = "role"        // legacy: a role's turn; submit refuses it, and the foreman's queued-turn query still covers legacy rows
	KindRelease    Kind = "release"     // one phase of a release (§7.1): no task or worker, a runner with git that advertises release
)

// Mode is how the runner starts the job (§5.6): a fresh session, or a
// resume of the key's session with its context kept.
type Mode string

const (
	ModeFresh   Mode = "fresh"
	ModeSession Mode = "session"
)

// Job statuses (§11). Queued, leased and running are live: the job's
// key is taken. Done, failed, cancelled and stalled are terminal: the
// key is free again.
const (
	statusQueued    = "queued"
	statusLeased    = "leased"
	statusRunning   = "running"
	statusDone      = "done"
	statusFailed    = "failed"
	statusCancelled = "cancelled"
	statusStalled   = "stalled"
)

// hardCap is the wall-time cap of a job kind (§5.6). ok is false for a
// kind with no cap. For a work or fix job it is only the worker's part, the
// runner's cap on the worker plus the margin: the setup and the check its
// lease carries come on top, so the cap of a job is jobHardCap's answer.
func (e *Engine) hardCap(kind Kind) (time.Duration, bool) {
	limit, ok := e.cfg.HardCaps[kind]
	return limit, ok
}

// classCap is the runner's effective wall-time cap of a job kind, which
// a lease grant carries.
func (e *Engine) classCap(kind Kind) time.Duration {
	return e.cfg.ClassCaps[kind]
}

func isTerminal(status string) bool {
	switch status {
	case statusDone, statusFailed, statusCancelled, statusStalled:
		return true
	}
	return false
}

// The runner's stop outcomes (§5.6): the outcome a completion carries
// when the runner ended the run itself — the worker stalled, or the
// run passed its class time cap. Both end the job as stalled; the
// result block tells the two apart, and the foreman that always takes
// a stalled job (§5.6) reads it there.
const (
	OutcomeStalled = "stalled"
	OutcomeTimeCap = "time_cap"
)

// The land_ready gate's outcomes (issue #87): the answers of the
// repo-relative command a land job runs before landing. held is the
// command's own hold — exit 1, its first output line the reason — and
// nothing lands until the user releases it; not ready is every other
// way it could not say yes — exit 2, another exit, a spawn failure, a
// timeout — and the landing is requeued on the not-before backoff.
// Both ride with a Result — the gate's record — never an Error, and
// end the job done: they are the gate's answers, not failures.
const (
	OutcomeLandHeld     = "held"
	OutcomeLandNotReady = "not ready"
	// OutcomeLandReady is a land_ready re-check's pass (§7.1 "Deciding a
	// batch hold"): the re-check of a squash-phase hold runs the command
	// alone and lands nothing, and its exit 0 releases the member into
	// one next batch with its gate skipped.
	OutcomeLandReady = "ready"
)

// isStopOutcome reports whether outcome is one the runner may complete
// a run with (§5.6).
func isStopOutcome(outcome string) bool {
	return outcome == OutcomeStalled || outcome == OutcomeTimeCap
}

// isLandOutcome reports whether outcome is one of the land_ready
// gate's (issue #87), a land job's alone to complete with.
func isLandOutcome(outcome string) bool {
	return outcome == OutcomeLandHeld || outcome == OutcomeLandNotReady || outcome == OutcomeLandReady
}

// Answer is how an engine call went. Errors are reserved for the store
// and for caller mistakes (a malformed complete); a runner's protocol
// outcome — lost, gone, fenced out — is an answer, so the caller can
// branch on it instead of parsing error text.
type Answer string

const (
	AnsOK         Answer = "ok"
	AnsAlready    Answer = "already"     // the idempotent repeat of a call that took effect
	AnsCreated    Answer = "created"     // submit: a queued job now exists
	AnsPending    Answer = "pending"     // submit: a live job holds the key; the follow-up flag is set
	AnsBusy       Answer = "busy"        // attach: the foreman is already spoken for
	AnsCapped     Answer = "capped"      // submit: the task's round cap is spent; nothing was created
	AnsCancelled  Answer = "cancelled"   // the job was cancelled
	AnsGone       Answer = "gone"        // no such job, or it ended without the caller's part in it
	AnsLost       Answer = "lost"        // the lease belongs to someone else now
	AnsStaleEpoch Answer = "stale_epoch" // fenced out by a recover (§6.4)
	AnsExpired    Answer = "expired"     // attach release: the hold lapsed first; the session id was still written
	// AnsStopRunning is a heartbeat's answer while the job's task carries
	// a pending stop-running restart (§5.6, §12.3): the lease is extended
	// as for ok, and the runner stops the worker as its own stall policy
	// would, pushes the branch and completes the job stalled, the result
	// block's reason StopRunningReason.
	AnsStopRunning Answer = "stop_running"
)

// StopRunningReason is the reason a run stopped by AnsStopRunning names
// in its stalled result block (§5.6).
const StopRunningReason = "stop_running"

// RoundCaps are the per-task caps on feedback rounds and restarts (§7,
// §6.1). Fix caps
// the fix rounds a failed check asks for, Review the fix rounds a
// review's "changes" asks for — both counted as the task's fix jobs —
// and Restart the restarts (§5.6); the shipped caps are 2, 2 and 3, and
// the escalation ladder (§8) can spend all three restarts: a standard-tier
// task at medium effort climbs three steps. A task's caps JSON overrides them
// key by key (fix_rounds, review_rounds, restart).
type RoundCaps struct {
	Fix     int
	Review  int
	Restart int
}

// Config tunes the engine. The zero value means "the default for this
// field": New fills those in, so Config{Now: clock} alone is a fully
// configured engine on an injected clock.
type Config struct {
	// Now is the engine's clock; tests inject one so they never sleep.
	Now func() time.Time
	// LeaseTTL is how long a lease lasts without a heartbeat (§5.1).
	LeaseTTL time.Duration
	// ReleaseExclude is how long a releasing runner doesn't see the job
	// it gave back: other runners go first, and a lone runner may retry
	// once the exclusion lapses.
	ReleaseExclude time.Duration
	// MaxAttempts is how many leases a job may lose before it fails as
	// "runner lost N times" instead of being offered again.
	MaxAttempts int
	// QueueTTL is how long a queued job waits for a lease before it
	// fails, so it cannot wedge its key forever.
	QueueTTL time.Duration
	// HardCaps is the wall-time cap per job kind, measured from the
	// job's current lease (§5.6). A work or fix job's own cap adds the
	// limits of the setup and the check its lease carries to its kind's
	// entry (jobHardCap). Entries here override the defaults for their
	// kind only.
	HardCaps map[Kind]time.Duration
	// ClassCaps are the runner's effective wall-time caps per job kind
	// (§5.6): what a runner stops a run at, one 5-minute margin under
	// the kind's entry in HardCaps so the runner saves the work first. A
	// job's lease grant carries its kind's entry, and the runner's stall
	// policy takes it over its own default. Zero — the value for a kind
	// with no runner cap, and the default when nothing sets the map —
	// lets the runner decide its own cap. The engine's lifecycle fills
	// this from the runner's defaults and the config file's
	// time_cap_minutes keys.
	ClassCaps map[Kind]time.Duration
	// RoundCaps are the default per-task round caps; a task's caps JSON
	// (fix_rounds, review_rounds, restart) overrides them per task.
	RoundCaps RoundCaps
	// ExactRoundCaps, when set, replaces the default round caps as given,
	// zeros included (RoundCaps reads zero as "the default"). The config
	// file's rounds.* keys arrive here.
	ExactRoundCaps *RoundCaps
	// Review is the engine-wide default tier, effort and family rule of a
	// review (§7, §8, issue #126); a task's own review_tier and
	// review_effort win over its tier and effort.
	Review ReviewConfig
	// TaskAutoRetry retries a transient work failure once on another ready
	// agent (§3). Nil keeps the default, on; false parks immediately.
	TaskAutoRetry *bool
	// PlanReview is the engine-wide default of the plan review (§6.2):
	// nil keeps the default, on. A project's plan_review setting
	// overrides it per project.
	PlanReview *bool
	// ForemanWakeBudget is how many foreman turns a project may be woken
	// into per UTC day (§4.3); zero — the default — keeps
	// defaultForemanWakeBudget. The count is of the project's foreman
	// jobs, turns this engine wakes and turns a person submits by hand
	// alike, but not a turn woken with a user message.
	ForemanWakeBudget int
	// Caps are the layered concurrency caps and cost weights (§8.1),
	// as the config named them; the zero value caps nothing. A runner's
	// own advertised cap folds into the runner layer.
	Caps caps.Limits
	// DataDir is where the engine keeps its artifact blobs (§9), laid
	// out content-addressed under artifacts/<sha256[:2]>/<sha256>. Zero
	// derives the directory of the store file; a store with no file of
	// its own keeps zero, and artifact uploads answer that plainly.
	DataDir string
	// StateDir is the engine's state directory, the base the lifecycle
	// derives its store, socket and log paths from and hands the engine
	// in EngineConfig. The engine's own code reads no path from it —
	// artifacts go under DataDir, snapshots under SnapshotDir — so New
	// only carries it as configured. Zero follows DataDir.
	StateDir string
	// MaxArtifactBytes caps one artifact upload (§9); zero keeps the
	// 64 MiB default.
	MaxArtifactBytes int64
	// Retention is how long messages and artifacts are kept before the
	// sweep prunes them (§9); zero — the default — keeps everything.
	// The event log is never pruned.
	Retention time.Duration
	// NewLeaseID mints lease ids: <owner>-<random hex>.
	NewLeaseID func(owner int64) (string, error)
	// NewLeaseToken mints the secret of a lease-scoped foreman token
	// (§12.1): random hex, returned once in the grant and stored only
	// as its sha256.
	NewLeaseToken func() (string, error)
	// Rand is the uniform source, a float in [0, 1), that the agent
	// ranking samples from (§8); tests inject it to pin the pick.
	Rand func() float64
	// LimitCooling is how long a task job's limit with no known reset
	// cools its account (§8 "Quota"), and how long a foreman turn
	// recorded on kimi is held at its five-hour window message, which
	// supplies no reset time (§4.4); zero keeps 30 minutes.
	LimitCooling time.Duration
	// CoolingWait is how long a queued task job waits for its cooling
	// agents to reset before the sweep parks it with a needs-you line
	// naming the agent, its reset and the bound (§8.1); zero keeps the
	// default. It bounds a cooling hold, so a job never waits silently
	// on a quota reset days away: a task job whose reset already lies
	// beyond the bound is parked at once.
	CoolingWait time.Duration
	// FailureStreak is how many consecutive failed completions by one
	// agent mark it broken (§8 "Health"); zero keeps 2.
	FailureStreak int
	// RunnerStale is how long a runner may go unseen before the sweep
	// marks its agents broken (§8 "Health"); zero keeps 15 minutes.
	RunnerStale time.Duration
	// ProbeDelay is how long an agent broken by repeated failures waits
	// before its first probe (§8 "Health"); zero keeps 5 minutes.
	ProbeDelay time.Duration
	// ProbeMaxDelay caps the growing delay between probes after failed
	// ones (§8 "Health"); zero keeps 1 hour.
	ProbeMaxDelay time.Duration
	// SweepInterval is how often the engine sweeps when the lifecycle's
	// idle ticker drives it (§13): the tick interval the sweep's
	// suspension check measures a gap against. Zero keeps the default,
	// the lifecycle's idle tick.
	SweepInterval time.Duration
	// PlanFiles turns the plan-file mirror on (§6.4): after each plan
	// change the engine pushes the plan's file to the project's remote.
	// Off by default — the mirror runs git against the project's repo URL —
	// and on in the running engine.
	PlanFiles bool
	// PlanFileRetry is how long a failed push holds the next attempt back;
	// zero keeps 30 seconds.
	PlanFileRetry time.Duration
	// PlanFileTimeout bounds one plan's fetch, commit and push; zero keeps
	// two minutes.
	PlanFileTimeout time.Duration
	// SnapshotDir is where the engine snapshots its store (§6.4): a
	// directory outside the store's own. Empty — the default — takes no
	// snapshots.
	SnapshotDir string
	// SnapshotEvery is the interval between snapshots; zero keeps 24
	// hours. Tests move it; the shipped engine does not.
	SnapshotEvery time.Duration
	// SnapshotKeep is how many snapshots stay; zero keeps 7.
	SnapshotKeep int
	// DefaultReviewer is the harness a standalone review (§7, `brigada
	// review --branch`) goes to when the author's family cannot be
	// told; empty = none, and such a review is then refused.
	DefaultReviewer string
	// BranchTrailers reads the Co-Authored-By trailer values of the
	// commits a branch holds beyond its base, one per line, from the
	// repo at repoURL; a standalone review's author-family fallback.
	// Nil keeps the git-backed default; tests inject it.
	BranchTrailers func(ctx context.Context, repoURL, base, branch string) (string, error)
	// RemoteBranchExists asks the repo at repoURL whether it holds the
	// branch: how a continue restart confirms a stopped run's salvage
	// branch before seeding from it (§5.6). Nil keeps the git ls-remote
	// default; tests inject it.
	RemoteBranchExists func(ctx context.Context, repoURL, branch string) (bool, error)
	// IssueFetch reads one issue or pull request of the repository at
	// repoURL (§12.2 issue_read) for a project whose tracker is github or
	// unset; gitea reads through TrackerHTTP and none reads nothing. GET
	// requests alone. Nil keeps the gh-backed default — the user's own gh login on the engine's host;
	// tests inject it so no test reaches the network.
	IssueFetch func(ctx context.Context, repoURL string, number int, comments bool) (*Issue, error)
	// TrackerToken resolves the token of the forge at host (host[:port] of
	// a project's tracker_url) from the machine config's
	// tracker.<host>.token reference, at the moment an issue is fetched;
	// ok is false when no reference is configured. Nil = no token is
	// configured for any host. The engine hands the token to the forge
	// request alone: never to a job's environment, the store, a log or an
	// error.
	TrackerToken func(host string) (token string, ok bool, err error)
	// TrackerHTTP is the HTTP client a gitea tracker is reached with: the
	// reads of issue_read (§12.2), GET requests alone. Nil keeps a plain
	// client with a 30 s timeout; tests inject one, and point tracker_url
	// at a local test server, so no test reaches the network.
	TrackerHTTP *http.Client
	// Warnf logs the warnings of work the engine does best-effort, the
	// plan-file mirror's failed pushes among them; nil logs to the
	// standard logger.
	Warnf func(format string, args ...any)
}

// DefaultConfig returns the shipped settings (design §5.6 and §6.1): a
// 90 s lease, a 120 s release exclusion, three lost attempts, a 10 m
// queue TTL, hard caps of 45 m for work and fix (the limits of a lease's
// setup and check come on top), 25 m for review and 30 m for a foreman
// turn, round caps of fix 2 and review 2 (§7's
// default), restart 3, and artifact uploads capped at 64 MiB each.
// Retention keeps everything (§9); DataDir follows the store file.
func DefaultConfig() Config {
	autoRetry := true
	return Config{
		Now:            func() time.Time { return time.Now().UTC() },
		LeaseTTL:       90 * time.Second,
		ReleaseExclude: 120 * time.Second,
		MaxAttempts:    3,
		QueueTTL:       10 * time.Minute,
		HardCaps: map[Kind]time.Duration{
			KindWork:       45 * time.Minute,
			KindFix:        45 * time.Minute,
			KindReview:     25 * time.Minute,
			KindForeman:    30 * time.Minute,
			KindPlanReview: 25 * time.Minute,
		},
		RoundCaps:         RoundCaps{Fix: 2, Review: 2, Restart: 3},
		Review:            ReviewConfig{Tier: ReviewTierBelow, Effort: defaultReviewEffort, Family: ReviewFamilyPrefer},
		TaskAutoRetry:     &autoRetry,
		ForemanWakeBudget: defaultForemanWakeBudget,
		MaxArtifactBytes:  defaultMaxArtifactBytes,
		NewLeaseID:        newLeaseID,
		NewLeaseToken:     newLeaseToken,
		Rand:              mrand.Float64,
		LimitCooling:      defaultLimitCooling,
		CoolingWait:       defaultCoolingWait,
		FailureStreak:     defaultFailureStreak,
		RunnerStale:       defaultRunnerStale,
		ProbeDelay:        defaultProbeDelay,
		ProbeMaxDelay:     defaultProbeMaxDelay,
		SweepInterval:     defaultSweepInterval,
		PlanFileRetry:     defaultPlanFileRetry,
		PlanFileTimeout:   defaultPlanFileTimeout,
		SnapshotEvery:     defaultSnapshotEvery,
		SnapshotKeep:      defaultSnapshotKeep,
		Warnf:             log.Printf,
		IssueFetch:        ghIssueFetch,
	}
}

// defaultSweepInterval is the engine's assumed sweep cadence (§13): the
// lifecycle's idle tick sweeps this often, so a gap between sweep ticks
// far past it means the host slept, not that the engine was merely busy
// or slow.
const defaultSweepInterval = 30 * time.Second

// defaultMaxArtifactBytes is the artifact upload cap (§9): room for a
// long session's transcript or check log, not for a runaway stream.
const defaultMaxArtifactBytes = 64 << 20

// defaultForemanWakeBudget is the shipped per-project wake budget (§4.3):
// foreman turns per UTC day — room for a busy project's judgment events
// without a runaway loop of turns. Every foreman job of the project
// counts against it, the engine's wakes and a person's manual submits
// alike.
const defaultForemanWakeBudget = 20

// newLeaseID mints the default lease id: the owning runner and random
// hex, unique per lease for the life of the store.
func newLeaseID(owner int64) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("mint lease id: %w", err)
	}
	return strconv.FormatInt(owner, 10) + "-" + hex.EncodeToString(b[:]), nil
}

// Engine is the lease engine (design §12.3, §6.4): the rules of
// the job queue — one live job per key, leases with fencing, coalescing
// submits, and the caps that keep a lost runner from wedging a key.
// Every operation is one transaction on the store and begins with a
// sweep, so expired leases and overspent caps are dealt with before
// anything reads or writes a job.
type Engine struct {
	store  mirroredStore // the store; its commits start the plan-file mirror (§6.4)
	cfg    Config
	mirror planMirror // the plan-file mirror's background push (§6.4)
	snap   snapshotState

	// beforeHeartbeatSweep, when set by a test, runs inside a heartbeat's
	// transaction just before its sweep, to play a slow sweep out.
	beforeHeartbeatSweep func()

	// betweenLeaseTx, when set by a test, runs in a lease poll between its
	// arrival transaction and its queue walk, the window where another
	// write can commit, so that interleaving is driven, not raced for.
	betweenLeaseTx func()

	// faultBusyTx, when set by a test, runs at the end of a retried
	// transaction's work — a sweep's, a heartbeat's, a prune's or a job
	// read's sweep: a busy error it
	// returns plays the store refusing the transaction the write lock, so
	// the bounded retry is tested deterministically, without holding a
	// real lock past the busy timeout.
	faultBusyTx func() error

	// afterTxCommit, when set by a test, runs after a write transaction
	// committed but before its sweep tick is recorded: it holds the
	// commit-to-bookkeeping window open, so a concurrent sweep's place in
	// the serialization is tested by driving the interleaving, not by
	// racing for it.
	afterTxCommit func()

	// The issue requirement's test hooks (§6.1): issueBeforeTx runs
	// between the view that read require_issue and the call's first
	// transaction, issueBeforePass2 between the forge check and the
	// second pass, so a test flips the setting or a task in the window;
	// issueBound, when not zero, replaces the check's 30 second bound.
	issueBeforeTx    func()
	issueBeforePass2 func()
	issueBound       time.Duration

	// releaseBeforeWrite, set by tests, runs between a release request's
	// issue read and its write transaction (§7.1); issueBound bounds that
	// read too.
	releaseBeforeWrite func()

	// ci is the CI wait's background reads (§7.1 "The CI wait").
	ci releaseCIPoller

	// updates counts the write transactions the engine opened
	// (mirroredStore.Update), so a test can tell a read that stayed on
	// the read-only snapshot from one that took the write lock.
	updates atomic.Int64

	// sweepMu guards lastSweep, the wall-clock time of the previous sweep
	// tick (§13): the suspension check reads the gap from it, and engine
	// calls may sweep concurrently. It guards the staged tick too: the
	// tick the transaction sweeping now has measured but not committed,
	// recorded only when that transaction commits (stageSweep).
	sweepMu     sync.Mutex
	lastSweep   time.Time
	stagedTx    *sql.Tx   // the transaction whose sweep staged a tick
	stagedSweep time.Time // the tick it staged

	// sweepTxSem serializes the engine's write transactions through their
	// commit bookkeeping (§13), one holder at a time: every engine write
	// begins with a sweep, and a sweep's tick is recorded only after its
	// transaction commits — after the store's write lock is already gone —
	// so the next transaction's sweep must wait for that recording, not
	// only for the lock, or two sweeps behind one suspension would both
	// read the pre-commit tick, detect the suspension twice and shift its
	// deadlines twice. It is a one-slot channel taken with the caller's
	// context, so a call queued behind holders — a heartbeat behind slow
	// writers — gives up at its own deadline instead of waiting without
	// bound. Views wait on nothing: readers hold no write lock and no
	// tick.
	sweepTxSem chan struct{}

	// drainMu guards draining, the runners that reported a restart
	// drain pending (§5.1): each takes no new lease and exits once its
	// running jobs finish. A register from the same runner clears its
	// mark — the fresh runner is up — and the engine's death clears all.
	drainMu  sync.Mutex
	draining map[int64]bool

	// runnerVersionMu guards runnerVersions, the version each runner last
	// sent in X-Brigada-Version (§12.3). Like the drain mark it is memory
	// alone: a runner the engine has not heard from has no entry, and a
	// call without the header records "".
	runnerVersionMu sync.Mutex
	runnerVersions  map[int64]string

	// signMu guards signed, each attach hold's sign level (signCreated on).
	// It is memory alone: a hold from before an engine restart has no entry
	// until a request comes, and its rows may be shown twice — in doubt,
	// give them back. An entry outlives its hold's expiry, for a late
	// release.
	signMu sync.Mutex
	signed map[int64]int
}

// New returns an engine over s. Zero fields of cfg keep their defaults.
func New(s *store.Store, cfg Config) *Engine {
	def := DefaultConfig()
	if cfg.Now != nil {
		def.Now = cfg.Now
	}
	if cfg.LeaseTTL > 0 {
		def.LeaseTTL = cfg.LeaseTTL
	}
	if cfg.ReleaseExclude > 0 {
		def.ReleaseExclude = cfg.ReleaseExclude
	}
	if cfg.MaxAttempts > 0 {
		def.MaxAttempts = cfg.MaxAttempts
	}
	if cfg.QueueTTL > 0 {
		def.QueueTTL = cfg.QueueTTL
	}
	for kind, limit := range cfg.HardCaps {
		if limit > 0 {
			def.HardCaps[kind] = limit
		}
	}
	for kind, limit := range cfg.ClassCaps {
		if limit > 0 {
			if def.ClassCaps == nil {
				def.ClassCaps = map[Kind]time.Duration{}
			}
			def.ClassCaps[kind] = limit
		}
	}
	if cfg.RoundCaps.Fix > 0 {
		def.RoundCaps.Fix = cfg.RoundCaps.Fix
	}
	if cfg.RoundCaps.Review > 0 {
		def.RoundCaps.Review = cfg.RoundCaps.Review
	}
	if cfg.RoundCaps.Restart > 0 {
		def.RoundCaps.Restart = cfg.RoundCaps.Restart
	}
	if cfg.ExactRoundCaps != nil {
		def.RoundCaps = *cfg.ExactRoundCaps
	}
	if cfg.Review.Tier != "" {
		def.Review.Tier = cfg.Review.Tier
	}
	if cfg.Review.Effort != "" {
		def.Review.Effort = cfg.Review.Effort
	}
	if cfg.Review.Family != "" {
		def.Review.Family = cfg.Review.Family
	}
	if cfg.TaskAutoRetry != nil {
		def.TaskAutoRetry = cfg.TaskAutoRetry
	}
	if cfg.PlanReview != nil {
		def.PlanReview = cfg.PlanReview
	}
	if cfg.ForemanWakeBudget > 0 {
		def.ForemanWakeBudget = cfg.ForemanWakeBudget
	}
	// The caps have no nonzero default to keep: the zero Limits caps
	// nothing, which is the default, so the configured value stands as
	// given — a set limit of 0 caps that layer at nothing (§8.1).
	def.Caps = cfg.Caps
	if cfg.DataDir != "" {
		def.DataDir = cfg.DataDir
	} else if p := s.Path(); p != "" && p != ":memory:" {
		def.DataDir = filepath.Dir(p)
	}
	def.StateDir = def.DataDir
	if cfg.StateDir != "" {
		def.StateDir = cfg.StateDir
	}
	if cfg.MaxArtifactBytes > 0 {
		def.MaxArtifactBytes = cfg.MaxArtifactBytes
	}
	if cfg.Retention > 0 {
		def.Retention = cfg.Retention
	}
	if cfg.NewLeaseID != nil {
		def.NewLeaseID = cfg.NewLeaseID
	}
	if cfg.NewLeaseToken != nil {
		def.NewLeaseToken = cfg.NewLeaseToken
	}
	if cfg.Rand != nil {
		def.Rand = cfg.Rand
	}
	if cfg.LimitCooling > 0 {
		def.LimitCooling = cfg.LimitCooling
	}
	if cfg.CoolingWait > 0 {
		def.CoolingWait = cfg.CoolingWait
	}
	if cfg.FailureStreak > 0 {
		def.FailureStreak = cfg.FailureStreak
	}
	if cfg.RunnerStale > 0 {
		def.RunnerStale = cfg.RunnerStale
	}
	if cfg.ProbeDelay > 0 {
		def.ProbeDelay = cfg.ProbeDelay
	}
	if cfg.ProbeMaxDelay > 0 {
		def.ProbeMaxDelay = cfg.ProbeMaxDelay
	}
	if cfg.SweepInterval > 0 {
		def.SweepInterval = cfg.SweepInterval
	}
	def.PlanFiles = cfg.PlanFiles
	if cfg.PlanFileRetry > 0 {
		def.PlanFileRetry = cfg.PlanFileRetry
	}
	if cfg.PlanFileTimeout > 0 {
		def.PlanFileTimeout = cfg.PlanFileTimeout
	}
	def.SnapshotDir = cfg.SnapshotDir
	def.DefaultReviewer = cfg.DefaultReviewer
	if cfg.BranchTrailers != nil {
		def.BranchTrailers = cfg.BranchTrailers
	}
	if cfg.RemoteBranchExists != nil {
		def.RemoteBranchExists = cfg.RemoteBranchExists
	}
	if cfg.IssueFetch != nil {
		def.IssueFetch = cfg.IssueFetch
	}
	def.TrackerToken = cfg.TrackerToken
	def.TrackerHTTP = cfg.TrackerHTTP
	if cfg.SnapshotEvery > 0 {
		def.SnapshotEvery = cfg.SnapshotEvery
	}
	if cfg.SnapshotKeep > 0 {
		def.SnapshotKeep = cfg.SnapshotKeep
	}
	if cfg.Warnf != nil {
		def.Warnf = cfg.Warnf
	}
	e := &Engine{cfg: def}
	e.sweepTxSem = make(chan struct{}, 1)
	e.ci.ctx, e.ci.stop = context.WithCancel(context.Background())
	e.ci.running, e.ci.last = map[int64]bool{}, map[int64]time.Time{}
	e.store = mirroredStore{Store: s, e: e}
	return e
}

// LeaseTTL is the configured lease lifetime (§5.1), which is also how
// long dispatch is held after a recover.
func (e *Engine) LeaseTTL() time.Duration { return e.cfg.LeaseTTL }

// MaxArtifactBytes is the configured cap on one artifact upload.
func (e *Engine) MaxArtifactBytes() int64 { return e.cfg.MaxArtifactBytes }

// TimeLayout is the store's timestamp format (§11): fixed-width UTC
// text, so lexicographic order is chronological order and the schema's
// TEXT columns can be compared and indexed as they are written. Tests
// and tools that seed store timestamps directly format with it.
const TimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func fmtTime(t time.Time) string {
	return t.UTC().Format(TimeLayout)
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(TimeLayout, s)
}

// capText renders a cap for the error that names it: "45m", not "45m0s".
func capText(d time.Duration) string {
	return strings.TrimSuffix(d.String(), "0s")
}

// noteBound is the most bytes a release reason keeps.
const noteBound = 500

// boundNote keeps a release reason to 500 bytes.
func boundNote(s string) string {
	return cutRune(s, noteBound)
}

// tailNote keeps the last max bytes of s, for a log whose end holds the
// failure. The cut moves forward to a rune boundary.
func tailNote(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	s = s[len(s)-max:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// boundReport keeps a foreman report to about 4 KB (§3, §10): the event
// carries the whole report — the history's record — while the short
// views cut their take at render time and point here.
func boundReport(s string) string {
	return cutRune(s, 4096)
}

// maxPlanReviewFindings is the most a plan review's findings carry (§6.2,
// issue #70): a verdict's findings reach the foreman whole under their
// own review-sized bound — not a note's 500 bytes — so a multi-KB
// verdict stays readable in the wake and the next round's prompt; the
// short views cut them at render time and point to the history.
const maxPlanReviewFindings = 16 * 1024

// boundPlanReviewFindings keeps a plan review's findings to about 16 KB.
func boundPlanReviewFindings(s string) string {
	return cutRune(s, maxPlanReviewFindings)
}

// cutRune keeps s within max bytes. The cut backs off to a complete
// rune: it may not land inside one, nor on a lead byte whose
// continuation was cut off.
func cutRune(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 {
		_, size := utf8.DecodeLastRuneInString(s)
		if size == 1 && s[len(s)-1] >= utf8.RuneSelf {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}
