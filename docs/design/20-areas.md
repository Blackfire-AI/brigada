# 20. Area ownership

An **area** gives a part of the repository durable standards and context. It is a bundle of paths, a tracker label, standards skills and context files, assembled from existing primitives rather than a new engine entity. Areas are repository conventions interpreted by the foreman and the reviewer. There is no engine loader for `area.yaml`, and an `areas:` key in `project.yaml` is refused as unknown. The mechanical matcher, validation loader and engine-side review attachment are follow-up work (§16 items 14–16).

The foreman is the only persistent agent. It keeps ordinary planning through `plan_create` and `plan_amend`; durable area standards and context replace the company-role layer's standing agents, sessions, schedules and messaging. Operator contact is through `ask`, `wait`, `status` and `attach`, and a release is requested by the user. A token should end up in a diff or a standards/context line; everything else is overhead.

The four prompt roles — foreman, worker, reviewer and plan review — and their instructions and skills machinery remain. So do `tokens.role` for the API token kinds (`client`, `foreman`, `runner` and `admin`), the `role_instructions` table holding the four prompt-role texts, and `<role>` (`author` or `review`) in the worktree path template. None belongs to the removed company-role layer.

The company-role delivery-request half is removed with that layer. Imported and already stored `requester_approval_rules` values are tolerated and ignored with a warning; a new `brigada project set` of the key is refused with a removal message. `release_notify` remains local-only and the shared `project.yaml` refuses it; an already stored legacy list is ignored with a warning at startup, and a new `brigada project set` is refused with a removal message. An enabled legacy role or Matrix adapter fails with a removal message. Historical role tables and migration files remain as migration history; documentation points to the foreman-and-areas contract rather than presenting their behavior as current.

## Area files

`.brigada/areas/<area>/area.yaml` is the area's single source of truth for its label, paths and standards skills. Its schema is exactly:

```yaml
label: status
paths: [internal/engine/status*]
skills: [surface-parity]
```

- `label` is the bare area name; the tracker label is `area:status` in this example.
- `paths` is a list of repository-relative slash globs, matched with exactly the `approval_protected_paths` semantics of §6.3.
- `skills` is a list of imported skill names. A standards skill omits `for:`, taking the default `both`, so worker and reviewer receive it.

Context is not a YAML key. It lives beside `area.yaml` in `state.md` and `decisions/`:

```text
.brigada/areas/status/
  area.yaml
  state.md
  decisions/
    0001-keep-status-read-only.md
.brigada/skills/surface-parity/
  SKILL.md
```

`area.yaml` stays a tiny static definition. Standards skills live under `.brigada/skills/`; the foreman and reviewer instructions carry the routing and standards-check rules. Worker and plan-review instructions are unchanged.

## Path matching

Area path matching is deterministic and has no glob semantics beyond `approval_protected_paths` (§6.3, `internal/engine/approval.go` `matchProtected`):

- A pattern with no glob character (`*`, `?` or `[`) matches by containment.
- A pattern with glob characters is tried with `filepath.Match` against each path-like word. Thus `internal/engine/status*` matches `internal/engine/status.go` but not a deeper path.
- A pattern ending in `/**` matches everything under its directory.

Planning matches area paths against the paths named in the task spec. The review backstop matches them against the task's recorded changed paths. The future mechanical `areas:` matcher (§16 item 14) inherits this same rule; until it exists there is no engine matching, only the foreman/reviewer convention.

## Standards: push through task skills

Normative area rules live in a standards skill, for example `.brigada/skills/console-ui/SKILL.md`. The skill is created or edited in git, then `brigada project import` makes it available before planning. Area standards skills are ordinary §5.10 task skills:

- Planning attaches imported skill names to the task's normal skill snapshot. The foreman selects them from paths explicitly named in the spec or from an explicit task area/skills selection; changed paths are not yet known at planning time.
- A standards skill omits `for:` so its text reaches the worker through the normal snapshot and the reviewer reads the same `SKILL.md`.
- A new or edited `SKILL.md` changes nothing for `plan_create` until re-import. An unimported name in `skills` is refused.
- Standards skills are short and pruned, and review enforces them.

