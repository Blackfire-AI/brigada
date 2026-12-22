package engine

import (
	"database/sql"
	"regexp"
	"strings"
	"testing"
)

// TestStatusEventReadsUseTheKindIndex pins the status reads that look
// for one kind of event to the events index on kind and project
// (migration 0122): each probes it, and none scans the log, which a
// status call would otherwise do once per role or project.
func TestStatusEventReadsUseTheKindIndex(t *testing.T) {
	e := newEnv(t)
	scan := regexp.MustCompile(`^SCAN e\d?\b`)
	for name, q := range map[string]struct {
		query string
		args  int
	}{
		"prompt hold": {foremanPromptHoldQuery, 5},
	} {
		args := make([]any, q.args)
		for i := range args {
			args[i] = 0
		}
		var plan []string
		err := e.eng.store.View(e.ctx, func(tx *sql.Tx) error {
			rows, err := tx.Query("EXPLAIN QUERY PLAN "+q.query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					return err
				}
				plan = append(plan, detail)
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatalf("%s: explain: %v", name, err)
		}
		joined := strings.Join(plan, "\n")
		for _, step := range plan {
			if scan.MatchString(step) {
				t.Errorf("%s scans the events log:\n%s", name, joined)
			}
		}
		if !strings.Contains(joined, "idx_events_kind_project") {
			t.Errorf("%s does not use the events kind index:\n%s", name, joined)
		}
	}
}
