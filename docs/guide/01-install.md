# Install and `brigada init`

## 1. Install and `brigada init`

[Back to the guide](../GUIDE.md) · [Next: Talking to the foreman: `brigada attach`](02-attach.md)

You need `git`, a repository with a git remote, and signed-in agent CLIs on `PATH`. macOS and Linux on amd64 and arm64 are supported; Windows is not. Homebrew, the install script, the prebuilt binaries and the `.deb` and `.rpm` packages need no Go toolchain; `go install` needs Go 1.27.5 or newer.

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

Every distribution path ships brigada's licence files: the binary embeds them, each tarball carries them beside the binary, the `.deb` and `.rpm` packages install them under `/usr/share/doc/brigada/`, and the three files are release assets of their own, listed in `SHA256SUMS` and attested with the rest. The `.deb` also installs `/usr/share/doc/brigada/copyright`, generated from `LICENSE` and `NOTICE` in Debian's machine-readable format, because minimal images that leave out the rest of `/usr/share/doc` keep it. `brigada licenses` prints `LICENSE`, `NOTICE` and `THIRD_PARTY_NOTICES.md`, in that order, each under one header line naming the file, and exits 0. It reads no config, state directory or HOME and needs no repository:

```text
$ brigada licenses
=== LICENSE ===
(the LICENSE text, verbatim)
=== NOTICE ===
(the NOTICE text, verbatim)
=== THIRD_PARTY_NOTICES.md ===
(the THIRD_PARTY_NOTICES.md text, verbatim)
```

### The parts

Four parts, one binary:

