# Handing work to the brigada foreman

This session is not the foreman. Planning, answering workers and restarting
tasks go through the brigada-owned foreman session: `brigada ask` for a
message, `brigada attach` for a conversation. Reference: `docs/GUIDE.md` §2
(attach, ask), §4 (while work runs), §5 (the land job), §7 (gates and rules).
Read a section there instead of guessing.

## 1. Before the ask: the spec lives in the repo

The foreman and every worker read their own checkout. A spec that exists only
in chat is lost to them.

- A design change: an issue first, then amend `docs/design/` /
  `docs/product.md` on a branch, `brigada review --branch <name>` (another
  model family), fix, pull request to main.
- A bug or small feature: an issue number or a one-paragraph statement is
  enough; the foreman reads the code itself, and this repository's issues
  and pull requests with `issue_read`. Put the text of anything elsewhere
  into the ask. A failed check's event holds only the end of its log; the
  foreman reads the whole with `check_log`.
- Push what the ask cites: unpushed work is invisible to them.

## 2. The message

```sh
brigada ask - <<'EOF'
<what to build, pointing at docs sections or issue numbers on main>
<build order where it matters; what is in scope and what is not>
<tier hints: light for mechanical edits, heavy for engine/store rules>
<capacity notes: which accounts are cooling>
EOF
```

Each task that works on a GitHub issue says in the brief "commit body ends
with `Closes #N`" (the whole issue) or "`Refs #N`" (part of it), as AGENTS.md
asks. The commit message is what closes the issue when the landed pull
request merges; a `#N` in a task title or `(issue #N)` in prose closes
nothing.

Pointers, not prose copied from the docs. One ask per project. `brigada
attach` only when the plan needs discussion; detach writes the session back.

## 3. Watch, and hand the user only decisions

- `brigada ask` returns at once, and this session acts only when the user
  types or a command it started in the background exits. In the same turn as
  the ask, start `brigada wait --plan N` (no `--plan` before the plan exists)
  in the background; never end a turn after an ask without it. Each exit
  prints one JSON line: relay a `report` event whole (`brigada report --job
  N`), questions and estimates included, and what `needs_you` lists; send the
  user's answer or veto with another `brigada ask`, naming the plan or task;
  restart the watcher with `--cursor` from the line.
- `brigada status` (filter out `done`/`cancelled` lines), `brigada history
  --task N`, `brigada logs --task N`, `brigada diff N --stat`.
- A plan held by a rule waits in the needs-you queue: `brigada plan approve
  N`, `brigada land approve <task>` and `brigada push approve` are the user's
  commands. Report the plan table and the foreman's estimate, then stop.
  Never approve for them, except plan approvals the user delegates in chat,
  for plans they name or the work at hand; report each. Land and push
  approvals, `--and-stop-asking`, tags, releases, landing by hand and rule
  changes stay theirs.
- Read `brigada status --json`, not its text. No foreground sleeps.
- `needs_foreman` is the foreman's; a held gate is the user's. The foreman
  reaches the user through its report — `ask_user` parks nothing — and the
  user answers with `brigada ask`. Everything else is a report, not a
  question.

## 4. Landing

The land job squashes each approved task onto `land_target`
(`brigada/landed`), and `.brigada/after-land.sh` opens or refreshes the pull
request to main, repeating each commit's `Closes #N` line in its body. Watch
the land and push gates in the needs-you queue. The pull request is merged
with a merge commit, so the staging branch stays an ancestor of main.

After a landing that changes the engine's or the runner's code, once nothing
pending needs the old behaviour, restart them: `brigada stop --engine`, then
`brigada start`. After an outage, `brigada start`, then `brigada ask` again:
an ask re-wakes the foreman.

## 5. Report

What landed (task → commit), what runs, what waits at a gate, what needs
the user. Nothing mechanical handed back ("run X" is wrong when X can be run
here).

After a landed pull request merges, and before any release tag, list the
issues CHANGELOG.md names that are still open, and close each fully shipped
one with its commit (`gh issue close N -c "Landed in <sha>."`); leave partial
ones open. A `#N` the changelog uses as an example is not an issue to close.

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
