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
    go -C internal/tools/licenses vet ./...
    go test -count=1 ./...
    CGO_ENABLED=1 go test -race -count=1 ./...
    (cd internal/tools/licenses && go test -count=1 .)

The project's `default_check` runs CI's build-job steps before the tests (gofmt, guard and the root and notices-module vets), then `go test`; a test keeps the two in step. The licences check runs inside that `go test` too, through `TestThirdPartyNoticesFresh` in `internal/tools` (below), while shellcheck, race, macOS, govulncheck and gitleaks stay CI-only.

`guard` is the repository's own scanner for private addresses and similar leaks.

`THIRD_PARTY_NOTICES.md` comes from the nested module in `internal/tools/licenses` (its own `go.mod`), which keeps go-licenses out of the main `go.mod` and makes the notices reproducible. The generator runs go-licenses once per platform the release workflow builds and unions the module sets, so the file is identical on every host. Do not fold it into the main module. `TestThirdPartyNoticesFresh` runs that module's whole test set, the golden test and the generator's unit tests alike, and a failing unit test is never a skip. Locally, the check skips only when the generator cannot run; CI sets `CI=true` and fails instead. To regenerate after a dependency change:

    cd internal/tools/licenses
    go test -count=1 -run TestThirdPartyNoticesGolden -update .

## Layout

`cmd/brigada` is the single binary: client, engine, runner, foreman and MCP bridge. The root package's `notices.go` embeds LICENSE, NOTICE and THIRD_PARTY_NOTICES.md for `brigada licenses`; the rest of the code is under `internal/`:

- `adapter`: one adapter per agent CLI (claude, codex, kimi, opencode, dsh, qwen-code, and a fake for tests)
- `api`: the engine's JSON HTTP API on a Unix socket, its client, and the status and capacity renderers the CLI and the MCP bridge share
- `bridge`: the MCP bridge's vocabulary — its server name, its token variable and its tool names in offer order — as a leaf that imports nothing else under `internal/`
- `caps`: the concurrency-caps model
- `defaults`: the default role instructions and skills that init writes
- `engine`: the mailbox, job creation from ready tasks, and the routine rules
- `foreman`: the foreman's fixed instructions and wake template
- `history`: the per-project timeline of what happened
- `installscript`: tests of `install.sh`, `scripts/land-ready.sh`, `scripts/race-shard.sh` and `scripts/export-release.sh`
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
- `turn`: composing a session turn's prompt: a caller's template, then the digest, events and user messages in their data delimiters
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

brigada is developed in a development repository, and issues are tracked there; the public repository gets one commit per release (Releasing, below). A commit that does work on an issue of the development repository ends its body with a line of its own, `Refs <owner>/<repo>#N`, with the development repository's name, before any trailers. It never writes a bare number: the history up to the split shares the public repository's numbers, so a bare `#N` is ambiguous. The issue is closed by hand after the merge to main. `(issue #N)` in prose, as CHANGELOG.md writes it, closes nothing. The pull request that takes landed work to the development repository's main carries no `Closes` line for such an issue, so merging it closes none. The release commit on the public repository carries no `Refs` or `Closes` line.

## Review

Every change is reviewed by another model: one from a different family than its author's when one is available (`review.family=prefer`), else another agent of the author's family, or the author's own agent in a fresh session. `brigada review --branch <branch>`.

A design change starts with an issue, then amends `docs/design/` or `docs/product.md` on a branch, is reviewed as above and goes to main in a pull request before any implementation is asked for. A bug or a small feature needs only an issue number or a one-paragraph statement.

## Bug severity

Label a bug `critical` or `major`; no label means minor, which ships when convenient. Severity is for bugs only.

- `critical`: data loss, a security hole, or brigada cannot work. Fix it now and release a patch.
- `major`: a wrong result or a broken view for many users, with no easy way around it. No release until it is fixed.

## Releasing

The public repository gets one commit per release, made from a commit of the development repository. Opening the pull request, merging, tagging, publishing and anything done to a public issue need the user's approval.

Before a release, close in the development repository's tracker each of its issues that is still open and fully shipped, citing its commit; leave partly done ones open. Find the shipped ones from the commits' `Refs` lines, not from CHANGELOG.md: the changelog names only issues of the public repository. Answer or close those on the public tracker, with the user's approval, and skip a `#N` the changelog uses only as an example. This lists the public numbers to look up:

    grep -o '#[0-9]\+' CHANGELOG.md | sort -u

Do not tag while an open bug blocks the release (Bug severity, above): look in the development repository's tracker for open issues labelled `critical` or `major`.

1. Set the release's version and date in CHANGELOG.md, and pick as the source commit one that holds them and has green CI.
2. In the development checkout, run `scripts/export-release.sh <source-commit> <public-checkout>`, where the public checkout is a clean one at the head of the public main. The script makes its files those of the source commit, keeps the public version of the `keep` paths and leaves out the `omit` paths of `scripts/export-release.list`, scans the result with guard, gitleaks and for the development repository's name and address, and runs the Checks commands there. It leaves the result staged and never commits, tags, pushes or fetches.
3. Commit the result once as `Release vX.Y.Z`, with the head of the public main as that commit's only parent, and open a pull request to the public main.
4. On green CI and the user's approval, merge it so that main gains that one commit and no merge commit, then tag the commit `vX.Y.Z` and push the tag.
5. Record the source commit in the development repository. Never name it publicly: not in the release commit, the pull request, the tag or the release notes.

A `keep` file stays at its public version, which can be older than the source and fail a check (for example `default_check` in `.brigada/project.yaml`). Then, with the user's approval, update that file in the public checkout after the export, and there rerun the failed check, the checks after it (the script stops at the first failure) and `go run ./internal/tools/guard`. Make sure the edit names nothing private, and include it in the release commit. A failure in any other file is fixed in the development repository and exported again into a clean public checkout.

## Handing work to the foreman

A coding session outside brigada that hands work to the foreman, or follows it, uses the brigada-operator skill (`skills/brigada-operator/SKILL.md`), whatever its agent CLI. Approved work lands on the branch the project's `land_target` setting names. Where that is the `brigada/landed` staging branch and `after_land` names `.brigada/after-land.sh`, the script opens or refreshes the pull request to main.

## Public repository

Never commit secrets, tokens, private hostnames or private IP addresses. `guard` enforces part of this.

## Files brigada manages

`brigada init` writes `.brigada/project.yaml`. Change `default_check` by editing that key and running `brigada project import`. Of the file's other keys, init writes `schema`, `repo`, `instructions`, `skills_dir` and `instructions_base`; `check_timeout_minutes`, `land_target`, `approval_protected_paths` and `retro_min_tasks` are the user's.


The foreman's editable project instructions live in `.brigada/instructions/foreman.md`; import changes with `brigada project import`.
