# 8. Dispatcher

## Job usage

**Per-job usage.** Each job records the usage its own CLI invocation reports: input, output, cached input and reasoning tokens, and US dollars when supplied. Input means all input, cache reads included, and cached input is the cached part of it, so the columns mean the same for every adapter: Claude's result usage is counted once, with cache reads and creation added to its input; Codex input already includes the cached part; opencode reports input without cache reads, so the adapter adds them.

Each job also records `model_calls`, the model requests the CLI reported: Claude's `num_turns`, one per Codex turn, one per opencode step and one per kimi assistant message with usage. Calls is the unit for plans that limit requests per time window. Codex turn usage and opencode step usage are summed.

Missing or malformed counters stay unknown (NULL), distinct from reported zero. A fix round and a resumed session are separate jobs: totals are never carried or subtracted across jobs. Wall time is recorded with completion.

Stats sum known counters per agent and class from every job, including work, fix and review, and show cost per success in dollars when any dollar cost is known, otherwise in tokens. Unknown jobs do not contribute to sums; no successes means no cost-per-success. These measurements do not steer dispatch; the plan budget (§6.3) is the one rule that reads them.

## Agent selection

- **Eligible:**
  - the adapter supports the class
  - family rule for reviews (`review.family`, §7: the family groups within the capability floor under `prefer` — cross-family then same-family at the asked tier, then cross-family then same-family at a higher tier, then the author's own agent — each eligible only when no agent of the group before it is available, or only another family under `require`)
  - the job's agent exclusions (§3, §7): an agent in its `exclude_agents` set — the agents that failed its logical attempt, carried forward and appended on each retry — never takes it, and the exclusion holds for the whole attempt, never lifting
  - agent `ready` (not `broken`, not `cooling`, not quarantined on the job's class by the reliability cooldown below)
  - account not cooling
  - session affinity (a resumed session stays on its agent and runner — a continuing task's first work job (§6.1) is placed the same way a fix round is: session mode, pinned to the dep author's agent, its key's session row seeded with the dep's session id so the affinity holds the runner)
  - the agent's tier is the task's effective tier, with the fallback below; for a review job it is the review tier: by default one tier below the task's effective tier, per §7, and then the same fallback.
- **Cap room:** an eligible agent is picked only if every concurrency cap on its path has room (§8.1). Caps shrink the set of eligible agents with room, so a task whose best agent is cap-blocked goes to the next-best agent with room; it waits in the queue only when no eligible agent has room, and that never parks it. **Parking** means no agent is eligible with caps ignored.
- **Score:** per (repo, class, agent): a success rate with a prior, where success = check passed and review approved within the rounds. Defaults for a cold start. `stats` shows it with its confidence. The record is counted per skill count as well (§5.10): `stats` rows are per (agent, class, skills) and each row's rate comes from its own attempts, while the dispatcher ranks on the sum over skill counts. On the review class, success is answering the contract: a substantive approve and a substantive changes verdict both count as successes, while a stall, a missing or malformed verdict and an approve without substantive findings count as failures. Quota, auth, setup and infrastructure failures are availability events and never touch the record.
- **Ranking.** Within the served tier, each eligible agent draws p from Beta(successes + 0.5, failures + 0.5), its outcome record for the job's (repo, class), and the agents rank by `weight / p`, lowest first, where weight is the configured `cost.<harness>/<model>` (defaulting to the tier, §8.1). This is Thompson sampling with a cost: a thin record draws widely, so a weaker or newer agent keeps being tried without a separate exploration share, and a clearly better record beats a slightly cheaper agent most of the time.

  A weight of 0 ranks before every positive weight; among zero weights the higher p goes first. A zero weight bypasses nothing: the exclusions, the capability floor and the class quarantine all run before the ranking, so a free agent they hold out never wins a lease. Exact ties break by a further draw, never by agent id alone. The draws come from the engine's injectable uniform source, so tests stay deterministic.

  Cap room then walks the ranked order and takes the first agent with room. A job pinned to an agent (a fix round) is not ranked, and the automatic restart's pick shares the same sampling. The decision record is one `job_agent_picked` event per pick, the whole decision: the pick (`sampled`, `pinned` or `resumed`); the chosen agent's sampled score and configured cost weight; every candidate's weight and draw in rank order; the requested tier and the tier served; for a review, the `review.family` policy and the resulting placement, and the preference fallback taken; an explicit pin or a resumed session; the retry exclusions in force; and every candidate the placement dropped with the reason it was dropped — class, family, exclusion, a zero cap, the tier floor, health or cooling — while the agents passed over for cap room are named on their own, as a held job's `job_cap_held` event names the layer that made it wait. A pinned lease draws nothing and is recorded as `pinned`. Sampling never sends a task to a lighter tier; the asked tier is a floor the fallback below never crosses.
- **Quota:** limit-hit errors cool the agent's quota scope — every agent sharing it, across accounts; the account when the agent has no scope — until its window resets. Concurrency caps and foreman headroom keep their account grouping. The `agent_cooling` event names the scope beside the account, and status, the capacity view and history name the scope; Codex's reset time is read from its own limit message (`try again at …` in the machine's local zone, or `try again in …`), qwen-code reads either `quota.reset_at` or its message's relative `reset in …` span, and a reset beyond eight days is suspect and capped there. A spent balance — dsh's HTTP 402 `Insufficient Balance`, or qwen-code's HTTP 402 `billing_error` with no future `quota.reset_at` — is the same quota with no window at all: no clock resolves it but a top-up, so it cools to the cap, and `brigada agent reset` lifts it once the account is funded. The limit errors are the only quota signal: nothing reads CodexBar or a percent-of-window figure.
- **Health:** repeated failures, auth errors, a rejected model or a dead runner → `broken(reason)`. The failure streak counts terminal completions that failed on the agent whatever the job kind — work, fix, review or foreman; a failed setup (§5.7) or an infrastructure failure (§5.1) is the environment's or the runner's plumbing, not the agent's, and never advances the streak. The four reasons recover differently.
  - `model rejected` is the provider refusing the agent's model — a 400 `invalid_request_error` saying the model is not supported for the account or does not exist, as every adapter's classifier reads it into the `model` error kind: the agent stays out, is never probed, and its reason carries the provider's words. Only `brigada agent reset` or removing the agent clears it; its needs-you line names the model and the error and always points at `brigada agents`, where the user checks whether the model is still offered.
  - `repeated failures` is self-healing: a few minutes after the agent was marked broken the runner, on the engine's instruction over the runner protocol (§12.3), runs a cheap probe of the agent's CLI — the same kind of check `brigada init` uses to see that the CLI answers — and a passing probe clears the broken state with an event; a failing one waits longer before the next probe, the delay doubling and capped.
  - `auth` is never probed: it stays broken until the user fixes the login and `brigada agent reset`.
  - `runner stale` clears the moment the runner is seen again (a register or a lease poll). A missing heartbeat while the engine itself was asleep proves nothing: the sweep's suspension rule (§13) restarts the stale window from the wake, so a runner that slept with the engine keeps its agents.
- **Reliability cooldown:** repeated contract failures on one class — for a review, a stall, a missing or malformed verdict or an approve without substantive findings — cool the agent on that class alone. The first failure only counts a streak; the second consecutive failure starts a short window (2 minutes) that doubles with each further consecutive failure, capped at 30 minutes, and a substantive verdict resets the streak, the window and the backoff step. The state is per agent and class (`class_cooldown`, §11), beside the account's `cooling_until` and the outcome record's attempts and successes, which keep their own meanings. A quarantined agent never wins a lease — whatever its cost weight — yet stays visible to the cooling hold and the park reasons: a job whose qualifying agents are all quarantined waits for the earliest expiry, like any cooling wait, and the hold names the agent. `brigada agent reset` lifts the cooldown with the agent's other cooling.
- Every decision is recorded with its reason ("why this agent"), and every wait with its layer (§8.1): `brigada history --job N` words the pick and the hold for the operator (§9).

## Tiers and escalation

**Tiers.** Each agent serves one tier, from brigada's tier table: rows of model-line words per family, beside the family table (§7's detection), each row applying only to models of its family, the family the harness serves when the name alone does not tell it. Anthropic's `fable` and `opus` segment prefixes, and OpenAI's, Moonshot's and DeepSeek's whole `pro` segment and OpenAI's `astra`, are heavy; Anthropic's `haiku` segment prefix and OpenAI's `luna` are light, as are the whole `mini`, `nano`, `flash`, `lite` and `free` segments of any family; any other model is standard, a CLI default and a model of unknown family included. Heavy rows win. A word outside its family's row carries no tier: `pro` of another vendor, `max`, `ultra` and a `highspeed` serving leave the model at the tier of its line.

The config override `tier.<harness>/<model>` (same shape as `cost.`, §8.1) corrects the table for every agent of that harness/model, as `cost.` does. Because the tier is an attribute of the agent, like effort, the outcome record keeps its key (repo, class, agent); records earned under one tier stay attached to the agent when an override changes its label. `stats` and `capacity` (§12.2) show the tier beside each agent.

A retro's jobs (§14.3) are placed and scored as an `implement` task's and add nothing to the outcome record: neither the retro's end nor its reviews are counted.

- **Fallback** (cap-0 rule): a task whose tier has eligible agents that are all cap-blocked waits in the queue (§8.1): a cheap wait beats a heavier model. A cap that is merely full waits, but an agent whose model cap or account cap is exactly 0 — or whose account is headroom-zeroed for a task job (§8.2) — can never run, so it counts as unavailable: a tier whose agents are all capped at 0 falls back as if it had no ready agent.

  Such an agent is never a placement candidate either: not for a ranked pick, an automatic retry's pin (§3), a review's family group or the cooling hold (§8.1), so a job is never cap-held behind it. An agent that is cooling is unavailable too, whatever the distance to its reset: a tier whose agents are all cooling — minutes or days alike — counts like one whose agents are all broken, and falls back as if it had none.

  A tier with no registered agent, or whose agents are all unavailable, climbs to the next tier up. The asked tier is a floor: the climb never steps down, so a task whose tier and every higher tier have no available agent waits for one rather than running on a lighter model. Within the tier it lands on, the usual cost/score ranking picks.

  This holds for work, fix and review jobs alike, with the family rule for reviews applied within the floor: under `prefer` a same-family reviewer on the tier asked for is taken before a cross-family reviewer on a higher tier, and a cross-family reviewer on any runner beats a same-family one on the polling runner at the same tier; the family groups and the climb never cross the floor. A cap-full preferred family falls through to another family group at the same tier under `prefer`, never under `require`.

  When no tier at or above the floor has an available agent but some are cooling, the job waits for the earliest reset among those tiers, never a lower one's. A job pinned to its agent (a fix round on the author's session) is not moved and waits for it. The decision record names the tier asked for and the tier served.

  A cooling wait is bounded and visible, never a silent multi-day hold. The job holds for the soonest reset among the floor's cooling agents — its `held:` line names the agent and the reset — and the sweep parks it once it has waited past the cooling-wait bound (six hours by default), with a needs-you line naming the soonest-cooling agent, its reset and the bound. A quota reset days away is a park the user sees, not a hold that runs on unseen.
- **Escalation:** a task climbs a ladder of effort, then tier. The task carries an effective effort beside its effective tier, starting as its own effort (possibly empty); the lease resolves the job's effort from the effective effort, then the agent's explicit effort, then medium.

  When a task's check or review rounds are spent, or a worker ends with the result-block status `failed` (§5.4), and the retry rules of §3 (the transient retry, the quota re-dispatch, the automatic restart) have declined or are spent, the engine first retries on the same tier with the effective effort one step up — low → medium → high, starting from the resolved effort, never stepping to max — with the event `task_effort_bumped` (old and new effort, the reason). Only when the effort is already high (or max) does it raise the effective tier one step, with the effective effort reset to the task's own, and the event `task_tier_bumped`. Each step queues a fresh attempt as the quota re-dispatch does (§3: the next `-r<n>` branch, the previous job's summary carried, counted toward the restart cap on every step); neither event wakes the foreman.

  A run that ended without a readable result block may be the runner's fault, so it takes the effort steps like any failure but never raises the tier: a no-result at high effort goes to the foreman with the reason. A job that failed for a transient reason (quota, auth, a lost runner) belongs to those retry rules, never to escalation.

  The task reaches the foreman (`needs_foreman`) only at heavy and high effort, or when its attempts are spent. A stalled worker still always goes to the foreman.

  The foreman may change the tier or effort again with `plan_amend`'s `retier`: a new effort sets the effective effort with it, and a tier change resets the effective effort to the task's own.
- **Review tier and effort.** A review job asks for the review tier and runs at the review effort, not the task's: the task's `review_tier` and `review_effort` if it has them, else the engine default of `review.tier` (`below` the task's effective tier, or `same`) and `review.effort` (default `medium`), as §7 describes. The tier choice, the candidates and the lease's effort resolution read them for every job of kind review, the retries and resumed re-reviews included; the escalation ladder above moves only the task's own effective tier and effort and never a review's. The cooling fallback and the retry exclusion work as for any job, on the review tier asked; a review's retries are bounded to three distinct agents per logical attempt (§7), and exhaustion parks the task.
- **Effort** (§6.1) is per job: the runner passes the task's effort to the adapter, so two jobs on one agent may run at different levels. It is not a cap layer (§8.1).

## 8.1 Concurrency caps

**Layered caps.** A job may start only if every layer has room; the effective capacity is the minimum across the layers:

- **Runner:** max parallel jobs per runner, for the host's CPU, memory and parallel builds and tests. The runner advertises its own cap when it registers; the effective runner cap is the smaller of that and the config's.
- **Account:** max parallel jobs per adapter account, for the vendor's session and rate limits; parallel sessions also drain the 5-hour window faster.
- **Model** (optional): a per-model cap, such as 1 for a heavy model.
- **Plan:** max parallel tasks per plan, because tasks touching the same files end in merge conflicts. A task counts while it has a live job (`running` or `reviewing`, §6.1).
- **Global:** an overall ceiling for the engine.

A task job (a task's first run, a fix round or a review) that cannot start because some layer is full waits in the queue, oldest first, and starts when a slot frees; it does not park (§3) and does not notify the user. Its `held:` line in the status names the layer and the instance that had no room — the account label, the model name or the plan id — while a global hold names none.

**A cap of 0 is not a full cap.** A model or account capped at exactly 0 never has room, so waiting on it would wait forever: an agent on such a path is never a placement candidate — not for a ranked pick, an automatic retry's pin (§3), a review's family step under `review.family=prefer` (§7) or the cooling hold — and no cap hold is stamped for it. An account headroom-zeroed for a task job (§8.2) counts as capped at 0 the same way, across tier serving, placement, continue placement (§6.1), the holds, the pin park reason and the capacity pin state. The exemptions are the cap gate's own: a foreman turn ignores the model cap, so a model capped at 0 still takes foreman turns, while an account capped at 0 takes none; headroom never applies to a foreman turn.

A job pinned to such an agent has no candidate, an unmet placement rather than a hold, so the queue TTL parks it with a reason that names the pin and the layer, for example `queue TTL exceeded: job pinned to claude/claude-fable-5-1[1m] (capped at 0 at the model layer); no runner leased the job within 10m`. A cap that is merely full still waits.

**The foreman is never starved.** A foreman turn's lease is gated by the runner, account and global caps alone, never the plan or model caps; once running, it counts in the usage of each layer it sits on, its model's included, so it takes a model slot from that model's task jobs. A pending foreman turn outranks every queued task job at each of those layers: the next slot that frees on its path goes to it. Its wait is therefore bounded by the running jobs' class time caps (§5.6). An attached chat (§4.2) is not a job, but it is a live session on the foreman's account: it counts toward that account's cap while held, without ever waiting for room, so the dispatcher starts no new task job there until there is room again.

**A turn whose pair no agent offers waits, and a switch carries it.** A foreman turn the engine submits records the project's harness and model as they stand then, and that pair is its placement constraint: only an agent offering exactly it takes the turn, and it is never handed to another model (§4.1). When no registered agent offers the pair — a line left out of the agents file (§13.1), a runner started with fewer agents — the turn waits rather than fails: the sweep stamps it with the `no_pair` layer on every pass, so the queue TTL never runs on it, `brigada status` lists it as held and names the pair, and the turn is taken once an agent offering the pair registers. While it waits it is the project's live turn: events and messages that arrive stay pending and an attach finds the foreman busy (§4.2), so the foreman does nothing until an agent offers the pair or the foreman is switched.

A waiting turn follows the project's foreman. When a project's foreman harness or model changes (§4.1, §4.4), every queued foreman turn of the project that records a model takes the new pair in the same transaction, whatever pair it was submitted on. A turn that is leased finishes on the pair it was leased with; one that returns to the queue instead — its lease lapses, or its runner gives it back — is requeued on the pair the project holds then. In both the pair is the user's own later choice, not a fallback. A turn whose pair changes keeps its prompt, its events and its place in the queue, gets a `foreman_turn_moved` event naming both pairs, and keeps a `no_pair` hold only while no registered agent offers its new pair. From then on it is a turn of the new pair: a model change on the same harness keeps the session and a harness change starts a fresh one, as the switch provides (§4.2). `brigada project foreman` names each turn it moved. A turn submitted on another harness with no model recorded stays unresolved.

**A retro's job waits for a runner that knows retros** (§14.3). A retro's work, fix, review and land jobs lease only to a runner that advertised `retro` at registration. While no registered runner did, the sweep stamps them with the `no_retro` layer on every pass, as it does a turn with no pair, so the queue TTL never runs on them and `brigada status` lists them as held with that reason; the first register that advertises `retro` lifts the hold and restarts the TTL clock.

Each agent also carries a **cost weight**, a relative cost the user sets, defaulting to the agent's tier — light 1, standard 2, heavy 3 — which the foreman sees through `capacity` (§12.2) when it chooses which tasks can wait for a cheaper agent. The dispatcher uses it too: agents of one tier rank by `weight / p` (§8), so a dearer agent is picked less often, and a weight of 0 makes an agent free, ranked before every paid one.

**Effort and caps.** A task's effort (§6.1) is not a layer: a `max` job and a `low` job on one agent share that agent's caps. A high effort drains the account's window faster per job.

**Defaults set by init.** Init asks one number, tasks at once (§13.1), and writes it as `caps.global` and the runner's `--max-parallel`; the account caps come from a per-harness default table (claude 3, codex 2, kimi 1, opencode 2, dsh 1), each clamped to that number and shown in init's plan block; `caps.plan` is set to 3. A cap key the config already names keeps its value — the plan names each kept and each changed value — except `caps.global`, which an explicit tasks-at-once answer replaces, and every key when `--overwrite-config` is passed.

A saved agent line the run's answers do not replace stays and the runner serves it: an interactive run's questions replace every saved line of each CLI asked about, while `--agent` replaces the harness and model pairs it names. Unset `--max-parallel` still means one job at a time. `brigada config` shows the config file to edit afterwards; the engine reads caps when it starts.

**Config example.** Conservative per-adapter defaults are set in the engine's config file:

```
caps.global = 6
caps.plan = 3
# a runner may advertise its own (--max-parallel); the smaller wins
caps.runner = 4
# per account label
caps.account.claude = 3
caps.account.codex = 2
caps.account.kimi = 1
caps.model.<heavy-model> = 1
# cost weight per agent, defaulting to the tier (light 1, standard 2, heavy 3)
cost.<harness>/<model> = 2
```

Comments go on their own line; the parser does not strip trailing comments.

## 8.2 Foreman headroom

The foreman's session uses quota on its own account, so task workers must not drain that account and leave the foreman `limited` mid-plan (§4.4). A task job — work, fix or review — on the foreman's account sees an account cap one lower than the configured cap, never below 0 (`max(cap − 1, 0)`), so one slot stays reserved for the foreman even while no foreman turn runs. At an account cap of 1 that is 0: task workers never run on the foreman's account. Such a headroom-zeroed account counts as capped at 0 for task jobs (§8.1) across tier serving, placement, continue placement, the holds, the pin park reason and the capacity pin state, so a task whose tier is served only by headroom-zeroed agents falls back per §8 to a tier with an available agent — or, with none anywhere, is an unmet placement the queue TTL parks — rather than cap-held forever. A cap that is merely full (a configured 2 lowered to 1, say) still waits, and a foreman turn ignores headroom and sees the full cap. The rule is on by default and can be turned off in the config (`headroom`).

## 8.3 Pause

**What a pause stops.** The user can pause dispatch for the whole engine or for one project: `brigada pause` with no flag pauses the engine, `brigada pause --repo URL` one project, as the other project-scoped actions name it, and `brigada resume` with the same scope lifts that scope's pause and no other. A job is paused when its project or the engine is.

While it is paused the lease hands out none of its jobs — work, fix, review, plan review, land, branch sweep and a foreman turn woken by judgment events alike, a turn already queued when the pause begins included — and the engine submits no new headless turn for a judgment event of a paused project: the events stay pending in its inbox.

A foreman turn that carries a user message (§4.2 item 3) still leases, and an attach still joins the session, for the user asking in person is not what a pause holds; such a turn and an attached chat read the pending events as they always do and may consume them, the user being present, and a plan they create is created and waits like any other work, its review job queued. Gate decisions are taken as usual, and the jobs they queue wait too.

Running jobs are not touched: each runs to its end, its result is recorded, and what it queues next — a review, a fix round, a landing — waits. That is the drain: a scope is drained when none of its jobs is leased or running. Runners keep polling and heartbeating and are offered nothing of a paused scope.

**Clocks.** A queued job of a paused scope stays queued — `brigada status` and `brigada top` count it under the pause, never as a `held:` wait for a slot (§8.1) — and the time it was paused does not elapse for it. That time is the union of the intervals in which its project or the engine was paused while the job was queued — each interval from the later of the job's queuing and the pause's start — so overlapping pauses count once and a job queued mid-pause counts only its own wait.

When the job is no longer paused by either scope, its queue TTL, a retry's `not_before` and the infrastructure-retry window of its streak (§5.1) are each shifted by that time, as the suspension rule shifts deadlines past a gap (§13), so a pause by itself never fails or parks a job. A running job's wall-time cap keeps running, and cooling, health probes and the runner-stale window go on as they do unpaused.

**Resume.** Resume lifts the pause and evaluates the held wakes at once, for the projects that neither scope pauses any longer — resuming one project under an engine pause, or the engine over a project's own pause, frees nothing of that project: per freed project, a foreman turn queued before the pause runs with the events it was given then, and the judgment events still pending coalesce into one turn — after that turn, as any event arriving during a live turn does (§4.2) — charged as one wake against the budget (§4.3), and the queued jobs lease in their usual order through the caps (§8.1).

**Storage and stopping.** A pause is stored with its scope, its start and its origin, `user` or `drain`, so it survives an idle exit, a crash and a restart. A paused engine with no live jobs exits on idle like any other: the wakes a pause holds are not pending wake-ups (§13).

`brigada stop --engine --drain` pauses the engine with origin `drain`, waits until the engine is drained, naming the jobs it still waits on, then stops the runner and the engine as `stop --engine` does; interrupting the wait stops nothing and leaves the pause in place.

A user's origin outranks a drain's: `stop --engine --drain` over a user's pause leaves its origin `user`, and `brigada pause` over a drain pause makes it the user's. `brigada start` lifts a pause of origin `drain` — a resume, with its evaluation of the held wakes, whether the engine starts then or is still up after an interrupted drain — and leaves a user's pause alone.

**What shows it.** The events `dispatch_paused` and `dispatch_resumed` record the scope, the origin and the caller, and wake no turn.

`brigada status` prints a `paused:` line per pause with its scope, its start, its origin when it is `drain` and the jobs still draining, and counts the scope's queued jobs under the pause — a foreman turn the lease gate lets through for a pending user message is not held by the pause and is not counted; `brigada top` shows it in a band of its own, apart from the view's own `p` pause, and does not count a paused queued job as held; a pause is not a needs-you entry and raises no notification: the queue holds what a rule or the foreman gives the user (§10), and the user set the pause.

Pause and resume are `client` and `admin` actions of the engine API, as plan approval is (§12.1): a `foreman` credential cannot call them.
