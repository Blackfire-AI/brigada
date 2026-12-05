# 13. Engine lifecycle

Single instance (a lock on the store); started by any `brigada` command when not running; shuts down after `idle_minutes` with no live jobs, no attached chat and no open requests; crash or reboot recovery through lease expiry and fencing, then pending foreman wake-ups are re-evaluated.

Start-up runs the §7.1 trailer-landing repair pass first: a landing record the trailer scan wrote whose stored trailer names no approved work of its task is dropped, the task's land rule re-runs, and the repaired ids are logged at info level. Then the reopen pass of §6.2: a plan closed `done` while it still held live work — tasks parked at `needs_foreman`, their dependents waiting to land — returns to active once, its ids logged at info level, so the tools the guards gate read it again; a plan that closed over a dropped false landing reopens here. A failure of either pass fails start-up as the neighbouring recovery calls do.

Start-up runs on a context the caller's cancellation does not reach. A cancel during start-up is observed by the main loop, so it ends as a normal stop: no start-up transaction is rolled back by the caller, and the socket, store and single-instance lock are released without an error.

The main loop never waits on a notifier: the tick's delivery runs off the loop (§10), and the shutdown flush — and the wait on a delivery still in flight — is bounded by a short grace (ten seconds), past which the engine leaves without it and says so in the log.

**Suspension.** The engine and its runners sleep together: a laptop's sleep looks, to the sweep, like minutes or hours of wall clock in a single gap. The sweep therefore measures the wall-clock gap between its own ticks — the engine sweeps on the idle tick and before every call — and when the gap is far past the sweep interval (a few intervals, `suspensionFactor` in the code) it knows the engine itself was suspended.

Then it restarts every wall-clock deadline from the wake instead of acting on it:

- lease expiry,
- the kind's wall-time cap (`last_leased`, the current lease's clock, shifts past the gap, so the sleep never counts against it),
- the runner-stale window,
- attach-hold expiry,
- the queue TTL.

A deadline that lapsed during the gap proves nothing about a runner or a client that slept too. One `engine_suspended` event records the detection, naming the gap.

A tick counts only once the transaction that swept commits — an attempt that rolls back (a busy store at commit, an error later in the same transaction) leaves the gap open, so the retry re-detects the sleep — the engine's write transactions serialize through that commit bookkeeping, so concurrent sweeps behind one suspension detect it once and shift its deadlines once, and the sweep, its retention prune, a job read's sweep and a heartbeat each retry a busy store within their own deadline instead of failing the call — the prune apart from the sweep's maintenance transaction, so a busy prune never re-runs a committed pass. The retry is bounded: a store busy past it still fails the call, and the next tick or beat tries again.

## 13.1 `brigada init`

One step sets a repo up. The GUIDE's §1 describes the questions: the foreman model and effort, worker models, tasks at once, then the check. Init has two phases: it probes and prints what it would do (no writes), then applies on confirmation. Nothing is silent.

1. **Identity.** List the repo's git remotes and normalize the chosen URL to the **canonical repo URL**, the project's name. A single remote is used whatever its name; with several, `origin` is the default. With several and no `origin`, init asks which remote, or `--remote NAME` selects one; non-interactive init needs that flag. A local-only repo with no remote is rejected (product §5 rule 4).

   Scp-like SSH (`git@host:org/repo`), `ssh://` and HTTPS URLs of the same host and path give one project. Userinfo is dropped from the identity; a sanitized SSH user may remain in the stored transport, while passwords and HTTPS tokens are never stored, logged or shown. The host is lowercased; the path is not, because paths can be case-sensitive. One trailing `.git` and trailing slashes are removed. The scheme is dropped, and a port is kept only when it is not the scheme's default, so a non-default SSH port stays a different project from that host's HTTPS URL unless the user confirms they are the same.

   A single-word SSH host is resolved through `ssh -G` using its hostname and port. Init shows the alias, canonical identity and SSH transport and asks for confirmation; `--yes` accepts. If resolution fails or still gives a single-word host, init refuses and names `--repo`.

   `--repo` takes a full transport URL, or a bare canonical identity when the selected remote is SSH-like; the latter builds an SSH transport with selected remote's URL user, except when the identity's path ends in `.git`, which requires a full URL to preserve the remote path. Parent-folder init accepts resolved alias children with `--yes` and otherwise skips them with a `--repo` reason. Other ambiguous forms, including a leading-slash or `~` scp path, are refused with `--repo` as the escape.

   The canonical form is `host[:port]/path`. The engine stores a transport URL alongside the identity, and runners fetch with that transport and their own credentials (§5.1).

