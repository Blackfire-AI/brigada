package engine

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The read paths (Status, History) read a read-only snapshot and sweep
// in their own short write only when a sweep is due (statusSweepDueTx):
// otherwise a looping status holds the write lock most of the time and
// other writers time out busy.

// readPaths are the read paths these tests drive, each by name.
func readPaths(e *env) map[string]func() error {
	return map[string]func() error{
		"status": func() error {
			_, err := e.eng.Status(e.ctx, 0)
			return err
		},
		"history": func() error {
			_, err := e.eng.History(e.ctx, HistoryQuery{})
			return err
		},
	}
}

// TestReadPathOpensNoWriteWhenNoSweepIsDue: after a committed sweep,
// with the clock moved less than the sweep interval and no deadline
// passed, a status or history read opens no write transaction.
func TestReadPathOpensNoWriteWhenNoSweepIsDue(t *testing.T) {
	for name := range readPaths(newEnv(t)) {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.submit(e.work())
			e.mustSweep()
			e.clock.Advance(e.eng.cfg.SweepInterval / 2)
			before := e.eng.updates.Load()
			if err := readPaths(e)[name](); err != nil {
				t.Fatal(err)
			}
			if n := e.eng.updates.Load() - before; n != 0 {
				t.Fatalf("%s opened %d write transactions, want none: no sweep was due", name, n)
			}
		})
	}
}

// TestReadPathSweepsAnExpiredLease: clause (c) — a lease past its expiry,
// with the clock still inside the sweep interval, is requeued by the
// next status or history read.
func TestReadPathSweepsAnExpiredLease(t *testing.T) {
	for name := range readPaths(newEnv(t)) {
		t.Run(name, func(t *testing.T) {
			e := newEnvCfg(t, func(c *Config) { c.LeaseTTL = 10 * time.Second })
			e.submit(e.work())
			g := e.leaseAny(e.runner1) // the lease's own call commits a sweep tick
			if g == nil {
				t.Fatal("no lease")
			}
			e.clock.Advance(11 * time.Second)
			if e.clock.Now().Sub(e.eng.lastSweep) >= e.eng.cfg.SweepInterval {
				t.Fatal("the clock left the sweep interval; the test must stay inside it")
			}
			before := e.eng.updates.Load()
			if err := readPaths(e)[name](); err != nil {
				t.Fatal(err)
			}
			if got := e.str("SELECT status FROM jobs WHERE id = ?", g.JobID); got != statusQueued {
				t.Fatalf("job status = %q after %s, want queued: the lapsed lease was not swept", got, name)
			}
			if n := e.eng.updates.Load() - before; n != 1 {
				t.Fatalf("%s opened %d write transactions, want the one short sweep", name, n)
			}
		})
	}
}

// TestStatusSweepsPastTheSweepInterval: clause (b) — with no deadline
// passed, a status read once the last tick is a sweep interval old
// sweeps, and its committed sweep records the tick.
func TestStatusSweepsPastTheSweepInterval(t *testing.T) {
	e := newEnv(t)
	e.mustSweep()
	e.clock.Advance(e.eng.cfg.SweepInterval + time.Second)
	before := e.eng.updates.Load()
	if _, err := e.eng.Status(e.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if n := e.eng.updates.Load() - before; n != 1 {
		t.Fatalf("status opened %d write transactions, want the one sweep", n)
	}
	if !e.eng.lastSweep.Equal(e.clock.Now()) {
		t.Fatalf("last sweep tick %v, want the status's sweep at %v", e.eng.lastSweep, e.clock.Now())
	}
}

// TestStatusSweepsBeforeTheFirstTick: clause (a) — an engine with no
// committed sweep tick sweeps on its first status read.
func TestStatusSweepsBeforeTheFirstTick(t *testing.T) {
	e := newEnv(t)
	if _, err := e.eng.Status(e.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if e.eng.lastSweep.IsZero() {
		t.Fatal("no sweep tick after the first status read")
	}
}

// TestStatusDetectsASuspension: clause (a) — a clock jump past the
// suspension gap is still detected by a status read, as an
// engine_suspended event, and only once.
func TestStatusDetectsASuspension(t *testing.T) {
	e := newEnv(t)
	e.submit(e.work())
	e.mustSweep()
	e.clock.Advance(suspensionGap(e.eng.cfg.SweepInterval) + time.Hour)
	for range 2 {
		if _, err := e.eng.Status(e.ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.int("SELECT COUNT(*) FROM events WHERE kind = ?", evEngineSuspended); n != 1 {
		t.Fatalf("engine_suspended events = %d, want the one detection", n)
	}
	if got := e.str("SELECT queued_at FROM jobs WHERE task_id = ?", e.task); got != fmtTime(e.clock.Now()) {
		t.Fatalf("queued_at = %q, want restarted at the wake %q", got, fmtTime(e.clock.Now()))
	}
}

// TestWriterGetsInWhileStatusLoops: a goroutine looping Status over a
// store file leaves the write lock free, so a concurrent write gets in
// well within the store's 5 s busy timeout every time.
func TestWriterGetsInWhileStatusLoops(t *testing.T) {
	e := newEnvAt(t, filepath.Join(t.TempDir(), "store.db"), nil)
	for range 20 {
		e.submit(e.work())
		e.addTask("{}")
	}
	e.mustSweep()
	ctx, stop := context.WithCancel(e.ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	reads := 0
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			if _, err := e.eng.Status(ctx, 0); err != nil && ctx.Err() == nil {
				t.Errorf("status: %v", err)
				return
			}
			reads++
		}
	}()
	const bound = time.Second
	var worst time.Duration
	for i := range 20 {
		start := time.Now()
		err := e.eng.store.Update(e.ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE tasks SET note = ? WHERE id = ?", i, e.task)
			return err
		})
		if err != nil {
			t.Fatalf("write %d beside the status loop: %v", i, err)
		}
		worst = max(worst, time.Since(start))
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	wg.Wait()
	if worst > bound {
		t.Fatalf("slowest write waited %v beside the status loop, want under %v", worst, bound)
	}
	if reads == 0 {
		t.Fatal("the status loop never read")
	}
}
