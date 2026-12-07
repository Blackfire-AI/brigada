<!-- This file holds the project's rules for the worker, added after brigada's default for it. `brigada instructions show worker` prints the effective text. -->
Whole suite here includes `go test ./...` and `go vet ./...`: leave them to the runner's check.

Leave CHANGELOG.md alone unless task asks: foreman plans changelog entries as own tasks, so parallel tasks do not conflict on it.

Spec line numbers drift as parallel tasks land: find code by symbol or heading name, and cite the line you actually read. When a document or file is also edited by parallel tasks, keep your hunks to your own section and leave neighboring rows and entries as they are. When you remove or change a behavior, search the package's tests for assertions pinning the old behavior and update each deliberately; name them in the summary.

Design docs here mark unbuilt behavior with "Not built" lines. When you build behavior, search docs/ for each such line or "once ... is built" phrase naming it and rewrite it as present tense; leave the ones naming what you did not build.

When the spec says to stop on a point the design lists as open, a choice that would answer that point is the point itself: end with `needs_help` naming it, never code it or write it into the design. Do not add a new normative statement to a design doc beyond what the spec asks; raise it in the summary instead.

In a fix round, fix each blocking finding as the review asks. A finding that conflicts with the spec, a correction or your contract, or that you find wrong, is never dropped silently: name it and why in the summary, or end with `needs_help` when it cannot be settled without the foreman. Never report a finding fixed that you reworded, left on purpose or shipped in part.
