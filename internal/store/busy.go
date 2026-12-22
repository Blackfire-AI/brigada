package store

import (
	"context"
	"strings"
	"time"
)

// IsBusy reports whether err is SQLite refusing the database to the
// caller: SQLITE_BUSY or SQLITE_LOCKED, the "database is locked"
// family, as another connection held the write lock past the busy
// timeout. A bounded retry can ride that out; anything else cannot.
// The driver's error text is matched unwrapped, since every wrapping
// on the way up (fmt.Errorf's %w included) keeps the text.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "SQLITE_LOCKED") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// busyAttempts is how many times RetryBusy runs fn, the first attempt
// included; busyFirstBackoff is where its doubling backoff starts.
const (
	busyAttempts     = 5
	busyFirstBackoff = 25 * time.Millisecond
)

// busyMaxBackoff caps the doubling backoff of RetryBusyFor, whose
// budget is long enough that doubling alone would sleep through the
// moment the lock came free.
const busyMaxBackoff = time.Second

// RetryBusy runs fn and re-runs it while it fails busy (IsBusy), with
// the backoff doubling from busyFirstBackoff and bounded by
// busyAttempts. A fn that fails any other way, or succeeds, ends the
// retry with that result; a context that runs out ends it with the
// last busy error. fn must be safe to re-run — a failed transaction
// rolled back, so its effects are gone — and it should begin on a
// context that does not cancel under it, or the retry inherits the
// very failure it is meant to ride out.
func RetryBusy(ctx context.Context, fn func() error) error {
	backoff := busyFirstBackoff
	var err error
	for i := 0; i < busyAttempts; i++ {
		if i > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return err
			case <-timer.C:
			}
			backoff *= 2
		}
		if err = fn(); err == nil || !IsBusy(err) {
			return err
		}
	}
	return err
}

// RetryBusyFor is RetryBusy bounded by time instead of attempts, for a
// caller that can afford to wait out a long writer: no new attempt
// starts once budget has passed since the call, so the whole call takes
// at most budget plus one attempt (which may itself wait out the busy
// timeout). What RetryBusy says of fn and ctx holds here too.
func RetryBusyFor(ctx context.Context, budget time.Duration, fn func() error) error {
	deadline := time.Now().Add(budget)
	backoff := busyFirstBackoff
	for {
		err := fn()
		if err == nil || !IsBusy(err) {
			return err
		}
		wait := min(backoff, time.Until(deadline))
		if wait <= 0 {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		if !time.Now().Before(deadline) {
			return err
		}
		backoff = min(2*backoff, busyMaxBackoff)
	}
}