The §5.10 cap of zero to two skills counts procedure skills the foreman picks for the task's shape. Area standards skills attach in addition by area routing: through the foreman following the area rules, and later through the `areas:` matcher. The 4096-byte per-skill bound and the 16384-byte worker and 24576-byte reviewer instructions-plus-skills bounds are unchanged; tuning them remains §16 item 11. The foreman composes picks that fit and splits work when they do not, and an overflow is refused as today.

The §5.10 rule against automatic engine picks stands for manual foreman routing. The future `areas:` path matcher attaching standards skills by path is the one named exception: a path match, not a judgment. Skills remain text only, with no hooks, MCP servers or tool grants, permanently.

## Context: selective pull and query

Area context is curated durable knowledge: cross-cutting taste, rationale and "why we never do X". It is many small files, never one growing blob.

- `state.md` is small, current and overwritten with what is true now. It is at most 2 KB.
- `decisions/NNNN-slug.md` holds one immutable decision per file, at most 4 KB, written once.
- A query returns at most 50 titles, newest first, ordered by decision number descending.
- The foreman opens at most five decisions per planning turn.
- A decision that replaces an earlier one carries a `supersedes: NNNN` header, and superseded decisions filter out of queries.

Keeping titles and `supersedes` metadata accurate is part of decision-file review. A later keyword/path-aware query can improve discovery without weakening these limits.

### The context carrier

Selected area context reaches a task only as foreman-written spec text. The foreman queries titles and opens decisions within the limits above, then copies what the task needs into a clearly labeled **Area context** section of the task spec. Existing spec and prompt composition carries it; the worker prompt gains no area section (§5.3).

The area context written into one task's spec is at most 16 KB. This is a foreman discipline, not an engine-injected prompt section. It is separate from §5.9's instructions-plus-skills bounds, which cover role texts and skills rather than the spec. The whole spec still fits the prompt-size limit the runner enforces (§5.2).

The reviewer receives the same spec. For a backstop-only discovery it reads `state.md` and decision files directly from its review worktree under its instructions, within the same query, open-count and byte limits.

### Artifacts, not duplicated state

Episodic state and history are queried from artifacts the work already writes, never duplicated into area files:

- Open concerns with a lifecycle are tracker issues labeled `area:<area>`, bounded and closed when resolved.
- Decisions in flight are read from plan files.
- Landed decisions are read from commit trailers (`Refs` and `Closes`) and issue resolutions.
- History is read on demand with `git log -- <area paths>`, bounded by count.

## Review backstop

Planning can miss an area path because the task discovers it only while working. The reviewer therefore matches `tasks.changed_paths` — the base…branch paths recorded from the work job's result — with the area path rule above. On a match missed at planning, the reviewer reads the area's `area.yaml` and the relevant current `.brigada/skills/<name>/SKILL.md` directly from its review worktree under its instructions, using the same worktree-read pattern as the plan-review check (h) of §5.10. It rejects standards violations as findings, not suggestions.

This backstop runs after the work job completes and before landing, never on a landed task. It depends on neither the task's skill snapshot nor import. A fix round carries the area skill and context explicitly. No engine attachment or new prompt section is implied; engine-side attachment of discovered standards to the review prompt is follow-up work (§16 item 16).

## Enforcement and maintenance

Enforcement is model-driven and soft, apart from protected-path approval. The protection convention puts changes to standards or context before the operator through `approval_protected_paths` over:

- `.brigada/skills/**`
- `.brigada/instructions/**`
- `.brigada/areas/**`

The repository's project file configures this key over the three patterns, and the gate applies once the project is re-imported.

No area audit is scheduled. Any audit is operator-initiated.

Three disciplines keep context from rotting into a blob:

1. **Write as deliverable.** A decision file is written once as part of landing the task that made the decision.
2. **Immutability.** Old decisions are never edited or pruned. A new file supersedes an old one by referencing it; no retro-prune job exists.
3. **Do not duplicate artifacts.** Area files capture only what commits and issues do not.

## Area acceptance

One area exercised end to end satisfies all six outcomes:

1. A task naming an area path receives the correct standards skill in its snapshot and foreman-selected area context in its spec.
2. A reviewer rejects a seeded standards violation.
3. A landed task writes one immutable decision and updates `state.md`.
4. A standards/context change waits at the `approval_protected_paths` gate.
5. A task that discovers an area path later hits the review backstop during review, before landing, through the reviewer's worktree read.
6. A large synthetic decision corpus still respects the title, count and byte limits.
