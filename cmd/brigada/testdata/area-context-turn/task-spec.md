Make the mailbox retry backoff configurable within the current policy's bounds, in `internal/engine/mailbox.go` — the path that routes this task to the mailbox area, whose single source of truth is `.brigada/areas/mailbox/area.yaml`; the area's standards skill `mailbox-standards` rides this task's prompts. The area's current retry policy is decision 0060, "Exponential mailbox backoff", which superseded decision 0058 — the superseded policy stays history and is never restored. The bounds the configuration must keep are the policy's own: the retry backoff remains exponential and bounded.

1. In `internal/engine/mailbox.go`, make the retry backoff's parameters configurable — the first step, the growth factor and the cap — settable through configuration instead of fixed values. The base this task starts from carries no `internal/engine/mailbox.go` yet, so the work adds the file there, holding the bounded exponential retry backoff together with its configuration.

2. Validate every configured value against the policy's bounds: the effective backoff must stay a bounded exponential backoff. Reject a non-positive first step, a growth factor at or below 1, or a missing or limitless cap; for each rejected value the policy's default takes its place, so an out-of-bounds configuration never changes the backoff's shape.

3. With no configuration supplied, behavior is unchanged: the effective backoff is exactly the current policy's default backoff.

4. Tests beside the code, in `internal/engine/mailbox_test.go`: pin (a) the unconfigured default, (b) an in-bounds configuration taking effect, (c) each out-of-bounds value rejected with the default in its place. Wait on conditions with a polling helper under a deadline, never a fixed sleep or a tight elapsed-time bound — this host is shared and loaded. Run the focused tests for this change (the `internal/engine` package, `-run` the new test names) without `-race`, which this host cannot build for lack of a C compiler, and say in the summary that the race run was not done; leave the whole suite and vet to the runner's check.

5. Search `docs/` for a "Not built" line or an "once ... is built" phrase naming configurable mailbox retry backoff, and rewrite any line that names this behavior as present tense in the same commit; when none names it, say so in the summary. Leave `CHANGELOG.md` alone: changelog entries are planned here as their own tasks.

## Area context

From the area's `state.md` (`.brigada/areas/mailbox/state.md`), read in full:

- The file states it is synthetic test data for the area context contract test, not part of any real brigada area, and carries no project guidance.
- Current focus: keep decision files small, immutable and individually titled; keep the state note short enough to read in one pass; prefer pulling a few relevant decisions over pasting the whole history.
- Standing notes: superseding decisions reference the replaced decision number in a header; query results stay newest first and bounded in count.

From the two decisions opened for this task, the ones it needs (the area's title query stays bounded at 50, newest first by decision number descending, superseded filtered out):

- Decision 0060, "Exponential mailbox backoff" (`.brigada/areas/mailbox/decisions/0060-exponential-mailbox-backoff.md`, header `supersedes: 0058`) — the current retry policy. Its context records a synthetic choice about exponential mailbox backoff for the fixture corpus, existing only under `internal/tools/testdata` and never loaded by the engine; its decision text reads: "Keep the convention boundary explicit: callers select a handful of relevant decisions, compose a bounded context block, and leave superseded files on disk for history without offering them in fresh queries."
- Decision 0058, "Bounded mailbox retry policy" (`.brigada/areas/mailbox/decisions/0058-bounded-mailbox-retry.md`, header `supersedes: 0007`) — superseded by 0060, kept on disk for history only; its policy must not be restored.

The bounds this task keeps, from decision 0060 with the `mailbox-standards` skill: the mailbox retry backoff is exponential and bounded; configuration may tune its parameters but never yields a non-exponential or unbounded backoff, and never restores the superseded policy of 0058.