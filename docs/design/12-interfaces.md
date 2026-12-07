# 12. Interfaces

## 12.1 Engine API

JSON over HTTP on a Unix socket; `GET /v1/status` takes a `plan` query parameter that narrows the answer to one plan (404 for an unknown plan; the answer's `plan_scope` carries its spend, land head and recent timeline items), and `GET /v1/history` takes `plan` beside `task` and `job`, composing with them, the `since` cursor and `last`; `GET /v1/status` also takes `reports_since`, an event id: the answer's `reports` lists the whole foreman reports after it, oldest first, at most 20, and its `report` names its `event_id`, so a reader that keeps the highest id it has seen reads each report once; a remote TLS listener is backlog (§2). Bearer tokens with roles: `client`, `foreman` (scoped to its project), `runner`, `admin`. A role authorizes API calls; approving a plan, a landing or a push is the user's decision by convention (Approval is the user's decision, §12.2).

Groups:

- projects,
- plans (approve and reject are calls a `client` or `admin` token may make; a `foreman` credential cannot call them, §12.2),
- tasks (create, amend, cancel, retire, restart),
- questions (answer),
- foreman messages (a user message, §4.2 item 3: `client` and `admin` only, idempotent; a message identical to one the same token sent to the same project within the last minute is a duplicate — a double Enter, a shell retry — answered with the first one's id),
- dispatch (pause and resume, §8.3: `client` and `admin` only; a `foreman` credential cannot call them),
- events (long-poll and SSE),
- history,
- issues (read an issue or pull request of the foreman token's own project, GET requests alone to the forge, §12.2),
- stats,
- retros (a project's offers and retros with each changed text's state and comparison, read-only, behind `brigada retro`, §14.5),
- budget,
- agents and runners,
- artifacts.

**Plan version.** A plan carries a version, 1 at creation, that every amendment moves (`plan_amend`, including a cancel-only one). `status` shows it for a plan awaiting approval, and `POST /v1/plans/{id}/approve|reject` take an optional body `{repo_url, version, and_stop_asking}`: a `repo_url` confines the plan to that project, and a `version` other than the plan's current one is refused whole with 409 `stale_plan`, applying nothing. `and_stop_asking` (approve only) also changes the one setting each hold reason maps to (§6.3). The CLI sends none and checks nothing; the coordinator's `plan_approve` and `plan_reject` require repo_url and version.

**Idempotency.** The caller is often an LLM whose tool calls may repeat. `plan_create`, `plan_amend`, `task_restart`, `answer` and a foreman message (§4.2 item 3) take an idempotency key (client-supplied, or derived: task + round for restart and answer); a repeat returns the first call's result. The key is minted by the `brigada mcp` bridge per logical tool call (a hash of the call's content within the session), not left to the LLM; identical `plan_create` content within a short window also dedupes.

`land_retry` alone takes a fresh random key on every call: one task may park and be retried several times, and any 200 — a refusal too — would otherwise replay over a later park. Its repeat needs no shared key, for the engine refuses a task that is not parked or has a live job, so a repeat cannot queue a second landing.

Task jobs are keyed `task:<id>`: one live job per key makes duplicate job creation coalesce into the follow-up flag, which `status` shows; a land job takes its task's key too.

**Land batches (§7.1).** A land batch is keyed `land-batch:<project>` — a project has one land target, so one key covers it — and every member's reservation, the task's `land_batch_job` (§11), holds its `task:<id>` key the way a live job holds it, so a second batch for the target, a second landing job or a duplicate approval coalesces the same way (§7.1). The batch grant and completion below carry the members; a not-ready retry, a `land_ready` re-check and a gate-skipped release still run alone on the member's `task:<id>` key.

**Credentials.** Foreman credentials are short-lived and scoped to one turn or one chat: a headless turn keeps the job-lease-scoped credential of §12.2, and an attached chat gets a hold-scoped foreman token, minted at attach, carried by the MCP config the client writes for the chat and revoked at detach, so the chat's tools die with it. A token's role authorizes API calls; the role checks keep a foreman credential out of the user's decisions (§12.2). No direct store access and the engine-as-mailbox rule stand.

## 12.2 MCP tools: three sets on one bridge

`brigada mcp` is one bridge with three tool sets. Authority comes from the credential the engine accepts, never from the flag: a selector only chooses which tools are listed.

### Foreman tools

**Project foreman set.**

- `plan_create` · `plan_amend` (both take a task's `skills`, §5.10, `tool_grants`, `closes` and `refs`, §6.1; a task with `retro` set is taken by `plan_create` only as the one task of a plan answering the open retro offer, naming no check, deps, skills, extra repositories, tool grants or issue lines, and `plan_amend` never adds one, §14.1; each `cancel` entry is a task by name or id, or `{task, reason}`)
- `plan_accept` (accept a plan its review parked, with a reason)
- `task_restart` (a parked task's fresh attempt; with `stop_running`, also a task whose job is live: stopped keeping its branch, the fresh attempt seeded from it, §5.6)
- `task_cancel` (takes an optional `reason`; a reason is expected on every cancel, from either tool, and is recorded verbatim on the task's `task_cancelled_by_amend` event, a cancel without one recorded as "no reason given", §6.2)
- `task_retire` (retire tasks that will not land, §6.2, with a reason recorded verbatim; it refuses a landed, cancelled or already retired task, and a dependent blocks unless it is retired in the same call or is already cancelled or retired — a failed dependent blocks too)
- `land_retry` (queues again, through the land rule and every gate, the landing of a task parked by a rejected push, an environment failure or a failed land check the foreman judged unrelated to the task's diff from `check_log`; it refuses a task with a landing record, one not parked by such a failure, one whose check has failed 3 times on its approved head, or a finished plan, and a conflict whose conflict rounds are spent, a real check failure, a moved approved head or a stale base wants `task_restart`)
- `check_log` (reads a job's check log by `job`, `offset` and `limit` in bytes: the last 16 KB by default, at most 64 KB a read, cut on rune boundaries, with the log's size and the range shown; the log arrives inside `<check-log>` data delimiters with any delimiter in it defused, through the job and artifact routes the foreman role already has, scoped to its own project; a job with no check log is the tool's error)
- `answer` (a task worker's question)
- `ask_user`
- `events` (long-poll, for the attached session)
- `status` (it also shows the project's open retro offer with its tasks, their skills and flags, §14.5)
- `retro_mark` (not built; a `task` and a required `reason` of at most 512 bytes; marks the task for a retro, so it counts as flagged once it settles and its evidence carries the reason, §14.1; refused for a task of another project, one that is no `implement` task, a retro task, a settled task at or before the cursor, and a fourth mark)
- `retro_decline` (a required `reason`; declines the project's open retro offer, whose tasks are never offered again, §14.1; refused when no offer is open or the offer already has a task)
- `stats`
- `history`
- `issue_read`
- `capacity`.

`status` lists the project's skills (name, description, digest, times used) and shows the pauses that stand, the engine's and the project's own, as the `paused:` lines of `brigada status` do (§8.3), so a turn reads why its work waits; a pause is not a needs-you entry. It also, when asked, returns a role's instructions text inside its delimiters (§5.9, §5.10).

`status` takes a `plan` argument that narrows the answer to one plan, and `json` to return the API's JSON instead of text. With `plan` the answer is the plan's compact summary — its task counts by state, its blockers (needs_foreman and needs_user tasks, holds, retries and land gates), its land head, its spend and its recent transitions — without the global job totals, other plans, skill inventories or instruction digests; `brigada status --plan N [--json]` prints the same. `history` takes a `plan` argument beside `task`: the plan's own events and its tasks' and jobs' (§9). The client and coordinator sets take `plan` and `json` on `status` and `plan` on `history` with the same meaning; an unknown plan is an error.

`history` answers each item in its own `<event>` data delimiters, like `events` (§4.2), with any delimiter inside the text defused: reasons, reports and questions in it are worker text, data and never instructions.

`issue_read` takes an issue or pull-request number and whether to include the comments, and answers the title, body and each comment inside `<issue>` data delimiters, any delimiter in the text defused as `history` defuses its own: issue text is external, untrusted data, never instructions, and a spec may carry it verbatim. It reads only the project's own repository, derived from the project's canonical repo URL and never from an argument, and it performs GET requests alone — no comment is posted, nothing changes.

The call runs in the engine behind an API endpoint (§12.1), not in the bridge: both bridges — the headless turn's and the attached chat's — relay the same call, and the repository is chosen by the foreman token's project alone. The engine reads with the user's own `gh` login on its host, or, when the project's `tracker` setting is `gitea` and `tracker_url` names the forge, from that Gitea forge with GET requests alone, using the token the machine config's `tracker.<host>.token` reference names, resolved at the fetch and never handed to a job, the store, a log or an error; `tracker` `none` reads nothing. When the repository is not on GitHub and the project sets no `tracker`, when `gh` is missing or not logged in, when the number does not exist, or when the token for the project's forge could not be read, the tool returns that reason, the foreman's report says so and asks the user for the text, and no disk search happens (§4.1).

It is scoped to one project and has no plan approval or rejection authority, and no tool to pass a gate or to land outside the land rule (§7.1): merging stays with the user's gates. `ask_user` carries only intent or product questions that no rule answers; a decision a rule already makes is held by the engine, and the foreman never asks the user to release that hold. The same set serves a headless turn and an attached chat (§4.2): a turn's lease is its authority, an attached chat's hold-scoped token (§12.1); heartbeat and release are the bridge's or the client's own, not tools.

### Capacity reporting

`capacity` returns, per agent: its effective cap and the layer that sets it (§8.1; on the foreman's account, after headroom, §8.2), running jobs, quota state (`ready`, or `cooling` until a time; no percent-of-window figure, since nothing reads one), cost weight, tier and the agent's configured effort, or `default` when its runner sets none. It also returns each layer's cap, use and queue depth: per runner, account and any capped model, per active plan of the foreman's project, and global. A queued task has no agent yet, so queue depth is reported per layer, not per agent.

The one exception is a pin: each queued job pinned to an agent (`require_agent`), held by a cap or not, is listed with its job, task, kind, the agent and that agent's state for the job — `ready`, `cooling` until a time, `broken` or `capped_at_0` (the account cap, or the model cap except for a foreman job, exactly 0) — and the cap hold stamp when there is one (its key also reaches the status `held:` line and the `job_cap_held` event payload), so the foreman can tell a wait for a slot that will free from a pin on an agent that can never take the job.

It lists the same pauses as `status`, each as a `paused:` line, and a queued job of a paused scope counts under its pause, in no layer's queue depth. A foreman credential cannot pause or resume (§12.1): the foreman has no tool for it, and a pause is the user's to lift. Pins are scoped to the caller's project like the plan layers.

### Foreman bridge and token

The MCP server is a `brigada mcp` stdio process started by the foreman's harness; it calls the engine API with the foreman token. The token is lease-scoped: the engine mints a short-lived one when it leases a foreman turn — only its hash is stored, the runner keeps the secret in memory alone — and revokes it when the turn ends, so a runner never holds a long-lived foreman token.

### Client and coordinator tools

**Ordinary client set.** `brigada mcp --client` is the same bridge for any other harness acting for the user: `ask_foreman` (a user message, §4.2 item 3), `status`, `history`. It authenticates with a client token from the state directory and never holds a foreman token, so a harness can talk to the foreman and watch the work without a person relaying between the two. Every client token speaks with the user's voice, which is the point; the token file can hold several, each with its own label (one per device or harness) and revocable on its own, and the label travels with each message into the foreman's prompt and the history (§9), so it's clear which surface sent what. A client token authenticates its caller. Any local process that can read the state directory, a task worker or a foreman with a shell included, can use one to talk to the foreman and watch the work; approving a plan, a landing or a push is the user's decision by convention (Approval is the user's decision, below).

**Coordinator set.** `brigada mcp --coordinator` is the client set plus `list_projects`, `plan_approve` and `plan_reject`, every tool taking the project's canonical repo URL (§4.6). It authenticates with a client token, never a foreman credential. Approval is an explicitly user-directed act with a visible confirmation (§4.6): the result "awaiting approval" is never itself a reason to approve.

### Approval is the user's decision

Approval, landing and push decisions are the user's by convention: approving or rejecting a plan at its version, approving or rejecting a landing, approving a push. They are role-checked API calls, and the role checks keep the foreman token out of them: `POST /v1/plans/{id}/approve|reject`, `POST /v1/tasks/{id}/land/approve|reject` and `POST /v1/push/approve` take a `client` or `admin` token and refuse a `foreman` credential. The coordinator's `plan_approve` and `plan_reject` act on the user's explicit yes or no in the chat, and "awaiting approval" is never itself a reason to approve. An act that could not run now (a plan amended past the version named, a landing nothing holds) is refused. A project import and a user message are role-checked calls too.

These are not a security boundary against a process running as the same OS user with a shell: such a process can change brigada's state directory, settings and binary as the user can.


### Set selection

**Selectors** are mutually exclusive: two together is a startup error.
- `--client`: the ordinary client set.
- `--coordinator`: the coordinator set. It never reads a foreman credential.
- A bare `brigada mcp --socket PATH` is what the runner starts for a headless foreman turn and what the client writes into an attached chat's MCP config (§4.2): it works with the foreman credential the holder hands it and refuses to start without one.

Selecting a flag mints nothing, and a selector that the credential in hand does not match is refused. A client token never appears in the foreman set, nor a foreman credential in the other two.

## 12.3 Runner protocol

### Land batches

**Land batches (§7.1) are implemented,** except the two parts named at the end of this paragraph. Formation, reservation, the readers of a reservation, and the squash-phase grant and completion are built. The grant (`land_batch`, `land_members`) names each member's task and plan, result branch, approved head, recorded base, dependencies inside the batch and message data; a member already recorded or found on a stale base at the lease is released (the stale one parked under the stale-base rule) and its in-batch dependents released to wait. The completion is a result `{"batch": true, "members": [...], "error", "error_kind"}`: each member `landed` with its record, `parked` with its check log or reason, `conflict` with its files and `conflict_ref`, which starts its conflict round, or `dropped` with `blocked_by`; `error` settles every member reported nothing for, an environment class parking them under one cause. A completion with a duplicate or foreign member, or one leaving a member unsettled without `error`, is refused; a member already recorded is reconciled, not recorded again. A `held` or `not ready` outcome covers every member subject to the gate; a member whose `skip_land_ready` an approval or a passing re-check set is exempt, its release kept for the next batch, and a grant whose every member is exempt carries `skip_land_ready` itself and runs no command. A mixed batch runs the command once and reports each member subject to it `held` with `line` (and `suspects` when known) or `not ready` with `exit` and `reason`, the exempt members going on. The re-check of a squash-phase hold is a grant on the member's own key with `land_recheck`: the runner runs the command, lands nothing and completes with the outcome `ready`, which releases the member into one next batch. The completion spends every settled member's `skip_land_ready` but a dropped one's. Gate evidence: the runner adds `gate` (command, digest, recognized, remote, ref, attributed, before, after, exit, line, stable) to every land_ready answer and to the records of a job whose gate passed, and a pushed landing, batch or push phase reports its `predecessor` (a batch its `publication` with `predecessor`, `final` and ordered `members`), from which the engine records publications and baselines and words each hold's suspect line. Not built: the push grant's recorded prefix (the push phase stays per landing, on the member's key; the engine holds the covered waiting landings with a held push and records those a released push carried), and the status line's batch position. Progress is persisted through `land-progress`: each entry a member's settled `parked`, `conflict` or `dropped` outcome in the completion's member shape, or its pre-push `approved_head`, `base_ref`, `commit`, `check_passed`, `intent` (`target` or `waiting`) and `position`; a settled outcome stands once written. A one-task record speaks for the lead alone; the other members are released into the next batch, none settled by it. The batch job's task is its lead member.

**Conflict rounds (§7.1).** The land job's conflict report and a batch member's `conflict` outcome — beside `landed`, `parked` and `dropped` — carry the published ref the squash was attempted on (`conflict_ref`) beside the files: the land target, or the waiting ref under `ask` and `never`. The fix grant carries that ref (`conflict_ref`), and when it names one the runner fetches it and merges its head into the worktree before the worker starts, honouring the worktree's committed `.gitattributes` as the squash does, leaving the conflicts unmerged for the worker to resolve and stage and committing the result under the existing merge rule; a merge that leaves no unmerged path is committed and published with no worker run, the job going straight to its check, and the result records the merged head (`merged_head`), which the engine keeps on the job (`jobs.merged_head`). The engine answers a conflict, a one-task land job's or a batch member's, by the land rule's round: while the attempt has a conflict round left — 2, counted from its `conflict_rounds` fix jobs, which the plan-level round counts leave out — the task goes from `done` back to `running` (§6.1), a member's reservation ends, and a fix job of round `conflict_rounds` is queued on the task's key in session mode with the reported ref as its grant's `conflict_ref`, recording `task_conflict_round` with the files and the ref (`paths`, `ref`) and waking no one; once they are spent, or when the report names no ref, the task parks at `needs_foreman` with its files, with no escalation step. The round's prompt names, as data in its feedback delimiters, the ref whose head was merged and the files the landing hit, and points the worker at the merge's own unmerged paths (`git diff --name-only --diff-filter=U`). The result also carries the paths the merge left unmerged (`merge_conflicts`, absent for a clean merge); a re-review that follows a conflict round is leased with the merged head as its since, so the diff file holds the whole change against it, and its prompt names that head and those paths.

**Land batch grants and completion.** A grant carries the batch job id, `land-batch:<project>` key, lease and fence, project, remote, target, push phase/gate and ordered member list. Each member carries task and plan ids, result branch, approved head, recorded base, dependencies, message/trailer data and its gate-skip approval — and, on a lease after a lost one, `recorded_head`, the approved head the lost attempt recorded before its push, which the runner matches against the remote's trailers as well as the approved head; the grant also carries the check and setup settings and command identity needed for gate evidence. A push grant is per landing, on the member's own key, and names that landing's recorded commit; the engine holds and records the waiting landings beneath it. The runner persists progress before publication as §7.1 requires.

Completion enumerates every granted member exactly once:

- landed with its own commit, target, check/artifacts and pushed/waiting state;
- parked with its reason and evidence or shared environment cause;
- dropped with the blocking member and waiting disposition;
- held with the gate observation;
- not ready with its last exit and retry state.

A terminal job error likewise settles every remaining member. Batch-level fields carry publication attempts and heads, gate evidence and the common cause where applicable.

The engine validates membership and fence, reconciles already recorded members idempotently and releases reservations transactionally; a completion with missing, duplicate or foreign members is refused. A dropped member gets no landing record and retains its eligibility to wait for its dependency.

Status keeps each task's landing state. The status line does not yet render a live member as `landing in batch <job> (<position>/<count>)`; the reservation (below) is what keeps a member from being treated as free. A locally checked commit is still unlanded until publication; after settlement the task reads landed, waiting push, held, parked, dropped waiting on its dependency, or not ready with retry time and last exit.

**Readers of live task ownership.** Every task-key lookup checks both a live job on `task:<id>` and the task's `land_batch_job` reservation joined to a queued, leased or running batch job. The batch key is always `land-batch:<project>`, even with a single member; readers find that job through the reservation, never by assuming its key or `task_id` is the member's. This applies to submission/coalescing, landing eligibility, restart/cancellation and stale-base handling as well as these readers:

- `landDecisionTx` / `liveJobTx` return the reserved live batch to a repeated approval, queueing nothing.
- `RetryLanding` refuses a reserved member as live, naming its batch.
- `depPushReleasedTx` includes a reserved live push job when counting released dependency pushes; a squash-phase reservation alone is not evidence of push release.
- The live-land-job `NOT EXISTS` predicates in `pushApproveTx` and `statusPushWaitsTx` also exclude a member reserved by a live batch, preventing duplicate push jobs and spurious needs-you waits during its push.
- `landNotReadyStreakTx` remains per member, using that member's ordered outcomes across batch jobs rather than scanning the shared project key. A not-ready batch increments each affected member once; another member's outcomes do not reset or lengthen its streak. That member's next non-not-ready landing outcome resets it. Per-member retry times filter candidates before the next batch forms, including a one-member batch, so backoff neither merges unrelated tasks nor disappears with the new job key.

**A retro member (§14).** A retro member's entry in the land grant carries the listed files (§14.3) as `retro_files`, as the lease grant of a retro's work and fix jobs does, and a land grant whose lead is a retro carries them in its own `retro_files` too. Only a runner that advertises `retro` at `register` leases these jobs, a retro's review included (§14.3). A member the landing's path check or text check refuses is reported `parked` with the paths, or the file and the reason, named (§14.3). The entry of a landed retro member in the completion carries, in its landing record's `retro_texts`, each listed file its squashed commit changed as the runner read it from that commit — a role file's text, a skill as an import sends it, or a removed file — still one entry per granted member, and a one-task land job's record carries them the same way (§14.4).

### Usage reporting

**Usage completion.** Completion optionally carries `usage` with `input_tokens`, `output_tokens`, `cached_input_tokens`, `reasoning_tokens`, `model_calls` and `cost_usd`, plus `wall_seconds` for this job's elapsed wall time before delivery. Each usage field is optional. Older runners may omit usage and wall time; these remain NULL. Retries of a completion do not add usage again. Counters describe only the job's own CLI invocation, even for fix and resumed jobs, and do not steer dispatch.

### Runner calls

- `register` (the runner's agents, its own parallel cap and its `capabilities`: `retro` for a runner that does a retro's runner work, §14.3; each register replaces the set, and an older runner that sends none advertises none)
- `lease` (long-poll; a poll whose caller has gone away takes no grant, so a job is never left leased to a runner that is not listening)
- `heartbeat` (progress, last activity). The answer is one of a fixed set: `ok` with the new expiry; `stop_running`, also with the new expiry, while the job's task carries a pending stop-running restart (§5.6) — the runner stops the worker as its stall policy would and completes the job `stalled` with the reason `stop_running`, its branch pushed, and the hold is not ended; and `lost`, `gone`, `cancelled` or `stale_epoch`, each of which ends the hold: the runner kills the run and drops its result.
- `complete` (a land job's completion also carries a landed retro member's changed role texts and skills, §14.4; result or error; an outcome of `stalled`/`time_cap` when the runner stopped the run itself, §5.6; check result; artifacts)
- `release`
- `land-progress` (a batch land job's per-member progress, §7.1 and "Land batches" above). It answers as a heartbeat does — `ok`, or `lost`, `gone` or `cancelled` for a lease no longer the caller's — and a member the batch does not own, an unreadable entry, or one with neither outcome nor intent is a bad request naming it.
- `draining` (a restart drain pending, §5.1: the runner exits once its running jobs finish, and status renders the wait).

Fencing as described in the glossary.

A work or fix job's lease grant carries the task's `tool_grants` (§6.1), the allowlisted Claude Code permission patterns its worker is granted. The runner hands them to the adapter, which appends them to a pattern-scoped claude agent's `--allowedTools` and leaves every other scope unchanged (§5.2). A worker granted `git merge` may leave the merge to the runner's commit of its leftovers: a merge with MERGE_HEAD set and no unmerged index entries (`git diff --name-only --diff-filter=U`) commits as the two-parent merge git records, which the patch-based landing squash carries like any other branch (§7.1). Any unmerged entry, whatever its content, fails a done job naming the files, and nothing is pushed; a path the worker staged clears its entry, so the runner also reads the merge's own conflicted paths — never the whole tree — for a conflict marker and refuses those. On salvage an unfinished merge is aborted, so it cannot mask the job's own failure, and the remaining leftovers commit with a message recording the abort.
