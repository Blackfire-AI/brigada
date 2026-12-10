# Contributing

Notes for contributors and their coding agents.

## Build

    go build ./cmd/brigada

The Go version is in `go.mod`.

## Checks

CI runs these; run them before you push:

    test -z "$(gofmt -l .)"
    go run ./internal/tools/guard
    go vet ./...
    go test -count=1 ./...
    CGO_ENABLED=1 go test -race -count=1 ./...
    (cd internal/tools/licenses && go test -count=1 .)

The project's `default_check` runs CI's build-job steps before the tests (gofmt, guard and vet), then `go test`; a test keeps the two in step. The licences check runs inside that `go test` too, through `TestThirdPartyNoticesFresh` in `internal/tools` (below), while shellcheck, race, macOS, govulncheck and gitleaks stay CI-only.

`guard` is the repository's own scanner for private addresses and similar leaks.

`THIRD_PARTY_NOTICES.md` comes from the nested module in `internal/tools/licenses` (its own `go.mod`), which keeps go-licenses out of the main `go.mod` and makes the notices reproducible. The generator runs go-licenses once per platform the release workflow builds and unions the module sets, so the file is identical on every host. Do not fold it into the main module. Locally, `TestThirdPartyNoticesFresh` skips when the generator cannot run; CI sets `CI=true` and fails instead. To regenerate after a dependency change:

    cd internal/tools/licenses
    go test -count=1 -run TestThirdPartyNoticesGolden -update .

## Layout

`cmd/brigada` is the single binary: client, engine, runner, foreman and MCP bridge. The rest of the code is under `internal/`:

- `adapter`: one adapter per agent CLI (claude, codex, kimi, opencode, dsh, qwen-code, and a fake for tests)
- `api`: the engine's JSON HTTP API on a Unix socket, its client, and the status and capacity renderers the CLI and the MCP bridge share
- `caps`: the concurrency-caps model
- `defaults`: the default role instructions and skills that init writes
- `engine`: the mailbox, job creation from ready tasks, and the routine rules
- `foreman`: the foreman's fixed instructions and wake template
- `history`: the per-project timeline of what happened
- `installscript`: tests of `install.sh` and `scripts/land-ready.sh`
- `landing`: the git side of landing an approved task (§7.1)
- `lifecycle`: the engine's life as a process: lock, start on demand, idle exit
- `mcp`: the `brigada mcp` stdio bridge offering brigada's tools to the foreman
- `notify`: local notifications
- `planfile`: the plan file mirrored into the repo
- `projecturl`: credential redaction for repository URLs (the canonical identity is `engine.Canonicalize`)
- `prompt`: the fixed templates worker prompts are composed from
- `release`: tests of the release workflow
- `runner`: executes jobs for the engine
- `runnerstate`: the local single-runner protocol
- `store`: the engine's SQLite state
- `term`, `logo`: terminal styling and the logo
- `testsupport`: helpers shared by tests
- `tools`: repository tooling, such as `guard`
- `version`: the binary's version

`skills/` holds the cross-harness Agent Skills that users install for their own coding agents with the `skills` CLI: one directory per skill, with `skills/brigada-operator/SKILL.md` there now. `skills/skills.go` embeds it, so `brigada instructions diff brigada-operator` can compare an installed copy with the text the binary ships. These are distinct from the task skills in `.brigada/skills/`, which carry task procedures into brigada's worker and reviewer prompts.

For the design, read `docs/design.md` (an index of the section files under `docs/design/`), `docs/product.md` and `docs/glossary.md`.

The docs under `docs/` describe the system as it is on main, in the present tense. A change that alters behaviour updates the section it touches in the same commit. No dates, decision or status markers, issue numbers or history: git log, CHANGELOG.md and docs/COMPATIBILITY.md keep those.

## Conventions

- Match the surrounding code: its comment density and naming.
- Put tests beside the code they test.
- Add no new dependency without a reason.

## Commits

Conventional Commits with a scope, as in `git log`: `fix(init): ...`, `feat(engine): ...`, `docs: ...`. The subject describes the change in the log's plain style.

A commit that completes a GitHub issue ends its body with a line of its own, `Closes #N`, before any trailers; a commit that does part of one says `Refs #N` instead. `(issue #N)` in prose, as CHANGELOG.md writes it, closes nothing. The pull request that takes landed work to main repeats each `Closes #N` line, so merging it closes the issue.

## Review

Every change is reviewed by another model: one from a different family than its author's when one is available (`review.family=prefer`), else another agent of the author's family, or the author's own agent in a fresh session. `brigada review --branch <branch>`.

A design change starts with an issue, then amends `docs/design/` or `docs/product.md` on a branch, is reviewed as above and goes to main in a pull request before any implementation is asked for. A bug or a small feature needs only an issue number or a one-paragraph statement.

## Bug severity

Label a bug `critical` or `major`; no label means minor, which ships when convenient. Severity is for bugs only.

- `critical`: data loss, a security hole, or brigada cannot work. Fix it now and release a patch.
- `major`: a wrong result or a broken view for many users, with no easy way around it. No release until it is fixed.

## Releasing

Before a release tag, close each issue CHANGELOG.md names that is still open and fully shipped, citing its commit (`gh issue close N -c "Landed in <sha>."`); leave partly done ones open, and skip a `#N` the changelog uses only as an example:

    grep -o '#[0-9]\+' CHANGELOG.md | sort -u | tr -d '#' | while read n; do
      [ "$(gh issue view "$n" --json state -q .state 2>/dev/null)" = OPEN ] && echo "#$n open"
    done

Do not tag while an open bug blocks the release (Bug severity, above): `gh issue list --search 'label:critical,major'`.

## Handing work to the foreman

A coding session outside brigada that hands work to the foreman, or follows it, uses the brigada-operator skill (`skills/brigada-operator/SKILL.md`), whatever its agent CLI. This project lands through the `brigada/landed` staging branch, and `.brigada/after-land.sh` opens or refreshes the pull request to main.

## Public repository

Never commit secrets, tokens, private hostnames or private IP addresses. `guard` enforces part of this.

## Files brigada manages

`brigada init` writes `.brigada/project.yaml`. Change `default_check` by editing that key and running `brigada project import`; the other keys are init's.


The foreman's editable project instructions live in `.brigada/instructions/foreman.md`; import changes with `brigada project import`.
