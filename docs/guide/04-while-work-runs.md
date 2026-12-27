# While work runs

## 4. While work runs

[Back to the guide](../GUIDE.md) · [Previous: Several repositories](03-several-repositories.md) · [Next: Finishing: the land job](05-landing.md)

`brigada status` prints:

- the engine (pid, uptime and version) and the job counts by status, plus one extra line after the engine line when the engine or a connected runner is another build than the command (or does not report its version);
- the jobs a runner holds right now, with the worker's last move;
- `runner restarting after N running jobs` while a restart waits out those jobs (`--now` on init or `agents add` cuts them instead) — a draining runner counts as full for the queue limit even with a free slot, so jobs waiting only on it stay held rather than timing out during the drain;
- any agents cooling down;
- the plans with their tasks, and the foreman's latest report;
- a live release with its state and, when it is held, why, as `release N (project #<id>): held, <land_target>@<sha12> -> <default>: gate_release is now never` ([section 5](05-landing.md#releasing-to-the-default-branch));
- how many messages wait for the foreman;
- each prompt role’s (foreman, plan review, worker and reviewer) instruction state, size and digest, its generation version and edited state when known, and imported skills with descriptions, digests and task usage counts;
- the **needs you** queue (and, once per engine, an abandoned drain's entry with the pause's start, the queued jobs held and `brigada start` and `brigada resume` as the ways out);
- a hint when your harnesses offer models no agent registers, and when a newer model version replaces a registered one (`brigada agents update` moves them, and `brigada agents remove` retires one whose newer model is already registered; [section 8](08-agents.md#models-added-later)).

The foreman’s `status` tool with `instructions=true` also returns each of the four prompt roles' effective text in neutralized, role-specific data delimiters. The changed-since-import comparison is unknown until a client supplies a current file digest: on the status API a scoped request can pass `digest_foreman`, `digest_plan_review`, `digest_worker` or `digest_reviewer`. A role without a known generated baseline reports its edited state as unknown.

The plans list keeps every live plan — active or awaiting approval — and the three most recently finished ones (done or cancelled); older finished plans are one count line, `N older finished plans hidden; pass all=true`. `brigada status --all` lists them all. The foreman's `status` tool does the same by default; its `all` parameter is `--all`'s twin. The needs-you queue and the running jobs are never trimmed.

The job counts, the running jobs and the held jobs cover every project not removed and, with no project chosen, jobs with no project attached. A view of one project shows that project's jobs alone.

`brigada status --plan N` shows one plan alone: its title and state, its task counts by state, its blockers (tasks parked at needs_foreman or needs_user, held jobs, waiting retries, land gates), its land head (the commit its latest landed task landed as), its spend in tokens and dollars, its remaining shape, its running jobs and its newest transitions — none of the global job totals, other plans, skills or instruction digests. `--json` prints the status as the API sends it, plan-scoped with `--plan`, instead of text; it works without `--plan` too. `--plan` cannot be combined with `--all` or `--line`. The foreman's `status` tool takes the same `plan` and `json` arguments.

Right after the `spend:` line, `brigada status --plan N` and the foreman's `status` tool with `plan` print the plan's remaining shape — the [shape](../design/06-plans.md#plan-shape) of the tasks that are not done, cancelled or retired — as one `remaining shape (tasks not done, cancelled or retired):` label line and one `shape:` line. The line holds the shape's twelve fields in a fixed order, each as `name value` and separated by `; `: `tasks`, `critical_path`, `expected_work`, `expected_fix`, `expected_review` and `verification_runs` as plain integers, then `est_tokens`, `est_usd` and `est_wall_seconds`, each standing for its low and high as `low..high` or `insufficient_history` where too few finished tasks exist to estimate it:

```text
remaining shape (tasks not done, cancelled or retired):
shape: tasks 3; critical_path 2; expected_work 18; expected_fix 36; expected_review 36; verification_runs 1; est_tokens 1200..5400; est_usd insufficient_history; est_wall_seconds 300..900
```

`--json` and the tool's `json` argument carry the same twelve fields as `plan_scope.shape`, as `GET /v1/status?plan=N` sends them, an unknown estimate left out rather than zeroed. The line is display only: no gate, hold or behavior reads it, and unscoped `brigada status` prints none.

`brigada status --line` prints one short line for a terminal status bar; it never starts the engine.

The engine's first line ends with `(<version>)` — `(version not reported)` when the engine sends none. When the engine's version text differs from the command's, or a connected runner's version text differs (or the runner sent none, which says `doesn't report its version`), one extra line directly after it names the versions (and the runner) and the way out: `brigada stop --engine --drain`, then `brigada start` — or, for a runner started by hand, start your own runner instead of `brigada start`, then `brigada resume`. It says "another build", never "older" or "newer". A runner is compared only while it is connected (seen within the runner-stale window and heard from by this engine since the engine started): a runner the engine has not heard from yet is left out. Equal version texts add nothing for that engine or runner, so two builds with equal version text (two `-modified` builds of the same commit included) cannot be told apart. `brigada start` prints the same extra line on its runner-already-running and normal start paths when the engine it found or a connected runner differs, and still starts or leaves the runner as before. The foreman's `status` tool shows the engine's version on its first line and never this extra line, `--line` and `--plan` never show it, and exit codes are unchanged.

`brigada status --json` (and `GET /v1/status`) carries `engine_version` and `runner_versions`, a list of `{name, version}` for those connected runners whose version the engine knows, with `version` `""` for a runner that sent none. Runners report their version in the `X-Brigada-Version` header on every call; an older engine ignores that header and omits both fields.

`brigada status --json --reports-since ID` adds `reports`: the whole foreman reports whose event id is above `ID`, oldest first, at most 20 per call (`0` reads from the first). Every report carries `event_id`, `job_id`, `project_id`, `created_at` and `text`; the `report` field, the latest report, carries `event_id` too, and its `text` is cut like the status block's. The fields a script reads are `plans` (each with `id`, `title`, `state` and `tasks`, each task with `id`, `title` and `state`), `needs_you` (each with `kind`, `id`, `state`, `title`, `reason` and, for a task, `plan_id`), `report` and `reports`. `releases` lists the live releases, absent when there is none: `id`, `project_id`, `state`, `reason` (why a held one is held), `sha` (12 digits), `land_target`, `default_branch`, `commit` (the candidate) and `push_unclear`. A script reads these instead of the text, whose shape is for people.

`brigada report` prints the newest foreman report whole, and `brigada report --job N` the report of foreman turn N, the job a status line or a `report` event names; `--json` prints it as one object with the fields above.

### Watching from a script or an agent

A coding agent acts only when you type or when a command it started in the background exits. `brigada wait` is that command: it blocks until something needs the operator, prints one JSON line and exits.

```sh
brigada ask "Split the deploy job (issue #12)."
brigada wait --plan 38
```

It never starts the engine and only reads, one status read every `--interval` (5s by default), so it is cheap to leave running in the background. `--plan ID` and `--task ID` narrow it to one plan or one task (a plan that does not exist yet is waited for); the engine going down, the runner stopping, foreman reports and the needs-you entries that are not a plan's or a task's (a limited foreman, a spent wake budget, a broken agent, an abandoned drain, a held release, a release whose `after_release` failed or has no known result) are reported whatever the scope. `--for` takes `all` (the default) or a comma-separated list of `approval`, `plan`, `task` (which takes `wait_over` too), `report`, `needs_you`, `runner` and `cooling`. `--timeout D` gives up after `D`.

Every line carries a `cursor`. Pass it back with `--cursor` and the next wait reports only what changed after that line, so nothing that happens between two waits is lost and nothing is reported twice:

```sh
brigada wait --plan 38 --cursor eyJwIjp7ImRvbmUiOlszOF19fQ
```

Without `--cursor`, what already happened is the baseline, but what stands waiting is reported at once: every needs-you entry, a stopped runner, and the `--plan` or `--task` itself when it already awaits approval or has finished. Each poll reads the status view, which lists live plans and only the newest finished ones; when a plan the wait follows (the `--plan` or `--task`, or a plan the cursor saw unfinished) is not in it, that poll reads every plan, so a plan that finished out of the view is still reported.

Exit codes: `0` something happened; `3` the engine is not answering (the line's event is `engine_down`; `brigada start` starts it); `4` the timeout passed (`timeout`); `1` an error and `2` a usage error, with no line.

The line, wrapped here:

```json
{"event":"plan_awaiting_approval","at":"2026-12-02T10:00:00Z",
 "events":[{"event":"plan_awaiting_approval","plan":38,"state":"pending_approval","title":"deploy/yc split","command":"brigada status --plan 38"},
           {"event":"report","job":412,"project":1,"head":"Plan 38 drafted: 9 tasks","truncated":true,"command":"brigada report --job 412"}],
 "needs_you":[{"kind":"plan","id":38,"state":"pending_approval","title":"deploy/yc split"}],
 "cursor":"eyJw..."}
```

- `event`: the first of `events`, the one that ended the wait.
- `at`: when, in UTC.
- `events`: everything that changed in scope since the cursor, in this order: what stops all work, then decisions, then progress. Each has `event` and those of `plan`, `task`, `job`, `project`, `kind`, `state`, `from` (the state before), `title`, `reason`, `agent`, `release`, `until`, `waits_on`, `ended`, `head`, `truncated` and `command` (the command that shows more) that apply.
- `needs_you`: the whole needs-you queue now, entries already reported included, as `brigada status --json` lists it.
- `cursor`: opaque; empty only when the engine was down before wait read anything.

The events:

| Event | When | Fields |
|---|---|---|
| `runner_down` | No runner is running: queued work does not start. | `reason` |
| `plan_awaiting_approval` | A plan reached `pending_approval`. | `plan`, `state`, `from`, `title`, `command` |
| `plan_finished` | A plan reached `done`, `cancelled` or `failed`. | `plan`, `state`, `from`, `title`, `command` |
| `needs_you` | A new entry in the needs-you queue. | `kind`, `state`, `title`, `reason`; `plan` and `task`, `project` for a foreman, `agent` for an agent, `release` for a held release (`state` `held`) and for a settled one whose `after_release` failed or has no known result (`state` `settled`) |
| `task_finished` | A task reached `done`, `failed`, `retired` or `cancelled`. | `task`, `plan`, `state`, `from`, `title` |
| `task_needs_help` | A task reached `needs_user` or `needs_foreman`. | `task`, `plan`, `state`, `from`, `title`, `command` |
| `wait_over` | The task a parked task waits for (its `waits_on` link) got a landing record or ended `cancelled`, `failed` or `retired`; the engine appended `wait_over` and woke the foreman. In scope for the parked task and for the awaited one, reported once per link. | `task` (the parked task), `plan`, `state`, `title`, `waits_on` (the awaited task), `ended` (`landed`, `cancelled`, `failed` or `retired`), `reason`, `command` (`brigada history --task N`) |
| `report` | A foreman turn ended with a report. | `job`, `project`, `head` (its first 8 lines), `truncated`, `command` (`brigada report --job N`) |
| `cooling` | A queued job waits for a cooling agent. | `agent`, `until`, `job`, `task`, `plan`, `reason` |
| `engine_down` | The engine is not answering; exit 3. | `reason` |
| `timeout` | `--timeout` passed; exit 4. | none |

Under `--plan` or `--task`, the `cooling` event names the watched work's own held job, one event per agent, and comes when the watched work starts waiting for the agent even if another job already waits for it. A plan's own jobs without a task — its plan review — give no `cooling` event under `--plan`, since the status does not say which plan a taskless job belongs to.

A plan or task whose own event is in `events` is not repeated as its `needs_you` event. `wait` changes nothing: approving, rejecting and answering stay `brigada plan approve`, `brigada land approve`, `brigada push approve` and `brigada ask`, yours to run.

The needs-you queue lists what only you can unblock. A plan parked by a review follows the same hold rule as a task: it appears and is notified when the foreman will not handle it, while a plan awaiting approval always remains yours. A task parked at `needs_foreman` that the foreman will handle is not in it: a live foreman turn carries its event, or an attached chat holds the project. It is listed, and notified, when the foreman will not handle it: no foreman is set up, it is limited, its prompt was too big to start its CLI, its wake budget is spent, its wakes stalled or an outage ended them, or a done turn left the task parked. The plan's task list shows the task as `needs_foreman` either way, and the foreman's own `status` lists every one:

| Entry | What it wants |
|---|---|
| `plan #N pending_approval: <why>` | Your decision: `brigada plan approve N` or `brigada plan reject N` ([section 7](07-plans.md#gates-and-rules)), or the coordinator's tools ([section 3](03-several-repositories.md#3-several-repositories)); `--and-stop-asking` also changes the rule that held it. |
| `task #N done: held by rule <key>: <reason>` | Your decision on a landing held at the land gate. The line carries the command that releases the hold, `brigada land approve N`, and the one that also changes the rule, `brigada land approve --and-stop-asking N`; `brigada land reject N` cancels the landing ([section 5](05-landing.md#5-finishing-the-land-job)). |
| `task #N done: task N (class C) changed M paths on branch B; C never lands` | A warning, nothing held: a task whose class never lands changed files, and they stay on its branch ([section 7](07-plans.md#7-plans-checks-and-reviews), which says when the line ends). |
| `task #N done: waits to push: <branch>@<sha>` | The push gate holds it; `brigada push approve` releases every waiting push of the project ([section 5](05-landing.md#5-finishing-the-land-job)). |
| `release N: <land_target>@<sha12> -> <default>, CI green <url>, issues ..., requested by the user; release: brigada release approve N; reject: brigada release reject N` | Your decision on a release held by `gate_release`: `brigada release approve N` pushes the candidate commit, `brigada release reject N` leaves the default branch alone. Before the commands the line says `gate_release is now never` when you changed the gate after the request, and `<default> may already hold <commit>` when an earlier push gave no clear answer: look at the branch before you reject. A long line shortens the issues first and always ends with both commands ([section 5](05-landing.md#releasing-to-the-default-branch)). |
| `release N: after_release failed` or `unknown` | The release is done and stays done; the command after it failed, or its result was lost, and the line says why. Nothing runs it again: look at what it did and, if needed, run it by hand. The entry clears when the project's next release settles, or after 7 days ([section 5](05-landing.md#releasing-to-the-default-branch)). |
| `task #N needs_foreman: <reason>` | Judgment: the worker asked a question (including that a section its spec cites is missing from the checkout: the worker names the section and the base ref and commit it read, and the foreman fixes the base or the spec, or asks you, never telling it to continue without), the task spent its rounds or failed after tier escalation was exhausted, or a run stopped. The foreman is woken for these, and the entry appears only when it will not handle the task, so you can step in. |
| `task #N needs_foreman: task 12 (title), task 14 (title): <the environment failed the landing>` | The environment, not the work, is broken: a fetch that cannot reach the remote, credentials the remote refused, a landing setup that would not run, a land check that [could not run](07-plans.md#a-check-that-could-not-run). One line — and one wake — per cause, listing every task it holds; tasks failing on the same cause afterwards attach to it and are not woken separately. It clears when a later landing succeeds (for a check that could not run, one whose own check ran and passed) or the tasks are restarted or retried with `land_retry` ([section 5](05-landing.md#5-finishing-the-land-job)); a failure after that wakes again. |
| `task #N needs_foreman: the base <branch> is a superseded result of task M` | A dependency was reopened — its landing failed, it was restarted, and it finished again from a new branch this task was never built on ([section 5](05-landing.md#5-finishing-the-land-job)). The foreman restarts the task to rebuild it on the new base: the dependency's current result branch, or the land target when the dependency's work is already there (it landed, squashed or not) or was abandoned (cancelled or retired). The reason names that base. A landing asked for in the meantime is refused, never landed on the old round. |
| `` the project's default branch "<branch>" is not on <remote>: run `brigada init` in the repository to correct it `` | The land-target sync found that the remote holds no `refs/heads/<branch>`, while the project still records `<branch>` as its default branch ([section 5](05-landing.md#5-finishing-the-land-job)). Landings and base leases stay held and the sync keeps retrying on its backoff, with this one entry however often it retries. Run `brigada init` in the repository to record the branch the remote actually has ([section 1](01-install.md#correcting-a-wrong-default-branch)): the correction ends this sync and clears the entry, and a new sync starts if the land target is still another branch. |
| `task #N done: done but cannot land: <task> is cancelled\|failed` | A blocked plan ([section 7](07-plans.md#7-plans-checks-and-reviews)): the task is finished and approved, but a dependency it lands on died, so the plan stays open. The foreman re-points it off the dead dependency, or restarts it on a new base by a follow-up task when its branch was stacked on the dead one. |
| `foreman #N limited: <until>` | A choice: wait, switch the foreman, or let approved plans run without it ([section 8](08-agents.md#8-agents-quota-and-health)). |
| `foreman #N wake_stalled: wake stalled after 3 failed turns; events waiting: <n>, your messages waiting: <n>; <both ways out>; the last failed turn, job M: <why>` | 3 turns of the foreman failed on every waiting event, and it is not woken for them again. Fix the cause, then send `brigada ask`, or switch its harness or model with `brigada project foreman`. It shows while events wait and no chat is attached, not while an outage is still waited out, and not beside the `outage`, `limited` or `prompt_too_big` entry, which names what really holds the foreman. |
| `foreman #N outage: the network outage outlasted the 3h0m infra retry window: <why>` | The foreman's turns failed on the [infrastructure](15-known-limits.md#infrastructure-outages) 16 times in a row, which takes at least three hours. Once the cause is gone, send `brigada ask` or switch its harness or model. It shows while events wait and no chat is attached, until a turn is woken or the foreman is switched. |
| `foreman #N prompt_too_big: <the size, the limit, what ends it>` | The foreman's prompt was too big for its CLI, and no turn starts until you switch its harness or model or the prompt gets short enough (see "Agents, quota and health" below). The entry shows while events wait and no chat is attached. |
| `foreman #N budget_spent: wake budget spent (20/20 today, resets <UTC time>); <n> events waiting` | Raise the day's wake budget with `brigada budget --wakes N`, or send `brigada ask`: a wake that carries your message is not charged. |
| `agent <harness>/<model> broken: <reason>` | A fix, then `brigada agents reset <harness>/<model>`; repeated failures also recover by themselves ([section 8](08-agents.md#8-agents-quota-and-health)). For an `auth` break on a harness that reads its credential from the environment (dsh: `DEEPSEEK_API_KEY`), the reason names the variable and when the runner started, so you can see a runner that started without it; a runner that has not reported its start says so instead of a time. |

The foreman reaches you through its report, not through a task state: `ask_user` records a question in the project journal, where `brigada history` shows it, and parks nothing. When the question is about a plan of the project, `plan` names that plan's id; a plan of another project is refused with nothing recorded. An attached chat asks it in the chat too; a headless turn puts it in its final report and ends, and you answer with `brigada ask`, which wakes the foreman. A task that needs judgment parks at `needs_foreman`, where the foreman handles it.

### The wake budget

The foreman is woken headless on events: a plan done, a plan blocked (a dead dependency under done work, [section 7](07-plans.md#7-plans-checks-and-reviews)), a task parked, a question, an environment-failed landing (once per cause, listing its tasks, [section 5](05-landing.md#5-finishing-the-land-job)). Those wakes are limited per project per UTC day, 20 by default, so a loop cannot spend your subscription unseen.

- `brigada budget` shows the budget, today's use, the reset time and how many events wait.
- `brigada budget --wakes N` (1 to 1000) sets the budget for the project, and at once wakes whatever the spent budget had parked. For a repository the engine does not know, named with `--repo`, it creates the project, which records [the remote's default branch](01-install.md#where-the-default-branch-comes-from).
- `--repo URL` names the project; without it, the engine's only project is used.
- Events a spent budget holds resume by themselves when the new UTC day starts, if the engine is running; a stopped engine wakes the foreman for them at its next start.
- A message you send with `brigada ask` goes ahead even when the budget is spent, and a turn that carries your message is not counted in the day's use. Turns woken by events alone count, as do foreman jobs submitted by hand.
- The budget limits headless wakes only. While you are attached, the needs-you entry is not shown and the chat reads waiting events with its `events` tool.

The default for projects that have not set a budget comes from `foreman_wakes_per_day` in the config file ([section 13](13-configuration.md#13-configuration-reference)).

When `notify` is `auto` (the default), the engine also raises a desktop notification for the same kinds of moments: a plan done, a plan waiting for approval, a task parked for you (one the foreman will not handle), the foreman's report, a limited foreman, a spent wake budget, a foreman that stopped, a broken agent, an abandoned drain ([section 1](01-install.md#stopping)), a release held by `gate_release` — every hold, whoever asked, with the approve and reject commands — and how a release you asked for yourself ended ([section 5](05-landing.md#releasing-to-the-default-branch)).

A foreman that stopped raises one notification: after 3 turns in a row failed, after 16 tries in a row failed on an outage, which takes at least three hours, or when its prompt is too big for its CLI. The same reason is announced again only after a foreman turn ended done, you sent the foreman a message, you changed its harness or model, or a chat with it ran. The text is fixed and never repeats what a failed turn printed; `brigada status` has the details.

`notify.webhook` in the config file carries the same moments to one URL: every notification is also POSTed there as a small plain-JSON document — project, kind, the one-line text, the task and plan ids, the time — fit for ntfy, Slack or a Telegram bot relay, with no per-service adapters. The URL must be https (plain http is accepted only for localhost and other loopback addresses), and a redirect is never followed. For a failed check the text says only that the check failed, not what it printed. The URL may carry a token, so it lives in the config file alone, never in a project's files. Delivery is fire-and-forget: a short timeout bounds each attempt, one retry follows a failure, and a failing webhook is logged without the URL and never slows the engine.

### History, diffs and logs

`brigada history` prints the timeline in plain words, oldest first, the newest row last. The bare view is a table of the events `brigada top` shows and the role events below, so the lease and cap-hold entries stay out. A row has these columns, joined by two spaces and aligned: its local time as `MM-DD HH:MM`; its kind (`plan`, `task`, `review`, `agent`, `engine`, `release`, `sync` or `report`, among others); its number (`#335`); what happened (`landed`, `done`, `approve`); and the plan's or task's title, which is never cut. A landing adds its short commit, seven characters, after the title; one whose `after_land` command failed ends with `after-land failed: --task N`, in red on a colour terminal. Historical company-role events recorded before company roles were removed show too, one row each with kind `role` — a role added, changed or removed, a message, a user message, an outside adapter's failed post or dropped message, a spent budget, a stalled wake, a capped conversation, an overdue request, a record saved, unfinished or refused, a session rotated, a schedule event, among others — and where a row carries handback text it follows its row, indented. A report's number cell is its job, and a branch review, which has no task number, has the title `<branch> · job N`, so `brigada history --job N` opens its findings. Both `done` and `landed` rows of a task show. The bare view prints the last 50 rows; `--all` prints every row. The landing's target branch, its full commit, its exact push command and its `after_land` failure text are in `brigada history --task N` and `--raw`. `--plan N` narrows the timeline to one plan — its own events (`plan_created`, `plan_amended`, `plan_reviewed`, `plan_done`) and those of its tasks and jobs — and composes with `--task` and `--job`. `--task N` and `--job N` narrow the timeline to one task or one job and show every item, internal events and messages included, each with its subject, its kind in plain words and its text whole: a worker's result as its status and summary, a review's findings in full. A job's agent pick and cap hold are worded there too — `--job N` explains why the lease took its agent (the score, cost, tier, family placement and fallback, and the candidates dropped, each with its reason) and names the layer a queued job waited on. `--raw` prints the internal event names, UTC stamps and raw payloads instead, with the bare view's items and the `--task` and `--job` views alike. `--limit N` (1 to 500, default 100) is the page size, not a count of printed items: the command fetches every page, and the page size does not change what prints. `--all` changes nothing with `--task`, `--job` or `--raw`.

`brigada diff <task-id> [--stat] [--repo URL]` prints what a task changed, as `git diff <base>...<branch>` between the task's base ref and its latest result branch (`-r<n>` included).

- Run it inside the project's repository. The working directory's selected remote must be the task's repo, or diff refuses and names both; `--repo` says which URL the directory stands for when its selected remote is a mirror or fork.
- It fetches the two refs from the project's remote (the one whose URL matches the task's repo, `origin` preferred; with `--repo` and no match, `origin`, else the only remote), with no checkout, and prints to stdout, so it pipes to a pager.
- A task with no result branch yet says so.
- A task whose result branch is no longer on the remote — pruned after the task landed, or after it was cancelled or retired — is refused in plain words: a `done` task's change is on the land target, its commit found by `git log --grep 'Brigada-Task: <id>'`, and a cancelled or retired task has nothing left to diff.

`brigada logs <job-id>` prints what a job's worker did, from its transcript, as readable lines: messages, tool starts and ends, errors.

- `--check` prints the job's check log instead.
- `--tail N` keeps the last N lines.
- `--task N` picks that task's latest job instead of a job id (`brigada history --task N` lists them all).
- `--follow` polls a running job's latest move every two seconds until the job ends, then prints the transcript tail.

### The path a task walks

A task moves through these states, as `brigada status` shows them next to the task:

1. `pending`: waiting for the tasks it depends on. Status adds `(waiting on …)` with their names.
2. `ready`: queued for an agent. A task can also wait here because some cap on its path is full ([section 8](08-agents.md#8-agents-quota-and-health)); it starts when a slot frees.
3. `running`: a worker has the job. The runner's check also happens while the task is `running`; there is no separate `checking` state in the output.
4. `reviewing`: for `implement` tasks whose check passed, a reviewer of another family when available (`review.family=prefer`, the default; required with `review.family=require`) reads the change ([section 7](07-plans.md#7-plans-checks-and-reviews)). A review that asks for changes sends the task back to `running` for a fix round.
5. `done`. A done `implement` task carries its landing state beside its own, in `brigada status` and the foreman's views alike: `landed@<sha>` — the commit the task landed as, recorded by the land job or by a `Brigada-Task: <id>` trailer detected on the land target (the default branch when none is set) ([section 5](05-landing.md#5-finishing-the-land-job)) — or `not landed`, so an approved task that has not merged yet reads differently from one that has. A task of a class that never lands shows neither.

Off this path are `needs_foreman` (parked, see the queue above), `failed`, `cancelled`, and `retired` — a task set aside for good by `brigada task retire` or the foreman's `task_retire`, its branch left as it is by the retirement and deleted after `branch_retention_days`, and nothing of it ever landing ([section 7](07-plans.md#7-plans-checks-and-reviews)). `needs_user` stays in the schema as reserved: no path enters it.

Jobs have their own statuses, the ones in the `jobs:` line of status: `queued`, `leased`, `running`, `done`, `failed`, `cancelled`, `stalled`. A worker that makes no progress for ten minutes is killed and its job ends `stalled`; the task goes to the foreman. The ten-minute limit does not run during a tool call, which has 30 minutes. A worker that repeats itself also goes to the foreman, with a `task_loop` event naming the loop: the same check failure across consecutive fix rounds, or the same tool call 8 times in 10 minutes. Nothing is killed for a loop; the foreman decides.

### Cancelling and retiring

`brigada cancel <job-id>` stops one live job: a worker, a review, or a foreman turn. The runner learns of it on its next heartbeat.

It cancels that job only: not the task, not the plan, and it is not an approval of anything. To drop a whole plan that is waiting for approval, use `plan reject`. To drop tasks of a running plan, ask the foreman (it has `task_cancel`).

Job ids are not task ids. `status` shows a running job as `task #N …`; find its job id with `brigada history --task N`.

`brigada task restart [--note TEXT] [--continue-stopped] [--no-start] <task-id>` is the user's `task_restart`: a fresh attempt for a task parked at `needs_foreman`; with `--continue-stopped` it starts from the pushed branch of the time-capped or stalled run, or of the [check that could not run](07-plans.md#a-check-that-could-not-run), that parked the task instead of the base, and is refused for any other park.

`brigada task retire <task-id>... --reason TEXT [--no-start]` settles tasks that will not land: work that landed elsewhere or is superseded, a task parked past repair, one held at the land gate, failed, or never run. Their live jobs stop, their land holds drop, their branches are left exactly as they are by the retirement and deleted after `branch_retention_days`, and nothing ever lands on any path afterwards — `brigada land approve` on a retired task refuses naming the retirement. The reason is recorded verbatim with each retirement and in the plan's done report, which names every retired task; the plan closes once nothing else holds it open, and it stays closed. A landed task cannot be retired, and neither can a cancelled or already retired one. A task with dependents blocks the retirement unless each is retired in the same call or is already cancelled or retired — every other state blocks, a failed dependent included, and the refusal names each with its state, so a whole dead stack retires in one call. The foreman has the same move as its `task_retire` tool; cancel stays the way to drop a task that is not done from a live plan.

[Back to the guide](../GUIDE.md) · [Previous: Several repositories](03-several-repositories.md) · [Next: Finishing: the land job](05-landing.md)
