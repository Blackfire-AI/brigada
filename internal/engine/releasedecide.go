package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The user's decision on a held release (07-review.md, "The release job"):
// approve queues the push of its candidate, reject settles it. Only the
// user reaches either.

// The states and the outcome a decision reads and writes (releases.state
// and releases.outcome, §11).
const (
	releaseStateHeld    = "held"    // waiting for the user's approval
	releaseStatePushing = "pushing" // the gate let the candidate through; its push is queued or runs

	releaseOutcomeRejected = "rejected"
)

var (
	// ErrNoRelease is a decision on an id that names no release.
	ErrNoRelease = errors.New("there is no such release")
	// ErrReleaseNotHeld is a decision on a release that is not held.
	ErrReleaseNotHeld = errors.New("the release is not held")
)

// ReleaseDecided is a decision's answer: the release, the state it is now
// in and, once settled, how.
type ReleaseDecided struct {
	ReleaseID int64  `json:"release_id"`
	State     string `json:"state"`
	Outcome   string `json:"outcome,omitempty"`
}

// ApproveRelease is the user's yes on a held release: its push is queued,
// with the gate in force recorded on the row, and release_approved, from
// which the push's retry window starts anew.
func (e *Engine) ApproveRelease(ctx context.Context, release int64) (ReleaseDecided, error) {
	return e.decideRelease(ctx, release, "approve", e.approveReleaseTx)
}

// RejectRelease is the user's no on a held release: it settles with the
// outcome rejected, and release_rejected is followed by release_settled.
// Nothing is deleted.
func (e *Engine) RejectRelease(ctx context.Context, release int64) (ReleaseDecided, error) {
	return e.decideRelease(ctx, release, "reject", e.rejectReleaseTx)
}

// decideRelease runs one decision in one transaction, on a held release
// alone.
func (e *Engine) decideRelease(ctx context.Context, release int64, verb string,
	decide func(*sql.Tx, *releaseRow, time.Time) (ReleaseDecided, error)) (ReleaseDecided, error) {
	var res ReleaseDecided
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		r, err := releaseRowTx(tx, release)
		switch {
		case err != nil:
			return err
		case r == nil:
			return &releaseRefusal{text: fmt.Sprintf("there is no release %d", release), kind: ErrNoRelease}
		case r.state != releaseStateHeld:
			return &releaseRefusal{text: fmt.Sprintf("release %d is not held: it is %s; only a held release is approved or rejected", release, r.state), kind: ErrReleaseNotHeld}
		}
		res, err = decide(tx, r, e.cfg.Now())
		return err
	})
	switch {
	case errors.Is(err, ErrNoRelease), errors.Is(err, ErrReleaseNotHeld):
		return ReleaseDecided{}, err
	case err != nil:
		return ReleaseDecided{}, fmt.Errorf("%s release %d: %w", verb, release, err)
	}
	return res, nil
}

func (e *Engine) approveReleaseTx(tx *sql.Tx, r *releaseRow, now time.Time) (ReleaseDecided, error) {
	s, err := projectApprovalTx(tx, r.project)
	if err != nil {
		return ReleaseDecided{}, err
	}
	if _, err := tx.Exec("UPDATE releases SET approved_gate = ? WHERE id = ?", s.GateRelease, r.id); err != nil {
		return ReleaseDecided{}, fmt.Errorf("record the approval: %w", err)
	}
	if err := releaseEventTx(tx, evReleaseApproved, r, now); err != nil {
		return ReleaseDecided{}, err
	}
	return ReleaseDecided{ReleaseID: r.id, State: releaseStatePushing}, e.startReleasePushTx(tx, r, now)
}

func (e *Engine) rejectReleaseTx(tx *sql.Tx, r *releaseRow, now time.Time) (ReleaseDecided, error) {
	if err := releaseEventTx(tx, evReleaseRejected, r, now); err != nil {
		return ReleaseDecided{}, err
	}
	return ReleaseDecided{ReleaseID: r.id, State: releaseStateSettled, Outcome: releaseOutcomeRejected},
		e.settleReleaseTx(tx, r.id, releaseSettlement{outcome: releaseOutcomeRejected, reason: "rejected by the user"}, now)
}

// releaseEventTx records one of the user's decisions.
func releaseEventTx(tx *sql.Tx, kind string, r *releaseRow, now time.Time) error {
	_, err := appendEventTx(tx, kind, r.project, 0, 0, eventPayload{Caller: releaseByUser, Release: r.id, SHA: r.sha}, now)
	return err
}