2. **Probe harnesses.** Find installed harness CLIs and check whether each is signed in, by the harness's own cheapest status check or by asking the user. Detected login state is local and never goes in the shared file. A binary name proves neither a subscription nor a model family: the family comes from the model an agent is configured with, and the user confirms which models an account serves.

3. **Agents and review families.** With zero usable agents init refuses, starts nothing and writes nothing. It counts distinct model *families* among review-capable agents, not CLIs: two CLIs on one family are one.

   Two families are the recommended setup under `review.family=prefer` (the default), where a review falls back to another agent of the author's family or to the author's own agent, visibly labelled (§7), and are required under `require`, where a review no other family can take parks.

   With fewer than two under `require` it does not report ready. It stops the normal setup with an actionable warning (sign in to a harness of another family, or add a model of one) and continues only on the user's explicit acknowledgement of a **limited setup** (`--accept-limited`). Under `prefer` it prints the same advice as a warning and goes on: reviews take the fallback.

   A setup with one family never disables the family rule (§7): under `require`, reviews it cannot serve are named in `status` and park as designed, and init never presents the limited setup as fully ready; under `prefer` they run on the fallback and are labelled `same_family` or `same_agent`.

4. **Foreman.** Pick the foreman harness and model from the usable agents (it needs headless resume, §4.1). The pick is shown and overridable.

5. **Defaults.** Suggest a default check from the repo's build files (for example `go.mod`, `package.json`, `Cargo.toml`, a Makefile target) and the per-agent `permission` default (§5.2). They are shown, overridable, and never executed during discovery. The check is a repo-relative command (product §5 rule 7). Init suggests the default §5.2 gives the agent's harness and no tool scope of its own; a `permission` the user sets replaces it.

6. **Start.** Start the engine on demand and the runner with the detected agents.

