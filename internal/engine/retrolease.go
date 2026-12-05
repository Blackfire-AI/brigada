package engine

import (
	"database/sql"
	"fmt"
	"path"
	"time"
)

// A retro's runner work (§14.3): the listed files its work and fix grants
// and its land-grant entry carry, and the lease rule that hands its jobs
// only to a runner advertising CapabilityRetro.

// layerNoRetro is the hold layer of a retro's job while no registered
// runner advertises CapabilityRetro (§14.3, §10). Like layerNoPair it is
// no cap layer, but it holds like one: cap_held_at keeps the queue TTL
// from failing the job, and the status lists it as held with that reason.
const layerNoRetro = "no_retro"

// retroSkillFile is the file of a skill under skills_dir a retro may
// edit, matched as a pattern so a new skill's file is listed (§14.3).
const retroSkillFile = "*/SKILL.md"

// jobNeedsRetroTx reports whether a job leases only to a runner that
// advertises CapabilityRetro (§14.3): a work, fix, review or land job of
// a retro task, and a batch land job any of whose members is a retro.
func jobNeedsRetroTx(tx *sql.Tx, j *jobRow) (bool, error) {
	switch j.Kind {
	case KindWork, KindFix, KindReview, KindLand:
	default:
		return false, nil
	}
	if retro, err := retroTaskTx(tx, j.TaskID); err != nil || retro {
		return retro, err
	}
	if j.Kind != KindLand || !isLandBatchKey(j.Key) {
		return false, nil
	}
	var member bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM tasks WHERE land_batch_job = ? AND retro = 1)", j.ID).Scan(&member); err != nil {
		return false, fmt.Errorf("read the retro members of land job %d: %w", j.ID, err)
	}
	return member, nil
}

