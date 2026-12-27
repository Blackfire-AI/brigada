# brigada: product brief

brigada is a local-first orchestrator for the AI coding agents you already pay for. Terms are defined in [glossary.md](glossary.md). The contract is [design.md](design.md); where this brief and the design disagree, the design wins until amended.

## 1. One line

**Talk to a foreman. It splits your work into tasks, gives each one to the AI agent that does that kind of task best on your repo, checks and cross-reviews the result, and learns from every outcome.**

## 2. Who it's for and their pain

A developer who pays for two or more AI coding subscriptions (Claude, Codex, Gemini, Kimi, GLM, …). Left alone, they are the foreman themselves:

1. They split work into agent-sized tasks by hand.
2. They pick an agent per task by gut feel, and switch CLIs when one hits its 5-hour or weekly limit.
3. They babysit the agent: rerun it, paste errors back, decide when to give up.
4. They don't know which agent is actually best on *their* repo for *this* kind of task.
5. Agents say "done" without running the tests, and nobody from another model family reviews the change (brigada prefers another family, `review.family=prefer`, and requires one with `review.family=require`).

## 3. What it does

**The user's role, as the product's stance:** the user is not a gate; the user is the person who defines the rules. Brigada runs the whole loop — plan, work, check, review, land, push. The user writes rules about the change: which paths are protected, which tier may not land unheard, what a spent restart means, what a change may cost. The engine holds a plan or a task only when a rule names it. When a rule holds something, the user's answer can also change the rule, so the same question is not asked twice. The foreman never asks the user what a rule already decides; it asks only intent or product questions no rule answers. Stop and cancel stay the user's, at any time, on the whole engine or on any plan or task, and pause on the whole engine or one project.

**Three participants.** The **user** writes the rules and decides at the gates: approves plans, landings and pushes, changes rules, requests releases, cuts tags and forge releases, and can stop or cancel anything, and pause dispatch — the whole engine or one project — beside stop and cancel. The **operator agent** is the user's own coding agent, outside brigada: its cross-harness Agent Skill takes a request from spec through implementation, watching, independent verification and every follow-up to landing; it passes requests to the foreman with `brigada ask`, watches with `status`, `history` and `diff`, verifies the result against every acceptance criterion and the original user scenario, merges the staging pull request once its CI is green (a project that lands on the default branch with `after_land` none has none to merge), and restarts the engine and runner after a brigada upgrade or when their code lands in the repository; it relays the foreman's report to the user and sends the user's answer back with another `brigada ask`; the only thing it approves is a plan the user delegates to it in chat. The **foreman** is brigada's own agent: it plans, answers workers and re-plans, and asks the user only what no rule decides; it has no tool to pass a gate or land anything.

**The foreman is the main feature.** You talk to it; it resolves everything else and asks you only when it needs a decision. It is the only persistent agent.

**Areas carry durable care.** Each area owns repository paths, standards skills and curated context. The foreman routes the standards and context into tasks, and the reviewer checks them before landing, giving each part of the repository the continuity that standing roles failed to provide ([design.md](design.md) §20). A token should end up in a diff or a standards/context line; everything else is overhead.

