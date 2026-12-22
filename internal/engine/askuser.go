package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// AskUser records a foreman question separately from user-originated messages.
// The harness presents it in chat; answering never follows from tool output.
// plan is the plan the question is about, 0 for none; one that is not the
// project's is ErrNoPlan and records nothing.
func (e *Engine) AskUser(ctx context.Context, project int64, text string, plan int64) (int64, error) {
	if strings.TrimSpace(text) == "" || len(text) > UserMessageLimit {
		return 0, fmt.Errorf("%w: a question must contain 1..%d bytes", ErrInvalidMessage, UserMessageLimit)
	}
	var id int64
	err := e.store.Update(ctx, func(tx *sql.Tx) error {
		now := e.cfg.Now()
		if _, err := e.sweepTx(tx, now); err != nil {
			return err
		}
		if err := activeProjectTx(tx, project); err != nil {
			return err
		}
		if plan != 0 {
			var found int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM plans WHERE id = ? AND project_id = ?`, plan, project).Scan(&found); err != nil {
				return fmt.Errorf("read plan %d: %w", plan, err)
			}
			if found == 0 {
				return fmt.Errorf("%w: %d", ErrNoPlan, plan)
			}
		}
		result, err := tx.Exec(`INSERT INTO questions (project_id,question,created_at) VALUES (?,?,?)`, project, text, fmtTime(now))
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
		event, err := appendEventTx(tx, "foreman_question", project, 0, 0, eventPayload{Question: text, QuestionID: id}, now)
		if err != nil {
			return err
		}
		if err := appendMessageTx(tx, project, event, "foreman_question", "foreman", text, now); err != nil {
			return err
		}
		return nil
	})
	return id, err
}
