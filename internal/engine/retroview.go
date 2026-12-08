package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// The retro view (§14.5), what `brigada retro` reads: a project's offers
// with how each ended, and one retro whole. It reads the store and
// starts no job.

// ErrNoRetro says the task named is no retro of the caller's.
var ErrNoRetro = errors.New("no such retro")

// How an offer ended (§14.5): the values of RetroViewOffer.Outcome.
const (
	RetroOfferOpen     = "open"
	RetroOfferBound    = "bound"
	RetroOfferLapsed   = "lapsed"
	RetroOfferDeclined = "declined"
)

// RetroList is one project's offers, newest first (§14.5).
type RetroList struct {
	ProjectID int64            `json:"project_id"`
	RepoURL   string           `json:"repo_url"`
	Offers    []RetroViewOffer `json:"offers"`
}

// RetroViewOffer is one offer: when it was made, its tasks with their
// flags in the order they settled, and how it ended. A declined offer
// carries its reason; a bound one its retro task with that task's state
// and, once the retro was applied, the commit and the texts it changed.
type RetroViewOffer struct {
	OfferedAt  string                 `json:"offered_at"`
	Tasks      []StatusRetroOfferTask `json:"tasks"`
	Outcome    string                 `json:"outcome"`
	LapsedAt   string                 `json:"lapsed_at,omitempty"`
	DeclinedAt string                 `json:"declined_at,omitempty"`
	Reason     string                 `json:"reason,omitempty"`
	RetroTask  int64                  `json:"retro_task,omitempty"`
	TaskState  string                 `json:"task_state,omitempty"`
	Applied    *RetroViewApplied      `json:"applied,omitempty"`
	Outside    *RetroViewOutside      `json:"outside,omitempty"`
}

// RetroViewOutside is the outside findings that stand for a retro
// (§14.2): the entries the engine kept, how many it dropped, and whether
// no reviewer read them.
type RetroViewOutside struct {
	Findings    []prompt.RetroOutside `json:"findings"`
	Dropped     int64                 `json:"dropped,omitempty"`
	NotReviewed bool                  `json:"not_reviewed,omitempty"`
}

// RetroViewApplied is a retro's application: its commit and, per text it
// changed, the text's state and comparison.
type RetroViewApplied struct {
	Commit string          `json:"commit"`
	Texts  []RetroViewText `json:"texts"`
}

// RetroViewText is one text a retro changed (§14.5), as the effect lines
// compare it.
type RetroViewText struct {
	Text      string        `json:"text"`
	State     string        `json:"state"`
	With      RetroViewSide `json:"with"`
	Before    RetroViewSide `json:"before"`
	Uncertain bool          `json:"uncertain,omitempty"`
}

// RetroViewSide is one side of the comparison with its too few to
// compare mark. A side that can hold no task (None) is not marked.
type RetroViewSide struct {
	prompt.RetroWindow
	TooFewToCompare bool `json:"too_few"`
}

// RetroDetail is one retro whole (§14.5): its offer's tasks with their
// flags, its spec, its commit message — which names the tasks behind
// each rule and the tasks an existing rule already covered — the
// reviewer's findings, the outside findings that stand, and each changed
// text's state and comparison.
// Commit is the landed commit, empty before the landing; Applied is nil
// until the texts were stored.
type RetroDetail struct {
	ProjectID     int64                  `json:"project_id"`
	TaskID        int64                  `json:"task_id"`
	Title         string                 `json:"title"`
	TaskState     string                 `json:"task_state"`
	OfferedAt     string                 `json:"offered_at,omitempty"`
	Tasks         []StatusRetroOfferTask `json:"tasks"`
	Spec          string                 `json:"spec"`
	Commit        string                 `json:"commit,omitempty"`
	CommitMessage string                 `json:"commit_message,omitempty"`
	Reviews       []RetroViewReview      `json:"reviews"`
	Applied       *RetroViewApplied      `json:"applied,omitempty"`
	Outside       *RetroViewOutside      `json:"outside,omitempty"`
}

// RetroViewReview is one finished review of a retro: its verdict and
// findings.
type RetroViewReview struct {
	JobID    int64  `json:"job_id"`
	Verdict  string `json:"verdict"`
	Findings string `json:"findings"`
}

