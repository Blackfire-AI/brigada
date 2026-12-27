# Configuring a project

## 6. Configuring a project

[Back to the guide](../GUIDE.md) · [Previous: Finishing: the land job](05-landing.md) · [Next: Plans, checks and reviews](07-plans.md)

A project's settings come from three places:

- the built-in defaults;
- the committed file **`.brigada/project.yaml`**, which `brigada init` writes and `brigada project import` reads;
- **local settings** you set with `brigada project set`, kept in this engine's store.

`brigada project show [--repo URL]` prints every key with its effective value and where it comes from: `(default)`, `(set)` for a local setting, or `(imported <hash>)` for a value the last import set. `--repo` defaults to the chosen remote of the repository you are in.

`brigada remove` archives the project: plans, tasks, stats and history stay in the store, and `brigada history` still shows its history. The project disappears from `brigada project list` and `brigada status`. Run `brigada init` inside the repository to bring it back. See [section 1](01-install.md#removing-brigada-from-a-repository) for removal's flags and the wiring it removes.

### `.brigada/project.yaml`, schema 1

The file is flat: `key: value` lines, no nesting except the `instructions` map of `role: path` lines, one document, at most 64 KiB. Lists are written as a `[a, b]` flow list or as `- item` lines. `schema` and `repo` are required; every other key is optional, and leaving one out keeps its default. An unknown key is an error that lists the valid keys.

| Key | Value | Default | Meaning |
|---|---|---|---|
| `schema` | `1` | required | The file format version. |
| `repo` | canonical URL, e.g. `github.com/org/app` | required | The repository this file belongs to, in its canonical form (`host[:port]/path`, or `file:<absolute path>` for a file remote). Import refuses a file that names another repository. |
| `default_check` | command | none | The check a task runs when its spec names none; the land job reruns it on the landed result — unless that result is the tree the task's own passing run of the same check and setup already checked — and the hand-driven `brigada land` on the squashed tree. A task whose check is another command waits for you at the plan gate ([Gates and rules](07-plans.md#gates-and-rules)). |
| `worker_tools` | `+`-separated Claude Code tool patterns, or `none` | unset | Deprecated alias of `permission=`: still read and warned about. Set, it stands in for a Claude agent's own `permission=` on this project's work and fix jobs; a review, and an agent of another harness, keep the agent's value. It is removed in the next major version, and a file that uses it stays schema 1 ([section 8](08-agents.md#permissions-per-agent)). |
| `approval_max_tasks` | integer | `0` | A plan with more tasks than this waits for you. `0`, the default, turns the count rule off, and so does a negative value; the other approval rules still apply. |
| `amendment_growth_max_pct` | positive integer | `0` | The percent an amendment of an active plan may grow the approved plan by, on tasks, verification runs and the token estimate. The added tasks of an amendment over it wait for `brigada plan approve`, which releases them and also resets the baseline to the plan's current shape; `--and-stop-asking` on that approval releases the hold and changes no setting, printing `amendment_growth_max_pct is unchanged: one amendment's growth never becomes every plan's allowance` ([Gates and rules](07-plans.md#gates-and-rules)). `0`, the default, turns the rule off; a write of `0`, a negative or a non-integer is refused. |
| `approval_budget` | a whole number of tokens, a `$` amount, or both joined with `+` | none | The plan budget, which stands in the task count's place: a plan whose recorded spend passes it holds its new jobs mid-run ([Gates and rules](07-plans.md#gates-and-rules)). |
| `approval_classes` | list of class names | `implement`, `review`, `answer` | A task of a class outside the list holds the plan. Every name must be one of the three [task classes](07-plans.md#7-plans-checks-and-reviews); `brigada project show` flags each stored unknown name. |
| `approval_protected_paths` | list of repo-relative globs | none | A task whose spec or check mentions a matching path holds the plan; at the land gate, a task whose recorded changed paths match holds the landing ([section 5](05-landing.md#5-finishing-the-land-job)). |
| `approval_tool_grants` | list of tool-grant patterns from the allowlist ([section 7](07-plans.md#7-plans-checks-and-reviews)) | none | The tool grants a task may carry without asking; a task granting a pattern outside the list holds the plan. A pattern outside the allowlist is refused. |
| `requester_approval_rules` | `+`-separated list of plan-gate rule names | none | Legacy key: imported and stored values are tolerated and ignored with a warning and have no approval effect; a new `brigada project set requester_approval_rules` is refused with a removal message. Import still validates the items (`classes`, `protected_paths`, `check_command`, `tool_grants`, `extra_repos`, `task_count` and `retro`, never `gate_plan`, `approval_budget`, `tiers`, `restarted`, `gate_land`) and `project show` still shows a stored list ([Gates and rules](07-plans.md#gates-and-rules)). |
| `gate_plan` | `auto` or `ask` | `auto` | `ask` holds every plan at the plan gate, whatever the approval rules say. |
| `gate_land` | `auto` or `ask` | `auto` | `ask` holds every landing at the land gate; the land job runs only after you release it. |
| `gate_push` | `auto`, `ask` or `never` | `auto` | What follows a successful landing: `auto` pushes the target, `ask` waits for `brigada push approve`, `never` leaves the push to you and records the exact command. |
| `approval_tiers` | list of `light`, `standard`, `heavy` | none | Tiers whose tasks wait at the land gate. |
| `approval_restarted` | `true` or `false` | `false` | `true`: a task that spent a restart or a tier bump waits at the land gate. |
| `approval_retro` | `true` or `false` | `false` | `true`: a plan that holds a retro task waits at the plan gate (experimental; see Retro). |
| `require_issue` | `true` or `false` | `false` | `true`: every new `implement` task must name at least one open issue of the project's tracker, through `refs`, `closes` or a qualified `Refs <owner>/<repo>#<n>` commit line, or it is refused; an unreadable tracker refuses too, and `review` and `answer` tasks are exempt (experimental; see [Requiring an issue](07-plans.md#requiring-an-issue)). Only your client or admin token sets it, with `brigada project set` or an import; the foreman cannot change it. Turning it on while the check would fail closed for want of a tracker (the effective tracker is `none`, or no `tracker` is set and the repository is not on GitHub), or changing `tracker` so that case arises while it is on, is applied with the warning `every new implement task will be refused until a tracker is set`. |
| `land_target` | branch name | the project's default branch | Where approved work lands: the default branch, or a staging branch such as `brigada/landed`. A new task's work builds on it too ([section 5](05-landing.md#5-finishing-the-land-job)). If the remote does not hold the recorded default branch, run `brigada init` in the repository to correct it; that never changes `land_target` itself ([section 1](01-install.md#correcting-a-wrong-default-branch)). |
| `after_land` | command | none | A repo-relative command the runner runs after a successful land; its failure is reported, never undone. |
| `after_release` | command | none | A repo-relative command the release job runs after a release's push, in a clone at the released commit, once and with credentials scrubbed; its failure is recorded, never undone ([section 5](05-landing.md#releasing-to-the-default-branch)). |
| `release_ci_timeout_minutes` | positive integer | `60` | How long a release waits for green CI on its candidate commit before it ends with `ci_timeout`. The wait includes the time the run spends waiting for a free CI runner, so a project whose other runs use the same runners may need a higher value. |
| `release_required_checks` | list of status contexts | none | When set, CI is green only when every listed context is present and successful on the candidate commit. Items are joined with `+`, so a context such as `ci / build (push)` is one item; a context holding `+` cannot be written. |
| `land_ready` | command | none | A repo-relative command path the land job runs before landing and the push phase runs before its push: exit 0 lands, exit 1 holds and is re-checked every 10 minutes until the command exits 0 or `brigada land approve` releases it, anything else waits and retries. `scripts/land-ready.sh` is one for the staging branch's CI. |
| `land_batch_max` | integer from 1 to 20 | `5` | The most landings one land job lands as a stack with one push ([section 5](05-landing.md#5-finishing-the-land-job)). `1` lands one task per job. |
| `retro_min_tasks` | whole number | `0` (off) | The number of flagged tasks after the retro cursor at which a closing plan makes the foreman a retro offer (see Retro); `0` or a negative value is off. |
| `setup` | command | none | The environment step run before the worker and the check ([section 7](07-plans.md#7-plans-checks-and-reviews)). |
| `setup_cache_key_files` | list of repo-relative files | none (no cache) | Files whose contents key the setup cache. |
| `setup_timeout_minutes` | positive integer | `15` | How long `setup` may run. |
| `check_timeout_minutes` | positive integer | `10` | How long one check may run: the worker check, the land check, `land_ready`, `after_land` and `after_release`. |
| `check_max_parallel` | positive integer | `none` (no cap of the project's own) | How many of the project's checks, the worker check and the land check, may run at once on one runner; unset leaves them bounded by the runner's `--max-parallel` alone. |
| `extra_repos` | list of `"name repo ref"` strings | none | Other repositories checked out read-only beside every task ([section 7](07-plans.md#7-plans-checks-and-reviews)). |
| `foreman_rotate_tokens` | non-negative integer | `400000` | Input tokens on one foreman turn past which the next turn starts a fresh session; `0` never rotates ([section 11](11-foreman-harness.md#session-size-and-rotation)). |
| `plan_files` | `on` or `off` | `on` | `off` stops the plan-file mirror: no plan file is written or pushed ([The plan file](07-plans.md#the-plan-file)). |
| `plan_file_branch` | branch name | `brigada/plans` | The branch the plan files are pushed to; `main`, or the repository's default branch name, commits them to the default branch ([The plan file](07-plans.md#the-plan-file)). |
| `branch_retention_days` | whole number of days, `0` or more | `7` | How long a cancelled or retired task's branches are kept after it settled, before the engine's start-up sweep deletes them; `0` deletes them at once. A landed task's branches are deleted by its landing, not by this window. |
| `tracker` | `none`, `github` or `gitea` | unset (`auto`): `gh` reads a repository on github.com | The forge `issue_read` reads. `gitea` needs `tracker_url`; `none` reads nothing. The shared file carries the kind and the URL, never a token. |
| `tracker_public` | `true` or `false` | `false` | The user's marking that a Gitea-compatible tracker is public, stored and shown with the project's settings; ignored for `tracker` `github`, which is always public. It is settable in the shared file and with `brigada project set`; no company-role issue writes remain to read it — the engine only reads issues (`issue_read`, `require_issue` and release CI reads). |
| `tracker_url` | `http` or `https` base URL, no user name, password, query or fragment | none | The forge's base URL; `tracker` `gitea` needs it. The token comes from the machine key `tracker.<host>.token`, never from the URL, and it never reaches a job, the store, a log or an error. |
| `instructions_file` | repo-relative path | none | Alias for `instructions.worker`; setting both is refused. |
| `instructions` | map of role names to repo-relative files | none | Roles: `foreman`, `plan_review`, `worker`, `reviewer`. An empty path uses `.brigada/instructions/<role>.md`; each text is at most 8192 bytes. |
| `instructions_base` (experimental) | map of role names to `default` or `none` | `none` for every role | Whether a role's text builds on brigada's shipped default: `default` puts the binary's default for the role before the role's file, `none` keeps the file as the whole text. A role the map leaves out is `none`; any other value is refused. See [Project instructions](#project-instructions). |
| `skills_dir` | repo-relative directory | `.brigada/skills` | Skills to read at import; a file that names no `skills_dir` reads `.brigada/skills` when that directory exists (see [Skills](#skills)). |

An example:

```yaml
schema: 1
repo: github.com/org/app
default_check: go test ./...
approval_max_tasks: 8
approval_protected_paths:
  - infra/**
  - db/*.sql
setup: npm ci --cache "$BRIGADA_CACHE_DIR"
setup_cache_key_files: [package-lock.json]
instructions_file: .brigada/instructions.md
```

### Local-only settings

Some keys belong to you and this engine, not to the team. The shared file refuses them: `foreman_wakes_per_day` and `plan_review` with a message naming the command to use, the dotted keys as a malformed line (``want `key: value` ``):

| Key | Default | Meaning |
|---|---|---|
| `foreman_wakes_per_day` | `20`, or the config file's value | The daily wake budget, 1 to 1000 ([section 4](04-while-work-runs.md#4-while-work-runs); also `brigada budget --wakes N`). |
| `instructions` | none | A local override of the worker instruction text (the old name, still working). |
| `instructions.<role>` | none | A local override of one role's instruction text, for `foreman`, `plan_review`, `worker` or `reviewer` (see [Project instructions](#project-instructions)). Not a key of the committed file, where `instructions:` is a map of role files. |
| `gate_release` | `never` | `auto`, `ask` or `never`: what follows green CI on a release's candidate commit. `auto` and `ask` push it, since every release is requested by you, `never` refuses release requests and holds a live release before its push. Refused in the shared file; `project set` refuses `auto` and `ask` while CI cannot be read ([section 5](05-landing.md#releasing-to-the-default-branch)). |
| `after_release_label` | `git` | The runner label an `after_release` job needs. Refused in the shared file. |
| `release_notify` | none | Legacy key: an already stored list is ignored with a warning at startup and has no effect; operator notification through `internal/notify` continues ([section 5](05-landing.md#releasing-to-the-default-branch)). A new `brigada project set release_notify` — even an empty value — is refused with a removal message, and the shared `project.yaml` refuses it. |
| `plan_review` | `true` | The plan review before a plan's (or an active plan's amendment's) tasks queue: a `plan_review` job, an agent of a family other than the foreman's when available (`review.family=prefer`, the default; required with `review.family=require`), whose verdict starts the plan or sends findings back to the foreman ([section 7](07-plans.md#gates-and-rules)). |
| `plan_review.tier` | `standard` | The plan reviewer's tier: `light`, `standard` or `heavy`. |
| `plan_review.effort` | `medium` | The plan reviewer's effort: `low`, `medium`, `high` or `max`. |

```sh
brigada project set [--repo URL] key=value ...
brigada project show [--repo URL]
```

- `project set` accepts every key in the two tables above except `schema`, `repo`, `instructions_file`, `instructions_base`, `skills_dir`, `requester_approval_rules` and `release_notify`; the file’s `instructions` map uses the role overrides below, so a local value can also override an imported one.
- Flags go before the `key=value` pairs.
- On the command line, list values are joined with `+`: `approval_classes=implement+review`, `approval_protected_paths=infra/**+db/*.sql`, `approval_tool_grants=Bash(git merge --no-commit:*)+Bash(git add:*)`, `approval_tiers=light+heavy`.
- An empty value (`approval_max_tasks=`) puts the key back to its default.
- An unknown key, or a value the key does not take, is refused with a usage error that names the valid keys, and nothing is stored.
- `project set instructions.<role>=text`, `=@file` or `=@-` (standard input) sets one role's local override; the roles are `foreman`, `plan_review`, `worker` and `reviewer`, at most 8192 bytes each. An empty value is the empty-by-choice state, not a return to the default. The file is read by the command, never by the engine.
- `project set` creates the project if the repository has none yet, with the default branch the remote names ([section 1](01-install.md#where-the-default-branch-comes-from)), and prints the same listing as `show`.
- `project show` also prints, after the settings, one line per role (state, file, size, SHA-256 digest, the defaults version it was generated from, whether it was edited, and whether its file changed since import) and the project's imported skills.

Only you can run these commands; the foreman has no tool for them.

### Importing, and provenance

`brigada project import [--repo URL] [--file PATH] [--yes]` reads `.brigada/project.yaml` (or the file named by `--file`) from the repository you are in and sends its content to the engine; the engine never reads your disk. Every value it sets is remembered as imported from that file's hash.

- On the **first** import over values you had set by hand, it prints each `hand-set … -> file …` replacement and asks; `--yes` accepts.
- On a **later** import, a changed value in the file replaces an imported value. A value you have since overridden with `project set` is **kept**, and import prints a conflict with both values; to take the file's value, run `project set key=` and import again.
- A role key dropped from the file's `instructions:` map makes that role **not configured** at the next import: the role runs on the contract alone, and the import lists the move. A local override under the dropped key is kept and shown as a conflict, like every overridden value. The worker follows its own key — `instructions.worker` or `instructions_file` — through the same import.
- `brigada status` tells you when the file on disk has changed since the last import (or has not been imported yet).

`brigada init` imports for you. After you edit the file by hand or pull a change, run `brigada project import`.

### Project instructions

#### What init writes

`brigada init` writes the four role files (`.brigada/instructions/foreman.md`, `plan_review.md`, `worker.md`, `reviewer.md`) and the ten default skills (`.brigada/skills/<name>/SKILL.md`) in one pass, and adds the `instructions:` map and `skills_dir:` to `.brigada/project.yaml`. A file that already has the map keeps the keys it has: a role left out stays not configured, the plan says so and names `brigada init --take-default <role>` as the way back. A file still on the old `instructions_file` keeps it as the worker's key and gains the other three roles in the map. Each generated file carries a marked header, an HTML comment naming the version of the brigada binary that wrote it (`brigada version`, which is `0.0.0-dev+<rev>` for an untagged build) and the digest of the generated text: `<!-- brigada: version=1.0.0 digest=… -->` as the first line of a role file, and right after the closing `---` of a skill's frontmatter. Import ignores the header; every digest is over the file without it. On a rerun, init rewrites a file that is still exactly what it generated, leaves one you edited (the plan says `edited since version X, new default differs` and names `brigada instructions diff <name>` and `brigada init --take-default <name>`), and recreates one you deleted whose key the map still names. A file counts as edited when anything but the header changed, frontmatter included.

A project has separate instruction texts for its foreman, plan reviewer, worker and reviewer, independent of the harness. The versioned contract always wins. Workers receive worker instructions before skills and the spec; reviewers receive reviewer instructions and the worker snapshot as the convention the author followed.

- Set it with `instructions_file: .brigada/instructions.md` in the committed file. Import reads the file and sends its text; the file must stay inside the repository.
- Or set a local override with `brigada project set instructions=@path` (`@-` reads standard input).
- It is at most 8192 bytes of UTF-8; a longer text is refused, never cut.
- `project show` and `status` tell you the project has instructions (their size and a digest, not the text), and show each role in one of three states: `not configured` (no key, nothing applies, and nothing else is shown for it), `empty by choice`, or the file with its size, digest, the version it was generated from (the version recorded with that text, not the one this binary ships), whether it was edited, and whether its file changed since import.
- **Per-role texts.** The committed file may instead carry `instructions:` as a map of `foreman`, `plan_review`, `worker` and `reviewer` to repo-relative files (a key with no value means `.brigada/instructions/<role>.md`), and `skills_dir:` (default `.brigada/skills`). `instructions_file` is the old name of `instructions.worker`; naming both is refused. A role key left out is not configured; an empty file is empty by choice, the worker's too. Either way the role runs on the contract alone: brigada never falls back to a text in the binary at run time.
- **The base (experimental).** `instructions_base:` maps each role to `default` or `none`. On `default` the role's effective text is brigada's shipped default for that role, read from the running binary, followed by the role's file, which then holds only the project's own rules; on `none`, and for a role the map leaves out or a file with no `instructions_base` at all, the file is the whole text, exactly as before. A task records the base it resolved, with its defaults version and digest, when it is created, so upgrading brigada never changes the text of a task already created. In a prompt the base comes first in its own data delimiters (`<worker-default>`, `<reviewer-default>`, `<foreman-default>`, `<plan-review-default>`), then the role's file in its usual ones; the prompt says the project's rules win over brigada's default where they disagree, and the contract wins over both. The 8192-byte bound applies to the role's file; each shipped default is held to 8192 bytes too, and it does not count against the project's limits. A new project's `brigada init` writes `instructions_base: default` for the four roles and rules-only role files (a header with the version and digest, and a one-line comment saying the file holds your rules after brigada's default); `brigada init --base none` writes the complete default text into each file under the same header and sets `none`. A rerun leaves a rules file alone, since a new default reaches the role through the base, and an existing project never gains the key from init: its roles stay `none` until you run `brigada instructions convert <role>`.
- **Which text wins.** A local override (`project set instructions.<role>=…`) beats the last imported file. A pulled change to a file applies only at the next explicit `brigada project import`: over a text that is still the previous import's it applies; over a local override it does not, and import prints a conflict with both texts (to take the file's text, set it with `project set instructions.<role>=@<file>`). The first import of a project, accepted with `--yes`, replaces a hand-set worker text as it replaces every hand-set setting.
- **Changed since import.** `project show` and `status` compare the files and skills on disk with the last import and flag each role file or skill that is changed, added or removed. Nothing stored changes until you import again.
- A task copies the text when it is created, so changing it later does not alter existing tasks.
- Foreman turns resolve their own text on each turn; plan reviews resolve plan-review and foreman texts for each job. The foreman can also read worker conventions through `status` with `instructions=true`.

### Retro: learning from the record

A retro changes the project's own texts, the role instructions and the skills, from the record of the tasks that went badly, so the next worker, reviewer, foreman and plan reviewer are told what the last ones had to find out. It is off until you set `retro_min_tasks` (`brigada project set retro_min_tasks=5`, or in `.brigada/project.yaml`); at `0`, the default, nothing is counted.

- **The offer.** A settled task is flagged when it needed two or more fix rounds, ran out of rounds, was stepped up in tier or effort because its own work failed, was restarted by the foreman, asked for help, or spent a conflict round or failed a landing. Transient, quota and infrastructure failures flag nothing, and neither do discoveries, though a flagged task's discoveries are part of its evidence. The foreman can also mark a task itself with its `retro_mark` tool and a reason of at most 512 bytes (up to three marks a task), for what the run's own flags miss: the task counts as flagged (`marked`) once it settles, `status` shows `marked` on its line, and the reason joins its evidence. When a plan closes and the flagged tasks after the project's retro cursor reach `retro_min_tasks`, the foreman is woken with a `retro_offered` event that lists up to 12 of the newest, in the order they settled, one line each, and says how many older flagged tasks it leaves out; a retro that answers the offer passes those over too. `status` shows the open offer. An offer nobody answers lapses at the next plan's close (`retro_lapsed`), and its tasks are counted again.
- **The retro plan.** The foreman answers with a one-task plan whose task has `retro` set, declines the offer with its `retro_decline` tool and a reason, or does nothing. A declined offer's tasks are never offered again, and `status` no longer shows it. The task takes a spec and no check, deps, skills, extra repositories, tool grants or `closes`. A retro may also carry `refs`, never `closes`, whether `require_issue` is on or off; with it on, a retro must name an issue through `refs` or an exact `Refs <owner>/<repo>#<n>` commit line for the project's repository, and a `Closes` line does not count ([Requiring an issue](07-plans.md#requiring-an-issue)). The engine composes the evidence from the record and gives it to the worker and the reviewer; they get no role text or skill as instructions, since those are what the retro changes. For each role it may edit that is on `instructions_base: default`, the prompts also carry brigada's shipped default for the role, after the evidence in a `<retro-base>` section, as read-only reference, so a rule the retro writes neither repeats nor contradicts it. The task is an ordinary `implement` task: it is checked, reviewed, held by the gates and landed like any other. A worker that finds nothing to change ends with no diff, and the task is retired.
- **Your say first.** With `approval_retro: true`, each retro plan waits for `brigada plan approve`; `brigada plan reject` cancels it, and the offered tasks stay passed, as with a decline ([Gates and rules](07-plans.md#gates-and-rules)).
- **The scope.** A retro may change only the role files named in the project's `instructions` map (less a role under a local override) and the `SKILL.md` files under `skills_dir`, a new skill included. The runner fails the check on any other path before the project's check runs, and the land job refuses a commit that changes one: the task parks for the foreman. `.brigada/project.yaml` is never in scope, and neither is the shipped default: on `instructions_base: default` a role file holds your rules alone, the retro edits those rules, and the base keeps coming from the binary. Only a runner that advertises `retro` takes a retro's jobs; with none registered they wait, and `status` says `retro waiting: no runner advertises retro`. To read every retro before it lands, list the role files and `skills_dir` in `approval_protected_paths`, or set `gate_land: ask`.
- **Outside findings.** A problem whose cause no listed file can fix is not written into a rule: the retro's result names it in `outside`, at most five entries, each saying what it is `about` (`brigada`: its shipped defaults, contracts, engine or runner; `project`: what a retro may not touch, such as `.brigada/project.yaml`, the check or the repository's tooling; `agent`: an agent CLI or its model), which offered `tasks` show it (at least one) and a `text` of at most 512 bytes. The engine drops an entry with another `about` or naming no offered task, drops every entry past the fifth, and cuts a longer text. The reviewer judges them with the diff. They are recorded when the retro lands or ends with no change, and the latter are marked `not reviewed`, since no reviewer read them. The foreman reports them to you and plans work only for what your repository can fix. Prompts carry the findings to model providers: the review and re-review prompts to the reviewer's, and the retro plan's `plan_done` wake to the foreman's, including for a retro that changed nothing and had no review. brigada itself files nothing and sends nothing upstream, and the plan-done notification carries only their count.
- **Application.** A landed retro does not wait for an import. When brigada publishes its commit to the land target (or the trailer scan finds it there under `gate_push: never`), the engine stores the texts the commit changed, all or nothing, with the source `retro`, shown as `(retro <commit>)` in `status` and `brigada project`, and records `retro_applied`. If a text fails validation, `retro_apply_failed` wakes the foreman and `status` flags the files as `changed since import`. A role under a local override keeps its text. A retro landed by hand with `brigada land` waits for an explicit import.
- **`behind retro`.** A working copy that has not pulled the retro still holds the texts it replaced. `brigada project import` does not undo the retro from it: it changes nothing for such a file and says `behind retro <commit>`, as `status` does. Pull the commit and the file is current. To undo a retro, revert its commit and import: the reverted file counts as an edit and applies.
- **Visible.** `brigada history` shows `retro_offered`, `retro_lapsed`, `retro_declined` (with the reason), `retro_marked` (with the task and reason), `retro_outside` (the outside findings, the problems a retro says no listed file can fix, marked `not reviewed` when it changed nothing), `retro_applied` and `retro_apply_failed`; a retro plan's done report names the texts it changed, its notification also counts the outside findings, and the foreman is woken with each of them to report to you. `brigada retro` lists each retro's count of them, `brigada retro <task-id>` shows them with the tasks each names, and `--json` carries them.
- **`brigada retro` (experimental).** `brigada retro` lists one project's offers, newest first: when each was made, its tasks with their flags, and how it ended (open, lapsed, declined with the reason, or bound to a retro task with that task's state). For an applied retro it adds the commit, each text changed with whether it is still the stored one (`in effect`, `replaced by retro <commit>`, `replaced by an import`, `removed`) and the comparison of the tasks that ran with the text against those before it; a side with fewer than 10 tasks is marked `too few to compare`. `brigada retro <task-id>` shows one retro whole: the offer's tasks, the spec, the commit message, the reviewer's findings and each text's state and comparison. `--repo URL` names the project of the list (default: the working directory's origin, else the engine's only project), `--json` prints either as JSON. It only reads and starts no job.
- **A warning about missing retro guidance.** `status` prints `warning: foreman instructions (project #N) have no retro-offer guidance` under the foreman's row when retros are on (`retro_min_tasks` above 0), the foreman is on `instructions_base: none` and your foreman text predates retro offers, so the foreman does not know how to answer an offer. The warning names `brigada instructions diff foreman`, which compares your text with the shipped one, and `brigada init --take-default foreman`, which resets it. To fix it, add the `## Retro offers` section from brigada's shipped foreman text (`internal/defaults/foreman.md` in the brigada source) to your foreman file (`.brigada/instructions/foreman.md`, or the file your `instructions.foreman` names), then run `brigada project import`. `brigada init --take-default foreman` also brings the whole shipped text back, but replaces your edits, so merge them back afterwards. The warning clears once the text carries the section. A foreman on `instructions_base: default` never gets it: the shipped default carries the section, and your file holds only your rules.

### Tuning how brigada's agents judge

Edit the role file for the judgment you want to change: `foreman.md` for planning and task sizing, `plan_review.md` for judging plans, `worker.md` for implementation conventions, and `reviewer.md` for reviewing work. These live under `.brigada/instructions/`. Run `brigada project import` after editing or pulling changes. Each text must be valid UTF-8 without NUL, at most 8192 bytes; over-limit changes are refused, never truncated. An empty file explicitly chooses no guidance and runs on the contract alone; `worker.md` is no exception. A missing role is not configured and runs on the contract alone too: at run time brigada never falls back to the shipped default text for any role (a role carries it only when `instructions_base` names `default` for it), and a role with no text says so in `status` and `project show` rather than showing a default it does not run. Projects upgraded from an older brigada start with every role set to the shipped default it had then (shown as generated from that version, by upgrade), and an existing `instructions` setting as the worker text.

For example, put a preference for smaller tasks in the foreman text and a requirement to examine migration rollback in the reviewer text. These customize judgment; they do not change gates, tool permissions or the result contract. Existing tasks retain their snapshots; amendments to tasks that have not started can resolve the current texts again.

`brigada instructions show [role]` (experimental) prints a role's effective text as the engine holds it for this repository's project: the base with its defaults version and digest when the role is on `instructions_base: default`, then your rules, or just the rules on `none`; with no role it prints all four, and a role that is not configured says so. `status` shows the same on each role's row (`base default 1.7.0, sha256 …, file, 18 bytes, …` or `base none, …`; the size is the rules'), and `status --json` and the MCP status carry `base`, `base_version`, `base_digest` and `base_bytes`.

`brigada instructions convert <role>` (experimental) turns a role on `none` whose file came from a default into a rules file on `default`. It finds the default the file's header names the way `instructions diff` does, lists each default line you changed or removed with its line number (a rules file only adds, so restate the ones that still matter as rules, or drop them), and takes the lines you added as the rules; a file still equal to its default becomes an empty rules file. It prints what it would write (the rules, and `instructions_base.<role>: default` in `.brigada/project.yaml`) and asks `Write these? [y/N]`; a no, an end of input, or no terminal without `--yes` writes nothing and exits 1. A file with no header, or whose default is not found, is refused with the reason. Run `brigada project import` afterwards to apply it. `status` names this command (`, convert: brigada instructions convert <role>`, and `"convert": true` in its JSON) for each role on `none` whose file came from a default.

`brigada instructions diff <role>` prints one three-way diff (diff3 style) of your file, the default it was generated from and the new default, so your edits and the default's change read together. It finds the generated default by the header's version, checked against the header's digest, else by the digest alone in any shipped version. If neither finds it, it explains why and shows a two-way diff. `brigada init --take-default <role>` replaces that file with the current default; import afterward to apply it. Both commands also accept a shipped skill name, and `brigada-operator`, the operator's own skill ([The operator flow](02-attach.md#the-operator-flow)).

### Skills

Skills supply task-specific procedures alongside the role instructions. Init supplies `bugfix`, `cli-flag`, `config-setting`, `dependency`, `docs-change`, `early-verification`, `refactor`, `schema-migration`, `surface-parity` and `verify`. Write your own at `.brigada/skills/<name>/SKILL.md`, or under the configured `skills_dir`; import reads `.brigada/skills` when the file names no `skills_dir` and that directory exists:

```markdown
---
name: migration-review
description: Check a database migration and its rollback.
for: reviewer
---
1. Read the migration and the existing schema.
2. Check upgrade and rollback behavior against existing data.
3. Verify the migration tests cover the affected constraints.
4. Report concrete failures with file references.
```

The frontmatter requires `name` and `description`, with optional `for:`; other keys are refused. The name matches its directory, starts with a lowercase letter or digit, uses lowercase letters, digits and hyphens, and is at most 64 characters. The description is at most 1024 bytes. `for: worker` sends the text only to workers, `for: reviewer` only to reviewers, and `for: both` (also the default when omitted) to both. Reviewers see the names of worker-only skills without their text. Skills take precedence over role instructions on judgment questions; when skills disagree, the earlier one wins, and the contract remains above both. Reviewers judge the change against the procedures the author was asked to follow. Each skill’s directory line follows the configured `skills_dir` relative to the checkout; the directory is recorded at task creation, so a later change to `skills_dir` does not alter the line of a task already created.

Run `brigada project import` to import the set. Paths must stay inside the repository, including after resolving symlinks. Each skill text, including frontmatter but excluding its generated header, is at most 4096 UTF-8 bytes, with no NUL. Instructions plus applicable skills are bounded at 16384 bytes for a worker and 24576 bytes for a reviewer; these count the project's texts only, and a role's shipped default on `instructions_base: default` rides on top of them. An invalid import or task selection is refused with the offending name and bound; nothing is truncated.

The foreman reads imported descriptions from `status` and picks zero to two skills matching each task's shape; it can read a skill file to understand its fit. Tell the foreman which skills to use, or to use none: your choice overrides its selection. The task's `skills` list preserves order; unknown or repeated names refuse the whole call. The texts are copied when the task is created, so later imports do not alter its work or reviews. For a task that has not started, `plan_amend` entries in `retier` or `respec` can replace the list; omit `skills` to keep it or use `[]` to clear it.

### Area ownership

An area gives a part of a repository durable standards and context. Areas are a repository convention any project can adopt, interpreted by the foreman and the reviewer through their instructions; `brigada init` creates no area for a new project. This repository's own areas are `status`, `adapters` and `landing`, under `.brigada/areas/`. There is no engine loader or path matcher for `area.yaml`, an `areas:` key in `.brigada/project.yaml` is refused as unknown, and no area audit is scheduled — any audit is operator-initiated. The full contract is in [design §20](../design/20-areas.md).

Each area lives in `.brigada/areas/<area>/` with a three-key `area.yaml`:

```yaml
label: status
paths: [internal/engine/status*]
skills: [surface-parity]
```

- `label` is the bare area name and forms the tracker label `area:<label>` (`area:status` here).
- `paths` are repository-relative slash globs matched with exactly the `approval_protected_paths` rule ([Gates and rules](07-plans.md#gates-and-rules)): a pattern with no glob character (`*`, `?` or `[`) matches by containment; a glob pattern is tried with `filepath.Match` against each path-like word, so `internal/engine/status*` matches `internal/engine/status.go` but not a deeper path; a trailing `/**` matches everything under its directory.
- `skills` names imported [standards skills](#skills), which omit `for:` so worker and reviewer both receive them.

Context lives beside `area.yaml`, never as a YAML key. `state.md` is at most 2 KB, stays current and is overwritten with what is true now. `decisions/NNNN-slug.md` holds one immutable decision per file, at most 4 KB, written once; a later decision supersedes an earlier one by carrying a `supersedes: NNNN` header, and superseded decisions filter out of queries. A query lists at most 50 titles newest first, and the foreman opens at most five decisions per planning turn. Selected context reaches a task only as foreman-written spec text in a clearly labeled Area context section of at most 16 KB; the worker prompt gains no area section. A decision file lands as part of the task that made the decision, `state.md` is updated then, and old decisions are never edited or pruned.

Routing is model-driven. Planning matches the ordinary target paths named in a task's spec against area paths and attaches the area's standards skills in addition to the foreman's zero-to-two procedure picks. The [reviewer](07-plans.md#reviews) backstops routing by matching the task's recorded changed paths with the same rule; on a match planning missed, it reads `area.yaml` and the relevant `SKILL.md` from its review worktree and rejects standards violations as findings. Open concerns with a lifecycle are tracker issues labeled `area:<label>` — area files never duplicate what commits, issues, plan files and git log already hold.

Set these `approval_protected_paths` patterns in `.brigada/project.yaml` to put standards and context changes before you as the operator, at the plan and land gates:

```yaml
approval_protected_paths:
  - .brigada/skills/**
  - .brigada/instructions/**
  - .brigada/areas/**
```

After editing or pulling those files, run `brigada project import`. A new or edited `SKILL.md` changes nothing for planning until re-imported, and an unimported name in `skills` is refused.

### The foreman, effort and tools on agents

The foreman's model and effort are chosen in `brigada init`, or with `brigada project foreman [--repo URL] [--harness H --model M [--effort E]]` ([section 11](11-foreman-harness.md#11-the-foremans-harness)). The foreman chooses each task's effort separately. An agent's `effort` and `permission` are set on the runner's `--agent` ([section 8](08-agents.md#8-agents-quota-and-health)), with `permission.<harness>/<model>` in the config file as the per-model default for the permission ([section 13](13-configuration.md#13-configuration-reference)).

[Back to the guide](../GUIDE.md) · [Previous: Finishing: the land job](05-landing.md) · [Next: Plans, checks and reviews](07-plans.md)
