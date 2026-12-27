---
name: adapter-contract
description: Changing how brigada starts, isolates or reads an agent CLI under internal/adapter.
---

# adapter-contract

The contract is the `Adapter` interface and its comments in `internal/adapter/adapter.go`. Read the methods you touch first.

1. **Isolate headless jobs.** A headless command, foreman turns included, runs on what brigada gives it plus the user's sign-in. No personal plugin, hook, instruction, memory or settings file may reach it. A CLI that cannot be isolated refuses every job with a `*SettingError` before any process starts. The one exception is claude on macOS without a `CLAUDE_CODE_OAUTH_TOKEN`, which keeps the user's own configuration directory so that it finds the Keychain sign-in (`.brigada/areas/adapters/decisions/0002-claude-darwin-token-isolates.md`). Do not extend it to another harness or system without a decision of its own.
2. **Leave the attach alone.** `AttachCommand` is the user's own session with their own configuration. A headless change alters it only when the spec says so.
3. **Never leak.** Add none of brigada's own secrets to a job's environment. A `SettingError` names the variable and the way back, never the value.
4. **Drop nothing silently.** When the CLI cannot honour something the job asked for, refuse it or report it through `CommandNoter` or `EffortNoter`. Fields whose comment in `Job` says an adapter may ignore them are exempt.
5. **Sort failures by kind.** Give each failure the `ErrorKind` whose comment fits, since the engine cools, breaks or retries the agent by it. Extend the adapter's phrase table rather than adding code. A warning or a retry note must not fail a run that goes on. Parse both stdout and stderr.
6. **Use real evidence.** Take CLI flags, events and messages from the real CLI's output, saved under the package's `testdata/`, and name the version. An opencode change says whether it covers 1.x, 2.x or both. If you only had documentation, say "unverified against the live CLI" in the summary.
7. **Keep shared adapters stateless per job.** The runner shares one adapter across concurrent jobs: take a run's scope from `job` or the built command, not from adapter fields.
8. **Stay in the layer.** An adapter never links the engine, store, API or MCP packages.
9. **Check the siblings.** When you fix a bug or change shared behaviour, say in the summary whether each other harness has the same problem, and why not where it does not. A new harness goes into `HarnessNames`; the `TestHarnessGuard*` tests then name every place that must know it.

Tests:

- Pin the arguments and environment of each job kind you change, and the attach's unchanged.
- Never read the host's own CLI configuration: isolate the home (`testsupport.IsolateHome`) and any system config directory.
- Never start a paid model or use the user's sign-in in a test.

If tools can run relevant tests, run them; else verify by inspection and say so in the summary.
