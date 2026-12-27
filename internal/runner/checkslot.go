package runner

import (
	"context"
	"sync"
)

// The project's check slots: the setting check_max_parallel says how
// many of a project's checks — the worker check and the land check
// alike — may run at once on one runner. A project without it is
// bounded by the runner's own --max-parallel alone. The slots belong to
// the runner process, so they live on Config, which every job run of
// the process holds: never a map per job run, never a second Config.

// checkSlotsInitMu guards one thing alone: the nil check and the
// assignment that give a Config its registry on first use. It holds no
// bucket, no count and no waiter, so it is not a second registry —
// nothing waits on it, and the slots live behind checkSlotRegistry's
// own mutex. It sits at package level because Config travels by value
// (Run's parameter, the literal the command builds): a lock inside
// Config would be copied with it, which go vet's copylocks refuses.
var checkSlotsInitMu sync.Mutex

// checkSlotRegistry is the one registry of a runner process: every
// project's bucket under one mutex. A job run reaches it through its
// Config, so a land check and a worker check of one project wait on
// each other, and two projects never wait on each other.
type checkSlotRegistry struct {
	mu      sync.Mutex
	buckets map[int64]*checkSlotBucket
}

// checkSlotBucket is one project's slots. It is never removed once
// made — a waiter holds its pointer — and a quiet one is harmless: its
// capacity is only ever the limit of the latest grant to reach it.
type checkSlotBucket struct {
	// capacity is how many checks may run at once, the limit of the
	// latest grant that reached the bucket; running is how many hold a
	// slot now, and waiting how many are queued for one.
	capacity int
	running  int
	waiting  int
	// signal is closed and replaced whenever a waiter may now be
	// admitted — a slot was released, or the capacity grew — so every
	// waiter's select returns and it looks again. A waiter selects on it
	// beside its own context, which a sync.Cond cannot do: there a
	// waiter whose run ends stays stuck until the next release.
	signal chan struct{}
}

// newCheckSlotRegistry makes the registry a runner process checks
// under.
func newCheckSlotRegistry() *checkSlotRegistry {
	return &checkSlotRegistry{buckets: make(map[int64]*checkSlotBucket)}
}

// checkSlotRegistry returns the registry of check slots this runner
// process runs its checks under, making it when this Config carries
// none: Run's defaults makes it before any job exists, and a Config
// built by hand — a test's — gets its own on first use. The check and
// the assignment sit under checkSlotsInitMu, so runs racing on one
// Config that has no registry yet all reach one.
func (cfg *Config) checkSlotRegistry() *checkSlotRegistry {
	checkSlotsInitMu.Lock()
	defer checkSlotsInitMu.Unlock()
	if cfg.checkSlots == nil {
		cfg.checkSlots = newCheckSlotRegistry()
	}
	return cfg.checkSlots
}

// take waits for one of project's check slots under limit, a positive
// check_max_parallel, and returns the slot's release; ok is false when
// ctx ended the wait, and then no slot is held, no goroutine is left
// waiting and nothing runs — even when no other check of the project
// ever starts or ends.
//
// The bucket's capacity becomes limit here, so the setting reaches a
// project with the next check that starts after it changed, and never
// interrupts a check that runs. A check is admitted while fewer than
// the capacity run: a smaller limit keeps a new waiter waiting until
// fewer checks than it run, and a larger one wakes the waiters at once,
// the waiting ones included. Order among waiters is not promised.
//
// onWait, when set, runs once as the check starts waiting, outside the
// lock, with the bucket's running and waiting counts.
func (s *checkSlotRegistry) take(ctx context.Context, project int64, limit int, onWait func(running, waiting int)) (release func(), ok bool) {
	s.mu.Lock()
	b := s.buckets[project]
	if b == nil {
		b = &checkSlotBucket{signal: make(chan struct{})}
		s.buckets[project] = b
	}
	if limit > b.capacity {
		b.wake() // more may run now: the waiters already queued look again
	}
	b.capacity = limit
	if b.running < b.capacity {
		b.running++
		s.mu.Unlock()
		return s.releaser(project), true
	}
	wait := b.signal
	b.waiting++
	running, queued := b.running, b.waiting
	s.mu.Unlock()
	if onWait != nil {
		onWait(running, queued)
	}
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			b.waiting--
			s.mu.Unlock()
			return nil, false
		case <-wait:
		}
		s.mu.Lock()
		if b.running < b.capacity {
			b.running++
			b.waiting--
			s.mu.Unlock()
			return s.releaser(project), true
		}
		wait = b.signal
		s.mu.Unlock()
	}
}

// releaser returns the function that gives the slot back; it releases
// once, however often it is called.
func (s *checkSlotRegistry) releaser(project int64) func() {
	return sync.OnceFunc(func() { s.release(project) })
}

// release gives a slot back and wakes the bucket's waiters: one fewer
// check runs, so one of them may be admitted. The bucket is there, for
// the taker made it and nothing removes it.
func (s *checkSlotRegistry) release(project int64) {
	s.mu.Lock()
	b := s.buckets[project]
	b.running--
	b.wake()
	s.mu.Unlock()
}

// wake tells the bucket's waiters to look again. The caller holds s.mu.
func (b *checkSlotBucket) wake() {
	close(b.signal)
	b.signal = make(chan struct{})
}

// releaseNothing is the release of a check that took no slot.
var releaseNothing = func() {}

// checkSlot takes one of the project's check slots for the check this
// run is about to run, and returns its release. The grant's
// check_max_parallel is the cap; a grant without one — the project's
// unset setting, or an older engine's — takes no slot, waits for
// nothing and changes no bucket, so it takes no lock at all. ok is
// false when ctx ended the wait: no slot was taken.
func (r *jobRun) checkSlot(ctx context.Context) (release func(), ok bool) {
	limit := r.grant.CheckMaxParallel
	if limit <= 0 {
		return releaseNothing, true
	}
	return r.cfg.checkSlotRegistry().take(ctx, r.grant.ProjectID, limit, func(running, waiting int) {
		if r.cfg.Log != nil {
			r.cfg.Log.InfoContext(ctx, "waiting for one of the project's check slots",
				"job_id", r.grant.JobID, "project_id", r.grant.ProjectID, "check_max_parallel", limit,
				"running", running, "waiting", waiting)
		}
	})
}

// checkInSlot runs the project's check command in dir under the
// project's check slots: what the worker check and the land check both
// call, through checkWithReruns, in place of runCheckIn, after the setup
// that runs before the check. The slot is taken immediately before runCheckIn, so the
// check's bound starts only once the slot is held and the wait never
// eats it; the run's context is honoured through the wait and through
// the run alike, and the slot is held until runCheckIn returns and
// released on every return.
//
// ran is false when the context ended the wait: no command ran, and
// there is no check result to read.
func (r *jobRun) checkInSlot(ctx context.Context, dir string) (check CheckResult, ran bool) {
	release, ok := r.checkSlot(ctx)
	if !ok {
		return CheckResult{}, false
	}
	defer release()
	timeout := r.checkTimeout()
	return noteTimeout(runCheckIn(ctx, dir, r.grant.CheckCmd, timeout, r.cfg.markedCommandEnv(r.extraEnvVars()...)), timeout), true
}
