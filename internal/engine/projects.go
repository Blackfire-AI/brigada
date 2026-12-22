package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// ForemanSetting is a project's foreman harness and model (§4.1, §11):
// the user's choice of which CLI runs the foreman and which model it
// runs on. The harness must resume headless — a foreman turn wakes and
// continues the project's session without a terminal (§4.2).
type ForemanSetting struct {
	ProjectID int64  `json:"project_id"`
	RepoURL   string `json:"repo_url"`
	Harness   string `json:"harness"`
	Model     string `json:"model"`
	// Effort is the foreman's reasoning-effort level; empty when unset.
	Effort string `json:"effort,omitempty"`
	// Unserved is set on the answer to a choice when no registered runner
	// agent offers the foreman class for the chosen harness/model pair: the
	// foreman's turns will wait until one does. It says nothing of a
	// registered agent that is only busy, cooling or broken.
	Unserved bool `json:"unserved,omitempty"`
	// MovedTurns is set on the answer to a choice that switched the pair:
	// the queued foreman turns it carried to the new pair, in job id order.
	MovedTurns []int64 `json:"moved_turns,omitempty"`
}

// ErrInvalidForeman marks a refusal the caller caused: a foreman setting
// the engine will not take, whatever its reason — an empty field, a
// harness that cannot resume headless. The API turns it into the
// caller's 400; every other SetProjectForeman error is the engine's own
// and surfaces as an internal failure.
var ErrInvalidForeman = errors.New("invalid foreman setting")

// setupDefaultBranch is the default branch a project born by setup
// takes: the foreman choice has no base ref to derive one from (§4.1),
// so it takes the conventional 'main', where the debug task submit
// reads the branch off the base ref.
const setupDefaultBranch = "main"

// SetProjectForeman records the user's choice of the foreman's harness
// and model for the repo (§4.1). The harness must come from the
// resume-capable set — a foreman turn wakes headless — and neither the
// harness nor the model may be empty. The project is found by URL or
// created, born by setup with setupDefaultBranch. The setting lands
// with its event in one transaction, so the log never names a choice
// the row does not hold.
func (e *Engine) SetProjectForeman(ctx context.Context, repoURL, harness, model string) (ForemanSetting, error) {
	return e.SetProjectForemanEffort(ctx, repoURL, harness, model, "")
}

