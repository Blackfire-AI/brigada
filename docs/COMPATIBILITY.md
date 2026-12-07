# Compatibility

What brigada 1.0 promises until 2.0.

**Experimental** marks a surface that is not frozen yet: until 2.0 it may change in any release, including a patch release, and what is promised about it is that it is there, not how it works.

## What is covered

**The CLI commands and their subcommands.** The top-level commands are `init`, `doctor`, `remove`, `instructions`, `attach`, `ask`, `review`, `engine`, `runner`, `start`, `pause`, `resume`, `config`, `stop`, `mcp`, `status`, `wait`, `report`, `task`, `project`, `history`, `stats`, `retro` (experimental), `capacity`, `top`, `cancel`, `agent`, `agents`, `plan`, `budget`, `recover`, `diff`, `land`, `push`, `logs`, `version` and `help`. The subcommands are `instructions convert`, `instructions diff` and `instructions show` (`instructions convert` and `instructions show` are experimental); `task submit` and `task restart` and `task retire`; `project foreman`, `project list`, `project set`, `project show` and `project import`; `agent reset`; `agents add`, `agents remove`, `agents update` and `agents reset`; `plan approve` and `plan reject`; `land approve` and `land reject`; `push approve`; and `hold yield` and `hold confirm`, which stay as no-ops that always exit 0. A bare `brigada` is `attach`. Their names and subcommand names keep working.

**Experimental: `doctor`.** `brigada doctor` is there, with the common `--state-dir` and `--config` and no other flags, but what it prints will evolve. It writes no local files; its probe pushes a scratch ref to the remote and deletes it again.

**The CLI flags.** Every command takes `--state-dir DIR` and `--config PATH`. A command's other flags are frozen only where they are listed here; anything else its `--help` prints may change. The frozen flags:

- `init`: `--repo`, `--remote`, `--yes`, `--probe`, `--verbose`, `--accept-limited`, `--check`, `--tools`, `--foreman`, `--agent` (repeatable), `--no-wiring`, `--parallel`, `--all`, `--overwrite-config`, `--signed-in`, `--now`, `--take-default`, `--base` (additive 1.x extension, experimental).
- `instructions convert` (experimental): `--yes`.
- `remove`: `--yes`, `--cancel`, `--delete-config`.
- `attach`: `--force`, `--no-start`, `--model`, `--effort`.
- `ask`: `--repo`.
- `review`: `--branch` (required), `--repo`, `--no-start`.
- `engine`: `--idle-minutes`.
- `runner`: `--harness`, `--model`, `--worker-script`, `--agent-file`, `--classes`, `--labels`, `--max-parallel`, `--agent` (repeatable), `--no-start`.
- `start`, `config`, `version`, `agents`, `hold yield`, `hold confirm`: no flags beyond the common two.
- `pause`, `resume`: `--repo`, `--no-start`. An empty `--repo` (and its absence) is the engine's scope.
- `stop`: `--engine`, `--drain` (which needs `--engine`: pause the engine and wait out its running jobs before stopping).
- `mcp`: `--coordinator`, `--client`, `--socket`.
- `status`: `--line`, `--all`, `--plan`, `--json`, `--reports-since` (additive 1.x extension), `--no-start`.
- `wait` (additive 1.x extension): `--plan`, `--task`, `--for`, `--cursor`, `--timeout`, `--interval`.
- `report` (additive 1.x extension): `--job`, `--latest`, `--json`, `--no-start`.
- `task submit`: `--repo`, `--base`, `--spec`, `--check`, `--title`, `--harness`, `--tool-grant` (repeatable), `--no-start`.
- `task restart`: `--note`, `--continue-stopped` (additive 1.x extension, default false: start the fresh attempt from the pushed branch of the time-capped or stalled run that parked the task instead of the base; refused for a task not parked by such a run), `--no-start`.
- `task retire`: `--reason` (required), `--no-start`.
- `project foreman`: `--repo`, `--harness`, `--model`, `--effort`, `--no-start`.
- `project list`: `--no-start`.
- `project set` and `project show`: `--repo`, `--no-start`.
- `project import`: `--repo`, `--file`, `--yes`, `--no-start`.
- `history`: `--plan`, `--task`, `--job`, `--limit`, `--all`, `--raw`, `--no-start`.
- `stats`: `--no-start`.
- `retro` (experimental): `--repo`, `--json`, `--no-start`.
- `capacity`: `--project`, `--no-start`.
- `top`: `--interval`, `--project`, `--no-start`.
- `cancel`: `--no-start`.
- `agent reset` and `agents reset`: `--no-start`.
- `agents add`: `--classes`, `--effort`, `--now`; `agents update`: `--yes`, `--dry-run`, `--foremen`, `--now`; `agents remove`: `--now`.
- `plan approve`: `--and-stop-asking`, `--no-start`; `plan reject`: `--no-start`.
- `budget`: `--repo`, `--wakes`, `--no-start`.
- `recover`: `--repo` (repeatable), `--snapshot-dir`.
- `diff`: `--stat`, `--repo`, `--no-start`.
- `land`: `--onto`, `--repo`, `--landed` (repeatable), `--no-check`, `--no-start`; `land approve`: `--and-stop-asking`, `--no-start`; `land reject`: `--no-start`. The command and flag names are frozen; the land gate's holds and the land job's internals are experimental.
- `push approve`: `--repo`, `--no-start`. The push gate's mechanics are experimental.
- `logs`: `--check`, `--follow`, `--tail`, `--task`, `--no-start`.