1. **Understands** your ask in conversation and asks back when it's unclear.
2. **Plans:** splits the ask into a **task graph**. Each task has a spec, a **check** command, a class (implement, review or answer — a closed list, see the [table of task classes](GUIDE.md#7-plans-checks-and-reviews)), its dependencies, a **tier** — how heavy a model it needs — and an **effort** — how hard that model should think. The plan is also written into the repo as a file, so it survives the loss of the engine store and can be read and reviewed like code ([design.md](design.md) §6.4).
3. **Confirms** the plan with you **only where your rules say so** ([design.md](design.md) §6.3): a plan with more tasks than you allow, a class outside your list, a path you protect, a check other than the project's default or a repository outside the project's default waits for you, and with `gate_plan=ask` every plan does; every other plan starts on its own, and a plan whose spend passes your budget holds its new jobs.
4. **Dispatches** each task to an eligible agent chosen by sampling: each agent's measured record for that class on this repo, weighed against its configured cost, among agents with quota left and healthy. With no record yet (a new user or repo) the draws are wide, so every agent gets tried, and `stats` shows how confident each number is. The foreman says per task how heavy a model it needs (light, standard or heavy) and how hard it should think; the engine samples a model of that tier among the CLIs you allowed, by record weighed against cost, never leaving the tier by choice. A failed task first retries at a higher effort, then climbs a tier ([design.md](design.md) §6.1, §8).
5. **Runs** the agent's official CLI headless in its own git worktree, signed in with your account.
6. **Checks** the work by running the task's check, never trusting "done".
7. **Reviews** every change independently, using a model from another family when available (`review.family=prefer`, the default; required with `review.family=require`). Review catches real problems even after work passes its check, and cross-family routing spreads the work across subscriptions so a review does not wait on or spend the author's quota. Fix rounds are capped.
8. **Handles failures:** retries at a higher effort, then a higher tier, moves the task to another agent, or parks it for the foreman, which re-plans, splits it, or asks you.
9. **Lands** each approved task onto your branch as soon as its dependencies are landed, reruns your check on the result — unless the result is the very tree your check already passed on — and pushes ([design.md](design.md) §7.1): the mechanical end of the loop is brigada's, and you stop it only with a rule, at the plan, the landing or the push ([design.md](design.md) §6.3). A task that your rules hold or a check that fails on the landed result is never resolved by a rule: it waits for you or goes back to the foreman; a conflict goes back to the task's author for a conflict round, and reaches the foreman only once its rounds are spent.
10. **Reports** progress and results: what landed, what waits at a gate, what needs you. You can **stop or cancel** a plan or a task at any time, and **pause** dispatch — the whole engine or one project — beside stop and cancel.
11. **Learns:** every outcome feeds the record, so the next pick is better. `brigada stats` shows who wins where. The project's own texts learn too: once you set `retro_min_tasks`, a plan that closes with enough tasks that went badly offers the foreman a retro, one task that rewrites the role instructions and skills from the record of those tasks, checked, reviewed and landed like any change, so the next worker is told what the last ones had to find out ([design.md](design.md) §14).

**The loop is brigada's; the stops are yours.** Every step the check and the review (cross-family when available, `review.family=prefer`; required with `review.family=require`) have already decided — landing, the check on the result, the push — runs without you. You decide where the loop waits by writing rules into the project file, and the defaults let the loop run: a plan waits only when it trips a rule, and landing and the push are automatic until a gate or a rule you set holds them. A gate is enforced by the engine, never by the foreman, which has no tool to pass one.

## 4. How it's built

```
 you ⇄ foreman (an agent session: an official CLI + brigada's tools)
            │ tool calls (MCP)
            ▼
 engine (code, no LLM): task graph · job store and leases · dispatcher · quota · outcome store · review policy · caps
            │ lease / heartbeat / result
            ▼
 runner: worktree → agent CLI headless → check → branch
```

- **The foreman is an agent, not our own model loop.** It runs in an official CLI session (configurable: claude, codex, …) with brigada's MCP tools and foreman instructions — a brigada-owned session: the engine wakes it headless when work needs judgment, and you talk to it with `brigada attach`; the chat and the headless turns are one transcript. The headless foreman is a worker, as every task agent is: an instance of a headless harness plus a model, on the same machinery, differing only in its instructions, permissions and lifecycle. Its turns run in a reading checkout of your repository under brigada's state directory. A headless turn runs in that checkout on brigada's own flags and settings (the agent's `permission=` does not set the foreman's scope), explicitly configured values (`env.<harness>.<VAR>`, an ambient or configured `OPENCODE_CONFIG_CONTENT`) and your sign-in, with none of your personal harness configuration, plugins, hooks, instructions or settings loading (claude on macOS without a sign-in token excepted, where yours still load); an attached chat keeps your own harness config, so the conversation feels like your own session. A coordinator session in a parent folder can also watch several projects through the coordinator bridge, `brigada mcp --coordinator` ([design.md](design.md) §4.2, §4.6, §13.1).
- **The engine does the mechanics in code:** who is eligible, healthy and has quota; leases and fencing; caps and budgets; the outcome record; review routing. The foreman decides; the engine enforces.
- **No state lives only in the foreman's session.** The plan, tasks, decisions, pending questions and outcomes are in the engine store (and the plan also in the repo), so a foreman session can end, crash or resume without losing work. Acceptance test: kill the foreman mid-plan; a fresh session rebuilds the plan, in-flight tasks and open questions from engine tools alone.
- **You choose the foreman's harness and model** (claude, codex, opencode or qwen-code), e.g. Claude Code with a given model and effort, settable per project. For the workers you choose only which CLIs may run tasks and how many tasks run at once; brigada offers every model those CLIs list whose family it can tell (a model of unknown family stays out, and a model a CLI offers later waits for `brigada agents add`), and the foreman chooses the tier and effort per task ([design.md](design.md) §13.1). **When it hits its subscription limit, brigada notifies you and you decide:** wait for the reset, switch the foreman to another harness or model (the new session rebuilds everything from the engine, per the test above), or let approved plans continue without it. Without any foreman, the plain commands still work: `brigada status`, `stats`, `cancel`, and approved plans keep running.

## 5. Local first, remote-ready

**Local:** client, engine and runner on one machine. The engine is a background process that `brigada` starts on demand, because tasks run for many minutes after the conversation ends. It runs as a single instance (a lock on its store), shuts down when idle (unless a release waits for CI), and recovers from a crash or reboot through the lease protocol: leases expire, fencing holds, capped retries resume.

**Remote is in the backlog,** but the local version is built for it from day one, so remote later is a deployment change, not a rewrite. The rules:

1. API callers (the CLI, the foreman's MCP tools, other harnesses) talk to the engine **only through its API**, never the store directly, even on localhost.
2. Runners talk to the engine **only through the lease protocol** (lease, heartbeat, complete). The local runner is just a runner on the same host.
3. **Tokens from day one,** even locally: a client token and a runner token. A token authenticates its caller; approving a landing or a push is your act, and approving a plan is yours too; the foreman's token cannot make it ([design.md](design.md) §12.2).
4. **No host-local assumptions in task data:** repos are identified by URL plus ref, not by laptop paths; results are pushed branches, not files on disk. A task's repo must have a remote to fetch from and push to; a local-only repo is rejected with a clear error.
5. **Runners register and advertise their adapters.** The dispatcher picks only from that registry; health and quota attach to it. A remote runner joins without touching dispatch.
6. **Runners materialize their own workspace:** clone or fetch from the repo URL with their own git credentials, push result branches to the remote, and send check logs with the lease-complete call. Never an engine-side checkout path or a shared disk.
7. **Checks are host-independent:** a repo-relative command whose environment comes from the repo, never a laptop path or tool, because every check is recorded as task data.
8. The engine's state is self-contained (one SQLite file plus its config), so it can move to a server.

**One core, many deployments.** This repo is the core. Anything specific to one deployment (a particular forge, home servers, a chat product's own API) stays in that deployment or in a plugin, never here. Operator contact is `ask`, `wait`, `status` and `attach`; a release is requested by the user. That is the whole contact surface. Kept out: the merge gate, bot forks, the egress proxy, worker images, implementer governance.

Remote later means: the engine on a server; runners on any host with logged-in CLIs; `brigada --server …` from any device; then GitHub issues as a source and notifications.

## 6. Scope

In:

- the foreman as an agent in a brigada-owned session: `brigada attach` for the conversation, headless turns while nobody is attached — conversation, plan with dependencies, confirm above a limit, dispatch, watch, failure handling, stop and cancel, report;
- the coordinator bridge over several projects (`brigada mcp --coordinator`);
- `brigada init`, which sets a repo up in one step;
- landing as a job ([design.md](design.md) §7.1): each approved task is squashed onto the target branch by a runner, the project's check reruns on the result, and the push follows or waits according to your rules; `brigada land` stays as the hand-driven form, which stops before any push;
- gates and rules in `.brigada/project.yaml` ([design.md](design.md) §6.3): where the loop waits for you, at the plan, the landing or the push;
- tiers and effort per task, with the escalation ladder (effort, then tier) and cost-weighted dispatch;
- local notifications: an OS notification plus a "needs you" queue in `brigada status` (for the foreman's limit, plan approval, questions);
- `brigada review --branch <x>` without the foreman (the author's family from the job record or the `Co-Authored-By` trailer): it seeds the record and shows value on its own;
- the engine and a local runner;
- adapters for Claude Code, Codex, Kimi and opencode, plus experimental adapters for dsh (whose jobs brigada refuses until a verified isolation mechanism exists) and qwen-code ([GUIDE](guide/08-agents.md#dsh-experimental), [COMPATIBILITY](COMPATIBILITY.md)) (Gemini has no adapter);
- check and review, by another family when available (`review.family=prefer`; required with `review.family=require`);
- the outcome record and `brigada stats`;
- quota learned from the CLIs' own limit errors: an account that hits its limit cools until the reset time;
- an MCP bridge so other harnesses can call brigada.

**What local gives up:** worktrees instead of containers, so a review is kept read-only by the runner discarding its tree, not by a read-only mount or a harness permission scope. What an agent may do comes from the `permission=` brigada passes per agent (which does not set a foreman turn's scope), brigada's own flags and settings, and the values you configure explicitly (`env.<harness>.<VAR>`, `OPENCODE_CONFIG_CONTENT`); a headless job loads none of your personal harness configuration (claude on macOS without a sign-in token excepted), while an attached chat keeps yours. brigada's invariants live in its structure — the runner alone commits, pushes and lands, a review's tree is discarded, the foreman's reading checkout is reset before every turn ([design.md](design.md) §5.2, §5.7). There's no per-job credential injection or egress restriction, and checks run as the user, in their account, without their forge, cloud and model sign-in credentials. No worse than running the CLI by hand, and said plainly in the docs.

Backlog:

- remote engine and runners;
- GitHub issues as a source, notifications;
- a web UI, containers, pull requests as the landing target (landing pushes a branch; a forge's merge flow stays in a deployment, §5);
- multi-lens review: separate review jobs for security, performance and tests, their verdicts merged;
- the Gemini adapter.

## 7. Alternatives and position

brigada is a standalone tool beside your own harness session: not a board, and not an engine for one.

| Alternative | What's missing for this user |
|---|---|
| Orchestrator.inc (13k★, Go, Apache-2.0): orchestrator, workers, 27+ harnesses, kanban | you pick the agent per task; no outcome or quota routing; desktop app; telemetry on by default |
| Multica (52k★): board, agents as teammates, remote runtimes | no routing, checks or cross-review; its license restricts embedding |
| Claude Code Projects, Codex cloud | one vendor each, cloud |
| Claude Code agent teams (experimental): a lead session, teammates, a shared task list, a mailbox; local | interactive only (no teammates in headless mode); one team per session with a fixed lead, in-process teammates not restored on resume; the lead approves teammates' plans without the user; single vendor; no outcome routing, no checks it runs itself, no cross-family review. A neighbour, not a substitute: it can't run inside brigada's headless workers |
| Gas Town, Symphony, vibe-kanban, claude-squad | orchestration without outcome routing |
| CodexBar (22k★) | shows quota only; brigada does not read it |

**Edge:** a foreman that routes by measured outcomes, runs checks, and runs independent review by another family when available (`review.family=prefer`; required with `review.family=require`) to catch problems beyond the check and spread review work across subscriptions; it works headless and sends no telemetry. No tool in this landscape routes by per-repo outcomes.

## 8. Terms of use

- Official CLIs only, unmodified, signed in by the user through the vendor's own flow. Anthropic's Claude Code legal page ("Authentication and credential use") allows an end user to sign in to the unmodified binary with their own subscription, including where it is hosted. Recheck every vendor's terms before launch.
- No credential pooling; accounts are yours, one login each, and a rate-limited account hands work to another configured one; no reselling, no telemetry: the store, transcripts and outcome record stay on your machine (or your server, later), and [TERMS.md](TERMS.md) rule 7 lists what does leave it.
- No API-key mode per adapter is built; the fallback is a CLI set up for API-key use the way its vendor documents ([TERMS](TERMS.md#api-key-fallback)).

## 9. Stack

**Go**, one binary, SQLite. CLI adapters may be copied from Orchestrator.inc (Apache-2.0) with attribution.

## 10. Validation and metric

- A quiet public release with a few users, then the launch posts: a 30-second demo (the foreman splitting a real ask, plus `brigada stats`) and a problem post (HN, r/ClaudeAI, r/LocalLLaMA).
- Dogfood gate: continue past the smallest version only if the maintainers use it daily for their own repo work.
- Metric: weekly active installs, and repos with 50+ recorded outcomes.

## 11. Risks

| Risk | Mitigation |
|---|---|
| The foreman splits work badly | the plan gate's rules (a size limit, classes, protected paths); the planner's own outcomes are recorded; re-planning when a task fails |
| A bad change lands on your branch without you | the check and the review (another family when available, `review.family=prefer`; required with `review.family=require`) before landing, the check again on the landed result, the push gate (`auto` by default), protected paths and tiers that hold a landing for you, a staging target branch as a setting; nothing is force-pushed and a landing never resolves a conflict |
| The foreman's subscription hits its limit | you're notified and decide (wait, switch harness or model, or continue without it); plain commands and approved plans work without it |
| No outcome data on a fresh install | defaults plus wide draws from a thin record, confidence shown in `stats`; standalone `review` seeds the record |
| Scope: foreman plus engine plus adapters | phase it: one task end to end first, then plans with dependencies, then failure handling and re-planning |
| Vendor terms on headless subscription use change | official CLIs, own accounts; the API-key fallback of [TERMS](TERMS.md#api-key-fallback), a CLI set up for API-key use (no per-adapter API-key mode is built) |
| Untrusted repo content runs with your logins | document it; containers later |
| The local design blocks remote later | the §5 rules, checked in every design review |

## 12. Open questions

1. Tiers and effort ([design.md](design.md) §16 item 12): the tier table as vendors rename models, and whether the effort levels reach a CLI's extremes.
