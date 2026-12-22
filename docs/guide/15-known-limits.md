# Known limits

## 15. Known limits

[Back to the guide](../GUIDE.md) · [Previous: Command reference](14-commands.md) · [Next: the guide's contents](../GUIDE.md)

- The model table can go stale as vendors add or rename model lines; correct a tier with `tier.<harness>/<model>` in the config file.
- Every tier bump spends a restart, including a second bump after the bumped attempt fails; earlier retries can exhaust the cap before a task reaches heavy.
- Read-only extra repositories are a convention, not a sandbox ([section 7](07-plans.md#another-repository-to-read)).
- A repository whose `.mcp.json` still carries an older init's `brigada` entry must drop it (rerun `brigada init` or run `brigada remove`), or the two `brigada` servers clash in an attached chat ([section 2](02-attach.md#attach)).
- An attached Codex session does not carry brigada's tools, and Codex has no verified project-scope registration for the coordinator: init in a parent folder prints a user-level command ([section 3](03-several-repositories.md#3-several-repositories)).
- An attached qwen-code foreman shows the CLI's "Do you trust the files in this folder?" prompt once per folder; until it is answered the chat loads no MCP servers (so no brigada tools) and blocks hooks. The answer persists per folder, and headless foreman turns are not gated ([section 2](02-attach.md#attach)).
- Cross-repository plans do not exist: a plan belongs to one project ([section 3](03-several-repositories.md#3-several-repositories)).
- There is no `brigada cache clear` command; the setup cache expires by age and count ([section 7](07-plans.md#an-environment-for-checks-and-reviews)).
- Workers run in git worktrees, not containers, and checks run as you, in your account, though without your forge and cloud credentials (`GH_TOKEN`, `SSH_AUTH_SOCK` and the like). Do not point brigada at a repository you do not trust.
- The build comparison compares version text alone: two builds with equal version text — two `-modified` builds of the same commit included — cannot be told apart and add no another-build line.

### Infrastructure outages

A failure of brigada's own plumbing, such as a host that cannot resolve `github.com` or a remote that cannot be fetched, is the infra class. It is not a failed task: the work or fix job is queued again on the same key and no restart, round or foreman wake is spent. The retry waits out a growing backoff of 1 minute, then 2, 5 and 15 minutes, staying at 15 minutes. A waiting retry shows in `brigada status` as `task #4 work: retry in 5m: could not resolve github.com`, with the time left and the failure's words, and in `brigada top` as the same words on a `↺` line under its plan, or under the needs-you queue for a retry with no task. A run of infra failures is given up after 16 failed tries in a row, which takes at least three hours: the 16th parks the task for the foreman, and the needs-you entry names the outage. Time in the queue, a dispatch pause or a sleeping host does not count, and a restart of the task starts its run anew. A foreman turn that fails this way waits out the same backoff and is given up after as many tries.

A vendor that is reachable but does not answer is the same class, when the CLI says so in words or codes brigada knows and the run had not yet sent a message or called a tool. The agent gets no health strike:

- Claude: `API Error: 500`, `502`, `503` and `504`, `API Error: No response from API`, `API Error: Stream idle timeout - no chunks received`, `The response stalled before a response was produced`, `Request timed out`;
- Codex: `Selected model is at capacity`, `Flex capacity unavailable.`, `request timed out`, `unexpected status` 500, 502, 503, 504 or 529, `exceeded retry limit, last status: 500`;
- kimi: `provider.connection_error` (time-outs included) and `provider.api_error` 500, 502, 503 or 504;
- qwen-code: `[API Error: …]` with 500, 502, 503, 504 or 529, and `Request timeout after …`;
- opencode: on 2.x a `provider` error of the type `internal`, `transport` or `timeout`, and on 1.x a 5xx status;
- dsh: its codes `SERVER`, `TIMEOUT` and `TRANSPORT`.

Some say that the whole service is at capacity or ask to wait. Those are limits instead: they cool the agent's quota scope, and hold the foreman, for 30 minutes. They are Claude's `API Error: Repeated 529 Overloaded errors` and `API Error: 529`, Codex's `We’re currently experiencing high demand, which may cause temporary errors.` and `Policy-restricted capacity is unavailable.`, and kimi's `provider.overloaded`.

Any other wording is an ordinary failure, and so is an `infra` text that comes after the run's first message or tool call.

Back to the [README](../../README.md).
[Back to the guide](../GUIDE.md) · [Previous: Command reference](14-commands.md) · [Next: the guide's contents](../GUIDE.md)
