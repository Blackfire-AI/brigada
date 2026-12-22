package engine

import (
	"database/sql"
	"fmt"
	"time"
)

// agentAvailability is the candidate set the queue holds read. agents is
// the structural lookup, available its agents whose runners are present.
// For a job of a task, a review or a plan review the two are always equal.
type agentAvailability struct {
	agents    []agentCand
	available []agentCand

	awayBefore string
	sightings  map[int64]string
	tiedRunner int64
}

// agentAvailabilityTx is the one availability rule of the three queue
// holds. A foreman's turn counts only agents whose runner was seen inside
// half the queue limit, capped at the runner-stale window. A tied turn
// counts only its tied runner's agents. A cooling agent of an absent runner
// is unavailable too. Other job kinds keep their existing candidate rule.
func (e *Engine) agentAvailabilityTx(tx *sql.Tx, j *jobRow, runner int64, now time.Time, unavailable bool) (agentAvailability, error) {
	agents, _, err := qualifyingAgentsTx(tx, &e.cfg, nil, runner, j, kindClass(j.Kind), fmtTime(now), unavailable)
	av := agentAvailability{agents: agents, available: agents}
	if err != nil || j.Kind != KindForeman {
		return av, err
	}
	runner, _, tied, err := sessionTieTx(tx, j)
	if err != nil {
		return agentAvailability{}, err
	}
	if tied {
		av.tiedRunner = runner
		av.agents = nil
		av.available = nil
		for _, a := range agents {
			if a.runner == runner {
				av.agents = append(av.agents, a)
				av.available = append(av.available, a)
			}
		}
		agents = av.agents
	}
	if len(agents) == 0 {
		return av, nil
	}

	awayAfter := e.cfg.RunnerStale
	if e.cfg.QueueTTL > 0 && e.cfg.QueueTTL/2 < awayAfter {
		awayAfter = e.cfg.QueueTTL / 2
	}
	seen := map[int64]string{}
	rows, err := tx.Query(`SELECT r.id, COALESCE(r.last_seen_at, '') FROM runners r
		WHERE r.id IN (SELECT DISTINCT runner_id FROM agents)`)
	if err != nil {
		return agentAvailability{}, fmt.Errorf("list runner sightings: %w", err)
	}
	for rows.Next() {
		var id int64
		var at string
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return agentAvailability{}, fmt.Errorf("list runner sightings: %w", err)
		}
		seen[id] = at
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return agentAvailability{}, fmt.Errorf("list runner sightings: %w", err)
	}
	rows.Close()

	av.awayBefore = fmtTime(now.Add(-awayAfter))
	av.sightings = seen
	av.available = nil
	for _, a := range agents {
		at := seen[a.runner]
		if at != "" && at <= av.awayBefore {
			continue
		}
		av.available = append(av.available, a)
	}
	return av, nil
}

// lastSeenAway is the named held agent's own runner sighting, only when
// that runner is away. Another candidate's absence must not put an away
// clause on an agent whose runner is present.
func (av agentAvailability) lastSeenAway(agentKey string) (string, bool) {
	for _, a := range av.agents {
		if fmt.Sprint(a.id) != agentKey {
			continue
		}
		at := av.sightings[a.runner]
		return at, at != "" && at <= av.awayBefore
	}
	return "", false
}