// retroRunnerRegisteredTx reports whether any registered runner
// advertises CapabilityRetro.
func retroRunnerRegisteredTx(tx *sql.Tx) (bool, error) {
	rows, err := tx.Query("SELECT capabilities FROM runners")
	if err != nil {
		return false, fmt.Errorf("list the runners' capabilities: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, fmt.Errorf("list the runners' capabilities: %w", err)
		}
		if capabilityListed(raw, CapabilityRetro) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// retroFilesTx names the files a retro task may change (§14.3), nil for a
// task that is no retro: the role files of the project's stored
// instructions map, in role order, less a role under a local override and
// a role no import recorded a file for, then the pattern
// <skills_dir>/*/SKILL.md over the skills directory the task recorded.
// The engine names them, never the worker or the foreman. A role file
// holds the project's rules alone on base: default (§5.9); the base is
// the binary's and never a file, so no listed path names it, and the
// retro's prompts carry it as reference data instead (retroGuidanceTx).
func retroFilesTx(tx *sql.Tx, taskID int64) ([]string, error) {
	retro, err := retroTaskTx(tx, taskID)
	if err != nil || !retro {
		return nil, err
	}
	project, err := taskProjectTx(tx, taskID)
	if err != nil {
		return nil, err
	}
	skillsDir, err := taskSkillsDirTx(tx, taskID)
	if err != nil {
		return nil, err
	}
	roles, err := retroRoleFilesTx(tx, project)
	if err != nil {
		return nil, err
	}
	files := []string{}
	for _, r := range roles {
		files = append(files, r.path)
	}
	return append(files, path.Join(skillsDir, retroSkillFile)), nil
}

// retroRoleFile is one listed role of a retro (§14.2, §14.3) and the
// file holding its text.
type retroRoleFile struct {
	role, path string
}

// retroRoleFilesTx lists a project's roles a retro may edit, in role
// order, each with its file: a role an import recorded a file for and no
// local override holds.
func retroRoleFilesTx(tx *sql.Tx, project int64) ([]retroRoleFile, error) {
	paths := map[string]string{}
	rows, err := tx.Query("SELECT role, path FROM role_instructions WHERE project_id = ? AND source <> ? AND path <> ''", project, SourceLocal)
	if err != nil {
		return nil, fmt.Errorf("read the role files of project %d: %w", project, err)
	}
	for rows.Next() {
		var role, p string
		if err := rows.Scan(&role, &p); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the role files of project %d: %w", project, err)
		}
		paths[role] = p
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("read the role files of project %d: %w", project, err)
	}
	var out []retroRoleFile
	for _, role := range RoleKeys {
		if p, ok := paths[role]; ok {
			out = append(out, retroRoleFile{role: role, path: p})
		}
	}
	return out, nil
}

// taskProjectTx reads the project of a task through its plan.
func taskProjectTx(tx *sql.Tx, taskID int64) (int64, error) {
	var project int64
	if err := tx.QueryRow(`SELECT p.project_id FROM tasks t JOIN plans p ON p.id = t.plan_id WHERE t.id = ?`, taskID).
		Scan(&project); err != nil {
		return 0, fmt.Errorf("read the project of task %d: %w", taskID, err)
	}
	return project, nil
}

// recordRoleFilesTx keeps the file the import's instructions map names
// for each role (role_instructions.path, §14.3), and clears it on a role
// the map no longer names. The texts are the import's own business; this
// records only where they came from.
func recordRoleFilesTx(tx *sql.Tx, repoURL string, files map[string]string) error {
	var project int64
	err := lookupProjectTx(tx, repoURL, "id", &project)
	if err != nil {
		return fmt.Errorf("read the project of %s: %w", RedactRepoURL(repoURL), err)
	}
	for _, role := range RoleKeys {
		if _, err := tx.Exec("UPDATE role_instructions SET path = ? WHERE project_id = ? AND role = ?", files[role], project, role); err != nil {
			return fmt.Errorf("record the %s file of project %d: %w", role, project, err)
		}
	}
	return nil
}

// holdNoRetroTx stamps the no-retro hold on every queued job that needs a
// runner advertising CapabilityRetro while none is registered, renews it
// on every sweep while that stays so, and lifts it — restarting the TTL
// clock — once one registers (§14.3). It runs from the sweep alone, as
// the no-pair hold does: no poll of a runner without the capability ever
// reaches the cap gate for such a job.
func (e *Engine) holdNoRetroTx(tx *sql.Tx, now time.Time) error {
	rows, err := tx.Query(`SELECT `+jobColumns+` FROM jobs WHERE status = 'queued' AND kind IN (?, ?, ?, ?) ORDER BY id`,
		string(KindWork), string(KindFix), string(KindReview), string(KindLand))
	if err != nil {
		return fmt.Errorf("list queued task jobs: %w", err)
	}
	var queued []*jobRow
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return fmt.Errorf("list queued task jobs: %w", err)
		}
		queued = append(queued, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("list queued task jobs: %w", err)
	}
	if len(queued) == 0 {
		return nil
	}
	registered, err := retroRunnerRegisteredTx(tx)
	if err != nil {
		return err
	}
	nowStr := fmtTime(now)
	for _, j := range queued {
		if registered {
			if j.CapHeldLayer == layerNoRetro {
				if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?, cap_held_layer = NULL, cap_held_key = NULL, slot_hold = 0, updated_at = ?
					WHERE id = ?`, nowStr, nowStr, j.ID); err != nil {
					return fmt.Errorf("lift the no-retro hold of job %d: %w", j.ID, err)
				}
			}
			continue
		}
		needs, err := jobNeedsRetroTx(tx, j)
		if err != nil {
			return err
		}
		if !needs {
			continue
		}
		// Stamped on every sweep so the TTL clock never runs; no
		// job_cap_held event, since this is no cap layer.
		if _, err := tx.Exec(`UPDATE jobs SET cap_held_at = ?, cap_held_layer = ?, cap_held_key = NULL, slot_hold = 0, updated_at = ?
			WHERE id = ?`, nowStr, layerNoRetro, nowStr, j.ID); err != nil {
			return fmt.Errorf("hold job %d for a retro runner: %w", j.ID, err)
		}
	}
	return nil
}
