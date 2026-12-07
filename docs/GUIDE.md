# brigada: user guide

This guide follows how an engineer uses brigada: install and run `brigada init` in a repository, talk to the foreman with `brigada attach`, add a coordinator over several repositories, watch the work, land it, and configure the project. The [README](../README.md) is the short version. For the terms of use, see [TERMS.md](TERMS.md).

Contents:

1. [Install and `brigada init`](#1-install-and-brigada-init)
2. [Talking to the foreman: `brigada attach`](#2-talking-to-the-foreman-brigada-attach)
3. [Several repositories](#3-several-repositories)
4. [While work runs](#4-while-work-runs)
5. [Finishing: the land job](#5-finishing-the-land-job)
6. [Configuring a project](#6-configuring-a-project)
7. [Plans, checks and reviews](#7-plans-checks-and-reviews)
8. [Agents, quota and health](#8-agents-quota-and-health)
9. [The record and stats](#9-the-record-and-stats)
10. [Backups and recovery](#10-backups-and-recovery)
11. [The foreman's harness](#11-the-foremans-harness)
12. [From another harness](#12-from-another-harness)
13. [Configuration reference](#13-configuration-reference)
14. [Command reference](#14-command-reference)
15. [Known limits](#15-known-limits)

## 1. Install and `brigada init`

You need `git`, a repository with a git remote, and signed-in agent CLIs on `PATH`. macOS and Linux on amd64 and arm64 are supported; Windows is not. Homebrew, the install script, the prebuilt binaries and the `.deb` and `.rpm` packages need no Go toolchain; `go install` needs Go 1.27 or newer.

```sh
brew install blackfire-ai/tap/brigada
brigada version
```

or the install script (it verifies the release against `SHA256SUMS` and installs into `~/.local/bin` without sudo):

```sh
curl -fsSL https://raw.githubusercontent.com/Blackfire-AI/brigada/main/install.sh | sh
```

or, on Linux only, install a release's `.deb` or `.rpm` package directly. No apt or dnf repository is hosted, so the packages do not update on their own:

```sh
sudo apt install ./brigada_<version>_amd64.deb
sudo dnf install ./brigada-<version>.x86_64.rpm
```

or `go install`, with `$(go env GOPATH)/bin` on your `PATH`:

```sh
go install github.com/Blackfire-AI/brigada/cmd/brigada@latest
brigada version
```

Prebuilt binaries, tarballs and the `.deb` and `.rpm` packages are on the [releases page](https://github.com/Blackfire-AI/brigada/releases), listed in `SHA256SUMS` and covered by the release's build provenance attestation.

### The parts

Four parts, one binary:

- The **foreman** is an agent session (a `claude`, `codex`, `opencode` or `qwen-code` CLI) that has brigada's tools. It turns your asks into plans and decides what to do when a task needs judgment. You talk to it with `brigada attach` ([section 2](#2-talking-to-the-foreman-brigada-attach)); while nobody is attached, the engine wakes it headless.
- The **engine** holds the store (one SQLite file), the rules and the dispatcher, and serves everything on one Unix socket. It runs no model. It starts on demand when any command needs it and exits after 30 idle minutes (no live jobs, no attached chat, no open requests).
- The **runner** is the process you leave running. It offers your signed-in CLIs as agents, leases jobs from the engine, runs each worker in a git worktree, runs the task's check, and pushes the task's branch.
- The **repo remote** is where the branches land, along with the plan files on the `brigada/plans` branch.

### What init does

Run `brigada init` inside a repository. (At the top of a folder that holds several repositories, init does something else: see [section 3](#3-several-repositories).) The repository must have a git remote. Init uses its sole remote whatever the name; with several, it prefers `origin`. With several and no `origin`, it asks which one to use; pass `--remote NAME` for a non-interactive run. All URLs of the selected remote must name one repository. Init prints the canonical repository identity, then walks you through four steps. An SSH remote using a single-word alias is resolved with `ssh -G`; init shows the alias, resolved identity and SSH registration transport and asks you to confirm (`--yes` accepts). If resolution fails, use `--repo` to give a full URL. `--repo` also accepts a canonical `host[:port]/path` identity when the selected remote is SSH-like and builds its SSH transport using the selected remote's URL user; for other remotes, give a full URL. Give a full URL for a repository path ending in `.git` as well. Init shows the selected identity and transport and asks for confirmation (`--yes` accepts). The registered transport uses the real hostname, so SSH settings configured only for the alias in `~/.ssh/config`, such as a dedicated key, do not follow it. Nothing is written or started until you confirm the plan at the end. To check the same pre-flight facts later, without running init, use `brigada doctor` ([command reference](#starting)).

Before step 1, init checks the installed CLIs in order (`claude`, `codex`, `kimi`, `opencode`, [`dsh`](#dsh-experimental), and `qwen-code`) and prints one `Signed in:` line naming the confirmed ones, with the probe's detail in parentheses where there is one (opencode: its provider count and the command that counted them), then one line for each installed CLI whose sign-in it cannot check, such as `kimi: init can't check sign-in.`. CLIs that are not installed are not named. With `--yes` or `--probe` the same facts print as the `Agent CLIs found:` list.

- For Claude and Codex, init runs `claude auth status` and `codex login status` if their installed help documents them. If neither the probe nor `--signed-in` confirms authentication, it asks `Are you signed in to claude? [y/N]` before step 1. Answering no leaves that CLI out, models and all.
- Kimi has no verified sign-in check. Init tells you to run `kimi login` first if needed, then asks `Use kimi? [y/N]:` in step 2.
- For opencode, init runs `opencode providers list` if its help documents `providers`, or `opencode auth list` on older versions. Stored provider credentials confirm sign-in. If sign-in remains unconfirmed, it asks `Use opencode? [y/N]:`. When the check is unavailable, it tells you to run `opencode auth login` first if needed. Keys may also come from your environment — and an opencode that runs on environment keys alone holds no stored credential, so the probe cannot confirm it: it is then left out of the foreman menu, for the menu lists the models of the *confirmed* CLIs. Pass `--signed-in opencode` to confirm it yourself, or store a credential once with `opencode auth login` and the probe confirms it from then on; `brigada project foreman --harness opencode --model <provider/model>` chooses it on a project init already wrote.
- dsh is installed when `dsh` is on `PATH`; init reads only `dsh --version` and makes no model call. It cannot check sign-in, so it asks `Use dsh? [y/N]:` in step 2 and offers `deepseek-flash` and `deepseek-v4-pro`. When `DEEPSEEK_API_KEY` is not set, a one-line note says dsh needs it exported before `brigada start`, or stored through dsh's own credential store; the note never blocks init and the key is never printed.
- qwen-code is installed when `qwen` is on `PATH`; init reads `qwen --version`, gates the model listing on `qwen --help`, and makes no model call. It cannot check sign-in, so it asks `Use qwen-code? [y/N]:` in step 2 and offers the models `qwen --list-models` prints, and the static pair `qwen-subscription/qwen3.8-max` (standard) and `qwen-subscription/qwen3.8-flash` (light) when the flag is undocumented or the listing fails. Confirmed with `--signed-in qwen-code`, its models join the foreman menu in step 1 and the use question goes. It runs with auto-approve: when it writes code it can run any command on this machine without asking. It takes every class like claude and codex, so init asks no question about writing, and its models carry no effort levels, so the foreman effort question is skipped.
- `--signed-in` confirms authentication without a question (for Kimi, opencode, dsh and qwen-code, that also answers the use question). With a distinct `account=LABEL` on `--agent`, a sign-in or use question names that account. Status output is read in memory, never printed or stored. Init never runs a login command or a model.

1. **The foreman.** The foreman plans the work and decides what happens when a task needs judgment. It runs whenever work finishes, so it uses that agent's quota. Only Claude, Codex, OpenCode and qwen-code can be the foreman ([section 11](#11-the-foremans-harness) states why). Init asks `Which model should the foreman run?` and lists every model of the signed-in Claude, Codex, OpenCode and qwen-code CLIs, in CLI order, as `harness/model` with a note:

   The foreman menu uses the rows below. Workers use every known-family model in each CLI's list; opencode offers individual picks across providers.

   | CLI | Model source |
   |---|---|
   | `claude` | The aliases `claude --help` names (`fable`, `opus` and `sonnet` in current CLIs; `sonnet` and `opus` when it names none) and `haiku` (Anthropic), plus any other models Claude Code's own cache lists. |
   | `codex` | The CLI default first (shown by the top-level `model` of `$CODEX_HOME/config.toml`, or `~/.codex/config.toml` when `CODEX_HOME` is unset; its note names that config path, and it is stored as `default`), then the catalog models from `codex debug models`. If the config cannot be read, the entry says `CLI default`. |
   | `kimi` | The CLI default and configured models from `~/.kimi-code/config.toml`; worker-only. |
   | `opencode` | The `provider/model` list from `opencode models`; its known-family models are foreman candidates, and workers pick individually across providers. |
   | `qwen-code` | The `qwen --list-models` rows when the root help documents the flag; the static pair `qwen-subscription/qwen3.8-max` (standard) and `qwen-subscription/qwen3.8-flash` (light) otherwise; its models carry no effort levels. |

   Models whose family init cannot tell are left out; Codex's `default` counts as OpenAI. `Pick 1-N, or type harness/model [D]:` takes a number or a typed `harness/model` that names a signed-in Claude, Codex, OpenCode or qwen-code model of a known family. `D` is the foreman saved by the last run, else the first Claude model, else the first Codex model, else the first OpenCode model, else the first qwen-code model; the saved one is marked `current`. After three bad answers init stops and names `--foreman HARNESS/MODEL`. With only one candidate, init prints `Foreman: HARNESS/MODEL (the only model that can plan)` and skips the model question.

   Then it asks once, for the foreman only, `How hard should the foreman think? Higher means better plans and decisions, and slower turns that use more of the plan's limits.` For Claude the levels are `medium` (marked as Claude Code's default), `low`, `high`, `xhigh`, `max`. For Codex they are the model's catalog levels, its default first (tagged `your codex default` when it comes from `model_reasoning_effort` in your config, else `codex's default`), the rest in catalog order. `Pick 1-N or type a level [1]:` takes a number or a listed level; Enter records the first entry's level, or the saved one on a rerun. A model with fewer than two levels is not asked. Workers get no effort question: for each task the foreman says how hard a model should think.

   `--foreman HARNESS/MODEL[@EFFORT]` answers both questions; without `@EFFORT` an interactive run still asks the effort. With `--yes` or `--probe`, the foreman must be among the usable `--agent` models, and its agent effort is used unless `@EFFORT` overrides it. The step ends with how to change the choice later: `brigada project foreman --harness H --model M --effort E`, or run `brigada init` again.

2. **Workers.** Each agent CLI can run tasks, and init offers every model the CLI knows. For each task the foreman says how heavy a model it needs (light, standard or heavy) and how hard it should think, and brigada picks the model of that tier with the best record on this repo. The tier comes from brigada's model table, unless the local config sets `tier.HARNESS/MODEL`. Init leaves out a model that a newer version of the same line in the CLI's list replaces, such as `gpt-5.6-sol` beside `gpt-6.1-sol`, unless it is already saved. For each installed CLI, in order, init prints its sign-in line and then asks:

   - Claude and Codex: `Use claude's models for tasks (opus, sonnet, haiku)? [Y/n]:`. The parenthesis lists the models heaviest tier first when there are at most three, else the first model and `and N more`. Enter is yes; a rerun defaults to whether that CLI had saved agents. Yes makes every model one agent.
   - Kimi: the unchecked sign-in text and `Use kimi? [y/N]:`, then the warning that Kimi has no sandbox (when writing code it can run any command on this machine without asking; its reviews are not read-only either, [section 8](#permissions-per-agent)) and `Let kimi write code too, not only review? [y/N]:`. Enter or no gives every configured Kimi model `classes=review`; yes also allows implementation and answers. A rerun defaults to the saved classes. Kimi's configured effort stays in `~/.kimi-code/config.toml`.
   - qwen-code: its unchecked sign-in text, `Use qwen-code? [y/N]:`, then the warning that with auto-approve it can run any command on this machine without asking. It gets every model it offers with the classes `implement+review+answer`; no question is asked about writing.
   - Opencode: `Which models should opencode run?`, with the `provider/model` entries from `opencode models` (only models with a recognised family are numbered, and init reports how many it left out), a `-  don't use opencode` row, and `Pick numbers (1,3) or -, or type provider/model [-]:`. It takes several comma-separated numbers, one or more typed `provider/model` names (a bare `glm-5.3` is refused), or `-`; a bad number asks again. A rerun defaults to the saved picks.
   - Every chosen model is one agent with the classes `implement+review+answer`, except Kimi's. A saved agent's other settings (account, tools, effort) are kept. The step ends with how to change this later: run `brigada init` again, or edit your own defaults in the CLIs' configs.

   `--agent` once per model replaces these questions: use `effort=LEVEL` for an explicit agent effort, and set `classes=review` explicitly to keep Kimi reviewing only; the flag's class default is `implement+review+answer`. The foreman questions are still asked, over every model of the signed-in Claude, Codex, OpenCode and qwen-code CLIs, and a foreman model that is not among the agents is registered as an agent with `classes=none`.

   A reviewer comes from a different model family than the author when one is available, so two families (for example Claude and Codex) give cross-family reviews. That is the engine config's `review.family`: `prefer` (the default) falls back to the same family, then the author's own agent when the author's family is known, labelled in history; `require` insists on another family. Init counts distinct families among usable agents whose classes include `review`; two CLIs serving the same family count once. With fewer than two under `prefer`, init prints a `WARNING` naming the fallback and goes on: it reports ready and needs no acknowledgement. Under `review.family = require` it prints `LIMITED SETUP`, stops, and writes and starts nothing, unless you pass `--accept-limited`; a limited setup still runs, but reviews that need another family wait, ending their reason with `, review.family=require`, and `brigada status` shows them.

   A foreman whose CLI you decline to use for tasks (`Use codex's models…` answered no) is still registered as an agent with `classes=none`, so its turns have somewhere to run. The Plan shows it as `foreman only`.

3. **Tasks at once.** Init names this machine's core count and asks `Tasks at once [N]:` (1–64). Enter keeps the saved choice, or defaults to half the cores, at least 1 and at most 4. `--parallel N` supplies the answer; `--yes` and `--probe` use it, else the saved choice, else that default. On apply, init writes `caps.global = N`, `caps.plan = 3` and per-account caps (Claude 3, Codex 2, Kimi 1, OpenCode 2, dsh 1, qwen-code 1, each no higher than N) to the local brigada config, preserving other settings. A cap key the config already has keeps its value, and the plan names each value it keeps and each one an explicit answer or `--overwrite-config` changes; `caps.global` still follows an explicit answer (`--parallel N` or a typed number), and `--overwrite-config` lets the run replace every existing cap. The runner uses `--max-parallel N`. The engine reads caps when it starts. `brigada config` shows the config file to edit; after changing caps, run `brigada stop --engine`, then `brigada start` to start the engine and runner again. If the engine is already running when init changes caps, init prints the restart instructions.

4. **The check.** Init explains: `A command that must succeed (exit 0) before a task's work is accepted.` It names the build files that supplied candidates: `Found uv.lock, so the suggestion is:`, for example. With several candidates it says `so the suggestions are:` and lists one line per candidate, best first, with its note. It asks `Check command [<best>]:`; Enter takes that command. The sources are:

   | Source | Candidates |
   |---|---|
   | `Makefile`, `justfile` | targets named `check`, `ci`, `test`, `lint`, `typecheck` (as `make T` or `just T`), aggregates first; the note shows the target's prerequisites or first recipe line |
   | `package.json` scripts | `npm run check`, `npm test`, `npm run lint`, `npm run typecheck` |
   | `go.mod` | `go test ./...`, plus the Go tool scope |
   | `Cargo.toml` | `cargo test` |
   | `uv.lock` | `uv run pytest` |
   | `poetry.lock` | `poetry run pytest` |
   | `pyproject.toml` or `pytest.ini` | `python -m pytest` |

   Type the command itself to replace the suggestion, or `-` for no check (work goes straight to review; add a check later). Bare numbers are refused and asked again, up to three attempts. With no candidates, init prints `Found nothing brigada recognises.` and asks `Check command, or - for none [-]:`; Enter picks no check. Init derives no worker tool scope from the check: a Claude agent with no scope or permission of its own, here or in your config file, is saved with the harness default as its explicit `permission=` (`bypassPermissions`). An existing `worker_tools` in `.brigada/project.yaml`, or a `tools=` on an agent, still reads, with the deprecation warning that names `permission=`. `--tools` and an agent's own `tools=` still win and write the deprecated spelling. `brigada config` shows each agent's resolved `permission:` and takes the `permission.<harness>/<model>` key in the machine config file. The step ends with how to change the check later: edit `default_check` in `.brigada/project.yaml`, then run `brigada project import`. No check leaves that key out, removing it on a rerun if needed. Init never executes the check. A project's `worker_tools` applies to its Claude workers' work and fix jobs, in place of the agent's `permission=` ([section 8](#8-agents-quota-and-health)).

   On a rerun with an existing `.brigada/project.yaml`, the step is asked again: the prompt defaults to the current `default_check`, and Enter keeps it. That command is marked `current`; when it is also a suggestion it is listed only once. If the project has no check, `no check` is marked `current` and `Check command [-]:` keeps it even when candidates are found. `--check` answers the step without a question; `--check none` and `--check -` both pick no check. With `--yes` or `--probe` init asks nothing and keeps the project file's choice, else the best candidate, else no check.

   Steps 1 and 2 each end with a line saying how to change that choice later.

The `Plan` block then shows:

- `Foreman:`, which names the chosen model and its effort, as `claude/sonnet, effort medium` (no effort suffix when none is recorded). Configured defaults use their resolved names when available, otherwise `CLI default`.
- `Agents (every model of each CLI; the foreman picks the tier per task):`, with each harness, model (and `@high`, for example, when an `--agent` set an effort), family, tier and role. The tier is the model table's unless a `tier.` config key overrides it. The role is `writes code, reviews`, `reviews only` or `foreman only`; a long role wraps within its column. Family labels include `Anthropic`, `OpenAI`, `Moonshot` and `Zhipu (GLM)`.
- `Reviews:`, which counts the review-capable model families and says what reviews do under the effective `review.family`: with `prefer` (the default) and one family they prefer another family and fall back to the same family or the same agent; with `require` they wait for another family.
- `At once:`, with the machine limit and each usable account's cap.
- `Check:`, which names the check and reminds you that init does not run it and that you can edit `.brigada/project.yaml`, or shows `none (work goes straight to review)`.
- `What workers may do:`, with a row for each harness that implements. Claude gets `edit files and run commands under permission <mode>`, or `edit files; no commands` for `none`; an agent that still carries a deprecated `tools=` scope keeps `edit files; run only: …`. Codex can edit and run commands inside its sandbox. Kimi, if allowed to implement, can edit and run any command without asking. qwen-code edits files and runs any command without asking. Opencode gets `edit files and run commands under OpenCode's rules for the agent's permission=`.
- `Files in this repository`, which lists each file's state first (`new`, `changes`, `unchanged`, or `left alone`, with its reason after the path), then its path and its purpose. On a first run the list is `.brigada/project.yaml`, the four role files and the nine default skills, plus an `unchanged` row for `.git/info/exclude`, whose line hiding the private Claude Code settings goes only when it is there (below); on a rerun over an older init's leftovers it also names the wiring it strips and the marked operator files it removes (below). Changes to existing files show diffs and keep other settings and comments; new files show full contents only with `--verbose`. Init never commits these files.
- `Push probe:`, on its own line outside the file list: it names the remote and says a scratch ref is pushed to it and deleted, to verify the push path before anything is written (below).
- `In the background:`, with the persistent runner, its log, `brigada stop`, and the engine's exit after 30 idle minutes.
- `Next:`, the closing text: talk to the foreman with `brigada attach`, send `brigada ask "what you want built"` without a conversation, or give your own coding agent the operator skill with the installation command init prints ([the operator flow](#the-operator-flow)), then watch `brigada status`.

Then, after you confirm (`y` at the prompt, or `--yes`), init:

- probes the push path first, before it writes anything: it pushes a scratch commit to the remote as `refs/brigada/probe/<hex>` — outside your branches, built without touching your HEAD, index or working tree — and deletes it with a second push. The commit carries your machine's git identity (`user.name`/`user.email`; init stops and names the fix if either is unset), and in a repository with no commits yet it is an empty-tree commit. What happens next depends on the remote's answer:
  - the remote answered and refused the push: init fails before anything is written or the runner started, printing the remote's own words and, for a signature it knows, the fix — `marked as read only` means the key or token lacks write access; `GH007` or `private email` means set your noreply `user.email` (or an `includeIf` per remote); `Permission to … denied` means the credential's scope does not include this repository; anything else prints the remote's error as it came;
  - the remote could not be reached at all (a DNS failure, a refused or timed-out connection, a failed TLS handshake — git's own transport error, not the remote's words): init prints a `WARNING:` naming the error and that the push path is unverified, and continues, because init may run offline;
  - the push worked but the delete failed: init prints a `WARNING:` with the surviving ref's full name and the exact command that deletes it (`git push <remote> --delete refs/brigada/probe/<hex>`) and continues. No later init or doctor run reconciles probe refs: a ref left behind stays until you delete it.

  The probe verifies the machine-identity, ambient-credential push path only, not the runner's or the plan-file mirror's distinct identities and credentials: the mirror commits as `brigada <brigada@brigada.invalid>`, the landing clone falls back to `brigada runner <runner@brigada.invalid>` when the host has no identity, and the runner may push with its own configured credentials, so a passing probe does not guarantee that a landing push passes. A future `brigada doctor` will report the same probe;
- writes **`.brigada/project.yaml`** ([section 6](#6-configuring-a-project)). The file is yours to commit; brigada never commits anything in your repository and never pushes your work for you — init's one disclosed exception is the scratch-ref probe above, which it pushes and deletes. The write is refused if the file is a symlink or names another repository, and a file that changed after the plan was shown is not overwritten;
- writes the four role files under `.brigada/instructions/` and the default skills under `.brigada/skills/` ([the operator flow](#the-operator-flow)). These are yours to commit as well: the import reads your working copy, the foreman's checkout what is pushed. The operator skill is not among them: init prints the command that installs it and runs nothing ([the operator flow](#the-operator-flow));
- strips brigada's wiring from the repository, unless `--no-wiring`: the `brigada` server in `.mcp.json`, the hooks in private `.claude/settings.local.json` and the legacy brigada hooks in shared `.claude/settings.json`, the `brigada` table in `.codex/config.toml`, `.brigada/foreman.md` and its block in `AGENTS.md` with `CLAUDE.md`'s import section, the old foreman skill, and the `/.claude/settings.local.json` line in git's `info/exclude`. Init writes no harness wiring; only brigada's own entries change, and a file you have not edited comes back byte for byte;
- starts the engine on demand, imports the project file (recording where each value came from, [section 6](#6-configuring-a-project)), registers the foreman, saves the agent and concurrency choices and starts one detached runner. The answers replace what they cover — an interactive run's questions replace every saved line of each CLI asked about, so declining a CLI removes its lines, while `--agent` replaces the harness and model pairs it names — and every other saved agent line stays in the agents file and the runner serves it, unless `--overwrite-config` is passed. If its agents or concurrency changed, init restarts the runner with the new choices; otherwise it keeps the running one. The restart waits out the runner's running jobs — no job is cut — and `--now` restarts at once instead, cutting them. The runner's log is `runner.log` in the state directory.

### Flags

| Flag | Meaning |
|---|---|
| `--repo URL` | Register the given full URL, or a canonical `host[:port]/path` identity when the selected remote is SSH-like; init shows and confirms the identity and transport. |
| `--remote NAME` | Choose a git remote; needed without `origin` when the repo has several remotes and init cannot ask. |
| `--probe` | Print the plan — which names the push probe — and write nothing, push nothing and start nothing. |
| `--verbose` | Also print the full contents of new repository setup files. Diffs for existing files are always shown. |
| `--yes` | Apply the displayed plan without prompting. It does not confirm authentication. `--yes` and `--probe` together are a usage error. |
| `--now` | Restart a running runner at once when its agents or concurrency changed, cutting its running jobs; without it the restart waits out running jobs. |
| `--agent SPEC` | Repeat once per model. The same syntax and defaults as `brigada runner --agent` ([section 8](#8-agents-quota-and-health)): `harness=<h>[,model=<m>][,classes=…][,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,permission=<mode>][,read-scope=true|false][,tools=…]` (`tools=` is deprecated for `permission=`). Replaces the worker models questions and Kimi's writing question; the foreman model and effort are still chosen in step 1. Use `classes=review` to keep Kimi reviewing only. |
| `--signed-in HARNESS` | Confirm an installed harness is signed in (repeatable or comma-separated). Local only. |
| `--foreman HARNESS/MODEL[@EFFORT]` | Choose a signed-in Claude, Codex, OpenCode or qwen-code foreman model and effort, for example `claude/sonnet@high`. `H/M` without `@E` skips the model question but still asks for effort in an interactive run. |
| `--parallel N` | Tasks at once (1–64); answers step 3 without a question. |
| `--overwrite-config` | Replace config caps and saved agent lines that already hold another value. Without it init adds only missing cap keys, reports each value it keeps and each one it changes, and keeps the saved agent lines its answers do not replace (those of CLIs an interactive run does not ask about, and harness and model pairs `--agent` does not name); the runner serves those too. |
| `--check CMD` | The default check; answers step 4 without a question. |
| `--tools SCOPE` | Deprecated (use `permission=`). Worker tools in runner `tools=` syntax (`Bash(npm test:*)+Bash(npx jest:*)`, or `none`). An explicit agent `tools=` wins; a `tools.claude/<model>` line in your config file is kept unless you pass `--tools`. |
| `--accept-limited` | Acknowledge fewer than two review families. It matters only under `review.family = require` (reviews then wait for another family); under the default `prefer` init warns and goes on without it. |
| `--no-wiring` | In a repository, a no-op with a note: init writes no harness wiring and, on a rerun, strips no wiring; the legacy operator cleanup ([removing brigada](#removing-brigada-from-a-repository)) still runs. In a parent folder, skip the coordinator's wiring. |
| `--all` | Only in a folder that is not a repository ([section 3](#3-several-repositories)). |
| `--base default\|none` | What a new project's role files hold (default `default`): rules-only files with `instructions_base: default` for the four roles, or with `none` the complete default text in each file. A project that already has role files keeps its setting. Only in a repository ([section 3](#3-several-repositories) for parent folders: it is a usage error there). |
| `--take-default NAME` | Reset one generated file to the new default under a fresh header, whatever it holds now: `NAME` is a role (`foreman`, `plan_review`, `worker`, `reviewer`) or a default skill name. A role whose key the `instructions:` map does not carry gets the key back at its default path, so the restored file is configured again; the worker on `instructions_file` keeps that alias. It touches that file (and that one map line), needs no engine and asks nothing; run `brigada project import` to apply it. An unknown name is a usage error listing the valid ones. |
| `--state-dir DIR`, `--config PATH` | As for every command. |

### Without a terminal

Init still reads answers from standard input, one line per question, and prints each prompt on its own line. Supply answers only for questions that are asked, in this order:

1. The git remote name when the repo has several remotes and none named `origin`, unless `--remote` supplies it. Then any unconfirmed Claude or Codex sign-in answers, before step 1.
2. The foreman model (a number or `harness/model`), then its effort when offered. `--foreman H/M@E` supplies both; without `@E`, effort is still asked. A single usable model needs no model answer.
3. Workers, in CLI order: yes or no to using Claude's and Codex's models; Kimi's use answer when unconfirmed, then whether it may write code; opencode's use answer when unconfirmed, then its comma-separated model picks. dsh's and qwen-code's use answers come when unconfirmed; qwen-code asks no writing question.
4. Tasks at once, if `--parallel` was not given.
5. The check command, if `--check` was not given.
6. The final confirmation.

With explicit `--agent` flags, init first asks any needed authentication or use questions for those agents in CLI order, then asks the foreman model and effort; the worker model and Kimi writing questions are skipped.

On a first run, Enter picks the first foreman model and its default effort, uses all offered Claude and Codex models, leaves Kimi out at `Use kimi?`, and keeps Kimi reviewing only at its writing question. Opencode defaults to `-`, so Enter leaves it out. With `--agent`, the worker models questions and Kimi writing question are skipped; the foreman questions and any unconfirmed sign-in or use questions may still be asked.

With `--yes` or `--probe` init asks nothing, so the agents must come from `--agent`, sign-in from the status command or `--signed-in`, tasks at once from the saved choice or `--parallel`, and the check from the project file, the first check candidate, or `--check`; a worker tool scope comes only from an explicit `--tools` (deprecated) or an existing `tools=`, else each claude agent takes the `permission=` default. If a question is needed and input is at end of file, init fails and names the flag that supplies the answer.

The final prompt says what will happen, the push probe included, for example `Write 4 files, push and delete a scratch commit and start the runner? [y/N]:`. Answering no exits 1, pushes nothing and starts nothing. Declining one harness's sign-in only skips that harness.

A probe without prompts or writes:

```sh
brigada init --probe --agent harness=claude,model=sonnet --agent harness=codex,model=gpt-5 --signed-in claude,codex
```

If init fails after writing `project.yaml`, it says `partial init` and names the step that failed; fix the error and rerun it. Init is safe to rerun.

### Through your own harness

A third way to run the setup: paste a prompt into the coding agent you already keep open in this repository, and it installs brigada and walks init — the agent does the typing, you confirm the choices. A prompt that asks for exactly that:

```text
Install brigada on this machine and set it up for this repository, then
report what you did.

1. Install brigada: `brew install blackfire-ai/tap/brigada`, or
   `curl -fsSL https://raw.githubusercontent.com/Blackfire-AI/brigada/main/install.sh | sh`.
   Confirm with `brigada version`.
2. List which agent CLIs are installed and signed in — claude, codex,
   opencode, kimi, dsh — using their status commands only: never run a
   login, never print keys or tokens.
3. Run `brigada init --probe` in this repository and show me the plan it
   prints.
4. Ask me to confirm the foreman, which CLIs' models may run tasks, the
   check command and tasks at once; then apply the plan without further
   questions, for example:
   brigada init --yes --signed-in claude,codex --foreman claude/sonnet \
     --agent harness=claude,model=sonnet --agent harness=codex,model=gpt-5 \
     --check 'go test ./...' --parallel 4
5. Report the agents and the files written, which are mine to commit.
   Tell me I can talk to the foreman through you or with
   `brigada attach`. Then install your operator skill with
   `npx skills add Blackfire-AI/brigada --skill brigada-operator`.

brigada's repository is https://github.com/Blackfire-AI/brigada; its
README and docs/GUIDE.md answer most questions — consult them when a
step is unclear. Stop and ask me if a step fails or a choice remains
open. Never commit or push what init writes.
```

The plan step 3 shows names the push probe, so you confirm it with the rest in step 4: `init --yes` applies the displayed plan and pushes and deletes the scratch ref. The prompt's last line binds the agent, not init — the probe is init's own disclosed push, and the files init writes stay yours to commit.

The steps are this section's own: step 2 is the sign-in probe above (an opencode that runs on environment keys needs `--signed-in opencode` in step 4's list, for the probe cannot confirm it), step 3 is the probe plan of [without a terminal](#without-a-terminal), and step 4 is the `--yes` apply, whose answers come from the flags of [flags](#flags) because `--yes` asks nothing. The guardrails are init's own rules: it never runs a login command or a model, reads status in memory and never prints or stores it, and writes nothing until the plan is confirmed — by you, through the agent. Once the agent has installed the brigada-operator skill, it works brigada through that skill ([section 2](#2-talking-to-the-foreman-brigada-attach)): the prompt is only the door. An agent that already carries the skill — a rerun, or an install made with `-g` — needs none of this.

### Changing your setup later

Run `brigada init` again to change the foreman, its effort or the agents. Its questions default to the saved choices: the saved foreman and its effort (marked `current`), whether each CLI had agents, whether Kimi may write code and which OpenCode models were picked. The tasks-at-once step defaults to the saved limit. The check prompt defaults to the existing `.brigada/project.yaml` check, and Enter keeps it. A rerun adds config caps only where the key is absent and keeps the saved agent lines its answers do not replace — the runner keeps serving them — reporting what it keeps; declining a CLI's question removes its saved lines, and `--overwrite-config` replaces them. The role files follow the same rule ([Project instructions](#project-instructions)): a rerun rewrites a generated file nobody edited, and a role key missing from an existing `instructions:` map stays out — the role runs not configured, the plan says so, and `brigada init --take-default <role>` brings it back. Confirm the plan to apply changes. If the agents or task limit changed, init stops the detached runner and starts it with the new choices.

To change only the foreman, use `brigada project foreman --harness H --model M [--effort E]`. To change the check, edit `.brigada/project.yaml`, then run `brigada project import`.

After a reboot, run `brigada start`. It starts the engine and detached runner using the saved agents and concurrency, without the init questions. It succeeds if the runner is already running; if there are no saved agents, it asks you to run `brigada init` first.

`brigada config` shows the saved agents and runner state, this repository's foreman and every project setting with its provenance, and all machine config-file keys and defaults. Each section says how to change it. Outside a registered repository it still shows agents and machine settings, with a hint to run inside a repository brigada knows. Project reads start the engine on demand. Use `--state-dir DIR` and `--config PATH` to inspect another setup.

### Stopping

`brigada stop` stops the detached runner. It applies to the whole state directory, not just the current repository. `brigada stop --engine` also stops the engine.

Dispatch can also be paused without stopping anything. `brigada pause` pauses the whole engine and `brigada pause --repo URL` one project: no job of the paused scope is leased again, running jobs run to their end, and what they queue next waits. `brigada resume` with the same scope lifts that pause and no other. `brigada stop --engine --drain` builds on it: pause the engine, wait until no job of it is leased or running — naming the jobs it still waits on as it waits — then stop the runner and the engine as `--engine` does. Interrupting that wait stops nothing and leaves the pause in place; `brigada start` later lifts a drain's pause, while a pause you set with `brigada pause` stays yours to lift with `brigada resume`. `brigada status` prints a `paused:` line per pause — `paused: engine since 2026-11-09T10:00:00.000000000Z (drain); draining: task #3 work (running); 2 queued` — with its scope (the engine, or the project), its start, `(drain)` when `stop --engine --drain` set it, and the jobs still draining (`drained` once none is); the queued jobs of a paused scope are counted there and never listed as `held:` waits. A pause is not a needs-you entry and raises no notification.

Stop checks the lock before signalling, sends SIGTERM, and waits up to 10 seconds for each process to release its lock; it reports failure if a process is still running. It clears stale runner records without signalling their old pids, and succeeds when nothing is running. Neither form starts an engine. Other commands start the engine again on demand; `brigada start` starts the runner again with the saved agents. `brigada config` shows whether it is running. Stop keeps the saved agent choices.

### Removing brigada from a repository

Run `brigada remove` inside the repository. It prints a removal plan, then asks `Remove brigada from this repository? [y/N]:`. Answering no leaves everything in place and prints `Nothing removed.`. The repository is identified by its chosen remote, as with init.

The repository cleanup covers brigada's wiring:

- the `brigada` server in `.mcp.json`;
- the `Stop` hook (`brigada hold yield`) in `.claude/settings.local.json`, and the legacy brigada hooks in `.claude/settings.json`;
- the `brigada` table in `.codex/config.toml`;
- `.brigada/foreman.md`, and any `.claude/skills/brigada-foreman/SKILL.md` an older init left, each only when it has brigada's marker;
- brigada's managed block in `AGENTS.md` and its import section in `CLAUDE.md`: only the bytes between the markers go, with the separators init itself added, so a file you have not edited comes back byte for byte and a file init created is deleted;
- the `/.claude/settings.local.json` line in git's `info/exclude`;
- `.brigada/operator.md`, the operator guide an older init generated, when it still opens with init's generated header; any other file at the path stays.
- `.claude/skills/brigada-operator/SKILL.md`, the same guide as a Claude Code skill, when it carries init's generated header; an emptied `brigada-operator` directory goes with it. The skill the `skills` CLI installs at that path — a link into its own store — is not brigada's and stays.
- The four role files and nine default skills init wrote (`.brigada/instructions/<role>.md`, `.brigada/skills/<name>/SKILL.md`), only while they are unedited: a file you changed stays and the plan lists it as left alone. Skills you added yourself are never touched.

Other settings and hooks stay. A JSON file is deleted only if removing brigada's entries leaves nothing else in it. `.brigada/project.yaml` stays unless you pass `--delete-config`.

| Flag | Meaning |
|---|---|
| `--yes` | Apply the displayed plan and stop an unused runner without prompting. |
| `--cancel` | Cancel live jobs and unfinished plans when removing the project. Without it, live work makes removal fail: wait for it to finish or pass `--cancel`. |
| `--delete-config` | Also delete this repository's `.brigada/project.yaml`. |
| `--state-dir DIR`, `--config PATH` | As for every command. |

Removal archives the project, keeping its plans, tasks, stats and history ([section 6](#6-configuring-a-project)). On success it prints `brigada removed; project history kept.`. If other projects use the runner, it keeps running. Otherwise, if the runner is running, remove asks `stop the runner? [Y/n]`; Enter stops it. `--yes` accepts that too.

Remote `brigada/task-*` branches and `brigada/plans` are left alone. Remove lists them and prints `git push <remote> --delete` commands, naming the remote it checked (the one the project is named by: `origin`, else the only remote), for you to run yourself; if the remote cannot be checked, it says so. When Codex is installed, it also prints `codex mcp remove brigada-foreman` for a user-level registration that brigada does not create but an earlier install may have left. Remove does not run that command.

### By hand

The manual equivalents of what init applies (repeat `--agent` for each model):

```sh
brigada project foreman --harness claude --model sonnet --effort medium
brigada project import               # if you wrote .brigada/project.yaml
brigada runner --agent harness=claude,model=sonnet --agent harness=claude,model=opus --agent harness=codex,model=gpt-5 --max-parallel 4
```

A runner started by hand stays in its terminal.

### Where state lives

State lives in the state directory: `~/.local/state/brigada`, or `$XDG_STATE_HOME/brigada`, or what `state_dir` or `--state-dir` says. It holds:

- `store.db`: the store;
- `brigada.sock`: the socket;
- `engine.lock`, `engine.log` and `runner.log`;
- `artifacts/`: transcripts and check logs, one file each (the store only points to them);
- `tokens`: the credentials the roles use to talk to the engine, readable by you only; keep it that way;
- `runner/`: the runner's `mirrors/` of your repos, and a `worktrees/` directory per running job.

The socket path is limited to 104 bytes; a state directory that is too deep is refused with a message that says so.

The config file is `~/.config/brigada/config`, or `$XDG_CONFIG_HOME/brigada/config`, or what `--config` names. It is optional ([section 13](#13-configuration-reference)). The flags `--state-dir` and `--config` go after the command: `brigada status --state-dir DIR`.

## 2. Talking to the foreman: `brigada attach`

The foreman is an agent in a brigada-owned session: while nobody is attached, the engine wakes it headless on events, and `brigada attach` is the conversation with it. The chat and the headless turns are one transcript: your next chat sees everything the foreman did while you were away.

### Attach

**Attach** is a conversation with the foreman. Run `brigada` (or `brigada attach`) inside the repo: the repo's `origin` URL, or its sole remote when it has no `origin`, names the project, and you are put into the foreman's own session in your terminal, in the foreman's reading checkout of your repository — a clone brigada keeps under its state directory ([section 11](#11-the-foremans-harness)), where the repository's own `CLAUDE.md`, `AGENTS.md` and `.claude/` load as in any clone.

- **One at a time.** Only one chat can be attached at a time. If the foreman is in the middle of a headless turn, attach waits for it to finish; `brigada attach --force` cancels that turn instead.
- **`--model <model>`** runs this chat on another model than the project's foreman model; the session is the same, and the next headless turn uses the project's setting again.
- **`--effort <level>`** does the same for the reasoning effort, checked against the foreman's harness.
- **While attached**, the engine starts no headless turns.
- **What the foreman sees.** Its opening prompt carries the events that piled up while you were away (finished plans, parked tasks, questions) and any waiting messages; it reads new ones through its `events` tool as they arrive.
- **When you leave**, the engine records the session id the chat ended on, so the next turn continues it, and anything the foreman did not read is looked at again for a wake-up.
- **No foreman yet.** If the project has none, attach tells you the `brigada project foreman` command to run first.

With `claude`, an attached foreman is the same session the headless turns resume, so the next turn continues your chat. The first attach shows Claude Code's own "trust this folder" prompt for the foreman's working directory under the state directory: choose yes. Your own user-scope MCP servers load as in any session of yours; a repository whose `.mcp.json` still carries an older init's `brigada` entry must have it removed — rerun `brigada init` or run `brigada remove` — or the two `brigada` servers clash.

**The qwen-code trust prompt.** A `qwen-code` foreman can be attached: the session is Qwen Code's own terminal interface, and it continues the same session the headless turns resume. The first attach in the foreman's folder shows the CLI's "Do you trust the files in this folder?" prompt, once per folder. Until you answer it, the chat loads no MCP servers — so it has no brigada tools — and blocks hooks. Answer yes; the answer persists for that folder. Headless foreman turns are not gated by it.

**The Codex limits.** An attached `codex` session is Codex's own terminal interface. It does not carry brigada's tools, and Codex does not expose the thread in a form brigada can write back, so a later headless turn may start a fresh Codex thread instead of continuing the chat.

### The operator flow

The usual way in is through your own coding agent, the operator. Its procedure is the brigada-operator skill, and brigada never installs it: `brigada init` prints the command, and you run it yourself with the `skills` CLI —

```sh
npx skills add Blackfire-AI/brigada --skill brigada-operator
```

`--skill` picks the one skill to install from the repository. The install is project-local by default: the skill is linked into the agent directories of this repository. Add `-g` (`--global`) to install it at user level instead, for use across projects; `-a` (`--agent`, `*` for all) names the agents to link it into when you pick them yourself. To hold the skill at the brigada release you run, name the matching ref: append `@<ref>` to the repository, as in `npx skills add Blackfire-AI/brigada@<ref> --skill brigada-operator`, where `<ref>` is the tag of your brigada release. `npx skills update` moves an installation forward to the skill's latest version (`-g` updates global skills only, `-p` project skills only).

Init prints the command and never runs it: brigada gains no Node.js dependency and writes no harness configuration. Brigada never manages an installed copy of the skill, either: nothing of brigada's updates it or removes it, and only `brigada instructions diff brigada-operator` reads it. `brigada instructions diff brigada-operator` reads the installed copy — `.claude/skills/brigada-operator/SKILL.md` or `.agents/skills/brigada-operator/SKILL.md` in the repository, else the same under your home — and prints a two-way diff of it against the skill this brigada ships, or the shipped skill whole when none is installed. `brigada init --take-default brigada-operator` writes nothing: it prints the `npx skills add` command pinned to this release's tag, or unpinned for a build that is not a release. The copies an older init generated are different: `.brigada/operator.md` and `.claude/skills/brigada-operator/SKILL.md` files carrying init's generated header go on a rerun of init and on `brigada remove`, and any other file at those paths stays.

Open your agent in the repository and tell it, for example, "ask brigada to fix #12". The operator:

- **asks** with `brigada ask -`, naming files and document sections, the build order, tier hints and cooling accounts. The foreman and its workers read what is pushed, not the working tree, so what an ask cites is pushed first or put in the ask. The foreman reads the project's own repository's issues itself with its `issue_read` tool, so a bare issue number of that repository is often enough; the issue text goes into the ask when the issue is elsewhere — another repository, another tracker — or when the repository is not on GitHub and sets no `tracker` ([section 6](#6-configuring-a-project)) or `gh` is not signed in, and issue numbers stay as references for `Closes` and `Refs` trailers;
- **hears back** through `brigada wait`, started in the background in the same turn as every ask: `brigada ask` returns at once, the agent is woken only when the watcher exits, and each headless turn ends with a report. The operator prints the report whole with `brigada report --job N`, relays it to you, questions included, and sends your answer or veto with another `brigada ask` ([Watching from a script or an agent](#watching-from-a-script-or-an-agent));
- **watches** with `brigada wait`, `brigada status --json`, `brigada status`, `brigada history --task N`, `brigada history --job N` (a job's full verdict), `brigada logs --task N` and `brigada diff --stat N`; you watch the same work live in `brigada top`;
- **follows a landing**: merges the staging pull request with a merge commit once CI is green (when `land_target` is the default branch and `after_land` is none, there is no pull request to merge), and restarts the engine and runner after a brigada upgrade, or when their own code landed in the repository, once nothing pending needs the old behaviour;
- **recovers** after an outage by asking again: an ask re-wakes the foreman, even when its wake budget for the day is spent.

Approvals stay yours, and the operator does not approve on its own initiative. Plan approval, land approval, push approval, `--and-stop-asking`, tags and releases, and rule changes are your decisions; the operator tells you what waits. `brigada attach` below is the other way in: your own conversation with the foreman.

### What the foreman can and cannot do

The foreman's tools are brigada's — `plan_create`, `plan_amend`, `plan_accept`, `answer`, `task_restart`, `task_cancel`, `task_retire`, `land_retry`, `check_log`, `ask_user`, `retro_mark`, `retro_decline`, `status`, `history`, `issue_read`, `events`, `capacity`, `stats` — plus file tools, read-only on every foreman harness but `qwen-code`: on `claude` it may read and search files inside its reading checkout alone — a `Read`, `Grep` or `Glob` anywhere else is refused, in a headless turn and an attached chat alike, subagents included — with the shell, every editing tool and the web tools denied; on `opencode` the permission rules brigada rides in the environment deny the shell, edits, web fetches and reads outside the checkout, in a headless turn and an attach alike; on `codex` it runs in a read-only sandbox, which keeps a shell and does not confine its file reads to the checkout; on `qwen-code` the foreman keeps `--dangerously-skip-permissions`, so brigada does not limit its file tools to read-only — it has a shell and every editing tool — and does not confine its reads to the checkout, and only its instructions keep it from writing ([section 11](#11-the-foremans-harness)). `issue_read` reads an issue or pull request of the project's own repository — the repository itself, never one the foreman names — through the engine, with the user's own `gh` login, or from a Gitea forge when the project's `tracker` setting is `gitea` and `tracker_url` names it, with the token of the machine key `tracker.<host>.token`, which never reaches a job, the store, a log or an error; when the repository is not on GitHub and the project sets no `tracker`, the tracker is `none`, `gh` is missing or not logged in, or the number does not exist, its error says so, and the foreman asks you for the text. `land_retry` queues again the landing of a task parked by a rejected push, an environment failure or a failed land check, through the land rule with every gate applying, and answers `queued`, `held`, `stale_base` or `refused`; it refuses a task whose landing is already recorded. A failed land check goes to it, up to 3 failures on one approved head, when `check_log` shows the failure is unrelated to the task's diff; a conflict or a real check failure still needs `task_restart`. `check_log` reads a job's check log, the last 16 KB by default or a window set by `offset` and `limit` in bytes (at most 64 KB a read), inside `<check-log>` data delimiters; a failed check's event carries only the end of the log, so the foreman reads the whole before it judges a failure, and a job with no check log is an error. `task_restart` gives a task parked at `needs_foreman` a fresh attempt, with the foreman's note for its worker; with `stop_running` it also takes a task that is still running: a job no runner has picked up is replaced at once, while a running job is told to stop — it pushes its branch and ends `stalled` — and the fresh attempt queues when it does, its worktree started from that branch, the task running until then and the restart spent at the call. A second restart before the stop completes is refused, and cancelling or retiring the task drops it; `brigada history` shows the request as `task_stop_requested`. `continue_stopped` is the foreman's choice for a task parked by a time-capped or stalled run that pushed work: the fresh attempt starts from that run's pushed branch (a guard-refused run's salvage branch) instead of the base, weighed by the branch and size `task_failed` names in `status` and `history`; it is refused when the task was not parked by such a run or the run pushed no work, and cannot be combined with `stop_running`. The foreman uses it for a run on a wrong path whose work is worth keeping, a plain restart for a parked task, and a `plan_amend` note when a hint for the next job is enough. `task_retire` settles tasks that will not land — done work that landed elsewhere or is superseded, parked, failed, held at the land gate, never run — with a reason recorded verbatim ([section 7](#7-plans-checks-and-reviews)); `task_cancel` is the amendment's drop for a task that is not done. Every cancel, by `task_cancel` or a `plan_amend` cancel entry `{task, reason}`, is expected to carry a reason, recorded verbatim on the task's `task_cancelled_by_amend` event and shown in `brigada history`; a cancel without one still goes through, recorded as "no reason given". There is deliberately no tool that approves or rejects a plan, or that passes a gate: those decisions are yours ([section 7](#gates-and-rules)).

brigada enforces its own side whatever the foreman believes:

- the foreman's credential is limited to the one project, and cannot approve or reject plans or touch another project;
- plans over the approval limit wait for you;
- checks and reviews run whatever the foreman believes.

An attached chat is not charged to the foreman's wake budget ([section 4](#4-while-work-runs)); headless wakes are. If the foreman's account hits its limit, that is the flow of [section 8](#at-a-vendor-limit).

### Ask

**Ask** is a message. `brigada ask "fix the flaky auth test; the check is: go test ./auth/..."` leaves your words in the foreman's inbox and returns at once with one line that says what happened: the foreman was woken, or why the message waits (you are attached, a turn is already running so it waits for the next one, the project has no foreman, the foreman is limited). The daily wake budget does not hold back a message: a wake that carries it goes ahead. Use it for a request you do not need to discuss.

**From your own harness.** A plain Claude session can reach the foreman without you leaving it, through the coordinator bridge, `brigada mcp --coordinator`. Add it to your own MCP configuration at user scope, and only if you want it: it is opt-in, and it is not repository wiring. `brigada init` does not add it to a repository's `.mcp.json` or to your settings. For Claude Code:

```sh
claude mcp add --scope user --transport stdio brigada-coordinator -- brigada mcp --coordinator
```

or the same entry by hand in `~/.claude.json` under `mcpServers` (the `brigada` command must be on `PATH`):

```json
{
  "mcpServers": {
    "brigada-coordinator": {
      "type": "stdio",
      "command": "brigada",
      "args": ["mcp", "--coordinator"]
    }
  }
}
```

It bears the state directory's client token, so it reaches every project of that engine, and it carries no foreman credential: it cannot plan or edit, only ask, read and relay your plan decisions, which are yours. Its `ask_foreman` tool takes a `repo_url` (as `list_projects` shows it) and the `text`. Two replies to a parked task work through it as plain messages: `answer task N: <answer>` and `restart task N with this note: <note>`. The foreman receives your words as they are and acts on them with its own tools; the reply of `ask_foreman` is one line only: the foreman was woken (`waking up`), the message is queued for the next turn because one is running, or it waits, and why (an attached chat, no foreman, the foreman limited). The daily wake budget bounds the foreman's own headless wakes; it does not block a message you send, so a wake that carries your message goes ahead even when the budget is spent. It does not carry the foreman's report. Read that with `status` and `history` after the foreman's turn, which is when the answer or restart shows up in the timeline.

With `-` as the only argument, ask reads the message from standard input:

```sh
git diff main | brigada ask -
```

- `--repo <origin-url>` names the project. Without it, ask takes the project that the working directory's chosen remote names. Outside a repository, or in one with no remote, it takes the engine's only project; when the engine has several and none is named, it refuses, and `brigada project list` shows the URLs.
- A message you send is not charged against the foreman's daily wake budget ([section 4](#4-while-work-runs)): a wake that carries your message goes ahead even when that limit is spent.

## 3. Several repositories

A **project** is one repository URL (the canonical form of the selected remote). Each project has its own foreman session, plans, history and stats, all served by one engine and the same runners. A monorepo is one project.

To work across several, run `brigada init` in the parent folder, not in a repository:

```sh
cd ~/work          # holds api/, web/, infra/ …
brigada init
```

In a parent folder, init:

- lists the direct children only: hidden directories are skipped, symlinks are not followed, and repositories are not descended into;
- marks each child new, known (the engine already has the project), or skipped with the reason (not a repository, no remote, ambiguous URL, several remotes without `origin`, a duplicate of another child);
- lets you pick which new ones to register, by number, `all`, or blank for none; `--all` registers every new one without asking;
- gives each registered project a foreman: `--foreman harness/model` if given, otherwise the foreman of an existing project; with neither, init stops;
- writes nothing into the child repositories, and pushes nothing to their remotes: the push probe of a single-repository init does not run here, with or without `--yes`, because one confirmation cannot cover several remotes. Init prints a note saying so; run [`brigada doctor`](#starting) in a registered repository to probe one project at a time;
- unless `--no-wiring`, writes into the parent folder `.mcp.json` (the `brigada-coordinator` server, `brigada mcp --coordinator`) and `.claude/skills/brigada-coordinator/SKILL.md` (brigada-owned, marked), and prints the Codex command to run yourself:

  ```sh
  codex mcp add brigada-coordinator -- brigada mcp --coordinator
  ```

The flags that apply here are `--all`, `--foreman`, `--yes`, `--probe`, `--no-wiring`, `--state-dir` and `--config`. `--remote`, `--repo`, `--check`, `--tools`, `--agent`, `--signed-in` and `--accept-limited` describe one repository and are a usage error here.

Registering a project this way gives it a foreman but no runner agents: run `brigada init` inside each repository to wire it and get its runner.

### The coordinator session

Open your harness in the parent folder. The coordinator session has six tools over every project the engine knows, authorised by the client token, not as a foreman.
- `list_projects`: every project by repository URL, with its foreman, active plans and how many things need you;
- `ask_foreman`: send one project's foreman a message as you (`repo_url`, `text`);
- `status` and `history`: across every project, or one with `repo_url`; `status` shows each plan awaiting approval with its id, version and why it waits, its tasks in the plans list (which trims finished plans like `brigada status`, `all=true` for every one);
- `plan_approve` and `plan_reject`: your decision on a plan over the approval limit, naming the project, the plan id and the **plan version you were shown**. A plan amended since is refused, and the coordinator must read `status` and show you the plan again. `plan_approve` also takes `and_stop_asking`, which changes the rule that held the plan the way `brigada project set` would ([section 7](#gates-and-rules)). The coordinator is told to call them only after you said an explicit yes or no in the chat; "awaiting approval" is never a reason to approve.

The coordinator never plans and never edits a task graph: it has no `plan_create`, `plan_amend` or task tool. Each project's own foreman plans.

Out of scope: a plan whose tasks span repositories (a plan belongs to one project, and each task runs in that repository), and a foreman that knows another repository's work. For a change that touches two repositories, the coordinator sends each project its own request, and you carry the coordination, such as merging in order.

`brigada project list` prints one line per project.

## 4. While work runs

`brigada status` prints:

- the engine (pid, uptime) and the job counts by status;
- the jobs a runner holds right now, with the worker's last move;
- `runner restarting after N running jobs` while a restart waits out those jobs (`--now` on init or `agents add` cuts them instead);
- any agents cooling down;
- the plans with their tasks, and the foreman's latest report;
- how many messages wait for the foreman;
- each role’s instruction state, size and digest, its generation version and edited state when known, and imported skills with descriptions, digests and task usage counts;
- the **needs you** queue;
- a hint when your harnesses offer models no agent registers, and when a newer model version replaces a registered one (`brigada agents update` moves them; [section 8](#models-added-later)).

The foreman’s `status` tool with `instructions=true` also returns each effective role text in neutralized, role-specific data delimiters. The changed-since-import comparison is unknown until a client supplies a current file digest: on the status API a scoped request can pass `digest_foreman`, `digest_plan_review`, `digest_worker` or `digest_reviewer`. A role without a known generated baseline reports its edited state as unknown.

The plans list keeps every live plan — active or awaiting approval — and the three most recently finished ones (done or cancelled); older finished plans are one count line, `N older finished plans hidden; pass all=true`. `brigada status --all` lists them all. The foreman's `status` tool does the same by default; its `all` parameter is `--all`'s twin. The needs-you queue and the running jobs are never trimmed.

`brigada status --plan N` shows one plan alone: its title and state, its task counts by state, its blockers (tasks parked at needs_foreman or needs_user, held jobs, waiting retries, land gates), its land head (the commit its latest landed task landed as), its spend in tokens and dollars, its running jobs and its newest transitions — none of the global job totals, other plans, skills or instruction digests. `--json` prints the status as the API sends it, plan-scoped with `--plan`, instead of text; it works without `--plan` too. `--plan` cannot be combined with `--all` or `--line`. The foreman's `status` tool takes the same `plan` and `json` arguments.

`brigada status --line` prints one short line for a terminal status bar; it never starts the engine.

`brigada status --json --reports-since ID` adds `reports`: the whole foreman reports whose event id is above `ID`, oldest first, at most 20 per call (`0` reads from the first). Every report carries `event_id`, `job_id`, `project_id`, `created_at` and `text`; the `report` field, the latest report, carries `event_id` too, and its `text` is cut like the status block's. The fields a script reads are `plans` (each with `id`, `title`, `state` and `tasks`, each task with `id`, `title` and `state`), `needs_you` (each with `kind`, `id`, `state`, `title`, `reason` and, for a task, `plan_id`), `report` and `reports`. A script reads these instead of the text, whose shape is for people.

`brigada report` prints the newest foreman report whole, and `brigada report --job N` the report of foreman turn N, the job a status line or a `report` event names; `--json` prints it as one object with the fields above.

### Watching from a script or an agent

A coding agent acts only when you type or when a command it started in the background exits. `brigada wait` is that command: it blocks until something needs the operator, prints one JSON line and exits.

```sh
brigada ask "Split the deploy job (issue #12)."
brigada wait --plan 38
```

It never starts the engine and only reads, one status read every `--interval` (5s by default), so it is cheap to leave running in the background. `--plan ID` and `--task ID` narrow it to one plan or one task (a plan that does not exist yet is waited for); the engine going down, the runner stopping, foreman reports and the needs-you entries that are not a plan's or a task's (a limited foreman, a spent wake budget, a broken agent) are reported whatever the scope. `--for` takes `all` (the default) or a comma-separated list of `approval`, `plan`, `task`, `report`, `needs_you`, `runner` and `cooling`. `--timeout D` gives up after `D`.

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
- `events`: everything that changed in scope since the cursor, in this order: what stops all work, then decisions, then progress. Each has `event` and those of `plan`, `task`, `job`, `project`, `kind`, `state`, `from` (the state before), `title`, `reason`, `agent`, `until`, `head`, `truncated` and `command` (the command that shows more) that apply.
- `needs_you`: the whole needs-you queue now, entries already reported included, as `brigada status --json` lists it.
- `cursor`: opaque; empty only when the engine was down before wait read anything.

The events:

| Event | When | Fields |
|---|---|---|
| `runner_down` | No runner is running: queued work does not start. | `reason` |
| `plan_awaiting_approval` | A plan reached `pending_approval`. | `plan`, `state`, `from`, `title`, `command` |
| `plan_finished` | A plan reached `done`, `cancelled` or `failed`. | `plan`, `state`, `from`, `title`, `command` |
| `needs_you` | A new entry in the needs-you queue. | `kind`, `state`, `title`, `reason`; `plan` and `task`, `project` for a foreman, `agent` for an agent |
| `task_finished` | A task reached `done`, `failed`, `retired` or `cancelled`. | `task`, `plan`, `state`, `from`, `title` |
| `task_needs_help` | A task reached `needs_user` or `needs_foreman`. | `task`, `plan`, `state`, `from`, `title`, `command` |
| `report` | A foreman turn ended with a report. | `job`, `project`, `head` (its first 8 lines), `truncated`, `command` (`brigada report --job N`) |
| `cooling` | A queued job waits for a cooling agent. | `agent`, `until`, `job`, `task`, `plan`, `reason` |
| `engine_down` | The engine is not answering; exit 3. | `reason` |
| `timeout` | `--timeout` passed; exit 4. | none |

A plan or task whose own event is in `events` is not repeated as its `needs_you` event. `wait` changes nothing: approving, rejecting and answering stay `brigada plan approve`, `brigada land approve`, `brigada push approve` and `brigada ask`, yours to run.

The needs-you queue lists what only you can unblock. A plan parked by a review follows the same hold rule as a task: it appears and is notified when the foreman will not handle it, while a plan awaiting approval always remains yours. A task parked at `needs_foreman` that the foreman will handle is not in it: a live foreman turn carries its event, or an attached chat holds the project. It is listed, and notified, when the foreman will not handle it: no foreman is set up, it is limited, its wake budget is spent, its wakes stalled or an outage ended them, or a done turn left the task parked. The plan's task list shows the task as `needs_foreman` either way, and the foreman's own `status` lists every one:

| Entry | What it wants |
|---|---|
| `plan #N pending_approval: <why>` | Your decision: `brigada plan approve N` or `brigada plan reject N` ([section 7](#gates-and-rules)), or the coordinator's tools ([section 3](#3-several-repositories)); `--and-stop-asking` also changes the rule that held it. |
| `task #N done: held by rule <key>: <reason>` | Your decision on a landing held at the land gate. The line carries the command that releases the hold, `brigada land approve N`, and the one that also changes the rule, `brigada land approve --and-stop-asking N`; `brigada land reject N` cancels the landing ([section 5](#5-finishing-the-land-job)). |
| `task #N done: waits to push: <branch>@<sha>` | The push gate holds it; `brigada push approve` releases every waiting push of the project ([section 5](#5-finishing-the-land-job)). |
| `task #N needs_foreman: <reason>` | Judgment: the worker asked a question (including that a section its spec cites is missing from the checkout: the worker names the section and the base ref and commit it read, and the foreman fixes the base or the spec, or asks you, never telling it to continue without), the task spent its rounds or failed after tier escalation was exhausted, or a run stopped. The foreman is woken for these, and the entry appears only when it will not handle the task, so you can step in. |
| `task #N needs_foreman: task 12 (title), task 14 (title): <the environment failed the landing>` | The environment, not the work, is broken: a fetch that cannot reach the remote, credentials the remote refused, a landing setup that would not run. One line — and one wake — per cause, listing every task it holds; tasks failing on the same cause afterwards attach to it and are not woken separately. It clears when a later landing succeeds or the tasks are restarted or retried with `land_retry` ([section 5](#5-finishing-the-land-job)); a failure after that wakes again. |
| `task #N needs_foreman: the base <branch> is a superseded result of task M` | A dependency was reopened — its landing failed, it was restarted, and it finished again from a new branch this task was never built on ([section 5](#5-finishing-the-land-job)). The foreman restarts the task to rebuild it on the new base: the dependency's current result branch, or the land target when the dependency's work is already there (it landed, squashed or not) or was abandoned (cancelled or retired). The reason names that base. A landing asked for in the meantime is refused, never landed on the old round. |
| `task #N done: done but cannot land: <task> is cancelled\|failed` | A blocked plan ([section 7](#7-plans-checks-and-reviews)): the task is finished and approved, but a dependency it lands on died, so the plan stays open. The foreman re-points it off the dead dependency, or restarts it on a new base by a follow-up task when its branch was stacked on the dead one. |
| `foreman #N limited: <until>` | A choice: wait, switch the foreman, or let approved plans run without it ([section 8](#8-agents-quota-and-health)). |
| `foreman #N budget_spent: wake budget spent (20/20 today, resets <UTC time>); <n> events waiting` | Raise the day's wake budget with `brigada budget --wakes N`, or send `brigada ask`: a wake that carries your message is not charged. |
| `agent <harness>/<model> broken: <reason>` | A fix, then `brigada agents reset <harness>/<model>`; repeated failures also recover by themselves ([section 8](#8-agents-quota-and-health)). For an `auth` break on a harness that reads its credential from the environment (dsh: `DEEPSEEK_API_KEY`), the reason names the variable and when the runner started, so you can see a runner that started without it; a runner that has not reported its start says so instead of a time. |

The foreman reaches you through its report, not through a task state: `ask_user` records a question and parks nothing. An attached chat asks it there; a headless turn puts it in the report, and you answer with `brigada ask`. A task that needs judgment parks at `needs_foreman`, where the foreman handles it.

### The wake budget

The foreman is woken headless on events: a plan done, a plan blocked (a dead dependency under done work, [section 7](#7-plans-checks-and-reviews)), a task parked, a question, an environment-failed landing (once per cause, listing its tasks, [section 5](#5-finishing-the-land-job)). Those wakes are limited per project per UTC day, 20 by default, so a loop cannot spend your subscription unseen.

- `brigada budget` shows the budget, today's use, the reset time and how many events wait.
- `brigada budget --wakes N` (1 to 1000) sets the budget for the project, and at once wakes whatever the spent budget had parked.
- `--repo URL` names the project; without it, the engine's only project is used.
- A message you send with `brigada ask` goes ahead even when the budget is spent.
- The budget limits headless wakes only. While you are attached, the needs-you entry is not shown and the chat reads waiting events with its `events` tool.

The default for projects that have not set a budget comes from `foreman_wakes_per_day` in the config file ([section 13](#13-configuration-reference)).

When `notify` is `auto` (the default), the engine also raises a desktop notification for the same kinds of moments: a plan done, a plan waiting for approval, a task parked for you (one the foreman will not handle), the foreman's report, a limited foreman, a spent wake budget, a broken agent.

`notify.webhook` in the config file carries the same moments to one URL: every notification is also POSTed there as a small plain-JSON document — project, kind, the one-line text, the task and plan ids, the time — fit for ntfy, Slack or a Telegram bot relay, with no per-service adapters. The URL must be https (plain http is accepted only for localhost and other loopback addresses), and a redirect is never followed. For a failed check the text says only that the check failed, not what it printed. The URL may carry a token, so it lives in the config file alone, never in a project's files. Delivery is fire-and-forget: a short timeout bounds each attempt, one retry follows a failure, and a failing webhook is logged without the URL and never slows the engine.

### History, diffs and logs

`brigada history` prints the timeline in plain words, oldest first, the newest row last. The bare view is a table of the events `brigada top` shows, so the lease, cap and message entries stay out. A row has these columns, joined by two spaces and aligned: its local time as `MM-DD HH:MM`; its kind (`plan`, `task`, `review`, `agent` or `report`); its number (`#335`); what happened (`landed`, `done`, `approve`); and the plan's or task's title, which is never cut. A landing adds its short commit, seven characters, after the title; one whose `after_land` command failed ends with `after-land failed: --task N`, in red on a colour terminal. A report's number cell is its job, and a branch review, which has no task number, has the title `<branch> · job N`, so `brigada history --job N` opens its findings. Both `done` and `landed` rows of a task show. The bare view prints the last 50 rows; `--all` prints every row. The landing's target branch, its full commit, its exact push command and its `after_land` failure text are in `brigada history --task N` and `--raw`. `--plan N` narrows the timeline to one plan — its own events (`plan_created`, `plan_amended`, `plan_reviewed`, `plan_done`) and those of its tasks and jobs — and composes with `--task` and `--job`. `--task N` and `--job N` narrow the timeline to one task or one job and show every item, internal events and messages included, each with its subject, its kind in plain words and its text whole: a worker's result as its status and summary, a review's findings in full. A job's agent pick and cap hold are worded there too — `--job N` explains why the lease took its agent (the score, cost, tier, family placement and fallback, and the candidates dropped, each with its reason) and names the layer a queued job waited on. `--raw` prints the internal event names, UTC stamps and raw payloads instead, with the bare view's items and the `--task` and `--job` views alike. `--limit N` (1 to 500, default 100) is the page size, not a count of printed items: the command fetches every page, and the page size does not change what prints. `--all` changes nothing with `--task`, `--job` or `--raw`.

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
2. `ready`: queued for an agent. A task can also wait here because some cap on its path is full ([section 8](#8-agents-quota-and-health)); it starts when a slot frees.
3. `running`: a worker has the job. The runner's check also happens while the task is `running`; there is no separate `checking` state in the output.
4. `reviewing`: for `implement` tasks whose check passed, a reviewer of another family when available (`review.family=prefer`, the default; required with `review.family=require`) reads the change ([section 7](#7-plans-checks-and-reviews)). A review that asks for changes sends the task back to `running` for a fix round.
5. `done`. A done `implement` task carries its landing state beside its own, in `brigada status` and the foreman's views alike: `landed@<sha>` — the commit the task landed as, recorded by the land job or by a `Brigada-Task: <id>` trailer detected on the land target (the default branch when none is set) ([section 5](#5-finishing-the-land-job)) — or `not landed`, so an approved task that has not merged yet reads differently from one that has. A task of a class that never lands shows neither.

Off this path are `needs_foreman` (parked, see the queue above), `failed`, `cancelled`, and `retired` — a task set aside for good by `brigada task retire` or the foreman's `task_retire`, its branch left as it is and nothing of it ever landing ([section 7](#7-plans-checks-and-reviews)). `needs_user` stays in the schema as reserved: no path enters it.

Jobs have their own statuses, the ones in the `jobs:` line of status: `queued`, `leased`, `running`, `done`, `failed`, `cancelled`, `stalled`. A worker that makes no progress for ten minutes is killed and its job ends `stalled`; the task goes to the foreman. A worker that repeats itself also goes to the foreman, with a `task_loop` event naming the loop: the same check failure across consecutive fix rounds, or the same tool call 8 times in 10 minutes. Nothing is killed for a loop; the foreman decides.

### Cancelling and retiring

`brigada cancel <job-id>` stops one live job: a worker, a review, or a foreman turn. The runner learns of it on its next heartbeat.

It cancels that job only: not the task, not the plan, and it is not an approval of anything. To drop a whole plan that is waiting for approval, use `plan reject`. To drop tasks of a running plan, ask the foreman (it has `task_cancel`).

Job ids are not task ids. `status` shows a running job as `task #N …`; find its job id with `brigada history --task N`.

`brigada task restart [--note TEXT] [--continue-stopped] [--no-start] <task-id>` is the user's `task_restart`: a fresh attempt for a task parked at `needs_foreman`; with `--continue-stopped` it starts from the pushed branch of the time-capped or stalled run that parked the task instead of the base, and is refused for a task not parked by such a run.

`brigada task retire <task-id>... --reason TEXT [--no-start]` settles tasks that will not land: work that landed elsewhere or is superseded, a task parked past repair, one held at the land gate, failed, or never run. Their live jobs stop, their land holds drop, their branches are left exactly as they are, and nothing ever lands on any path afterwards — `brigada land approve` on a retired task refuses naming the retirement. The reason is recorded verbatim with each retirement and in the plan's done report, which names every retired task; the plan closes once nothing else holds it open, and it stays closed. A landed task cannot be retired, and neither can a cancelled or already retired one. A task with dependents blocks the retirement unless each is retired in the same call or is already cancelled or retired — every other state blocks, a failed dependent included, and the refusal names each with its state, so a whole dead stack retires in one call. The foreman has the same move as its `task_retire` tool; cancel stays the way to drop a task that is not done from a live plan.

## 5. Finishing: the land job

Landing is brigada's. When a task is `done` and approved (an `approve` verdict on its last review) and every dependency of class `implement` has landed, the engine queues a **land job** for it. A runner with git for your repo — no worker, no model — squashes the task's own diff onto the target branch as one commit, reruns the project's default check on the result, and then pushes by the push gate. The check is not run again when the result is the very tree it already passed on: the target has not moved since the task's base, the job that pushed the approved head ran the same check command after the same setup and it passed, and the task has no extra repositories. The landing record and `brigada history` then say the check was skipped on an identical tree and name the job whose check it reused. The commit message is built from the task's title, spec and the worker's summary, with the task's issue lines (`Closes #<n>` for each number in its `closes`, then `Refs #<n>` for each in its `refs`, set when the plan is made) and `Brigada-Task`, `Brigada-Branch` and `Co-Authored-By` trailers. When the worker's result block carries a `commit_message`, written in the repo's own commit style (the one its AGENTS.md asks for and its git log shows), its subject and body become the message instead; the trailers stay brigada's.

Landing is per task, not per plan: a stack lands in dependency order as its tasks finish, and the target moves with the plan. It happens in a clone under the runner's state directory, never in your working tree; the runner pushes the target with its own credentials, which never reach a worker ([section 8](#what-a-worker-can-and-cannot-push)). Where approved work lands is `land_target` ([section 6](#6-configuring-a-project)): the project's default branch, or a staging branch such as `brigada/landed`. A new task's work starts from there too: its worktree is built on the land target, and the land job's diff is taken against that base. A land target that does not exist on the remote yet is not an error: the worktree is built on the default branch until the first landing creates it.

Whether you land by hand or the land job does it, the engine learns the task landed: whenever the runner refreshes the project's land target (the default branch when none is set) — a headless foreman turn, or `brigada attach` — it scans the branch for `Brigada-Task: <id>` trailers and records each task it finds as landed with its commit, as long as the commit's `Brigada-Branch` trailer names the task's own branch and the head its work was approved at — an old commit that merely carries the same task id records nothing. So `brigada status` and the foreman show `landed` for a task you merged by hand, and a plan whose tasks all landed says so in its done report. A task parked for a land conflict or a rejected push, or whose push waits for approval, that you then landed by hand returns to `done` and leaves the needs-you queue.

### Gates and holds

The loop — plan, work, check, review, land, push — runs on its own; you stop it with gates and rules ([section 7](#gates-and-rules)). Two matter here:

- The **land gate** holds a landing before the squash. `gate_land: ask` holds every landing; a rule holds the one task that trips it — a tier among `approval_tiers`, a changed path matching `approval_protected_paths`, or a spent restart when `approval_restarted` is `true`. A held task stays `done`, and only its dependents' landings wait on it: work on the rest of the plan goes on. The needs-you entry names the rule and the commands that answer it, as `task #N done: held by rule approval_tiers, approval_protected_paths: heavy; touches infra/**; release: brigada land approve N; change the rule: brigada land approve --and-stop-asking N`, in `brigada status`; `brigada top` shows the entry's compact form, `! #N <reason> → <command>`, with the release command whole at the end of the line. A task that lands while held, by its trailer on the land target or by its land job, leaves the queue.
- The **push gate** (`gate_push`) decides what follows a successful landing:
  - `auto` (the default): the runner pushes the target at once.
  - `ask`: the landing is recorded as waiting, and the queue shows `task #N done: waits to push: <branch>@<sha>`. The commit waits on the remote under `refs/brigada/land/<target>`, a ref outside your branches that only ever moves forward, so it outlives the runner that made it. Waiting landings stack: the next landing is squashed onto the newest waiting one, so a dependent sits on top of its dependency. `brigada push approve` releases every waiting landing of the project at once: each gets its push, no new squash, on whichever runner takes it, and the stack reaches the target in order. If the target moved outside brigada while landings waited, their push is refused as a non-fast-forward and the task parks for the foreman. Switching `gate_push` from `ask` to `auto` pushes nothing that waits: a waiting landing still waits for `brigada push approve`, and one brigada re-makes because its waiting ref went stale (the target moved past it, or a restart forgot a landing beneath it) waits at `ask` again rather than pushing under `auto`.
  - `never`: brigada never pushes your branches. The landing's commit waits on the remote under `refs/brigada/land/<target>` — the same durable ref a waiting landing uses — and the queue shows `task #N done: push by hand: <command>`: fetch that ref and push it to the target, from your own repository, when you choose. The entry leaves the queue once the landing's `Brigada-Task` trailer shows on the target, which brigada reads as your push the next time it refreshes the target (a headless foreman turn, or `brigada attach`), or when the project is archived.

```sh
brigada land approve 45   # release one held landing: prints the land job it queued, or the live job already on the task
brigada land reject 45    # cancel it: the branch is left as it is, nothing recorded
brigada push approve      # release the push gate for every waiting landing
```

Only you can say these: the foreman has no tool to pass a gate.

When `land_target` is set off the default branch, a **sync** keeps it current: a job of its own, no task, that merges the default branch into the target as a true merge commit. It runs before a landing's squash and before a task leases the target as a base, and those leases wait while it is pending, so no task starts from or lands onto a stale target. The merge follows the push gate: `auto` pushes it; `ask` and `never` leave it waiting on `refs/brigada/land/<target>` with a needs-you line, and `brigada push approve` releases an `ask` merge. A conflict holds the gate with a needs-you line naming the files; merge the default branch into the target by hand and push, and the next attempt opens the gate. While landings wait at the push gate the sync merges nothing and queues behind them. `brigada status` shows `land target is <n> commits behind <default>` while the target lags.

### Batch landing

One land job lands a batch: every ready landing of the project's target, in dependency order (tasks with no order between them by task id), up to `land_batch_max` members, squashed as one stack and pushed once. The landings past the bound wait for the next batch. Each member is checked and settles by its own outcome: it lands, goes to its own conflict round on a squash conflict (below), parks with its own failed check, or is dropped to wait because a dependency in the batch parked or dropped, and it joins the next batch once that dependency lands. A member's reservation holds its landing like a live job, so `brigada land approve` on it reports the batch job and queues nothing, and the foreman's `land_retry` and `task_restart` are refused naming the batch job.

`land_ready` runs once for the batch, before anything lands. Exit 1 holds each member without an approval on its own needs-you line, and `brigada land approve <task>` releases that one landing into the next batch with the command skipped. At the push phase a hold on the push also holds the waiting landings beneath the held commit. A lost runner does not redo settled work: the next lease reads each member's recorded progress and the remote's `Brigada-Task` trailers, records what already landed, and retries the rest in order. `brigada status` does not show a member's position in its batch.

### Conflicts and failed checks

A landing lands the head the review approved: a branch that gained a commit after its approving review is refused, nothing squashed or pushed, and the task parks at `needs_foreman` naming both heads, for the foreman to restart it so the new head is checked and reviewed.

A landing never resolves a conflict and never picks a side. When the task's diff no longer applies onto the target, nothing is pushed: the task goes back to its author for a **conflict round**, a fix round and not a restart — a task gets 2 per attempt, counted apart from its fix and review rounds. Before the worker runs, the runner merges the head of the published ref the squash was attempted on — the land target, or the waiting ref under the `ask` and `never` push gates — into the task's branch in the worktree, leaving the conflicts in place; a merge that comes out clean is committed and published with no worker run at all. The worker resolves every path the merge left unmerged, keeping both sides' intent, and stages each file it resolves, and the runner commits and publishes the merge. The check runs, and the review judges the whole change against the merged head. A conflict once the rounds are spent parks the task at `needs_foreman` with the conflicting files, and the foreman restarts it with a note (rebase onto the target's new head, resolve); the check and the review run again, and the task lands on its next approval. When the check fails on the landed result, nothing is pushed either: the task parks at `needs_foreman` with the check log, and a failed check is the foreman's to read first: when `check_log` shows the failure is unrelated to the task's diff — a flake — the foreman calls `land_retry` instead, and the landing runs again on the current target with no restart spent, its approved work and every dependent kept. Nothing reruns a check on its own, and after 3 failures on one approved head `land_retry` refuses and the task needs a restart.

The squash applies the diff three-way and honours the target's committed `.gitattributes`, so a project can keep list-like files out of land conflicts with git's built-in union merge: a line `CHANGELOG.md merge=union` on the land target lets parallel tasks that each add a changelog entry all land, every entry kept. Union keeps both sides of any collision, edits to the same line and duplicate entries included, and may leave a stray blank line, so it suits changelogs and other lists, never code or prose; the check still runs on the result. The attribute must be committed: the land job works in its own clone, which reads no `.git/info/attributes` of yours. A custom merge driver also needs its `merge.<name>.driver` in the git config of every runner's host, which `union`, built into git, does not.

A push the target's movement rejects is not a failure at once: the landing retries from a fresh fetch and squash — the check rerun on every attempt — up to five attempts in all, with a short growing pause between them. A landing that keeps losing the race to other landings parks at `needs_foreman` with the rejection naming the attempts; a conflict on any attempt goes to its conflict round, and a failed check parks as above, with no further retry.

A dependency reopened under a running stack holds the stack: when a task that already started on its branch finishes again from a new one — its landing failed, it was restarted, and it completed from the new `-r<n>` branch — every started dependent that has not landed is parked with `task_base_stale` naming the superseded base and the new base (the new branch, or the land target when the dependency landed or was abandoned), one wake naming the rebuilt dependency and all of them; a dependent still running, or whose landing is already queued — a `land_ready` re-check or a not-ready retry included — is only named in that wake and is refused, and parked the same way, when its own landing comes. Nothing ever lands on the old round. The foreman restarts each held task, which spends one of its restarts and rebuilds it, with a base that follows how the dependency ended. When the dependency is done and landed, squashed or not, the dependent is built on the land target's tip: the target branch, or the waiting ref `refs/brigada/land/<target>` while that landing waits at the push gate or sits local. When the dependency was cancelled or retired, the dependent is built on the land target. When the dependency was restarted and finished again, or is in any other state, the dependent is built on the dependency's current result branch. The runner fetches a task base that is the waiting ref by name. A `continue` dependent starts fresh, as any restart does. A dependent that already landed keeps its landing, and one that had not started resolves to the new branch when it is released.

A restart of a task whose landing waited at the push gate — under `ask`, or for your hand push under `never` — forgets that landing, so `brigada push approve` never releases the old commit: once the reworked head is approved, the task lands its new head. The waiting landings stacked on the same ref carried the old commit beneath their own, so they are forgotten too and re-made, and the next landing of the target deletes the old `refs/brigada/land/<target>` before it stacks. The re-made landings wait at the push gate again for `brigada push approve`, or for your hand push under `never`, even if you switched `gate_push` to `auto` meanwhile.

### Environment failures

Not every failed landing is about the work. When the environment fails the landing — the fetch cannot reach the remote, the remote refuses the runner's credentials, the landing's setup will not run, the land job keeps losing its runner — the task parks like any failure, but the foreman is woken once per cause, not once per task: the first failure's wake and its needs-you line list every task the cause holds, and tasks failing on the same cause afterwards attach to that wake and are not woken separately. The cause clears when a later landing of the project succeeds, or when its tasks are restarted or landed by hand; a failure after that is a recurrence and wakes again. A conflict its conflict rounds did not resolve, failed checks, a branch that moved after its review and rejected pushes keep parking and waking per task; a conflict that starts a conflict round parks nothing. One remote refusal is about the commit, not the credentials: GitHub's "Block command line pushes that expose my email" setting rejects a landing push whose commit carries your private email (`GH007: Your push would publish a private email address`, shown verbatim in the needs-you line). The landing commit takes git's `user.email` — set it to your GitHub noreply address, or write an `includeIf` per remote as GitHub's own docs suggest — and have the landing retried.

### `after_land`

`after_land`, when set, is a repo-relative command the runner runs after a successful land: after the push, or after the landing when the push gate is `never`. Its failure is reported in the landing record, flagged on the landing's row in `brigada history`, and printed by `brigada history --task N`; it never undoes the landing.

### `land_ready`

`land_ready`, when set, is a repo-relative command path inside the repository — for example `scripts/land-ready.sh` — that a land job runs in its landing clone before anything lands, and the push phase runs again before it pushes: the gate the landing must pass. It runs under the environment of a check, bounded by the check timeout. Exit `0` lands; exit `1` holds the landing with the command's first output line as the reason — nothing squashed, pushed or recorded — the needs-you line reading `held by rule land_ready: <reason>`. A hold is not final: the engine re-checks it every 10 minutes, running the command again exactly as the landing ran it, and releases the hold itself when the command exits `0`, so a failed CI run that is rerun and goes green lands without anyone watching; `brigada land approve` releases it at once, re-queueing the landing without re-running the command. Any other exit, a command that could not start, or a timeout is `not ready` — nothing lands, and the landing is requeued on a growing backoff (5 s, then 15 s, 45 s and 2 minutes, capped there), so a gate that says "not yet" (a release in flight, a CI window closed) is asked again rather than parking the task. `brigada status` shows the task's landing target state as `ready`, `held by rule land_ready: <reason>`, or `waiting (retry at <time>, last exit <n>)`.

| Exit | Meaning | What happens |
|---|---|---|
| `0` | ready | The landing proceeds. |
| `1` | held | The landing holds on the first output line; the engine re-checks the hold every 10 minutes and releases it itself when the command exits `0`, or release it at once with `brigada land approve <task>` (the command is not run again for that landing). |
| `2`, any other code, a command that could not start, a timeout | not ready | Wait and retry: the landing is requeued on the backoff, with no failure and no restart spent. |

The repository ships `scripts/land-ready.sh`, a gate on CI for the remote `brigada/landed` head. A missing branch or a successful run for that head permits landing. An open PR that conflicts with its base holds the landing; unknown mergeability waits for GitHub to compute it. If no run for the head appears within 15 minutes of its commit's committer date, the gate holds with the head and PR state; before then it retries, including when only older runs exist. Set `BRIGADA_LAND_READY_GRACE_SECONDS` to override the grace period. A run for the head that completed without success holds with its URL on the first line; a queued or in-progress run, or a failed `gh` lookup, retries. A job that GitHub never gave a runner — it ended `cancelled` with no step run — has not answered yet: when every other job succeeded, the gate reruns the failed jobs (`gh run rerun --failed`) and retries, up to three attempts in all, the original included, counted from the run's own attempt number. When the third attempt still leaves a job without a runner, the gate holds with `<jobs> got no runner after 3 attempts` on the first line and the run URL on the next. A failed job, a skipped or timed-out job, or a cancelled job that ran a step holds as any other unsuccessful run. The gate writes, so `gh` needs write access to Actions; a rerun that `gh` refuses (another caller got there first, or missing permission) retries on the next check. A failed run is not final — GitHub reuses the run id for a rerun, and the engine's 10-minute re-check picks the rerun up, so a run that goes green releases the hold by itself. It is not enabled by default; enable it with:

```sh
brigada project set land_ready=scripts/land-ready.sh
```

### By hand: `brigada land`

`brigada land` is the hand-driven form of the same squash, sharing the code and the commit message with the job: for `gate_push = never`, for a branch you want on your own machine, and for landing a task by hand. It works in your own repository and stops before the push:

```sh
brigada land <task-id>... [--onto BRANCH] [--repo URL] [--landed ID]... [--no-check]
```

Land puts approved work into your own repository, on the checked-out branch: the project's default branch, or the one named with `--onto`. It never switches branches.

- Each task becomes one commit holding only its own diff against its own base, so a stacked task lands as just its work.
- Tasks go in dependency order. A dependency must be in the same call, already landed (found by its `Brigada-Task:` trailer), or named with `--landed`.
- Then the project's default check runs once on the result.
- Land prints `git push <remote> <branch>`, naming the remote it fetched from, and stops: it never pushes and never touches the remote's branches.

Land refuses, changing nothing:

- a dirty tree;
- a task that is not approved;
- a local branch behind its remote;
- a directory whose selected remote (`origin`, else the only remote) is not the task's project, unless `--repo` names it;
- a dependency that is not landed;
- a missing default check (unless `--no-check`).

Run it inside the repository; `--repo` says which URL the directory stands for when its selected remote is a mirror or fork. Land fetches from the remote matching that URL, else from `origin`, else from the only remote.

On a conflict, land stops, names the files and leaves the tree for you to resolve; commit with the printed `git commit -F` and rerun land for the rest. A check that fails leaves the commits in place and prints the `git reset --hard` that undoes them.

Land refuses a task whose branch head differs from the head its approving review saw. A verdict recorded without a head only warns that the head was not checked against what was reviewed; look at `brigada diff <task-id>` before you push.

## 6. Configuring a project

A project's settings come from three places:

- the built-in defaults;
- the committed file **`.brigada/project.yaml`**, which `brigada init` writes and `brigada project import` reads;
- **local settings** you set with `brigada project set`, kept in this engine's store.

`brigada project show [--repo URL]` prints every key with its effective value and where it comes from: `(default)`, `(set)` for a local setting, or `(imported <hash>)` for a value the last import set. `--repo` defaults to the chosen remote of the repository you are in.

`brigada remove` archives the project: plans, tasks, stats and history stay in the store, and `brigada history` still shows its history. The project disappears from `brigada project list` and `brigada status`. Run `brigada init` inside the repository to bring it back. See [section 1](#removing-brigada-from-a-repository) for removal's flags and the wiring it removes.

### `.brigada/project.yaml`, schema 1

The file is flat: `key: value` lines, no nesting except the `instructions` map of `role: path` lines, one document, at most 64 KiB. Lists are written as a `[a, b]` flow list or as `- item` lines. `schema` and `repo` are required; every other key is optional, and leaving one out keeps its default. An unknown key is an error that lists the valid keys.

| Key | Value | Default | Meaning |
|---|---|---|---|
| `schema` | `1` | required | The file format version. |
| `repo` | canonical URL, e.g. `github.com/org/app` | required | The repository this file belongs to, in its canonical form (`host[:port]/path`, or `file:<absolute path>` for a file remote). Import refuses a file that names another repository. |
| `default_check` | command | none | The check a task runs when its spec names none; the land job reruns it on the landed result — unless that result is the tree the task's own passing run of the same check and setup already checked — and the hand-driven `brigada land` on the squashed tree. A task whose check is another command waits for you at the plan gate ([Gates and rules](#gates-and-rules)). |
| `worker_tools` | `+`-separated Claude Code tool patterns, or `none` | unset | Deprecated alias of `permission=`: still read and warned about. Set, it stands in for a Claude agent's own `permission=` on this project's work and fix jobs; a review, and an agent of another harness, keep the agent's value. It is removed in the next major version, and a file that uses it stays schema 1 ([section 8](#permissions-per-agent)). |
| `approval_max_tasks` | integer | `0` | A plan with more tasks than this waits for you. `0`, the default, turns the count rule off, and so does a negative value; the other approval rules still apply. |
| `approval_budget` | a whole number of tokens, a `$` amount, or both joined with `+` | none | The plan budget, which stands in the task count's place: a plan whose recorded spend passes it holds its new jobs mid-run ([Gates and rules](#gates-and-rules)). |
| `approval_classes` | list of class names | `implement`, `review`, `answer` | A task of a class outside the list holds the plan. |
| `approval_protected_paths` | list of repo-relative globs | none | A task whose spec or check mentions a matching path holds the plan; at the land gate, a task whose recorded changed paths match holds the landing ([section 5](#5-finishing-the-land-job)). |
| `approval_tool_grants` | list of tool-grant patterns from the allowlist ([section 7](#7-plans-checks-and-reviews)) | none | The tool grants a task may carry without asking; a task granting a pattern outside the list holds the plan. A pattern outside the allowlist is refused. |
| `gate_plan` | `auto` or `ask` | `auto` | `ask` holds every plan at the plan gate, whatever the approval rules say. |
| `gate_land` | `auto` or `ask` | `auto` | `ask` holds every landing at the land gate; the land job runs only after you release it. |
| `gate_push` | `auto`, `ask` or `never` | `auto` | What follows a successful landing: `auto` pushes the target, `ask` waits for `brigada push approve`, `never` leaves the push to you and records the exact command. |
| `approval_tiers` | list of `light`, `standard`, `heavy` | none | Tiers whose tasks wait at the land gate. |
| `approval_restarted` | `true` or `false` | `false` | `true`: a task that spent a restart or a tier bump waits at the land gate. |
| `approval_retro` | `true` or `false` | `false` | `true`: a plan that holds a retro task waits at the plan gate (experimental; see Retro). |
| `land_target` | branch name | the project's default branch | Where approved work lands: the default branch, or a staging branch such as `brigada/landed`. A new task's work builds on it too ([section 5](#5-finishing-the-land-job)). |
| `after_land` | command | none | A repo-relative command the runner runs after a successful land; its failure is reported, never undone. |
| `land_ready` | command | none | A repo-relative command path the land job runs before landing and the push phase runs before its push: exit 0 lands, exit 1 holds and is re-checked every 10 minutes until the command exits 0 or `brigada land approve` releases it, anything else waits and retries. `scripts/land-ready.sh` is one for the staging branch's CI. |
| `land_batch_max` | integer from 1 to 20 | `5` | The most landings one land job lands as a stack with one push ([section 5](#5-finishing-the-land-job)). `1` lands one task per job. |
| `retro_min_tasks` | whole number | `0` (off) | The number of flagged tasks after the retro cursor at which a closing plan makes the foreman a retro offer (see Retro); `0` or a negative value is off. |
| `setup` | command | none | The environment step run before the worker and the check ([section 7](#7-plans-checks-and-reviews)). |
| `setup_cache_key_files` | list of repo-relative files | none (no cache) | Files whose contents key the setup cache. |
| `setup_timeout_minutes` | positive integer | `15` | How long `setup` may run. |
| `check_timeout_minutes` | positive integer | `10` | How long one check may run: the worker check, the land check, `land_ready` and `after_land`. |
| `extra_repos` | list of `"name repo ref"` strings | none | Other repositories checked out read-only beside every task ([section 7](#7-plans-checks-and-reviews)). |
| `foreman_rotate_tokens` | non-negative integer | `400000` | Input tokens on one foreman turn past which the next turn starts a fresh session; `0` never rotates ([section 11](#session-size-and-rotation)). |
| `plan_files` | `on` or `off` | `on` | `off` stops the plan-file mirror: no plan file is written or pushed ([The plan file](#the-plan-file)). |
| `plan_file_branch` | branch name | `brigada/plans` | The branch the plan files are pushed to; `main`, or the repository's default branch name, commits them to the default branch ([The plan file](#the-plan-file)). |
| `branch_retention_days` | whole number of days, `0` or more | `7` | How long a cancelled or retired task's branches are kept after it settled, before the engine's start-up sweep deletes them; `0` deletes them at once. A landed task's branches are deleted by its landing, not by this window. |
| `tracker` | `none`, `github` or `gitea` | unset (`auto`): `gh` reads a repository on github.com | The forge `issue_read` reads. `gitea` needs `tracker_url`; `none` reads nothing. The shared file carries the kind and the URL, never a token. |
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
| `foreman_wakes_per_day` | `20`, or the config file's value | The daily wake budget, 1 to 1000 ([section 4](#4-while-work-runs); also `brigada budget --wakes N`). |
| `instructions` | none | A local override of the worker instruction text (the old name, still working). |
| `instructions.<role>` | none | A local override of one role's instruction text, for `foreman`, `plan_review`, `worker` or `reviewer` (see [Project instructions](#project-instructions)). Not a key of the committed file, where `instructions:` is a map of role files. |
| `plan_review` | `true` | The plan review before a plan's (or an active plan's amendment's) tasks queue: a `plan_review` job, an agent of a family other than the foreman's when available (`review.family=prefer`, the default; required with `review.family=require`), whose verdict starts the plan or sends findings back to the foreman ([section 7](#gates-and-rules)). |
| `plan_review.tier` | `standard` | The plan reviewer's tier: `light`, `standard` or `heavy`. |
| `plan_review.effort` | `medium` | The plan reviewer's effort: `low`, `medium`, `high` or `max`. |

```sh
brigada project set [--repo URL] key=value ...
brigada project show [--repo URL]
```

- `project set` accepts every key in the two tables above except `schema`, `repo`, `instructions_file`, `instructions_base` and `skills_dir`; the file’s `instructions` map uses the role overrides below, so a local value can also override an imported one.
- Flags go before the `key=value` pairs.
- On the command line, list values are joined with `+`: `approval_classes=implement+review`, `approval_protected_paths=infra/**+db/*.sql`, `approval_tool_grants=Bash(git merge --no-commit:*)+Bash(git add:*)`, `approval_tiers=light+heavy`.
- An empty value (`approval_max_tasks=`) puts the key back to its default.
- An unknown key, or a value the key does not take, is refused with a usage error that names the valid keys, and nothing is stored.
- `project set instructions.<role>=text`, `=@file` or `=@-` (standard input) sets one role's local override; the roles are `foreman`, `plan_review`, `worker` and `reviewer`, at most 8192 bytes each. An empty value is the empty-by-choice state, not a return to the default. The file is read by the command, never by the engine.
- `project set` creates the project if the repository has none yet, and prints the same listing as `show`.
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

`brigada init` writes the four role files (`.brigada/instructions/foreman.md`, `plan_review.md`, `worker.md`, `reviewer.md`) and the nine default skills (`.brigada/skills/<name>/SKILL.md`) in one pass, and adds the `instructions:` map and `skills_dir:` to `.brigada/project.yaml`. A file that already has the map keeps the keys it has: a role left out stays not configured, the plan says so and names `brigada init --take-default <role>` as the way back. A file still on the old `instructions_file` keeps it as the worker's key and gains the other three roles in the map. Each generated file carries a marked header, an HTML comment naming the version of the brigada binary that wrote it (`brigada version`, which is `0.0.0-dev+<rev>` for an untagged build) and the digest of the generated text: `<!-- brigada: version=1.0.0 digest=… -->` as the first line of a role file, and right after the closing `---` of a skill's frontmatter. Import ignores the header; every digest is over the file without it. On a rerun, init rewrites a file that is still exactly what it generated, leaves one you edited (the plan says `edited since version X, new default differs` and names `brigada instructions diff <name>` and `brigada init --take-default <name>`), and recreates one you deleted whose key the map still names. A file counts as edited when anything but the header changed, frontmatter included.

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
- **The retro plan.** The foreman answers with a one-task plan whose task has `retro` set, declines the offer with its `retro_decline` tool and a reason, or does nothing. A declined offer's tasks are never offered again, and `status` no longer shows it. The task takes a spec and nothing else: no check, deps, skills, extra repositories or tool grants. The engine composes the evidence from the record and gives it to the worker and the reviewer; they get no role text or skill as instructions, since those are what the retro changes. For each role it may edit that is on `instructions_base: default`, the prompts also carry brigada's shipped default for the role, after the evidence in a `<retro-base>` section, as read-only reference, so a rule the retro writes neither repeats nor contradicts it. The task is an ordinary `implement` task: it is checked, reviewed, held by the gates and landed like any other. A worker that finds nothing to change ends with no diff, and the task is retired.
- **Your say first.** With `approval_retro: true`, each retro plan waits for `brigada plan approve`; `brigada plan reject` cancels it, and the offered tasks stay passed, as with a decline ([Gates and rules](#gates-and-rules)).
- **The scope.** A retro may change only the role files named in the project's `instructions` map (less a role under a local override) and the `SKILL.md` files under `skills_dir`, a new skill included. The runner fails the check on any other path before the project's check runs, and the land job refuses a commit that changes one: the task parks for the foreman. `.brigada/project.yaml` is never in scope, and neither is the shipped default: on `instructions_base: default` a role file holds your rules alone, the retro edits those rules, and the base keeps coming from the binary. Only a runner that advertises `retro` takes a retro's jobs; with none registered they wait, and `status` says `retro waiting: no runner advertises retro`. To read every retro before it lands, list the role files and `skills_dir` in `approval_protected_paths`, or set `gate_land: ask`.
- **Outside findings.** A problem whose cause no listed file can fix is not written into a rule: the retro's result names it in `outside`, at most five entries, each saying what it is `about` (`brigada`: its shipped defaults, contracts, engine or runner; `project`: what a retro may not touch, such as `.brigada/project.yaml`, the check or the repository's tooling; `agent`: an agent CLI or its model), which offered `tasks` show it (at least one) and a `text` of at most 512 bytes. The engine drops an entry with another `about` or naming no offered task, drops every entry past the fifth, and cuts a longer text. The reviewer judges them with the diff. They are recorded when the retro lands or ends with no change, and the latter are marked `not reviewed`, since no reviewer read them. The foreman reports them to you and plans work only for what your repository can fix. brigada files nothing and sends nothing upstream: a finding leaves your machine only if you send it.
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

`brigada instructions diff <role>` prints one three-way diff (diff3 style) of your file, the default it was generated from and the new default, so your edits and the default's change read together. It finds the generated default by the header's version, checked against the header's digest, else by the digest alone in any shipped version. If neither finds it, it explains why and shows a two-way diff. `brigada init --take-default <role>` replaces that file with the current default; import afterward to apply it. Both commands also accept a shipped skill name, and `brigada-operator`, the operator's own skill ([The operator flow](#the-operator-flow)).

### Skills

Skills supply task-specific procedures alongside the role instructions. Init supplies `bugfix`, `cli-flag`, `config-setting`, `dependency`, `docs-change`, `early-verification`, `refactor`, `schema-migration` and `surface-parity`. Write your own at `.brigada/skills/<name>/SKILL.md`, or under the configured `skills_dir`; import reads `.brigada/skills` when the file names no `skills_dir` and that directory exists:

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

### The foreman, effort and tools on agents

The foreman's model and effort are chosen in `brigada init`, or with `brigada project foreman [--repo URL] [--harness H --model M [--effort E]]` ([section 11](#11-the-foremans-harness)). The foreman chooses each task's effort separately. An agent's `effort` and `permission` are set on the runner's `--agent` ([section 8](#8-agents-quota-and-health)), with `permission.<harness>/<model>` in the config file as the per-model default for the permission ([section 13](#13-configuration-reference)).

## 7. Plans, checks and reviews

You ask; the foreman turns the ask into a **plan**: a set of tasks, each with a spec for the worker, a check command, a class (`implement` by default, also `review` and `answer`), and a list of the tasks it depends on.

- A task with no dependencies is queued at once.
- A task with dependencies waits (`pending`) until all of them are done. If one of them fails or is cancelled, the dependents keep waiting until the foreman re-points them to another task or drops the dependency. Cancelling a task that still has dependents is refused unless the same amendment covers each: a pending dependent cancelled or re-pointed off it in the same call, while anything with a job or a result built on the cancelled task's branch — ready, running, reviewing, parked, done — blocks, the refusal naming every such dependent with its state.
- A dependency may instead name, by id, a landed task of another plan of the project — one whose work is already on the land target, done and pushed there. It counts as done from the start; nothing waits on it. One that landed on another branch, or has not landed, is refused, and so is one belonging to another project.
- The foreman can amend a live plan: add tasks, cancel tasks, re-point dependencies, change a waiting or parked task's tier and effort, replace or append to a pending task's spec (`respec`), or leave a task a note for its next job (`note`). It can also retire tasks that will not land with `task_retire`, recording a reason — the same settle as your `brigada task retire` ([section 4](#4-while-work-runs)); a task with dependents blocks unless each goes in the same call or is already cancelled or retired, a failed dependent included.
- A plan is `done` when no live work is left. That is not the same as everything succeeding: the plan's done report names the tasks that failed, that were cancelled without your approval, that never ran, and that were retired with each retirement's reason, the skips your approval did cover as `cancelled`, what landed, what waits at a gate, and the landings you rejected ([section 5](#5-finishing-the-land-job)). A landing still to come is live work too: a done, approved task whose landing has not happened and not been declined — no landing record yet, most often its dependency has not landed, or the task is held at the land gate — keeps the plan `active` until its landing has an outcome, so the plan never closes over a landing that can still fail; a failed landing parks the task at `needs_foreman` under a plan that is still open, where the foreman can cancel or restart it. Done, approved tasks that can never land, because a dependency under them was cancelled or failed — the shape a dependency restarted after a land conflict and then failed leaves — keep the plan `active` past its last work the same way. Such a **blocked** plan stays open with one needs-you line per stranded task; the foreman frees each by re-pointing it off the dead dependency (`plan_amend` retarget, which makes it land without running again), or — when the task's branch was stacked on the dead one, which the refusal names — by restarting it on a new base with a follow-up task. A plan the earlier behavior closed over such work is reopened once at engine start-up, so the parked tasks and their dependents run and the plan closes again through the same paths. A dependency reopened the other way — its landing failed, it was restarted, and it finished again from a new branch while its dependents had already started — leaves nothing stranded but holds the stack instead: each started dependent that has not landed parks on its stale base for a `task_restart` that rebuilds it on the dependency's current branch, or on the land target when the dependency landed or was abandoned ([section 5](#5-finishing-the-land-job)), so the plan stays open until the chain is rebuilt and lands.

Each task also has these fields, set by the foreman in `plan_create` or `plan_amend`:

| Field | Values | Default | Meaning |
|---|---|---|---|
| `tier` | `light`, `standard`, `heavy` | `standard` | How heavy a model the task needs; the dispatcher selects an agent of that tier, with fallback when needed ([section 8](#tiers)). |
| `effort` | `low`, `medium`, `high`, `max` | the agent's effort, else `medium` | How hard the model should think on this task, mapped to the chosen harness ([section 8](#effort)). |
| `review_tier` | `light`, `standard`, `heavy` | the config's `review.tier`: one tier below the task's | The tier of the model that reviews this task, taken as given, not as a step from the task's tier ([Reviews](#reviews)). |
| `review_effort` | `low`, `medium`, `high`, `max` | the config's `review.effort`, `medium` | How hard the reviewer should think, whatever effort the task itself runs at ([Reviews](#reviews)). |
| `caps` | an object with any of `fix_rounds`, `review_rounds`, `restart`, each an integer from 0 to 10 | the engine's defaults, per key | This task's own round budgets ([Rounds](#rounds)). An absent key keeps the default; an unknown key or a value out of range refuses the whole call. |
| `skills` | a list of the project's imported skills' names, in order | none | Which imported skills the task's worker and reviewer prompts carry; `status` lists the project's skills with their descriptions. The texts are copied onto the task when it is created, so a later import changes nothing for it; an unknown or repeated name refuses the whole call. |
| `tool_grants` | a list of Claude Code permission patterns, each one of `Bash(git merge --no-commit:*)`, `Bash(git checkout:*)`, `Bash(git restore:*)`, `Bash(git cherry-pick -n:*)`, `Bash(git add:*)` | none | Which extra tool patterns the task's worker is granted; `status` and `history` show them, and the plan file mirrors them. A pattern outside the list refuses the whole call. The older spellings `Bash(git merge:*)` and `Bash(git cherry-pick:*)` are accepted and stored as their narrow forms. The worker leaves committing to the runner: on a task with grants, the runner fails a job whose worker committed (a merge that fast-forwards included, so merge with `--no-commit --no-ff`) or left the task branch, with the error kind `branch_guard`, and the task waits for the foreman. `brigada task submit` takes it as a repeatable `--tool-grant PATTERN`. |
| `closes` | a list of up to 10 positive issue numbers of the project's tracker | none | The issues the task's work finishes: the land job and `brigada land` write a `Closes #n` line for each into the commit message, from the task record. No number may also be in `refs`, and the two lists hold at most 10 numbers together; a retro task takes neither. |
| `refs` | a list of positive issue numbers | none | The issues the task does part of: a `Refs #n` line for each in the commit message. The same rules as `closes`. |
| `continue` | the name of one of the task's `deps` | none | Which dependency's worker starts this task: when that dep is done, this task's first work job resumes the dep author's session on its own agent, so it starts with the files it already read instead of paying the cold start a new session pays. The continued dep is the task's base: `base` defaults to it, and a `base` naming another dep refuses the whole call, as a `continue` that is not one of the task's deps does. When the session or its agent is not available — the session id is unknown, the agent is gone, broken, capped at 0, cooling, or outside the task's tier — the task starts fresh as usual, and a `task_restart` of it always starts fresh. `brigada status` shows `continues <dep>` beside the task. |

Only `tool_grants` triggers approval: a task granting a pattern outside the project's `approval_tool_grants` holds at the plan gate ([Gates and rules](#gates-and-rules)), and the plan review's input shows each task's grants beside its tier, effort and skills; the other fields never hold a plan. The plan shown for approval includes tier and effort, and `brigada status` shows them beside tasks: `heavy @high`, for example. A task with non-default caps also shows them there, as `(restarts 4)` or `(fix 3, review 1, restarts 4)`. A task's own review tier and review effort show as `review:heavy` and `review@high`; the config defaults are left unsaid. An unchanged standard tier is omitted; `standard->heavy` shows an automatic bump from the foreman's tier to the effective tier, and `@low->medium` an automatic effort step (`@default->high` when the task set no effort).

The foreman can use `plan_amend`'s `retier` list, for example `[{"task":"build","tier":"light","effort":"low"}]`, to change a `pending`, `ready` or `needs_foreman` task; the entry may carry `review_tier` and `review_effort` too, which change only how the task is reviewed. Omitted fields keep their values; changing the tier resets both the foreman's tier and the effective tier, and resets the effective effort to the task's effort; changing the effort sets the effective effort too. A task at `needs_foreman` still needs `task_restart` to run again. A `retier` entry may also carry `caps`, for example `[{"task":"build","caps":{"restart":4}}]`: it merges key by key into the task's caps, which is how the foreman gives a parked task more restarts before `task_restart`. A `retier` entry — and a `respec` entry the same way — may also carry `skills`, replacing the recorded skills of a task that has not started: omit the field to keep them, `[]` to clear them. The entry re-resolves the task's role texts and skills, copying the current ones; a task that has started keeps what it was first given.

### Gates and rules

The loop — plan, work, check, review, land, push — is brigada's; you stop it with gates and rules, all keys of `.brigada/project.yaml` ([section 6](#6-configuring-a-project)). The engine enforces every stop; the foreman has no tool to pass one. A gate set to `ask` holds in the needs-you queue, and a rule turns `auto` into `ask` for the one plan or task that trips it, naming the rule.

**The plan review** (local setting `plan_review`, on by default) runs before the plan gate: a new plan — everything but one task of the `review` class — and each amendment of an active plan that adds tasks or edits a pending task's spec is first reviewed by an agent of a family other than the foreman's when available (`review.family=prefer`, the default; required with `review.family=require`, where the review is skipped with the reason ending `, review.family=require` if none serves) (`plan_review.tier`, default `standard`; `plan_review.effort`, default `medium`). The plan waits in `reviewing` (`brigada status` shows `#12 reviewing (round 1) <title>` under `plans:`), no work queued; the reviewer's `approve` verdict then runs the plan gate's rules below, and a `changes` verdict parks the plan at `needs_foreman` and sends the findings to the foreman as a `plan_reviewed` event — whole, up to 16 KB, so a long verdict stays readable, while the status's short lines cut and point at `brigada history --job <N>`. The foreman answers by amending the plan (allowed from the parked state, the added and edited tasks going to round 2) or with `plan_accept`, which accepts the plan as reviewed with a recorded reason and lets it proceed through the same rules — at most two rounds, the second `changes` verdict proceeding through the same rules with the findings recorded. A reviewer that runs and gives no verdict is retried on another reviewer, the failed reviewers excluded for the round's attempt, up to three distinct agents in all; when the bound is reached or no other reviewer can take it, the plan stays `reviewing` and the foreman is told why, and answers by amending the plan: added or edited tasks start another round, an amendment that only cancels or retiers lets the plan proceed. A plan with no reviewer to be had, or whose review never runs, proceeds through the rules with the reason recorded. An amendment of a plan still awaiting your yes is not reviewed: the plan gate's rules judge the amended plan whole, and your yes covers it. The user rules always have the last word: review first, rules after.

**What you see while a plan reviews.** `brigada status` lists the plan as `#12 reviewing (round 1)` with its title until the review concludes. A new plan has no work queued while it reviews. An amendment of an active plan turns that plan `reviewing` while its earlier tasks keep running; only the added and edited tasks wait. The history carries `plan_review_queued` when a round (or its retries on other reviewers) is asked, and `plan_reviewed` when a round ends, with its status and reason. A `changes` verdict with a round left parks the plan at `needs_foreman` — `#12 needs_foreman (round 1)` in the plans list, with its findings as the needs-you entry's reason when the foreman does not hold it — where it waits for the foreman's `plan_amend` or `plan_accept` and nothing retries on its own; the findings show in `brigada status` and in the foreman's inbox, cut to a line with a pointer to the history that holds them whole. A plan whose review gave no verdict on its retries stays `reviewing` with the reason, and the foreman's amendment answers it. A plan with no reviewer to be had proceeds at once, the reason in its history. Plans that are one `review`-class task (`brigada review --branch`) are not reviewed.

**Turning it off.** `plan_review` is a local setting, on by default: `brigada project set plan_review=false` sends new plans and amendments straight to the plan gate's rules. Set it back to `true` to review again. `plan_review.tier` and `plan_review.effort` set the reviewer; the settings table in [section 13](#13-configuration-reference) lists all three.

**The plan gate.** A plan starts on its own unless it trips one of the per-task rules, or `gate_plan: ask` holds every plan:

- more tasks than `approval_max_tasks`, when you set one (default `0`: the count rule is off);
- a task class outside `approval_classes` (default `implement`, `review`, `answer`);
- a task whose spec or check mentions a path that matches one of `approval_protected_paths` (default none);
- a task naming an extra repository outside the project's default `extra_repos` ([section 7](#7-plans-checks-and-reviews));
- a retro task, when `approval_retro` is `true` (default `false`): the needs-you entry reads `held by rule approval_retro: a retro of N offered tasks`. A plan review that is on runs first, as before every rule. Rejecting the plan cancels the retro, and its offered tasks are not offered again;
- a task with a `tool_grants` pattern outside `approval_tool_grants` (default none, so every grant asks; the rule `tool_grants`): a grant lets the worker run commands its agent's scope otherwise refuses, so its first use is yours to see, the reason for it being the spec's own text;
- a task whose check is not the project's `default_check` (the rule `check_command`): the runner runs a check as itself, in your account and without your forge and cloud credentials, so a command you did not set waits for your yes. A task that names no check takes the default, so it never trips the rule; with no default, only a task that names a check does. Tasks have no setup of their own — they record the project's — so a setup never differs.

A held plan waits in `pending_approval`, and nothing is queued. The needs-you entry gives the reasons, for example `7 tasks, over the limit of 5`, `gate_plan is ask` or `check_command: check "make release" differs from default_check "go test ./..."`, with how to release or change it. An amendment of an already-active plan is judged by what it adds: each added task is checked on its own against the per-task rules — its class, the protected paths its spec or check mentions, its extra repositories, its check against `default_check`, its tool grants against `approval_tool_grants` — and one that trips a rule is held alone, parked with a needs-you line naming the rule, while the plan stays active and the rest runs on. The task count now reaches an amendment too: an amendment that grows an active plan past `approval_max_tasks` holds the tasks it adds at the plan gate with the max_tasks reason naming the post-amendment total, the plan staying active while its other work runs on; `gate_plan` still never holds an amendment of a running plan, and cancelling, re-pointing or retiering never holds. A `respec` edit is judged on the text it adds, the task's check and the tool grants it sets, with the same per-task hold. You decide:

```sh
brigada plan approve 7    # queues the tasks; prints each task's job
brigada plan reject 7     # cancels the plan's tasks
```

The coordinator's `plan_approve` and `plan_reject` ([section 3](#3-several-repositories)) name the plan version you were shown, and act on your explicit yes or no in the chat.

On a running plan, `brigada plan approve` releases the tasks a rule holds alone, from an amendment or from the plan budget: they queue as their dependencies allow, and `--and-stop-asking` changes only the rules those tasks tripped. The foreman cannot release them: its `task_restart` and `answer` refuse a held task. `brigada plan reject` works only on a plan that waits whole; to drop a held task, ask the foreman to cancel it.

**Stop asking.** Add `--and-stop-asking` to an approval — `brigada plan approve --and-stop-asking 7`, `brigada land approve --and-stop-asking <task>`; the coordinator's `plan_approve` takes `and_stop_asking: true` — and the approval also changes the rule that held the plan or the landing, through the same code path as `brigada project set` and recorded in the history, so the same question is not asked twice. Every hold reason maps to exactly one setting: a class joins `approval_classes`, a protected path leaves `approval_protected_paths`, an extra repository joins the project's `extra_repos`, each tool grant joins `approval_tool_grants`, the task count raises `approval_max_tasks`, a tier leaves `approval_tiers`, a spent restart sets `approval_restarted` to `false`, a retro plan sets `approval_retro` to `false`, and a gate held at `ask` returns to `auto`. The check rule is the exception: the option leaves `default_check` alone, since moving it to one task's command would change every task's check. Each rule moves just far enough that the hold it answers no longer trips: a count rises to the plan's own task count, nothing wider. Without the option the approval only releases the hold, as it always has.

**The plan budget** (`approval_budget`, none by default) is the cost rule that stands in the task count's place: a whole number of tokens, a `$` amount, or both joined with `+`, for example `2000000+$5`. A plan's spend is the usage the engine records per job — input plus output tokens, and dollars when the CLI reported them — summed over the plan's jobs, unknown counters left out. When the spend passes the budget, the engine holds the plan's new jobs: every task that would newly start, a freed dependent or an amendment's addition alike, parks at the plan gate with a needs-you line naming the rule and the spend, and no job is queued; work already running goes on, with its fix rounds, reviews and landings. Only the claude CLI reports dollars; codex, opencode, kimi and dsh report tokens, so on a subscription harness without a price the budget counts tokens and a `$` side never trips. Raise the budget (`brigada project set approval_budget=...`) and run `brigada plan approve <plan>` to release the held tasks; one still over the budget is held again, and the approval prints it as `task #N held again: …`. The foreman cannot release a budget hold.

**The land gate** holds an approved task before it is squashed onto the target: `gate_land: ask`, a tier among `approval_tiers`, a changed path matching `approval_protected_paths`, or a spent restart when `approval_restarted` is `true`. You release one held landing with `brigada land approve <task>` or cancel it with `brigada land reject <task>`; `--and-stop-asking` also changes the rules that held it, as above.

**The push gate** (`gate_push`, `auto` by default) decides what follows a successful landing: `auto` pushes the target, `ask` holds the push until `brigada push approve` releases every waiting landing of the project, and `never` leaves the push to you. Both gates, their needs-you entries and `after_land` are described in [section 5](#5-finishing-the-land-job). A held task blocks nothing but its dependents' landings: work on the rest of the plan goes on.

Only you can decide: no foreman tool approves a plan or passes a gate.

### The plan file

Every change to a plan is mirrored to `.brigada/plans/<plan-id>.yaml` and pushed to the `brigada/plans` branch of your remote, not to your default branch; `plan_file_branch` names another branch, or the default branch (`main` or its own name). The file holds the graph (deps, base, and a `continue` where one is set), each task's skill names in the order recorded (a `skills` list, written only for a task that has skills; names only, never texts), the task states, the branches, the open questions and the foreman's task tier and effort, but no transcripts; the setting `plan_files: off` stops the mirror, and then nothing is written or pushed. It carries the foreman's tier rather than the effective tier raised by escalation; a standard tier and an unset effort are omitted.

The store is the authority, and the file is a copy that may lag: a push that fails is retried on the next change. The file exists so that `brigada recover` can rebuild plans after a lost store ([section 10](#10-backups-and-recovery)), and so you can see a plan from another machine.

### Checks

A task's spec names a check command. After the worker reports done, the runner runs the check in the task's worktree. The exit code and the tail of the output are the result; the worker's own claim that tests pass is not used. A check that runs longer than the project's `check_timeout_minutes` (default 10) is killed and counts as failed; its output opens with `timed out after <n>m`, naming the bound. The same bound applies to the land check, `land_ready` and `after_land`. A task may carry no check at all, and then nothing is run.

If the check of an `implement` task fails and fix rounds are left, the worker gets the check's output and fixes on its own session. A failed check on a task of any other class gets no fix round: the task parks at `needs_foreman`.

### An environment for checks and reviews

A worktree is a fresh clone, with no `node_modules` or virtualenv. Set a `setup` command in `.brigada/project.yaml` (or with `brigada project set`), and the runner runs it in the worktree before the worker starts and again before the check. It runs as the runner itself, not under the worker's tool scope, with your environment less credentials such as `GH_TOKEN`, `SSH_AUTH_SOCK` and the cloud providers' keys, and without brigada's own variables; checks and the project's `after_land` command run the same way. A review job gets the same environment before the reviewer starts.

The keys are flat in schema 1:

- `setup`: the command;
- `setup_cache_key_files`: repo-relative files such as `package-lock.json` or `go.sum`;
- `setup_timeout_minutes`: default 15.

`check_timeout_minutes` (default 10) bounds the worker check, the land check, `land_ready` and `after_land`; it is separate from the setup bound.

**The cache.** The runner sets `BRIGADA_CACHE_DIR` for the command to fill with downloads (`npm ci --cache "$BRIGADA_CACHE_DIR"`).

- The cache is keyed by the contents of the named files, the command, and the runner's OS and architecture. With no key files there is no cache.
- It lives under the runner's state directory, per repository, never shared across repositories or runners.
- Each job works on its own copy. Only the run before the worker of a work job may store it, never a fix or review job, whose worktree already holds a worker's branch; so a worker cannot spoil the next job's cache.
- Entries unused for 30 days, or beyond the three most recent of a repository, are removed.

**Rules for the command.** It must be idempotent: it runs again before the check, whatever the worker did. A setup that exits non-zero or times out is an infrastructure failure, not a failed check: the task is retried up to twice, spending none of its restarts, then parks at `needs_foreman`, and the setup log is an artifact of the job (`setup_log_id`). Setup output is data, never instructions.

### Another repository to read

A task may need to read a second repository: a shared schema, a generated client's source.

**Naming it.** Give the task `extra_repos` in `plan_create` or `plan_amend`, as `[{name, repo, ref}]`:

- `name` is `[a-z][a-z0-9_-]*`;
- `ref` is a branch, tag or commit, and defaults to the repository's default branch; only a full commit SHA is reproducible.

Or set a default for every task in `.brigada/project.yaml` or with `brigada project set`, one string per entry: `extra_repos="schema git@example.com:org/schema.git v2.3.0"`. Several entries are a YAML list, or joined by `+` on the command line. A task that omits the field inherits the default; a list, even `[]`, replaces it.

**What the runner does.** It clones each repository with its own git credentials beside the task's worktree, with no remote and read-only files. It sets `BRIGADA_REPO_<NAME>` (the name uppercased, `-` as `_`) to the checkout's absolute path for the setup command, the worker and the check, so a check can say `go test ./... -schema "$BRIGADA_REPO_SCHEMA"` and stay repo-relative. Two names that give one variable are refused.

**Limits.**

- The task still changes only its own repository, and the runner pushes only its branch.
- The read-only checkout is a convention, not a sandbox: a worker with a shell runs as the same user.
- A task that names a repository outside the project default holds the plan for your approval, and the reason lists the repository with its ref.
- A repository the runner cannot fetch is an infrastructure failure, retried like a failed setup.
- The commit each one resolved to is in the work job's result (`extra_repos`).

### Reviews

After an `implement` task's check passes, a reviewer reads the diff, the spec and the check result, never the author's summary (a reviewer coming back after a fix round is the one exception, below). The reviewer is an agent whose model family differs from the author's when one is available (`review.family=prefer`, the default); with a single family among your agents the review goes to another agent of the author's family, else to the author's own agent when the author's family is known, labelled `same_family` or `same_agent` in history. With an unknown author family the author's own agent is never the reviewer. With `review.family=require` a review runs only on another family, and with a single family none can run; the reason ends `, review.family=require` ([section 1](#1-install-and-brigada-init), step 2).

A review is dispatched on its own tier and effort, not the task's, because reading a diff usually takes less than writing it. By default it asks for one tier below the task's effective tier (a heavy task is reviewed at standard, a standard task at light, a light task stays at light) at medium effort, even when the escalation ladder has pushed the task to high effort. Set `review.tier = same` and `review.effort` in the config file to change the defaults for every task, or give one task a `review_tier` and `review_effort`, which win over them. The usual rules apply on top of the tier asked, which is a floor the review never steps below: the reviewer is still of another family when one is available at that tier (`review.family=prefer`, the default; required with `review.family=require`), a same-family reviewer on the asked tier comes before a cross-family one on a higher tier, and when no reviewer at or above the tier is available the review waits for one rather than dropping to a lighter model ([section 8](#tiers)). The history's `job_agent_picked` event records the tier asked and the tier served. Retries and re-reviews use the same review tier and effort; fix rounds and work are unchanged.

An approve counts only with substantive findings text (80 bytes or more). A thinner approve, or a review that ends without a verdict, is retried with another reviewer: the agents that failed the review's attempt stay excluded for the whole attempt, and the review tries up to three distinct agents in all before the task waits for the foreman. A reviewer that is merely cooling is waited for, not skipped. Tasks of other classes finish when the run does, without a review.

After a review asked for changes and a fix round answered them, the next review goes back to the reviewer that asked: brigada resumes that reviewer's session on the same agent, so it does not read the repository and the whole diff again. It is shown the fix round's summary and the fix round's diff alone, and its verdict still covers the whole change; the verdict block is unchanged. This saves tokens, and it is only a preference: when that reviewer's session or agent is not available (the agent is gone, broken or cooling, or no longer passes the family rule), or the task was restarted, the review is a fresh one by any qualifying reviewer, and the `task_reviewing` event in the history says why. A retry after an unusable review is always fresh. A resumed review shows in the history as the pick `resumed`.

### Rounds

A review that asks for changes, or a failed check, starts a fix round on the author's session with the findings as feedback. Fix rounds for failed checks and for review changes draw on one shared budget: by default two fix rounds in all per attempt, plus three restarts (the escalation steps below each spend one, and a task at the default standard tier and medium effort climbs three steps, so it spends all three and leaves the foreman none; set `rounds.fix`, `rounds.review` and `rounds.restart` in the config file to change the defaults, and a task's own caps still override them). The foreman can set a task's own budgets with its `caps` (`fix_rounds` for failed checks, `review_rounds` for review changes, `restart`), each 0 to 10. A failed check that repeats itself — the same failing tests, or the same normalised check output, across consecutive fix rounds — parks the task at `needs_foreman` as a loop instead of queueing another round, and counts the attempt. When check or review rounds are spent, brigada first retries on the same tier with the effort one step higher (low → medium → high), then raises the task’s effective tier one step (light → standard → heavy) at the task's own effort; each step starts a fresh attempt on the next `-r<n>` branch, carrying the feedback and spending a restart ([section 8](#tiers)). A worker reporting `failed` gets the same escalation; a missing result block gets the effort steps but never a higher tier. At heavy and high effort, or with no restarts left, the task parks at `needs_foreman` and the entry says why; the foreman decides whether to re-plan, switch agent, split the task or ask you. A stalled worker always goes straight to the foreman. The foreman can change the tier or effort through `plan_amend` as described above.

### A branch with no plan

`brigada review --branch <name> [--repo <origin-url>]` queues a review of a branch on its own and prints the job id (or says one is already queued or running).

- The author's family is read from the branch's last work job; failing that, from the `Co-Authored-By` trailers on its commits; failing that, `default_reviewer` in the config file (a harness name) takes the review. With none of the three, `review.family=prefer` (the default) places the review on any available review-class agent; only `review.family=require` keeps the refusal, with the reason ending `, review.family=require`.
- There are no fix rounds, and a review that ends without a usable verdict is not retried: run it again.
- With no task to have copied them, the review uses the project's current reviewer and worker texts (a role not configured contributes none), the worker text shown as the project's conventions, and no skills.
- The verdict (approve, changes or no verdict, with the findings) is written to the history. It raises no desktop notification and no needs-you entry, so read it with `brigada history --job N`.

## 8. Agents, quota and health

### What the runner offers

`brigada runner` takes `--agent` once per harness and model; several models of one harness are separate agents:

```sh
brigada runner --agent harness=claude,model=sonnet --agent harness=codex,account=work
```

The fields of an `--agent` value:

| Field | Meaning |
|---|---|
| `harness` | `claude`, `kimi`, `codex`, `opencode`, [`dsh`](#dsh-experimental) or [`qwen-code`](#qwen-code-experimental) (both experimental; see also [COMPATIBILITY](COMPATIBILITY.md)). |
| `model` | Defaults to `sonnet` for claude, `deepseek-flash` for dsh, and to the CLI's own default for the others. For opencode, a model is `provider/model`. |
| `classes` | A `+`-separated list; default `implement+review+answer` for every harness. `classes=none` advertises no task classes (foreman only). |
| `account` | The login whose quota the agent spends; defaults to the harness name (see [Accounts](#accounts)). |
| `quota_scope` | The pool of agents that cool together when one hits a quota limit; defaults to `opencode/<provider>` for opencode and the account label for every other harness (see [Accounts](#accounts)). |
| `agent-file=<path>` | kimi only. Starts fresh sessions under your own agent definition. |
| `effort=<level>` | Validated per harness (see [Effort](#effort)). |
| `permission=<mode>` | The permission mode brigada passes to the agent's harness; claude defaults to `bypassPermissions` (see [Permissions](#permissions-per-agent)). |
| `read-scope=<true\|false>` | `false` turns the read-scope hook off for this agent; default on (see [Permissions](#permissions-per-agent)). |
| `tools=<p1>+<p2>` | Deprecated alias of `permission=`, removed in the next major version (see [Worker tools (claude)](#worker-tools-claude)). |

Each agent serves one tier, from brigada's model table. A row applies only to models of its family, so a word means a tier only where that vendor uses it for a model line:

| Family | `heavy` | `light` |
|---|---|---|
| Anthropic | `fable`, `opus` segment prefixes | `haiku` segment prefix |
| OpenAI | whole `astra`, `pro` segments | whole `luna` segment |
| Moonshot | whole `pro` segment | |
| any | | whole `mini`, `nano`, `flash`, `lite`, `free` segments |

Everything else is `standard`: Sonnet, GPT Sol and Terra, GLM, Qwen Max, DeepSeek Pro, Gemini Pro, a model of unknown family, and agents configured as `model=default`. A `-highspeed` model is a faster serving of its model and has that model's tier. Segments are separated by hyphens; provider prefixes and context suffixes such as `[1m]` are removed, and matching ignores case. Heavy matches win. The family is the one the name identifies, else the one the harness serves (kimi serves Moonshot). `tier.<harness>/<model>` in the config file overrides the tier for every agent of that harness/model, and every place that shows a tier — init, `brigada agents`, the runner's startup line, stats, capacity and top — shows the overridden one.

Without `--agent`, the shorthand flags `--harness`, `--model`, `--classes` and `--agent-file` describe one agent; there `--classes` is comma-separated (`implement,review`). The two forms cannot be mixed. Other flags:

- `--labels`: the labels the runner offers, comma-separated; `git` is always added when the list lacks it (see below), so a land job can always be leased;
- `--max-parallel N`: how many concurrent jobs this runner runs; unset (`0`) means one at a time. Init sets it from tasks at once, and `brigada start` passes the saved number;
- `--no-start`: fail instead of starting the engine.

A `land` job (see [section 5](#5-finishing-the-land-job)) carries the single label `git` and no agent. Every runner offers the `git` label — its own git does the landing, and the label is the promise that those git credentials work for the repo — so any runner may take it, wherever it runs. The landing happens in a clone under the runner's state directory, never in your working tree; the runner pushes the target with its own credentials, which never reach a worker. A landing that waits at the push gate — or lands under `gate_push: never`, whose push is yours — is kept on the remote (`refs/brigada/land/<target>`), not in that clone, so its push may run on another runner, or on your machine.

The foreman can be `claude`, `codex`, `opencode` or `qwen-code`; `kimi` and `dsh` are worker-only. [Section 11](#11-the-foremans-harness) lists what a foreman harness must do and where each harness stands.

#### dsh (experimental)

`dsh` is DeepSeek Harness (`@deepseek-ai/dsh`), a developer preview whose maintainers have announced breaking changes; the adapter was checked against 0.2.1-rc.2 only and may break on a newer release. `brigada init` offers it, marked experimental, when `dsh` is on `PATH`.

- Install: `npm i -g @deepseek-ai/dsh`, so that `dsh` is on the runner's `PATH`.
- Key: set `env.dsh.DEEPSEEK_API_KEY = keychain:<item>` or `env.dsh.DEEPSEEK_API_KEY = file:<path>` in the config file. The runner resolves it at every start, whoever starts it, and passes it to dsh jobs only; a file must be mode 0600, else the start is refused. Without that key, `export DEEPSEEK_API_KEY=...` in the environment you run `brigada start` from (the runner passes it to dsh) still works, and so does dsh's own credential store. A missing or invalid key fails the job as an authentication error.
- Run it: `brigada runner --agent harness=dsh,model=deepseek-flash`. The models are `deepseek-flash` (dsh's default, light tier) and `deepseek-v4-pro` (heavy tier).
- Each job runs `dsh --profile headless --json` with the prompt on stdin, always with `DSH_TELEMETRY_MODE=DISABLED`, and `DSH_PERMISSION_MODE=read-only` for a review or `workspace-write` for other jobs. brigada never sets `danger-full-access`. `tools=` is refused.
- The model and effort ride a per-job patch file in a fresh directory under the OS temp directory, outside the worktree. brigada does not remove it when the job ends.

#### qwen-code (experimental)

`qwen-code` is Qwen Code, Alibaba's coding CLI (`qwen`); the adapter was checked against 1.0.0-preview.1 only and may break on a newer release. Its agents may take the review class, which runs under the agent's `permission=` like any job, and it can be the foreman, attach included, with no read-only scope: a foreman turn keeps the auto-approve flag ([section 11](#what-a-foreman-harness-must-do)). `brigada init` offers it, as a worker and marked experimental, when `qwen` is on `PATH`: it asks `Use qwen-code? [y/N]:` like dsh and prints the auto-approve warning, and `--signed-in qwen-code` puts its two models in the foreman menu ([section 1](#1-install-and-brigada-init)). You can also register an agent with `--agent` or `brigada agents add`.

- Run it: `brigada runner --agent harness=qwen-code,model=qwen3.8-max` (standard tier; `qwen3.8-flash` is light). With no `model=`, the agent is the CLI's own default (`model=default`, standard tier) and the adapter passes no `-m`.
- Each job runs `qwen -p` with the prompt as an argument and stream-json output, with `--dangerously-skip-permissions`, the auto-approve flag that lets a headless run edit files and run commands, and `--setting-sources user`, so the repository's own `.qwen/settings.json` is not loaded while the user's settings, where the login lives, still are. `qwen --help` lists no flag for the context files (`QWEN.md`), so brigada does not scope them. A session resumes with `--resume <id>`; its id is the `session_id` of the stream's first line. The stream carries token counts only on finished assistant messages (the result line's usage is zeroed), and its `input_tokens` already includes `cache_read_input_tokens`. brigada sets nothing else: the CLI's own login and configuration stay the ambient environment's, minus brigada's own variables, and `env.qwen-code.<VAR>` works like any harness's. `tools=` and `effort=` are refused.
- A foreman turn adds `--mcp-config <file> --strict-mcp-config`, the bridge's config the runner writes and no other MCP server. An attach runs the TUI instead: the opening prompt through `-i`, `--setting-sources user`, the bridge through `--mcp-config` without `--strict-mcp-config`, the status line through `--settings`, and `--resume <id> --fork-session --session-id <new>` (a first chat `--session-id <new>` alone), without the auto-approve flag.

**Kimi reviews only by default in interactive init.** After `Use kimi?`, init asks whether it may write code too. Enter or no keeps `classes=review`; yes enables `implement+review+answer`. With `--agent` there is no such question: set `classes=review` explicitly for a review-only Kimi agent. Omitting `classes` keeps the runner's default of all three classes.

Kimi's headless mode approves every call and the CLI has no narrower mode, so brigada adds no read-only scope to a Kimi review: a Kimi agent runs `--yolo` or with no flag, whichever its `permission=` says ([section 8](#permissions-per-agent)). A custom `agent-file=` applies to every fresh Kimi session, a review's too. A resumed session keeps the definition it started with.

Letting Kimi write code is an opt-in. Init warns that Kimi has no sandbox: when writing code it can run any command on this machine without asking. Every Kimi job uses Kimi's normal agent, or your `agent-file=`.

**Keep the runner running.** A job nobody leases within ten minutes fails. The ten minutes do not count while every runner that could take the job is full, or while every agent that qualifies for it is cooling after a usage limit (a fix round is pinned to its author's agent). `brigada status` shows such a job as held: waiting for a runner slot, or `waiting: <harness>/<model> cooling until <time>`. A cooling wait is bounded: once a job has waited past the cooling-wait bound (six hours by default) the engine parks it with a needs-you line naming the agent, its reset and the bound, so a quota reset days away is a park you see, not a hold that runs on unseen. A job pinned to a broken agent still fails after ten minutes, and the failure names the agent and its state.

### Models added later

The agents file (`runner/agents` in the state directory) is written by `brigada init`, one `--agent` line per agent. A model a CLI starts offering afterwards is not registered, and nothing registers it for you: a new model can spend a paid account.

`brigada agents` is read-only. It runs the same cheap model listings init uses (the claude, codex and opencode CLIs, kimi's config tables, `qwen --list-models`, and dsh's static list; none makes a model call) and compares them with the agents file. It prints every model the harnesses offer, each as its whole pair — the name a register or a remove takes — with its tier and the account it shares, marked `registered`, `not registered`, or `superseded`: a model a newer version of the same line replaces, the same CLI offering it or the file registering it, with the newer pair named whatever the superseded model's own registration is. A superseded model is one `brigada agents update` moves to the newer model and `brigada agents remove` retires; the listing itself removes nothing. Registered models no list shows keep their own section, reported as gone only when the CLI's list is whole: claude's aliases are not a complete list, so claude agents are never reported as gone; kimi's list is its config tables and dsh's a static list, so neither reports one; qwen-code's static fallback reports none; and a qwen, codex or opencode list that left out a model of unknown family reports none. The tier printed is the model table's: correct a wrong one with `tier.<harness>/<model>` in the config file.

`brigada agents add <harness>/<model> [--classes CLASSES] [--effort LEVEL] [--now]` appends one line to the agents file and keeps every other line, comments included. For opencode, the model is `provider/model`, so `brigada agents add opencode/zai-coding-plan/glm-5.3-flash` names the harness before the first slash. `--classes` is comma-separated (default `implement,review,answer`; `none` for a foreman-only agent). The line carries the account the harness's registered agents use when that is not the harness name, so the agent shares the account the report named. The line is checked as the runner checks it at startup, so an unknown harness, an unsupported effort or a duplicate is refused and the file stays as it was. A model already registered is refused. A running runner is handed a restart request it honours between jobs: it finishes its running jobs, exits, and the fresh runner serves the new agent — no job is cut. `--now` cuts the running jobs instead, and with no runner running `brigada start` serves the line.

`brigada agents remove <harness>/<model> [--now]` deletes every line that registers the pair — for opencode, too, the harness is the part before the first slash — and keeps every other line, comments included. A pair no line registers is refused, one typed the short way `top` shows it naming the saved pair's full form, and so is the removal of the last registered agent, since the runner has to serve at least one: both leave the file as it was. A line that names no model registers its harness's default pair, and removing that pair deletes it. The engine drops the agent when the fresh runner registers; its outcome record goes with it, so re-adding the model starts its record afresh. If the agent was a project's foreman, the command names the project: it asks the engine — started on demand, as `brigada project list` starts it — which projects have their foreman on the pair, and each one's turns wait until another registered agent offers the pair, however long that takes, or until the foreman is switched to a pair an agent offers, which carries a turn that waits. Each name comes with the switch, `brigada project foreman --repo <url> --harness <harness> --model <model>`, typed out for a registered pair the remaining roster offers — one on the same harness first, which keeps the project's session — with `--effort <level>` added when the foreman has an effort the target accepts, since a switch typed without it clears the effort. When the engine cannot be reached, the command says a removed foreman's turns wait and points at `brigada project list`. A running runner is handed the same restart request an added line is: it finishes its running jobs, exits, and the fresh runner no longer serves the agent — no job is cut; `--now` cuts the running jobs instead, and with no runner running `brigada start` serves the remaining lines.

`brigada agents update [--yes] [--dry-run] [--foremen] [--now]` moves registered agents to the newer model of their line — the agents `brigada agents` reports as superseded. Each rewrite changes only the model: the classes, the account and the effort stay as they are, and every other line, comments included, stays in the file. Every rewrite is checked the way `brigada agents add` checks its line before anything is written, so one refusal fails the whole command and the file stays as it was — including a newer model another line already registers; when the new model refuses a saved effort, the line falls back to the CLI's own default and the command says so. The rewrites are offered one by one: `y` applies one, `n` (the default) skips it, `a` applies it and every remaining one. `--yes` applies every rewrite without asking, and `--dry-run` prints the rewrites and stops — nothing is written and the runner is not restarted. Each rewrite's lines also name the projects whose foreman is on the pair it moves — the engine is asked for them the same way, matching the harness and the model both, since one model name can sit on more than one harness — with the switch, `brigada project foreman --repo <url> --harness <harness> --model <the newer model>`: once no other line or runner offers the old pair, that foreman's turns wait until it is switched. The printed switch carries `--effort <level>` when the foreman has an effort the newer model accepts and leaves it out otherwise, and `--dry-run` prints the names too. An engine the command cannot reach leaves the names to `brigada project list`. `--foremen` goes further: every rewrite you apply also switches those foremen to the newer model, as `brigada project foreman` does, keeping an effort the newer model accepts and otherwise leaving it to the CLI's own default, and says so per project; `--dry-run` lists the switches it would make, and a switch that fails is reported, leaves the rewrite standing and makes the command exit 1. A running runner is handed the same restart request an added line is: it finishes its running jobs, exits, and the fresh runner serves the new models — no job is cut; `--now` cuts the running jobs instead, and with no runner running `brigada start` serves the rewritten lines. Updates stay on the same line and apply only when you accept them, and the rewritten line carries no pin marker.

`brigada status` and `brigada top` show a hint when the last listing found unregistered models, and when it found registered models a newer version of the same line replaces (`brigada agents update` moves them): one sentence per count, unregistered first, two lines when both. The listing is cached in `runner/models-offered.json` in the state directory with its time; `status` lists again only when the cache is missing or older than 12 hours, and `top` reads the cache on each redraw and refreshes a stale one once, in the background. Nothing runs the CLIs when no agents file exists, and `brigada agents` always lists afresh.

### Tiers

The dispatcher picks among the eligible agents in the task's effective tier, among the polling runner's agents with room under the caps. Each agent draws a plausible success rate p from its record on this repo for the job's class (`implement` for work and fix jobs whatever the task's class, `review` for reviews; a thin record draws widely, so a newer agent still gets tried), and the agents rank by `weight / p`, lowest first, where weight is the agent's `cost.<harness>/<model>` ([section 13](#13-configuration-reference)). The first agent in that order with room under the caps takes the job. A weight of 0 ranks before every paid agent. The pick is random, so two jobs in a row can go to different agents; the decision record (`why this agent`) shows each candidate's weight and draw. Sampling stays within the served tier. A tier whose eligible agents are cap-blocked waits for room; it does not fall back just because another tier is free. An agent that is cooling, for minutes or days alike, counts like a broken one: its tier is unavailable, and the dispatch climbs at once to the closest higher tier with an available agent. An agent whose model cap or account cap is exactly 0 can never run, so it does not count: a tier whose agents are all capped at 0 falls back like a tier with no agent. A cap that is merely full still waits.

If no qualifying agent is registered in the tier, or all are broken or cooling, brigada tries higher tiers in order. The asked tier is a floor: it never steps down to a lighter model, so a task whose tier and every higher tier have no available agent waits for one. This applies to reviews too, within the review.family rule (another family when available under `prefer`, only another family under `require`) applied within the floor: a same-family reviewer on the asked tier comes before a cross-family one on a higher tier. If every tier at or above the floor is cooling, the job waits for the earliest reset among them, never a lower tier's. Selection considers agents across runners, and the decision records both the tier asked for and the tier served. If no tier can serve the task, it parks for the foreman after the queue timeout, with the reason in status and a notification when enabled. Fix rounds stay pinned to the author's session and agent.

Spent check or review rounds, or a worker result of `failed`, climb an escalation ladder, one step per fresh attempt, each within the task's restart cap. First the effective effort goes up one step on the same tier: low → medium → high, starting from the effort the task ran at (the task's effort, else the agent's, else medium); the ladder never steps to max. History records `task_effort_bumped`. Only at high effort does the effective tier go up one step (light → standard → heavy), with the effort back at the task's own; history records `task_tier_bumped`. So a failed standard task at medium retries at standard/high, then at heavy at its own effort, then heavy/high. At heavy and high effort, or with the restart cap spent, the task goes to the foreman. A run that ended without a readable result block may be brigada's own fault, so it gets the effort steps but never a higher tier: such a run at high effort goes to the foreman with the reason. Transient CLI failures use the automatic retry rules below and never enter the ladder; stalls and loops always go straight to the foreman. The foreman can lower a tier or effort through `plan_amend`'s `retier` before restarting the task; a tier change starts the effort over at the task's own.

### Effort

`effort=<level>` on an agent sets how hard its CLI reasons; leave it out for the CLI's own default. brigada accepts these levels per harness and passes each one through one fixed flag, never a raw argument:

| Harness | Accepted levels | Passed as |
|---|---|---|
| `claude` | `low`, `medium`, `high`, `xhigh`, `max` | `--effort <level>` (fresh, resume and attach) |
| `codex` | `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `ultra` | `-c model_reasoning_effort="<level>"` |
| `opencode` | provider-specific variant matching `[a-z0-9-]{1,16}` | `-m <model>#<level>` |
| `dsh` | `off`, `low`, `high`, `max` (no `medium`) | `reasoningEffort` in the job's patch file |
| `kimi` | none: its CLI documents no effort option, so `effort=` is refused | — |

The lists are brigada's accepted values, not a promise that every model supports every one: the CLI judges that. For codex the key is model-dependent. For opencode, variant availability depends on the provider and model, and a nonempty variant rides the model string, so it needs a model to name: the job's own, else the CLI's configured default model read from its config; with none nameable brigada drops the variant and the job runs at the CLI's built-in default. A model that does not offer the variant refuses it before it does anything (`Variant unavailable for <model>: <variant>`); the runner then runs the job again at once without the variant, at the model's default effort, so the refusal spends no restart and is no failure of the agent's. A level outside the accepted list or variant syntax is a usage error at startup.

A task's `effort` uses brigada's four levels and is mapped for each job:

| Task effort | Claude | Codex | OpenCode | dsh | Kimi |
|---|---|---|---|---|---|
| `low` | `low` | `low` | `minimal` | `low` | none |
| `medium` | `medium` | `medium` | no variant | no key | none |
| `high` | `high` | `high` | `high` | `high` | none |
| `max` | `max` | `max` | `max` | `max` | none |

A nonempty mapped task level overrides the agent's effort. When mapping yields no level (including OpenCode and dsh `medium`), the agent's effort still applies; Kimi has no effort control. A task with no effort of its own and an agent with no `effort=` runs at `medium`, resolved in the four levels above before the mapping, so Claude and Codex get `medium`, and OpenCode, dsh and Kimi get nothing and use the CLI or provider default. Each job record stores the resolved level. `brigada logs` renders the CLI transcript and `brigada history` renders events and messages; neither adds a field for that stored effort level.

Effort is not part of an agent's identity: the dispatcher, `agents reset` and the outcome record still key by `harness/model`. `status` and `stats` print `claude/opus@high` only for an agent that has an effort set. The foreman's effort is chosen separately ([section 11](#11-the-foremans-harness)).

### Permissions per agent

What a worker or a reviewer may do is owned by your harness: brigada sets no tool scope of its own. Each agent carries a permission, and the adapter passes it to its CLI as that CLI's own permission flag or argument, so the CLI's configuration decides the rest.

`permission=<mode>` on the `--agent` sets it for one agent; the config key `permission.<harness>/<model>` sets the default for that model. The value is one token with no spaces, commas or control characters. The `--agent` value wins over the config key, and the config key over the harness default. Only claude has a default, `bypassPermissions`; for the other harnesses no value leaves the choice to the adapter.

```sh
brigada runner --agent harness=claude,model=sonnet,permission=acceptEdits --agent harness=codex,permission=read-only
```

The runner advertises the resolved value with the agent, the engine stores it, and every job grant the agent takes carries it. A review takes the same permission as a work job: brigada adds no read-only scope of its own to a review. `brigada config` shows each agent's resolved `permission:`, and `brigada init` saves a Claude agent that has none with the harness default ([section 1](#1-install-and-brigada-init)). Each adapter maps the value to its CLI as below; claude passes any other value through as a mode name, and every other adapter refuses a value outside its list with an error that names the ones it takes.

| Harness | No value | Values | Passed as |
|---|---|---|---|
| claude | `bypassPermissions` | any `--permission-mode` value; `none` for file tools only with no shell; a `+`-separated list of tool patterns for an allowlist | `--permission-mode`; `none` and a list run `acceptEdits`, the list adding `--allowedTools` |
| codex | `workspace-write` | `read-only`, `workspace-write`, `danger-full-access` | the `-s` sandbox |
| opencode | `allow` | `ask`, `allow`, `deny` | one `OPENCODE_PERMISSION` rule for bash, edit and webfetch; `external_directory` stays denied |
| dsh | `workspace-write` | `read-only`, `workspace-write`, `danger-full-access` | `DSH_PERMISSION_MODE` |
| kimi | no flag | `yolo` | `--yolo` |
| qwen-code | its auto-approve flag | `plan`, `default`, `auto-edit`, `yolo` | `--approval-mode` |

The foreman's own confinement is not the agent's to loosen on codex, opencode and qwen-code: a foreman turn there never reads `permission=`. On claude the foreman keeps brigada's tool scope, with `acceptEdits` when the agent sets none ([section 11](#what-a-foreman-harness-must-do)).

**The read-scope hook is a default you can turn off.** It is on for every agent that has one. `read-scope=false` on the `--agent`, or `read_scope.<harness>/<model> = false` in the config file, turns it off for that agent; unset is on. A claude agent with the switch off installs no read-scope hook in its foreman session's settings, and its foreman then reads as wide as your own claude configuration lets it. Only the claude adapter reads the switch.

**Deprecated aliases.** The agent's `tools=`, the config key `tools.claude/<model>` and the project's `worker_tools` are deprecated aliases of `permission=`. They still read and store the same value: a project's `worker_tools` stands in for a Claude agent's `permission=` on that project's work and fix jobs, and reviews and other harnesses keep the agent's own. Each prints `<key> is deprecated; use permission= instead (<key> is kept as an alias until the next major version)`. They are removed in the next major version, and a `project.yaml` that uses `worker_tools` stays schema 1 until then. An agent whose `tools=` and `permission=` disagree is refused: keep `permission=`.

The worker's prompt names no shell scope: brigada appends no scope paragraph to any job's prompt. The worker template says instead that what its tools may do is set by its harness's own permission mode, that a refusal covers one call and not every tool, and that it needs no git because the runner commits and pushes.

### What a worker can and cannot push

A task worktree carries no push URL, and the runner is the only path to the remote. A worker therefore cannot push or force-push its own branch: it edits files, and the runner pushes the task's branch, then lands approved work by the push gate ([section 5](#gates-and-holds)). Only the runner's credentials reach the remote; the credential scrub keeps your forge credentials out of a worker's environment.

That is not a sandbox. Git run as you against an explicit URL still pushes with whatever your account holds, and a worker whose harness grants a shell runs as you ([SECURITY.md](../SECURITY.md)).

### Worker tools (claude)

`tools=` takes `+`-separated Claude Code tool patterns for one claude agent, which run under `acceptEdits` with that allowlist, or `none` for the file tools alone. The key reads as the deprecated alias of `permission=` ([above](#permissions-per-agent)); a claude agent with no permission runs under `bypassPermissions`, which is why `brigada init` saves that default instead of a tool scope derived from your build files.

```sh
brigada runner --agent 'harness=claude,tools=Bash(npm test:*)+Bash(npx jest:*)'
```

- `tools=none` means the file tools only, no shell at all, as `permission=none` does. The config key `tools.claude/<model>` (same syntax) sets the default for that model's agent; `tools=` on the `--agent` wins over it. A pattern cannot contain a comma: the `--agent` value splits on commas.
- The other harnesses refuse `tools=`.
- Headless claude runs ignore the repository's own `.claude/settings.json` and `.mcp.json`, qwen-code runs ignore its `.qwen/settings.json` (`--setting-sources user`; `QWEN.md` is not scoped), and opencode runs ignore its `opencode.json`, `.opencode/` and the project's own instruction files (`AGENTS.md`, `CLAUDE.md`); brigada's prompt carries the instructions.
- Every opencode worker also runs with `OPENCODE_PERMISSION` denying `external_directory`: a tool call that reaches outside its worktree fails with a permission error the model sees and can answer, instead of the ask a headless run auto-rejects. Should such an auto-reject still end a run without a word, the adapter reads the CLI's stderr notice and records it as the failure's reason.
- Dsh work and fix jobs run with `GOCACHE` set to a brigada directory under the temp directory and `GIT_OPTIONAL_LOCKS=0`.
- `brigada runner` prints each agent's permission at startup, and the foreman's capacity read shows it as `permission=` on the agent; an agent with an explicit `tools=` scope shows that scope as `tools` and `tools=` instead.

### Scope per harness

What a worker or reviewer may do is set by its harness's own permission mode, which brigada passes through per agent ([permissions per agent](#permissions-per-agent)), not by a container and not by a scope of brigada's. Work, fix and review jobs take the same permission; the foreman's scope is brigada's own:

| Harness | Work, fix and review jobs | Foreman |
|---|---|---|
| claude | the agent's `permission=`: `--permission-mode`, `bypassPermissions` by default; `none` or a tool list runs `acceptEdits` with the file tools alone or that allowlist | brigada's MCP tools; `Read`, `Grep`, `Glob` confined to the reading checkout by a PreToolUse hook in the session's settings, a default the agent's `read-scope=false` turns off — refused outside it, subagents included, in a headless turn and an attach alike; `Bash`, `Edit`, `NotebookEdit`, `NotebookRead`, `Write`, `WebFetch`, `WebSearch` denied |
| codex | the `-s` sandbox the permission names, `workspace-write` by default | `read-only` sandbox, with MCP approvals decided by a model; the sandbox keeps shell tools and does not confine file reads to the checkout |
| kimi | `--yolo` or nothing: the CLI's headless mode approves every call and has no narrower one. `agent-file=` replaces the agent definition of a fresh session | not available |
| opencode | an `OPENCODE_PERMISSION` rule (`ask`, `allow` or `deny`, `allow` by default) for bash, edit and webfetch, with external directories denied unless a checkout is named | brigada's MCP tools; `OPENCODE_PERMISSION` denies bash, edit, webfetch and reads outside the reading checkout, in a headless turn and an attach alike |
| dsh | `DSH_PERMISSION_MODE`, the OS-level mode the permission names, `workspace-write` by default | not available |
| qwen-code | headless `qwen -p` with its auto-approve flag, or the `--approval-mode` the permission names | brigada's MCP tools through `--mcp-config` with `--strict-mcp-config`, but no read-only scope: a headless turn keeps the auto-approve flag, so it can edit files and run any command in the reading checkout, and its reads are not confined to it; an attach runs without that flag, under the CLI's own approval prompts |

For real confinement, choose a harness that sandboxes (codex `workspace-write`, dsh `workspace-write`) or a narrower `permission=` for claude, for example `acceptEdits`. Claude's `bypassPermissions`, opencode `allow`, kimi and qwen-code run with an unconfined shell, which runs as you and can change brigada's state as you can: approval is your decision by convention, not a boundary against such a process.

Every harness runs in a git worktree on your machine. Workers inherit your environment minus the credential scrub ([design §5.8](design/05-workers.md#the-credential-scrub)), so none of these scopes keeps a check command, a test run or a kimi worker away from your remaining credentials or the network.

### Accounts

An agent's account is the login whose quota it spends. The account label defaults to the harness name, which is right when each CLI has one login. If you have a second login for a CLI, offer it as another runner's agent with `account=<label>`, so that the two logins keep separate quotas, caps and cooling. Caps and headroom count per account; cooling follows the agent's quota scope (`quota_scope=`, which opencode agents fill in from their provider) and falls back to the account when the agent has none.

### At a vendor limit

**Workers.** A worker that hits its subscription limit cools its quota scope (the account when the agent has no scope) until the reset time the CLI reported, or for 30 minutes when it gave none. Codex names the time in the limit message itself (`… or try again at Oct 24th, 2026 11:42 PM`, the same without a year, a bare clock time like `try again at 11:42 PM`, or a span like `try again in 2h 15m`), read in the machine's local time zone. Opencode's limit message names the time as `… will reset at 2026-10-20 21:32:04` (seconds optional, a trailing `Z`, `UTC` or offset such as `+08:00` honoured); without a zone it is read in the machine's local time zone, a guess that, if early, the next limit error corrects by cooling again. Opencode 2.x types its errors: one of type `provider.quota` or `provider.free-limit`, or with status 429, is a limit whatever its message says, and when its message names no reset the scope cools for the `retryAfterMs` the CLI gives. Qwen-code's limit error is an HTTP 402 `billing_error` whose JSON names a future reset as `quota.reset_at` (unix seconds); its weekly-credits error can instead name a relative span such as `reset in 1 day and 9 hours`. A 402 with no usable reset is a spent balance (below). A time that does not parse leaves the 30-minute default. A reset more than eight days away is treated as suspect and capped at eight days of cooling. Cooling shows on the `cooling:` line of status, not as a queue entry: `cooling: <harness>/<model> until <time> (scope <scope>)`, or `(account <label>)` for an agent with no scope. Meanwhile the dispatcher skips every agent in that scope, and the task that hit the limit gets the [automatic retry](#automatic-retry) below. Cooling clears when the time passes, or at once with `brigada agents reset <harness>/<model>` if you know the limit is lifted; the reset clears only the agents of that harness/model, and the scope's other agents keep cooling until they are reset too or the time passes.

**A spent balance** is the same quota's permanent face: DeepSeek answers an empty account with HTTP 402 (`Insufficient Balance`), opencode's pay-as-you-go credits with a 402 `Insufficient balance`, and qwen-code with a 402 `billing_error` that names no future reset, and no clock resolves that but a top-up. Such an error cools the scope for eight days — the cap a suspect reset is capped at — instead of 30 minutes, so the dispatcher stops walking into the wall every half hour while top shows the account cooling. Top up the account, then `brigada agents reset <harness>/<model>` clears it at once.

**The foreman** shares its scope's cooling: a worker's limit on the scope the foreman uses cools the foreman's agent too, so its turns wait until the reset, and a foreman's limit cools the scope for the workers on it. Only a limit error on a foreman's own turn marks it limited, shown as `foreman #N limited: …` in the queue, and no new turns are started on it. When the error gave a reset time, the mark clears itself then. When it gave none (`limited, reset time unknown`), waiting never clears it: only changing the foreman does. You choose:

- wait for the reset (only when a time was given);
- switch: `brigada project foreman --repo <origin-url> --harness <h> --model <m>` (a different harness or model than the current pair), which clears the limit and wakes the new foreman for what waited;
- or do nothing: approved plans keep running without it, since the routine rules (dependencies, fix rounds, retries, reviews) do not need the foreman, but anything that needs judgment waits.

### Automatic retry

When a worker's CLI fails for a transient reason (a quota error, an authentication error, a rejected model, a server error, a lost runner, a run cut off at its output token limit that left no result block), a task's first work job gets one automatic restart on another ready agent, with a fresh session and a new branch, carrying the failed job's last progress. A fix round that fails the same way is retried once instead of restarted: the author's session resumes on the author's agent when it can still take it, else the round runs fresh on another agent of the tier with the round's feedback (the check output or the review findings) in its prompt and the task's branch under it. A second failure, or a failure that is not transient, parks the task for the foreman. Set `task_auto_retry = false` to park transient failures at once.

### Broken agents

An agent is taken out of dispatch as broken when:

1. its CLI reports an authentication failure;
2. its provider rejects the agent's model, saying the account cannot use it or that it does not exist;
3. its last two jobs both failed (a limit hit is quota, not a failure, and does not count); or
4. its runner has not been heard from for 15 minutes.

The auth failure stays broken until you log the CLI in again and run `brigada agents reset <harness>/<model>`; it is never probed. A rejected model stays out the same way, until you reset the agent or remove it: its needs-you line reads `model rejected: <the provider's words>` and always points you at `brigada agents`, where you see whether the CLI still offers the model. The failure streak comes back by itself: a few minutes after it was marked broken the runner probes the CLI, a passing probe clears it, and a failing one waits longer (a growing delay) before the next probe — `brigada agents reset <harness>/<model>` still clears it at once when you know the CLI is fixed. The fourth is not a verdict on the agent: the agent comes back by itself as soon as its runner polls again.

Broken agents are listed in the needs-you queue with the reason, and raise a notification. `agents reset` (the old spelling `agent reset` works too) prints how many agents matched. The name is the `harness/model` pair that `status` and `stats` print, and the reset applies to every runner's copy of that agent.

### Capacity

Caps bound how many jobs run at once, in layers: this runner, the account, the model, the plan and the whole engine (`caps.*` keys, [section 13](#13-configuration-reference)). A job starts only when every layer that applies has room. A task blocked only by full caps waits in the queue (it is not parked and nobody is notified) and starts when a slot frees.

A foreman turn is never held back by the plan or model caps, and goes ahead of queued task jobs. While it runs it still counts as use of its account, runner, global and model caps, so it can leave a worker on the same model waiting.

`brigada capacity` prints the same snapshot as two tables. AGENTS lists each agent with its tier, effort, cost weight, running jobs against its effective cap — its own runner, account and model caps with the global cap folded in — and the layer that binds it, then its quota: `ready`, `cooling until` a local time, or `broken`. LAYERS lists each cap layer with its key, cap, use and queue. When queued jobs are pinned to an agent, a third table, PINS, lists each with its job, task, kind, agent, whether the pin can place (`ready`, `cooling until` a time, `broken` or `capped_at_0`) and the cap hold, if any; with no pins the table is absent. When a project's foreman reserves headroom on its account, a fourth table, HEADROOM, lists the project, the account and the cap task workers see there; with no reservation it is absent. It shows the project of the repository you are in; `--project URL` names another, and outside a repository it shows every project's.

`brigada top` is a live view of the engine: every `--interval` (default 2s), the fetch rate, it redraws a two-row header —
the brand mark `▙ brigada` (the word alone without UTF-8; only the `▙` is coloured), the scope and the engine's uptime, then the clock and `q quit  p pause` at the right end —
and a slots row, which a band replaces while the engine is failing or the view is paused —
the global slots against their cap as a `━` meter of up to 18 cells with `3/8 slots` beside it, then the run, queue, held and needs counters at the right end —
then one rounded box per section, one column at every width with no blank row between boxes: the needs-you queue, the plans tree, the agents section —
the agents in two columns of equal width, filled row by row, when every listed cell fits its column whole, and in one column otherwise (a broken agent's longer reason does not count toward the fit and is cut at the end of its cell).
An agent's cell is a mark, its `harness/model` padded to the widest listed name, its tag, its running jobs against its effective cap and its quota text:
the mark is a green `●` when the quota is ready, a yellow `↺` and `until HH:MM` while cooling, or a red `✗` and a short reason when broken (`broken` when the needs-you queue has no reason), and the reason is cut to its cell;
the tag is the tier's first letter in upper case (`?` for none), a `×` (`x` without UTF-8) and the cost weight, as `H×3`, `S×2` or `L×1`, dim, padded to the widest listed tag;
the running jobs are one cell per slot of the effective cap as `brigada capacity` folds it — its own cap with the global cap folded in — filled up to the running count, as `■□□`, and an agent with no cap, a cap of 0 or a cap over 8 shows `brigada capacity`'s text, as `2/none`, instead.
A running agent's name takes its family's colour — violet for claude, blue for glm, mint for dsh, dim for any other — and an idle agent's name is dim; the agent column of a running job line in PLANS, FOREMAN and JOBS takes the same colour.
The agents go in the byte order of their full `harness/model` name, so a family stays together and a row moves only when an agent is added or removed; the state shows through the mark and the colours alone. An agent that is off — an effective cap of 0 and nothing running, whatever its quota or health — never lists.
The AGENTS top border carries a note: the listed agents that are broken and cooling counted as `N broken` (red) and `N cooling` (yellow), then `all ≤ global N` when the global cap sits below some agent's own cap or an agent has none, and `M off` for the agents that are off, each part left out when it does not apply, joined by `·`, and `all ready` when no agent is broken or cooling, none is off and no layer caps anything; it is cut from its end, each surviving part keeping its colour, or left out when it does not fit —
and the newest user-facing events in an EVENTS box at the bottom, one per row, newest on top, each row a table of columns separated by two spaces: its clock time (with the date on another day), its kind (`plan`, `task`, `review` or `agent`), its number, what happened and a title, as `10:02  task  #328  landed  CHANGELOG entry for #181` over `09:40  plan  #99   done    top keeps its last column`, every column starting in one place; a column blank on every row takes no room.
The title is the plan's or the task's (a review shows its task's title, or its branch when it has no task, and an agent row its name and quota), left blank when the plan or task is no longer listed.
Only the what-happened cell takes colour. A task's `done` row is hidden once the same task has a `landed` row, so a landed task reads as one row.
A narrow box gives up the title first, cut with `...`, and leaves it out under 8 cells; a tall screen shows up to 10 rows.
When the foreman has reported, the first line of its report sits Dim in the right of the EVENTS top border, without its `**` and backtick marks and cut to fit (`brigada status` keeps the full text), since the report can say what the needs-you queue does not.
Plan, task, review and agent events show; the foreman's report shows in that border, not in the list; job bookkeeping, messages and the other events do not. The top keeps the newest 50 of them across redraws, so a busy run never empties the list.
A box has its title Bold in the top border and a Dim note after it; the PLANS note reads `N live · M finished`, counting the finished plans listed and hidden, or `none live · M finished` when plans exist and none is live, and is left out until the first status arrives.
When plans exist and none is live, the finished plans show as their lines and a dim `idle: last work landed HH:MM` row, with the time of the newest landing the view has kept, ends them; it is left out when none is kept and yields with the finished lines.
Without `--project` every section shows the whole engine, whatever the working directory.
With `--project` every section shows that one project,
except that a broken agent still shows, in the needs-you queue and with its reason in the agents section, because agents belong to no project;
every other entry stays the project's.
The scope is the repository's short name with `--project` or when the engine has one project, and `N projects` otherwise.
When more than one project shows, each plan line carries its repository's short name after the id, as in `#101 brigada  Fix events strip`.
The needs-you queue shows three lines, broken agents chosen first, and `+N more (brigada status)` counts the rest.
The held and needs counters in the slots row are coloured only above zero.
The meter fills in proportion to the use, at least one cell once the use is over zero, in the accent colour and in the warning colour when the use reaches the cap, the rest dim in the same glyph; with no cap or a cap of 0 the row reads `2/none slots` or `0/0 slots` and has no meter, and `?/? slots` when the capacity could not be read.
The meter shrinks when the row is tight and is left out under 4 cells.

The plans tree puts every job under its plan: an active plan's line ends, at the right edge of the box, in one cell per task and `done/total`, as `■■■■■■□□  3/8`,
while a plan that is neither active nor finished shows a state word in their place —
`awaiting approval`, `reviewing round N` or `needs foreman` —
and a finished plan shows `done` (green) or `cancelled` (red);
the title is cut to leave room for the widest tail, as in
`#101 brigada  Fix events strip      reviewing round 2` over `#102 brigada  Top polish             ■■□□□  2/5`.
The cells follow the task order and leave out cancelled and retired tasks: green for a landed task, or a done one whose class never lands, teal for a done task that has not landed, the accent colour for a task with a running job, red for a parked one (`needs_foreman`, `failed`), and an empty dim `□` for any other.
With colour and UTF-8 the cells share `■` and tell apart by colour. With no colour, or no UTF-8, each state has a glyph of its own: `■` landed, `▣` done, `◆` running, `□` queued and `!` parked in Unicode, `#` `=` `>` `.` and `!` in ASCII.
The PLANS top border carries a legend of the four states other than parked, `■ landed  ■ done  ■ running  □ queued` in colour (`■ landed  ▣ done  ◆ running  □ queued` with no colour), each in its colour, left out when it does not fit.
When the cells would take more than a third of the width the tail is just `done/total`.
The total leaves out cancelled and retired tasks, and the count takes a done task only once it is landed, or when its class never lands.
A job row has fixed columns that line up across the rows of a box — the mark, the task id, the title, the kind, the agent, the age and the last event, two spaces apart — in PLANS, FOREMAN and JOBS, each box with its own widths.
In the full-screen view the widths of every table — these boxes, the agents section and the events table — hold across redraws: a column only ever widens, so a row that comes or goes does not resize the rest, and a terminal resize starts them over; a piped snapshot sizes each column from the rows it prints.
Beneath the line come its running jobs (`▸`, as `▸ #342  clip frame to terminal height  work  claude/sonnet@high  3m12s  Edit`; with colour and UTF-8 the full-screen view turns the `▸` into a spinner redrawn every 120 ms, with no fetch of its own, and it stays a static `▸` — `>` in ASCII — with no colour, in a piped snapshot, while paused and while the engine band shows):
the agent is `harness/model@effort`, and a name of more than two `/` segments keeps its first and last, so `opencode/zai-coding-plan/glm-5.3` reads `opencode/glm-5.3`;
the age is `45s`, `9m04s` or `1h02m03s`; the last event is the tool's name alone, and is left out under 80 terminal columns.
`brigada top` measures text in terminal cells: a CJK or emoji character takes two, a combining mark none, and a cut falls between characters, never inside a wide one, so every boxed row is exactly the frame's width.
The title is the part cut when the line is tight, down to 8 columns; a last event still too long is cut at the line's end.
A job with no task has an empty id and `job #N` as its title.
Then comes a line per task still live work —
queued or waiting on its dependencies (not under a plan that is not active), held (a yellow `?`, as `? #333  agent order  held: waiting for a free account slot on opencode`), waiting on an infra retry (`↺`), parked for you (`!` with the needs-you reason) or reviewing;
the wait text of a row with no running job sits in the kind column and runs to the end of the line;
a done task that has not landed and that no job speaks for gets a teal `⇡ #330  events wording  landing: waiting (retry at 11:10, last exit 1)` line,
with `queued` for a queued land job and `not landed` when the task carries no word;
a queued, waiting-on or review task is a dim `·` row;
a reviewing plan whose review no job has started shows a dim `· plan review queued` line —
while a finished plan is one line, `#N <title>` and `done` or `cancelled`, listed below every live plan (live plans in id order, finished ones newest first, highest id first);
a foreman turn no plan claims sits in a FOREMAN box and any other job no listed plan claims in a JOBS box,
between the needs-you box and the plans tree, each shown only when it has lines.
The FOREMAN block also carries dim lines for the user's messages waiting for the foreman (`2 messages for the foreman`) and for each foreman slot that is not free, with its state, label and the local time since (`foreman slot: attach (attached chat) since 11:10`), a headless turn whose job runs left out because its job line speaks for it;
the JOBS block carries a dim `runner restarting after N running job(s)` line while a runner restart waits behind running jobs.

The needs-you box comes first and is always visible. With entries its border and title are red and the title carries the queue's full count, `NEEDS YOU 3`; it holds one compact `!` line per entry —
`! #N <reason>` for a task or a plan (a plan with no reason shows its title and `awaiting approval` or `needs foreman`), the agent's `harness/model`, or the repository's URL for a foreman or project entry —
and an entry that has an action ends in it, whole, `→ <command>`, the tails starting in one column placed so the widest tail ends at the right edge of the box, and a long reason cut instead:
`→ brigada plan approve N` for a plan awaiting approval, `→ brigada land approve N` for a task held by a rule (the reason stops before the commands it embeds),
`→ brigada push approve` for a landing that waits to push (with `--repo URL` unless the view is unscoped with one project),
and `→ brigada agent reset <harness>/<model>` for a broken agent;
every other entry, `push by hand: <command>` and a plan parked for the foreman included, has none.
The queue is capped at three lines with a `+N more (brigada status)` line. When it is empty the box is grey, has no count and holds a dim `✓ nothing needs you` row.

At 256 colours and true colour each `!` needs-you row, in every box, sits on a dark red and each `▸` running job row on a dark blue; the tint sets the row's text colour as well as its background, so it reads on a light theme, and covers the row's padding inside the borders. At 16 colours and with `NO_COLOR` the rows carry no tint.

The frame never has more lines than the terminal is tall.
When the view is taller, lines drop class by class, each class from the bottom of the view upward, one line at a time, until it fits:
event rows 3 to 10, from the bottom, then row 2;
finished plans' lines, with the idle row;
the blank rows around a band;
queued `·` task lines, including `(waiting on ...)` and `(review)`, from the last plan upward;
idle agent rows (every agent in the row has no running job and a quota neither cooling nor broken), uncounted;
held `?` and retry `↺` lines, the dim lines of the FOREMAN and JOBS blocks and parked `!` task lines;
running `▸` lines;
and then every other line outside the header, the band and the needs-you queue —
event row 1, the remaining agent rows, each plan's own line, the placeholders —
with the slots row last of them, though it sits above the needs-you box.

A box's top and bottom borders are rows of its section and go right after its last row, so an empty box never shows and a drop may leave the frame a row or two short of the height; a spare row goes back to a running line whose box and plan line still show, so the frame may still fall short when none can return.

The header, the band and the hint line under it, and the needs-you box, borders included, never drop for another line;
on a screen too short for them the frame is cut from the bottom, into the needs-you box, so the height still holds.

Below 60 columns the boxes stay, and a header whose keys do not fit whole drops them and moves the clock against the right edge.
`q` quits and `p` pauses the refresh.
A terminal resize redraws at once from the data the view already holds, also while paused.
When the engine cannot be reached the view keeps the last data and retries, and a full-width red band under the header says so, in place of the slots row: `✗ ENGINE UNREACHABLE`, `retrying · data is 42s old` (`no data yet` before the first fetch) and `brigada start` at the right edge, which shows only when the dial failed, `--no-start` with no engine included; `--no-start` stops the view starting an engine.
A fetch error from a running engine shows `✗ engine: <its text>` with the same retrying part and no action.
The middle part is left out before the first part is cut.
While the band shows, every line below it is one dim colour with no tint, so old data does not read as live, and the header's clock turns red and its uptime is left out.
A pause shows a yellow band, `|| PAUSED`, `at HH:MM:SS · ages frozen` and `p resumes` at the right edge; the sections keep their colours, the job ages stop at the pause time, and the header's clock and uptime keep running.
A dispatch pause (`brigada pause`, `brigada stop --engine --drain`) has a yellow band of its own under the header, one per pause: `|| DISPATCH PAUSED`, then the scope, the start, `drain` for a drain, the jobs still draining (`drained` once none is) and the queued jobs it holds. It sits apart from the `p` band, and a queued job a pause holds is not counted in the `held` counter.
The error band shows when both apply.
The bands are dark text on a solid colour, and plain text with no colour.
When the output is not a terminal it prints one plain snapshot and exits.
The header shows the uptime as `45s` under a minute, `33m` under an hour and `11h33m` after, truncated; the seconds stay in the clock.
When the engine answers with no plans at all, listed or hidden, the plans box reads `no plans yet. Give the foreman something to do:`, the command `$ brigada ask "fix #12"` and `Plans and tasks appear here. What needs you shows above.`, and the events box reads `no events yet`; when the status has not been read it keeps `none`.
Without UTF-8 in the locale every glyph the view draws has an ASCII fallback — `#` and `.` for the plan bars, `=` for the slots meter, `+`, `-` and `|` for the boxes, the plain word `brigada` in place of the mark, `>` for the running pointer, `->` for a retry, a cooling agent and the action tails, `x` for a failure, `ok` for a ready agent, `|` between parts, `<=` in the global cap line and `^` on the landing line — so the plain style reads the same text; task titles, reasons and report text stay as they are.

The same hint as `status`, dim, one row per line, sits under the header when your harnesses offer unregistered models or a newer model version replaces a registered one (`brigada agents update` moves them), in the piped snapshot too; `top` only reads the cached listing on each redraw ([section 8](#models-added-later)).

The foreman can look at the capacity it has when it plans (per agent: the tier, the configured effort or `default`, the cap, the running jobs, the quota state and the cost weight), but the engine enforces the caps whatever the foreman believes. `cost.<harness>/<model>` is a relative weight, defaulting to the agent's tier (light 1, standard 2, heavy 3), that the foreman sees when it decides which tasks can wait for a cheaper agent. It also steers dispatch: agents of a tier rank by `weight / p` ([section 8](#tiers)), so a dearer agent is picked less often unless its record is clearly better.

### Headroom

With `headroom = true` (the default), task workers on the account that serves your foreman's harness see that account's cap lowered by one (never below zero), so a slot stays free for the foreman. This is about parallel slots; it does not stop a vendor quota from running out. It acts only where a `caps.account.<label>` cap is set; with a cap of 1 on that account, task workers do not run there at all. An account lowered to 0 this way counts as capped at 0 for task jobs: a task whose only agents sit on it falls back to another tier or account instead of waiting forever, and if nothing else can serve it, the queue TTL parks it rather than holding it indefinitely. A cap that is merely full (lowered from 2 to 1, say) still waits for a slot, and the foreman's own turns ignore headroom and use the full cap. Set `headroom = false` to let workers use every slot.

## 9. The record and stats

`brigada stats` prints one table per repo:

```text
AGENT  TIER  CLASS  SKILLS  ATTEMPTS  SUCCESSES  RATE  CONFIDENCE  INPUT  OUTPUT  CACHED  REASONING  TOKENS  CALLS  CALLS/JOB  CALLS/SUCCESS  USD  WALL(s)  COST/SUCCESS
```

- **Tier** is the model table's label (`light`, `standard` or `heavy`), corrected by any `tier.<harness>/<model>` config override, and determines which task tier the agent serves. The record stays keyed by repo, class and agent; changing the tier label keeps the agent's existing outcomes.
- **Skills** is how many skills the tasks of the row carried ([design.md](design.md) §5.10). A row is one agent, class and skill count, so tasks with one skill and tasks with two are never pooled, and each row's rate comes from its own attempts. The dispatcher ranks on the sum over the skill counts. `status` shows a task's skills beside it as `skills:a,b`; the JSON `stats` rows, from the API and the MCP tool, carry the same number as `skills`.
- **Attempts and successes** are counted when a task ends, for the agent that wrote the final change, in the task's class.
  - A success is a task whose check passed and, for `implement` tasks, whose review approved within the allowed rounds. Tasks of other classes succeed when the run is done with its check passed, with no review.
  - A task that runs out of rounds counts an attempt without a success.
  - A reviewer's substantive approve counts as an attempt and a success in the `review` class for the reviewer's agent.
  - When the foreman's plan finishes, it is counted in the class `plan` for the foreman's agent, as a success when every task was done, cancelled with your approval, or retired. This is measured only and does not steer dispatch.
- **Rate** is the mean of the draw the dispatcher ranks by: `(successes + 0.5) / (attempts + 1)`. The prior is one pseudo-trial at 50%, so an agent with no record scores 0.50 and a single success reads 0.75, not 1.00. More attempts pull the rate toward what actually happened.
- **Confidence** is a word for the attempts behind the score: `none` for 0, `starting` for 1 to 4, `enough` from 5 on.
- **Input, output, cached and reasoning** sum CLI-reported tokens for the agent and class. **Input** is all input, cache reads included, for every harness; **cached** is the cached part of it and reasoning is a breakdown of output, so **tokens** (input plus output) compares across agents. **Calls** counts the model requests the CLI reported; **calls/job** and **calls/success** divide it by the jobs that reported calls and by successes. Calls, not tokens, is the unit for plans that limit requests per time window. **USD** sums the dollar costs the CLI supplied; **wall(s)** sums job wall time in seconds. Work, fix and review jobs all count toward the agent that ran each job (reviews in class `review`, foreman jobs in `plan`). Each job, including a resumed session, records its own reported totals; nothing is carried between jobs.
- **Cost/success** divides summed dollars by successes where dollars are known, otherwise summed tokens by successes. No successes or no reported usage displays `-`. Missing counters display `-`, distinct from reported zero. Sums include only known values, so mixed old and new jobs can yield partial totals. Usage does not steer dispatch.
- An agent whose runner has not been seen lately is marked `(stale)`; a registered agent with no record yet shows at 0 attempts.

Read it by class. For each task, every agent in the served tier that is ready, has quota and has room under the caps draws p from Beta(successes + 0.5, failures + 0.5), and the dispatcher picks the lowest weight / p, weight being the agent's `cost.<harness>/<model>` (defaulting to the agent's tier: light 1, standard 2, heavy 3). A thin record draws widely, so an agent with few attempts keeps being tried and measured without a separate exploration share.

Two limits:

- the ranking is among the agents of the runner that is asking for work;
- ordinary work and fix jobs are ranked on the `implement` score whatever the task's class, so scores in other classes do not steer how those tasks are dispatched (reviews are ranked on `review`).

Scores are per repo and per class: an agent that wins `implement` on one repo says nothing about another repo or about `review`. On a fresh install the table is mostly priors; trust it as the `enough` rows appear.

The record stays in the local store; nothing leaves the machine for it. For what does leave the machine, see the README's ["No telemetry"](../README.md#no-telemetry).

## 10. Backups and recovery

Set `snapshot_dir` in the config file to an absolute directory outside the state directory. A running engine then copies the whole store there through SQLite's backup interface, as `store-<UTC time>.db`, whenever there is no snapshot or the newest one is more than a day old, and keeps the last seven. The check looks at the directory, so an engine that idles out and restarts still snapshots daily. A failed snapshot is retried an hour later.

If the store is lost or damaged, stop the engine, then:

```sh
brigada recover
```

- `--snapshot-dir DIR` names a directory other than the config's.
- `--repo <origin-url>`, repeatable, names a repo whose plan files to apply beyond those of the snapshot's projects. With no snapshot, at least one `--repo` is required: the bare command has nothing to rebuild from.

`recover` moves the old store aside, restores the newest snapshot into a fresh store, and applies the plan files from the repos' `brigada/plans` branches, with the newer of snapshot and file winning. It refuses while the engine runs.

**Restored:** everything in the snapshot, as of the moment it was taken, and, from the plan files after that, the plans, their task states, branches and open questions.

**Not restored:**

- what happened after the snapshot, other than plans rebuilt from their files;
- transcripts and check logs, if their files are lost: the snapshot copies the SQLite store only, and those live in `artifacts/` in the state directory;
- task specs and check commands for tasks rebuilt from a plan file, which carries neither. A task that was mid-flight (running, checking or reviewing) has no job any more and waits at `needs_foreman` for the foreman.

With no snapshot at all, the store starts empty and is rebuilt from plan files alone, so messages, transcripts and outcomes are gone and the dispatcher's scores start again from the prior.

Recovery also raises the *fence epoch*, a counter that makes every lease from before the recovery invalid, so a runner that was running through it cannot write into the rebuilt store. Dispatch is held for one lease window, so such runners stop their workers first. The tokens are not in the store, so clients, runners and the foreman keep working, and runners register again on their next poll.

## 11. The foreman's harness

Only `claude`, `codex`, `opencode` and `qwen-code` can be a foreman; `kimi` and `dsh` are worker-only, for the reasons in [what a foreman harness must do](#what-a-foreman-harness-must-do). Init chooses one ([section 1](#1-install-and-brigada-init)). To change it, run `brigada project foreman --repo <origin-url> --harness <h> --model <m>`; inside the repo, `--repo` can be left out. Without `--harness` and `--model`, the command shows the current choice.

This section is about the foreman session itself: the brigada-owned session that wakes headless and that `brigada attach` joins ([section 2](#2-talking-to-the-foreman-brigada-attach)).

### What a foreman harness must do

A foreman harness must meet four requirements, and the runner and `brigada attach` depend on each:

- **(a)** resume one long-lived session headless, so every wake continues the same conversation, and print the session's id where the adapter can parse it, so the runner hands the next wake that same id;
- **(b)** take brigada's MCP server per run from a config the runner writes, in a strict mode so the repository's own MCP servers do not load;
- **(c)** let `brigada attach` join that same session interactively, and leave it on an id a later turn can resume — claude forks the resumed session onto an id the client minted, and the detach writes that id back;
- **(d)** accept a read-only tool scope with no shell and no edits, since the foreman plans and never writes code: its file tools read the session's one allowed root — the reading checkout — and are refused everywhere else.

One need rides along, soft: the CLI's stream carries token usage, which the [session rotation](#session-size-and-rotation) and the stats read. A harness whose stream reports no usage never rotates, whatever `foreman_rotate_tokens` says.

Setup checks (a), and that the harness can carry the bridge, through `ResumeCapableHarnesses` in `internal/adapter/adapter.go`, and refuses any other harness. The strictness in (b) is not checked, and neither (c) nor (d) is: the four are the bar a harness is held to, not a gate an incumbent must pass — codex and qwen-code serve as a foreman with the gaps their bullets name below. Status per harness, as the code has it:

- **claude** meets all four. A headless turn runs `--mcp-config` with `--strict-mcp-config`; attach resumes the same session with the bridge added but not strict, so the user's own user-scope servers load as in any session; the file tools are confined to the reading checkout by a PreToolUse hook in the session's settings, which both a headless turn and an attach carry, which binds every agent in the session — subagents included — and whose refusal no allow rule lifts, not one the user's own settings carry. Brigada's own state is not a root, so records and artifacts reach the foreman only through its tools, `status` and `history` among them, and issue and pull-request text only through `issue_read`. The scope is the foreman tool set in [scope per harness](#scope-per-harness).
- **codex** has (a). It has (b) only in part: a headless turn carries the bridge as `-c` overrides, but Codex has no strict switch, so brigada does not keep the repository's own MCP servers out (Codex reads `.codex/config.toml` from the project). It has (d)'s no-edits part, through the `read-only` sandbox, but Codex's shell tools stay available there — and a shell reads any path — so the no-shell part is unmet and the file tools cannot be confined to the checkout either. It lacks (c) in practice: `brigada attach` resumes the thread by id, but detach writes back the id brigada minted, which is not a Codex thread, so the next resume starts fresh; and an attached Codex session gets no MCP config, so brigada's tools are missing from it ([section 15](#15-known-limits)).
- **kimi** lacks (b), since the CLI has no MCP-config flag and the adapter refuses such jobs, and (c), since it has no attach command. It has (a), and no (d): a Kimi review runs under the agent's `permission=` like any job.
- **opencode** meets all four. It has (a): `run -s <id>` resumes headless, and the run's stream prints the session id. For (b) the run path has no MCP-config flag, so the adapter writes an `opencode.json` carrying the bridge — the turn's token in the server's environment — beside the runner's own MCP config, inside that config's private per-session directory, and names that directory with `OPENCODE_CONFIG_DIR`; the repository's own config stays out (`OPENCODE_DISABLE_PROJECT_CONFIG`, as for workers), while the user's global config still loads, its MCP servers beside the bridge. For (c), `brigada attach` runs the CLI's own terminal continuing the session by id (`-s`) with the bridge and the read-only scope a headless turn carries; there is no fork onto a client-minted id, so the chat runs on the id it resumed and the detach writes that id back, and a chat that started fresh has its id read from the CLI's own session list afterwards. For (d), the permission rules brigada rides in the environment (`OPENCODE_PERMISSION`) deny bash, edit, webfetch and reads outside the reading checkout — the session's working directory — in a headless turn and an attach alike; they ride the environment, so nothing in a config file lifts them.
- **dsh** lacks (b), since no MCP-config flag is known for its headless profile and the adapter refuses such jobs, and (c), since it has no attach command. It has (a) (`--session-id`). Its read-only mode is OS-level and denies writes, bash writes included, so it has the no-edits part of (d), but bash still runs there, so the no-shell part is unmet.
- **qwen-code** has (a): `qwen -p --resume <id>` continues the same session headless, and the stream's first line prints its id. It has (b) with the strict mode claude has: a headless turn runs `--mcp-config` with the config file the runner writes and `--strict-mcp-config`, so no other MCP server loads. It has (c): `brigada attach` runs the CLI's TUI with the opening prompt through `-i` and the bridge added but not strict, so the user's own servers load, and resumes the session forked onto an id the client minted (`--resume <old> --fork-session --session-id <new>`; a first chat starts under `--session-id <new>` alone), which the detach writes back. A headless run of 1.0.0-preview.1 shows that fork land on the minted id with the resumed context kept; the TUI attach itself is not driven by any test. It lacks (d): a foreman turn keeps `--dangerously-skip-permissions`, the auto-approve flag every qwen-code run carries, and brigada maps no read-only scope onto qwen's permission rules, so the foreman has a shell and every editing tool, can edit files and run any command in the reading checkout without asking, and its reads are not confined to the checkout — a shell reads any path. That is the widest scope of any foreman brigada ships: only the foreman's instructions keep it from writing. An attached chat runs without the auto-approve flag, so the CLI asks before an edit or a command as your own qwen settings say, but nothing confines it either.

These are current limits of the CLIs or of brigada's adapters, not design choices. A harness that offers (a) to (d) could be a foreman. DeepSeek's dsh, for one, could qualify once its CLI carries an MCP config, an attachable session and a read-only mode with no shell.

### Effort and model

**Effort.** Choose it in init, or add `--effort <level>` to `brigada project foreman` to choose the foreman's reasoning effort: for `claude`, `low`, `medium`, `high`, `xhigh`, `max`; for `codex`, `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `ultra` (the levels are explained in [section 8](#effort)); for `opencode`, a provider-specific variant matching `[a-z0-9-]{1,16}` — `high`, `minimal` — passed as a `#variant` suffix on `-m`, its availability the provider's to judge; `qwen-code` takes none — the adapter refuses an effort level, and init skips the effort question for it. It goes with `--harness` and `--model`, and choosing again without `--effort` clears it. `project foreman --repo` shows it as `effort=<level>`. It applies to headless turns and to attach, and overrides the effort of the runner agent that serves the turn; workers use the task's effort when set, otherwise their agent's effort; reviewers use the task's `review_effort`, else the config's `review.effort`, else `medium`.

**The model.** A headless turn runs on the harness and model you chose. The engine leases it only to a runner agent that offers exactly that `--harness`/`--model` pair, and the turn runs on that agent's adapter and model (without `--effort`, at that agent's own effort).

- If no registered agent offers the pair, the turn is not handed to another model. It waits, `brigada status` shows `foreman turn waiting: no runner offers <harness>/<model>`, and it does not expire in the queue while it waits. Switching the foreman carries the queued turn and its wait to the new pair; the hold lifts when an agent offering that pair registers.
- `brigada project foreman` warns when you choose a pair no registered agent currently offers, and prints the runner flag that would serve it (`--agent harness=<harness>,model=<model>`). Registering the pair releases the waiting turn.
- An agent that offers the pair but is busy, cooling or broken is a different wait, and does not trigger the warning.
- A turn already queued when you switch moves to the new pair when it records a model, keeping its prompt, events and place in the queue; `brigada project foreman` names each turn it moved. A leased turn finishes on the pair it was leased with, but if its lease lapses or its runner releases it, it returns to the queue on the pair the project holds then. A turn submitted on another harness with no model recorded stays unresolved.

### Reading the code

Headless turns and attach refresh `<state>/runner/foreman/<project>/repo` from the project's repo URL at its `land_target` when one is set, else its default branch, so the foreman sees what has landed even while the default branch lags it. A land target the remote does not hold yet falls back to the default branch. The opening prompt names the checkout's absolute path, branch and commit, the default branch, and the fallback when it happened. The plan reviewer reads the same ref. The foreman reads the code and its CLAUDE.md/AGENTS.md before planning; the snapshot may lag the remote by one fetch. A clone or fetch failure fails the turn (or attach) with the git reason. The session's working directory is the checkout itself, so the repository's own instructions and project memory load as in any clone; a session recorded against another directory resumes as unknown, and a resume the CLI does not know starts a fresh session instead of failing the turn.

### What differs between the foreman harnesses

- **claude:** the session runs in the checkout, so its CLAUDE.md and `.claude/` load as in any clone. The foreman may read files (`Read`, `Grep`, `Glob`) inside the checkout and call brigada's tools; a read outside the checkout is refused — the confinement is a PreToolUse hook in the session's settings, carried the same by a headless turn and by an attach, binding every agent in the session, subagents included, and holding against any allow rule the user's own settings carry. The shell, every editing tool (`Bash`, `Edit`, `NotebookEdit`, `Write`), the notebook reader and the web tools (`WebFetch`, `WebSearch`) remain denied.
- **codex:** the checkout is named in the prompt, and the foreman runs with `-s read-only`. Independent config overrides keep automatic review for MCP approvals and reject sandbox and permission escalations. The `--approve-for-me` alias cannot be used here: it selects `workspace-write`, which would make the checkout's repo writable. Codex's filesystem sandbox, not instructions, is what protects the checkout from writes. Unlike claude with its tool denials and read-scope hook, codex still has shell tools, and its file reads are not confined to the checkout: that is a gap, a limit of the Codex CLI. Both read issues and pull requests of the project's own repository through `issue_read`, which uses your `gh` login on the engine's host, or a Gitea forge when the project sets `tracker` and `tracker_url`. When it cannot read one (the repository is not on GitHub and the project sets no `tracker`, `gh` is missing or not logged in, or the number does not exist) the foreman's report says so and asks you for the text; it does not search the disk for it.
- **opencode:** the session runs in the checkout, and its AGENTS.md loads as in any clone (the repository's own `opencode.json` and `.opencode/` do not, as for every opencode run brigada starts). The bridge reaches the CLI through a config directory of the adapter's own, not a flag, and the read-only scope rides the environment. An attached chat is the CLI's own terminal, and the opening prompt arrives in its input box — the CLI's TUI fills the box rather than sending — so the chat's first Enter submits it; a headless turn is not affected. There is no status bar a command can feed, so an attached chat shows no worker status line.
- **qwen-code:** the session runs in the checkout, so its `QWEN.md` loads as in any clone, while the repository's own `.qwen/settings.json` does not (`--setting-sources user`, in a headless turn and an attach alike). Unlike the other three, a headless turn denies the foreman no tool: it keeps the auto-approve flag, so the shell and the editing tools run without asking — the (d) gap above. An attached chat is the CLI's TUI: the opening prompt runs through `-i`, the chat runs without the auto-approve flag, and its bottom line shows the worker status line, which brigada passes through `--settings`.

### Codex exec approvals

For your own `codex exec` session, the approval settings are user-level Codex configuration, not entries in `.brigada/project.yaml`, and init does not write them. The headless foreman's adapter supplies exactly these settings as `-c` overrides:

```toml
approvals_reviewer = "auto_review"
approval_policy = { granular = { sandbox_approval = false, rules = false, mcp_elicitations = true, request_permissions = false, skill_approval = false } }
```

These settings auto-approve brigada's own tool calls in `codex exec`; they do not approve a brigada plan on your behalf.

Under `mcp_servers.<name>` the adapter emits only `command`, `args` and `env`; it does not set `mcp_servers.<name>.default_tools_approval_mode`. The headless foreman's read-only sandbox is set separately from these approval settings.

### Switching

Running `project foreman` again with another harness starts a fresh foreman session: a session belongs to one CLI, so the old one is dropped, and the new foreman rebuilds what it needs from the engine (the plans, the history, the pending events). A change of model or of effort on the same harness keeps the session. Switching also clears a foreman limit, as in [section 8](#at-a-vendor-limit). Nothing about plans or tasks is lost.

### Session size and rotation

Every headless turn and every attach resumes the same session, so its context only grows, and each turn rereads all of it. When the last finished turn of the session read more input tokens (the reported input, which already holds cache reads, or the cached count when input is unknown) than the project's `foreman_rotate_tokens`, brigada rotates before the next turn or attach: it starts a fresh session, exactly as a harness switch does, and logs a `foreman_session_rotated` event with the token count and the threshold. It never rotates while a turn is running or you are attached, and never when the adapter reported no usage. The fresh session's first prompt carries a short digest the engine writes: the active plans and those awaiting approval with their tasks' states, what needs you and why, and the last ten history events; the foreman calls `status` and `history` for more. Later turns of the same session do not repeat it.

- The default is `400000`. Tune it with `brigada project set foreman_rotate_tokens=<n>` or in `.brigada/project.yaml`; `0` never rotates. `brigada project show` prints the value in effect.
- Switching the model or effort on the same harness keeps the session; only a harness switch or a rotation starts a new one.
- A cheap everyday setting is `brigada project foreman --harness claude --model sonnet` for the headless turns, with `brigada attach --model <model>` for a heavy chat: the override applies to that chat alone.

## 12. From another harness

The conversation with the foreman — `brigada attach` and `brigada ask` — is [section 2](#2-talking-to-the-foreman-brigada-attach). This section is about another harness acting for you without hosting the foreman.

`brigada mcp --client` is an MCP server over stdio for exactly that. It offers `ask_foreman` (`text`, and `repo_url` when the engine knows several projects), `status` and `history`. Register it with, for example:

```sh
claude mcp add --scope user --transport stdio brigada -- brigada mcp --client
codex mcp add brigada -- brigada mcp --client
```

A non-default state directory or config file goes after `mcp` in the launched command. That harness acts with the client token as you, never as a foreman. `brigada` must be on its `PATH`.

## 13. Configuration reference

The config file is optional. Its format:

- one `key = value` per line;
- a line starting with `#` is a comment (comments go on their own line, not after a value);
- blank lines are fine;
- an unknown key is an error, and so is a value of the wrong kind.

| Key | Value | Default | Meaning |
|---|---|---|---|
| `state_dir` | path | `$XDG_STATE_HOME/brigada`, else `~/.local/state/brigada` | The state directory. `--state-dir` overrides it. |
| `idle_minutes` | number, 0 or more | `30` | The engine exits after this many minutes with no live jobs, no attached chat and no open requests. `0` means the default. `brigada engine --idle-minutes` overrides it. |
| `notify` | `auto` or `none` | `auto` | `auto` raises desktop notifications with the OS tool when found; `none` turns them off. |
| `notify.webhook` | URL | none (off) | One https URL (http only on a loopback host) that receives every notification as a JSON POST ([section 4](#4-while-work-runs)). It may carry a token, so it lives in this file alone. |
| `snapshot_dir` | absolute path | none (no snapshots) | Where the daily store snapshots go; the last seven are kept ([section 10](#10-backups-and-recovery)). |
| `retention_days` | integer, 0 or more | `0` (keep everything) | Days of messages and artifacts (transcripts, check and setup logs) the engine keeps; older ones are pruned on its sweep. The event log is never pruned. |
| `headroom` | `true` or `false` | `true` | Keep one slot free for the foreman on its account ([section 8](#headroom)). |
| `task_auto_retry` | `true` or `false` | `true` | One automatic restart on another agent after a transient worker failure ([section 8](#automatic-retry)). |
| `foreman_wakes_per_day` | integer, 1 to 1000 | `20` | Default daily foreman wake-ups per project ([section 4](#the-wake-budget)). `brigada budget --wakes N` sets it per project in the store. |
| `default_reviewer` | harness name | none | The harness that takes a standalone review when the branch's author family cannot be told ([section 7](#a-branch-with-no-plan)). |
| `rounds.fix` | integer, 0 or more | `2` | Default fix rounds per attempt for failed checks ([section 7](#7-plans-checks-and-reviews)). A task's own caps override it. |
| `rounds.review` | integer, 0 or more | `2` | Default fix rounds per attempt that a review's requested changes ask for. |
| `rounds.restart` | integer, 0 or more | `3` | Default restarts per task, escalation steps included. |
| `time_cap_minutes.<kind>` | positive whole minutes | `work`/`fix` 40, `review`/`plan_review` 20, `foreman` 25, `land` none | The wall-time cap a run of that kind gets before the runner stops it with `time_cap` ([section 4](#4-while-work-runs)); the engine's hard cap is this plus 5 minutes, so the runner stops first. The kind is `work`, `fix`, `review`, `plan_review`, `foreman` or `land`; an answer job takes the `fix` cap. |
| `review.tier` | `below` or `same` | `below` | The tier a task's reviews ask for: `below` is one tier under the task's effective tier (heavy → standard, standard → light, light stays light), `same` is the task's own. A task's `review_tier` overrides it ([section 7](#reviews)). |
| `review.effort` | `low`, `medium`, `high` or `max` | `medium` | The effort reviews run at, whatever effort the task itself runs at. A task's `review_effort` overrides it. |
| `review.family` | `prefer` or `require` | `prefer` | Where a review goes. `prefer` picks an agent of another family than the author's when one is available at the review's tier (a floor it never steps below), else the same family at that tier, else a higher tier's cross-family then same-family reviewer, else the author's own agent (only when the author's family is known), labelled `same_family` or `same_agent` in history. `require` restores the wall: only another family reviews, and an unservable review waits or is refused with the reason ending `, review.family=require`. |
| `caps.global` | integer, 0 or more | no cap | Most parallel jobs in the whole engine. |
| `caps.plan` | integer, 0 or more | no cap | Most parallel tasks per plan. |
| `caps.runner` | integer, 0 or more | no cap | Most parallel jobs per runner. A runner's own `--max-parallel` also applies, and the smaller wins. |
| `caps.account.<label>` | integer, 0 or more | no cap | Most parallel jobs on one account label ([section 8](#capacity)). |
| `caps.model.<model>` | integer, 0 or more | no cap | Most parallel jobs on one model. |
| `cost.<harness>/<model>` | integer, 0 or more | `1` light, `2` standard, `3` heavy | Relative cost weight of an agent, shown to the foreman. The default is the agent's tier, so a heavier agent reads dearer without a key. Dispatch ranks the agents of a tier by weight / p, p being a draw from the agent's success record, so a higher weight is picked less often. `0` means free: ranked before every agent with a positive weight. |
| `tier.<harness>/<model>` | `light`, `standard` or `heavy` | from the model table | Override the tier for every agent of this harness/model, shown wherever a tier is. |
| `tools.claude/<model>` | `+`-separated Claude Code tool patterns, or `none` | none: the claude default `bypassPermissions` applies | Deprecated alias of `permission.claude/<model>`: it stores the same value for the claude agent on that model and warns, and it is removed in the next major version; `--agent ...,tools=` is the agent-level alias ([section 8](#worker-tools-claude)). Other harnesses are refused. |
| `permission.<harness>/<model>` | a permission mode: one token, no spaces or commas (claude: a `--permission-mode` value) | claude `bypassPermissions`; other harnesses none | Permission mode brigada passes to that agent's harness; `--agent ...,permission=` overrides it ([section 8](#permissions-per-agent)). The runner advertises the resolved value and every job grant of the agent carries it to the adapter. |
| `read_scope.<harness>/<model>` | `true` or `false` | `true` (on) | Whether the read-scope hook is on for that agent; `--agent ...,read-scope=` overrides it. Off installs no read-scope hook in a claude foreman session's settings ([section 8](#permissions-per-agent)). |
| `tracker.<host>.token` | `keychain:<item>` or `file:<path>` | no token: the forge is read without one | The token for the Gitea forge at `<host>` (`host[:port]` of a project's `tracker_url`), resolved when `issue_read` fetches: `keychain:` reads the macOS keychain item, `file:` reads a file that must be mode 0600. The config holds the reference, never the value; the token goes to the forge request alone and never reaches a job, the store, a log or an error. |
| `env.<harness>.<VAR>` | `keychain:<item>` or `file:<path>` | the ambient variable | A variable for that harness's jobs only, resolved when the runner starts: `keychain:` reads the macOS keychain item through `security find-generic-password -w -s <item>`, `file:` reads a file that must be mode 0600. The config holds the reference, never the value, and the value never reaches a log, the store, status or an error. `PWD`, `BRIGADA_*`, `DSH_PERMISSION_MODE`, `DSH_TELEMETRY_MODE`, `OPENCODE_PERMISSION` and `OPENCODE_DISABLE_PROJECT_CONFIG` are set by the runner and refused as `<VAR>`. See [dsh](#dsh-experimental). |

A cap of `0` caps the layer at nothing, which is different from leaving it out. Init writes `caps.global = N` from tasks at once, `caps.plan = 3` and `caps.account.<label>` for each usable account: Claude 3, Codex 2, Kimi 1 and OpenCode 2, each clamped to N. If harnesses share a label, the smaller cap wins. It preserves other config entries and comments, adds a cap key only when it is absent, and groups newly added keys under `# set by brigada init`. An existing cap keeps its value — the plan names each value it keeps and each one it changes — unless the tasks-at-once answer was explicit (`--parallel N` or a typed number, which sets `caps.global`) or `--overwrite-config` is passed. The engine reads the config at startup; restart it after changing caps or tier overrides.

Project settings (gates and approval rules, `default_check`, `setup` and the rest) are not config-file keys, and the config file refuses them as unknown; they are project settings ([section 6](#6-configuring-a-project)). Effort is not a config-file key either, except `review.effort` for reviews: it is set per agent with `brigada runner --agent …,effort=<level>` ([section 8](#effort)) and per project foreman with `brigada project foreman --effort <level>` ([section 11](#11-the-foremans-harness)). `cost.*` and `tier.*` keys name `harness/model` without an effort, including a provider prefix when the model has one.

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
| `approval_budget` | `none` | yes |
| `approval_classes` | `implement+review+answer` | yes |
| `approval_protected_paths` | `none` | yes |
| `approval_tool_grants` | `none` | yes |
| `gate_plan` | `auto` | yes |
| `gate_land` | `auto` | yes |
| `gate_push` | `auto` | yes |
| `plan_review` | `true` | no, local only |
| `plan_review.tier` | `standard` | no, local only |
| `plan_review.effort` | `medium` | no, local only |
| `approval_tiers` | `none` | yes |
| `approval_restarted` | `false` | yes |
| `approval_retro` | `false` | yes |
| `land_target` | the project's default branch | yes |
| `after_land` | `none` | yes |
| `land_ready` | `none` | yes |
| `land_batch_max` | `5` | yes |
| `retro_min_tasks` | `0` | yes |
| `default_check` | `none` | yes |
| `worker_tools` | `agent default` | yes |
| `setup` | `none` | yes |
| `setup_cache_key_files` | `none` | yes |
| `setup_timeout_minutes` | `15` | yes |
| `check_timeout_minutes` | `10` | yes |
| `extra_repos` | `none` | yes |
| `foreman_rotate_tokens` | `400000` | yes |
| `foreman_wakes_per_day` | `20`, or the config file's value | no, local only |
| `plan_files` | `on` | yes |
| `plan_file_branch` | `brigada/plans` | yes |
| `branch_retention_days` | `7` | yes |
| `tracker` | `auto` | yes |
| `tracker_url` | `none` | yes |
| `instructions` | `none` | local worker-text override; the file uses an `instructions` role map or the `instructions_file` alias |
| `skills_dir` | `.brigada/skills` | yes; `project show` only, `project set` refuses it |

## 14. Command reference

`brigada help` prints the command list. `brigada <command> --help` (also `-h` or `-help`) prints a command's usage, description and flags; `brigada help <command> [<subcommand>]` prints the same help. For the two-level commands `project`, `agent`, `plan` and `task`, `--help` or `help` lists the subcommands; use, for example, `brigada project foreman --help` for a subcommand's flags. Help exits 0. A usage error names the relevant help command on stderr.

A command's flags go after its name and before its positional arguments (`diff`, `logs`, `land` and `task retire` also accept flags after their ids). Every executable command also takes `--state-dir DIR` and `--config PATH`, and most client commands take `--no-start` (fail instead of starting the engine); the synopses below leave these out. Exit codes: 0 ok, 1 error, 2 usage. Init's setup refusals exit 1. `brigada hold yield` and `brigada hold confirm` are no-ops that always exit 0; every other `hold` subcommand is an unknown command.

### Starting

- `brigada init [--repo URL] [--remote NAME] [--probe | --yes] [--verbose] [--agent SPEC]... [--signed-in HARNESS]... [--foreman HARNESS/MODEL[@EFFORT]] [--parallel N] [--check CMD] [--tools SCOPE (deprecated)] [--accept-limited] [--no-wiring] [--all]`: set up one repository, or, in a folder that is not a repository, the projects under it. `brigada init --take-default <role|skill>` instead resets one generated role file or default skill to the new default under a fresh header and does nothing else. See [sections 1](#1-install-and-brigada-init) and [3](#3-several-repositories).
- `brigada doctor` (experimental): the pre-flight facts of init, on demand, in a registered repository (one whose `.brigada/project.yaml` exists and parses; without the file it is a usage error that names `brigada init`, and a malformed file is an error, exit 1, with the parse error). It prints the project, the git identity (`user.name`/`user.email`), the remote with credentials redacted, the push probe and each harness's sign-in status. The push probe is the one init runs: it pushes a scratch commit as `refs/brigada/probe/<hex>` and deletes it, so it needs a pushable remote, and works in a repository with no commits yet. A refusal prints the remote's own words and, for a known signature, the fix, and exits 1; an unreachable remote prints a warning and exits 0. It takes no flags beyond `--state-dir` and `--config`, and no arguments; it writes no local files, though the probe's scratch commit leaves unreferenced objects in `.git/objects` (git's own gc collects them) and the one thing it changes on the remote is the scratch ref, pushed and deleted. Its output will evolve ([compatibility](COMPATIBILITY.md)). See [init's push probe](#what-init-does).
- `brigada start`: start the engine and detached runner with the agents and tasks-at-once limit saved by init; succeeds when the runner is already running. Use it after a reboot or `brigada stop`. It lifts the drain pause an interrupted `brigada stop --engine --drain` left; a pause you set with `brigada pause` stays. See [section 1](#changing-your-setup-later).
- `brigada runner [--agent SPEC]... [--harness HARNESS] [--model MODEL] [--classes CLASSES] [--agent-file PATH] [--worker-script PATH] [--labels LABELS] [--max-parallel N]`, where SPEC is `harness=<h>[,model=<m>][,classes=<c1>+<c2>|none][,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,permission=<mode>][,read-scope=true|false][,tools=<p1>+<p2>|none]` (`tools=` is deprecated for `permission=`): run a runner that leases jobs, runs workers and checks, and pushes branches. The shorthand agent flags cannot be mixed with `--agent`; `--worker-script` is for the `fake` harness used by tests. See [section 8](#8-agents-quota-and-health).
- `brigada instructions show [role]` (experimental): print the effective text of one role, or of all four, from the engine: the base with its defaults version and digest, then the project's rules. An unknown role is a usage error; a repository with no project is told to run `brigada project import`.
- `brigada instructions convert [--yes] <role>` (experimental): turn a role's full copy of a shipped default into a rules file on `instructions_base: default`, as described under Project instructions. `--yes` is the explicit confirmation for a run with no terminal; without it, and with no terminal, nothing is written. An unknown role or a skill name is a usage error.
- `brigada init --base default|none` (default `default`): what a new project's role files hold; it has no effect on a project that already has role files.
- `brigada instructions diff <role|skill>`: compare one generated role file or default skill with the default it was generated from and with the new default, run inside the repository. It finds the generated text in the archive of shipped defaults by the version in the file's header, checked against the header's digest (an untagged build's version names no archive directory, so the digest alone is then matched against every shipped version), then prints one three-way diff, diff3 style, of your file, the generated default and the new default. When no shipped text matches, or the file has no header, it gives a two-way diff of your file against the new default, with the reason. Unknown names are a usage error listing the roles and skills. `brigada init --take-default <role|skill>` resets the file. With `brigada-operator` it compares the installed operator skill with the one this brigada ships, and `--take-default` prints the command that installs it.
- `brigada stop [--engine] [--drain]`: stop the detached runner in the selected state directory; `--engine` also stops the engine. `--drain` (with `--engine`) first pauses the engine, waits until no job of it is leased or running — naming the jobs it still waits on — and only then stops; an interrupt stops nothing and leaves the pause for `brigada start` to lift. Sends SIGTERM and waits up to 10 seconds per process; succeeds if nothing is running, and never starts the engine. See [section 1](#stopping).
- `brigada pause [--repo URL]`, `brigada resume [--repo URL]`: pause dispatch — the whole engine bare, one project with `--repo` — and lift that scope's pause and no other. Running jobs run to their end; queued jobs and foreman wakes of the scope wait, and the time a job was paused does not count against its queue clocks. See [section 1](#stopping).
- `brigada remove [--yes] [--cancel] [--delete-config]`: remove brigada from this repository, keeping its project history. `--yes` applies the displayed plan and stops an unused runner without prompting; `--cancel` cancels live jobs and unfinished plans; `--delete-config` also deletes `.brigada/project.yaml`. See [section 1](#removing-brigada-from-a-repository).
- `brigada mcp (--coordinator | --client | --socket PATH)`: serve brigada's tools over stdio. `--coordinator` is the coordinator bridge ([section 3](#3-several-repositories)), `--client` the tools of [section 12](#12-from-another-harness). `--client` and `--coordinator` together are refused, and either one ignores `--socket`. `--socket PATH` is the bridge a headless foreman session and an attached chat use; you do not run that by hand.

### Talking

- `brigada`, `brigada attach [--force] [--model M] [--effort E]`: chat with this repo's foreman. See [section 2](#attach).
- `brigada ask [--repo URL] <message...>` (or `-` for standard input): send the foreman a message without attaching. See [section 2](#ask).

### Watching

- `brigada config`: show agents, runner state, foreman, project settings with provenance, and machine config-file values and defaults, with their locations and commands to change them. See [section 1](#changing-your-setup-later).
- `brigada status [--line] [--all]`: the engine, jobs, plans and the needs-you queue, plus a hint when your harnesses offer unregistered models or a newer model version replaces a registered one. See [section 4](#4-while-work-runs).
- `brigada agents`: every model your harnesses offer, as whole pairs marked registered, not registered or superseded (with the newer model named), and registered models a CLI no longer lists; read-only. See [section 8](#models-added-later).
- `brigada agents add <harness>/<model> [--classes CLASSES] [--effort LEVEL] [--now]`: register one model by appending its line to the agents file; restart a running runner to serve it, waiting out its running jobs, or cutting them with `--now`. See [section 8](#models-added-later).
- `brigada agents remove <harness>/<model> [--now]`: remove one agent by deleting every line that registers it from the agents file, naming the projects whose foreman it was, each with the switch to a registered pair; restart a running runner to stop serving it, waiting out its running jobs, or cutting them with `--now`. See [section 8](#models-added-later).
- `brigada agents update [--yes] [--dry-run] [--foremen] [--now]`: move each registered agent whose model a newer version of the same line replaces to the newer model, rewriting its line in place and naming the projects whose foreman is on the moved pair; `--foremen` switches them to the newer model; restart a running runner to serve the new models, waiting out its running jobs, or cutting them with `--now`. See [section 8](#models-added-later).
- `brigada agents reset <harness>/<model>`: clear a broken or cooling agent; `brigada agent reset` is its old spelling and still works. See [section 8](#broken-agents).
- `brigada history [--task N] [--job N] [--limit N] [--all] [--raw]`: the timeline in plain words; bare, a table of the last 50 events, or every event with `--all`; `--raw` prints the internal form. See [section 4](#history-diffs-and-logs).
- `brigada diff <task-id> [--stat] [--repo URL]`: what a task changed, as `git diff base...branch`; run inside the repo; a pruned result branch is refused in plain words. See [section 4](#history-diffs-and-logs).
- `brigada logs <job-id> [--check] [--tail N] [--follow]`, or `brigada logs --task N`: a job's transcript as readable lines, or its check log. See [section 4](#history-diffs-and-logs).
- `brigada stats`: tier, attempts, successes, rate and confidence per agent, class and repo. See [section 9](#9-the-record-and-stats).
- `brigada retro [--repo URL] [--json] [--no-start] [<task-id>]` (experimental): a project's retro offers and how each ended, or one retro whole with each changed text's state and comparison; read-only. See Retro in [section 6](#6-configuring-a-project).
- `brigada top [--interval D] [--project URL] [--no-start]`: the engine full-screen as one column of boxes, with the same unregistered-or-superseded-models hint as `status`; one plain snapshot when piped. See [section 8](#capacity).
- `brigada capacity [--project URL]`: each agent's tier, effort, cost, running jobs against its cap, and quota; each cap layer's cap, use and queue; when a project's foreman reserves headroom on its account, a HEADROOM table of the project, the account and the cap task workers see there, absent with no reservation. See [section 8](#capacity).

### Finishing

- `brigada land <task-id>... [--onto BRANCH] [--repo URL] [--landed ID]... [--no-check]`: the hand-driven squash of approved tasks onto the checked-out branch, one commit each, in dependency order; rerun the default check; print the push command and stop. See [section 5](#5-finishing-the-land-job).
- `brigada land approve [--and-stop-asking] <task>`, `brigada land reject <task>`: your decision on a landing held at the land gate; approve queues its land job, reject cancels the landing and leaves the branch; `--and-stop-asking` also changes the rule that held it. See [section 5](#gates-and-holds).
- `brigada push approve [--repo URL]`: release the push gate; every waiting landing of the project gets its push queued. See [section 5](#gates-and-holds).

### Deciding

- `brigada plan approve [--and-stop-asking] <id>`, `brigada plan reject <id>`: your answer on a plan held at the plan gate; `--and-stop-asking` also changes the rule that held it. See [section 7](#gates-and-rules).
- `brigada budget [--repo URL] [--wakes N]`: show the project's foreman wake budget, with today's use and the UTC reset time; `--wakes N` (1 to 1000) sets it. See [section 4](#the-wake-budget).
- `brigada cancel <job-id>`: stop one live job. See [section 4](#cancelling-and-retiring).
- `brigada review --branch <name> [--repo URL]`: review a branch with an agent of another family when available (`review.family=prefer`, the default; required with `review.family=require`), with no plan. See [section 7](#a-branch-with-no-plan).
- `brigada task submit --repo URL --spec FILE|- [--base REF] [--check CMD] [--title T] [--harness H]`: submit one task directly, without the foreman. A debugging path; the base ref defaults to `main`. The base must be a branch name: the land job fetches branches by name, so a bare commit SHA (40 or 64 hex digits) is refused at submit, naming the SHA, as is a SHA given as a task's `base` in `plan_create` or `plan_amend`. Name a branch that contains the commit.
- `brigada task restart [--note TEXT] [--continue-stopped] <task-id>`: restart a parked task as a fresh attempt, with `--continue-stopped` from the pushed branch of the time-capped or stalled run that parked it.
- `brigada task retire <task-id>... --reason TEXT`: retire tasks that will not land — their jobs stop, their branches stay, their plans close over them, each retirement recorded with the reason. See [section 4](#cancelling-and-retiring).

### Projects

- `brigada project foreman [--repo URL] [--harness H --model M [--effort E]]`: show the repo's foreman (`claude`, `codex`, `opencode` or `qwen-code`) and its effort, or set them with `--harness` and `--model`; `--repo` defaults to the chosen remote of the working directory. See [section 11](#11-the-foremans-harness).
- `brigada project list`: every project with its foreman, active plans and needs-you count. See [section 3](#3-several-repositories).
- `brigada project set [--repo URL] key=value ...`, `brigada project show [--repo URL]`: set and read the project's settings and where each comes from. See [section 6](#local-only-settings).
- `brigada project import [--repo URL] [--file PATH] [--yes]`: import `.brigada/project.yaml`. See [section 6](#importing-and-provenance).

`plan_amend` is a foreman MCP tool ([section 7](#7-plans-checks-and-reviews)): it takes `plan` and optional `add`, `cancel`, `retarget`, `retier`, `respec` and `note` lists. Each `retier` entry names `task` (name or id) and optionally `tier`, `effort`, `review_tier`, `review_effort` and `caps`. Each `respec` entry names `task`, the `spec` text and a `mode` of `replace` (the default) or `append`; it edits a `pending` task, one with no job yet, and is refused for a task that has started, where a follow-up task is the way. A `retier` or `respec` entry may also carry `skills`, replacing the recorded skills of a task that has not started (omit to keep them, `[]` to clear them); an added task in `add` takes `skills` as `plan_create` does. An edit that trips a plan rule (a protected path in the new text, the task's class) holds that task at `needs_foreman` while the plan stays active. Each `note` entry names `task` and a `note`: words the foreman or you leave for the task's next job, because a headless worker takes no input mid-run. The note rides that job's prompt — a fix round, a restart, a continuation start, a dependency start or an answer job — in its own labeled block before any feedback; on a restart that also carries `task_restart`'s note, the pending note comes first and both are labeled. A job already queued gets the note added to its prompt at once. The note leaves the task, and `status` stops showing it, when a job first leases with it; a job cancelled while queued leaves it pending. A new `note` replaces the pending one, an empty `note` clears it, and a done, cancelled or retired task refuses it. `history` shows each set as a `task_note_set` event.

`plan_accept` is a foreman MCP tool over the plan review ([section 7](#7-plans-checks-and-reviews)): it takes `plan` and a required `reason`, and accepts a plan the review parked at `needs_foreman` as reviewed — the plan proceeds exactly as a spent round's verdict does, so its tasks start, or the plan waits for your yes when a rule holds it. The reason is recorded in the plan's history.

### Care

- `brigada engine [--idle-minutes N]`: run the engine in the foreground. You rarely need it; commands start it on demand.
- `brigada recover [--snapshot-dir DIR] [--repo URL]...`: rebuild a lost store; the engine must be stopped. See [section 10](#10-backups-and-recovery).
- `brigada version`: print the version.
- `brigada help [<command> [<subcommand>]]`: print top-level or command usage.

## 15. Known limits

- The model table can go stale as vendors add or rename model lines; correct a tier with `tier.<harness>/<model>` in the config file.
- Every tier bump spends a restart, including a second bump after the bumped attempt fails; earlier retries can exhaust the cap before a task reaches heavy.
- Read-only extra repositories are a convention, not a sandbox ([section 7](#another-repository-to-read)).
- A repository whose `.mcp.json` still carries an older init's `brigada` entry must drop it (rerun `brigada init` or run `brigada remove`), or the two `brigada` servers clash in an attached chat ([section 2](#attach)).
- An attached Codex session does not carry brigada's tools, and Codex has no verified project-scope registration for the coordinator: init in a parent folder prints a user-level command ([section 3](#3-several-repositories)).
- An attached qwen-code foreman shows the CLI's "Do you trust the files in this folder?" prompt once per folder; until it is answered the chat loads no MCP servers (so no brigada tools) and blocks hooks. The answer persists per folder, and headless foreman turns are not gated ([section 2](#attach)).
- Cross-repository plans do not exist: a plan belongs to one project ([section 3](#3-several-repositories)).
- There is no `brigada cache clear` command; the setup cache expires by age and count ([section 7](#an-environment-for-checks-and-reviews)).
- Workers run in git worktrees, not containers, and checks run as you, in your account, though without your forge and cloud credentials (`GH_TOKEN`, `SSH_AUTH_SOCK` and the like). Do not point brigada at a repository you do not trust.

### Infrastructure outages

A failure of brigada's own plumbing, such as a host that cannot resolve `github.com` or a remote that cannot be fetched, is the infra class. It is not a failed task: the work or fix job is queued again on the same key and no restart, round or foreman wake is spent. The retry waits out a growing backoff of 1 minute, then 2, 5 and 15 minutes, staying at 15 minutes while the window lasts. A waiting retry shows in `brigada status` as `task #4 work: retry in 5m: could not resolve github.com`, with the time left and the failure's words, and in `brigada top` as the same words on a `↺` line under its plan, or under the needs-you queue for a retry with no task. A run of infra failures that fills a 3-hour window from its first failure is spent: the next one parks the task for the foreman, and the needs-you entry names the outage. A foreman turn that fails this way waits out the same backoff and window.

Back to the [README](../README.md).
