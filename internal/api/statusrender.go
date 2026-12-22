package api

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/history"
)

// EngineVersionNote is the version parenthetical of the status's engine
// line (§12.1): the version the engine reported, or "version not
// reported" for an answer that carries none — an older engine. The
// client's status command and the MCP status tool share it, so both read
// the version the same way.
func EngineVersionNote(st Status) string {
	if st.EngineVersion == "" {
		return "(version not reported)"
	}
	return "(" + st.EngineVersion + ")"
}

// AnotherBuildLine is the one extra line `brigada status` and `brigada
// start` print directly after the engine line when the engine's reported
// version or a connected runner's version differs from the command's own
// (own is the command's version.String(), runners are the status's
// RunnerVersions): it names the versions and the way to run this build.
// Equal texts — two plain 0.0.0-dev included, and any equal -modified
// pair — are the same build and give no line for that part; an engine or
// runner that reported no version "doesn't report its version". The way
// out also says what to do for a runner started by hand. The line says
// "another build", never "older" or "newer".
func AnotherBuildLine(engineVersion, own string, runners ...engine.RunnerVersion) string {
	var parts []string
	if engineVersion != own {
		if engineVersion == "" {
			parts = append(parts, "the engine doesn't report its version")
		} else {
			parts = append(parts, fmt.Sprintf("the engine is another build (%s)", engineVersion))
		}
	}
	var runnerParts []string
	for _, r := range runners {
		if r.Version == own {
			continue
		}
		if r.Version == "" {
			runnerParts = append(runnerParts, fmt.Sprintf("runner %s doesn't report its version", r.Name))
		} else {
			runnerParts = append(runnerParts, fmt.Sprintf("runner %s is another build (%s)", r.Name, r.Version))
		}
	}
	if len(runnerParts) == 0 {
		if len(parts) == 0 {
			return ""
		}
		return fmt.Sprintf("%s (this command is %s); to run this build's engine: `brigada stop --engine --drain`, then `brigada start`", parts[0], own)
	}
	all := append(parts, runnerParts...)
	return fmt.Sprintf("this command is %s; %s; to run this build: `brigada stop --engine --drain`, then `brigada start` (for a runner started by hand: start your own runner instead of `brigada start`, then `brigada resume`)", own, strings.Join(all, "; "))
}

