package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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
// their answers, the discoveries, the reasons of the foreman's marks,
// and the reasons of its restarts,
// each with its class, out-of-rounds parks and failed landings. ok is false for a task the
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
			// The extra try over an empty branch is no failed check.
			if fb := prompt.WorkerFeedback(p); fb != "" && !strings.HasPrefix(fb, emptyBranchLead) {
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

	// Beside each event, what classifies a restart that names no class of
	// its own: whether its job is a retry, and whether an escalation step
	// of the same reason was recorded in the same instant.
	erows, err := tx.Query(`SELECT e.kind, e.payload,
			EXISTS (SELECT 1 FROM jobs j WHERE j.id = e.job_id AND j.task_id = e.task_id AND j.retry = 1),
			EXISTS (SELECT 1 FROM events b WHERE b.task_id = e.task_id AND b.kind IN (?, ?) AND b.created_at = e.created_at
				AND b.id < e.id AND json_extract(b.payload, '$.reason') = json_extract(e.payload, '$.reason'))
		FROM events e WHERE e.task_id = ? AND e.kind IN (?, ?, ?, ?, ?, ?) ORDER BY e.id`,
		evTaskEffortBumped, evTaskTierBumped, o.TaskID, evTaskNeedsHelp, evTaskDiscoveries, evRetroMarked, evTaskRestarted, evTaskOutOfRounds, evTaskLandFailed)
	if err != nil {
		return t, false, fmt.Errorf("read the events of task %d: %w", o.TaskID, err)
	}
	defer erows.Close()
	for erows.Next() {
		var kind, raw string
		var retryJob, stepped bool
		if err := erows.Scan(&kind, &raw, &retryJob, &stepped); err != nil {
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
		case evRetroMarked:
			if p.Reason != "" {
				t.Marks = append(t.Marks, p.Reason)
			}
		case evTaskRestarted:
			t.Reasons = append(t.Reasons, prompt.RetroReason{Kind: prompt.RetroReasonRestart, Text: p.Reason,
				Class: restartClass(p, retryJob, stepped)})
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

// restartClass is the class of a task_restarted event (§14.2). One the
// engine made before events named their class is classified only by what
// one emitter alone leaves in the record: an escalation step's bump event
// (stepped), the agent a transient failure's restart is pinned to, with
// the failure's kind opening its reason, or the setup retry's job marked
// as a retry (retryJob). Anything else is unclassified.
func restartClass(p eventPayload, retryJob, stepped bool) string {
	switch p.Caller {
	case RestartByForeman:
		return prompt.RetroClassForeman
	case RestartByUser:
		return prompt.RetroClassUser
	case RestartAuto:
	default:
		return prompt.RetroClassUnclassified
	}
	switch p.RestartClass {
	case restartSetupRetry:
		return prompt.RetroClassSetupRetry
	case restartTransientCLI:
		return prompt.RetroClassTransient(p.ErrorKind)
	case restartEscalation:
		return prompt.RetroClassEscalation
	case restartHeavyRetry:
		return prompt.RetroClassHeavyRetry
	}
	if stepped {
		return prompt.RetroClassEscalation
	}
	if kind, _, ok := strings.Cut(p.Reason, ":"); ok && p.Agent != 0 && transientCLIError(kind) {
		return prompt.RetroClassTransient(kind)
	}
	if retryJob {
		return prompt.RetroClassSetupRetry
	}
	return prompt.RetroClassAutoUnclassified
}

// retroBeforeTasks is how many tasks the before side of the comparison
// counts (§14.5): the last 30 that resolved the text before the retro's
// application.
const retroBeforeTasks = 30

// retroEffectsTx composes the effect lines (§14.2) of the project's last
// three applied retros, oldest first: each one's commit and, per text it
// changed, the text's state and its comparison (retroEffectTx).
func retroEffectsTx(tx *sql.Tx, project int64) ([]prompt.RetroEffect, error) {
	rows, err := tx.Query(`SELECT o.retro_task_id FROM retro_offers o
		JOIN events ev ON ev.task_id = o.retro_task_id AND ev.kind = ?
		WHERE o.project_id = ? AND o.applied_commit IS NOT NULL AND o.applied_commit <> ''
		GROUP BY o.retro_task_id ORDER BY MAX(ev.id) DESC LIMIT ?`, evRetroApplied, project, retroEffectRetros)
	if err != nil {
		return nil, fmt.Errorf("read the applied retros of project %d: %w", project, err)
	}
	var retros []int64
	for rows.Next() {
		var task int64
		if err := rows.Scan(&task); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an applied retro of project %d: %w", project, err)
		}
		retros = append([]int64{task}, retros...)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("read the applied retros of project %d: %w", project, err)
	}
	var out []prompt.RetroEffect
	for _, task := range retros {
		e, ok, err := retroEffectTx(tx, project, task)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// comparedTask is a settled implement task, no retro, as the comparison
// reads it (§14.5): when it was created and the texts it recorded.
type comparedTask struct {
	id       int64
	created  string
	worker   string // digest of the recorded worker text
	reviewer string // digest of the recorded reviewer text
	skills   map[string]string
}

// retroEffectTx is the comparison of one applied retro (§14.5), the
// reusable piece the effect lines and the brigada retro view read: per
// text its retro_applied event names, in that order, the text's state
// and the tasks that ran with the retro's text against the last
// retroBeforeTasks that resolved the text before the application, each
// side counted by retroWindowCountsTx. ok is false for a task with no
// retro_applied event.
//
// A task resolved a role text whatever it is, and a skill when it names
// it. The tasks with the retro's text are those whose recorded text has
// the digest the retro stored; the foreman's and the plan reviewer's
// text, which no task records, count the tasks created from the
// created while the retro's text was the stored one
// (retroStoredIntervalsTx). A skill
// the retro added has no tasks before it.
func retroEffectTx(tx *sql.Tx, project, retroTask int64) (prompt.RetroEffect, bool, error) {
	var evID int64
	var raw, at string
	err := tx.QueryRow(`SELECT id, payload, created_at FROM events WHERE task_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`,
		retroTask, evRetroApplied).Scan(&evID, &raw, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return prompt.RetroEffect{}, false, nil
	}
	if err != nil {
		return prompt.RetroEffect{}, false, fmt.Errorf("read the application of retro task %d: %w", retroTask, err)
	}
	var p eventPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return prompt.RetroEffect{}, false, fmt.Errorf("read the application of retro task %d: %w", retroTask, err)
	}
	out := prompt.RetroEffect{Commit: p.Commit}
	if len(p.RetroTexts) == 0 {
		return out, true, nil
	}
	tasks, err := comparedTasksTx(tx, project)
	if err != nil {
		return out, false, err
	}
	counts := map[int64]prompt.RetroWindow{} // per task, shared by every text
	for _, d := range p.RetroTexts {
		role, skill := "", ""
		switch {
		case strings.HasPrefix(d.Key, configKeyInstructions+"."):
			role = strings.TrimPrefix(d.Key, configKeyInstructions+".")
		case strings.HasPrefix(d.Key, "skill."):
			skill = strings.TrimPrefix(d.Key, "skill.")
		default:
			continue
		}
		state, err := retroTextStateTx(tx, project, role, skill, d.New)
		if err != nil {
			return out, false, err
		}
		recorded := role == RoleWorker || role == RoleReviewer || skill != ""
		var spans []retroInterval
		uncertain := false
		if !recorded {
			if spans, uncertain, err = retroStoredIntervalsTx(tx, project, role, d.New, evID, at); err != nil {
				return out, false, err
			}
		}
		var with, before []int64
		for _, t := range tasks {
			digest, resolved := "", true
			switch {
			case role == RoleWorker:
				digest = t.worker
			case role == RoleReviewer:
				digest = t.reviewer
			case skill != "":
				digest, resolved = t.skills[skill]
			}
			if !resolved {
				continue
			}
			if recorded && digest == d.New || !recorded && inRetroIntervals(t.created, spans) {
				with = append(with, t.id)
			}
			if t.created < at {
				before = append(before, t.id)
			}
		}
		if len(before) > retroBeforeTasks {
			before = before[len(before)-retroBeforeTasks:]
		}
		te := prompt.RetroTextEffect{Text: d.Key, State: state, Uncertain: uncertain}
		if te.With, err = retroWindowCountsTx(tx, with, counts); err != nil {
			return out, false, err
		}
		if skill != "" && d.Old == "" {
			te.Before = prompt.RetroWindow{None: true}
		} else if te.Before, err = retroWindowCountsTx(tx, before, counts); err != nil {
			return out, false, err
		}
		out.Texts = append(out.Texts, te)
	}
	return out, true, nil
}

// comparedTasksTx lists the project's settled implement tasks, retros
// excluded, oldest created first, with the digests of the texts each
// recorded (§5.9, §5.10). The class compare is kept on purpose: the
// class table (class.go) has no retro column; only implement tasks are
// a retro's evidence.
func comparedTasksTx(tx *sql.Tx, project int64) ([]comparedTask, error) {
	rows, err := tx.Query(`SELECT t.id, t.created_at, COALESCE(t.instructions, ''), COALESCE(t.reviewer_instructions, ''), COALESCE(t.skills, '')
		FROM tasks t JOIN plans p ON p.id = t.plan_id LEFT JOIN landings l ON l.task_id = t.id
		WHERE p.project_id = ? AND t.class = 'implement' AND t.retro = 0 AND `+settledMomentSQL+` IS NOT NULL
		ORDER BY t.created_at, t.id`, project)
	if err != nil {
		return nil, fmt.Errorf("read the settled tasks of project %d: %w", project, err)
	}
	defer rows.Close()
	var out []comparedTask
	for rows.Next() {
		var t comparedTask
		var worker, reviewer, skills string
		if err := rows.Scan(&t.id, &t.created, &worker, &reviewer, &skills); err != nil {
			return nil, fmt.Errorf("read a settled task of project %d: %w", project, err)
		}
		t.worker, t.reviewer = instructionsDigest(worker), instructionsDigest(reviewer)
		t.skills = map[string]string{}
		for _, s := range taskSkills(skills) {
			t.skills[s.Name] = s.Digest
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the settled tasks of project %d: %w", project, err)
	}
	return out, nil
}

// retroTextStateTx is whether the text a retro stored, of digest digest,
// is still the stored one (§14.5): in effect while the store holds that
// text, replaced by the retro whose text it holds now, replaced by an
// import for any other text, and removed when the store holds none.
func retroTextStateTx(tx *sql.Tx, project int64, role, skill, digest string) (string, error) {
	q := "SELECT digest, source, retro_commit FROM role_instructions WHERE project_id = ? AND role = ?"
	name := role
	if skill != "" {
		q, name = "SELECT digest, source, retro_commit FROM skills WHERE project_id = ? AND name = ?", skill
	}
	var cur, source, commit string
	err := tx.QueryRow(q, project, name).Scan(&cur, &source, &commit)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return prompt.RetroRemoved, nil
	case err != nil:
		return "", fmt.Errorf("read the stored %s of project %d: %w", name, project, err)
	case cur == digest:
		return prompt.RetroInEffect, nil
	case source == SourceRetro && commit != "":
		return prompt.RetroReplacedByRetro + " " + commit, nil
	}
	return prompt.RetroReplacedImport, nil
}

// retroInterval is a span of creation times, [from, until); until ""
// is open to now.
type retroInterval struct{ from, until string }

// retroStoredIntervalsTx is when the retro's text of a role no task
// records (the foreman's, the plan reviewer's) was the stored one (§14.5):
// from the application (event id after, at at) until an event set the
// role to another text, and again from each event that set it back to
// the retro's digest, such as the undo of a later retro. The events are a
// later retro's application naming the role, whose new digest it gives,
// and role_instruction_set, whose TextDigest names the text stored: a set
// or import of the same text keeps the window open, and a removal ends it.
// A set or import by an engine older than the field is read by the text it
// carries; one that carries none leaves the window as it was, and uncertain
// reports that the role has such an event.
func retroStoredIntervalsTx(tx *sql.Tx, project int64, role, digest string, after int64, at string) (out []retroInterval, uncertain bool, err error) {
	rows, err := tx.Query(`SELECT kind, payload, created_at FROM events WHERE project_id = ? AND id > ? AND kind IN (?, ?) ORDER BY id`,
		project, after, evRetroApplied, evRoleInstructionSet)
	if err != nil {
		return nil, false, fmt.Errorf("read the text changes of project %d: %w", project, err)
	}
	defer rows.Close()
	out = []retroInterval{{from: at}}
	open := true
	key := configKeyInstructions + "." + role
	for rows.Next() {
		var kind, raw, when string
		if err := rows.Scan(&kind, &raw, &when); err != nil {
			return nil, false, fmt.Errorf("read a text change of project %d: %w", project, err)
		}
		var p eventPayload
		_ = json.Unmarshal([]byte(raw), &p)
		stored, names := "", false
		if kind == evRoleInstructionSet {
			stored, names = p.TextDigest, strings.HasPrefix(p.Reason, role+" instructions ")
			// A removal has no digest by design; any other event
			// without one is older than the field.
			if names && stored == "" && !strings.HasPrefix(p.Reason, role+" instructions removed") {
				if p.Text != "" {
					stored = instructionsDigest(p.Text)
				} else {
					names, uncertain = false, true
				}
			}
		}
		for _, d := range p.RetroTexts {
			if d.Key == key {
				stored, names = d.New, true
			}
		}
		switch {
		case !names:
		case open && stored != digest:
			out[len(out)-1].until, open = when, false
		case !open && stored == digest:
			out, open = append(out, retroInterval{from: when}), true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read the text changes of project %d: %w", project, err)
	}
	return out, uncertain, nil
}

// inRetroIntervals reports whether a creation time falls in a span.
func inRetroIntervals(created string, spans []retroInterval) bool {
	for _, s := range spans {
		if created >= s.from && (s.until == "" || created < s.until) {
			return true
		}
	}
	return false
}

// retroWindowCountsTx counts one side of the comparison (§14.5) over the
// tasks given: how many, the flagged ones among them (§14.1) by the
// flags their own run set, marks left out, and the
// fix rounds, needs_help questions and failed landings the work caused —
// a landing the environment failed is not the work's. cache keeps each
// task's own counts across the texts of one retro.
func retroWindowCountsTx(tx *sql.Tx, tasks []int64, cache map[int64]prompt.RetroWindow) (prompt.RetroWindow, error) {
	var w prompt.RetroWindow
	for _, id := range tasks {
		c, ok := cache[id]
		if !ok {
			var err error
			if c, err = taskWindowCountsTx(tx, id); err != nil {
				return w, err
			}
			cache[id] = c
		}
		w.Tasks += c.Tasks
		w.Flagged += c.Flagged
		w.FixRounds += c.FixRounds
		w.NeedsHelp += c.NeedsHelp
		w.FailedLandings += c.FailedLandings
	}
	return w, nil
}

// taskWindowCountsTx is one task's share of a side of the comparison.
func taskWindowCountsTx(tx *sql.Tx, task int64) (prompt.RetroWindow, error) {
	c := prompt.RetroWindow{Tasks: 1}
	flags, err := taskFlagsTx(tx, task)
	if err != nil {
		return c, err
	}
	// A mark says what the foreman chose to have read, nothing of how
	// the task went: the comparison counts the six flags a task's own
	// run sets (§14.5).
	for _, f := range flags {
		if f != flagMarked {
			c.Flagged = 1
			break
		}
	}
	rows, err := tx.Query(`SELECT kind, payload FROM events WHERE task_id = ? AND kind IN (?, ?, ?)`,
		task, evTaskFixRound, evTaskNeedsHelp, evTaskLandFailed)
	if err != nil {
		return c, fmt.Errorf("read the events of task %d: %w", task, err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, raw string
		if err := rows.Scan(&kind, &raw); err != nil {
			return c, fmt.Errorf("read an event of task %d: %w", task, err)
		}
		switch kind {
		case evTaskFixRound:
			c.FixRounds++
		case evTaskNeedsHelp:
			c.NeedsHelp++
		case evTaskLandFailed:
			var p eventPayload
			_ = json.Unmarshal([]byte(raw), &p)
			if p.Cause == "" {
				c.FailedLandings++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return c, fmt.Errorf("read the events of task %d: %w", task, err)
	}
	return c, nil
}