// Retros lists the offers of one project (§14.5): the one project is
// the id given, else the one repoURL names, else the engine's only one.
// ErrNoProject when none matches.
func (e *Engine) Retros(ctx context.Context, project int64, repoURL string) (RetroList, error) {
	out := RetroList{Offers: []RetroViewOffer{}}
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var err error
		if project == 0 {
			if project, err = askProjectTx(tx, repoURL); err != nil {
				return err
			}
		}
		out.ProjectID = project
		if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", project).Scan(&out.RepoURL); err != nil {
			return fmt.Errorf("read the repo of project %d: %w", project, err)
		}
		out.Offers, err = retroViewOffersTx(tx, project)
		return err
	})
	if err != nil {
		return RetroList{}, fmt.Errorf("read the retros: %w", err)
	}
	return out, nil
}

// retroViewOffersTx reads the project's offers, newest first.
func retroViewOffersTx(tx *sql.Tx, project int64) ([]RetroViewOffer, error) {
	rows, err := tx.Query(`SELECT tasks, offered_at, COALESCE(retro_task_id, 0), COALESCE(lapsed_at, ''),
			COALESCE(declined_at, ''), COALESCE(decline_reason, '')
		FROM retro_offers WHERE project_id = ? ORDER BY id DESC`, project)
	if err != nil {
		return nil, fmt.Errorf("list the retro offers of project %d: %w", project, err)
	}
	var out []RetroViewOffer
	var raws []string
	for rows.Next() {
		var o RetroViewOffer
		var raw string
		if err := rows.Scan(&raw, &o.OfferedAt, &o.RetroTask, &o.LapsedAt, &o.DeclinedAt, &o.Reason); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read a retro offer of project %d: %w", project, err)
		}
		out, raws = append(out, o), append(raws, raw)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list the retro offers of project %d: %w", project, err)
	}
	for i := range out {
		o := &out[i]
		if o.Tasks, err = retroViewTasksTx(tx, raws[i]); err != nil {
			return nil, err
		}
		switch {
		case o.RetroTask != 0:
			o.Outcome = RetroOfferBound
			err := tx.QueryRow("SELECT state FROM tasks WHERE id = ?", o.RetroTask).Scan(&o.TaskState)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("read retro task %d: %w", o.RetroTask, err)
			}
			if o.Applied, err = retroViewAppliedTx(tx, project, o.RetroTask); err != nil {
				return nil, err
			}
			if o.Outside, err = retroViewOutsideTx(tx, o.RetroTask); err != nil {
				return nil, err
			}
		case o.LapsedAt != "":
			o.Outcome = RetroOfferLapsed
		case o.DeclinedAt != "":
			o.Outcome = RetroOfferDeclined
		default:
			o.Outcome = RetroOfferOpen
		}
	}
	if out == nil {
		out = []RetroViewOffer{}
	}
	return out, nil
}

// retroViewTasksTx reads an offer's tasks as retro_offers.tasks keeps
// them, each with its title and skills.
func retroViewTasksTx(tx *sql.Tx, raw string) ([]StatusRetroOfferTask, error) {
	var offered []retroOfferTask
	_ = json.Unmarshal([]byte(raw), &offered)
	out := make([]StatusRetroOfferTask, 0, len(offered))
	for _, t := range offered {
		v := StatusRetroOfferTask{ID: t.TaskID, Flags: t.Flags}
		var skills string
		err := tx.QueryRow(`SELECT title, COALESCE(skills, '') FROM tasks WHERE id = ?`, t.TaskID).Scan(&v.Title, &skills)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read offered task %d: %w", t.TaskID, err)
		}
		v.Skills = taskSkillNames(skills)
		out = append(out, v)
	}
	return out, nil
}

// retroViewOutsideTx is the outside findings that stand for a retro
// (§14.2); nil when none were recorded or they were withdrawn.
func retroViewOutsideTx(tx *sql.Tx, retroTask int64) (*RetroViewOutside, error) {
	p, _, ok, err := standingRetroOutsideTx(tx, retroTask)
	if err != nil || !ok || p.Withdrawn {
		return nil, err
	}
	findings := p.Outside
	if findings == nil {
		findings = []prompt.RetroOutside{}
	}
	return &RetroViewOutside{Findings: findings, Dropped: p.Count, NotReviewed: p.NotReviewed}, nil
}

