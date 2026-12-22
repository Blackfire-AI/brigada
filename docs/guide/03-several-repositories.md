# Several repositories

## 3. Several repositories

[Back to the guide](../GUIDE.md) · [Previous: Talking to the foreman: `brigada attach`](02-attach.md) · [Next: While work runs](04-while-work-runs.md)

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
- shows the default branch of each known project, and of each one you picked the branch its remote's HEAD names, which the new project records ([where it comes from](01-install.md#where-the-default-branch-comes-from));
- corrects no recorded default branch: when a child's project is already known, a removed one included, it prints once that its default branch is checked by running `brigada init` inside that repository;
- writes nothing into the child repositories, and pushes nothing to their remotes: the push probe of a single-repository init does not run here, with or without `--yes`, because one confirmation cannot cover several remotes. Init prints a note saying so; run [`brigada doctor`](14-commands.md#starting) in a registered repository to probe one project at a time;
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
- `plan_approve` and `plan_reject`: your decision on a plan over the approval limit, naming the project, the plan id and the **plan version you were shown**. A plan amended since is refused, and the coordinator must read `status` and show you the plan again. `plan_approve` also takes `and_stop_asking`, which changes the rule that held the plan the way `brigada project set` would, except a growth hold, which it releases with no setting change ([section 7](07-plans.md#gates-and-rules)). The coordinator is told to call them only after you said an explicit yes or no in the chat; "awaiting approval" is never a reason to approve.

The coordinator never plans and never edits a task graph: it has no `plan_create`, `plan_amend` or task tool. Each project's own foreman plans.

Out of scope: a plan whose tasks span repositories (a plan belongs to one project, and each task runs in that repository), and a foreman that knows another repository's work. For a change that touches two repositories, the coordinator sends each project its own request, and you carry the coordination, such as merging in order.

`brigada project list` prints one line per project.

[Back to the guide](../GUIDE.md) · [Previous: Talking to the foreman: `brigada attach`](02-attach.md) · [Next: While work runs](04-while-work-runs.md)