7. **Write the project file, the instructions and the task skills; no wiring.** Init writes no harness wiring: in a repository it writes `.brigada/project.yaml`, the four role instruction files under `.brigada/instructions/` and the default task skills under `.brigada/skills/` (full default text under a marked header with the version and digest, or, for a new project, rules-only role files on `base: default`, §5.9, with `--base none` writing the full text; a rerun rewrites an unedited file and leaves an edited one, printing the three-way diff command; `remove` deletes only unedited ones; §5.9, §5.10) and nothing else.

   The operator procedure ships separately as the canonical `skills/brigada-operator/SKILL.md` (§4), outside the task-skill directory. Init closes with its installation command, `npx skills add Blackfire-AI/brigada --skill brigada-operator`; the user may install it globally with `-g` or from the ref matching the brigada release, and `npx skills update` advances an installation. Init never runs the installer, so brigada gains no Node.js dependency and writes no harness configuration. There is one operator procedure and no generated per-harness copies.

   A rerun, and `brigada remove`, strip the wiring an older init left — the bridge in `.mcp.json`, the hooks in private `.claude/settings.local.json` and the old `brigada hold` hooks in shared `.claude/settings.json`, the `.codex/config.toml` table, `.brigada/foreman.md` with its router block in `AGENTS.md` and `CLAUDE.md`'s import section, and the foreman skill — editing only brigada's own entries, so a file the user never touched comes back byte for byte; the git exclude line for the private settings goes too. They also remove legacy `.brigada/operator.md` and `.claude/skills/brigada-operator/SKILL.md` files carrying init's generated marker, plus the empty legacy skill directory; unmarked user files stay. The externally installed canonical skill is not brigada-managed. `--no-wiring` skips the wiring strip in a repository (in a parent folder it still skips the coordinator's wiring, below), but not the legacy operator cleanup.

   No secret is written to any repo file, and init never commits or pushes work. Its one disclosed exception is the push probe: before writing, init pushes a scratch commit built under the machine's git identity to the remote as `refs/brigada/probe/<hex>` and deletes it again, so it verifies only the machine-identity, ambient-credential push path — not the runner's, the landing clone's or the plan-file mirror's distinct identities and credentials. The runner remains the only path that pushes work.

   **Push probe.** The client probes the push path; the engine never does git (product §5 rule 6). The probe is not part of the file plan, which is pure file edits: the displayed plan names it on its own `Push probe:` line (the remote, a scratch ref pushed and deleted), the confirmation prompt names it, and it runs after the confirmation and before the first write. `--yes` runs it, because it applies the displayed plan; `--probe` pushes nothing and prints the step a confirmed run would perform. Init builds the scratch commit under the machine's git identity (`user.name`/`user.email`; either unset fails init naming the fix) without touching the repository's HEAD, index, working tree or `refs/heads`: a temporary `GIT_INDEX_FILE` read from HEAD's tree, `write-tree`, `commit-tree`. When HEAD is unborn — a repository with a remote and no commits — there is no tree to read, so the probe commits the empty tree instead of failing at `rev-parse`. It pushes the commit as `refs/brigada/probe/<random-hex>` and deletes it with a second push. The probe is remote-agnostic: any remote catches a read-only ambient credential, and only the diagnosis names GitHub's signatures.

   A failed probe push sorts in two. (a) The remote answered and refused — its own `remote:` or `ERROR:` words, a ref it rejected, a credential it turned away: init fails before any file is written or the runner started, printing the remote's verbatim words and the named fix for a known signature (`marked as read only`: the key or token lacks write access; `GH007` or `private email`: set the noreply `user.email`, or an `includeIf` per remote; `Permission to ... denied`: the credential's repository scope; anything else: the verbatim error alone). (b) The remote could not be reached at all — git's own transport error with no remote response (DNS resolution, connection refused or timed out, a TLS handshake): init prints a prominent warning naming the error and that the push path is unverified, and continues, because init may legitimately run offline. The probe returns this classification to its caller: `brigada doctor` (experimental) calls the same function, `runInitPushProbe`, in a registered repository and reports the same outcome among its pre-flight facts — git identity, remote, probe result with the diagnosis table, harness sign-in — exiting 1 on a refusal. One implementation, two surfaces; doctor writes no local files, and its probe pushes and deletes a scratch ref like init's. A failed delete push is a warning, not a failure: init prints the surviving ref's full name and the exact command to delete it (`git push <remote> --delete refs/brigada/probe/<name>`) and continues; no later init or doctor run reconciles probe refs.

   A passing probe is scoped to what it used. It verifies the machine-identity, ambient-credential push path, not the runner's or the mirror's distinct identities and credentials: the plan-file mirror commits as `brigada <brigada@brigada.invalid>` (§6.4), the landing clone keeps the host identity when one is configured and otherwise commits as `brigada runner <runner@brigada.invalid>`, and the runner may push with `GitEnv` credentials distinct from init's ambient environment. A rejection of one of those identities, or a fault only in the runner's credentials, is not caught, so a passing probe does not guarantee that the landing push passes.

### Setup questions

**Tiers, effort and tasks at once.** With tiers (§6.1, §8) the user chooses which models may work: the foreman picks a tier and an effort per task, and the engine picks the agent. The questions are:

1. **The foreman.** After the sign-in probes, a numbered menu of every model the signed-in claude, codex, opencode and qwen-code CLIs list (Claude's aliases, Codex's `debug models` catalog, OpenCode's `provider/model` list, Qwen Code's `--list-models` rows, models of unknown family left out), then its effort: the effort menu, asked once, for the foreman only. Enter picks the first usable resume-capable model, claude before codex before opencode before qwen-code.

   A foreman model whose harness is not used for tasks is registered as an agent with no classes, so it serves foreman turns and nothing else. The runner accepts `classes=none`, and the engine exempts foreman turns from the class filter: the harness-and-model pair is their constraint, so this agent takes no task job.

2. **Workers.** Per installed CLI, the sign-in check; Claude and Codex then ask `Use <cli>'s models for tasks (<models>)? [Y/n]:` in place of a model menu (Enter is yes on the first run; the `Use kimi? [y/N]:` and `Use opencode? [y/N]:` questions are asked when sign-in is unconfirmed): every model the CLI lists with a family brigada can tell becomes an agent at its tier (§8); unknown-family models stay out, because the family drives review routing, and so does a model a newer version of its line in the same listing supersedes (below), unless it is already saved.

   Kimi keeps its writing question. opencode keeps a menu, because its list spans providers, and the menu accepts several numbers. There is no effort question for workers.

