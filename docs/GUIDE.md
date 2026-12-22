# brigada: user guide

This guide follows how an engineer uses brigada: install and run `brigada init` in a repository, talk to the foreman with `brigada attach`, add a coordinator over several repositories, watch the work, land it, and configure the project. The [README](../README.md) is the short version. For the terms of use, see [TERMS.md](TERMS.md).

Each section is also a page of its own under `docs/guide/`; this page keeps the section headings so that links to them still land.

Contents:

1. [Install and `brigada init`](guide/01-install.md)
2. [Talking to the foreman: `brigada attach`](guide/02-attach.md)
3. [Several repositories](guide/03-several-repositories.md)
4. [While work runs](guide/04-while-work-runs.md)
5. [Finishing: the land job](guide/05-landing.md)
6. [Configuring a project](guide/06-configuring.md)
7. [Plans, checks and reviews](guide/07-plans.md)
8. [Agents, quota and health](guide/08-agents.md)
9. [The record and stats](guide/09-record.md)
10. [Backups and recovery](guide/10-backups.md)
11. [The foreman's harness](guide/11-foreman-harness.md)
12. [From another harness](guide/12-other-harness.md)
13. [Configuration reference](guide/13-configuration.md)
14. [Command reference](guide/14-commands.md)
15. [Known limits](guide/15-known-limits.md)

## 1. Install and `brigada init`

Installing brigada and setting a repository up with `brigada init`: what init does and where the default branch comes from, how to change the setup later or update brigada, and how to stop brigada and remove it from a repository. [Read section 1](guide/01-install.md).

## 2. Talking to the foreman: `brigada attach`

The conversation with the foreman: `brigada attach` puts you into the foreman's own session in your terminal, the operator flow, what the foreman can and cannot do, and `brigada ask`, which leaves a message in its inbox. [Read section 2](guide/02-attach.md).

## 3. Several repositories

Several repositories as projects of one engine: each project is one repository URL with its own foreman session, plans, history and stats, and a coordinator session in the parent folder works across them. [Read section 3](guide/03-several-repositories.md).

## 4. While work runs

What `brigada status` prints while work runs, `brigada wait` for a script or an agent, the wake budget, history, diffs and logs, the path a task walks, and cancelling and retiring. [Read section 4](guide/04-while-work-runs.md).

## 5. Finishing: the land job

The land job: how an approved task lands on the target branch as one commit, is checked and pushed by the push gate, with the gates and holds, batch landing, conflicts and failed checks, environment failures, `after_land`, `land_ready`, releasing to the default branch and `brigada land` by hand. [Read section 5](guide/05-landing.md).

## 6. Configuring a project

Where a project's settings come from and how to change them: `.brigada/project.yaml`, local-only settings, importing, project instructions, the retro, tuning how brigada's agents judge, skills, area ownership, and the foreman, effort and tools on agents. [Read section 6](guide/06-configuring.md).

## 7. Plans, checks and reviews

How the foreman turns an ask into a plan of tasks with their specs, check commands, classes and dependencies: the gates and rules, the plan file, checks, the environment for checks and reviews, another repository to read, reviews, rounds and a branch with no plan. [Read section 7](guide/07-plans.md).

## 8. Agents, quota and health

What the runner offers: the agents and their models, tiers and effort, permissions per agent, what a worker can and cannot push, worker tools, the scope per harness, and how brigada handles accounts, vendor limits, automatic retries, broken agents, capacity and headroom. [Read section 8](guide/08-agents.md).

## 9. The record and stats

The record: `brigada stats` prints one table per repo with each agent's attempts, successes, rate, tokens, calls and cost, and this section says how each column is read and how the dispatcher ranks on it. [Read section 9](guide/09-record.md).

## 10. Backups and recovery

Backups and recovery: `snapshot_dir` makes a running engine snapshot the store daily, and `brigada recover` rebuilds a lost or damaged store from the newest snapshot and the plan files, with what is restored and what is not. [Read section 10](guide/10-backups.md).

## 11. The foreman's harness

The foreman's harness: which harnesses can be a foreman and what a foreman harness must do, effort and model, how the foreman reads the code, what differs between the foreman harnesses, codex exec approvals, switching, and session size and rotation. [Read section 11](guide/11-foreman-harness.md).

## 12. From another harness

Another harness acting for you without hosting the foreman: `brigada mcp --client` is an MCP server over stdio that offers `ask_foreman`, `status` and `history` and approves nothing. [Read section 12](guide/12-other-harness.md).

## 13. Configuration reference

The configuration reference: the format and keys of the optional config file, and every project setting with its default and whether it may be set in `project.yaml`. [Read section 13](guide/13-configuration.md).

## 14. Command reference

The command reference: every `brigada` command with its synopsis and the rules its flags follow, in the groups starting, talking, watching, finishing, deciding, projects and care. [Read section 14](guide/14-commands.md).

## 15. Known limits

The known limits of brigada, and how an infrastructure outage is retried instead of counted as a failed task. [Read section 15](guide/15-known-limits.md).
