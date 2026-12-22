package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	missingDefaultBranchLead = `the project's default branch "`
	missingDefaultBranchSep  = `" is not on `
	missingDefaultBranchTail = `: run ` + "`brigada init`" + ` in the repository to correct it`
)

// MissingDefaultBranchError is the one report of a checkout, landing or
// sync whose remote answered cleanly that it holds no refs/heads/<Branch>:
// the project's recorded default branch is missing.
type MissingDefaultBranchError struct {
	RepoURL string
	Branch  string
}

func (e *MissingDefaultBranchError) Error() string {
	return fmt.Sprintf("%s%s%s%s%s", missingDefaultBranchLead, e.Branch, missingDefaultBranchSep, RedactRepoURL(e.RepoURL), missingDefaultBranchTail)
}

// IsMissingDefaultBranchError reports whether err is, or wraps, a
// MissingDefaultBranchError.
func IsMissingDefaultBranchError(err error) bool {
	var m *MissingDefaultBranchError
	return errors.As(err, &m)
}

// MissingDefaultBranchName reads the branch a missing-default-branch
// error names, after whatever context its caller prefixed; ok is false
// for any other error text, including git's own words.
func MissingDefaultBranchName(msg string) (branch string, ok bool) {
	i := strings.Index(msg, missingDefaultBranchLead)
	if i < 0 || !strings.HasSuffix(msg, missingDefaultBranchTail) {
		return "", false
	}
	rest := msg[i+len(missingDefaultBranchLead):]
	j := strings.Index(rest, missingDefaultBranchSep)
	if j < 0 {
		return "", false
	}
	return rest[:j], true
}

// ErrInvalidDefaultBranch marks a correction the caller got wrong: no
// repo URL, no old branch, or a new branch name git would refuse. The
// API turns it into a 400.
var ErrInvalidDefaultBranch = errors.New("invalid default branch correction")

// DefaultBranchCorrection answers CorrectDefaultBranch: Corrected says
// whether this call changed the record, and DefaultBranch is the branch
// recorded now, the new one after a correction.
type DefaultBranchCorrection struct {
	RepoURL       string `json:"repo_url"`
	Corrected     bool   `json:"corrected"`
	DefaultBranch string `json:"default_branch"`
}

// CorrectDefaultBranch replaces a project's recorded default branch, for
// a record the remote does not bear out (§7.1). It acts only while
// oldBranch is the recorded one, so of two corrections at once the second
// changes nothing, writes no event and reads the branch the first
// recorded; a correction to the recorded branch itself changes nothing
// either. The engine asks no remote: the caller did. The record, the
// project's tasks, its sync and the one history event naming caller move
// in one transaction, and nobody is woken.
func (e *Engine) CorrectDefaultBranch(ctx context.Context, repoURL, oldBranch, newBranch, caller string) (DefaultBranchCorrection, error) {
	if repoURL == "" {
		return DefaultBranchCorrection{}, fmt.Errorf("%w: repo URL is required", ErrInvalidDefaultBranch)
	}
	if oldBranch == "" {
		return DefaultBranchCorrection{}, fmt.Errorf("%w: the old branch is required: the one recorded now", ErrInvalidDefaultBranch)
	}
	if !validBranchName(newBranch) {
		return DefaultBranchCorrection{}, fmt.Errorf("%w: new branch %q is not a branch name git takes", ErrInvalidDefaultBranch, newBranch)
	}
	var res DefaultBranchCorrection
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		var project int64
		var recorded string
		res = DefaultBranchCorrection{}
		err := lookupProjectTx(tx, repoURL, "id, repo_url, default_branch", &project, &res.RepoURL, &recorded)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: no project for repo %s", ErrNoProject, RedactRepoURL(repoURL))
		}
		if err != nil {
			return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
		}
		res.RepoURL = RedactRepoURL(res.RepoURL)
		if err := activeProjectTx(tx, project); err != nil {
			return err
		}
		res.DefaultBranch = recorded
		if recorded != oldBranch || recorded == newBranch {
			return nil
		}
		if err := e.correctDefaultBranchTx(tx, project, oldBranch, newBranch, caller, now); err != nil {
			return fmt.Errorf("correct the default branch of %s: %w", res.RepoURL, err)
		}
		res.Corrected, res.DefaultBranch = true, newBranch
		return nil
	})
	if err != nil {
		return DefaultBranchCorrection{}, err
	}
	return res, nil
}

// correctDefaultBranchTx applies a correction whose old branch is the
// recorded one. Every task with no landing record that is based on the
// old branch moves to the new one, whatever its state; a grant reads the
// base at its lease, so queued work, a queued landing and every member of
// a queued batch follow. A landed task keeps the base it landed from.
func (e *Engine) correctDefaultBranchTx(tx *sql.Tx, project int64, oldBranch, newBranch, caller string, now time.Time) error {
	// Before the record moves: the sync in force is the old branch's.
	if err := e.dropSyncForCorrectionTx(tx, project, now); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE projects SET default_branch = ?, updated_at = ? WHERE id = ?",
		newBranch, fmtTime(now), project); err != nil {
		return fmt.Errorf("record the default branch: %w", err)
	}
	if _, err := tx.Exec(`UPDATE tasks SET base_ref = ?, updated_at = ?
		WHERE base_ref = ? AND plan_id IN (SELECT id FROM plans WHERE project_id = ?)
			AND NOT EXISTS (SELECT 1 FROM landings l WHERE l.task_id = tasks.id)`,
		newBranch, fmtTime(now), oldBranch, project); err != nil {
		return fmt.Errorf("move the tasks based on %s: %w", oldBranch, err)
	}
	if err := e.maybeQueueSyncTx(tx, project, now); err != nil {
		return err
	}
	_, err := appendEventTx(tx, evDefaultBranchCorrected, project, 0, 0,
		eventPayload{FromBranch: oldBranch, Branch: newBranch, Caller: caller}, now)
	return err
}
