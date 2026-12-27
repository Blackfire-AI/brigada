# 3. Communication: the engine as a mailbox

```
 you ⇄ foreman ──tools──▶ engine ◀──lease/result── runner ──▶ worker CLI
            ▲                │
            └──── events ────┘  (judgment events wake the foreman)
```

- **Down:** the foreman calls tools (create a plan, add tasks, answer, restart). The engine turns ready tasks into jobs; a runner leases a job and starts the worker.
- **Up:** a worker can't message anyone mid-run. It ends its job with a structured result (§5.4). The runner adds the check result and progress data. The engine records it as events.

The foreman is the only persistent agent, and its session, wake budget, ordinary planning and answering tools, and this mailbox are the whole standing-agent machinery. Its `foreman_inbox` rows hold judgment events and user messages. A row is `pending`, `delivered` to a turn or attach, or `consumed`; it counts the failed turns that carried it, with failures on an outage left out. Only rows a prompt carried are delivered, and a completing turn or an attach's explicit `events` read consumes them. A failed, cancelled or stalled turn returns them to `pending`, so the next wake or attach carries them again (§4.2).

- **Routine events are handled by rules, judgment events go to the foreman:**

| Event | Handled by | Action |
|---|---|---|
| check failed, rounds left | rule | fix round: same session, template + check output |
| worker check exits 75 on 3 runs: it could not run (§5.5) | rule, then **foreman** | the runner runs it again twice inside the job; then the task parks with the published branch named (error kind `check_env`): no fix round, restart or escalation. Read `check_log`, and once the cause is gone restart with the continue option (§5.6), which keeps the published work; a plain restart discards it |
| review "changes", rounds left | rule | fix round: same session, template + review text |
| `done` with a branch that changes nothing against its base, on a class that lands: first time in the attempt, rounds left | rule | no review; a fix round on the same session says that nothing was published, followed by the feedback the run before it had. Not for a `wait_landed` task, a conflict round or a retro |
| the same a second time in the attempt, or with no fix round left | **foreman** | no review, restart or escalation: restart with a note, or re-point the dependents and retire the task |
| transient error (CLI crash, server error after output, lost runner) | rule | retry the job, capped; a fetch that could not reach the remote arrives as error kind `infra` (§5.1), a failed setup as `setup` (§5.7). An automatic restart of a work job also wakes the foreman. |
| a dependency is done | rule | the dependent task becomes ready |
| quota limit hit by a worker | rule | cool the account (§8); re-dispatch to another eligible agent as a **fresh** attempt (on the task's next `-r<n>` branch, §6.4) carrying the failure and the job's last progress events (a session can't move between agents), counting toward the task's attempt caps; with no other agent that can take the job the restart is not spent and the task takes the ordinary failure path (Transient failures, below) |
| worker `needs_help` | **foreman** | answer → next job on the same session, or re-plan |
| task out of rounds or retries | rule, then **foreman** | the escalation of §8 first (effort, then tier) until the task is at heavy and high effort or its attempts are spent, then one attempt on another heavy agent (§8) when one qualifies at heavy and high (or max) effort, then the foreman: re-plan, restart, split, or ask the user |
| worker stalled (§5.6) | **foreman** | restart with a note, re-plan, or ask the user |
| the task a parked task waits for landed or ended (`wait_over`, §6.1) | **foreman** | a judgment event with an inbox row, one per link: answer, restart or re-plan the parked task |
| plan held by a rule at the plan gate | **user** | approve, edit or reject (§6.3) |
| task approved, dependencies landed | rule | a `land` job, unless a rule holds the task at the land gate → **user** (§6.3, §7.1) |
| landed, check on the result passed | rule | push, unless the push gate is `ask` → **user**, or `never` (§6.3, §7.1) |
| land conflict, conflict rounds left | rule | conflict round: same session on the task's branch, the runner merges in the head the squash conflicted on, the landing's conflicting files named and the merge's own unmerged paths to resolve (§7.1) |
| land conflict with conflict rounds spent, or the check failed on the landed result | **foreman** | no escalation step (§7.1); nothing is pushed; `land_retry` a failed check unrelated to the diff, restart the task with a note, re-plan, or ask the user (§7.1) |
| land check exits 75 on 3 runs: it could not run (§5.5) | rule, then **foreman** | the runner runs it again twice inside the land job; then it is an environment failure of the landing: nothing is pushed, and every task it parks shares one wake (§7.1). Read `check_log`, and once the cause is gone `land_retry` each task |
| foreman limit hit (§4.4) | **user** | wait, switch foreman, or continue without it |
| job finished with `discoveries` (§5.4) | **foreman** | read them on the next turn as verbatim data in delimiters (§1.4); then `plan_amend`, put the fact into the spec of a task that hasn't started, or ignore it |
| a plan closed with enough flagged tasks no retro has taken (§14.1) | rule, then **foreman** | the engine records the offer, `retro_offered`, a judgment event that wakes the foreman unless it is `limited` or out of budget, in which case no offer is made; an offer that gets no answer lapses at the next plan's close and is made again only on new flagged tasks. The foreman answers with a retro plan, `plan_create` with one `retro` task, or with `retro_decline` and a reason, after which the offer's tasks are never offered again. Its wake line ends with that answer note |
| a landed retro's texts failed validation, or its landing carried none (§14.4) | **foreman** | the landing stands and the store keeps its texts; fix the file in a follow-up task, or ask the user |
| a retro ended `done` with no diff (§14.2) | rule | the engine retires the task, `retro_no_change` the reason: no review, no landing |
| plan done | rule | notify the user directly (§10); the foreman may add a summary on its next turn, skipped when it's `limited` or out of budget |

**Transient error.** A `setup` retry waits a growing not-before delay before it may be leased (5s, 15s, 45s, 2m, capped): the network is not up in the second after a wake, and the delay grows per consecutive failure. An `infra` failure is retried on the backoff of §5.1, whose minutes-scale steps and hours-scale window wait an outage out rather than hammering it every second. A work job's first transient failure restarts once on another ready agent (§5.6); a fix round's transient failure retries the round once.

## Transient failures

The transient retry is once per failure, and the one set of transient error kinds — `limit`, `balance`, `auth`, `model`, `setting`, `cli_too_old`, `output_limit`, `other` (such as a server error after output), `runner_lost` — is read in one place by both jobs.

The `output_limit` kind is a run whose last model step the CLI cut off at its output token limit (opencode reads it from the `length` finish reason of `step_finish`) and whose final message holds no readable result block; the runner completes it with the text `output limit reached: N tokens, M of them reasoning` (output plus reasoning tokens). A run that was cut off and still ended with a result block stands, a CLI error recorded in the run wins over the cut-off, and a later step that stops normally clears it. It is not a quota `limit`, so no account cools, and its completion carries an error, so escalation (§8) is skipped and the effort does not rise; where no retry applies the task parks at `needs_foreman` with that text as the reason.

A work job's first transient failure restarts the task once on another ready agent: a fresh attempt on a new `-r<n>` branch carrying the failed job's last progress (§5.6). An agent whose model or account is capped at 0 (§8.1) is never that agent, however the draw would rank it: with no other agent that can take the job the restart is not spent and the task takes the ordinary failure path. The fix-round retry below picks its other agent the same way.

A fix round's transient failure retries the round once, resuming the author's session on the author's agent when that agent can still take it, else on a fresh session on another agent of the tier with the round's feedback — the check's output or the review's findings — in its prompt and the task's branch under it. The retry spends no fix round (the round was never attempted), is gated by the same restart budget the work retry uses, and waits out the same not-before backoff's first step (5 s) before it leases.

A second transient failure parks the task at `needs_foreman`, as a non-transient failure does at once — a fix round whose resume the CLI refused is the exception, getting one fresh job with the stored session cleared (§5.6); `task_auto_retry = false` parks transient failures at once.