3. **Tasks at once.** One number, default `min(4, max(1, cores/2))`, explained with the machine's core count and the per-account caps it implies (§8.1); it becomes `caps.global` and the runner's `--max-parallel`.

4. **The check.**

The plan block gains a tier column in the agents table, the foreman's effort, and an "at once" line with the per-account caps. Every prompt keeps the four parts: what is chosen, why, the valid answers, what Enter does. A rerun defaults to the saved choices.

`--agent` keeps working, once per model, so `--yes` runs name each agent; `--foreman HARNESS/MODEL@EFFORT` and `--parallel N` answer steps 1 and 3 without a question; omitting `@EFFORT` leaves the interactive effort question.

### Runner agents

**The agents file.** Init saves the runner's agents, one `--agent` line each, in `runner/agents` under the state directory; `brigada start` and init's restart read it back through the runner's own `--agent` parser and validation, so a saved line is validated as the runner starts it. `runnerstate` is the one reader and writer: it keeps every line it is given, including comments and lines it does not understand.

Nothing re-reads the CLIs' model lists on its own, so a model a CLI offers later stays unregistered until the user says so.

`brigada agents` (read-only) runs the cheap listings init uses for every harness — the claude, codex and opencode CLIs, kimi's config tables, `qwen --list-models`, and dsh's static list — and prints every offered model as its whole pair, the name a register or a remove takes, each marked registered, not registered, or superseded, with its tier (§8, after any `tier.<harness>/<model>` override) and the account it shares. Superseded means a newer version of the same line is offered or registered, and the newer pair is named whatever the superseded model's own registration is — a full listing hides nothing, where the diff it replaced left such a model out of both its lists. Registered models no whole list shows keep their own section (never claude's, whose alias list is not whole, never kimi's or dsh's, whose lists are not the CLI's catalog, never qwen-code's static fallback, and never from a listing that left out a model of unknown family).

A model is superseded when a newer version of its line is offered by the same CLI or registered: its line is the name with each version taken out — a version segment such as `5`, `6.1` or `v4`, or one glued to a word, such as `qwen3.8` — keeping the provider prefix and the context suffix; versions compare number by number, a release-date segment counts for neither, and a name with no version, such as an alias, is never superseded. `brigada agents` marks such a model superseded and names the newer pair; nothing is removed from the agents file, and a superseded line moves to the newer model only when `brigada agents update` rewrites it on request, or leaves the file only when `brigada agents remove` deletes it.

`brigada agents add <harness>/<model>` appends one line carrying the account its harness's registered agents use, refuses a model already registered, validates the line through the same `resolveRunnerAgents` the runner runs at startup, and restarts a running runner as §5.1 describes (draining, or cutting its jobs with `--now`), so the line is served from that restart; with no runner running, the next `brigada start` serves it. Registration is never automatic, since a new model can spend a paid account.

`brigada agents remove <harness>/<model>` deletes every line that registers the pair, each read the way the runner reads the file at startup — a comment or a line of a newer format stays in the file and registers nothing — and keeps every other line. A pair no line registers is refused, and so is a removal that would leave the runner nothing to serve, both before anything is written, so the file always holds a servable roster. Foremen are the engine's knowledge, so the command asks the engine — started on demand, as `brigada project list` starts it — which projects have their foreman on the pair and, after the removal, names each: that foreman's turns wait until another registered agent offers the pair, however long that takes, or until the foreman is switched to a pair an agent offers (§8.1), which carries a turn that waits. The switch is `brigada project foreman --repo <url> --harness <harness> --model <model>` for a pair an agent offers, on that harness or another, with `--effort <level>` added when the foreman has an effort the target accepts, since a switch typed without it clears the effort. An engine the command cannot reach leaves it pointing at `brigada project list`. The engine learns of the removal at the fresh runner's register, which deletes the agents it no longer advertises, the agent's outcome record going with it. A running runner restarts as §5.1 describes (draining, or cutting its jobs with `--now`); with no runner running, the next `brigada start` serves the remaining lines.

