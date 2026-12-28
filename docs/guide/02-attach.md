# Talking to the foreman: `brigada attach`

## 2. Talking to the foreman: `brigada attach`

[Back to the guide](../GUIDE.md) · [Previous: Install and `brigada init`](01-install.md) · [Next: Several repositories](03-several-repositories.md)

The foreman is an agent in a session that brigada owns. You talk to it in two ways: `brigada attach` opens a conversation, and `brigada ask` sends one message. While nobody is attached, the engine wakes the foreman on events, in turns with no terminal ("headless" turns).

The chat and the headless turns are one transcript. Your next chat sees everything the foreman did while you were away.

| You want to | Read |
|---|---|
| Talk with the foreman yourself | [Attach](#attach) |
| Let your own coding agent work with the foreman | [The operator flow](#the-operator-flow) |
| Know what the foreman may do | [What the foreman can and cannot do](#what-the-foreman-can-and-cannot-do) |
| Send one message without a conversation | [Ask](#ask) |

### Attach

Run `brigada` (or `brigada attach`) inside the repository. The foreman's own session opens in your terminal, and you talk with it until you leave the CLI.

- **The project** is named by the repository's `origin` URL, or by its sole remote when it has no `origin`.
- **The directory** is the foreman's reading checkout: a clone of your repository that brigada keeps under its state directory ([section 11](11-foreman-harness.md#11-the-foremans-harness)). The repository's own `CLAUDE.md`, `AGENTS.md` and `.claude/` load there as in any clone, except on opencode, which loads none of the repository's own instruction files ([section 11](11-foreman-harness.md#what-differs-between-the-foreman-harnesses)).
- **No foreman yet:** attach tells you the `brigada project foreman` command to run first.
- **One chat at a time.** Only one chat can be attached.
- **A headless turn is running:** attach waits for it to finish. `brigada attach --force` cancels that turn instead.
- **While you are attached**, the engine starts no headless turns. The chat is not charged to the foreman's wake budget; headless wakes are ([section 4](04-while-work-runs.md#the-wake-budget)).
- **A relative `--state-dir` or `state_dir`** is resolved to an absolute path from the directory you call from, before the chat is prepared. The chat runs in another directory and still finds the bridge config and its socket.

#### Another model or effort for one chat

`--model <model>` and `--effort <level>` change this chat only. The session is the same, and the next headless turn uses the project's settings again. The effort level is checked against the foreman's harness.

On `opencode` there are exceptions:

- **The model can stay.** When the foreman has no named model, the session stays on the chat's model (seen on 2.4.2). To avoid this, name a model for the foreman with `brigada project foreman`. An agent for that model must be registered, or the turn waits until one is.
- **The effort may not hold for the whole chat.** Attach then says so in one line before the chat opens. On 2.x, opencode clears the screen when it resumes a chat, so that line may not stay readable (seen on 2.4.2).

| opencode chat | What happens to the effort |
|---|---|
| 2.x | It may reach only the opening message. The chat's footer shows the effort in use, and ctrl+t changes it (seen on 2.4.2). |
| 1.x, resumed | The chat keeps the effort of its last message. |
| 1.x or 2.x, no model named and none found in your opencode config | The effort isn't used. |
| 2.x, brigada is uncertain which default model opencode will choose ([section 8](08-agents.md#effort)) | The effort isn't used. The line names the source that made the default uncertain. |

#### What the foreman sees

The opening prompt carries what piled up while you were away: your waiting messages and the events, such as finished plans, parked tasks and questions. The foreman reads new events through its `events` tool as they arrive.

- The prompt carries up to 48,000 bytes of them: your messages first, then the oldest events. One line says how many wait and from when.
- The foreman reads what the prompt left out through `events` too.
- A headless turn bounds its prompt the same way. It starts the next turn for the rest as soon as it ends.

**An opening prompt that is too big.** Your system may still refuse the prompt as a command-line argument (on Linux one argument holds 131,072 bytes). `brigada attach` then starts no CLI. It prints the size, the system's limit, the harness and the model, and never a piece of the prompt. It releases its hold on the foreman, removes the chat's MCP config and gives back the events the prompt took.

#### When you leave

Leave the CLI as you normally do. The engine records the session id the chat ended on, and the next turn continues that session. Anything the foreman did not read is looked at again for a wake-up.

Some chats end before the foreman read its opening prompt. brigada then keeps the waiting messages and events for the next turn, and attach says so in one line. How it decides depends on how the chat ended. In the rules below, a "tool call" is one the foreman itself makes to brigada.

**The CLI ended with an error.** The messages and events are kept if the foreman made no tool call. The stored session stays as it was in these cases:

- the CLI ran for under 60 seconds;
- on `claude`, after any time, if brigada's bridge never started;
- in a new `opencode` chat, after any time, if you sent nothing in it.

**The CLI ended without an error.** The messages and events are kept in these cases:

| Chat | Kept when | The stored session |
|---|---|---|
| `claude` | brigada's bridge never started, as when you leave at the question whether to trust the folder | stays as it was |
| `claude` | no tool call, and you left within 10 seconds | stays as it was |
| `opencode` 2.x, resumed | no tool call, and you left within 10 seconds | stays as it was |
| `opencode` 1.x, resumed | no tool call, however long the chat ran | becomes the chat's session |
| `opencode`, new | you sent nothing in it, however long it ran | stays as it was |
| `opencode`, new | you sent something, no tool call, and you left within 10 seconds | stays as it was |

A new `opencode` chat is one that resumed no session. brigada judges it by opencode's own session list. If it can't read the list, attach warns, and the messages are kept if the foreman made no tool call.

These rules have side effects:

- **Messages handled twice.** If the foreman answered only in words and you left within 10 seconds, it handles the messages again. On `claude` and in a new `opencode` chat, those seconds of talk are lost.
- **A `claude` bridge that can't start at all** makes a real chat look unread. Its messages come back and its conversation isn't continued.
- **An interrupted opening turn.** If you interrupt it and leave after more than 10 seconds, the messages count as read. This holds on `claude`, in a resumed `opencode` 2.x chat and in a new `opencode` chat.
- **A resumed `opencode` 1.x chat:** afterwards the foreman remembers its answers, not the text of the messages it was shown.
- **`codex`:** an attached chat has no brigada tools, so brigada can't see whether the foreman read the messages. If the chat ends with an error, they always come back, and the foreman may see them twice.

**The session was started over while you chatted.** The chat's id is then not recorded, and attach prints:

```text
brigada: this chat's conversation is not continued: the session was started over while the chat was open (a change of harness, or a rotation)
```

#### The claude chat

The chat is the same session the headless turns resume, so the next turn continues it.

- **Trust prompt.** The first attach shows Claude Code's own "trust this folder" prompt for the foreman's working directory under the state directory. Choose yes.
- **Your MCP servers.** Your own user-scope servers load as in any session of yours.
- **An old `brigada` entry.** If the repository's `.mcp.json` still carries the `brigada` entry of an older init, remove it: rerun `brigada init` or run `brigada remove`. Otherwise the two `brigada` servers clash.

#### The opencode chat

The chat is opencode's own terminal, and it continues the session the headless turns resume.

- On 2.x it opens in opencode's plainer terminal, `opencode mini`, as the agent `brigada`, with the same rules and the same bridge. The full terminal of 2.4.2 refuses `-m`. Without `-m`, it often sends the opening prompt by itself to opencode's own model.
- A resumed chat with no named model keeps the model of the session's last message, not your default.
- `Always allow` in a chat also applies to later turns without a chat. This was seen with reading a `.env` file: opencode stores the answer for the project.

In `mini`, seen on 2.4.2:

- It shows no tool calls unless you set `{"mini":{"tools":"show"}}` in opencode's own `cli.json`, a file brigada never writes. It still shows permission questions and the `question` tool.
- It sends the opening prompt by itself, once and whole, in a fresh chat and a resumed one.

A fresh chat on 1.19.6 also answered the opening prompt by itself, in one run. For a resumed 1.x chat see [Worker tools](08-agents.md#worker-tools-claude).

**The default-model check.** With no model named on 2.x, brigada reads your opencode config before it starts the chat. It reads the file `OPENCODE_CONFIG` names and the global `opencode.json` and `opencode.jsonc`. The global files are in the directory `OPENCODE_CONFIG_DIR` names, or in the platform config directory when it is not set.

| What the files say | What attach does |
|---|---|
| No file supplies a model, and one has invalid JSON or a `model` that is not a string | It refuses before opencode starts and names the file. It never prints the file's contents. |
| No `model` key, or no config at all | It starts the chat, and opencode chooses its own model. |
| brigada cannot read or decide the effective config | It starts the chat. |

- After a refusal, correcting the file is enough. Your waiting messages stay unread.
- Comments, trailing commas and `{env:...}` substitutions are accepted, as opencode accepts them.
- There is no such check with a named model or on opencode 1.x.
- A headless job reads neither your global files nor `OPENCODE_CONFIG` ([section 8](08-agents.md#worker-tools-claude)). Setting `env.opencode.OPENCODE_CONFIG` is refused when brigada loads its config.

**A session opencode no longer has.** On 2.x, opencode opens an empty session, without an error, for a `ses_` id it does not know. So before a foreman turn or `brigada attach` resumes a session, brigada asks for it with `opencode --standalone api get`.

- The session counts as gone only when that call fails with `SessionNotFoundError` naming the same id. The turn or the chat then starts fresh, as after a refused id.
- Everything else resumes as usual: no answer within 5 seconds, another error, an unreadable answer, or a 2.x without `api`.
- Work, fix and review jobs have no such check.
- Known limit: your terminal's environment may move opencode's data directory while the runner's does not. Attach then does not find the foreman's session and starts fresh, and that conversation is not continued.

#### The qwen-code chat

The chat is Qwen Code's own terminal interface, and it continues the session the headless turns resume.

The first attach in the foreman's folder shows the prompt "Do you trust the files in this folder?", once per folder. Answer yes; the answer persists for that folder. Until you answer, the chat loads no MCP servers, so it has no brigada tools, and it blocks hooks. Headless turns do not wait for this answer.

#### The codex chat

The chat is Codex's own terminal interface, with two limits:

- It does not carry brigada's tools.
- Codex does not expose the thread in a form brigada can write back. A later headless turn may start a fresh Codex thread instead of continuing the chat.

### The operator flow

The usual way in is through your own coding agent, the **operator**. Open your agent in the repository and tell it, for example, "ask brigada to fix #12". It sends the request to the foreman, watches the work and reports back to you. Your own conversation with the foreman, [`brigada attach`](#attach), is the other way in.

#### Installing the operator skill

The operator's procedure is the brigada-operator skill. `brigada init` prints the command that installs it, and you run it yourself with the `skills` CLI:

```sh
npx skills add Blackfire-AI/brigada --skill brigada-operator
```

| Option | What it does |
|---|---|
| `--skill` | Picks the one skill to install from the repository. |
| none | Installs for this project: the skill is linked into the agent directories of this repository. |
| `-g` (`--global`) | Installs at user level, for use across projects. |
| `-a` (`--agent`, `*` for all) | Names the agents to link the skill into, when you pick them yourself. |

To hold the skill at the brigada release you run, append the release's tag to the repository as `@<ref>`:

```sh
npx skills add Blackfire-AI/brigada@<ref> --skill brigada-operator
```

`npx skills update` moves an installation forward to the skill's latest version. With `-g` it updates global skills only, with `-p` project skills only.

#### Checking an installed copy

`brigada instructions diff brigada-operator` prints a two-way diff of your installed copy against the skill this brigada ships. When none is installed, it prints the shipped skill whole. It looks for `.claude/skills/brigada-operator/SKILL.md` or `.agents/skills/brigada-operator/SKILL.md` in the repository, then for the same paths under your home.

- **Brigada never manages the copy.** Init never runs the install command, so brigada gains no Node.js dependency and writes no harness configuration. Nothing of brigada's updates or removes an installed copy, and only the `diff` command reads it.
- **`brigada init --take-default brigada-operator`** writes nothing. It prints the `npx skills add` command pinned to this release's tag, or unpinned for a build that is not a release.
- **Copies an older init generated** are different. A rerun of init and `brigada remove` delete `.brigada/operator.md` and `.claude/skills/brigada-operator/SKILL.md` when they carry init's generated header. Any other file at those paths stays.

#### What the operator does

**It asks** with `brigada ask -`. The ask names files and document sections, the build order, tier hints and cooling accounts.

- The foreman and its workers read what is pushed, not the working tree. What an ask cites is pushed first or put in the ask.
- The foreman reads the issues of the project's own repository itself, with `issue_read`, so a bare issue number is often enough.
- The issue text goes into the ask when the issue is elsewhere (another repository or tracker), when the repository is not on GitHub and sets no `tracker` ([section 6](06-configuring.md#6-configuring-a-project)), or when `gh` is not signed in. The number stays as a reference for `Closes` and `Refs` trailers.

**It hears back** through `brigada wait` ([Watching from a script or an agent](04-while-work-runs.md#watching-from-a-script-or-an-agent)).

- It starts `brigada wait` in the background in the same turn as every ask. `brigada ask` returns at once, and the agent is woken only when the watcher exits.
- Each headless turn ends with a report. The operator prints it whole with `brigada report --job N` and relays it to you, questions included.
- It sends your answer or veto with another `brigada ask`.

**It watches** with these commands, while you watch the same work live in `brigada top`:

| Command | What it shows |
|---|---|
| `brigada wait` | the next thing that needs attention |
| `brigada status`, `brigada status --json` | the state of the work |
| `brigada history --task N` | a task's timeline |
| `brigada history --job N` | a job's full verdict |
| `brigada logs --task N` | what the task's latest job did |
| `brigada diff --stat N` | what the task changed |

**It follows a landing.**

- It merges the staging pull request with a merge commit once CI is green. When `land_target` is the default branch and `after_land` is none, there is no pull request to merge.
- It restarts the engine and runner after a brigada upgrade, or when their own code landed in the repository. It does so once nothing pending needs the old behaviour.
- It follows a requested release through the release job ([section 5](05-landing.md#releasing-to-the-default-branch)). It tells you when a release waits for your approval, with both commands. It also tells you how the release settled, which it reads in `brigada history`.

**It recovers** after an outage by asking again: [an ask](#ask) wakes the foreman again.

#### What stays your decision

The operator tells you what waits. It does not approve on its own initiative. These decisions are yours:

- plan approval, land approval and push approval;
- `--and-stop-asking`;
- tags and forge releases;
- the approval or rejection of a held release (any other release to the default branch is the release job's, under `gate_release`, [section 5](05-landing.md#releasing-to-the-default-branch));
- rule changes.

### What the foreman can and cannot do

The foreman reads your code, plans the work and acts on tasks through brigada's tools. It has no tool that approves or rejects a plan, or that passes a gate: those decisions are deliberately yours ([section 7](07-plans.md#gates-and-rules)).

| For | The foreman's tools |
|---|---|
| Plans | `plan_create`, `plan_amend`, `plan_accept` |
| Tasks | `answer`, `task_restart`, `task_cancel`, `task_retire`, `task_commit_message`, `task_wait`, `land_retry` |
| Reading | `status`, `history`, `events`, `issue_read`, `check_log`, `result_read`, `capacity`, `stats` |
| You and retros | `ask_user`, `retro_mark`, `retro_decline` |

brigada enforces its own side whatever the foreman believes:

- The foreman's credential is limited to the one project. It cannot approve or reject plans or touch another project.
- Plans over the approval limit wait for you.
- Checks and reviews run.

If the foreman's account hits its limit, see [section 8](08-agents.md#at-a-vendor-limit).

#### Files, shell and web

The foreman also has file tools. They are read-only on every foreman harness but `qwen-code`. [Scope per harness](08-agents.md#scope-per-harness) lists the exact tools each harness allows and denies.

| Harness | What it can read | Shell, edits and web |
|---|---|---|
| `claude` | `Read`, `Grep` and `Glob`, inside the reading checkout alone; a call anywhere else is refused | denied: the shell, every editing tool and the web tools |
| `opencode` | `read`, `glob`, `grep` and `list`, inside the reading checkout alone | denied, with every other tool but the todo list (`todowrite`) and brigada's own |
| `codex` | any path: the read-only sandbox does not confine reads to the checkout | the sandbox keeps a shell but blocks writes |
| `qwen-code` | any path: brigada does not confine its reads | it has a shell and every editing tool |

A headless turn and an attached chat follow the same rules, with these differences:

- **`claude`, headless:** `--tools` offers only `Read`, `Grep`, `Glob` and `ToolSearch`, so the foreman has no subagents and cannot use your own skills. The agent's `read-scope=false` turns the limit on reads off ([Permissions per agent](08-agents.md#permissions-per-agent)).
- **`claude`, attached:** the chat keeps subagents and skills. The limit on reads always applies and binds the subagents too.
- **`opencode`:** the `question` tool is denied in a headless turn and kept in a chat.
- **`qwen-code`, headless:** the foreman runs with `--dangerously-skip-permissions`, so only its instructions keep it from writing ([section 11](11-foreman-harness.md#11-the-foremans-harness)).
- **`qwen-code`, attached:** the chat runs without that flag, and the CLI asks before an edit or a command as your own settings say.

#### Reading issues

`issue_read` reads an issue or pull request of the project's own repository, never of one the foreman names. The engine fetches it.

- **GitHub:** with your own `gh` login.
- **Gitea:** when the project's `tracker` setting is `gitea` and `tracker_url` names the forge, with the token of the machine key `tracker.<host>.token`. The token never reaches a job, the store, a log or an error.
- **Errors:** the tool says so when the repository is not on GitHub and the project sets no `tracker`, when the tracker is `none`, when `gh` is missing or not logged in, or when the number does not exist. The foreman then asks you for the text.

#### Reading logs, results and history

| Tool | What it reads | How much | It is an error for |
|---|---|---|---|
| `check_log` | a job's check log, inside `<check-log>` data delimiters | the last 16 KB, or a window | a job with no check log |
| `result_read` | a job's stored result, inside `<job-result>` data delimiters: the whole of a worker's answer, or a failed job's `error` | the first 16 KB, or a window | a land, sweep, sync or release job, a project-less job, and a job with no result yet |
| `history` | the timeline; it takes `plan`, `task` and `limit` | `limit` is 1 to 500, default 100 | |

`offset` and `limit` set a window in bytes: 16 KB by default, at most 64 KB a read. A failed check's event names the failing tests first when the output names them, but carries only a short part of the log, so the foreman reads the whole log before it judges a failure.

#### Restarting a task

`task_restart` gives a task parked at `needs_foreman` a fresh attempt, with the foreman's note for its worker. Two options change what it does.

**`stop_running`** also takes a task that is still running:

- A job no runner has picked up is replaced at once.
- A running job is told to stop. It pushes its branch and ends `stalled`. The fresh attempt queues then, and its worktree starts from that branch. A review pushes no branch, so after one the attempt starts from the base.
- The task counts as running until then, but the restart is spent at the call.
- A second restart before the stop completes is refused. Cancelling or retiring the task drops the restart.
- `brigada history` shows the request as `task_stop_requested`.

**`continue_stopped`** is for a task parked by a time-capped or stalled run that pushed work, or by a [check that could not run](07-plans.md#a-check-that-could-not-run):

- The fresh attempt starts from that run's pushed branch instead of the base. For a run the branch guard refused, that is its salvage branch.
- The foreman weighs this by the branch and size that `task_failed` names in `status` and `history`.
- It is refused when the task was parked any other way or the run pushed no work. It cannot be combined with `stop_running`.

The foreman picks by the state of the work:

| Situation | What the foreman uses |
|---|---|
| A run is on a wrong path, and its work is worth keeping | `task_restart` with `stop_running` |
| The task is parked | a plain `task_restart` |
| The task is parked by a stopped run or a check that could not run, with work pushed | `continue_stopped`, if it chooses to keep that work |
| A hint for the next job is enough | a `plan_amend` note |

#### Retrying a landing

`land_retry` queues the landing of a parked task again. It works when the task was parked by a rejected push, an [environment failure](05-landing.md#environment-failures) or a failed land check. The landing goes through the land rule, and every gate applies.

- It answers `queued`, `held`, `stale_base` or `refused`.
- It refuses a task whose landing is already recorded.
- A land check that [could not run](07-plans.md#a-check-that-could-not-run) is an environment failure: retry the landing once the cause is gone. It does not count as a failed check.
- A failed land check qualifies only when `check_log` shows the failure is unrelated to the task's diff, and for up to 3 failures on one approved head.
- A conflict or a real check failure needs `task_restart`.

#### A task that waits for another

`task_wait` links a task parked at `needs_foreman` to the one task of the project it waits for. `waits_on` 0 clears the link. A worker sets the same link with `waits_on` beside its `needs_help` question.

- `status` and `brigada history` show the task as "waiting for task N to land".
- While it waits, the task stays the foreman's and out of your queue.
- When the awaited task lands, or is cancelled, fails or is retired, the engine appends `wait_over` and wakes the foreman. If that turn leaves the task parked, it is handed to you with a fresh `task_unattended`.
- The link ends when the task leaves `needs_foreman`.
- A link that would make a cycle is refused: the awaited task already waits, through its own links, for the parked one, or depends on it.

#### Dropping a task

| Tool | For |
|---|---|
| `task_cancel` | a task that is not done; it is the same drop as an amendment's |
| `task_retire` | tasks that will not land: done work that landed elsewhere or is superseded, parked, failed, held at the land gate, or never run ([section 7](07-plans.md#7-plans-checks-and-reviews)) |

- `task_retire` records its reason verbatim.
- Every cancel is expected to carry a reason, whether by `task_cancel` or by a `plan_amend` cancel entry `{task, reason}`. The reason is recorded verbatim on the task's `task_cancelled_by_amend` event and shown in `brigada history`.
- A cancel without a reason still goes through, recorded as "no reason given".

#### Asking you a question

The foreman records a question for you with `ask_user`. It takes an optional `plan`, the id of the plan the question is about. When that plan belongs to another project, the call is refused and nothing is recorded.

### Ask

Use `brigada ask` for a request you do not need to discuss:

```sh
brigada ask "fix the flaky auth test; the check is: go test ./auth/..."
```

Your words go to the foreman's inbox, and the command returns at once with one line. The line says that the foreman was woken, or why the message waits:

- you are attached;
- a turn is already running, so the message waits for the next one;
- the project has no foreman;
- the foreman is limited;
- the foreman is held because its prompt was too big to start its CLI.

The daily wake budget never holds back your message. A wake that carries it goes ahead even when the budget is spent, and is not charged to it ([section 4](04-while-work-runs.md#the-wake-budget)).

**A message from standard input.** With `-` as the only argument, ask reads the message from there:

```sh
git diff main | brigada ask -
```

**Which project gets it.** `--repo <origin-url>` names the project. Without it, ask takes the project of the working directory's remote, chosen as for [attach](#attach). When there is no such remote (outside a repository, in one with no remote, or in one with several and no `origin`), ask takes the engine's only project. When the engine has several projects, it refuses; `brigada project list` shows their URLs.

#### From your own harness

A plain Claude session can reach the foreman without you leaving it, through the coordinator bridge, `brigada mcp --coordinator`. Add it to your own MCP configuration at user scope:

```sh
claude mcp add --scope user --transport stdio brigada-coordinator -- brigada mcp --coordinator
```

Or write the same entry by hand in `~/.claude.json` under `mcpServers`:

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

- The `brigada` command must be on `PATH`.
- The bridge is opt-in, and it is not repository wiring. `brigada init` does not add it to a repository's `.mcp.json` or to your settings.
- It bears the state directory's client token, so it reaches every project of that engine.
- It carries no foreman credential. It cannot plan or edit, only ask, read and relay your plan decisions, which are yours.

**Sending a message.** The `ask_foreman` tool takes a `repo_url`, as `list_projects` shows it, and the `text`. It works like `brigada ask`: the reply is one line that says the foreman was woken (`waking up`), or that the message is queued for the next turn or waits, and why.

**Answering a parked task.** Two replies work as plain messages. The foreman receives your words as they are and acts on them with its own tools:

- `answer task N: <answer>`
- `restart task N with this note: <note>`

**Reading the outcome.** The reply does not carry the foreman's report. Read that with `status` and `history` after the foreman's turn, which is when the answer or restart shows up in the timeline.

[Back to the guide](../GUIDE.md) · [Previous: Install and `brigada init`](01-install.md) · [Next: Several repositories](03-several-repositories.md)
