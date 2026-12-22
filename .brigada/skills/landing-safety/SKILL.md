---
name: landing-safety
description: Changing how approved work is squashed, checked, pushed, recorded or synced to the land target.
---

# landing-safety

The contract is `docs/design/07-review.md` §7.1. Read the subsection you change first. A mistake here can lose or revert landed work without any conflict.

1. **Never rewrite.** A landing or a sync pushes by fast-forward only. It never force-pushes, never rewrites a commit and touches no branch but the land target and, after the landing, the task's own `brigada/task-*` branches. When the push of a new, unrecorded attempt is rejected, discard it and start again from a fresh fetch. A commit already recorded as waiting is pushed exactly as recorded or refused, never squashed again by the push phase.
2. **Land only the task's own change.** The patch must neither bring back what a later landing removed nor revert what the target gained. Choose the diff base through `internal/landing`, never a second way elsewhere.
3. **Land only what was approved and checked.** Refuse a branch whose head is not the approved one. Skip the check only when the tree is identical to one it passed on. A task whose check fails or whose squash conflicts has nothing of its own pushed: its attempt is discarded, while the batch's other members still land unless they depend on it. No rule picks a side in a conflict: its author resolves it and a reviewer judges it.
4. **Expect a crash between any two steps.** A runner can be lost before a push, after it, or before its report. Read what was published from the remote, record it once, and land nothing twice. Every batch member ends with exactly one outcome.
5. **Protect the waiting ref.** Drop `refs/brigada/land/<target>` only when it is proven stale, and make the landings that sat on it again. A landing made again still waits for the user's yes.
6. **Match a landing by more than its number.** A rebuilt store can reuse task ids, so the trailer's branch and head must match the task's too.
7. **Compare both branches of a sync.** `land_target` and the default branch can change while a sync runs or its merge waits. A sync's waiting or conflicting record counts only while both are still the project's present ones. A task's landing record is different: it stands, and the task keeps its base.
8. **Keep the two routes alike.** The land job and `brigada land` share the diff base, message and trailers. Say in the summary how the change affects each, and each push gate: `auto`, `ask` and `never`.

Tests:

- Use real git repositories with a bare remote in a temporary directory, never a mocked git and never the user's repository.
- For a change to the diff base, cover a stacked task whose dependency has landed, a pruned branch, and a later landing that removed or restored a file.
- For a change to publishing or recording, cover a runner lost before the push and one lost after it.

If tools can run relevant tests, run them; else verify by inspection and say so in the summary.