`brigada agents update` applies what `brigada agents` reports as superseded: for each registered agent whose model a newer version of the same line replaces, it rewrites that line in place — same classes, account and effort, only the model changing — and the file keeps every other line, comments and lines the parser does not know included. Every rewrite is validated the way `brigada agents add` validates its line before anything is written, so one refusal fails the whole command with the file untouched — including a newer pair another line already registers; when the new model refuses a saved effort, the line falls back to the CLI's own default effort and says so. The rewrites are offered one by one, `y` applying one, `n`, the default, skipping it, and `a` applying the rest; `--yes` applies every rewrite without asking, and `--dry-run` prints the rewrites, writes no line and restarts nothing. The command also asks the engine — started on demand, as `brigada project list` starts it — which projects have their foreman on the pair a rewrite moves, harness and model both, since one model name can sit on more than one harness, and each rewrite's lines name them, under `--dry-run` too, with the switch, `brigada project foreman --repo <url> --harness <harness> --model <the newer model>`: when no other line or runner offers the old pair once the rewrite lands, that foreman's turns wait until it is switched (§8.1). The printed switch carries `--effort <level>` when the foreman has an effort the newer model accepts and leaves it out otherwise, so that the switch ends where `--foremen` leaves it. An engine the command cannot reach leaves it pointing at `brigada project list`. With `--foremen` every applied rewrite also switches those foremen to the newer model as `brigada project foreman` does, each keeping its effort when the newer model accepts it and otherwise leaving the effort to the CLI's own default, and says so per project, `--dry-run` listing the switches; a switch that fails is reported and leaves the rewrite standing. A running runner restarts as §5.1 describes (draining, or cutting its jobs with `--now`); with no runner running, the next `brigada start` serves the rewritten lines. An upgrade stays on the same line, nothing applies on its own, and the rewritten line carries no pin marker.

`status` and `top` show a hint when the last listing found unregistered models, and when it found registered models a newer version of the same line replaces (`brigada agents update` moves them); one sentence per count, unregistered first, two lines when both. The listing is cached with its time in `runner/models-offered.json`, `status` lists again only when it is missing or older than twelve hours, and `top` reads the cache on every redraw and refreshes a stale one once in the background, so no CLI runs per call.

### Coordinator setup

**Parent folder (the coordinator).** Init in a folder that is not a repo scans only its direct children by default. It does not descend into a repo (submodules are not projects), does not follow symlinks out, and skips hidden directories.

It prints a visible list: path, canonical URL, new or known, and a skip reason (no remote, ambiguous URL, or several remotes without `origin`, which need `--remote` inside that child). The user selects, and only the selection is registered. Two children with the same canonical URL are one project. It wires the coordinator set in the folder's project scope and writes nothing into the child repos. It pushes nothing to their remotes either: the push probe of §13.1 never runs for a child, with or without `--yes`, because one confirmation cannot cover N remotes; init prints one note saying so, and a later `brigada doctor` is the per-project probe.

`brigada init` outside a repository scans the direct children (a symlink, or a `.git` that is a symlink, is listed as skipped and never followed; a directory counts as a repository only when its own top level is itself), prints `path  canonical URL  new|known|unknown (engine not running)` or `skipped: <reason>`, and registers what the user picks at the prompt (`1,3`, `all`, blank for none) or everything new with `--all`. A second child with a canonical URL already seen is a duplicate, not a second project.

New projects take the foreman of `--foreman harness/model`, else that of a project the engine already has; with neither, init refuses before writing.

It writes the folder's `.mcp.json` entry `brigada-coordinator` (`brigada mcp --coordinator`, additive and idempotent, a damaged file left alone) and the brigada-owned skill `.claude/skills/brigada-coordinator/SKILL.md` (coordinator instructions, `foreman.CoordinatorInstructionsVersion`, golden-tested).

It adds no hook and no permission entry, so `plan_approve` and `plan_reject` stay on the harness's own "ask". It starts no runner: agents and a default check come from `brigada init` inside a repository.

### Repository configuration

**`.brigada/project.yaml`.** The portable, versioned, shareable repository configuration, committed by the user so it travels to colleagues and machines. The cost: one brigada-owned file in the user's repo.

