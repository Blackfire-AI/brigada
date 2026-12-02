# Handing work to the brigada foreman

Follow the operator procedure in `skills/brigada-operator/SKILL.md`, the
skill brigada ships, whatever your agent CLI: spec, ask, start
`brigada wait` in the same turn, verify, close follow-ups, land, report,
and the decisions that stay the user's. This file adds only what this
repository asks on top of it.

## Spec

- A design change: an issue first, then amend `docs/design/` /
  `docs/product.md` on a branch, `brigada review --branch <name>` (another
  model family), fix, pull request to main, before the ask.
- A bug or small feature: an issue number or a one-paragraph statement is
  enough. A failed check's event holds only the end of its log; the
  foreman reads the whole with `check_log`.

## The ask

Each task that works on a GitHub issue says in the brief "commit body ends
with `Closes #N`" (the whole issue) or "`Refs #N`" (part of it), as
AGENTS.md asks. The commit message is what closes the issue when the landed
pull request merges; a `#N` in a task title or `(issue #N)` in prose closes
nothing. Point at docs sections and issues on main; do not copy prose from
the docs.

## Landing

The land job squashes each approved task onto `land_target`
(`brigada/landed`), and `.brigada/after-land.sh` opens or refreshes the pull
request to main, repeating each commit's `Closes #N` line in its body. The
pull request is merged with a merge commit, so the staging branch stays an
ancestor of main.

## After the merge

Before any release tag, list the issues CHANGELOG.md names that are still
open, and close each fully shipped one with its commit
(`gh issue close N -c "Landed in <sha>."`); leave partial ones open. A `#N`
the changelog uses as an example is not an issue to close.

```sh
grep -o '#[0-9]\+' CHANGELOG.md | sort -u | tr -d '#' | while read n; do
  [ "$(gh issue view "$n" --json state -q .state 2>/dev/null)" = OPEN ] && echo "#$n open"
done
```

Then list the open bugs that block a release, and do not tag while one is
listed (AGENTS.md, Bug severity):

```sh
gh issue list --search 'label:critical,major'
```
