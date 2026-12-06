<!-- This file holds the project's rules for the worker, added after brigada's default for it. `brigada instructions show worker` prints the effective text. -->
Whole suite here includes `go test ./...` and `go vet ./...`: leave them to the runner's check.

Leave CHANGELOG.md alone unless task asks: foreman plans changelog entries as own tasks, so parallel tasks do not conflict on it.

Spec line numbers drift as parallel tasks land: find code by symbol or heading name, and cite the line you actually read. When a document or file is also edited by parallel tasks, keep your hunks to your own section and leave neighboring rows and entries as they are. When you remove or change a behavior, search the package's tests for assertions pinning the old behavior and update each deliberately; name them in the summary.