Only nonsecret repo-level intent goes in it: the canonical repo identity, the default check, the worker-tool policy, the `instructions` map (repo-relative paths to the project's text per role, read by the client at import; `instructions_file` is its 1.0 alias for the worker text, §5.9), the `instructions_base` map (per role `default` or `none`, whether the role's text builds on the shipped default, §5.9), `skills_dir` (§5.10), and project defaults and preferences. Accounts, credentials and tokens, local executable and state paths, detected login state and machine overrides never do; they stay local.

Init writes it additively and reviewably (a new file, or a diff the user approves) and never commits or pushes it — the push probe of §13.1 is the one exception, a scratch ref pushed to and deleted from the remote. The client reads the file and sends its content over the API, so the engine never reads a repo path (product §5 rule 6).

Schema 1 of the file holds `schema: 1`, `repo` (the canonical identity, written in canonical form and checked against the selected remote), `default_check`, `worker_tools` (the deprecated `tools=` spelling, an alias of the per-agent `permission=` of §5.2, kept through schema 1 and removed no earlier than the next major version), `approval_max_tasks`, `approval_budget`, `approval_classes`, `approval_protected_paths`, `approval_tool_grants`, the gates and land rules of §6.3 (`gate_plan`, `gate_land`, `gate_push`, `approval_tiers`, `approval_restarted`, `land_target`, `after_land` — stored, shown and enforced: `gate_plan: ask` holds every plan at the plan gate, the land-gate rules hold a task's landing, the land job obeys `gate_push` and runs `after_land`, §7.1), `land_ready` (a repo-relative command path inside the repository — stored, shown and enforced: the land job runs it as the land gate and the push phase runs it again before pushing, §6.3, §7.1), the environment step's `setup`, `setup_cache_key_files` and `setup_timeout_minutes` (§5.7), the default `extra_repos` (§5.8), the foreman's `foreman_rotate_tokens` (§4.2), the plan-file mirror's `plan_files` and `plan_file_branch` (§6.4), the retro offer's `retro_min_tasks` (§14.1), `branch_retention_days` (a whole number of days, default 7; 0 deletes immediately, §13.2), the role instructions map `instructions` with the 1.0 alias `instructions_file` of its `worker` entry (both present is refused naming both, §5.9), the `instructions_base` map (per role `default` or `none`, §5.9; stored, recorded on each task and placed in the prompts), and `skills_dir` (§5.10), and nothing else; an unknown key or schema version is refused with the key named.

The retro key `retro_min_tasks` is a schema 1 key: a whole number, default 0, the count of flagged tasks no retro has taken at which a closing plan makes an offer (§6.3, §14.1), 0 or a negative value making none. It is imported and shown like the other settings.

The batch-landing key `land_batch_max` is a schema 1 key: an integer from 1 to 20, default 5, the most members one land job lands (§6.3, §7.1); with 1 brigada lands one task per land job. It is imported and shown like the other land settings.

`brigada project import [--repo URL] [--file PATH] [--yes]` reads the file in the client and sends its bytes; the store records the hash of the last import and, per key, the value it set. A key whose stored value is still that import's counts as imported; any other stored value is a local override, and `project set` always makes a key local. `project show` prints `(default)`, `(set)` for a local override, or `(imported <hash>)`. A role text or skill a landed retro stored prints `(retro <commit>)`, the commit cut to 12 characters as an import's hash is (§14.4), in `project show` and in `status`.

`status` flags a file whose hash differs from the last import, reading the file in the client and changing nothing.

The store holds the *effective runtime settings*, each with its provenance. Precedence, highest first:

- a local override the user set on this machine;
- the last imported file value;
- the built-in default.

Detected suggestions only propose.

Import is explicit (init, or a sync command), never a side effect of `git pull`, and `status` flags a file that differs from the store.

On import, a file change over a store value that is still the previous import's applies. A store value a landed retro wrote counts as an import's (§14.4), except that a file still holding the text the retro replaced, in a working copy that does not have the retro's commit, is behind the retro: it changes nothing, and the import and `status` say `behind retro <commit>`. Over a local override it does not: the conflict is shown with both values for the user to resolve. A file against a hand-set store value on first import shows the diff and asks.

An unknown schema version is refused. Neither the file nor the store wins silently, and the engine never writes the file back after init.

## 13.2 Pruning finished task branches

**The task-branch family.** A result branch pushed by the runner sits in one reserved family under `brigada/`:

- `brigada/task-<id>` — a task's first attempt. `jobBranchTx` (`internal/engine/lease.go`) names it for a task that has spent no restart; `taskBranch` (`internal/runner/workspace.go`) falls back to it when a grant names no branch.
- `brigada/task-<id>-a<n>` — a re-leased attempt. `taskBranch` names it when the grant names no branch and the attempt is past the first.
- `brigada/task-<id>-r<n>` — the task's n-th restart round. `jobBranchTx` counts the task's restart jobs, this one included, and names it so each restart works on a branch no earlier attempt pushed to.
- `<branch>-salvage-<jobid>` — the edits a failed run left, saved by the runner (`jobRun`, `internal/runner/jobrun.go`) on top of the job's own branch. A task's salvage refs carry the same prefix as its result branch (`brigada/task-<id>-r<n>-salvage-<jobid>`, for example).

**The matcher.** `ParseTaskBranchRef` in `internal/engine/taskbranch.go`, beside `jobBranchTx`, is the family's one parser: it maps a branch name to the task id, the suffix (empty for the first attempt, otherwise `-a<n>`, `-r<n>`, or the salvage part) and whether the name is a task branch at all. The land job's diff-base rule reads a dependency's task id through it, and it recognizes the salvage form. Only the exact forms above are mapped: the plans branch, the land target, the default branch and a user's branch return false.

**Enumerating a family.** Neither the runner's land job nor the sweep derives branch names from a task id: the attempt suffix of an old re-lease is not in the store, and a salvage ref names its job. Both enumerate the remote's `refs/heads` with `git ls-remote` and keep the branches the matcher maps to the task id being pruned. A task's family is whatever the remote holds for it.

**When branches are pruned.** Three hooks, in order:

1. **Land time.** The runner deletes the landed task's whole family immediately after its push to the target succeeds. A deletion that fails is logged and never fails the landing: the push landed the task, and the next sweep tries again. A landing that waits at the push gate, or is left to the user under `gate_push = never`, is pruned by the sweep once its landing record exists.
2. **Terminal-state window.** A cancelled or retired task's family becomes deletable once `branch_retention_days` have passed since the task settled; 0 makes it deletable at once. The engine sets `settled_at` on every transition to `cancelled` or `retired`, and the window is `settled_at + branch_retention_days`. The start-time sweep below deletes them once the window has passed. A landed task needs no window: its landings row is the mark.
3. **Engine-start reconcile sweep.** At start the engine computes, from the store alone, each project's deletable task ids: every task with a landings row, and every cancelled or retired task past its window. It queues one internal sweep job for each project with at least one such id, shaped like the land job — no worker and no agent, leased by a runner that advertises git for the project's repo — with the deletable ids in its grant. The runner lists the remote's branches with `git ls-remote`, keeps those the matcher maps to a deletable id, and deletes them with `git push --delete`, one ref per push so one refusal does not hold back the others. A deletion failure, or a runner without credentials for the remote, is logged and left for the next engine start's sweep.

**Credentials stay with the runner.** The sweep runs with the runner's own git credentials, as every push does (`internal/runner/workspace.go`). The engine process never needs the remote's push credentials; its only push is the plan-file mirror (`internal/engine/planmirror.go`), which is best-effort. This is what lets a scheduled sweep sit in the store until a runner can execute it.

**The gap it closes.** A landing whose push succeeded and whose branch deletion was then lost still has its landings row; a cancel or retire whose transition happened while the engine was down still has its `settled_at`. The next engine start queues both again, so a crash between the landing and the deletion leaves no branch behind forever.

**The retention setting.** `branch_retention_days` is a project setting in `.brigada/project.yaml` (stored in the project's `settings` JSON), a whole number of days. It defaults to 7 and means delete immediately at 0. It applies to cancelled and retired tasks only.

**Safety rails.** The land-time hook and the sweep delete only the refs the matcher returns for a task in the deletable set. They make no name test of their own. The matcher recognizes only the family's exact forms, so the land target, the plans branch (`brigada/plans` or the project's `plan_file_branch`), the default branch and a user's branch are never deleted. A task in any other state — failed, running, done without a landing record, cancelled or retired inside its window — is not deletable and its branches stay.
