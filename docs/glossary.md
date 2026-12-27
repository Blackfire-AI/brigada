# brigada: glossary

The terms used by [product.md](product.md) and [design.md](design.md). Where a document uses one of these words, it means exactly what is written here; a document that needs a different sense says so in place. Section references (§) are to design.md.

## People and roles

- **User** ("you"): the person who runs brigada, talks to the foreman, and owns the subscriptions and accounts the workers use.
- **Foreman:** the worker that plans and decides for one project. It talks with the user, creates and amends plans, answers task workers' questions, and handles judgment events (those the table in §3 routes to it). It has the foreman instructions, the `foreman` token and one long-lived brigada-owned session per project (§4), which the user joins interactively through `brigada attach` (§4.2).
- **Coordinator bridge:** `brigada mcp --coordinator`, a session over several projects: the client tool set plus `list_projects`, `plan_approve` and `plan_reject`, never plan mechanics. It carries a client token, never a foreman credential (§4.6, §12.2).
- **Task worker:** a worker that runs jobs for one task (implement, review or answer; the list of classes is closed). It has the worker instructions and ends each job with a result block (§5.3, §5.4).

## Execution

- **Harness:** an official, unmodified agent CLI, such as Claude Code, Codex CLI or OpenCode. brigada runs it **headless**: non-interactively, with the prompt as input and an event stream as output.
- **Model:** the LLM a harness runs with, such as a given Claude or GLM model.
- **Family:** the vendor lineage of a model (Claude, GPT, Gemini, Kimi, GLM, …). A review's placement is `cross_family` (the reviewer's family differs from the author's), `same_family`, `same_agent` (the author's own agent in a fresh session) or `unknown` (the author's family is not known); the `review.family` setting, `prefer` or `require`, decides whether the last three are allowed (§7).
- **Account:** the user's sign-in for a harness: one subscription with its own quota window. Several agents can share one account.
- **Agent:** a harness plus a model plus an account, registered by a runner, that the dispatcher can pick (§8, §11). It is a configuration, not a running process. Outside these docs' technical sections, "AI agent" can mean any LLM agent in the everyday sense; the product brief uses it that way for the user's subscriptions.
- **Worker:** an instance of a headless harness plus a model, running for brigada. A task worker runs on the agent the dispatcher picked; the foreman on the harness and model the user chose. What it does comes from its instructions, permissions and lifecycle; the foreman and task workers are both workers. Its continuity is its session; each run of it is a job. brigada runs a worker; an attached chat is the user joining one, not a second worker.
- **Adapter:** the code for one harness: it builds the headless command (fresh or resume), parses the harness's event stream into progress events, detects limit and auth errors, and finds the session id (§5.2).
- **Runner:** the process that leases jobs from the engine, prepares the workspace, starts workers through adapters, runs checks and reports results (§5.1).
- **Engine:** the background process with the API, the store, the rules, the dispatcher and foreman wake-ups. No LLM runs in it (§2).
- **Store:** the engine's SQLite file; authoritative for all state (§11).
- **Client:** anything that calls the engine API with a client token: the `brigada` command; other harnesses through MCP (the Model Context Protocol) (§12.1).

## Sessions

- **Session:** a harness conversation that brigada can resume. A worker's memory lives in it, so several jobs (fix rounds, foreman turns) can continue one session. The user joins the foreman's session through `brigada attach`; it stays brigada-owned, and the headless turns resume it between chats (§4.2).
- **Session key:** brigada's stable name for one task's work or the foreman's: `task:<id>` for task jobs, `foreman:<project>` for the foreman (§12.1). One live job per key. A task's key holds the author's session; its review jobs run on the key too, one live job at a time, but a reviewer's session is never written to the key (§7).
- **Harness session id:** the harness's own id for the conversation. It can change on every resume (a resume may fork it), so the runner, and the client after an attach, write the current id back (§4.2).
- **Resume / fresh:** a job either continues the key's current session (resume) or starts a new one, carrying the previous context in its prompt (fresh). A resume that fails starts fresh (§5.6): a foreman turn in place, a re-review as a fresh review, a fix round as one fresh job with the stored session id cleared.

## Work

- **Project:** one repository (a monorepo is one), identified by its canonical repo URL, with its own foreman, settings and records.
- **Plan:** a graph of tasks for one ask, with dependencies, a lifecycle and an approval rule (§6). Mirrored to the **plan file** in the repo (§6.4).
- **Plan file:** the mirror of a plan in the repo, `.brigada/plans/<plan-id>.yaml`, pushed to the `brigada/plans` branch on every plan change; the store stays authoritative and `brigada recover` reads it back (§6.4).
- **Task:** one unit of work in a plan: title, spec, check, class, dependencies, repo and base ref, caps, and the dep it continues, if any (§6.1).
- **Spec:** the task's instructions to the task worker, passed verbatim.
- **Class:** what kind of work a task is: `implement`, `review` or `answer`. The list is closed; what each class does (landing, code review, fix rounds, default approval) is in the [table of task classes](GUIDE.md#7-plans-checks-and-reviews). Eligibility, scores and caps are per class, and `approval_classes` names the classes that run without approval; the approval task count is per plan (§6.3).
- **Job:** one run of a worker, leased by one runner. Its **kind** says why it exists: `work` (a task's plain run, including a retry after a transient error), `fix` (a fix round), `review`, `land` (a landing, §7.1), `plan_review` (a plan review, §7.2), `foreman` (a foreman turn), `sweep` (deleting dead task branches, §13.2), `sync` (the land-target sync, §7.1) or `release` (one phase of a release, §7.1) (§11). A task usually has several jobs. **Task jobs** are the kinds `work`, `fix` and `review`, keyed `task:<id>`; the foreman's are keyed `foreman:<project>`.
- **Foreman turn:** a job of kind `foreman`: a headless resume of the foreman's session with the pending events (§4.2).
- **Attach:** the interactive foreman: the user joining the foreman's brigada-owned session (`foreman:<project>`) through `brigada attach`, holding the key's live slot while attached; detach writes the session id back, unless the session was started over meanwhile or the CLI ended with an error in under 60 seconds with no sign that its model worked, or the chat's proof says it did not take place, as for a new opencode chat in which nothing was sent, and re-evaluates waiting events for a wake (§4.2).
- **Wake:** the engine submitting a foreman turn because a judgment event or a user message (`brigada ask`, §4.2 item 3) waits and nobody is attached; a wake that carries a user message is not charged to the wake budget (§4.2, §4.3).
- **Bridge:** the `brigada mcp` stdio process a harness starts; it exposes one tool set (project foreman, ordinary client, or coordinator, §12.2).
- **Canonical repo URL:** the normalized `host[:port]/path` that names a project (§13.1).
- **Project config:** the committed, nonsecret `.brigada/project.yaml` (schema 1 with explicit import); the store keeps the effective settings (§13.1).
- **Default check:** a project's check that a task may inherit by omitting its own; copied into the task when it is created (§6.1).
- **Round:** one more job on the same task and session in answer to feedback: a fix round after a failed check, a review that asked for changes, or a `done` that changed nothing.
- **Attempt:** a new try at a task other than a feedback round, started by the foreman (`task_restart`), by the user (`brigada task restart`), by the engine (an escalation step, the restart of a failed work job, the quota rule) or by `brigada recover` (§6.4): a restart or a re-dispatch to another agent. A restart is always fresh, a new session on a new branch, from the task's base by default; `task_restart` with `stop_running` or `continue_stopped` starts it from pushed work: the stopped run's, or, with `continue_stopped`, that of a run whose check could not run. A re-dispatch starts a new session too (§5.6); a user who wants a restart runs `brigada task restart` or asks the foreman. Rounds and attempts both count toward the task's caps.
- **Check:** the task's command (tests, lint, a script) that the runner runs after the worker reports `done`. Its exit code decides, not the worker (§5.5).
- **Review:** a job, by an agent of a different family when one is available (else the author's family or own agent under `review.family=prefer`, labelled by its placement), over the diff, the spec and the check result, ending with a verdict: `approve` or `changes` (§7).
- **Plan review:** a `plan_review` job, placed on another family than the foreman's when one is available (else the foreman's family or own agent under `review.family=prefer`), over a new plan, or an amendment that adds or respecifies tasks, before any of its work is queued. It ends with a verdict block (`approve` or `changes`) and at most two rounds; a `changes` verdict with a round left parks the plan at `needs_foreman` for the foreman's `plan_amend` or `plan_accept` (§6.2, §7.2).
- **Result block:** the JSON a task worker's final message ends with: `status` (`done`, `needs_help`, `failed`), `summary`, `question`, `branch`, `waits_on`, `discoveries`, `commit_message`, `outside` (§5.4). A review job's block is the verdict block.
- **Verdict block:** the block a review job's final message ends with: the verdict (`approve` or `changes`) plus findings. An approve without substantive findings counts as `no_verdict` and is retried with another reviewer (§7).
- **`needs_help`:** a task worker's status when it needs a decision. Its `question` carries the question or a proposed split, and the foreman decides.
- **Base**: the shipped default text of a role, read from the running binary, which a role on `base: default` puts ahead of the project's rules for that role; the project's file then holds only what it adds (§5.9).
- **Rules**: a role's project text, the file the `instructions` map names; on `base: default` it holds only what the project adds after the base, on `base: none` the role's whole text (§5.9).
- **Retro**: an implement task with the `retro` field set, which changes the project's role instructions and task skills from the record of flagged tasks, offered to the foreman by the engine and applied to the store when its commit is published (§14).
- **Flagged task**: a settled implement task whose record holds one of the flags §14.1 lists — six set by how the task ran and the seventh the foreman's mark — which also says what flags nothing; a closing plan counts them for a retro offer.
- **Outcome:** the recorded result of a task on an agent (check passed, review approved within the rounds, or not). Outcomes feed the dispatcher's scores and `brigada stats`.
- **Gate:** one of the three points where the loop may wait for the user: `plan` (before a plan's tasks are queued), `land` (before an approved task is squashed onto the target branch), `push` (before the target is pushed). Each is `auto` or `ask` (`push` also `never`); a **rule** (a flat key in the project file, such as a protected path or a tier) turns `auto` into `ask` for the plan or task that trips it. Enforced by the engine; no foreman tool passes one (§6.3).
- **Land job:** a job of kind `land`, with no worker: a runner squashes one approved task onto the target branch, reruns the project's default check on the result — skipped, naming the job whose check it reuses, when the result is the tree that job's passing run of the same check and setup already checked — and pushes or waits by the push gate. Created by a rule when the task is done, approved and its dependencies are landed; a conflict sends the task back to its author for a conflict round, and a failed check parks it for the foreman (§7.1). `brigada land` is the hand-driven form.
- **Release job:** a runner job keyed `release:<project>` that merges the land target at a requested commit into the default branch as a candidate commit and, once CI on it is green and the gate allows, pushes it fast-forward to the default branch (§7.1).
- **Area:** a part of the repository with durable standards and context: a bundle of paths, a tracker label, standards skills and context files under `.brigada/areas/<area>/`, assembled from existing primitives rather than a new engine entity. A repository convention interpreted by the foreman and the reviewer (§20).
- **Area ownership:** the durable care of a repository part through an area, replacing the company-role layer's standing agents: the foreman routes the area's standards and context into tasks, and the reviewer checks them before landing (§20).
- **Standards skill:** an ordinary task skill (§5.10) carrying an area's normative rules; it omits `for:` so the default `both` gives its text to worker and reviewer, and attaches by area routing in addition to the zero-to-two procedure skills the foreman picks (§20).
- **Decision file:** one immutable area decision, `decisions/NNNN-slug.md` beside the area's `area.yaml`, at most 4 KB, written once; a decision that replaces an earlier one carries a `supersedes: NNNN` header, and superseded decisions filter out of queries (§20).

## Leases

- **Lease:** a runner's time-limited claim on a job, kept alive by **heartbeats** that also carry progress (§12.3).
- **Live slot:** the one live job or attach a session key may have at a time.
- **Session affinity:** a job that resumes a session stays on that session's agent and runner (§8).
- **Fencing:** every heartbeat and complete carries the lease's token; a stale holder is rejected. The **fence epoch** is a store-wide counter that `brigada recover` bumps, so pre-recovery leases are rejected too (§6.4).
- **Follow-up flag:** set when work arrives for a key whose job is live; it coalesces into one follow-up job instead of a duplicate.

## Routing and limits

- **Dispatcher:** the engine code that picks an agent for each task job: which agents are **eligible** (agent `ready`, meaning neither broken nor cooling, its quota scope not cooling for that agent, the class supported, the family rule for reviews, session affinity), then, among those with room under every concurrency cap, the first in a sampled order: each agent draws a success rate from its record per repo, class and agent (its **score** is that record's mean, shown in `stats`), and the agents rank by cost weight divided by the draw (§8).
- **Quota:** what is left of an account's subscription window.
- **Limit hit:** a harness error saying the account's quota is used up. It **cools** the quota scope, or only the one model line in it for an Opus or Sonnet limit: no other agent covered by that cooling is picked until the window resets (§8). For the foreman, the engine marks it **limited** and the user decides (§4.4).
- **Parked:** a task or plan stopped until the foreman or the user acts: at `needs_foreman` after a failure, spent rounds, a loop, a land conflict whose conflict rounds are spent or a plan review's `changes` verdict, the foreman's to answer and the user's when it will not (§3, §6.2, §10); or a task with no eligible agent when caps are ignored, which waits, and the user is notified (§3, §8, §10). A task blocked only by full caps is queued instead.
- **Queued:** a task whose next job cannot start because some concurrency cap is full. It starts when a slot frees, oldest first, and notifies nobody (§8.1).
- **Broken:** an agent taken out of dispatch after repeated failures, auth errors, a model the provider rejects, a setting the harness cannot use, a Claude Code too old for `--tools` or a dead runner, until a probe passes (repeated failures only), the runner returns (a dead runner) or the user resets it (§8).
- **Stall:** a worker alive but with no activity for 10 minutes, a tool call in flight suspending the clock up to its class's cap on one tool call (30 minutes); both values are fixed. The runner kills it and completes the job as `stalled` (§5.6).
- **Cap:** a hard bound on rounds, attempts, time or parallel jobs: per-task round caps, the class time cap, the per-class cap on one tool call, the concurrency caps.
- **Concurrency cap:** a limit on parallel jobs at one layer: runner, account, model, plan or global. A job starts only if every layer has room; a task blocked only by full caps is queued and does not park; a pending foreman turn outranks queued task jobs (§8.1).
- **Capacity:** what the foreman sees through the `capacity` tool: per agent, the effective cap, running jobs, quota state and cost weight; per layer, cap, use and queue depth; per queued job pinned to an agent, whether the pin can place; and each dispatch pause that stands, with its draining jobs and the queued jobs it holds (§12.2).
- **Cost weight:** a relative cost per agent the user sets, defaulting to the agent's tier (light 1, standard 2, heavy 3), so the foreman can let tasks wait for a cheaper agent (§8.1).
- **Pause:** a stored stop of dispatch for the engine or one project, set by the user with `brigada pause` or by a drain: the lease hands out none of the scope's jobs, running jobs finish, and queued jobs wait for `brigada resume`. `brigada status`, `brigada top` and the foreman's `status` and `capacity` tools show it; the foreman cannot lift it (§8.3). An engine pause of origin `drain` that stands 5 minutes with nothing running is abandoned: it raises one needs-you entry and one notification, and status and top mark it.
- **Drain:** the wait until a paused scope has no leased or running job; `brigada stop --engine --drain` pauses the engine with origin `drain`, waits for it, then stops (§8.3). A drain whose stop never came is abandoned (§8.3).
- **Job guard:** a guard against accidents, not a boundary: the runner marks a job's environment with `BRIGADA_JOB_STATE_DIR` and `BRIGADA_JOB_CONFIG`. A `brigada` command on that state directory then refuses to change anything and starts no engine, and `brigada init` refuses to write the marked config file (design §5.8).
- **Foreman headroom:** a slot kept free on the foreman's account so task workers don't leave the foreman limited mid-plan (§8.2).
- **Budget:** a spending bound the user can raise: per project, foreman wake-ups per day (§4.3); per plan, the plan budget `approval_budget`, a token or `$` amount whose passing holds the plan's new jobs (§6.3).

## Events and history

- **Event:** a recorded state change, appended to the event log (§9). **Routine** events are handled by rules in the engine; **judgment** events go to the foreman, or to the user where the table in §3 says so.
- **Message:** a conversation item kept in the history: user and foreman turns, tool calls, task specs and results, questions and answers, reviews, notifications (§9).
- **Artifact:** a file the runner uploads for a job: a transcript or a check log.
- **Transcript:** the full event log of a worker's session, as the harness wrote it.
- **History:** messages, events and artifacts as one timeline (`brigada history`).

## Access

- **Token:** a bearer credential for the engine API with one role: `client`, `foreman` (scoped to its project), `runner` or `admin` (§12.1). The foreman token is lease-scoped for headless turns and hold-scoped for an attached chat (§12.1).
- **Idempotency key:** a key on a repeatable call (among them `plan_create`, `plan_amend`, `plan_accept`, `task_restart`, `task_cancel`, `task_retire`, `task_wait`, `task_commit_message`, `answer`, `ask_user`, `retro_mark` and `ask_foreman`), so a repeated tool call returns the first result instead of acting twice (§12.1). `land_retry` mints a fresh key on every call.