// StatusSections renders one status answer's running jobs, plans,
// foreman report and "needs you" sections (§6.1, §6.2, §3, §10) as
// plain text, after the pid/uptime and jobs lines: the `running:` lines
// — one per job a runner holds, with the worker's latest event — then
// the `plans:` lines — one per plan, its
// tasks indented beneath it — then the `foreman report:` block — the
// latest report's time and first lines, the project named — then the
// `needs you:` queue, "nothing" when it is empty. The client's status
// command and the MCP bridge's status tool share this rendering, so a
// user and the foreman read the same lines; a task's branch rides in
// brackets only once it has one, and a done implement task carries its
// landing state beside the state — `landed@<sha>` or `not landed`. The plans list the engine trimmed
// says so in one summary line (§10): the older finished plans counted,
// the all view (`--all`, all=true) listing them.
func StatusSections(st Status) string {
	lines := runningLines(st.Running, time.Now())
	// A restart drain pending (§5.1): the runner finishes the running
	// jobs above and exits, and its restart waits behind them.
	if st.RunnerDraining && len(st.Running) > 0 {
		lines = append(lines, drainLine(len(st.Running)))
	}
	for _, a := range st.Cooling {
		pool := "account " + a.Account
		if a.QuotaScope != "" {
			pool = "scope " + a.QuotaScope
		}
		if a.CoolingModel != "" {
			pool += ", model " + a.CoolingModel
		}
		lines = append(lines, fmt.Sprintf("cooling: %s/%s until %s (%s)", a.Harness, a.Model, a.Until, pool))
	}
	for _, sl := range st.Slots {
		if sl.State == engine.SlotFree {
			continue
		}
		line := fmt.Sprintf("foreman slot (project #%d): %s", sl.ProjectID, sl.State)
		if sl.Label != "" {
			line += fmt.Sprintf(" %q", sl.Label)
		}
		line += fmt.Sprintf(" #%d since %s", sl.HolderID, sl.Since)
		if len(sl.Events) > 0 {
			line += fmt.Sprintf(", carrying %d event(s)", len(sl.Events))
		}
		lines = append(lines, line)
	}
	for _, h := range st.Held {
		lines = append(lines, heldLine(h))
	}
	for _, p := range st.Pauses {
		lines = append(lines, PauseLine(p))
	}
	for _, r := range st.Retries {
		lines = append(lines, "waiting: "+RetryLine(r, time.Now()))
	}
	if len(st.Plans) == 0 {
		lines = append(lines, "plans: none")
	} else {
		lines = append(lines, "plans:")
		for _, p := range st.Plans {
			// A reviewing plan names its round (§6.2): `#12 reviewing
			// (round 1) <title>`; a plan its review parked for the
			// foreman names its round the same way.
			state := p.State
			if state == "reviewing" || state == "needs_foreman" {
				state = fmt.Sprintf("%s (round %d)", state, p.ReviewRound)
			}
			lines = append(lines, fmt.Sprintf("#%d %s %s", p.ID, state, p.Title)+heldPlanVersion(p))
			// The review's latest verdict and findings, so the foreman
			// reads what the reviewer said through the status tool. The
			// findings are the event's whole text; the line cuts at its
			// own bound and, when the cut landed, points at the review
			// job's history, which holds them whole (§6.2).
			if p.ReviewPlacement != "" {
				lines = append(lines, "  review: "+p.ReviewPlacement)
			}
			if p.ReviewVerdict != "" || p.ReviewFindings != "" {
				review := "  review: " + p.ReviewVerdict
				if p.ReviewFindings != "" {
					review += ", findings: " + findingsLine(p.ReviewFindings, p.ReviewJob)
				}
				lines = append(lines, review)
			}
			// Waiting amendment work (§6.2): tasks an amendment added
			// or respecified under the running round, pending the
			// verdict that queues the next round over them — never
			// invisible in the status.
			if p.WaitingAmendment {
				lines = append(lines, "  amendment waits for the review round")
			}
			for _, t := range p.Tasks {
				line := fmt.Sprintf("  task #%d %s %s", t.ID, t.State, t.Title)
				// A done implement task carries its landing state (§7.1):
				// `landed@<sha>` or `not landed`, so a task done and not
				// landed reads differently from a landed one.
				if label := t.LandedLabel(); label != "" {
					line += " " + label
				}
				if t.LandReady != "" {
					line += " " + t.LandReady
				}
				if len(t.WaitingOn) > 0 {
					line += " (waiting on " + strings.Join(t.WaitingOn, ", ") + ")"
				}
				// A park's link (§6.1): the task the parked one waits for,
				// and how it ended once its wait_over is appended.
				switch {
				case t.WaitsOn != 0 && t.WaitOver != nil:
					line += fmt.Sprintf(" (waited for task %d, which %s)", t.WaitsOn, history.EndedWords(t.WaitOver.Ended))
				case t.WaitsOn != 0:
					line += " (" + engine.WaitingText(t.WaitsOn) + ")"
				}
				if t.Continues != "" {
					line += " (continues " + t.Continues + ")"
				}
				if len(t.Skills) > 0 {
					line += " skills:" + strings.Join(t.Skills, ",")
				}
				if t.Branch != "" {
					line += " [" + t.Branch + "]"
				}
				tier := t.Tier
				if tier == "" {
					tier = "standard"
				}
				effective := t.EffectiveTier
				if effective == "" {
					effective = tier
				}
				var detail []string
				if effective != tier {
					detail = append(detail, tier+"->"+effective)
				} else if tier != "standard" {
					detail = append(detail, tier)
				}
				if t.EffectiveEffort != "" && t.EffectiveEffort != t.Effort {
					// An effort step of the escalation ladder (§8); an empty
					// task effort is the agent's own level.
					from := t.Effort
					if from == "" {
						from = "default"
					}
					detail = append(detail, "@"+from+"->"+t.EffectiveEffort)
				} else if t.Effort != "" {
					detail = append(detail, "@"+t.Effort)
				}
				// A task whose release waits for landing, not mere
				// completion (§6.1): it stays pending until every
				// implement dependency has actually landed on the target.
				if t.WaitLanded {
					detail = append(detail, "wait-landed")
				}
				// The foreman's mark for a retro (§14.1, §14.5).
				if t.Marked {
					detail = append(detail, "marked")
				}
				// A task's own review tier and effort (§7, §8); the engine
				// default is left unsaid.
				if t.ReviewTier != "" {
					detail = append(detail, "review:"+t.ReviewTier)
				}
				if t.ReviewEffort != "" {
					detail = append(detail, "review@"+t.ReviewEffort)
				}
				// The leased review's placement when it is not cross_family;
				// cross_family is left unsaid (issue #126).
				if t.ReviewPlacement != "" {
					detail = append(detail, "review: "+t.ReviewPlacement)
				}
				if label := engine.TaskCapsLabel(t.Caps); label != "" {
					detail = append(detail, "("+label+")")
				}
				if len(detail) > 0 {
					line += "  " + strings.Join(detail, " ")
				}
				// A pending note (§6.2) rides the line until a job carries it.
				if t.Note != "" {
					line += "  note: " + noteGist(t.Note)
				}
				lines = append(lines, line)
			}
		}
	}
	// What the engine trimmed (§10): the older finished plans counted
	// in one line, the all view listing them.
	if st.HiddenFinishedPlans > 0 {
		lines = append(lines, fmt.Sprintf("%d older finished plans hidden; pass all=true", st.HiddenFinishedPlans))
	}
	// The open retro offer (§14.5): what a retro task would take, so the
	// foreman sees an answer is open and the user sees what was offered.
	for _, o := range st.RetroOffers {
		lines = append(lines, RetroOfferLines(o)...)
	}
	// The live releases (§7.1); nothing when there is none.
	for _, r := range st.Releases {
		lines = append(lines, engine.ReleaseLine(r))
	}
	if st.Report == nil {
		lines = append(lines, "foreman report: none")
	} else {
		lines = append(lines, "foreman report:")
		for i, ln := range strings.Split(st.Report.Text, "\n") {
			if i == 0 {
				ln = fmt.Sprintf("%s project #%d: %s", st.Report.CreatedAt, st.Report.ProjectID, ln)
			} else if ln != "" {
				ln = "  " + ln
			}
			lines = append(lines, ln)
		}
	}
	if st.ForemanMessages > 0 {
		lines = append(lines, fmt.Sprintf("messages for the foreman: %d waiting", st.ForemanMessages))
	}
	if len(st.NeedsYou) == 0 {
		lines = append(lines, "needs you: nothing")
	} else {
		lines = append(lines, "needs you:")
		for _, n := range st.NeedsYou {
			line := fmt.Sprintf("%s #%d %s", n.Kind, n.ID, n.State)
			if n.Kind == "project" || n.Kind == "release" {
				lines = append(lines, n.Reason)
				continue
			}
			if n.Kind == "agent" {
				line = fmt.Sprintf("agent %s %s", n.Title, n.State) // named as `brigada agent reset` takes it
			}
			if n.Kind == "engine" {
				line = "engine " + n.State // its ID is the pause's, no task or plan number
			}
			line += needsYouVersion(n)
			if n.Reason != "" {
				line += ": " + n.Reason
			}
			lines = append(lines, line)
		}
	}
	for _, ls := range st.LandSyncs {
		lines = append(lines, engine.LandSyncLine(ls))
	}
	for _, in := range st.Instructions {
		line := fmt.Sprintf("project instructions (project #%d): %s, %d bytes, sha256 %s", in.ProjectID, in.Source, in.Bytes, in.Digest)
		if in.Version != "" {
			line += ", version " + shortVersion(in.Version)
		}
		lines = append(lines, line)
	}

	for _, in := range st.RoleInstructions {
		line := fmt.Sprintf("%s instructions (project #%d): %s%s", in.Role, in.ProjectID, BaseSummary(in), in.State)
		if in.State == "file" {
			line += fmt.Sprintf(", %d bytes, sha256 %s", in.Bytes, in.Digest)
		}
		line += RetroSource(in.Source, in.RetroCommit)
		if in.GeneratedFrom != "" {
			line += ", generated from " + in.GeneratedFrom
		}
		if in.Edited != nil {
			line += fmt.Sprintf(", edited %t", *in.Edited)
		}
		if in.Convert {
			line += ", convert: brigada instructions convert " + in.Role
		}
		line += importComparison(in.BehindRetro, in.RetroCommit, in.ChangedSinceImport)
		lines = append(lines, line)
		if in.RetroGuidanceMissing {
			lines = append(lines, fmt.Sprintf("warning: %s instructions (project #%d) have no retro-offer guidance; run `brigada instructions diff foreman` to compare them with the shipped default and add its '## Retro offers' section, or `brigada init --take-default foreman` to reset them to it", in.Role, in.ProjectID))
		}
	}
	for _, skill := range st.Skills {
		line := fmt.Sprintf("skill %s (project #%d): %s, sha256 %s, used %d times", skill.Name, skill.ProjectID, skill.Description, skill.Digest, skill.TimesUsed)
		line += RetroSource(skill.Source, skill.RetroCommit)
		line += importComparison(skill.BehindRetro, skill.RetroCommit, skill.ChangedSinceImport)
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// BaseSummary words a role's base for a status row (§5.9 'Visible'): "base
// default <version>, sha256 <digest>, " or "base none, ", ahead of the
// state; empty for a row that names no base.
func BaseSummary(in engine.StatusRoleInstructions) string {
	switch in.Base {
	case engine.InstructionsBaseDefault:
		return fmt.Sprintf("base default %s, sha256 %s, ", in.BaseVersion, in.BaseDigest)
	case "":
		return ""
	}
	return "base " + in.Base + ", "
}

// RetroOfferLines words a project's open retro offer (§14.1, §14.5): a
// head line naming the project, the count and when it was offered, then
// one indented line per task in the order they settled — id, title,
// skills and flags.
func RetroOfferLines(o engine.StatusRetroOffer) []string {
	noun := "tasks"
	if len(o.Tasks) == 1 {
		noun = "task"
	}
	lines := []string{fmt.Sprintf("retro offer (project #%d): %d flagged %s, offered %s; plan_create with one retro task takes it",
		o.ProjectID, len(o.Tasks), noun, o.OfferedAt)}
	for _, t := range o.Tasks {
		line := fmt.Sprintf("  task #%d %s", t.ID, t.Title)
		if len(t.Skills) > 0 {
			line += " skills:" + strings.Join(t.Skills, ",")
		}
		line += " flags:" + strings.Join(t.Flags, ",")
		lines = append(lines, line)
	}
	return lines
}

// importComparison renders how a role file or skill compares with its
// stored text: ", behind retro <commit>" for a file behind a landed
// retro (§14.4), in place of ", changed since import <bool>"; "" when
// the client sent no digest.
func importComparison(behind bool, commit string, changed *bool) string {
	switch {
	case behind:
		return ", " + BehindRetro(commit)
	case changed != nil:
		return fmt.Sprintf(", changed since import %t", *changed)
	}
	return ""
}

// BehindRetro words a role file or skill behind a landed retro (§14.4),
// "behind retro <commit>", the commit cut to 12 characters as in
// "(retro <commit>)".
func BehindRetro(commit string) string {
	return "behind retro " + shortVersion(commit)
}

// heldLine words one held job entry, "held: job #N work: waiting for a
// runner slot": the job or task, its kind, and why it waits (HeldWait).
func heldLine(h engine.HeldJob) string {
	what := fmt.Sprintf("job #%d", h.ID)
	if h.TaskID != 0 {
		what = fmt.Sprintf("task #%d", h.TaskID)
	}
	return fmt.Sprintf("held: %s %s: %s", what, h.Kind, HeldWait(h))
}

// HeldWait words why one held job waits (§8.1): a runner slot, a free
// slot on a named layer, its agent's quota — the agent and when its
// cooling ends — an unnamed agent's cooling, or a foreman turn no
// runner offers the agent for (no_pair), or a retro's job no runner
// advertising retro is registered for (no_retro), or a turn whose agents
// are all broken (broken). StatusSections renders it
// after `held: <what> <kind>: ` per held entry, and top's plans tree
// reuses it, so the two read the same words.
func HeldWait(h engine.HeldJob) string {
	wait := "waiting for a free " + h.Layer + " slot"
	switch {
	case h.Key != "" && (h.Layer == "account" || h.Layer == "model"):
		wait += " on " + h.Key
	case h.Key != "" && h.Layer == "plan":
		wait += " on plan #" + h.Key
	case h.Layer == "no_pair":
		wait = "foreman turn waiting: no runner offers " + h.Agent
	case h.Layer == "broken":
		wait = brokenWait(h)
	case h.Layer == "no_retro":
		wait = "retro waiting: no runner advertises retro"
	case h.Layer == "runner":
		wait = "waiting for a runner slot"
	case h.Layer == "cooling" && h.Agent != "":
		wait = fmt.Sprintf("waiting: %s cooling until %s", h.Agent, h.Until)
	case h.Layer == "cooling":
		wait = "waiting: agent cooling"
	}
	return wait
}

// brokenWait words a turn's wait for a broken agent: the pair and what is
// wrong first, so they survive top's cut, then what ends the wait.
func brokenWait(h engine.HeldJob) string {
	next := "when its runner next polls"
	if h.Until != "" {
		next = "next at " + h.Until
	}
	if h.LastSeen != "" {
		switch h.Broken {
		case "", "stale":
			runner := "the runner"
			if h.Runner != 0 {
				runner = fmt.Sprintf("runner %d", h.Runner)
			}
			return fmt.Sprintf("waiting: %s of %s is away (last seen %s); the turn runs when the runner is back", runner, h.Agent, h.LastSeen)
		case "failures":
			return fmt.Sprintf("waiting: %s is broken by repeated failures, and its runner is away (last seen %s); brigada tries it again by itself, %s", h.Agent, h.LastSeen, next)
		}
	}
	text, ok := map[string]string{
		"auth":     "PAIR is broken, its login is refused; log in again, then `brigada agents reset PAIR`",
		"model":    "PAIR is broken, its model is rejected; fix it, then `brigada agents reset PAIR`",
		"setting":  "PAIR is broken, a setting is refused; fix it, then `brigada agents reset PAIR`",
		"harness":  "PAIR is broken, brigada refuses this harness; once brigada isolates it, `brigada agents reset PAIR`",
		"too_old":  "PAIR is broken, Claude Code is too old; update it, then `brigada agents reset PAIR`",
		"failures": "PAIR is broken by repeated failures; brigada tries it again by itself, " + next,
		"stale":    "the runner of PAIR is away; the turn runs when the runner is back",
		"":         "PAIR was broken and is back; the turn is released shortly",
	}[h.Broken]
	if !ok || h.Agent == "" {
		text = "every agent that could take the turn is broken"
	}
	return "waiting: " + strings.ReplaceAll(text, "PAIR", h.Agent)
}

// PauseScope names a pause's scope (§8.3): "engine", or the project —
// its repo URL, else its id.
func PauseScope(p engine.LivePause) string {
	switch {
	case p.ProjectID == 0:
		return "engine"
	case p.RepoURL != "":
		return "project " + p.RepoURL
	default:
		return fmt.Sprintf("project #%d", p.ProjectID)
	}
}

// PauseLine words one standing pause (§8.3 "What shows it") for the
// status, top's pause band and the foreman's tools:
// "paused: engine since 2026-11-09T10:00:00Z (drain); draining: task #3
// work (running), job #9 foreman (leased); 2 queued". The origin shows
// only for a drain; a drained scope says "drained"; the queued jobs the
// pause holds are counted here and never as `held:` waits.
func PauseLine(p engine.LivePause) string {
	line := fmt.Sprintf("paused: %s since %s", PauseScope(p), p.StartedAt)
	if p.Origin == engine.PauseOriginDrain {
		line += " (drain)"
		if p.Abandoned {
			line = strings.TrimSuffix(line, ")") + ", abandoned)"
		}
	}
	if len(p.Draining) == 0 {
		line += "; drained"
	} else {
		jobs := make([]string, 0, len(p.Draining))
		for _, j := range p.Draining {
			what := fmt.Sprintf("job #%d", j.ID)
			if j.TaskID != 0 {
				what = fmt.Sprintf("task #%d", j.TaskID)
			}
			jobs = append(jobs, fmt.Sprintf("%s %s (%s)", what, j.Kind, j.Status))
		}
		line += "; draining: " + strings.Join(jobs, ", ")
	}
	if p.Queued > 0 {
		line += fmt.Sprintf("; %d queued", p.Queued)
	}
	return line
}

// RetryLine words one job waiting on an infra retry (§5.1) for the
// status and top views: "task #4 work: retry in 5m: could not resolve
// github.com" — the job or task, its kind, the time left to its
// not-before and the failure's words.
func RetryLine(r engine.InfraRetry, now time.Time) string {
	what := fmt.Sprintf("job #%d", r.ID)
	if r.TaskID != 0 {
		what = fmt.Sprintf("task #%d", r.TaskID)
	}
	var left time.Duration
	if t, err := time.Parse(engine.TimeLayout, r.NotBefore); err == nil && t.After(now) {
		left = t.Sub(now)
	}
	// Whole minutes round up, so a wait never reads shorter than it is.
	wait := left.Truncate(time.Second).String()
	if left >= time.Minute {
		wait = fmt.Sprintf("%dm", int((left+time.Minute-1)/time.Minute))
	}
	line := fmt.Sprintf("%s %s: retry in %s", what, r.Kind, wait)
	if r.Reason != "" {
		line += ": " + r.Reason
	}
	return line
}

// shortVersion is the first 12 characters of an import hash.
func shortVersion(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// findingsLine renders a plan review's findings for the status's plan
// line: one line of at most about 200 bytes, and — when the findings
// are longer and their review job is known — ending with the pointer to
// the history that holds them whole (§6.2, §9).
func findingsLine(findings string, job int64) string {
	line := oneLine(findings, 200)
	if flat := strings.Join(strings.Fields(findings), " "); job > 0 && len(flat) > 200 {
		line += fmt.Sprintf("… (full: brigada history --job %d)", job)
	}
	return line
}

// oneLine flattens s to a single line of at most about max bytes, the
// cut backing off to a complete rune.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// drainLine is the status's word for a pending restart drain (§5.1):
// the runner restarts once the running jobs it waits out have finished.
func drainLine(n int) string {
	noun := "jobs"
	if n == 1 {
		noun = "job"
	}
	return fmt.Sprintf("runner restarting after %d running %s", n, noun)
}

// runningLines renders the jobs a runner holds (§10), one line each:
// the job, its task, its kind, the agent, how long it has run and what
// the worker did last.
func runningLines(jobs []engine.StatusJob, now time.Time) []string {
	if len(jobs) == 0 {
		return []string{"running: none"}
	}
	lines := []string{"running:"}
	for _, j := range jobs {
		lines = append(lines, "  "+DescribeJob(j, now))
	}
	return lines
}

// DescribeJob is one running job in a few words: "task #3 work ·
// claude/sonnet · 1m40s · Edit". A foreman turn names no task; the
// parts the engine does not know yet are left out. A "tool_start Edit"
// event shows as the tool's name alone; other events show as they are.
func DescribeJob(j engine.StatusJob, now time.Time) string {
	head := fmt.Sprintf("job #%d", j.ID)
	if j.TaskID != 0 {
		head = fmt.Sprintf("task #%d", j.TaskID)
	}
	parts := []string{head + " " + j.Kind}
	if j.Harness != "" {
		agent := j.Harness
		if j.Model != "" {
			agent += "/" + j.Model
			if j.Effort != "" {
				agent += "@" + j.Effort
			}
		}
		parts = append(parts, agent)
	}
	if t, err := time.Parse(engine.TimeLayout, j.LeasedAt); err == nil && !now.Before(t) {
		parts = append(parts, now.Sub(t).Truncate(time.Second).String())
	}
	if j.LastEvent != "" {
		parts = append(parts, strings.TrimPrefix(j.LastEvent, "tool_start "))
	}
	return strings.Join(parts, " · ")
}

// StatusLine renders the status as one short line for a terminal status
// bar (§10): the running jobs — the first one described, the rest
// counted — then what needs the user, or "idle" when nothing runs and
// nothing waits. An idle line names the latest plan that finished
// inside status's window, so a bar shows a plan's end even when nothing
// else announced it.
func StatusLine(st Status, now time.Time) string {
	var parts []string
	switch n := len(st.Running); {
	case n == 1:
		parts = append(parts, DescribeJob(st.Running[0], now))
	case n > 1:
		parts = append(parts, fmt.Sprintf("%s (+%d more)", DescribeJob(st.Running[0], now), n-1))
	}
	if q := st.Jobs["queued"]; q > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", q))
	}
	switch n := st.ForemanMessages; {
	case n == 1:
		parts = append(parts, "1 message for the foreman")
	case n > 1:
		parts = append(parts, fmt.Sprintf("%d messages for the foreman", n))
	}
	if n := len(st.NeedsYou); n > 0 {
		parts = append(parts, fmt.Sprintf("needs you: %d", n))
	}
	if len(parts) == 0 {
		if p := latestDonePlan(st.Plans); p != nil {
			return fmt.Sprintf("brigada: idle · plan #%d done", p.ID)
		}
		return "brigada: idle"
	}
	return "brigada: " + strings.Join(parts, " · ")
}

// latestDonePlan is the done plan with the highest id among those the
// status lists, or nil: plan ids grow with time, and status lists only
// the plans that finished inside its window.
func latestDonePlan(plans []engine.StatusPlan) *engine.StatusPlan {
	var latest *engine.StatusPlan
	for i := range plans {
		if plans[i].State == "done" && (latest == nil || plans[i].ID > latest.ID) {
			latest = &plans[i]
		}
	}
	return latest
}

// PlanStatusSections renders a plan-scoped status (§10) as the compact
// summary of one plan: its line, its task counts by state, the blockers
// — tasks and the plan itself parked for a person or the foreman, held
// jobs, waiting retries and land gates — the land head, the spend, the
// remaining shape, the jobs running and the newest transitions of its
// timeline. The global job totals, other plans, skill inventories and
// instruction digests are not in a plan-scoped status and never render
// here. The client's `status --plan` and the MCP status tool's plan
// argument share it.
func PlanStatusSections(st Status, now time.Time) string {
	if len(st.Plans) == 0 {
		return "plan: none"
	}
	p := st.Plans[0]
	state := p.State
	if state == "reviewing" || state == "needs_foreman" {
		state = fmt.Sprintf("%s (round %d)", state, p.ReviewRound)
	}
	lines := []string{fmt.Sprintf("plan #%d %s %s", p.ID, state, p.Title) + heldPlanVersion(p)}

	counts := map[string]int{}
	for _, t := range p.Tasks {
		counts[t.State]++
	}
	states := make([]string, 0, len(counts))
	for s := range counts {
		states = append(states, s)
	}
	sort.Strings(states)
	parts := make([]string, 0, len(states))
	for _, s := range states {
		parts = append(parts, fmt.Sprintf("%s %d", s, counts[s]))
	}
	if len(parts) == 0 {
		parts = append(parts, "none")
	}
	lines = append(lines, fmt.Sprintf("tasks (%d): %s", len(p.Tasks), strings.Join(parts, ", ")))

	var blockers []string
	for _, n := range append(append([]engine.NeedsYouItem{}, st.NeedsYou...), st.ForemanHolds...) {
		line := fmt.Sprintf("%s #%d %s", n.Kind, n.ID, n.State) + needsYouVersion(n)
		if n.Reason != "" {
			line += ": " + n.Reason
		}
		blockers = append(blockers, line)
	}
	for _, h := range st.Held {
		blockers = append(blockers, heldLine(h))
	}
	for _, r := range st.Retries {
		blockers = append(blockers, "waiting: "+RetryLine(r, now))
	}
	for _, t := range p.Tasks {
		if t.LandReady != "" && t.LandReady != "ready" {
			blockers = append(blockers, fmt.Sprintf("gate: task #%d %s", t.ID, t.LandReady))
		}
	}
	if len(blockers) == 0 {
		lines = append(lines, "blockers: none")
	} else {
		lines = append(lines, "blockers:")
		for _, b := range blockers {
			lines = append(lines, "  "+b)
		}
	}

	if sc := st.PlanScope; sc != nil {
		head := sc.LandHead
		if head == "" {
			head = "none"
		}
		lines = append(lines, "land head: "+head)
		lines = append(lines, fmt.Sprintf("spend: %d tokens, $%.2f", sc.Tokens, sc.CostUSD))
		// The remaining shape (§6.2 "Plan shape"), labelled as that scope
		// alone: the tasks not done, cancelled or retired, never the kept
		// set an envelope compares.
		lines = append(lines, "remaining shape (tasks not done, cancelled or retired):", engine.PlanShapeLine(sc.Shape))
	}
	lines = append(lines, runningLines(st.Running, now)...)
	if sc := st.PlanScope; sc != nil && len(sc.Recent) > 0 {
		lines = append(lines, "recent:")
		var b strings.Builder
		if err := history.RenderReadable(&b, sc.Recent, now.Location()); err == nil {
			for _, ln := range strings.Split(strings.TrimRight(b.String(), "\n"), "\n") {
				lines = append(lines, "  "+ln)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// heldPlanVersion is ", version N" for a plan line whose plan has held
// tasks, the version a release names; "" for every other plan.
func heldPlanVersion(p engine.StatusPlan) string {
	if !p.HasHeldTasks {
		return ""
	}
	return versionSuffix(p.Version)
}

// needsYouVersion is ", version N" for a plan's needs-you line. It goes
// before the reason, which keeps its own cut.
func needsYouVersion(n engine.NeedsYouItem) string {
	if n.Kind != "plan" {
		return ""
	}
	return versionSuffix(n.Version)
}

func versionSuffix(version int64) string {
	if version == 0 {
		return ""
	}
	return fmt.Sprintf(", version %d", version)
}

// noteGist is a pending note on one status line (§6.2): its words on a
// single line, cut at 80 runes with an ellipsis.
func noteGist(note string) string {
	one := strings.Join(strings.Fields(note), " ")
	if r := []rune(one); len(r) > 80 {
		one = string(r[:80]) + "…"
	}
	return strconv.Quote(one)
}
