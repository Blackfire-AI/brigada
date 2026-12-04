package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
)

// retroMinTasksTx reads the project's retro_min_tasks (§6.3, §14.1): the
// count of flagged tasks no retro has taken at which a closing plan makes
// the foreman a retro offer. Unset, 0 and any negative value are off and
// read as 0, so a caller counts nothing and offers nothing when it gets 0.
func retroMinTasksTx(tx *sql.Tx, project int64) (int, error) {
	var raw string
	if err := tx.QueryRow("SELECT settings FROM projects WHERE id = ?", project).Scan(&raw); err != nil {
		return 0, fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	var s struct {
		Min *int `json:"retro_min_tasks"`
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return 0, fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
	}
	if s.Min == nil || *s.Min < 1 {
		return 0, nil
	}
	return *s.Min, nil
}