// SetProjectForemanEffort is SetProjectForeman with the foreman's
// reasoning-effort level, validated against the harness's accepted set;
// empty leaves the CLI's own default. An effort change on the same harness
// keeps the session (only a harness change drops it). A change of harness
// or model ends a limit, a prompt too big, a stall and an outage; a change
// of effort ends none of them.
func (e *Engine) SetProjectForemanEffort(ctx context.Context, repoURL, harness, model, effort string) (ForemanSetting, error) {
	if repoURL == "" {
		return ForemanSetting{}, fmt.Errorf("%w: repo URL is required (product §5 rule 4: repos are addressed by URL)", ErrInvalidForeman)
	}
	if harness == "" {
		return ForemanSetting{}, fmt.Errorf("%w: foreman harness is required: the CLI the foreman runs on (§4.1)", ErrInvalidForeman)
	}
	if model == "" {
		return ForemanSetting{}, fmt.Errorf("%w: foreman model is required: the model the foreman runs on (§4.1)", ErrInvalidForeman)
	}
	if !adapter.ResumeCapable(harness) {
		return ForemanSetting{}, fmt.Errorf("%w: harness %q cannot resume headless, which the foreman needs to wake on its session (§4.1); choose a resume-capable harness: %s",
			ErrInvalidForeman, harness, strings.Join(resumeCapableHarnesses(), ", "))
	}

	if err := adapter.ValidateEffort(harness, effort); err != nil {
		return ForemanSetting{}, fmt.Errorf("%w: %v", ErrInvalidForeman, err)
	}

	branch, err := createBranch(ctx, ErrInvalidForeman)
	if err != nil {
		return ForemanSetting{}, err
	}
	shown := RedactRepoURL(repoURL)
	canon, err := Canonicalize(repoURL)
	if err != nil {
		return ForemanSetting{}, fmt.Errorf("%w: %v", ErrInvalidForeman, err)
	}
	setting := ForemanSetting{RepoURL: canon, Harness: harness, Model: model, Effort: effort}
	err = e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		var project int64
		var oldHarness, oldModel string
		var moves []foremanTurnMove
		cleared, switched := false, false
		err := lookupProjectTx(tx, repoURL, "id, foreman_harness, foreman_model", &project, &oldHarness, &oldModel)
		switch {
		case err == nil:
			// An effort change alone is no switch: the session and whatever
			// holds or stopped the foreman stay, and only the next turn
			// runs at the new level.
			var stopped bool
			if harness != oldHarness || model != oldModel {
				// Read before the attempts are reset and before the event
				// below cuts the outage streak.
				stopped, err = foremanStoppedTx(tx, project)
				if err != nil {
					return err
				}
				moves, err = queuedForemanTurnMovesTx(tx, project)
				if err != nil {
					return err
				}
			}
			if _, err := tx.Exec("UPDATE projects SET archived_at = NULL, foreman_harness = ?, foreman_model = ?, foreman_effort = ?, updated_at = ? WHERE id = ?",
				harness, model, effort, fmtTime(now), project); err != nil {
				return fmt.Errorf("set the foreman of the project of %s: %w", shown, err)
			}
			if harness != oldHarness || model != oldModel {
				// The user chose to switch (§4.4): the limit was the old
				// foreman's, so the new one starts unlimited.
				res, err := tx.Exec("UPDATE projects SET foreman_limited = NULL WHERE id = ? AND foreman_limited IS NOT NULL", project)
				if err != nil {
					return fmt.Errorf("clear the foreman limit of the project of %s: %w", shown, err)
				}
				n, _ := res.RowsAffected()
				// A prompt too big for the old pair may fit the new one:
				// that hold ends with the event below.
				held, err := foremanPromptHoldsTx(tx, project)
				if err != nil {
					return err
				}
				cleared, switched = n > 0 || len(held) > 0 || stopped, true
				// The failures were the old foreman's: the new one has all
				// its tries, at a running turn's events too.
				if _, err := tx.Exec("UPDATE foreman_inbox SET attempts = 0 WHERE project_id = ? AND state IN (?, ?)",
					project, inboxPending, inboxDelivered); err != nil {
					return fmt.Errorf("reset the inbox attempts of the project of %s: %w", shown, err)
				}
			}
			if harness != oldHarness {
				// A session id belongs to one harness's CLI: the new
				// foreman starts fresh, rebuilding its context from the
				// engine, and never resumes the old harness's session.
				if _, err := tx.Exec("UPDATE sessions SET harness_session_id = NULL WHERE key = ?",
					fmt.Sprintf("foreman:%d", project)); err != nil {
					return fmt.Errorf("drop the old foreman session of the project of %s: %w", shown, err)
				}
				// A turn leased under the old generation must not write
				// its session back after this (foremanSessionStaleTx).
				if _, err := tx.Exec("UPDATE projects SET foreman_session_gen = foreman_session_gen + 1 WHERE id = ?", project); err != nil {
					return fmt.Errorf("bump the foreman session generation of the project of %s: %w", shown, err)
				}
			}
		case errors.Is(err, sql.ErrNoRows):
			project, err = createProjectTx(tx, repoURL, branch, harness, model, now)
			if err != nil {
				return err
			}
			if effort != "" {
				if _, err := tx.Exec("UPDATE projects SET foreman_effort = ? WHERE id = ?", effort, project); err != nil {
					return fmt.Errorf("set the foreman effort of the project of %s: %w", shown, err)
				}
			}
		default:
			return fmt.Errorf("read the project of %s: %w", shown, err)
		}
		if _, err := appendEventTx(tx, evProjectForemanSet, project, 0, 0,
			eventPayload{Harness: harness, Model: model, Effort: effort, PerformerChanged: switched}, now); err != nil {
			return err
		}
		for _, move := range moves {
			moved, err := moveForemanTurnTx(tx, move.job, move.from, foremanPair{harness: harness, model: model}, now)
			if err != nil {
				return err
			}
			if moved {
				setting.MovedTurns = append(setting.MovedTurns, move.job.ID)
			}
		}
		if harness != oldHarness && project != 0 {
			// The queued turns now open a fresh session: their prompts,
			// composed for the old one, take the digest (§4.2).
			if err := e.refreshQueuedForemanTurnsTx(tx, project, now); err != nil {
				return err
			}
		}
		if len(setting.MovedTurns) > 0 {
			// The sweep before the switch stamped the old pair. Reconcile the
			// moved turns now so their holds name and follow the new one.
			if err := e.holdNoPairTx(tx, now); err != nil {
				return err
			}
			if err := e.holdBrokenTx(tx, now); err != nil {
				return err
			}
		}
		setting.ProjectID = project
		offered, err := pairRegisteredTx(tx, harness, model)
		if err != nil {
			return err
		}
		setting.Unserved = !offered
		if cleared {
			// The events a hold or a stop kept back reach the new foreman now,
			// not at the next event.
			return e.wakeForemanTx(tx, project, now)
		}
		return nil
	})
	if err != nil {
		return ForemanSetting{}, fmt.Errorf("set the foreman of the project of %s: %w", shown, err)
	}
	return setting, nil
}

