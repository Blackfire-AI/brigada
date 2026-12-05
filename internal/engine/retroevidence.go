package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Blackfire-AI/brigada/internal/prompt"
)

// The retro's evidence (§14.2): composed from the record of the tasks
// the offer bound to the retro holds, and put into the retro's work, fix
// and review prompts in place of the role texts and skills.

// retroEffectRetros is how many applied retros the effect lines cover
// (§14.2): the last three.
const retroEffectRetros = 3

// retroGuidanceTx is a retro task's guidance, in the place
// taskWorkerGuidanceTx and taskReviewerGuidanceTx give an ordinary
// task's: the evidence, the listed files and, for each listed role on
// base: default, that role's base as read-only reference data, and no
// role text or skill (§14.2, §14.3). baseVersion is the defaults
// version of the bases carried, "" for none. ok is false for a task that is no
// retro.
func retroGuidanceTx(tx *sql.Tx, taskID int64) (opts []prompt.Option, baseVersion string, ok bool, err error) {
	retro, err := retroTaskTx(tx, taskID)
	if err != nil || !retro {
		return nil, "", false, err
	}
	evidence, err := retroEvidenceTx(tx, taskID)
	if err != nil {
		return nil, "", false, err
	}
	// The work and fix prompts list the files the retro may edit
	// (§14.3), as the grant carries them for the scope check.
	files, err := retroFilesTx(tx, taskID)
	if err != nil {
		return nil, "", false, err
	}
	bases, baseVersion, err := retroBasesTx(tx, taskID)
	if err != nil {
		return nil, "", false, err
	}
	return []prompt.Option{prompt.WithRetroEvidence(evidence), prompt.WithRetroFiles(files), prompt.WithRetroBases(bases)}, baseVersion, true, nil
}

// retroBasesTx resolves the base of each listed role of a retro on base:
// default (§14.2): brigada's shipped default in the running binary, which
// the role's rules file builds on, with the defaults version it came from.
// A role on none, under a local override or not configured carries none.
// The references together are bounded at prompt.RetroBasesBound bytes,
// on top of the evidence; each shipped base is within 8192 bytes (a test
// in internal/defaults), so the bound holds by construction and a breach
// is refused rather than cut.
func retroBasesTx(tx *sql.Tx, taskID int64) ([]prompt.RetroBase, string, error) {
	project, err := taskProjectTx(tx, taskID)
	if err != nil {
		return nil, "", err
	}
	roles, err := retroRoleFilesTx(tx, project)
	if err != nil {
		return nil, "", err
	}
	var bases []prompt.RetroBase
	version, total := "", 0
	for _, r := range roles {
		base, err := roleBaseTx(tx, project, r.role)
		if err != nil {
			return nil, "", err
		}
		if base == nil || base.Text == "" {
			continue
		}
		total += len(base.Text)
		bases = append(bases, prompt.RetroBase{Role: r.role, File: r.path, Text: base.Text})
		version = base.Version
	}
	if total > prompt.RetroBasesBound {
		return nil, "", fmt.Errorf("the base references of retro task %d are %d bytes, over the %d-byte bound", taskID, total, prompt.RetroBasesBound)
	}
	return bases, version, nil
}

// retroEvidenceTx composes the evidence of a retro task (§14.2): a share
// for each task of the offer bound to it, in the order they settled, and
// the effect lines of the last applied retros.
func retroEvidenceTx(tx *sql.Tx, retroTask int64) (string, error) {
	var project int64
	var raw string
	err := tx.QueryRow(`SELECT project_id, tasks FROM retro_offers WHERE retro_task_id = ?`, retroTask).Scan(&project, &raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read the retro offer of task %d: %w", retroTask, err)
	}
	var offered []retroOfferTask
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &offered)
	}
	var tasks []prompt.RetroTask
	for _, o := range offered {
		t, ok, err := retroShareTx(tx, o)
		if err != nil {
			return "", err
		}
		if ok {
			tasks = append(tasks, t)
		}
	}
	var effects []prompt.RetroEffect
	if project != 0 {
		if effects, err = retroEffectsTx(tx, project); err != nil {
			return "", err
		}
	}
	return prompt.ComposeRetroEvidence(tasks, effects), nil
}

