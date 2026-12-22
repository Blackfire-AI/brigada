package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// sizeRefusals sorts the agents a job's logical attempt excluded: the ones
// whose CLI could not be started with the prompt for its size
// (ErrorKindPromptTooBig) and the others, which ran or could have. Both stay
// excluded. For a review, a refusal for size never counts toward
// maxStageAgents: the agent gave no answer, and the next one may read its
// prompt from stdin.
type sizeRefusals struct {
	count   int      // the excluded agents refused for size
	refused []string // their names, harness/model
	others  []string // the names of the other excluded agents
	last    string   // the last refusal's error, which names the size and the limit
	judged  bool     // the review being judged is itself such a refusal
}

// sizeRefusalsTx reads the attempt's refusals for size from its jobs. An
// excluded agent never leases the attempt again, so its newest job of the
// same kind on the key up to the judged one is the job that excluded it. An
// agent a re-register has since dropped is no refusal here: its job names it
// no more, and for a review it keeps counting toward the bound.
func sizeRefusalsTx(tx *sql.Tx, job *jobRow, excluded []int64) (sizeRefusals, error) {
	var s sizeRefusals
	for _, agent := range excluded {
		var harness, model, kind, result string
		err := tx.QueryRow(`SELECT a.harness, a.model, COALESCE(j.error_kind, ''), COALESCE(j.result, '')
			FROM jobs j JOIN agents a ON a.id = j.agent_id
			WHERE j.key = ? AND j.kind = ? AND j.agent_id = ? AND j.id <= ?
			ORDER BY j.id DESC LIMIT 1`, job.Key, string(job.Kind), agent, job.ID).Scan(&harness, &model, &kind, &result)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return sizeRefusals{}, fmt.Errorf("read the job on agent %d: %w", agent, err)
		}
		// Two runners may offer the same pair: one name says it.
		name := harness + "/" + model
		if kind != ErrorKindPromptTooBig {
			if !slices.Contains(s.others, name) {
				s.others = append(s.others, name)
			}
			continue
		}
		s.count++
		if !slices.Contains(s.refused, name) {
			s.refused = append(s.refused, name)
		}
		var stored struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(result), &stored)
		s.last = stored.Error
		if agent == job.AgentID {
			s.judged = true
		}
	}
	return s, nil
}

// text words the refusals for the foreman: the agents, and the last
// refusal's own words with the size and the limit. Empty without one.
func (s sizeRefusals) text() string {
	if s.count == 0 {
		return ""
	}
	return "the prompt was refused for its size on " + cutRune(strings.Join(s.refused, ", "), 180) +
		"; the last refusal: " + oneLine(s.last, 300)
}

// reviewFailureCharged reports whether a review with no usable verdict is
// the reviewer's own failure, which recordReviewFailureTx charges. A
// reviewer that could not run at all is not charged, nor is one whose
// CLI could not be started with the prompt for its size: neither says
// anything about how the agent reviews.
func reviewFailureCharged(c Completion) bool {
	return !reviewerUnavailable(c) && (c.Error == "" || c.ErrorKind != ErrorKindPromptTooBig)
}