// retroViewAppliedTx is a retro's application with its comparison
// (retroEffectTx); nil for a retro that was not applied.
func retroViewAppliedTx(tx *sql.Tx, project, retroTask int64) (*RetroViewApplied, error) {
	effect, ok, err := retroEffectTx(tx, project, retroTask)
	if err != nil || !ok {
		return nil, err
	}
	out := &RetroViewApplied{Commit: effect.Commit, Texts: []RetroViewText{}}
	side := func(w prompt.RetroWindow) RetroViewSide {
		return RetroViewSide{RetroWindow: w, TooFewToCompare: !w.None && w.TooFew()}
	}
	for _, t := range effect.Texts {
		out.Texts = append(out.Texts, RetroViewText{Text: t.Text, State: t.State, With: side(t.With), Before: side(t.Before), Uncertain: t.Uncertain})
	}
	return out, nil
}

// Retro reads one retro whole (§14.5). project, when not 0, walls the
// read into that project: another project's retro reads as ErrNoRetro,
// as a task that is no retro does.
func (e *Engine) Retro(ctx context.Context, project, task int64) (RetroDetail, error) {
	out := RetroDetail{TaskID: task, Tasks: []StatusRetroOfferTask{}, Reviews: []RetroViewReview{}}
	err := e.store.View(ctx, func(tx *sql.Tx) error {
		var retro bool
		err := tx.QueryRow(`SELECT p.project_id, t.retro, t.title, t.state, t.spec
			FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, task).
			Scan(&out.ProjectID, &retro, &out.Title, &out.TaskState, &out.Spec)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (!retro || project != 0 && out.ProjectID != project) {
			return fmt.Errorf("%w: task %d is not a retro task", ErrNoRetro, task)
		}
		if err != nil {
			return fmt.Errorf("read retro task %d: %w", task, err)
		}
		// A retro restored from a plan file alone has no offer (§14.1).
		var raw string
		err = tx.QueryRow(`SELECT tasks, offered_at FROM retro_offers WHERE retro_task_id = ?`, task).Scan(&raw, &out.OfferedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("read the retro offer of task %d: %w", task, err)
		default:
			if out.Tasks, err = retroViewTasksTx(tx, raw); err != nil {
				return err
			}
		}
		var author string
		err = tx.QueryRow(`SELECT COALESCE(result, '') FROM jobs
			WHERE task_id = ? AND kind IN ('work', 'fix') AND status = ? ORDER BY id DESC LIMIT 1`, task, statusDone).Scan(&author)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read the last author job of task %d: %w", task, err)
		}
		if wr, ok := parseWorkerResult(jobResultText(author)); ok {
			out.CommitMessage = wr.CommitMessage
		}
		if out.Reviews, err = retroViewReviewsTx(tx, task); err != nil {
			return err
		}
		if out.Outside, err = retroViewOutsideTx(tx, task); err != nil {
			return err
		}
		if out.Applied, err = retroViewAppliedTx(tx, out.ProjectID, task); err != nil {
			return err
		}
		if out.Applied != nil {
			out.Commit = out.Applied.Commit
			return nil
		}
		err = tx.QueryRow(`SELECT commit_sha FROM landings WHERE task_id = ?`, task).Scan(&out.Commit)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read the landing of task %d: %w", task, err)
		}
		return nil
	})
	if err != nil {
		return RetroDetail{}, fmt.Errorf("read the retro: %w", err)
	}
	return out, nil
}

// retroViewReviewsTx reads the verdicts and findings of a retro's
// finished reviews, oldest first.
func retroViewReviewsTx(tx *sql.Tx, task int64) ([]RetroViewReview, error) {
	rows, err := tx.Query(`SELECT id, COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND kind = 'review' AND status = ? ORDER BY id`, task, statusDone)
	if err != nil {
		return nil, fmt.Errorf("read the reviews of task %d: %w", task, err)
	}
	defer rows.Close()
	out := []RetroViewReview{}
	for rows.Next() {
		var id int64
		var result string
		if err := rows.Scan(&id, &result); err != nil {
			return nil, fmt.Errorf("read a review of task %d: %w", task, err)
		}
		var v verdictBlock
		if json.Unmarshal([]byte(jobResultText(result)), &v) == nil && v.Verdict != "" {
			out = append(out, RetroViewReview{JobID: id, Verdict: v.Verdict, Findings: v.Findings})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the reviews of task %d: %w", task, err)
	}
	return out, nil
}