// retroShareTx reads one offered task's share from its record (§14.2):
// its row, the findings of each review that asked for changes, the
// feedback of each fix round a failed check started, the questions with
// their answers, the discoveries, and the reasons of its restarts,
// out-of-rounds parks and failed landings. ok is false for a task the
// store no longer holds.
func retroShareTx(tx *sql.Tx, o retroOfferTask) (prompt.RetroTask, bool, error) {
	t := prompt.RetroTask{ID: o.TaskID, Flags: o.Flags}
	var skills, effort string
	err := tx.QueryRow(`SELECT title, spec, effective_tier, effective_effort, effort, COALESCE(skills, '') FROM tasks WHERE id = ?`, o.TaskID).
		Scan(&t.Title, &t.Spec, &t.Tier, &t.Effort, &effort, &skills)
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	if err != nil {
		return t, false, fmt.Errorf("read offered task %d: %w", o.TaskID, err)
	}
	if t.Effort == "" {
		t.Effort = effort
	}
	t.Skills = taskSkillNames(skills)

	rows, err := tx.Query(`SELECT kind, round, prompt, COALESCE(result, '') FROM jobs
		WHERE task_id = ? AND ((kind = 'review' AND status = ?) OR (kind = 'fix' AND round = ?)) ORDER BY id`,
		o.TaskID, statusDone, roundFix)
	if err != nil {
		return t, false, fmt.Errorf("read the rounds of task %d: %w", o.TaskID, err)
	}
	for rows.Next() {
		var kind, round, p, result string
		if err := rows.Scan(&kind, &round, &p, &result); err != nil {
			rows.Close()
			return t, false, fmt.Errorf("read a round of task %d: %w", o.TaskID, err)
		}
		if kind == string(KindFix) {
			if fb := prompt.WorkerFeedback(p); fb != "" {
				t.CheckTails = append(t.CheckTails, fb)
			}
			continue
		}
		var stored storedResult
		var v verdictBlock
		if json.Unmarshal([]byte(result), &stored) == nil && json.Unmarshal([]byte(stored.Result), &v) == nil && v.Verdict == verdictChanges {
			t.Findings = append(t.Findings, v.Findings)
		}
	}
	if err := rows.Close(); err != nil {
		return t, false, fmt.Errorf("read the rounds of task %d: %w", o.TaskID, err)
	}

	// The answers a question got, in the order they were given; each
	// needs_help event takes the first unused answer to its own words.
	answers := map[string][]string{}
	qrows, err := tx.Query(`SELECT question, COALESCE(answer, '') FROM questions WHERE task_id = ? ORDER BY id`, o.TaskID)
	if err != nil {
		return t, false, fmt.Errorf("read the questions of task %d: %w", o.TaskID, err)
	}
	for qrows.Next() {
		var q, a string
		if err := qrows.Scan(&q, &a); err != nil {
			qrows.Close()
			return t, false, fmt.Errorf("read a question of task %d: %w", o.TaskID, err)
		}
		answers[q] = append(answers[q], a)
	}
	if err := qrows.Close(); err != nil {
		return t, false, fmt.Errorf("read the questions of task %d: %w", o.TaskID, err)
	}

	erows, err := tx.Query(`SELECT kind, payload FROM events WHERE task_id = ? AND kind IN (?, ?, ?, ?, ?) ORDER BY id`,
		o.TaskID, evTaskNeedsHelp, evTaskDiscoveries, evTaskRestarted, evTaskOutOfRounds, evTaskLandFailed)
	if err != nil {
		return t, false, fmt.Errorf("read the events of task %d: %w", o.TaskID, err)
	}
	defer erows.Close()
	for erows.Next() {
		var kind, raw string
		if err := erows.Scan(&kind, &raw); err != nil {
			return t, false, fmt.Errorf("read an event of task %d: %w", o.TaskID, err)
		}
		var p eventPayload
		_ = json.Unmarshal([]byte(raw), &p)
		switch kind {
		case evTaskNeedsHelp:
			q := prompt.RetroQuestion{Question: p.Question}
			if as := answers[p.Question]; len(as) > 0 {
				q.Answer, answers[p.Question] = as[0], as[1:]
			}
			t.Questions = append(t.Questions, q)
		case evTaskDiscoveries:
			if p.Discoveries != "" {
				t.Discoveries = append(t.Discoveries, p.Discoveries)
			}
		case evTaskRestarted:
			if p.Reason != "" {
				t.Reasons = append(t.Reasons, prompt.RetroReason{Kind: prompt.RetroReasonRestart, Text: p.Reason})
			}
		case evTaskOutOfRounds:
			t.Reasons = append(t.Reasons, prompt.RetroReason{Kind: prompt.RetroReasonOutOfRounds, Text: p.Reason})
		case evTaskLandFailed:
			// A landing the environment failed is not the work's (§14.1).
			if p.Cause == "" {
				t.Reasons = append(t.Reasons, prompt.RetroReason{Kind: prompt.RetroReasonLandFailed, Text: p.Reason})
			}
		}
	}
	if err := erows.Err(); err != nil {
		return t, false, fmt.Errorf("read the events of task %d: %w", o.TaskID, err)
	}
	return t, true, nil
}

