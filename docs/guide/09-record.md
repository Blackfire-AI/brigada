# The record and stats

## 9. The record and stats

[Back to the guide](../GUIDE.md) · [Previous: Agents, quota and health](08-agents.md) · [Next: Backups and recovery](10-backups.md)

`brigada stats` prints one table per repo:

```text
AGENT  TIER  CLASS  SKILLS  ATTEMPTS  SUCCESSES  RATE  CONFIDENCE  INPUT  OUTPUT  CACHED  REASONING  TOKENS  CALLS  CALLS/JOB  CALLS/SUCCESS  USD  WALL(s)  COST/SUCCESS
```

- **Tier** is the model table's label (`light`, `standard` or `heavy`), corrected by any `tier.<harness>/<model>` config override, and determines which task tier the agent serves. The record stays keyed by repo, class and agent; changing the tier label keeps the agent's existing outcomes.
- **Skills** is how many skills the tasks of the row carried ([design.md](../design.md) §5.10). A row is one agent, class and skill count, so tasks with one skill and tasks with two are never pooled, and each row's rate comes from its own attempts. The dispatcher ranks on the sum over the skill counts. `status` shows a task's skills beside it as `skills:a,b`; the JSON `stats` rows, from the API and the MCP tool, carry the same number as `skills`.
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

The record stays in the local store; nothing leaves the machine for it. For what does leave the machine, see the README's ["No telemetry"](../../README.md#no-telemetry).

[Back to the guide](../GUIDE.md) · [Previous: Agents, quota and health](08-agents.md) · [Next: Backups and recovery](10-backups.md)
