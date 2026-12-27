# Configuration reference

## 13. Configuration reference

[Back to the guide](../GUIDE.md) · [Previous: From another harness](12-other-harness.md) · [Next: Command reference](14-commands.md)

The config file is optional. Its format:

- one `key = value` per line;
- a line starting with `#` is a comment (comments go on their own line, not after a value);
- blank lines are fine;
- an unknown key is an error, and so is a value of the wrong kind.

| Key | Value | Default | Meaning |
|---|---|---|---|
| `state_dir` | path | `$XDG_STATE_HOME/brigada`, else `~/.local/state/brigada` | The state directory. `--state-dir` overrides it. |
| `idle_minutes` | number, 0 or more | `30` | The engine exits after this many minutes with no live jobs, no attached chat and no open requests, and never while a release waits for CI. `0` means the default. `brigada engine --idle-minutes` overrides it. |
| `notify` | `auto` or `none` | `auto` | `auto` raises desktop notifications with the OS tool when found; `none` turns them off. |
| `notify.webhook` | URL | none (off) | One https URL (http only on a loopback host) that receives every notification as a JSON POST ([section 4](04-while-work-runs.md#4-while-work-runs)). It may carry a token, so it lives in this file alone. |
| `messaging.webhook` | `off` | `off` | Legacy key: the messaging webhook and Matrix adapters were removed. `off` is accepted and ignored with a warning at startup; `on` fails at startup with a removal message. Operator notifications use `notify.webhook`. |
| `messaging.webhook.url` | text | none | Legacy key: ignored with a warning at startup while the webhook is off or unset. |
| `messaging.webhook.secret` | text | none | Legacy key: ignored with a warning at startup while the webhook is off or unset. |
| `messaging.webhook.listen` | text | none | Legacy key: ignored with a warning at startup while the webhook is off or unset. |
| `messaging.webhook.identity.<outside id>` | text | none | Legacy key: ignored with a warning at startup while the webhook is off or unset. |
| `messaging.matrix` | `off` | `off` | Legacy key: the messaging webhook and Matrix adapters were removed. `off` is accepted and ignored with a warning at startup; `on` fails at startup with a removal message. |
| `messaging.matrix.homeserver` | text | none | Legacy key: ignored with a warning at startup while Matrix is off or unset. |
| `messaging.matrix.token.<account>` | text | none | Legacy key: ignored with a warning at startup while Matrix is off or unset. |
| `messaging.matrix.registration_token` | text | none | Legacy key: ignored with a warning at startup while Matrix is off or unset. |
| `messaging.matrix.appservice` | `on` or `off` | `off` | Legacy key: ignored with a warning at startup while Matrix is off or unset. |
| `snapshot_dir` | absolute path | none (no snapshots) | Where the daily store snapshots go; the last seven are kept ([section 10](10-backups.md#10-backups-and-recovery)). |
| `retention_days` | integer, 0 or more | `0` (keep everything) | Days of messages and artifacts (transcripts, check and setup logs) the engine keeps; older ones are pruned on its sweep. The event log is never pruned. |
| `headroom` | `true` or `false` | `true` | Keep one slot free for the foreman on its account ([section 8](08-agents.md#headroom)). |
| `task_auto_retry` | `true` or `false` | `true` | One automatic restart on another agent after a transient worker failure ([section 8](08-agents.md#automatic-retry)). |
| `foreman_wakes_per_day` | integer, 1 to 1000 | `20` | Default daily foreman wake-ups per project ([section 4](04-while-work-runs.md#the-wake-budget)). `brigada budget --wakes N` sets it per project in the store. |
| `default_reviewer` | harness name | none | The harness that takes a standalone review when the branch's author family cannot be told ([section 7](07-plans.md#a-branch-with-no-plan)). |
| `rounds.fix` | integer, 0 or more | `2` | Default fix rounds per attempt for failed checks ([section 7](07-plans.md#7-plans-checks-and-reviews)). A task's own caps override it. |
| `rounds.review` | integer, 0 or more | `2` | Default fix rounds per attempt that a review's requested changes ask for. |
| `rounds.restart` | integer, 0 or more | `3` | Default restarts per task, escalation steps included. |
| `time_cap_minutes.<kind>` | positive whole minutes | `work`/`fix` 40, `review`/`plan_review` 20, `foreman` 25, `land` none | The wall-time cap a run of that kind gets before the runner stops it with `time_cap` ([section 4](04-while-work-runs.md#4-while-work-runs)); the engine's hard cap on the job is this plus 5 minutes, and for `work` and `fix` also the limits of what the job runs beside its worker: three times `check_timeout_minutes` plus 6 minutes when it has a check, because a check that [could not run](07-plans.md#a-check-that-could-not-run) is run again up to twice after waits of 1 and 5 minutes, and `setup_timeout_minutes` when it has a setup, twice when it has both. The runner stops the worker at this cap, and the setup and the check at their own limits, all before the hard cap. A wait for one of the project's check slots (`check_max_parallel`) has no part in the hard cap and elapses against it. A job's hard cap is fixed when the job is leased, so a changed setting counts from its next lease. The kind is `work`, `fix`, `review`, `plan_review`, `foreman` or `land`; an answer job takes the `fix` cap. |
| `review.tier` | `below` or `same` | `below` | The tier a task's reviews ask for: `below` is one tier under the task's effective tier (heavy → standard, standard → light, light stays light), `same` is the task's own. A task's `review_tier` overrides it ([section 7](07-plans.md#reviews)). |
| `review.effort` | `low`, `medium`, `high` or `max` | `medium` | The effort reviews run at, whatever effort the task itself runs at. A task's `review_effort` overrides it. |
| `review.family` | `prefer` or `require` | `prefer` | Where a review goes. `prefer` picks an agent of another family than the author's when one is available at the review's tier (a floor it never steps below), else the same family at that tier, else a higher tier's cross-family then same-family reviewer, else the author's own agent (only when the author's family is known), labelled `same_family` or `same_agent` in history. `require` restores the wall: only another family reviews, and an unservable review waits or is refused with the reason ending `, review.family=require`. |
| `caps.global` | integer, 0 or more | no cap | Most parallel jobs in the whole engine. |
| `caps.plan` | integer, 0 or more | no cap | Most parallel tasks per plan. |
| `caps.runner` | integer, 0 or more | no cap | Most parallel jobs per runner. A runner's own `--max-parallel` also applies, and the smaller wins. |
| `caps.account.<label>` | integer, 0 or more | no cap | Most parallel jobs on one account label ([section 8](08-agents.md#capacity)). |
| `caps.model.<model>` | integer, 0 or more | no cap | Most parallel jobs on one model. |
| `cost.<harness>/<model>` | integer, 0 or more | `1` light, `2` standard, `3` heavy | Relative cost weight of an agent, shown to the foreman. The default is the agent's tier, so a heavier agent reads dearer without a key. Dispatch ranks the agents of a tier by weight / p, p being a draw from the agent's success record, so a higher weight is picked less often. `0` means free: ranked before every agent with a positive weight. |
| `tier.<harness>/<model>` | `light`, `standard` or `heavy` | from the model table | Override the tier for every agent of this harness/model, shown wherever a tier is. |
| `tools.claude/<model>` | `+`-separated Claude Code tool patterns, or `none` | none: the claude default `bypassPermissions` applies | Deprecated alias of `permission.claude/<model>`: it stores the same value for the claude agent on that model and warns, and it is removed in the next major version; `--agent ...,tools=` is the agent-level alias ([section 8](08-agents.md#worker-tools-claude)). Other harnesses are refused. |
| `permission.<harness>/<model>` | a permission mode: one token, no spaces or commas (claude: a `--permission-mode` value) | claude `bypassPermissions`; other harnesses none | Permission mode brigada passes to that agent's harness; `--agent ...,permission=` overrides it ([section 8](08-agents.md#permissions-per-agent)). The runner advertises the resolved value and every job grant of the agent but a foreman turn carries it to the adapter. |
| `read_scope.<harness>/<model>` | `true` or `false` | `true` (on) | Whether the read-scope hook is on for that agent's headless turns; `--agent ...,read-scope=` overrides it. Off installs no read-scope hook in a headless claude foreman turn's settings; an attached chat keeps it ([section 8](08-agents.md#permissions-per-agent)). |
| `tracker.<host>.token` | `keychain:<item>` or `file:<path>` | no token: the forge is read without one | The token for the Gitea forge at `<host>` (`host[:port]` of a project's `tracker_url`), resolved when `issue_read` fetches: `keychain:` reads the macOS keychain item, `file:` reads a file that must be mode 0600. The config holds the reference, never the value; the token goes to the forge request alone and never reaches a job, the store, a log or an error. |
| `tracker.<host>.write_token` | `keychain:<item>` or `file:<path>` | none | Legacy key: accepted and resolved, unused since company roles were removed. The reference form is validated at config load and the value never echoed. |
| `tracker.<host>.write_token.<login>` | `keychain:<item>` or `file:<path>` | none | Legacy key: accepted and resolved, unused since company roles were removed. `<login>` is a forge login (letters, digits, `.`, `_` and `-`, starting and ending with a letter or digit, at most 40 characters), lowercased with the host at config load; the value is never echoed. |
| `env.<harness>.<VAR>` | `keychain:<item>` or `file:<path>` | the ambient variable | A variable for that harness's jobs and the chats `brigada attach` opens on it only. The runner resolves it when the runner starts and an attached chat when the attach starts, so after a change of the file the two differ until brigada is restarted; a variable that stands only in the environment `brigada start` was run from doesn't reach the chat. `keychain:` reads the macOS keychain item through `security find-generic-password -w -s <item>`, `file:` reads a file that must be mode 0600. The config holds the reference, never the value, and the value never reaches a log, the store, status or an error. Loading the config file refuses a reserved `<VAR>` and names the key: `PWD`, `BRIGADA_*`, `DSH_PERMISSION_MODE`, `DSH_TELEMETRY_MODE`, `OPENCODE_PERMISSION`, `OPENCODE_DISABLE_PROJECT_CONFIG`, `OPENCODE_CONFIG_PROJECT_DISABLE`, `HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_STATE_HOME`, `XDG_CACHE_HOME`, `CLAUDE_CONFIG_DIR`, `OPENCODE_CONFIG_DIR`, `QWEN_CONFIG_DIR`, `QWEN_CLI_HOME`, `KIMI_CODE_HOME`, `CODEX_HOME`, `OPENCODE_DISABLE_CLAUDE_CODE`, `OPENCODE_DISABLE_CLAUDE_CODE_SKILLS`, `OPENCODE_DISABLE_CLAUDE_CODE_PROMPT` and `OPENCODE_CONFIG`. `env.opencode.OPENCODE_CONFIG_CONTENT` is allowed and merged — it stays yours to set: it takes the ambient value's place (put provider configuration you carried in `OPENCODE_CONFIG` here), its keys are kept (a provider config, say), and brigada's `permission` and `mcp` keys win — the permission object emitted with your ambient keys first and brigada's after, so brigada's rule is the last match, and brigada's own agent block named again after any stripping; a value that cannot be read — not a JSON object as brigada merges it, `null` included — refuses the job before the CLI starts, and the agent is broken, the way back named first: correct the value, restart brigada, reset the agent. Empty or only spaces counts as not set, and the value in the environment must be readable, or unset, even when this configured one takes its place — the check runs first; an attached chat reads only the value that counts. For a claude job that fails with an expired or revoked sign-in while you also use claude, see [a claude sign-in token for headless jobs](08-agents.md#a-claude-sign-in-token-for-headless-jobs); on macOS the token also isolates headless claude jobs from your claude configuration. See [dsh](08-agents.md#dsh-experimental). |

A cap of `0` caps the layer at nothing, which is different from leaving it out. Init writes `caps.global = N` from tasks at once, `caps.plan = 3` and `caps.account.<label>` for each usable account: Claude 3, Codex 2, Kimi 1, OpenCode 2, dsh 1 and qwen-code 1, each clamped to N. If harnesses share a label, the smaller cap wins. It preserves other config entries and comments, adds a cap key only when it is absent, and groups newly added keys under `# set by brigada init`. An existing cap keeps its value — the plan names each value it keeps and each one it changes — unless the tasks-at-once answer was explicit (`--parallel N` or a typed number, which sets `caps.global`) or `--overwrite-config` is passed. The engine reads the config at startup; restart it after changing caps or tier overrides.

Project settings (gates and approval rules, `default_check`, `setup` and the rest) are not config-file keys, and the config file refuses them as unknown; they are project settings ([section 6](06-configuring.md#6-configuring-a-project)). Effort is not a config-file key either, except `review.effort` for reviews: it is set per agent with `brigada runner --agent …,effort=<level>` ([section 8](08-agents.md#effort)) and per project foreman with `brigada project foreman --effort <level>` ([section 11](11-foreman-harness.md#11-the-foremans-harness)). `cost.*` and `tier.*` keys name `harness/model` without an effort, including a provider prefix when the model has one.

An example:

```text
notify = none
notify.webhook = https://ntfy.example.com/brigada
snapshot_dir = /home/you/backups/brigada
# set by brigada init
caps.global = 6
caps.plan = 3
caps.account.claude = 3
caps.account.codex = 2
cost.claude/opus = 2
tier.codex/gpt-5 = heavy
```

### Project settings

Every key that `brigada project set` and `project show` know, with each default as `project show` prints it:

| Key | Default | In `project.yaml`? |
|---|---|---|
| `approval_max_tasks` | `0` | yes |
| `amendment_growth_max_pct` | `0` | yes; the percent an amendment of an active plan may grow the approved plan by, on tasks, verification runs and the token estimate: the added tasks of an amendment over it wait for `brigada plan approve`, which also resets the baseline, and `--and-stop-asking` releases the hold and changes no setting, printing `amendment_growth_max_pct is unchanged: one amendment's growth never becomes every plan's allowance` ([section 6](06-configuring.md#6-configuring-a-project)) |
| `approval_budget` | `none` | yes |
| `approval_classes` | `implement+review+answer` | yes |
| `approval_protected_paths` | `none` | yes |
| `approval_tool_grants` | `none` | yes |
| `requester_approval_rules` | `none` | yes |
| `gate_plan` | `auto` | yes |
| `gate_land` | `auto` | yes |
| `gate_push` | `auto` | yes |
| `plan_review` | `true` | no, local only |
| `plan_review.tier` | `standard` | no, local only |
| `plan_review.effort` | `medium` | no, local only |
| `approval_tiers` | `none` | yes |
| `approval_restarted` | `false` | yes |
| `approval_retro` | `false` | yes |
| `require_issue` | `false` | yes |
| `land_target` | the project's default branch | yes |
| `after_land` | `none` | yes |
| `land_ready` | `none` | yes |
| `land_batch_max` | `5` | yes |
| `after_release` | `none` | yes |
| `release_ci_timeout_minutes` | `60` | yes |
| `release_required_checks` | `none` | yes |
| `gate_release` | `never` | no, local only |
| `after_release_label` | `git` | no, local only |
| `release_notify` | `none` | no, local only |
| `retro_min_tasks` | `0` | yes |
| `default_check` | `none` | yes |
| `worker_tools` | `agent default` | yes |
| `setup` | `none` | yes |
| `setup_cache_key_files` | `none` | yes |
| `setup_timeout_minutes` | `15` | yes |
| `check_timeout_minutes` | `10` | yes |
| `check_max_parallel` | `none` | yes |
| `extra_repos` | `none` | yes |
| `foreman_rotate_tokens` | `400000` | yes |
| `foreman_wakes_per_day` | `20`, or the config file's value | no, local only |
| `plan_files` | `on` | yes |
| `plan_file_branch` | `brigada/plans` | yes |
| `branch_retention_days` | `7` | yes |
| `tracker` | `auto` | yes |
| `tracker_public` | `false` | yes |
| `tracker_url` | `none` | yes |
| `instructions` | `none` | local worker-text override; the file uses an `instructions` role map or the `instructions_file` alias |
| `instructions_base` | `none` for every role | yes; `project show` only, `project set` refuses it |
| `skills_dir` | `.brigada/skills` | yes; `project show` only, `project set` refuses it |

[Back to the guide](../GUIDE.md) · [Previous: From another harness](12-other-harness.md) · [Next: Command reference](14-commands.md)