// appliedRetro is an applied retro as its effect line reads it: the
// landed commit, its retro task and the moment it landed.
type appliedRetro struct {
	commit string
	task   int64
	at     string
}

// retroEffectsTx composes the effect lines (§14.2) of the project's last
// three applied retros, oldest first: each one's commit, the texts the
// store holds from it, and the counts of settled tasks and of flagged
// ones among the tasks created between its landing and the next applied
// retro's (or now).
func retroEffectsTx(tx *sql.Tx, project int64) ([]prompt.RetroEffect, error) {
	rows, err := tx.Query(`SELECT o.applied_commit, o.retro_task_id, COALESCE(l.created_at, o.offered_at)
		FROM retro_offers o LEFT JOIN landings l ON l.task_id = o.retro_task_id
		WHERE o.project_id = ? AND o.applied_commit IS NOT NULL AND o.applied_commit <> ''
		ORDER BY o.id DESC LIMIT ?`, project, retroEffectRetros)
	if err != nil {
		return nil, fmt.Errorf("read the applied retros of project %d: %w", project, err)
	}
	var applied []appliedRetro
	for rows.Next() {
		var a appliedRetro
		var task sql.NullInt64
		if err := rows.Scan(&a.commit, &task, &a.at); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an applied retro of project %d: %w", project, err)
		}
		a.task = task.Int64
		applied = append([]appliedRetro{a}, applied...)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("read the applied retros of project %d: %w", project, err)
	}
	var out []prompt.RetroEffect
	for i, a := range applied {
		e := prompt.RetroEffect{Commit: a.commit}
		texts, err := tx.Query(`SELECT role FROM role_instructions WHERE project_id = ? AND retro_commit = ?
			UNION ALL SELECT name FROM skills WHERE project_id = ? AND retro_commit = ?`, project, a.commit, project, a.commit)
		if err != nil {
			return nil, fmt.Errorf("read the texts of retro %s: %w", a.commit, err)
		}
		for texts.Next() {
			var name string
			if err := texts.Scan(&name); err != nil {
				texts.Close()
				return nil, fmt.Errorf("read a text of retro %s: %w", a.commit, err)
			}
			e.Texts = append(e.Texts, name)
		}
		if err := texts.Close(); err != nil {
			return nil, fmt.Errorf("read the texts of retro %s: %w", a.commit, err)
		}
		end := "9999"
		if i+1 < len(applied) {
			end = applied[i+1].at
		}
		if e.Settled, e.Flagged, err = retroWindowCountsTx(tx, project, a.at, end); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// retroWindowCountsTx counts the project's tasks created in [from, to)
// that settled, and the flagged ones among them (§14.1): a flag counts
// only on a settled implement task that is no retro.
func retroWindowCountsTx(tx *sql.Tx, project int64, from, to string) (settled, flagged int, err error) {
	rows, err := tx.Query(`SELECT t.id, t.class = 'implement' AND t.retro = 0 FROM tasks t
		JOIN plans p ON p.id = t.plan_id LEFT JOIN landings l ON l.task_id = t.id
		WHERE p.project_id = ? AND t.created_at >= ? AND t.created_at < ?
			AND `+settledMomentSQL+` IS NOT NULL`, project, from, to)
	if err != nil {
		return 0, 0, fmt.Errorf("read the tasks of project %d since a retro: %w", project, err)
	}
	type row struct {
		id        int64
		flaggable bool
	}
	var tasks []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.flaggable); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("read a task of project %d since a retro: %w", project, err)
		}
		tasks = append(tasks, r)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, fmt.Errorf("read the tasks of project %d since a retro: %w", project, err)
	}
	for _, r := range tasks {
		settled++
		if !r.flaggable {
			continue
		}
		flags, err := taskFlagsTx(tx, r.id)
		if err != nil {
			return 0, 0, err
		}
		if len(flags) > 0 {
			flagged++
		}
	}
	return settled, flagged, nil
}