// ProjectForeman reads the foreman's harness and model back (§4.1); nil
// when the repo has no project. It sweeps first when a sweep is due
// (sweptView), so the answer is the rules' current word, not a row as it
// happens to sit, and reads a read-only snapshot.
func (e *Engine) ProjectForeman(ctx context.Context, repoURL string) (*ForemanSetting, error) {
	if repoURL == "" {
		return nil, fmt.Errorf("repo URL is required (product §5 rule 4: repos are addressed by URL)")
	}
	shown := RedactRepoURL(repoURL)
	var setting *ForemanSetting
	err := e.sweptView(ctx, func(tx *sql.Tx) error {
		var f ForemanSetting
		var project int64
		var canon string
		err := lookupProjectTx(tx, repoURL, "id, repo_url, foreman_harness, foreman_model, foreman_effort",
			&project, &canon, &f.Harness, &f.Model, &f.Effort)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the project of %s: %w", shown, err)
		}
		f.ProjectID, f.RepoURL = project, canon
		if f.Harness != "" && f.Model != "" {
			offered, err := pairRegisteredTx(tx, f.Harness, f.Model)
			if err != nil {
				return err
			}
			f.Unserved = !offered
		}
		setting = &f
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the foreman of the project of %s: %w", shown, err)
	}
	return setting, nil
}

// ProjectInfo is one line of the project list: a project's repo URL and
// foreman, how many plans are active in it and how many items wait on
// the user (§10).
type ProjectInfo struct {
	ProjectID int64  `json:"project_id"`
	RepoURL   string `json:"repo_url"`
	Harness   string `json:"harness"`
	Model     string `json:"model"`
	// DefaultBranch is the branch the project has recorded.
	DefaultBranch string `json:"default_branch"`
	ActivePlans   int    `json:"active_plans"`
	NeedsYou      int    `json:"needs_you"`
}

// Projects lists active projects, oldest first, each with
// its foreman, its active plans and its needs-you count — the count the
// status shows for that project alone.
func (e *Engine) Projects(ctx context.Context) ([]ProjectInfo, error) {
	out := []ProjectInfo{}
	err := e.sweptView(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		rows, err := tx.Query(`SELECT pr.id, pr.repo_url, pr.foreman_harness, pr.foreman_model, pr.default_branch,
				(SELECT COUNT(*) FROM plans p WHERE p.project_id = pr.id AND p.state = 'active')
			FROM projects pr WHERE pr.archived_at IS NULL ORDER BY pr.id`)
		if err != nil {
			return fmt.Errorf("list the projects: %w", err)
		}
		for rows.Next() {
			var p ProjectInfo
			if err := rows.Scan(&p.ProjectID, &p.RepoURL, &p.Harness, &p.Model, &p.DefaultBranch, &p.ActivePlans); err != nil {
				rows.Close()
				return fmt.Errorf("list the projects: %w", err)
			}
			out = append(out, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("list the projects: %w", err)
		}
		rows.Close()
		for i := range out {
			items, err := statusNeedsYouTx(tx, e.cfg.Review.Family, out[i].ProjectID, now)
			if err != nil {
				return err
			}
			// The foreman's holds are not the user's to look at (§10).
			for _, it := range items {
				if !it.ForemanHolds {
					out[i].NeedsYou++
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list the projects: %w", err)
	}
	return out, nil
}

// createProjectTx inserts one project row (§4.1, §11): the repo URL, its
// default branch and the foreman's harness and model, empty until setup
// chooses them. SubmitTask and SetProjectForeman share the insert; only
// the default branch's derivation differs — the task submit reads it off
// the base ref, setup has no ref and takes setupDefaultBranch.
func createProjectTx(tx *sql.Tx, repoURL, defaultBranch, harness, model string, now time.Time) (int64, error) {
	shown := RedactRepoURL(repoURL)
	parts, err := parseRepo(repoURL)
	if err != nil {
		return 0, fmt.Errorf("create the project of %s: %w", shown, err)
	}
	if parts.Transport == "" {
		return 0, fmt.Errorf("create the project of %s: %w: a bare host/path names an identity but no transport; give an https://, ssh:// or scp-like URL",
			shown, ErrInvalidRepoURL)
	}
	nowStr := fmtTime(now)
	res, err := tx.Exec(`INSERT INTO projects (repo_url, transport_url, default_branch, settings, foreman_harness, foreman_model, created_at, updated_at)
		VALUES (?, ?, ?, '{}', ?, ?, ?, ?)`, parts.Canon, parts.Transport, defaultBranch, harness, model, nowStr, nowStr)
	if err != nil {
		return 0, fmt.Errorf("create the project of %s: %w", shown, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("create the project of %s: last insert id: %w", shown, err)
	}
	return id, nil
}

// resumeCapableHarnesses lists the harnesses a foreman may run on, for
// the refusal that names them; sorted, so the message is deterministic.
func resumeCapableHarnesses() []string {
	names := make([]string, 0, len(adapter.ResumeCapableHarnesses))
	for name := range adapter.ResumeCapableHarnesses {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