- The **foreman** is an agent session (a `claude`, `codex`, `opencode` or `qwen-code` CLI) that has brigada's tools. It turns your asks into plans and decides what to do when a task needs judgment. You talk to it with `brigada attach` (section 2); while nobody is attached, the engine wakes it headless.
- The **engine** holds the store (one SQLite file), the rules and the dispatcher, and serves everything on one Unix socket. It runs no model. It starts on demand when any command needs it (except a command run by a job on the state directory its environment marks) and exits after 30 idle minutes (no live jobs, no attached chat, no open requests), unless a release waits for CI. The engine host needs git and ambient non-interactive git credentials for the repository ([the engine's own git](../design/13-lifecycle.md#the-engines-own-git)): read access for the trailer lookup (without it a warning is logged and the review's placement falls to its default; under the default `review.family: prefer` the review is not refused) and for the salvage-branch lookup of a continue restart (without it that restart is refused and the task stays parked), and push access to the plan-file branch for the best-effort mirror (a failed push is retried; the store is the authority).
- The **runner** is the process you leave running. It offers your signed-in CLIs as agents, leases jobs from the engine, runs each worker in a git worktree, runs the task's check, and pushes the task's branch.
- The **repo remote** is where the branches land, along with the plan files on the `brigada/plans` branch.

### What init does

Run `brigada init` inside a repository. (At the top of a folder that holds several repositories, init does something else: see [section 3](03-several-repositories.md#3-several-repositories).) The repository must have a git remote. Init uses its sole remote whatever the name; with several, it prefers `origin`. With several and no `origin`, it asks which one to use; pass `--remote NAME` for a non-interactive run. All URLs of the selected remote must name one repository. Init prints the canonical repository identity, then walks you through four steps. An SSH remote using a single-word alias is resolved with `ssh -G`; init shows the alias, resolved identity and SSH registration transport and asks you to confirm (`--yes` accepts). If resolution fails, use `--repo` to give a full URL. `--repo` also accepts a canonical `host[:port]/path` identity when the selected remote is SSH-like and builds its SSH transport using the selected remote's URL user; for other remotes, give a full URL. Give a full URL for a repository path ending in `.git` as well. Init shows the selected identity and transport and asks for confirmation (`--yes` accepts). The registered transport uses the real hostname, so SSH settings configured only for the alias in `~/.ssh/config`, such as a dedicated key, do not follow it. On a first setup (no state store yet), nothing is written or started until you confirm the plan at the end. On a repeated setup — an engine already running, or a state directory that already holds a store — init starts the engine on demand before the foreman question to read the project's stored foreman and effort, and says `No files are written and no runner is started until you confirm at the end; the engine is running from here to read the project's settings.` That early start migrates the store before confirmation, as any other command that starts the engine does. To check the same pre-flight facts later, without running init, use `brigada doctor` ([command reference](14-commands.md#starting)).

Before step 1, init checks the installed CLIs in order (`claude`, `codex`, `kimi`, `opencode`, [`dsh`](08-agents.md#dsh-experimental) — offered here even though brigada refuses every dsh job at run time until a verified isolation mechanism exists — and `qwen-code`) and prints one `Signed in:` line naming the confirmed ones, with the probe's detail in parentheses where there is one (opencode: its provider count and the command that counted them), then one line for each installed CLI whose sign-in it cannot check, such as `kimi: init can't check sign-in.`. CLIs that are not installed are not named. With `--yes` or `--probe` the same facts print as the `Agent CLIs found:` list.

- For Claude and Codex, init runs `claude auth status` and `codex login status` if their installed help documents them. If neither the probe nor `--signed-in` confirms authentication, it asks `Are you signed in to claude? [y/N]` before step 1. Answering no leaves that CLI out, models and all.
- Kimi has no verified sign-in check. Init tells you to run `kimi login` first if needed, then asks `Use kimi? [y/N]:` in step 2.
- For opencode, init runs `opencode providers list` if its help documents `providers`, or `opencode auth list` on older versions. Stored provider credentials confirm sign-in. If sign-in remains unconfirmed, it asks `Use opencode? [y/N]:`. When the check is unavailable, it tells you to run `opencode auth login` first if needed. Keys may also come from your environment — and an opencode that runs on environment keys alone holds no stored credential, so the probe cannot confirm it: it is then left out of the foreman menu, for the menu lists the models of the *confirmed* CLIs. Pass `--signed-in opencode` to confirm it yourself, or store a credential once with `opencode auth login` and the probe confirms it from then on; `brigada project foreman --harness opencode --model <provider/model>` chooses it on a project init already wrote.
- dsh is installed when `dsh` is on `PATH`; init reads only `dsh --version` and makes no model call. It cannot check sign-in, so it asks `Use dsh? [y/N]:` in step 2 and offers `deepseek-flash` and `deepseek-v4-pro`. When `DEEPSEEK_API_KEY` is not set, a one-line note says dsh needs it exported before `brigada start`, or stored through dsh's own credential store; the note never blocks init and the key is never printed. Init still offers dsh here, though brigada refuses every dsh job at run time until a verified isolation mechanism exists ([dsh](08-agents.md#dsh-experimental)).
- qwen-code is installed when `qwen` is on `PATH`; init reads `qwen --version`, gates the model listing on `qwen --help`, and makes no model call. It cannot check sign-in, so it asks `Use qwen-code? [y/N]:` in step 2 and offers the models `qwen --list-models` prints, and the static pair `qwen-subscription/qwen3.8-max` (standard) and `qwen-subscription/qwen3.8-flash` (light) when the flag is undocumented or the listing fails. Confirmed with `--signed-in qwen-code`, its models join the foreman menu in step 1 and the use question goes. It runs with auto-approve: when it writes code it can run any command on this machine without asking. It takes every class like claude and codex, so init asks no question about writing, and its models carry no effort levels, so the foreman effort question is skipped.
- `--signed-in` confirms authentication without a question (for Kimi, opencode, dsh and qwen-code, that also answers the use question). With a distinct `account=LABEL` on `--agent`, a sign-in or use question names that account. Status output is read in memory, never printed or stored. Init never runs a login command or a model.

1. **The foreman.** The foreman plans the work and decides what happens when a task needs judgment. It runs whenever work finishes, so it uses that agent's quota. Only Claude, Codex, OpenCode and qwen-code can be the foreman ([section 11](11-foreman-harness.md#11-the-foremans-harness) states why). Init asks `Which model should the foreman run?` and lists every model of the signed-in Claude, Codex, OpenCode and qwen-code CLIs, in CLI order, as `harness/model` with a note:

   The foreman menu uses the rows below. Workers use every known-family model in each CLI's list; opencode offers individual picks across providers.

   | CLI | Model source |
   |---|---|
   | `claude` | The aliases `claude --help` names (`fable`, `opus` and `sonnet` in current CLIs; `sonnet` and `opus` when it names none) and `haiku` (Anthropic), plus any other models Claude Code's own cache lists. |
   | `codex` | The CLI default first (shown by the top-level `model` of `$CODEX_HOME/config.toml`, or `~/.codex/config.toml` when `CODEX_HOME` is unset; its note names that config path, and it is stored as `default`), then the catalog models from `codex debug models`. If the config cannot be read, the entry says `CLI default`. |
   | `kimi` | The CLI default and configured models from `~/.kimi-code/config.toml`; worker-only. |
   | `opencode` | The `provider/model` list from `opencode models`; its known-family models are foreman candidates, and workers pick individually across providers. |
   | `qwen-code` | The `qwen --list-models` rows when the root help documents the flag; the static pair `qwen-subscription/qwen3.8-max` (standard) and `qwen-subscription/qwen3.8-flash` (light) otherwise; its models carry no effort levels. |

   Models whose family init cannot tell are left out; Codex's `default` counts as OpenAI. `Pick 1-N, or type harness/model [D]:` takes a number or a typed `harness/model` that names a signed-in Claude, Codex, OpenCode or qwen-code model of a known family. The engine's stored foreman for this repository is the only source of `current`: when the repository is already a project with a foreman, `D` is that foreman, its row is selected and marked `current`, and pressing Enter leaves its harness, model, effort and session unchanged. The choice saved by the last run is the default only when the repository is a new project or its project has no foreman yet, and it is selected without `current`. With neither, `D` is the first Claude model, else the first Codex model, else the first OpenCode model, else the first qwen-code model. If the project's foreman is signed in but its model is not in the menu (a model you once typed, for example), it gets a row of its own, selected and marked `current`. If the project's foreman is not among the candidates, one line before the question names it and says the choice below replaces it. After three bad answers init stops and names `--foreman HARNESS/MODEL`. With only one candidate, init prints `Foreman: HARNESS/MODEL (the only model that can plan)` and skips the model question — unless that candidate is not the project's foreman, in which case it prints the same replacement line and asks `Use HARNESS/MODEL as the foreman instead? [y/N]`, stopping before anything is written when you answer no.

   Then it asks once, for the foreman only, `How hard should the foreman think? Higher means better plans and decisions, and slower turns that use more of the plan's limits.` For Claude the levels are `medium` (marked as Claude Code's default), `low`, `high`, `xhigh`, `max`. For Codex they are the model's catalog levels, its default first (tagged `your codex default` when it comes from `model_reasoning_effort` in your config, else `codex's default`), the rest in catalog order. `Pick 1-N or type a level [1]:` takes a number or a listed level; Enter records the first entry's level, the project's stored effort when that foreman is the project's own (marked `current`), or the saved effort for a new project (selected, not marked `current`). A model with fewer than two levels is not asked. Workers get no effort question: for each task the foreman says how hard a model should think.

   `--foreman HARNESS/MODEL[@EFFORT]` answers both questions; without `@EFFORT` an interactive run still asks the effort. With `--yes` or `--probe`, the foreman must be among the usable `--agent` models, and its agent effort is used unless `@EFFORT` overrides it. With `--yes` and no `--foreman`, init reads the stored foreman first and refuses with an error naming both foremen and `--foreman` whenever the pick — the first resume-capable usable agent — would change an existing project's foreman's harness or model, whether that pick is one model on another harness, one of several models, or another model on the same harness; a pick with the same harness and model proceeds as usual, and effort is not compared. If the project's foreman cannot be read because the engine cannot be started or asked, one line says so and no model is marked `current`. The step ends with how to change the choice later: `brigada project foreman --harness H --model M --effort E`, or run `brigada init` again.

2. **Workers.** Each agent CLI can run tasks, and init offers every model the CLI knows. For each task the foreman says how heavy a model it needs (light, standard or heavy) and how hard it should think, and brigada picks the model of that tier with the best record on this repo. The tier comes from brigada's model table, unless the local config sets `tier.HARNESS/MODEL`. Init leaves out a model that a newer version of the same line in the CLI's list replaces, such as `gpt-5.6-sol` beside `gpt-6.1-sol`, unless it is already saved. For each installed CLI, in order, init prints its sign-in line and then asks:

   - Claude and Codex: `Use claude's models for tasks (opus, sonnet, haiku)? [Y/n]:`. The parenthesis lists the models heaviest tier first when there are at most three, else the first model and `and N more`. Enter is yes; a rerun defaults to whether that CLI had saved agents. Yes makes every model one agent.
   - Kimi: the unchecked sign-in text and `Use kimi? [y/N]:`, then the warning that Kimi has no sandbox (when writing code it can run any command on this machine without asking; its reviews are not read-only either, [section 8](08-agents.md#permissions-per-agent)) and `Let kimi write code too, not only review? [y/N]:`. Enter or no gives every configured Kimi model `classes=review`; yes also allows implementation and answers. A rerun defaults to the saved classes. Kimi's configured effort stays in `~/.kimi-code/config.toml`.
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

   Type the command itself to replace the suggestion, or `-` for no check (work goes straight to review; add a check later). Bare numbers are refused and asked again, up to three attempts. With no candidates, init prints `Found nothing brigada recognises.` and asks `Check command, or - for none [-]:`; Enter picks no check. Init derives no worker tool scope from the check: a Claude agent with no scope or permission of its own, here or in your config file, is saved with the harness default as its explicit `permission=` (`bypassPermissions`). An existing `worker_tools` in `.brigada/project.yaml`, or a `tools=` on an agent, still reads, with the deprecation warning that names `permission=`. `--tools` and an agent's own `tools=` still win and write the deprecated spelling. `brigada config` shows each agent's resolved `permission:` and takes the `permission.<harness>/<model>` key in the machine config file. The step ends with how to change the check later: edit `default_check` in `.brigada/project.yaml`, then run `brigada project import`. No check leaves that key out, removing it on a rerun if needed. Init never executes the check. A project's `worker_tools` applies to its Claude workers' work and fix jobs, in place of the agent's `permission=` ([section 8](08-agents.md#8-agents-quota-and-health)).

   On a rerun with an existing `.brigada/project.yaml`, the step is asked again: the prompt defaults to the current `default_check`, and Enter keeps it. That command is marked `current`; when it is also a suggestion it is listed only once. If the project has no check, `no check` is marked `current` and `Check command [-]:` keeps it even when candidates are found. `--check` answers the step without a question; `--check none` and `--check -` both pick no check. With `--yes` or `--probe` init asks nothing and keeps the project file's choice, else the best candidate, else no check.

   Steps 1 and 2 each end with a line saying how to change that choice later.

The `Plan` block then shows:

- `Foreman:`, which names the chosen model and its effort, as `claude/sonnet, effort medium` (no effort suffix when none is recorded). Configured defaults use their resolved names when available, otherwise `CLI default`.
- `Agents (every model of each CLI; the foreman picks the tier per task):`, with each harness, model (and `@high`, for example, when an `--agent` set an effort), family, tier and role. The tier is the model table's unless a `tier.` config key overrides it. The role is `writes code, reviews`, `reviews only` or `foreman only`; a long role wraps within its column. Family labels include `Anthropic`, `OpenAI`, `Moonshot` and `Zhipu (GLM)`.
- `Reviews:`, which counts the review-capable model families and says what reviews do under the effective `review.family`: with `prefer` (the default) and one family they prefer another family and fall back to the same family or the same agent; with `require` they wait for another family.
- `At once:`, with the machine limit and each usable account's cap.
- `Check:`, which names the check and reminds you that init does not run it and that you can edit `.brigada/project.yaml`, or shows `none (work goes straight to review)`.
- `Default branch:`, which names the branch the project records as its default and where it comes from. When an engine is running and knows the project, it is the recorded branch: `develop (recorded for this project)`. Init asks the remote about that branch too, and the line goes on when there is something to say: that the branch will be corrected, or that nothing is corrected and why ([how a wrong one is corrected](#correcting-a-wrong-default-branch)). When the project is known but its branch isn't, as for a project you removed, the line says which branch the remote's HEAD names, and that a recorded branch the remote doesn't have will be corrected to it. Otherwise it is the branch the remote's HEAD names, which a new project records: `master (the remote's HEAD names it; the new project records it)`. With no engine running, init starts none to look, so the line says `no engine is running; a new project records it`, and the same about a recorded branch in case the project is known. When the branch can't be found out, the line shows `main` as a guess ([where the default branch comes from](#where-the-default-branch-comes-from)).
- `What workers may do:`, with a row for each harness that implements. Claude gets `edit files and run commands under permission <mode>`, or `edit files; no commands` for `none`; an agent that still carries a deprecated `tools=` scope keeps `edit files; run only: …`. Codex can edit and run commands inside its sandbox. Kimi, if allowed to implement, can edit and run any command without asking. qwen-code edits files and runs any command without asking. Opencode gets `edit files and run commands under OpenCode's rules for the agent's permission=`.
- `Files in this repository`, which lists each file's state first (`new`, `changes`, `unchanged`, or `left alone`, with its reason after the path), then its path and its purpose. On a first run the list is `.brigada/project.yaml`, the four role files and the ten default skills, plus an `unchanged` row for `.git/info/exclude`, whose line hiding the private Claude Code settings goes only when it is there (below); on a rerun over an older init's leftovers it also names the wiring it strips and the marked operator files it removes (below). Changes to existing files show diffs and keep other settings and comments; new files show full contents only with `--verbose`. Init never commits these files.
- `Push probe:`, on its own line outside the file list: it names the remote and says a scratch ref is pushed to it and deleted, to verify the push path before anything is written (below).
- `In the background:`, with the persistent runner, its log, `brigada stop`, and the engine's exit after 30 idle minutes (not while a release waits for CI).
- `Next:`, the closing text: talk to the foreman with `brigada attach`, send `brigada ask "what you want built"` without a conversation, or give your own coding agent the operator skill with the installation command init prints ([the operator flow](02-attach.md#the-operator-flow)), then watch `brigada status`.

Then, after you confirm (`y` at the prompt, or `--yes`), init:

- probes the push path first, before it writes anything: it pushes a scratch commit to the remote as `refs/brigada/probe/<hex>` — outside your branches, built without touching your HEAD, index or working tree — and deletes it with a second push. The commit carries your machine's git identity (`user.name`/`user.email`; init stops and names the fix if either is unset), and in a repository with no commits yet it is an empty-tree commit. What happens next depends on the remote's answer:
  - the remote answered and refused the push: init fails before anything is written or the runner started, printing the remote's own words and, for a signature it knows, the fix — `marked as read only` means the key or token lacks write access; `GH007` or `private email` means set your noreply `user.email` (or an `includeIf` per remote); `Permission to … denied` means the credential's scope does not include this repository; anything else prints the remote's error as it came;
  - the remote could not be reached at all (a DNS failure, a refused or timed-out connection, a failed TLS handshake — git's own transport error, not the remote's words): init prints a `WARNING:` naming the error and that the push path is unverified, and continues, because init may run offline;
  - the push worked but the delete failed: init prints a `WARNING:` with the surviving ref's full name and the exact command that deletes it (`git push <remote> --delete refs/brigada/probe/<hex>`) and continues. No later init or doctor run reconciles probe refs: a ref left behind stays until you delete it.

  The probe verifies the machine-identity, ambient-credential push path only, not the runner's or the plan-file mirror's distinct identities and credentials: the mirror commits as `brigada <brigada@brigada.invalid>`, the landing clone falls back to `brigada runner <runner@brigada.invalid>` when the host has no identity, and the runner may push with its own configured credentials, so a passing probe does not guarantee that a landing push passes. [`brigada doctor`](14-commands.md#starting) reports the same probe on demand;
- writes **`.brigada/project.yaml`** ([section 6](06-configuring.md#6-configuring-a-project)). The file is yours to commit; brigada never commits anything in your repository and never pushes your work for you — init's one disclosed exception is the scratch-ref probe above, which it pushes and deletes. The write is refused if the file is a symlink or names another repository, and a file that changed after the plan was shown is not overwritten;
- writes the four role files under `.brigada/instructions/` and the default skills under `.brigada/skills/` ([the operator flow](02-attach.md#the-operator-flow)). These are yours to commit as well: the import reads your working copy, the foreman's checkout what is pushed. The operator skill is not among them: init prints the command that installs it and runs nothing ([the operator flow](02-attach.md#the-operator-flow));
- strips brigada's wiring from the repository, unless `--no-wiring`: the `brigada` server in `.mcp.json`, the hooks in private `.claude/settings.local.json` and the legacy brigada hooks in shared `.claude/settings.json`, the `brigada` table in `.codex/config.toml`, `.brigada/foreman.md` and its block in `AGENTS.md` with `CLAUDE.md`'s import section, the old foreman skill, and the `/.claude/settings.local.json` line in git's `info/exclude`. Init writes no harness wiring; only brigada's own entries change, and a file you have not edited comes back byte for byte;
- starts the engine on demand, imports the project file (recording where each value came from, [section 6](06-configuring.md#6-configuring-a-project)), registers the foreman, saves the agent and concurrency choices and starts one detached runner. The answers replace what they cover — an interactive run's questions replace every saved line of each CLI asked about, so declining a CLI removes its lines, while `--agent` replaces the harness and model pairs it names — and every other saved agent line stays in the agents file and the runner serves it, unless `--overwrite-config` is passed. If its agents or concurrency changed, init restarts the runner with the new choices; otherwise it keeps the running one. The restart waits out the runner's running jobs — no job is cut — and `--now` restarts at once instead, cutting them. The runner's log is `runner.log` in the state directory.

### Where the default branch comes from

A project records one default branch: work starts from it and lands on it unless `land_target` names another (section 6). Brigada records it when the project is created, and takes it from the remote: the branch the remote's HEAD names, so `master` or `develop` as well as `main`. Every command that can create a project does this: `brigada init`, in a repository or in a parent folder, `brigada project set`, `brigada project foreman`, `brigada project import`, `brigada agents update --foremen` and `brigada budget --wakes`. They ask with `git ls-remote --symref <remote> HEAD`, with your own SSH command (`GIT_SSH_COMMAND`, `core.sshCommand` or `GIT_SSH`). Git itself never prompts for a credential, `ssh` is told not to either, and the look-up gives up after 20 seconds, also when another SSH program is still waiting. Inside a clone of the repository git runs there, so that clone's own git configuration applies.

When the remote can't be asked, or its HEAD names no branch (a repository with no commits, or a detached HEAD), setup goes on, `main` is recorded, and the command prints a warning that says this is a guess and why.

A command on a project the engine already knows asks no remote and needs no network for this, except `brigada init` inside the repository, which checks the recorded branch.

#### Correcting a wrong default branch

The recorded branch can be wrong: it was a guess, or the remote's branch was renamed since. Run `brigada init` again inside the repository. It corrects the record when the remote answers, doesn't have the recorded branch, and its HEAD names another one. The plan shows the correction before you confirm, `main (recorded for this project); it will be corrected from main to master: …`, and init prints `corrected from main to master` once it is made. `brigada history` keeps both names.

Nothing is corrected, and init says why, when:

- the remote has the recorded branch, but its HEAD names another one. To land elsewhere, set `land_target` (section 6);
- the remote can't be asked, or its HEAD names no branch.

With the record, the correction moves every task based on the old branch that has not landed to the new one. A running or queued sync of the land target ends, its needs-you line goes, and a new sync starts if the land target is still another branch (section 5). A task that was parked because the remote lacked the old branch gets the new base too, but stays parked: it still needs a `land_retry` or a restart.

`land_target` is yours, and init never rewrites it. When it names the missing branch, init warns that the next landing would create that branch again from the new default branch, and says how to clear the setting: `brigada project set land_target=`, or, when the value comes from `.brigada/project.yaml`, remove it there and run `brigada project import`.

No other command corrects the branch. Init in a parent folder only points you to `brigada init` inside the repository.

### Flags

| Flag | Meaning |
|---|---|
| `--repo URL` | Register the given full URL, or a canonical `host[:port]/path` identity when the selected remote is SSH-like; init shows and confirms the identity and transport. |
| `--remote NAME` | Choose a git remote; needed without `origin` when the repo has several remotes and init cannot ask. |
| `--probe` | Print the plan — which names the push probe — and write nothing, push nothing and start nothing. |
| `--verbose` | Also print the full contents of new repository setup files. Diffs for existing files are always shown. |
| `--yes` | Apply the displayed plan without prompting. It does not confirm authentication. `--yes` and `--probe` together are a usage error. |
| `--now` | Restart a running runner at once when its agents or concurrency changed, cutting its running jobs; without it the restart waits out running jobs. |
| `--agent SPEC` | Repeat once per model. The same syntax and defaults as `brigada runner --agent` ([section 8](08-agents.md#8-agents-quota-and-health)): `harness=<h>[,model=<m>][,classes=…][,account=<label>][,quota_scope=<scope>][,agent-file=<path>][,effort=<level>][,permission=<mode>][,read-scope=true|false][,tools=…]` (`tools=` is deprecated for `permission=`). Replaces the worker models questions and Kimi's writing question; the foreman model and effort are still chosen in step 1. Use `classes=review` to keep Kimi reviewing only. |
| `--signed-in HARNESS` | Confirm an installed harness is signed in (repeatable or comma-separated). Local only. |
| `--foreman HARNESS/MODEL[@EFFORT]` | Choose a signed-in Claude, Codex, OpenCode or qwen-code foreman model and effort, for example `claude/sonnet@high`. `H/M` without `@E` skips the model question but still asks for effort in an interactive run. |
| `--parallel N` | Tasks at once (1–64); answers step 3 without a question. |
| `--overwrite-config` | Replace config caps and saved agent lines that already hold another value. Without it init adds only missing cap keys, reports each value it keeps and each one it changes, and keeps the saved agent lines its answers do not replace (those of CLIs an interactive run does not ask about, and harness and model pairs `--agent` does not name); the runner serves those too. |
| `--check CMD` | The default check; answers step 4 without a question. |
| `--tools SCOPE` | Deprecated (use `permission=`). Worker tools in runner `tools=` syntax (`Bash(npm test:*)+Bash(npx jest:*)`, or `none`). An explicit agent `tools=` wins; a `tools.claude/<model>` line in your config file is kept unless you pass `--tools`. |
| `--accept-limited` | Acknowledge fewer than two review families. It matters only under `review.family = require` (reviews then wait for another family); under the default `prefer` init warns and goes on without it. |
| `--no-wiring` | In a repository, a no-op with a note: init writes no harness wiring and, on a rerun, strips no wiring; the legacy operator cleanup ([removing brigada](#removing-brigada-from-a-repository)) still runs. In a parent folder, skip the coordinator's wiring. |
| `--all` | Only in a folder that is not a repository ([section 3](03-several-repositories.md#3-several-repositories)). |
| `--base default\|none` | What a new project's role files hold (default `default`): rules-only files with `instructions_base: default` for the four roles, or with `none` the complete default text in each file. A project that already has role files keeps its setting. Only in a repository ([section 3](03-several-repositories.md#3-several-repositories) for parent folders: it is a usage error there). |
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

The steps are this section's own: step 2 is the sign-in probe above (an opencode that runs on environment keys needs `--signed-in opencode` in step 4's list, for the probe cannot confirm it), step 3 is the probe plan of [without a terminal](#without-a-terminal), and step 4 is the `--yes` apply, whose answers come from the flags of [flags](#flags) because `--yes` asks nothing. The guardrails are init's own rules: it never runs a login command or a model, reads status in memory and never prints or stores it, and writes nothing until the plan is confirmed — by you, through the agent. Once the agent has installed the brigada-operator skill, it works brigada through that skill (section 2): the prompt is only the door. An agent that already carries the skill — a rerun, or an install made with `-g` — needs none of this.

### Changing your setup later

Run `brigada init` again to change the foreman, its effort or the agents. Its questions default to the project's own foreman and effort on the engine (selected and marked `current`, so Enter keeps them and the session), falling back to the saved foreman and effort for a new project or one without a foreman (selected, without `current`), and to the saved choices for whether each CLI had agents, whether Kimi may write code and which OpenCode models were picked. The tasks-at-once step defaults to the saved limit. The check prompt defaults to the existing `.brigada/project.yaml` check, and Enter keeps it. A rerun adds config caps only where the key is absent and keeps the saved agent lines its answers do not replace — the runner keeps serving them — reporting what it keeps; declining a CLI's question removes its saved lines, and `--overwrite-config` replaces them. The role files follow the same rule ([Project instructions](06-configuring.md#project-instructions)): a rerun rewrites a generated file nobody edited, and a role key missing from an existing `instructions:` map stays out — the role runs not configured, the plan says so, and `brigada init --take-default <role>` brings it back. Confirm the plan to apply changes. If the agents or task limit changed, init stops the detached runner and starts it with the new choices.

To change only the foreman, use `brigada project foreman --harness H --model M [--effort E]`. To change the check, edit `.brigada/project.yaml`, then run `brigada project import`.

After a reboot, run `brigada start`. It starts the engine and detached runner using the saved agents and concurrency, without the init questions. It succeeds if the runner is already running; if there are no saved agents, it asks you to run `brigada init` first. If an agents change was left mid-restart — the command that asked for it was interrupted, or the hour a draining restart may take ran out — the old runner still finishes its running jobs and exits; `brigada start` then sees the pending restart, names what it waits for — the running jobs finishing, which `--now` on the agents command cuts — and waits for the exit before starting the next runner with the saved agents as they stand then, so a script calling `brigada start` may block as long as a job runs.

`brigada config` shows the saved agents and runner state, this repository's foreman and every project setting with its provenance, and all machine config-file keys and defaults. Each section says how to change it. A saved agents line with an unknown class is shown flagged, as `brigada agents` shows it, and the rest is printed ([section 8](08-agents.md#models-added-later)). Outside a registered repository it still shows agents and machine settings, with a hint to run inside a repository brigada knows. Project reads start the engine on demand. Use `--state-dir DIR` and `--config PATH` to inspect another setup.

### Updating brigada

Updating brigada means replacing the binary and stopping the old engine. `brigada stop` alone leaves the engine running, and `brigada start` accepts any engine that answers, so an old engine can keep serving beside the new runner: fixes and migrations in the engine do not take effect until the engine is stopped and started again.

1. **If you start the runner yourself with `brigada runner`.** Before installing anything, make sure nothing starts the runner again until the install is done. Do not stop the runner yourself: the stop step stops it once its running jobs have finished (a stop from outside cancels the running jobs). In the start step, start your own runner instead of running `brigada start`, then run `brigada resume`, which also lifts an engine pause you set. The `brigada version` check in the start step applies to you too. If you start the runner with a full path, for example in a service file, use that same path for both commands: `/path/to/brigada resume` and `/path/to/brigada version`. If that shows an old version, the old version may be running now: do the stop and start steps again, and in the install step update this copy, or change the path to the updated one.
2. **Stop the old engine.** Close every `brigada attach` chat and every `brigada top`, then run `brigada stop --engine --drain`. It can take as long as the longest job. If the command is interrupted, brigada stays paused until you run it again and finish the steps, or until `brigada start`. The last line it prints must begin with `engine stopped` or say `no engine running`; otherwise run it again. If it stopped a running engine without printing `engine drained`, it did not wait and running jobs were cut off; `no engine running` without that line is fine.
3. **Install the new version** the way brigada was installed. Until the start step, run no other brigada command, open no coding agent that uses brigada's tools, and let an open one do nothing.
4. **Start the new engine and runner.** Run `brigada start`; it must print `runner started`. Then run `brigada version`. If it shows another version than the one just installed, the install did not replace the brigada that runs. First run `brigada version` again in a new terminal: a shell can remember where it found `brigada` and keep running the old copy although `which -a brigada` already lists the new one first. Only if it is still wrong, look for old copies: `which -a brigada` lists every copy on `PATH`; install again, or update or remove the old copy, until the version is right, and open a new terminal again afterwards. If the first try did not show the new version, repeat the stop and start steps in the terminal that shows it now, and close the older terminals, because they can still call the old copy.
5. **Repeat the stop and start steps** if `brigada start` prints `runner already running`, if a `brigada top` was still open, if another brigada command ran in between, or after an install without the stop step. Someone who already installed the new version without stopping the engine does the stop and start steps now.
6. **What the new version changes.** The store is only migrated forward: an older brigada refuses it afterwards ([COMPATIBILITY](../COMPATIBILITY.md), "The engine's on-disk store"); see [section 10](10-backups.md#10-backups-and-recovery) for a backup. The new `brigada start` refuses a saved agent line with an unknown class: correct the line and run `brigada start` again.

### Stopping

`brigada stop` stops only the detached runner and leaves the engine running. It applies to the whole state directory, not just the current repository. `brigada stop --engine` also stops the engine. To update brigada, which must stop the engine too, see [Updating brigada](#updating-brigada).

Dispatch can also be paused without stopping anything. `brigada pause` pauses the whole engine and `brigada pause --repo URL` one project: no job of the paused scope is leased again, running jobs run to their end, and what they queue next waits. `brigada resume` with the same scope lifts that pause and no other. `brigada stop --engine --drain` builds on it: pause the engine, wait until no job of it is leased or running — naming the jobs it still waits on as it waits — then stop the runner and the engine as `--engine` does. Interrupting that wait stops nothing and leaves the pause in place; `brigada start` later lifts a drain's pause, while a pause you set with `brigada pause` stays yours to lift with `brigada resume`. A pause lifted while the drain waits stops nothing either: it says the pause was lifted and asks you to run the command again. An engine that holds its lock but does not answer its health probe is waited on for a few seconds; still silent, the drain stops nothing and names the engine's pid, and `brigada stop --engine` stops it without waiting for its jobs. `brigada status` prints a `paused:` line per pause — `paused: engine since 2026-11-09T10:00:00.000000000Z (drain); draining: task #3 work (running); 2 queued` — with its scope (the engine, or the project), its start, `(drain)` when `stop --engine --drain` set it, and the jobs still draining (`drained` once none is); the queued jobs of a paused scope are counted there and never listed as `held:` waits. A pause is not a needs-you entry and raises no notification, with one exception: a drain the engine finds abandoned, its pause standing 5 minutes with no job leased or running, adds one needs-you entry of the engine's own and one notification, since a `brigada stop --engine --drain` that died leaves its pause and nothing runs; `brigada start` or `brigada resume` lifts it, and the engine never lifts it itself ([design §8.3](../design/08-dispatcher.md)). `brigada status` marks such a pause on its `paused:` line as `(drain, abandoned)`, and `brigada top` marks its band `abandoned`.

A command a job runs cannot stop, start or pause the engine the job runs under: the job guard refuses it, and a stop from inside a test cannot leave a pause behind. It is a guard against accidents, not a boundary: a worker with a shell runs as you and can unset the mark. See [the job guard](../design/05-workers.md#the-job-guard).

Stop checks the lock before signalling, sends SIGTERM, and waits up to 10 seconds for each process to release its lock. A runner stopped this way cuts the workers and turns it is running and gives their jobs back to the engine, which queues them again at once: the next runner runs them from the start without waiting for their leases to lapse (`--drain` is the stop that cuts nothing). Stop reports failure if a process is still running. It clears stale runner records without signalling their old pids, and succeeds when nothing is running. Neither form starts an engine. Other commands start the engine again on demand; `brigada start` starts the runner again with the saved agents. `brigada config` shows whether it is running. Stop keeps the saved agent choices.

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
- The four role files and ten default skills init wrote (`.brigada/instructions/<role>.md`, `.brigada/skills/<name>/SKILL.md`), only while they are unedited: a file you changed stays and the plan lists it as left alone. Skills you added yourself are never touched.

Other settings and hooks stay. A JSON file is deleted only if removing brigada's entries leaves nothing else in it. `.brigada/project.yaml` stays unless you pass `--delete-config`.

| Flag | Meaning |
|---|---|
| `--yes` | Apply the displayed plan and stop an unused runner without prompting. |
| `--cancel` | Cancel live jobs and unfinished plans, and end a live release, when removing the project. Without it, live work makes removal fail: wait for it to finish or pass `--cancel`. |
| `--delete-config` | Also delete this repository's `.brigada/project.yaml`. |
| `--state-dir DIR`, `--config PATH` | As for every command. |

A live release ([section 5](05-landing.md#releasing-to-the-default-branch)) counts as live work, also while it only waits for CI or for your approval: without `--cancel` the removal fails and names the release with its state and, for a held one, the two commands that decide it, and with it the release ends as `error`.

Removal archives the project, keeping its plans, tasks, stats and history ([section 6](06-configuring.md#6-configuring-a-project)). On success it prints `brigada removed; project history kept.`. If other projects use the runner, it keeps running. Otherwise, if the runner is running, remove asks `stop the runner? [Y/n]`; Enter stops it. `--yes` accepts that too.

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

`brigada engine` and `brigada runner` create the state directory when it does not exist (mode 0700), and leave an existing one's mode and contents as they are.

The socket path is limited to 104 bytes; a state directory that is too deep is refused with a message that says so.

The config file is `~/.config/brigada/config`, or `$XDG_CONFIG_HOME/brigada/config`, or what `--config` names. It is optional ([section 13](13-configuration.md#13-configuration-reference)). The flags `--state-dir` and `--config` go after the command: `brigada status --state-dir DIR`.

[Back to the guide](../GUIDE.md) · [Next: Talking to the foreman: `brigada attach`](02-attach.md)
