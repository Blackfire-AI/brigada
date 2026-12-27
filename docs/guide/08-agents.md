# Agents, quota and health

## 8. Agents, quota and health

[Back to the guide](../GUIDE.md) · [Previous: Plans, checks and reviews](07-plans.md) · [Next: The record and stats](09-record.md)

A runner offers your agent CLIs to brigada. An agent is one harness (the CLI) with one model. This section says how to offer agents, how brigada picks one for a job, and what happens when an agent can't work.

| You want to | Read |
|---|---|
| Offer an agent, or set what it may take | [What the runner offers](#what-the-runner-offers) |
| Add, update or remove a model later | [Models added later](#models-added-later) |
| Know why a job waits or fails in the queue | [When a job waits in the queue](#when-a-job-waits-in-the-queue) |
| Know which model gets a task | [Tiers](#tiers) |
| Set how hard a model thinks | [Effort](#effort) |
| Set what an agent may do | [Permissions per agent](#permissions-per-agent) |
| Get past a usage limit or a broken agent | [At a vendor limit](#at-a-vendor-limit), [Broken agents](#broken-agents) |
| Limit how many jobs run at once | [Capacity](#capacity) |

### What the runner offers

Give `brigada runner` one `--agent` per harness and model. Several models of one harness are separate agents:

```sh
brigada runner --agent harness=claude,model=sonnet --agent harness=codex,account=work
```

The fields of an `--agent` value:

| Field | Meaning |
|---|---|
| `harness` | `claude`, `kimi`, `codex`, `opencode`, [`dsh`](#dsh-experimental) or [`qwen-code`](#qwen-code-experimental). The last two are experimental ([COMPATIBILITY](../COMPATIBILITY.md)), and brigada refuses every dsh job. |
| `model` | Defaults to `sonnet` for claude, `deepseek-flash` for dsh, and the CLI's own default for the others. For opencode, a model is `provider/model`. |
| `classes` | The [task classes](#task-classes) the agent takes, separated by `+`. The default is `implement+review+answer` for every harness. |
| `account` | The login whose quota the agent spends. Defaults to the harness name ([Accounts](#accounts)). |
| `quota_scope` | The pool of agents that cool together when one hits a quota limit. Defaults to `opencode/<provider>` for opencode and to the account label for every other harness ([Accounts](#accounts)). |
| `agent-file=<path>` | kimi only. Starts fresh sessions under your own agent definition ([Kimi](#kimi)). |
| `effort=<level>` | How hard the model thinks, validated per harness ([Effort](#effort)). |
| `permission=<mode>` | The permission mode brigada passes to the harness. claude defaults to `bypassPermissions` ([Permissions](#permissions-per-agent)). |
| `read-scope=<true\|false>` | `false` turns the read-scope hook off for this agent. The default is on ([Permissions](#permissions-per-agent)). |
| `tools=<p1>+<p2>` | Deprecated alias of `permission=`, removed in the next major version ([Worker tools (claude)](#worker-tools-claude)). |

#### Task classes

An agent's classes say which jobs it takes. Runner and init agent classes use the same three names ([section 7](07-plans.md#7-plans-checks-and-reviews)):

| Class | Jobs |
|---|---|
| `implement` | work and fix jobs |
| `review` | review and plan-review jobs |
| `answer` | foreman turns |

- `none` stands alone (`classes=none`, or `--classes none` in the shorthand) and advertises no task classes: the agent serves the foreman only.
- Any other name is refused at start, on the command line and in the agents file ([a saved line with an unknown class](#a-saved-line-with-an-unknown-class)).
- `plan` in usage stats is a bucket for foreman jobs, not a task class.

#### Runner flags

Without `--agent`, the shorthand flags `--harness`, `--model`, `--classes` and `--agent-file` describe one agent. You can't mix the two forms. In the shorthand, `--classes` is comma-separated (`implement,review`) and takes the same names.

The other flags:

| Flag | Meaning |
|---|---|
| `--labels` | The labels the runner offers, comma-separated. `git` is always added when the list lacks it, so a land job can always be leased. |
| `--max-parallel N` | How many jobs this runner runs at once. Unset (`0`) means one at a time. Init sets it from its tasks-at-once answer, and `brigada start` passes the saved number. |
| `--no-start` | Fail instead of starting the engine. |

#### Land jobs and the `git` label

A `land` job ([section 5](05-landing.md#5-finishing-the-land-job)) needs no agent. It carries the single label `git`, which every runner offers, so any runner may take it, wherever it runs. The label is a promise that the runner's own git credentials work for the repository.

- The landing happens in a clone under the runner's state directory, never in your working tree.
- The runner pushes the target with its own credentials, which never reach a worker.
- A landing that waits at the push gate, or lands under `gate_push: never` for you to push, is kept on the remote (`refs/brigada/land/<target>`), not in that clone. So its push may run on another runner or on your machine.

#### Which harness can be the foreman

The foreman can be `claude`, `codex`, `opencode` or `qwen-code`. `kimi` is worker-only, and `dsh` runs no job at all. [Section 11](11-foreman-harness.md#11-the-foremans-harness) lists what a foreman harness must do and where each harness stands.

#### Kimi

In an interactive `brigada init`, a Kimi agent only reviews unless you let it write code too ([section 1](01-install.md#what-init-does)). With `--agent` there is no such question: set `classes=review` for a review-only agent, or it takes all three classes.

- **No sandbox.** When Kimi writes code, it can run any command on this machine without asking.
- **Reviews are not read-only.** Kimi's headless mode approves every call and the CLI has no narrower mode, so brigada adds no read-only scope. A Kimi agent runs with `--yolo` or with no flag, as its `permission=` says ([Permissions](#permissions-per-agent)).
- **Agent definition.** Every job uses Kimi's normal agent, or your `agent-file=`. The file applies to every fresh session, a review's too. A resumed session keeps the definition it started with.

#### dsh (experimental)

`dsh` is DeepSeek Harness (`@deepseek-ai/dsh`). brigada refuses every dsh job before any process starts: it can't isolate the CLI from your own dsh configuration, and an unisolated job never runs. This holds until a verified isolation mechanism exists.

- After its first job, a dsh agent shows as broken with `unusable setting harness=dsh: ...`, which names another harness as the way back. The job goes to another agent or waits for the foreman.
- `brigada init` still offers dsh when `dsh` is on `PATH`, and `brigada agents` still lists its models.
- dsh is a developer preview whose maintainers have announced breaking changes. The adapter was checked against 0.2.1-rc.2 only and may break on a newer release.

You can set dsh up already:

1. Install it with `npm i -g @deepseek-ai/dsh`, so that `dsh` is on the runner's `PATH`.
2. Set `env.dsh.DEEPSEEK_API_KEY = keychain:<item>` or `env.dsh.DEEPSEEK_API_KEY = file:<path>` in the config file. A file must have mode 0600, or the start is refused.
3. Register it: `brigada runner --agent harness=dsh,model=deepseek-flash`. The models are `deepseek-flash` (dsh's default, light tier) and `deepseek-v4-pro` (heavy tier).

The runner resolves the key at every start, whoever starts it, and passes it to dsh jobs only. Without that setting, two other ways work: `export DEEPSEEK_API_KEY=...` in the environment you run `brigada start` from, which the runner passes to dsh, or dsh's own credential store.

If a verified isolation mechanism existed, a dsh job would run like this:

- **Command:** `dsh --profile headless --json` with the prompt on stdin, always with `DSH_TELEMETRY_MODE=DISABLED`.
- **Permission:** the agent's `permission=`, as `DSH_PERMISSION_MODE` ([Values for each harness](#values-for-each-harness)).
- **Model and effort:** a patch file per job, in a fresh directory under the OS temp directory, outside the worktree. brigada would not remove it when the job ends.
- **Key:** a missing or invalid key would fail the job as an authentication error.

#### qwen-code (experimental)

`qwen-code` is Qwen Code, Alibaba's coding CLI (`qwen`). Register it with `--agent` or `brigada agents add`, or let `brigada init` offer it:

```sh
brigada runner --agent harness=qwen-code,model=qwen3.8-max
```

- **Models.** `qwen3.8-max` is standard tier and `qwen3.8-flash` is light. With no `model=`, the agent runs the CLI's own default (`model=default`, standard tier), and brigada passes no `-m`.
- **Jobs.** It takes every class. A review runs under the agent's `permission=`, like any job. `tools=` and `effort=` are refused.
- **Foreman.** It can be the foreman, attach included, but with no read-only scope: a headless foreman turn keeps the auto-approve flag ([section 11](11-foreman-harness.md#what-a-foreman-harness-must-do)).
- **Versions.** The adapter was checked against 1.0.0-preview.1, and its worker `permission=` flags against 1.0.0-preview.2. It may break on a newer release.

Init offers qwen-code as a worker, marked experimental, when `qwen` is on `PATH`. It asks `Use qwen-code? [y/N]:` and prints a warning about auto-approve. `--signed-in qwen-code` also puts its models in the foreman menu: those `qwen --list-models` reports, or `qwen-subscription/qwen3.8-max` and `qwen-subscription/qwen3.8-flash` when that listing is unavailable ([section 1](01-install.md#1-install-and-brigada-init)).

**What a headless job runs.** brigada runs `qwen -p` with the prompt on stdin and stream-json output, and adds:

| Flag | Why |
|---|---|
| `--dangerously-skip-permissions` | The auto-approve flag: a headless run can then edit files and run commands. A worker's `permission=` replaces it ([Permissions](#permissions-per-agent)). |
| `--setting-sources ''` | The empty list: no settings file loads. |
| `--settings` with a JSON object of brigada's own | Carries the login's auth type (`security.auth.selectedType`, read from your `settings.json`) and the job's model (`model.name`). |
| `--resume <id>` | Resumes a session. The id is the `session_id` of the stream's first line. |

**What reaches a headless job.** Neither your settings file nor the repository's `.qwen/settings.json` loads, so none of their hooks, permission rules, model defaults or MCP servers reach the job. If you kept a model default or a permission entry there, set `model=` or `permission=` instead. These still reach it:

- Your `settings.json`, which the CLI's auto-mode classifier reads itself.
- The `.env` beside that file, or the worktree's `.qwen/.env` first, which the CLI reads into the process environment.
- The CLI's own login and the ambient environment, minus brigada's own variables. `env.qwen-code.<VAR>` works as for any harness.

Your qwen directory keeps the login and the sessions. On 1.0.0-preview.2 the CLI's user-level context file is `AGENTS.md`. It is not verified against the live CLI whether the empty source list also keeps out that file, the skills and the plugins.

**Token counts.** The stream carries them only on finished assistant messages; the result line's usage is zeroed. `input_tokens` already includes `cache_read_input_tokens`.

**As the foreman:**

- A headless turn adds `--mcp-config <file> --strict-mcp-config`: the bridge's config, which the runner writes, and no other MCP server.
- An attach runs the TUI without the auto-approve flag. The opening prompt goes through `-i`, the bridge through `--mcp-config` without `--strict-mcp-config`, and the status line through `--settings`. It passes `--setting-sources user`.
- An attach continues a session with `--resume <id> --fork-session --session-id <new>`. A first chat passes `--session-id <new>` alone.

### When a job waits in the queue

Keep the runner running: a job that nobody leases within ten minutes, the queue limit, fails. Some waits don't count toward the ten minutes. `brigada status` shows such a job as held and says what it waits for:

| The job waits because | `brigada status` says | How long it is held |
|---|---|---|
| Every runner that could take it is full or [restarting](#while-a-runner-restarts) | waiting for a runner slot | Until a slot frees or the restarted runner registers again |
| Every agent that qualifies is [cooling](#while-every-agent-is-cooling) after a usage limit | `waiting: <harness>/<model> cooling until <time>` | Until the reset, within a bound |
| It is a foreman's turn, and its agents are all [broken or away](#a-foremans-turn-with-no-agent-ready) | The agent, what is wrong and what ends the wait | Until an agent is ready again |

A fix round is pinned to its author's agent, so it waits for that agent alone. A task's job pinned to a broken agent still fails after ten minutes, and the failure names the agent and its state.

#### While every agent is cooling

The wait has a bound, the cooling-wait bound: six hours by default.

- **A task's job** is parked at the first check when the reset is further away than the bound. Otherwise it waits.
- **As a backstop**, a job is parked once it has waited past the bound. This catches an agent that resets and cools again before the job starts. A land-target sync that holds the job does not restart that clock.
- **A foreman's turn** is never parked at once. It waits for the reset, and only the backstop applies.

The needs-you line names the agent, its reset and the bound. So a quota reset that is days away shows as a park, not as a hold that runs on unseen.

#### While a runner restarts

A runner that drains before a restart counts as full until it registers again, even if it had a free slot when the drain began. This covers work, fix, review and plan-review jobs and foreman turns. The drain fails none of them at the queue limit and adds no attempt to their count. It also skips no plan review.

- When the runner registers again, the hold lifts and the ten minutes start anew.
- If another runner that could take the job has a free slot, there is no hold. The job runs if that runner takes it, and fails after the queue limit if nobody does.
- During the drain, heartbeats on the running jobs keep the runner seen. It also repeats its drain report about every 30 seconds, so an engine restarted on the same store holds the jobs again after the next report.
- Each report has a short time limit of its own. A failed one never delays the exit or the next report.

If the draining runner is never seen again:

- **Foreman turns** move to the hold for away runners, below, once the runner counts as away.
- **Task and plan-review jobs** leave the hold when the runner's agents go stale, 15 minutes after it was last seen. They then fail after the queue limit, counted from that moment. The plan review is skipped, as with any reviewer that can't run.

#### A foreman's turn with no agent ready

A foreman's turn is held while all its agents are broken or on runners that are away. [Broken agents](#broken-agents) lists what ends each wait. Task, review and plan-review jobs have no such hold.

- **Away** means not seen for five minutes: half the queue limit, capped at the 15 minutes after which a runner is stale. An agent on an away runner counts as away even if it is still ready or cooling.
- **A turn tied to a session or a directory** counts only its own runner.
- **A runner that is present** and has a free slot, but polls without taking the turn, does not hold it. The turn fails at the queue limit.

### Models added later

When a CLI starts to offer a new model, brigada does not register it: a new model can spend a paid account. You list, add, update and remove models yourself:

| Command | What it does |
|---|---|
| `brigada agents` | [Lists](#list-the-models) every model your harnesses offer and whether it is registered |
| `brigada agents add <harness>/<model> [--classes CLASSES] [--effort LEVEL] [--now]` | [Registers](#add-a-model) one model |
| `brigada agents update [--yes] [--dry-run] [--foremen] [--now]` | [Moves](#update-to-newer-models) registered agents to the newer model of their line |
| `brigada agents remove <harness>/<model> [--now]` | [Removes](#remove-a-model) one agent |

These commands work on the agents file, `runner/agents` in the state directory. `brigada init` writes it, one `--agent` line per agent. The commands keep every line they don't change, comments included.

In a `<harness>/<model>` pair, the harness is the part before the first slash. An opencode model has a slash of its own, as in `brigada agents add opencode/zai-coding-plan/glm-5.3-flash`.

#### After a change

`add`, `update` and `remove` ask a running runner to restart. It finishes its running jobs and exits, and a fresh runner serves the changed file. No job is cut.

- `--now` cuts the running jobs instead.
- With no runner running, `brigada start` serves the changed file.

#### List the models

`brigada agents` compares what the CLIs offer with the agents file. It is read-only. It prints each model as its whole pair, the name `add` and `remove` take, with its tier, the account it shares and a mark:

| Mark | Meaning |
|---|---|
| `registered` | An agent runs it. |
| `not registered` | No agent runs it. |
| `superseded` | A newer version of the same line replaces it, offered by the same CLI or registered in the file. The newer pair is named, whether or not the old one is registered. `update` moves such an agent and `remove` retires it; the listing removes nothing. |

It runs the same cheap listings as init, and none makes a model call: the claude, codex and opencode CLIs, kimi's config tables, `qwen --list-models`, and a static list for dsh. The tier comes from the [model table](#which-tier-a-model-serves), so correct a wrong one with `tier.<harness>/<model>`.

**Models a CLI no longer lists.** Registered models that no list shows get a section of their own. They are reported as gone only when the CLI's list is whole. So these never report one:

- claude, whose aliases are not a complete list;
- kimi, whose list is its config tables, and dsh, whose list is static;
- qwen-code when it falls back to its static list;
- a qwen-code, codex or opencode list that left out a model of unknown family.

#### The hint in `status` and `top`

`brigada status` and `brigada top` show a hint when the last listing found unregistered models, and another when a newer version replaces a registered one. Each is one sentence with a count, unregistered models first. An agent that `brigada agents update` can move is counted in a sentence that names that command. An agent whose newer model is already registered is counted apart, in a sentence that names `brigada agents remove <harness>/<model>` for each.

- The listing is cached with its time in `runner/models-offered.json` in the state directory.
- `status` lists again only when the cache is missing or older than 12 hours.
- `top` reads the cache on each redraw, and refreshes a stale one once, in the background.
- `brigada agents` always lists afresh.
- With no agents file, nothing runs the CLIs.

#### Add a model

`brigada agents add` appends one line to the agents file.

- `--classes` is comma-separated and defaults to `implement,review,answer`. `none` makes a foreman-only agent. Any name that is not a [task class](#task-classes) is refused, as in init.
- The new agent shares the account of the harness's registered agents, as the listing shows. The line names that account when it is not the harness name.
- The line is checked as the runner checks it at startup. An unknown harness, an unsupported effort or a model that is already registered is refused, and the file stays as it was.

#### Update to newer models

`brigada agents update` offers a rewrite for each agent the listing marks `superseded`, except one whose newer model is already registered. It skips that agent, says that `brigada agents remove <harness>/<model>` retires it, and still offers the other rewrites; it removes nothing itself. It asks about them one by one: `y` applies the rewrite, `n` (the default) skips it, and `a` applies it and all that remain.

- `--yes` applies every rewrite without asking.
- `--dry-run` prints the rewrites and stops. It writes nothing and does not restart the runner.
- A rewrite changes only the model. The classes, the account and the effort stay.
- If the new model refuses the saved effort, the line falls back to the CLI's own default, and the command says so.
- An update stays on the same model line, and the new line carries no pin marker.

Every rewrite is checked as `add` checks its line, before anything is written. One refusal fails the whole command and leaves the file as it was. Two agents that would both move to the same unregistered model are such a refusal.

**Foremen on an updated pair.** Each rewrite also names the projects whose foreman is on the old pair, `--dry-run` included, and prints the switch for each. Harness and model must both match, since one model name can sit on more than one harness. Once no other line or runner offers the old pair, that foreman's turns wait until you switch it.

`--foremen` makes the switch for you, with every rewrite you apply:

- It works as `brigada project foreman` does, and reports each project.
- It keeps an effort the newer model accepts, and otherwise leaves the effort to the CLI's own default.
- With `--dry-run`, it lists the switches it would make.
- A switch that fails is reported and leaves the rewrite standing, and the command exits 1.

#### Remove a model

`brigada agents remove` deletes every line that registers the pair. A line that names no model registers its harness's default pair, so removing that pair deletes it.

- A pair that no line registers is refused. If you typed the short form `top` shows, the refusal names the full pair.
- Removing the last registered agent is refused, since the runner has to serve at least one.
- A refusal leaves the file as it was.
- The engine drops the agent when the fresh runner registers. Its outcome record goes too, so a model you add again starts a new record.

**If the agent was a project's foreman**, the command names each such project and prints the switch. That foreman's turns wait, however long it takes, until another registered agent offers the pair or you switch the foreman to a pair an agent offers. A switch carries a waiting turn along. The switch names a registered pair that remains, on the same harness first, which keeps the project's session.

#### The foreman switch that `update` and `remove` print

Both commands ask the engine which projects are affected. They start it on demand, as `brigada project list` does. The switch they print is:

```sh
brigada project foreman --repo <url> --harness <harness> --model <model>
```

- It has `--effort <level>` when the foreman has an effort the new pair accepts. A switch typed without `--effort` clears the effort.
- When the engine can't be reached, the command names no project and points at `brigada project list`. `remove` also says that a removed foreman's turns wait.

#### A saved line with an unknown class

A line in the agents file whose only fault is an unknown class stops the runner. `brigada start` and the runner restart refuse, and name the line and the `brigada agents remove` command for it.

To get out, in this order:

1. Remove any unknown name from `approval_classes` in `.brigada/project.yaml`. `init` reads that file and refuses it otherwise.
2. Run `brigada agents remove <harness>/<model>`. It always takes such a line out.
3. Run `brigada init --overwrite-config`.

What the other commands do with such a line:

- `brigada agents add` and `brigada agents update` refuse until it is removed.
- `brigada init` refuses, unless the run drops the line (`--overwrite-config`) or replaces it: a `--yes`, `--probe` or `--agent` run that chooses the same harness and model.
- `brigada agents` and `brigada config` show the line flagged. `config` prints the rest as usual.

### Tiers

A task asks for a tier: `light`, `standard` or `heavy`. brigada gives it an agent of that tier, or of a higher one when the tier has no available agent. It never steps down to a lighter model.

#### Which tier a model serves

Each agent serves one tier, from brigada's model table. A row applies only to models of its family, so a word means a tier only where that vendor uses it for a model line:

| Family | `heavy` | `light` |
|---|---|---|
| Anthropic | `fable`, `opus` segment prefixes | `haiku` segment prefix |
| OpenAI | whole `astra`, `pro` segments | whole `luna` segment |
| Moonshot | whole `pro` segment | |
| DeepSeek | whole `pro` segment | |
| any | | whole `mini`, `nano`, `flash`, `lite`, `free` segments |

- **Standard** is everything else: Sonnet, GPT Sol and Terra, GLM, Qwen Max, Gemini Pro, a model of unknown family, and agents configured as `model=default`.
- **Segments** are separated by hyphens. Provider prefixes and context suffixes such as `[1m]` are removed first, and matching ignores case.
- **Heavy matches win.**
- **The family** is the one the name identifies, else the one the harness serves (kimi serves Moonshot).
- **A `-highspeed` model** is a faster serving of its model and has that model's tier.

`tier.<harness>/<model>` in the config file overrides the tier for every agent of that harness and model. Every place that shows a tier shows the overridden one: init, `brigada agents`, the runner's startup line, stats, capacity and top.

#### How an agent is picked

brigada first settles the tier, looking at agents across all runners. Then it ranks the eligible agents of that tier on the runner that asks for work, and the first one with room under the [caps](#capacity) takes the job.

- **The rank** is `weight / p`, lowest first. The weight is the agent's `cost.<harness>/<model>` ([section 13](13-configuration.md#13-configuration-reference)). A weight of 0 ranks before every paid agent.
- **p** is a plausible success rate, drawn at random from the agent's record on this repo for the job's class. The class is `implement` for work and fix jobs, whatever the task's class, and `review` for reviews.
- **A thin record** draws widely, so a newer agent still gets tried. Two jobs in a row can go to different agents.
- **A fix round** is not ranked: it stays pinned to the author's session and agent.

The decision record (`why this agent`) shows each candidate's weight and draw, the tier asked for and the tier served.

#### When a tier has no available agent

brigada tries higher tiers in order, and takes the closest one with an available agent.

| The tier's agents are | What happens |
|---|---|
| Not registered, or all broken | The job climbs. |
| Cooling, for minutes or days | The job climbs at once: a cooling agent counts like a broken one. |
| Under a model or account cap of exactly 0 | The job climbs: such an agent can never run, so it does not count. |
| At a cap that is merely full | The job waits for room, even if another tier is free. |

- If the asked tier and every higher one are cooling, the job waits for the earliest reset among them, never for a lower tier's.
- If no tier can serve the task, it parks for the foreman after the queue limit. `status` shows the reason, and you get a notification when they are enabled.
- Reviews follow the same floor. Within it, `review.family` applies: another family when available under `prefer`, only another family under `require`. Under `prefer`, a same-family reviewer on the asked tier comes before a cross-family one on a higher tier.

#### When an attempt fails

When a task spends its check or review rounds, or its worker returns `failed`, brigada tries again with more. This is the escalation ladder. Each step is a fresh attempt within the task's restart cap:

1. **More effort on the same tier:** low → medium → high. It starts from the effort the task ran at: the task's own, else the agent's, else medium. It never steps to max. History records `task_effort_bumped`.
2. **At high effort, the next tier:** light → standard → heavy, with the effort back at the task's own. History records `task_tier_bumped`.
3. **At heavy and high (or max) effort, one more attempt** on another heavy agent, described below.
4. **Then the foreman decides.** The task also goes to the foreman when the restart cap is spent below heavy.

For example, a standard task that fails at medium retries at standard/high, then at heavy with its own effort, then at heavy/high.

**The extra heavy attempt** runs even when the restart cap is spent. It spends no restart and leaves the tier and effort unchanged.

- It goes to a qualifying heavy agent that did not run the failed attempt. While any agent the task has not tried qualifies, it goes to one of those.
- Agents rank by their record for this repository and class, then by the higher cost weight.
- It comes once per ladder. Only a restart that you or the foreman ask for allows another.
- If it fails, it takes its normal rounds first and then goes to the foreman.
- With no other qualifying heavy agent, the task goes to the foreman directly.

**What the ladder leaves out:**

- **A run with no readable result block** may be brigada's own fault. It gets the effort steps but never a higher tier. At high effort below heavy it goes to the foreman with the reason. At heavy and high (or max) effort it takes the extra heavy attempt first.
- **Transient CLI failures** follow [Automatic retry](#automatic-retry) and never enter the ladder.
- **Stalls and loops** always go straight to the foreman.

The foreman can lower a tier or effort with `plan_amend`'s `retier` before it restarts the task. A tier change starts the effort over at the task's own.

### Effort

Effort is how hard a model thinks. Set it on an agent with `effort=<level>`, or leave it out for the default. A task can carry its own effort, which wins over the agent's ([below](#a-tasks-effort)). The foreman's effort is chosen separately ([section 11](11-foreman-harness.md#11-the-foremans-harness)).

brigada accepts these levels and passes each one through one fixed flag, never as a raw argument:

| Harness | Accepted levels | Passed as |
|---|---|---|
| `claude` | `low`, `medium`, `high`, `xhigh`, `max` | `--effort <level>` (fresh, resume and attach) |
| `codex` | `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `ultra` | `-c model_reasoning_effort="<level>"` |
| `opencode` | provider-specific variant matching `[a-z0-9-]{1,16}` | 2.x: `-m <model>#<level>`; 1.x: `-m <model> --variant <level>`, in an attach the agent block's `variant` in `OPENCODE_CONFIG_CONTENT` |
| `dsh` | `off`, `low`, `high`, `max` (no `medium`) | `reasoningEffort` in the job's patch file |
| `kimi`, `qwen-code` | none: the CLI documents no effort option, so `effort=` is refused | — |

- A level outside the accepted list, or outside the variant syntax, is a usage error at startup.
- The list is what brigada accepts, not a promise that every model supports every level. The CLI judges that: for codex it depends on the model, for opencode on the provider and model.
- Effort is not part of an agent's identity. The dispatcher, `agents reset` and the outcome record use `harness/model` alone. `status` and `stats` print `claude/opus@high` only for an agent that has an effort set.

#### A task's effort

A task's `effort` uses brigada's four levels, mapped for the harness of each job:

| Task effort | Claude | Codex | OpenCode | dsh | Kimi, qwen-code |
|---|---|---|---|---|---|
| `low` | `low` | `low` | `minimal` | `low` | none |
| `medium` | `medium` | `medium` | no variant | no key | none |
| `high` | `high` | `high` | `high` | `high` | none |
| `max` | `max` | `max` | `max` | `max` | none |

- A task level that maps to a value overrides the agent's effort.
- When it maps to none, as `medium` does for OpenCode and dsh, the agent's effort still applies. Kimi and qwen-code have no effort control.
- When neither the task nor the agent sets one, the job runs at `medium`, mapped as in the table. So Claude and Codex get `medium`, and the others use the CLI or provider default.

Each job record stores the resolved level, but no command shows that field: `brigada logs` renders the CLI transcript, and `brigada history` renders events and messages.

#### Effort on opencode

Name the model on an opencode agent that has an effort. brigada passes the effort only together with a model it can name: the job's own, else a configured default it is certain of. With no such model the effort is dropped.

**When a model does not offer the variant**, it refuses before it does anything: `Variant unavailable for <model>: <variant>`. The runner then runs the job again at once without the variant, at the model's default effort. The refusal spends no restart and is no failure of the agent's. opencode 1.19.6 ignores such a variant instead and runs at the model's default effort.

**With no model configured** (no `model` key, or no config), opencode runs at its own default. That default ignores custom providers and retries opencode's built-in opencode.ai model.

**A certain default** that names an unusable model is still passed with the effort. The run then fails visibly with exit 1.

**An attached chat** may not keep the effort, and `brigada attach` says so first ([section 2](02-attach.md#attach)).

**An uncertain default (2.x).** brigada then passes neither model nor effort, and leaves both to opencode. The default is uncertain when:

- `OPENCODE_CONFIG_CONTENT` names the model, or the config file sets `env.opencode.OPENCODE_CONFIG_CONTENT`;
- an agent `brigada` block or markdown file names one;
- `/etc/opencode` names one;
- the model uses a `{file:...}` substitution;
- a config file can't be parsed.

Which files count depends on the job:

- **A headless job** reads only brigada's empty config directory, `OPENCODE_CONFIG_CONTENT` and `/etc/opencode`. The config file refuses `XDG_CONFIG_HOME`, `OPENCODE_CONFIG_DIR` and `HOME`.
- **An attached chat** also loads your global config files and the file `OPENCODE_CONFIG` names. A plain `model` there is a certain default, and brigada passes it with the effort.

You see when an uncertain default drops the effort. One line names the dropped effort and the source that made the default uncertain:

- **In a headless job** it is appended to the `summary` of the job's result. `brigada history --job N` shows it in the job's `worker result` text (`summary=`). It adds no result field.
- **In an attached chat** `brigada attach` prints it as its effort line before the chat opens.

**A refused job (2.x).** brigada refuses the job when the files leave no configured model and the CLI would drop one of them, or its `model` that is not a string.

### Permissions per agent

Set `permission=<mode>` on an `--agent` to choose what that agent's workers and reviewers may do. brigada passes the value to the agent's CLI as that CLI's own permission flag or argument, and the CLI enforces it.

```sh
brigada runner --agent harness=claude,model=sonnet,permission=acceptEdits --agent harness=codex,permission=read-only
```

- **For a whole model:** the config key `permission.<harness>/<model>` sets the default for that model.
- **Which value wins:** `--agent` first, then the config key, then the harness default. Only claude has a default, `bypassPermissions`. For the other harnesses, no value leaves the choice to the adapter.
- **The form:** the value is one token, with no spaces, commas or control characters.
- **Reviews:** a review takes the same permission as a work job. brigada adds no read-only scope of its own to a review.
- **What init saves:** `brigada init` saves a Claude agent that has no permission with the harness default ([section 1](01-install.md#1-install-and-brigada-init)).

To see an agent's permission:

- `brigada config` shows the resolved value as `permission:`.
- `brigada runner` prints it at startup.
- The foreman's capacity read shows it as `permission=`. An agent with an explicit `tools=` scope shows that scope instead, as `tools` at startup and `tools=` in the capacity read.

The runner advertises the resolved value with the agent, and the engine stores it. Every job grant the agent takes carries it, except a foreman turn's.

The worker's prompt names no shell scope, and brigada appends no scope paragraph to any job's prompt. The worker template says that:

- the harness's own permission mode sets what the worker's tools may do;
- a refusal covers one call, not every tool;
- the worker needs no git, because the runner commits and pushes.

#### Values for each harness

| Harness | No value | Values | Passed as |
|---|---|---|---|
| claude | `bypassPermissions` | any `--permission-mode` value; `none` for file tools only, with no shell; a `+`-separated list of tool patterns for an allowlist | `--permission-mode`. `none` and a list run `acceptEdits`; a list adds `--allowedTools` |
| codex | `workspace-write` | `read-only`, `workspace-write`, `danger-full-access` | the `-s` sandbox |
| opencode | `allow` | `ask`, `allow`, `deny` | one permission rule in `OPENCODE_CONFIG_CONTENT`, for the tools below |
| dsh | `workspace-write` | `read-only`, `workspace-write`, `danger-full-access` | `DSH_PERMISSION_MODE` |
| kimi | no flag | `yolo` | `--yolo` |
| qwen-code | its auto-approve flag | `default`, `accept_edits`, `bypass_permissions`, `dont_ask`, `auto` | `--permission-mode` |

claude passes any other value through as a mode name. Every other adapter refuses a value outside its list, with an error that names the ones it takes.

On opencode, the one rule covers every tool that does one of these things:

| What the tool does | Tools |
|---|---|
| Runs commands | `bash`, `shell`, `execute`, `automation.*` |
| Writes files | `edit`, `generate_image`, `generate_video`, the machine and worktree tools |
| Reaches the network | `webfetch`, `websearch`, the browser, watch and artifact tools |
| Starts a subagent | `subagent`, which is `task` in 1.x; both names get the same rule |

Whatever the permission says, `question`, `skill`, `cd` and the session tools stay denied. So does `external_directory`, except for the checkouts the job may read.

#### The foreman does not read `permission=`

brigada sets the scope of a foreman turn, and an agent's `permission=` cannot loosen it.

- **codex, opencode and qwen-code:** no foreman turn reads `permission=`.
- **claude, headless:** the engine puts no permission in the job. The turn runs under `acceptEdits` with brigada's tool scope.
- **claude, attached:** the chat's mode comes from your own claude settings and from the `.claude/` settings of the directory it runs in, the foreman's reading checkout ([section 11](11-foreman-harness.md#what-a-foreman-harness-must-do)).

[The foreman's scope](#the-foremans-scope) lists what it may use on each harness.

#### The read-scope hook

A hook confines a claude foreman's file tools to its reading checkout. It is on by default. To turn it off for one agent's headless turns, set `read-scope=false` on the `--agent`, or `read_scope.<harness>/<model> = false` in the config file.

- **When it is off,** nothing confines the file tools of a headless turn to the reading checkout: the turn has no read-scope hook, and it loads none of your claude settings either. The closed `--tools` list and the foreman's allow and deny lists still hold.
- **An attached chat** keeps the hook whatever the switch says.
- **Other harnesses:** only the claude adapter reads the switch.

#### Deprecated aliases

Use `permission=` instead of these three. They still read and store the same value until the next major version removes them.

- **`tools=`** on an `--agent` ([Worker tools](#worker-tools-claude)).
- **`tools.claude/<model>`** in the config file.
- **`worker_tools`** of a project. It stands in for a Claude agent's `permission=` on that project's work and fix jobs. Reviews and other harnesses keep the agent's own. A `project.yaml` that uses it stays schema 1 until the key is removed.

Each prints `<key> is deprecated; use permission= instead (<key> is kept as an alias until the next major version)`. An agent whose `tools=` and `permission=` disagree is refused: keep `permission=`.

### What a worker can and cannot push

A worker only edits files. The runner pushes the task's branch, then lands approved work by the push gate ([section 5](05-landing.md#gates-and-holds)).

- **The worktree's remote:** its push URL is disabled, so a worker cannot push or force-push its own branch through it. The runner is the only path to the remote.
- **Credentials:** only the runner's credentials reach the remote. The credential scrub keeps your forge credentials out of a worker's environment.
- **This is not a sandbox.** Git run as you against an explicit URL still pushes with whatever your account holds, and a worker whose harness grants a shell runs as you ([SECURITY.md](../../SECURITY.md)).

### Worker tools (claude)

`tools=` gives one claude agent an allowlist of `+`-separated Claude Code tool patterns, which run under `acceptEdits`. It is a [deprecated alias](#deprecated-aliases): `permission=` takes the same list.

```sh
brigada runner --agent 'harness=claude,tools=Bash(npm test:*)+Bash(npx jest:*)'
```

- `tools=none` means the file tools only, with no shell at all, as `permission=none` does.
- The config key `tools.claude/<model>` has the same syntax and sets the default for that model's agent. `tools=` on the `--agent` wins over it.
- A pattern cannot contain a comma, because the `--agent` value splits on commas.
- The other harnesses refuse `tools=`.
- `brigada init` derives no tool scope from your build files. It saves `bypassPermissions`, the mode a claude agent with no permission runs under.

#### What a headless job loads

A headless job loads neither the repository's own harness settings nor, except for claude on macOS without a sign-in token, your personal configuration. Its instructions come from brigada's prompt. What you configure for brigada still applies: `env.<harness>.<VAR>` and `OPENCODE_CONFIG_CONTENT`. An attached chat keeps your own configuration.

**On macOS, a headless claude job without a [sign-in token](#a-claude-sign-in-token-for-headless-jobs) still loads your claude settings, plugins, hooks and instructions,** because the Keychain sign-in is keyed to the configuration directory. brigada then leaves `CLAUDE_CONFIG_DIR` as your environment has it and makes no directory for claude. The repository's own settings and every MCP server but brigada's stay out there too, and a foreman turn keeps its tool limits. What the rest of this part says of claude's directory holds on other systems, and on macOS with a token.

brigada gives each CLI a directory of its own. claude's is `<user cache dir>/brigada/harness-home/claude`.

| Harness | Variable that names the directory | What the directory holds |
|---|---|---|
| claude (on macOS only with a token) | `CLAUDE_CONFIG_DIR` | links to `.credentials.json` and `projects` in your claude home, each while its target exists |
| codex | `CODEX_HOME` | links to `auth.json` and `sessions` in your codex home |
| kimi | `KIMI_CODE_HOME` | links to `credentials` and `oauth` in your kimi home, and a `config.toml` with only `default_model`, the `[models]` records and the `[providers]` records they name |
| opencode | `OPENCODE_CONFIG_DIR` | nothing |

Your own home is the directory the same variable names in your environment, or `~/.claude`, `~/.codex` or `~/.kimi-code`. qwen-code has [its own rules](#qwen-code-experimental).

- **claude:** except on macOS without a token, none of your settings, plugins, hooks, skills or instructions load, and `.claude.json` follows the variable. On every system the repository's `.claude/settings.json` and `.mcp.json` are ignored (`--setting-sources user` and `--strict-mcp-config`).
- **codex:** the layout is documented, but unverified against the live CLI. The claude and kimi layouts are verified, for claude on [macOS with a token](#a-claude-sign-in-token-for-headless-jobs) too.
- **kimi:** no hooks, services, MCP servers, permissions, thinking level, plugins, rules, instruction files, `config.d/` entries or `policy.toml` reach the job.
- **opencode:** the repository's `opencode.json`, `.opencode/` and instruction files (`AGENTS.md`, `CLAUDE.md`) are ignored. The three `OPENCODE_DISABLE_CLAUDE_CODE*` switches keep out the `~/.claude` compatibility files, and `OPENCODE_CONFIG` is not set. The directory switch is verified on 2.x only.

**A home with no session store yet.** Until the store exists, headless transcripts stay in brigada's directory:

- **claude, no `projects` directory (on macOS only with a token):** an attach's first resume of such a session starts fresh in place.
- **codex, no `sessions` directory:** an attach cannot resume the thread.

**dsh** jobs are [refused](#dsh-experimental). If they ran, every mode but `read-only` would set `GOCACHE` to a brigada directory under the temp directory, and `GIT_OPTIONAL_LOCKS=0`.

#### A claude sign-in token for headless jobs

Use a claude sign-in token when claude jobs fail with an expired or revoked sign-in while you also use claude yourself. Outside macOS a headless job runs in brigada's own `CLAUDE_CONFIG_DIR` with a link to your `.credentials.json` while that file exists. Claude Code keeps its token refresh lock, `.oauth_refresh.lock`, in its configuration directory, so your own sessions and brigada's jobs share one login but not one lock, and can refresh it at the same time. The separate lock paths are confirmed on claude 2.1.358; a collision is inferred.

1. Run `claude setup-token` in a terminal and approve it in the browser. If the browser shows a code, paste it back at that command's prompt. The token is what the command prints, it starts with `sk-ant-oat`, and the command saves it nowhere.
2. Save the token in a file of mode 0600, in a way that keeps it out of your shell history (for example, a non-echoing prompt that writes the file). Add `env.claude.CLAUDE_CODE_OAUTH_TOKEN = file:/home/you/.config/brigada/claude-token` to the config file; `~` is not expanded, so give an absolute path. On macOS, `keychain:<item>` names an item in the keychain instead.
3. Run `brigada stop --engine --drain` and then `brigada start`. The runner reads the reference when it starts, so a change to the file reaches jobs only after the restart; an attached chat reads it when the attach starts.

**On macOS the token also isolates headless claude jobs.** With a non-empty `CLAUDE_CODE_OAUTH_TOKEN`, configured as above or in the environment brigada runs in (the configured value wins), a headless job runs in brigada's own directory, and your claude settings, plugins and hooks no longer load in it. Configure explicitly what you relied on there: `model=`, `permission=`, `effort=` or `env.claude.<VAR>`. On claude 2.1.358, such a run signed in with no personal plugin, no hook events and no MCP servers, and a headless job on it ran no planted hook, printed no text of a planted personal `CLAUDE.md` and no planted skill, plugin or agent name, kept your files out of brigada's directory and left its transcript in your claude home through the `projects` link, where a headless session resumed it with its memory intact.

A token lasts one year and needs a Claude subscription. Your own claude sessions keep their `/login`. A chat opened by `brigada attach` on claude uses the token too, and with it has no Remote Control and no claude.ai connectors. A key variable in the environment, `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN`, comes before it.

When the service refuses the token with a `Failed to authenticate ...` error, the agent is broken with reason `auth`. Make a new token, save it in the same file or keychain item, restart brigada, then run `brigada agents reset claude/<model>` for each broken claude model.

#### opencode versions

brigada supports opencode 1.x and 2.x; 1.19.6 and 2.4.2 were verified. No version is refused, but 2.2.6 is the earliest 2.x release on which everything worked in our test. On 2.0.0, 2.2.0, 2.2.4 and 2.2.5, brigada's tools were missing from the first request, in headless turns too. On 2.0.0 they never appeared.

Before each start, brigada reads `opencode --version` and waits at most 5 seconds:

- **2.x** runs as `opencode run --standalone`, and an attach as `opencode mini --standalone` ([section 2](02-attach.md#the-opencode-chat)).
- **1.x** runs without the flag, which it does not have.
- **A version brigada cannot read,** or not in time, counts as 2.x. A 1.x then fails with its usage text instead of running unscoped.

The flag keeps a 2.x run away from opencode's background service, which 1.x does not have. Without the flag, 2.4.2 hands the run to that service when one is running. The service applies the rules it was started with, not the job's. It lives on after the run, and so do the commands it runs.

**A resumed 1.x chat** differs from a 2.x one:

- It keeps the effort of its last message.
- 1.19.6 ignores `--prompt` in a resumed chat, so brigada hands the prompt over as an instructions file. The file is part of the system prompt while that chat runs, not a message in it. The model sees it from your first message on.
- On 1.19.6 it has no `question` tool.

#### How opencode gets its rules

On 1.x and 2.x, a job's permission rules go in the `permission` key of `OPENCODE_CONFIG_CONTENT`. 2.4.2 never reads `OPENCODE_PERMISSION`.

- **The agent:** the run takes brigada's own agent, `--agent brigada`, whose block in that document carries the job's full rules. A 2.x attach takes it with `--agent` too, a 1.x attach by `default_agent`.
- **Your global config, headless:** the CLI reads only that document, brigada's empty config directory and `/etc/opencode`. No agent block of your global config reaches the job, whether it is `build`'s or one with brigada's own agent name.
- **Your global config, attached:** it loads, but none of its agent blocks applies to the session.

**A path outside the worktree.** The `external_directory` rule makes a tool call there fail with a permission error, which the model sees and can answer. An ask would be auto-rejected in a headless run. If such an auto-reject still ends a run without a word, brigada records the CLI's stderr notice as the reason for the failure.

#### Your own `OPENCODE_CONFIG_CONTENT`

You can set `OPENCODE_CONFIG_CONTENT` in the environment or as `env.opencode.OPENCODE_CONFIG_CONTENT`. brigada merges it into the job's document: your keys are kept, and brigada's `permission` and `mcp` keys win. A headless job drops `OPENCODE_CONFIG`, so put provider configuration you carried there here.

**The value must be a JSON object.** Anything else, `null` included, refuses the job before the CLI starts, and the agent is broken. Comments and trailing commas are refused too. opencode itself accepts them, so a value can work in your own shell and fail here. An empty value, or one of only spaces, counts as not set. The way back, in this order:

1. Correct the value.
2. Restart brigada.
3. Reset the agent.

**In a worker or a review:**

- The permission keys brigada does not set are kept.
- Your keys come first and brigada's after, because opencode applies the last rule that matches. In sorted order, a key such as `bash*` or `automation_create` would win over brigada's `bash` or `automation_*`.
- A `permission` string `allow`, `ask` or `deny` reads as `{"*": ...}` placed before brigada's keys, so brigada's rules still win. Any other string, a list, a number or a boolean is refused as above.
- When the permission does not deny the subagent tool, brigada's block also goes on the built-in subagents and on those you define in this document: the entries of `subagent` or `all` mode under `agent`. brigada reads no subagent from your global config files or markdown agent files, and a headless job's CLI loads none.

**In a foreman turn or an attached chat,** none of your permission rules is kept. brigada drops the `permission` and `tools` keys, and those of each entry under `agent` and `mode`, then adds its own agent block again.

### Scope per harness

A worker's or reviewer's scope is its harness's own permission mode, set by the agent's [`permission=`](#permissions-per-agent). It is not a container, and not a scope of brigada's. Work, fix and review jobs take the same permission. The foreman's scope is brigada's own.

For real confinement of a job, choose codex `workspace-write`, or a narrower `permission=` for claude, for example `acceptEdits`.

| Harness | What confines a work, fix or review job |
|---|---|
| claude | Nothing under the default `bypassPermissions`: the shell is unconfined. `none` leaves only the file tools, and a tool list adds only its patterns to them. |
| codex | The `-s` sandbox, `workspace-write` by default. |
| opencode | Nothing confines the shell under the default `allow`. `external_directory` is denied, except for the checkouts the job may read. |
| kimi | Nothing: the shell is unconfined, with `--yolo` or without ([Kimi](#kimi)). |
| qwen-code | Nothing: the shell is unconfined. Headless `qwen -p` runs with its auto-approve flag, or with the `--permission-mode` the permission names. |
| dsh | brigada [refuses every job](#dsh-experimental). If it ran them, dsh's OS-level `workspace-write` would sandbox them. |

An unconfined shell runs as you and can change brigada's state as you can. Against such a process, approval is your decision by convention, not a boundary.

#### The foreman's scope

The foreman has brigada's MCP tools, except in an [attached codex chat](02-attach.md#the-codex-chat). kimi and dsh cannot be the foreman. The rest differs by harness:

| Harness | Built-in tools it has | File reads |
|---|---|---|
| claude, headless | only `Read`, `Grep`, `Glob` and `ToolSearch` (`--tools`); no subagents and no skills | confined to the reading checkout by a PreToolUse hook, unless [`read-scope=false`](#the-read-scope-hook) |
| claude, attached | every built-in tool not denied below, subagents and skills included | always confined by the hook, which binds subagents too |
| codex | shell tools, in the `read-only` sandbox | not confined to the checkout |
| opencode | `read`, `glob`, `grep`, `list` and the todo list (`todowrite`) | denied outside the reading checkout |
| qwen-code, headless | all, with the auto-approve flag: it can edit files and run any command in the reading checkout | not confined to the checkout |
| qwen-code, attached | all, without that flag, under the CLI's own approval prompts | not confined to the checkout |

- **claude** denies `Bash`, `Edit`, `NotebookEdit`, `Write`, `WebFetch` and `WebSearch`. A headless turn denies `NotebookRead` by the same list. An attach leaves it off, because Claude Code 2.1.350 warns that it matches no tool, and refuses it and `MultiEdit` with a PreToolUse hook instead.
- **codex** has a model decide MCP approvals.
- **opencode** denies every other tool by a default rule (`*`), in a headless turn and an attach alike: `bash`, `shell`, `edit`, `webfetch`, `websearch`, `execute`, `automation.*`, `generate_image`, `generate_video`, `subagent` and any tool no rule names. The tools of your own MCP servers are denied too. `question` is denied in a headless turn and kept in an attach.
- **qwen-code** has no read-only scope. [qwen-code](#qwen-code-experimental) lists the flags it runs with.

#### The job guard

A command that a job runs cannot drive the engine the job runs under, or change its config file. The runner marks the job's environment with `BRIGADA_JOB_STATE_DIR` and `BRIGADA_JOB_CONFIG`, and brigada's commands check the marks. This guards against accidents. It is not a boundary, because an unconfined shell can unset the marks ([design §5.8](../design/05-workers.md#the-job-guard)).

#### The environment of a job

Every harness runs in a git worktree on your machine. Workers inherit your environment minus the credential scrub ([design §5.8](../design/05-workers.md#the-credential-scrub)). None of the scopes above keeps a check command, a test run or a kimi worker away from your remaining credentials or the network.

### Accounts

An agent's account is the login whose quota it spends. The label defaults to the harness name, which is right when each CLI has one login. For a second login of a CLI, offer it as another runner's agent with `account=<label>`. The two logins then keep separate quotas, caps and cooling.

- **Caps and headroom** count per account.
- **Cooling** follows the agent's quota scope, `quota_scope=`, and falls back to the account when the agent has none. opencode agents fill the scope in from their provider.

### At a vendor limit

When a worker hits its subscription limit, the agent's quota scope cools until the reset. An agent with no scope cools its account. Meanwhile the dispatcher skips every agent in that scope. The task that hit the limit gets the [automatic retry](#automatic-retry).

Status shows a `cooling:` line, not a queue entry:

```text
cooling: <harness>/<model> until <time> (scope <scope>)
```

An agent with no scope shows `(account <label>)`. A limit of one model line adds `, model <line>` inside the parentheses.

Cooling clears when the time passes. If you know the limit is lifted, clear it at once with `brigada agents reset <harness>/<model>`. That clears only the agents of that harness and model. The scope's other agents keep cooling until you reset them too or the time passes.

#### How long an agent cools

| The error | Cooling |
|---|---|
| Names a reset time | until that time, at most eight days |
| Names no reset, or a time that does not parse | 30 minutes |
| Is a throttle that names no reset | 30 minutes |
| Is kimi's monthly limit, which names no date | eight days |
| Is a [spent balance](#a-spent-balance) | eight days |

A reset further away than eight days is treated as suspect, so the cap applies. It binds the foreman too.

**kimi's monthly limit.** If the cycle renews sooner, kimi stays off for up to about a week longer than needed, unless you reset each kimi model with its own `brigada agents reset kimi/<model>`. A foreman turn that ends at this limit is held for the same eight days. The reset ends the agent's cooling, not that hold: [switch the foreman](#when-the-foreman-hits-a-limit) to another harness or model.

#### Claude's Opus and Sonnet limits

An Opus or Sonnet limit cools only the agents of that model line in the scope, and the dispatcher skips only those. Other models in the scope stay eligible.

- An agent counts by a short name such as `opus` or a full id such as `claude-opus-5-5`.
- The agent that failed cools too, even if its own name does not match.
- A session, weekly or general limit cools the whole scope. So does a completion that names no known model line.

#### How each CLI names a reset

| Harness | What brigada reads | Time zone |
|---|---|---|
| claude | a clock: `resets 6:40pm`, `resets at 9pm` | the zone in parentheses, else the machine's |
| claude | a weekday with a clock, short or full: `resets Mon 12:00am` | the same |
| claude | a date without a clock: `resets Dec 1` | the same |
| codex | `… or try again at Oct 24th, 2026 11:42 PM`, the same without a year, a clock such as `try again at 11:42 PM`, or a span such as `try again in 2h 15m` | the machine's |
| opencode | `… will reset at 2026-10-20 21:32:04`, seconds optional | a trailing `Z`, `UTC`, `GMT` or offset such as `+08:00`; else see below |
| qwen-code | a future `quota.reset_at` (unix seconds) in the JSON of an HTTP 402 `billing_error`, or a span in its weekly-credits error, such as `reset in 1 day and 9 hours` | none needed |

**claude:**

- A clock means today or tomorrow, whichever is still ahead.
- A weekday means the next such day, or next week's once it is past.
- A date means 00:00 of that day: the next day when it is today, next year's when it is past.
- A clock or weekday time that passed no more than 15 minutes ago, even just across midnight, is read as a retry in 2 minutes. The date form has no such grace.

**codex:** its clock and dated times get the same 15-minute grace.

**opencode:**

- A time without a zone is read in the machine's zone. That is a guess: if it is early, the next limit error cools the scope again. For Z.ai models (`zai-coding-plan/…` and `zhipuai…`) it is read as Beijing time.
- When the message names a window, such as `for 5 hour`, the scope cools no longer than that window.
- On 2.x, status 429 is a limit whatever the message says. The error types `provider.quota` and `provider.free-limit` are limits too, unless the status or message shows another cause, such as a login failure or a spent balance.
- When such an error's message names no reset, the scope cools for the `retryAfterMs` the CLI gives.

#### Throttles, spend limits and missing entitlements

**Throttles** come from the server, not from your plan's quota. They cool for 30 minutes, unless the text names a reset itself:

- **Claude:** `Server is temporarily limiting requests (not your usage limit)` and `Request rejected (429)`.
- **Codex:** `exceeded retry limit, last status: 429 Too Many Requests`.
- **kimi:** `provider.rate_limit`, or a 429.

**Spend limits and pooled budgets** count as limits, because a plan window or a cap reset also restores access. They cool until the reset the message names, or for 30 minutes:

- **Claude:** `You've hit your monthly spend limit`; `You've hit your individual spend limit`; `You've hit your org's monthly spend limit`; `You've hit your channel's monthly spend limit`; `You've hit your individual usage limit`; `You've hit your team's shared budget`; `This request exceeds your group's budget`; `Usage credits ran out before the response was finished.`; `spend limit reached`.
- **Codex:** `Your workspace is out of credits` and `You hit your spend cap`.

**A missing entitlement** is a model error, not a quota or balance failure:

- **Claude:** `Usage credits required for 1M context` and `<model> now requires usage credits`.
- **Codex:** `To use Codex with your ChatGPT plan, upgrade`.

Claude's `spend limit unavailable` stays an unknown error.

#### A spent balance

No clock resolves an empty account. Top it up, or have an admin raise the cap, then run `brigada agents reset <harness>/<model>` to clear the cooling at once. Until then the scope cools for eight days instead of 30 minutes, so the dispatcher does not run into the same error every half hour. `top` shows the account cooling.

These errors count as a spent balance:

| Vendor or CLI | Error |
|---|---|
| DeepSeek | HTTP 402, `Insufficient Balance` |
| opencode's pay-as-you-go credits | HTTP 402, `Insufficient balance` |
| qwen-code | HTTP 402 `billing_error` with no usable reset |
| Claude | `Credit balance is too low` or `Credit balance too low` |
| Codex | `Quota exceeded. Check your plan and billing details.` |
| Codex | `Your API key has reached its spend limit.`, `Your API project has reached its spend limit.` or `Your API organization has reached its spend limit.` |

#### When the foreman hits a limit

A limit or a spent balance on the foreman's own turn marks the foreman limited. The queue shows `foreman #N limited: …`, and no new turn starts on it. You choose:

- **Wait for the reset,** when the error gave a time. The limit ends then, and the foreman wakes by itself for the work that waited, with no message from you. This needs a running engine; a stopped one does it at its next start.
- **Switch:** `brigada project foreman --repo <origin-url> --harness <h> --model <m>`, with a different harness or model than the current pair. This clears the limit and wakes the new foreman for what waited.
- **Do nothing.** Approved plans keep running, because the routine rules (dependencies, fix rounds, retries, reviews) do not need the foreman. Anything that needs judgment waits.

**No reset time.** When the error gave none, the queue shows `limited, reset time unknown`. Waiting never clears that; only changing the foreman does. kimi's five-hour window message is the exception: `You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends.` It names no clock, so the foreman is held for the limit cooling, 30 minutes by default. It then wakes by itself, and is held again while the limit stands.

**Shared cooling.** The foreman shares its scope's cooling with the workers. A worker's limit on that scope cools the foreman's agent too, so its turns wait until the reset, but it does not mark the foreman limited. A foreman's limit cools the scope for the workers on it.

#### When the foreman's prompt is too big

A foreman whose prompt is too big for its CLI is held, shown as `foreman #N prompt_too_big: …` in the queue. Two things end the hold:

- **Another harness or model:** `brigada project foreman --repo URL --harness HARNESS --model MODEL`. It wakes the new foreman for everything that waited. Another effort alone does not end the hold.
- **A prompt that fits.** The entry says by how many bytes the prompt must get shorter. Shorten the foreman's instructions, for example, then send `brigada ask`. The entry names no number when the system refused the arguments and the environment together; then only the switch helps.

Until then, the turn is not retried, and its events and your messages wait. No sweep, event or `brigada ask` starts another turn; `ask` says that the foreman is held and why.

Only an attach's opening prompt can still be too big, because every foreman harness reads a headless prompt from stdin. The system's limit is per argument: 131,072 bytes on Linux.

### Automatic retry

When a worker's CLI fails for a transient reason, brigada retries the job once by itself. To park such failures for the foreman at once, set `task_auto_retry = false`.

| What failed | What brigada does |
|---|---|
| A task's first work job | One automatic restart on another ready agent, with a fresh session and a new branch. It carries the failed job's last progress. |
| A fix round | One retry, not a restart. The author's session resumes on the author's agent when it can still take it. Else the round runs fresh on another agent of the tier, on the task's branch, with the round's feedback (the check output or the review findings) in its prompt. |

These reasons are transient:

- a quota error or a spent balance;
- an authentication error;
- a rejected model;
- a setting the CLI cannot use, or a Claude Code that is too old;
- a server error after the run had begun to answer, or another CLI error brigada does not recognise;
- a lost runner;
- a run cut off at its output token limit that left no result block.

A second failure, or one that is not transient, parks the task for the foreman. So does a transient failure when no other agent can take the job or the task's restart cap is spent. Two other cases have rules of their own:

- **The worker returned `failed`, or the rounds are spent:** [When an attempt fails](#when-an-attempt-fails).
- **The CLI could not reach its vendor, and the run had not sent a message or called a tool:** [Infrastructure outages](15-known-limits.md#infrastructure-outages).

### Broken agents

When an agent cannot work, brigada marks it broken and gives it no more jobs. It appears in the needs-you queue with the reason, and you get a notification. Fix the cause, then reset the agent:

```sh
brigada agents reset <harness>/<model>
```

The name is the pair that `status` and `stats` print. The reset applies to every runner's copy of that agent, and prints how many agents matched. The old spelling `agent reset` works too.

| An agent is broken when | A held foreman's turn says the agent | What brings it back |
|---|---|---|
| Its CLI reports an authentication failure | is broken, its login is refused | Log the CLI in again, then reset. |
| Its provider rejects the model: the account cannot use it, or it does not exist | is broken, its model is rejected | Pick another model or fix the account, then reset, or remove the agent. |
| A setting of yours, an environment variable, is one its CLI cannot use | is broken, a setting is refused | Correct the variable, restart brigada, then reset. |
| brigada refuses the whole harness, as it does dsh today | is broken, brigada refuses this harness | No variable or restart lifts this. Reset once brigada isolates the harness. |
| Its Claude Code is too old to limit a turn's tools with `--tools` | is broken, Claude Code is too old | Update Claude Code, then reset, or remove the agent. |
| Its last two jobs both failed | is broken by repeated failures | Nothing to do: [brigada probes it](#repeated-failures). |
| Its runner has not been heard from for 15 minutes | has a runner that is away | Nothing to do: it comes back as soon as its runner polls again. |

Only repeated failures are probed. Every other broken agent waits for your reset, or for its runner.

#### What the needs-you line says

- **A rejected model:** `model rejected: <the provider's words>`. It always points you at `brigada agents`, where you see whether the CLI still offers the model.
- **A setting the CLI cannot use:** ``unusable setting <VARIABLE>: <what is wrong>; fix it, then `brigada agents reset <harness>/<model>` ``. The command is ready to copy. The line never shows the variable's value. The agent is out from the first job that meets the setting. The runner reads its environment when it starts, which is why you restart brigada first.
- **An old Claude Code:** ``CLI too old: Claude Code has no `--tools`, which limits a turn's tools; update it, then `brigada agents reset <harness>/<model>` ``.

Such a Claude Code answers `unknown option '--tools'` on stderr and exits 1 before a model runs. Claude Code's changelog first names `--tools` at 2.1.0, as already existing. Each model is an agent of its own, so every model that ran such a turn needs its own reset.

#### Repeated failures

The runner probes the CLI 5 minutes after the agent was marked broken. A passing probe clears it. After a failing one, brigada doubles the wait before the next probe, up to one hour. When you know the CLI is fixed, the reset clears the agent at once.

These failures say nothing about the agent and do not count toward the two:

- a limit or a spent balance;
- an [infrastructure outage](15-known-limits.md#infrastructure-outages);
- a failed setup command;
- a push of the runner's that failed;
- a branch the branch guard refused;
- a check that [could not run](07-plans.md#a-check-that-could-not-run);
- a prompt too big to start the CLI with;
- a session the CLI no longer knows.

#### When the foreman's agents are broken

A foreman's turn waits while every agent of its harness and model is broken or on an away runner. It runs by itself, with no new message, once one is ready again. [A foreman's turn with no agent ready](#a-foremans-turn-with-no-agent-ready) says when a runner counts as away and which runner a tied turn waits for.

The turn's `held:` line in `brigada status` and `brigada top` says what is wrong, in the words of the table above, and what to do:

- When only a reset helps, the line carries the command.
- After repeated failures, it says when brigada tries the agent again: at a time, or when its runner next polls.
- For an away runner, it says when that agent's own runner was last seen (`last_seen` in the status JSON). After an engine sleep, that time is the wake-up.
- For a tied turn, it names the runner (`runner` in the JSON).

Switching the foreman to another harness or model carries the waiting turn there.

**Known limit.** A runner may disappear after it was last seen in the second half of the queue-limit window with a free slot. That turn can then still fail once before the away hold starts. The next turn waits. If the wake already had two failed attempts, that failure stops it.

### Capacity

Set caps to bound how many jobs run at once. There are five layers: this runner, the account, the model, the plan and the whole engine (`caps.*` keys, [section 13](13-configuration.md#13-configuration-reference)). A job starts only when every layer that applies has room.

- **A task blocked only by full caps** waits in the queue and starts when a slot frees. It is not parked, and nobody is notified.
- **A foreman turn** is never held back by the plan or model caps, and goes ahead of queued task jobs. While it runs, it still counts as use of its account, runner, global and model caps. So it can leave a worker on the same model waiting.

`brigada capacity` prints the caps and their use once. `brigada top` shows the whole engine live.

#### Cost weights

`cost.<harness>/<model>` is an agent's relative weight. It defaults to the agent's tier: light 1, standard 2, heavy 3.

- **Dispatch:** a dearer agent is picked less often, unless its record is clearly better ([How an agent is picked](#how-an-agent-is-picked)).
- **The foreman** sees the weight when it decides which tasks can wait for a cheaper agent. When it plans, it can read each agent's tier, configured effort (or `default`), cap, running jobs, quota state and cost weight. The engine enforces the caps whatever the foreman believes.

#### The tables of `brigada capacity`

| Table | What it lists | When it shows |
|---|---|---|
| AGENTS | each agent's tier, effort, cost weight, running jobs against its effective cap with the layer that binds it, and quota: `ready`, `cooling until` a local time, or `broken` | always |
| LAYERS | each cap layer with its key, cap, use and queue | always |
| PINS | each queued job pinned to an agent: its job, task, kind, agent, whether the pin can place (`ready`, `cooling until` a time, `broken` or `capped_at_0`) and the cap hold, if any | when there are pins |
| HEADROOM | the project, the account and the cap that task workers see there | when a project's foreman reserves [headroom](#headroom) on its account |

- **The effective cap** is the smallest of the agent's own runner, account and model caps and the global cap.
- **The scope** is the project of the repository you are in. `--project URL` names another. Outside a repository, it shows every project's.

#### The `brigada top` view

`brigada top` redraws the engine full-screen. `q` quits and `p` pauses the refresh. From top to bottom it shows:

1. the header, and the slots row or a [band](#bands-in-top);
2. the needs-you box;
3. the FOREMAN and JOBS boxes, each only when it has lines;
4. the PLANS box;
5. the AGENTS box;
6. the EVENTS box.

The boxes are rounded and stand in one column at every width, with no blank row between them. Flags:

- **`--interval`** is the fetch rate, 2s by default.
- **`--project`** makes every section show that one project. Without it, they show the whole engine, whatever the working directory, also when the engine has one project.
- **`--no-start`** stops the view starting an engine.

With `--project`, two entries still show that are not the project's: a broken agent, because agents belong to no project, and the engine's entry for an abandoned drain. A broken agent shows in the needs-you queue, and with its reason in the AGENTS box. The refresh reads them all in one status call.

When the output is not a terminal, `top` prints one plain snapshot and exits.

Under the header, dim and one row per line, sits [the hint](#the-hint-in-status-and-top) that `status` prints about unregistered or newer models. The piped snapshot has it too.

#### Header and slots in `top`

The header shows the brand mark `▙ brigada`, the scope and the engine's uptime. At the right end are the clock and `q quit  p pause`. Only the `▙` is coloured.

- **The scope** is the repository's short name with `--project` or when the engine has one project, and `N projects` otherwise.
- **The uptime** reads `45s` under a minute, `33m` under an hour and `11h33m` after, truncated. The seconds stay in the clock.

The slots row shows the global slots against their cap: a `━` meter of up to 18 cells with `3/8 slots` beside it. At the right end are the run, queue, held and needs counters. The held and needs counters are coloured only above zero.

- **The meter** fills in proportion to the use, with at least one cell once the use is over zero. It takes the accent colour, or the warning colour when the use reaches the cap. The rest is dim, in the same glyph.
- **No meter:** the row reads `2/none slots` with no cap, `0/0 slots` with a cap of 0, and `?/? slots` when the capacity could not be read.
- **On a tight row,** the meter shrinks, and is left out under 4 cells.

#### The needs-you box

This box comes first and is always visible. It is red with entries, and its title carries the queue's full count: `NEEDS YOU 3`. When the queue is empty, the box is grey, has no count and holds a dim `✓ nothing needs you` row.

It shows at most three entries, one `!` line each. `+N more (brigada status)` counts the rest. In a longer queue, broken agents and an abandoned drain are chosen first.

- **A task or a plan** shows as `! #N <reason>`. A plan with no reason shows its title and `awaiting approval` or `needs foreman`.
- **An agent** shows its `harness/model`.
- **A foreman or project entry** shows the repository's URL.

An entry that has an action ends in it. The commands start in one column, placed so that the widest ends at the right edge. A command is never cut; a long reason is cut instead.

| Entry | Action |
|---|---|
| A plan awaiting approval | `→ brigada plan approve N` |
| A task held by a rule | `→ brigada land approve N`; the reason stops before the commands it embeds |
| A held release | `→ brigada release approve N`; the reason stops there too |
| A landing that waits to push | `→ brigada push approve`, with `--repo URL` unless the view is unscoped with one project |
| A broken agent | `→ brigada agent reset <harness>/<model>` |

Every other entry has none. That includes `push by hand: <command>`, a plan parked for the foreman, and a waiting push that needs `--repo` when its plan is not listed.

#### The PLANS box

Every job of a listed plan sits under its plan. Live plans come first, in id order. Finished plans follow, newest first (highest id first), one line each: `#N <title>` and how it ended.

```text
#101 brigada  Fix events strip      reviewing round 2
#102 brigada  Top polish             ■■□□□  2/5
```

The end of a plan's line, at the right edge of the box, says how it stands:

| The plan is | Its line ends in |
|---|---|
| active | one cell per task and `done/total`, as `■■■■■■□□  3/8` |
| neither active nor finished | `awaiting approval`, `reviewing round N` or `needs foreman` |
| finished | `done` (green) or `cancelled` (red) |

- **The title** is cut to leave room for the widest end.
- **The repository's short name** follows the id when more than one project shows.
- **The count** takes a done task only once it is landed, or when its class never lands. The total leaves out cancelled and retired tasks.
- **When the cells would take more than a third of the width,** the line ends in just `done/total`.

**The border.** A dim note reads `N live · M finished`, counting the finished plans listed and hidden. It reads `none live · M finished` when plans exist and none is live, and is left out until the first status arrives.

**The legend.** The border also carries a legend of the cells, each in its colour: `■ landed  ■ done  ■ running  □ queued`, or `■ landed  ▣ done  ◆ running  □ queued` with no colour. It leaves out parked, and is dropped when it does not fit.

**No live plan.** When plans exist and none is live, a dim `idle: last work landed HH:MM` row ends the finished lines, with the time of the newest landing the view has kept. It is left out when none is kept.

**No plans at all.** The box reads `no plans yet. Give the foreman something to do:`, the command `$ brigada ask "fix #12"` and `Plans and tasks appear here. What needs you shows above.` The EVENTS box reads `no events yet`. Until the status has been read, the PLANS box reads `none`.

#### Task cells

The cells follow the task order and leave out cancelled and retired tasks. With colour and UTF-8 they tell apart by colour. Otherwise each state has a glyph of its own:

| Task | Colour | No colour | ASCII |
|---|---|---|---|
| landed, or done when its class never lands | green `■` | `■` | `#` |
| done, not landed | teal `■` | `▣` | `=` |
| with a running job | accent `■` | `◆` | `>` |
| parked (`needs_foreman`, `needs_user`, `failed`) | red `■` | `!` | `!` |
| any other | dim `□` | `□` | `.` |

#### Job and task rows

The running jobs come first under a plan's line, then a line per task that is still live work:

```text
▸ #342  clip frame to terminal height  work  claude/sonnet@high  3m12s  Edit
? #333  agent order  held: waiting for a free account slot on opencode
⇡ #330  events wording  landing: waiting (retry at 11:10, last exit 1)
```

| Mark | Row |
|---|---|
| `▸` | a running job |
| `?`, yellow | a held task, and what it waits for |
| `↺` | waiting on an infra retry |
| `!` | parked for you, with the needs-you reason |
| `⇡`, teal | done, not landed, with no job that speaks for it. It says `queued` for a queued land job, and `not landed` when the task carries no word. |
| `·`, dim | queued, waiting on its dependencies, or in review. A plan that is not active lists no queued or waiting tasks. |

A reviewing plan whose review no job has started shows a dim `· plan review queued` line.

A running row has fixed columns, two spaces apart: the mark, the task id, the title, the kind, the agent, the age and the last event.

- **The title** is cut first on a tight line, down to 8 columns. A job with no task has an empty id and `job #N` as its title.
- **The agent** is `harness/model@effort`. A name of more than two `/` segments keeps its first and last, so `opencode/zai-coding-plan/glm-5.3` reads `opencode/glm-5.3`.
- **The age** reads `45s`, `9m04s` or `1h02m03s`.
- **The last event** is the tool's name alone. It is left out under 80 terminal columns, and one still too long is cut at the line's end.
- **A row with no running job** puts its wait text in the kind column, and the text runs to the end of the line.

**The spinner.** With colour and UTF-8, the full-screen view turns the `▸` into a spinner, redrawn every 120 ms with no fetch of its own. It stays a static `▸` with no colour, in a piped snapshot, while paused and while the engine band shows.

**Column widths.** The columns line up across the rows of a box, and each box has its own widths. In the full-screen view, a column of any box only ever widens, so a row that comes or goes does not resize the rest. A terminal resize starts the widths over. A piped snapshot sizes each column from the rows it prints.

#### The FOREMAN and JOBS boxes

They hold the jobs that no listed plan claims: a foreman turn in FOREMAN, any other job in JOBS. Dim lines add what no job line says:

- **FOREMAN:** your messages waiting for the foreman, as `2 messages for the foreman`.
- **FOREMAN:** each foreman slot that is not free, with its state, label and the local time since, as `foreman slot: attach (attached chat) since 11:10`. A headless turn whose job runs has no such line, because its job line speaks for it.
- **JOBS:** `runner restarting after N running job(s)` while a runner restart waits behind running jobs.

#### The AGENTS box

A cell shows an agent's mark, its name, its tag, its running jobs against its effective cap, and its quota.

| Quota | Mark | Text |
|---|---|---|
| ready | green `●` | none |
| cooling | yellow `↺` | `until HH:MM`, after the model line when only one cools |
| broken | red `✗` | a short reason, cut to its cell; `broken` when the needs-you queue has none |

- **The name** is `harness/model`, shortened as in a job row and padded to the widest listed name.
- **The tag** is the tier's first letter in upper case (`?` for none), a `×` and the cost weight, as `H×3`, `S×2` or `L×1`. It is dim and padded to the widest listed tag.
- **Running jobs** are one cell per slot of the [effective cap](#the-tables-of-brigada-capacity), filled up to the running count, as `■□□`. With no cap, a cap of 0 or a cap over 8, the text of `brigada capacity` shows instead, as `2/none`.
- **Colour:** a running agent's name is violet for claude, blue for glm, mint for dsh and dim for any other. The agent column of a running job row takes the same colour. An idle agent's name is dim.

**Order.** Agents go in the byte order of their full `harness/model` name. So a family stays together, and a row moves only when an agent is added or removed. The state shows through the mark and the colours alone. An agent that is off never lists: an effective cap of 0 and nothing running, whatever its quota or health.

**Columns.** The cells fill two columns of equal width, row by row, when every listed cell fits its column whole. Otherwise there is one column. A broken agent's longer reason does not count toward the fit.

**The border** carries a note. Its parts are joined by `·`, and each is left out when it does not apply:

- `N broken` (red) and `N cooling` (yellow), counting the listed agents;
- `all ≤ global N`, when the global cap sits below some agent's own cap or an agent has none;
- `M off`, for the agents that are off.

It reads `all ready` when no agent is broken or cooling, none is off and no layer caps anything. A note that does not fit is cut from its end, each surviving part keeping its colour, or left out.

#### The EVENTS box

The newest user-facing events sit at the bottom, one per row, newest on top. A tall screen shows up to 10 rows.

```text
10:02  task  #328  landed  CHANGELOG entry for #181
09:40  plan  #99   done    top keeps its last column
```

The columns are the clock time (with the date on another day), the kind, the number, what happened and a title. Every column starts in one place, two spaces apart. A column blank on every row takes no room.

- **The kind** is mostly `plan`, `task`, `review`, `agent` or `engine`. Others, such as `release` and `retro`, show too, and `role` for historical role-schedule events still in the log.
- **The title** is the plan's or the task's. A review shows its task's title, or its branch when it has no task. An agent row shows its name and quota. The title is blank when the plan or task is no longer listed.
- **A narrow box** gives up the title first, cut with `...`, and leaves it out under 8 cells.
- **Only the what-happened cell** takes colour.
- **A landed task** reads as one row: its `done` row is hidden once it has a `landed` row.

Job bookkeeping and messages do not show. `top` keeps the newest 50 events across redraws, so a busy run never empties the list.

**The foreman's report** is not in the list. Its first line sits dim in the right of the top border, without its `**` and backtick marks and cut to fit. It can say what the needs-you queue does not. `brigada status` keeps the full text.

#### Bands in `top`

A band is a full-width line under the header. The first three take the place of the slots row. The last has a line of its own, under the hint:

| Band | When | What it says |
|---|---|---|
| `✗ ENGINE UNREACHABLE`, red | the dial failed, `--no-start` with no engine included | `retrying · data is 42s old` (`no data yet` before the first fetch), and `brigada start` at the right edge |
| `✗ engine: <its text>`, red | a running engine answered a fetch with an error | the same retrying part, and no action |
| `\|\| PAUSED`, yellow | you pressed `p` | `at HH:MM:SS · ages frozen`, and `p resumes` at the right edge |
| `\|\| DISPATCH PAUSED`, yellow | a dispatch pause: `brigada pause`, or `brigada stop --engine --drain` | the scope, the start, `drain` for a drain (then `abandoned` for an abandoned one), the jobs still draining (`drained` once none is) and the queued jobs it holds |

- **When a fetch fails,** the view keeps the last data and retries. Every line below the band is one dim colour with no tint, so old data does not read as live. The header's clock turns red, and its uptime is left out.
- **While you pause the view,** the sections keep their colours and the job ages stop at the pause time. The header's clock and uptime keep running.
- **When an error and your pause both apply,** the error band shows.
- **Dispatch pauses** have one band each, apart from the `p` band. A queued job a pause holds is not counted in the `held` counter.
- **On a narrow screen,** the middle part is left out before the first part is cut.

The bands are dark text on a solid colour, and plain text with no colour.

#### When the terminal is small

The frame never has more lines than the terminal is tall. When the view is taller, lines drop one at a time until it fits. They go in this order, each kind from the bottom of the view upward:

1. event rows 3 to 10, then row 2;
2. finished plans' lines, with the idle row;
3. the blank rows around a band;
4. queued `·` lines, including `(waiting on ...)` and `(review)`;
5. idle agent rows, uncounted: every agent in the row has no running job and is neither cooling nor broken;
6. held `?`, retry `↺`, landing `⇡` and parked `!` lines, and the dim lines of FOREMAN and JOBS;
7. running `▸` lines;
8. every other line: event row 1, the remaining agent rows, each plan's own line and the placeholders, then the slots row last.

- **A box's borders** go right after its last row, so an empty box never shows.
- **Spare rows.** A drop may leave the frame a row or two short. A spare row goes back to a running line whose box and plan line still show. When none can return, the frame stays short.
- **What never drops for another line:** the header, the bands, the hint line, and the needs-you box with its borders. On a screen too short for them, the frame is cut from the bottom, into the needs-you box.
- **Below 60 columns** the boxes stay. A header whose keys do not fit whole drops them and moves the clock to the right edge.
- **A terminal resize** redraws at once from the data the view already holds, also while paused.

`top` measures text in terminal cells: a CJK or emoji character takes two, a combining mark none. A cut falls between characters, never inside a wide one, so every boxed row is exactly the frame's width.

#### Colours and glyphs in `top`

At 256 colours and true colour, each `!` row in every box sits on a dark red, and each running job row on a dark blue. The tint sets the row's text colour as well as its background, so it reads on a light theme. It covers the row's padding inside the borders. At 16 colours and with `NO_COLOR`, the rows carry no tint.

Without UTF-8 in the locale, every glyph the view draws has an ASCII fallback, so the plain style reads the same. Task titles, reasons and report text stay as they are. [Task cells](#task-cells) have their own table; the rest are:

| Glyph | ASCII | Used for |
|---|---|---|
| `▙ brigada` | `brigada` | the brand mark |
| `━` | `=` | the slots meter |
| box borders | `+`, `-` and `\|` | the boxes |
| `▸` | `>` | a running job |
| `↺` | `->` | a retry, a cooling agent |
| `→` | `->` | an entry's action |
| `✗` | `x` | a failure, a broken agent |
| `●` | `*` | a ready agent |
| `✓` | `ok` | nothing needs you |
| `■`, `□` | `#`, `.` | an agent's slots |
| `×` | `x` | an agent's tag |
| `·` | `\|` | between parts, a queued row |
| `≤` | `<=` | the global cap note |
| `⇡` | `^` | a landing line |

### Headroom

With `headroom = true` (the default), brigada keeps one slot free for the foreman. A project's task workers see the cap of its foreman's account lowered by one, never below zero. That account is the one of the agents that offer the foreman's harness and model. To let workers use every slot, set `headroom = false`.

- **Slots only.** Headroom is about parallel slots. It does not stop a vendor quota from running out.
- **It needs a cap.** It acts only where a `caps.account.<label>` cap is set.
- **The foreman's own turns** ignore headroom and use the full cap.
- **A cap that is merely full,** lowered from 2 to 1, say, still waits for a slot.

**A cap of 1.** With a cap of 1 on that account, task workers do not run there at all: the account counts as [capped at 0](#when-a-tier-has-no-available-agent) for task jobs. A task whose only agents sit on it falls back to another tier or account instead of waiting forever. If nothing else can serve it, the queue limit parks it.

[Back to the guide](../GUIDE.md) · [Previous: Plans, checks and reviews](07-plans.md) · [Next: The record and stats](09-record.md)