**The operator's machine-readable output.** The JSON line `brigada wait` prints and its exit codes (0 an event, 3 the engine not answering, 4 the timeout), with the field and event names the user guide lists, keep their names and meaning; new fields and events may be added, and the cursor is opaque. So do the status JSON fields the guide lists for scripts (plans, needs-you entries, the report and the reports after an id) and the report `brigada report --json` prints.

**The project file, `.brigada/project.yaml`, schema 1.** The file starts with `schema: 1`. The engine reads only that version. A file with any other schema number is refused with an error that names the version, so an old binary never guesses at a newer file. The format is the flat subset: top-level `key: value` entries whose value is a scalar, a flow list or a block list; the `instructions` role map and the `instructions_base` map are the supported nested-map exceptions. Schema 1's keys, and nothing else:

- `schema` (required): `1`.
- `repo` (required): the repository's canonical URL.
- `instructions_file`: the compatibility alias for `instructions.worker`, a repo-relative markdown file. Setting both keys is refused.
- `instructions`: a map from `foreman`, `plan_review`, `worker` and `reviewer` to repo-relative files; an empty path uses `.brigada/instructions/<role>.md`.
- `skills_dir`: the repo-relative skill directory, default `.brigada/skills`.
- `instructions_base` (experimental; `brigada instructions show [role]` prints a role's effective text, `status` and `status --json` show each role's base, `base_version`, `base_digest`, `base_bytes` and the rules' `bytes`): a map from `foreman`, `plan_review`, `worker` and `reviewer` to `default` or `none`; a role it leaves out, and a file without the key, is `none` (a new project's `brigada init` writes `default` for the four roles, or `none` with `init --base none`; an existing project gets no key, and `brigada instructions convert <role>` (experimental) sets it for one role after you confirm), which runs the role file as the whole text, as before the key existed, and composes every prompt byte for byte as before. On `default` the role's prompts carry the shipped default in its own delimiters (`<worker-default>` and the other roles' equivalents) before the role file; the per-file and per-prompt bounds count the project's texts only. A retro's work, fix and review prompts carry, for each role it may edit on `default`, that role's shipped default as read-only reference in a `<retro-base role="…">` section after the evidence, at most 32768 bytes on top of it; a retro edits the role file (the rules) only, never the base or `instructions_base`. The retro templates move to versions 3 (work and fix) and 2 (review), and the `status` warning about missing retro-offer guidance (`retro_guidance_missing`) applies only to a foreman on `none`. Migration 0101 records each task's base with its defaults version and digest (`tasks.instructions_base`, `instructions_base_meta` and the reviewer's pair); an older binary refuses a store it has migrated.

The role map, `skills_dir`, and optional `skills` tool arguments are additive 1.x extensions. Existing files using only `instructions_file` remain valid.
- the project settings: `approval_max_tasks`, `approval_budget` (experimental), `approval_classes`, `approval_protected_paths`, `approval_tool_grants` (experimental), `gate_plan`, `gate_land` (experimental), `gate_push` (experimental), `approval_tiers`, `approval_restarted`, `approval_retro` (experimental), `land_target` (experimental), `after_land` (experimental), `land_ready` (experimental), `land_batch_max` (experimental), `retro_min_tasks` (experimental), `default_check`, `worker_tools`, `setup` (experimental), `setup_cache_key_files` (experimental), `setup_timeout_minutes` (experimental), `check_timeout_minutes` (experimental), `extra_repos`, `foreman_rotate_tokens`, `plan_files` (experimental), `plan_file_branch` (experimental), `branch_retention_days` (experimental), `tracker` (experimental) and `tracker_url` (experimental).

The tool-grant allowlist (`tool_grants`, `approval_tool_grants`, experimental) is `Bash(git merge --no-commit:*)`, `Bash(git checkout:*)`, `Bash(git restore:*)`, `Bash(git cherry-pick -n:*)` and `Bash(git add:*)`. The earlier spellings `Bash(git merge:*)` and `Bash(git cherry-pick:*)` stay accepted wherever a grant is read or written, and map onto their narrow forms: a store, plan file or setting recorded with them keeps loading (issue #277).

Within schema 1, new keys are added as optional keys. A file that worked before keeps working, and a key that is absent means the same as before. An unknown key is refused with the key named. The plan review is experimental: `plan_review` is a local-only setting, so the file refuses it by name, and the dotted `plan_review.tier` and `plan_review.effort` cannot be written in the flat schema at all — a key with a dot is refused as a malformed line; both are set with `brigada project set`. `foreman_wakes_per_day` is local-only and set with `brigada budget --wakes`. The local setting `instructions` remains the worker-text override; the committed `instructions` key takes a role map, not inline text.

**The config file** — `$XDG_CONFIG_HOME/brigada/config`, else `~/.config/brigada/config`, or the path `--config` names. One `key = value` per line; an unknown key is refused, so a typo cannot silently tune nothing. Its keys are `state_dir`, `idle_minutes`, `notify`, `notify.webhook`, `snapshot_dir`, `retention_days` (experimental), `headroom`, `default_reviewer`, `task_auto_retry`, `foreman_wakes_per_day`, `rounds.fix`, `rounds.review` and `rounds.restart` (all three experimental), `time_cap_minutes.<kind>` (experimental; the kind is `work`, `fix`, `review`, `plan_review`, `foreman` or `land`), `review.tier`, `review.effort`, `review.family` (`prefer`, the default, or `require`; a default behavior change in 1.x, as are the permission defaults listed under Breaking changes: under `prefer` a review no longer waits for another model family but falls back to the same family or the author's own agent within the review tier's floor — never below it — labelled in history, and `init` warns instead of stopping on fewer than two families, while `require` restores the earlier wall), the concurrency layers `caps.global`, `caps.plan`, `caps.runner`, `caps.account.<label>` and `caps.model.<model>`, `cost.<harness>/<model>`, `tier.<harness>/<model>`, `permission.<harness>/<model>`, `read_scope.<harness>/<model>`, `tools.claude/<model>` (deprecated, the alias of `permission.<harness>/<model>`) `env.<harness>.<VAR>` and `tracker.<host>.token` (a `keychain:<item>` or `file:<path>` reference, resolved when `issue_read` fetches and never reaching a job, the store, a log or an error). A `time_cap_minutes.<kind>` value is a positive whole number of minutes; the runner's internal negative-means-off convention for a class cap cannot be expressed from the config file.

**The foreman's MCP tools.** The `brigada mcp` bridge offers these tools to the foreman — the same set for a headless turn and an attached chat — with these arguments:

- `plan_create`: `title` and `tasks` (both required). Each task takes `spec` (required), and may take `title`, `name`, `deps`, `base`, `continue`, `check`, `class`, `tier`, `effort`, `review_tier`, `review_effort`, `caps`, `extra_repos`, `skills`, `wait_landed`, `tool_grants`, `closes` (experimental), `refs` (experimental) and `retro` (experimental: the plan's one task, answering the open retro offer).
- `plan_amend`: `plan` (required). It may take `add`, `cancel`, `retier`, `respec`, `note` and `retarget`. `add` takes the same task fields as `plan_create` but `retro`, which `plan_amend` never adds; `cancel` is a list of items, each a task reference (by name or id) or an object `{task, reason}` with `task` required and `reason` optional, recorded verbatim on the cancel event, a cancel without one recorded as "no reason given"; `retier` (experimental) is a list of entries naming a `task`, each of which may set `tier`, `effort`, `review_tier`, `review_effort`, `caps` (merged key by key) and `skills`; `respec` (experimental) is a list of entries naming a `task` with a `spec`, a `mode` (`replace` or `append`), `skills`, `tool_grants`, `closes` (experimental) and `refs` (experimental); `note` (experimental, additive 1.x extension) is a list of entries naming a `task` with a `note`: it replaces the task's pending note, an empty `note` clears it, and it is refused for a done, cancelled or retired task; `retarget` is a list of entries naming a `task` with its new `deps`, and may set `base` and `continue`.
- `plan_accept` (experimental): `plan` and `reason` (both required). It accepts a plan the plan review parked at `needs_foreman` as reviewed, and the plan proceeds as a spent round's verdict does.
- `answer`: `task` and `text` (both required).
- `task_restart`: `task` (required), `note` and `stop_running` (additive 1.x extension, default false): true also restarts a task whose job is live, stopping a running job keeping its branch and seeding the fresh attempt from it; the stop rides the heartbeat as the `stop_running` answer, which a runner that predates it logs and ignores, its run going on to its own end, which then queues the fresh attempt; and `continue_stopped` (additive 1.x extension, default false): true starts the fresh attempt from the pushed branch of the time-capped or stalled run that parked the task instead of the base, refused when the task was not parked by such a run and when combined with `stop_running`.
- `task_cancel`: `task` (required) and `reason`; a cancel without a reason is recorded as "no reason given".
- `task_retire` (experimental): `tasks` and `reason` (both required); `tasks` is a list of task references (by name or id).
- `land_retry` (experimental): `task` (required).
- `check_log` (experimental): `job` (required), `offset` and `limit`.
- `ask_user`: `text` (required).
- `retro_mark` (experimental): `task` and `reason` (both required). It marks the task for a retro with a reason of at most 512 bytes, and is refused for a longer one, a task of another project, one that is no `implement` task, a retro task, a settled task at or before the retro cursor, and a fourth mark.
- `retro_decline` (experimental): `reason` (required). It declines the project's open retro offer, and is refused when no offer is open or the offer already has a task.
- `status`: `instructions`, `all` and `json`, all booleans, and `plan`, a plan id.
- `history`: `plan`, `task` and `limit`.
- `issue_read` (experimental): `number` (required) and `comments`, a boolean; it reads the project's own repository alone, never one the call names.
- `events` (experimental): `wait_seconds`.
- `capacity`: no arguments.
- `stats`: no arguments.

**The client's MCP tools.** `brigada mcp --client` offers these tools to any harness acting for the user — a coding session, a coordinator — with these arguments:

- `ask_foreman`: `text` (required) and `repo_url`.
- `status`: `all` and `json`, both booleans, and `plan`, a plan id.
- `history`: `plan`, `task` and `limit`.

**The coordinator's MCP tools** (experimental). `brigada mcp --coordinator` offers these tools over several projects, with these arguments:

- `list_projects`: no arguments.
- `ask_foreman`: `repo_url` and `text` (both required).
- `status`: `repo_url`, `all`, `json` and `plan`.
- `history`: `repo_url`, `plan`, `task` and `limit`.
- `plan_approve`: `repo_url`, `plan` and `version` (all required), and `and_stop_asking`.
- `plan_reject`: `repo_url`, `plan` and `version` (all required).

**The engine's on-disk store.** The store is SQLite and is migrated forward only. A newer binary opens an older store and applies the missing migrations on start. An older binary refuses a store that a newer binary has migrated, with an error that says to upgrade. Migration 0103 (`0103_task_issue_lines.sql`) adds the task fields `closes` and `refs`.

**Quota scope.** Migration 0085 adds `agents.quota_scope` and backfills it — `opencode/<provider>` for opencode agents (the model's first path segment; `opencode/default` for the CLI default) and the account label for every other harness — and clears inherited cooling on an opencode account whose providers split the old account-wide pool. An older runner's advertisement that carries no `quota_scope` keeps the agent's stored scope, so a mixed-version fleet does not flip an agent's cooling group; an agent with an empty scope cools with its account, as before.

**Retro.** The retro (issue #295) is experimental, with `retro_min_tasks`, the task field `retro`, the foreman tools `retro_mark` and `retro_decline` and the command `brigada retro [<task-id>]` (`--repo URL`, `--json`, `--no-start`) with the read-only engine API behind it (`GET /v1/retros` and `/v1/retros/{id}`). The command lists one project's offers, newest first, or shows one retro whole; with no `--repo` it takes the working directory's origin, else the engine's only project. What it prints, as text and as JSON, may change. It adds the runner capability `retro`, advertised at registration and recorded in `runners.capabilities` (migration 0098): a retro's work, fix, review and land jobs lease only to a runner that advertises it, and wait held with none, so an older runner never takes one. It adds migrations 0096 and 0097 (the `retro` mark on tasks, the `retro_offers` and `retro_cursors` tables, and the source `retro` on role texts and skills with their landed commit and replaced digest), 0098 (`runners.capabilities` and `role_instructions.path`), 0099 (`landings.retro_texts` and `.retro_pending`) and 0104 (`retro_offers.declined_at` and `.decline_reason`); an older binary refuses a store they have migrated. The history events `retro_offered`, `retro_lapsed`, `retro_declined`, `retro_marked`, `retro_outside`, `retro_applied` and `retro_apply_failed` are new, a retro's result may carry `outside` (the problems no listed file can fix, which the history, the retro plan's done report and notification, the foreman's wake and `brigada retro` show), the project setting `approval_retro` (default `false`) holds a retro plan at the plan gate, status marks a marked task (`marked` in its JSON), and `task_restarted` carries its caller.

## What is not covered

These may change in any release, including a patch release:

- the engine's internal HTTP API;
- the outcome record's accounting — which completions count as successes and failures on each class, and the class-scoped reliability cooldown repeated contract failures earn (§8). The record's key (project, agent, class, skill count) and its attempts/successes shape are the store's own;
- the format of log output and status output;
- the text of the prompts and the foreman's instructions;
- the dsh adapter, which is experimental and may change in any release;
- the qwen-code adapter, which is experimental and may change in any release;
- the time caps: the engine's hard caps on jobs by kind and the runner's per-class time and tool caps. They are experimental, not frozen until 2.0;
- how the adapters handle the versions of the vendors' CLIs. The vendors own those, and brigada follows them.

## Breaking changes

Before 2.0, a breaking change is a bug, unless a security fix requires it. Deprecations are announced in CHANGELOG.md first.

**Deprecated, removal deferred to 2.0.** The agent's `tools=` field (and the config key `tools.claude/<model>` and the `--tools` flag of `init` that write it) and the project's `worker_tools` are deprecated aliases of the agent's `permission=` (config key `permission.<harness>/<model>`; issue #228). They are still read and store the same value, a project's `worker_tools` standing in for a claude agent's `permission=` on that project's work and fix jobs, and each prints a warning that names `permission=`. They keep working until 2.0 removes them, and a `.brigada/project.yaml` that uses `worker_tools` stays valid schema 1.

**Default behavior changes** (issue #228). Permissions belong to the user's harness: an agent's `permission=` reaches its CLI as the CLI's own flag, and brigada sets no scope of its own. A claude agent with no `permission=`, `tools=` or `worker_tools` runs under `bypassPermissions` instead of the Go tool allowlist, a review runs under the agent's `permission=` instead of a read-only scope of brigada's, and a Kimi review gets no read-only agent file. Set `permission=` per agent to narrow any of them.

**Breaks, as security fixes** (issue #228):

- A worker can no longer push its own branch. A task worktree carries no push URL, so the runner is the only path to the remote and the affordance the runner's worker-push test pinned is gone. (`brigada init` pushes a scratch probe ref to the remote and deletes it, disclosed in its plan; it is not a path for work.)

**Cooling follows the quota scope** (issue #264). A limit cools the agents sharing the cooled agent's quota scope instead of every agent on its account, so a limit on one opencode provider no longer cools the others. An agent with an empty scope still cools by account, as before. Concurrency caps and foreman headroom stay per account. The `agent_cooling` event gains `quota_scope`, the status `cooling:` line and the capacity `agent` line name the scope, and events recorded earlier keep rendering by account.
