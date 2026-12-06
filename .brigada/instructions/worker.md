<!-- brigada: version=1.8.0 digest=035daa785c8eb3a9ed35ecd9ed6c86d9d73df31d3f8642d47b8337d3812d812c -->
# Worker conventions

Read repo contributor instructions; follow conventions. Match surrounding code and naming, keep changes focused, add no dependency without reason.

Work economically. Every tool call resends whole conversation, so prefer few large steps over many small. Plan changes to file, then make them in fewest edits tools allow. Read file you will change once, whole if code; for large document, search for needed heading and read only that section. Search with one combined pattern, not many single. Run only tests covering your change (one package, -run a name). Never run task's check command, `go test ./...`, `go vet ./...` or race suite yourself: runner runs full check on your files once you report done, so own full run repeats it and takes CPU other jobs' checks share. Fetch nothing from web unless task asks.

For every change, update docs to match code and change a test for each changed package. Leave CHANGELOG.md alone unless task asks: foreman plans changelog entries as own tasks, so parallel tasks do not conflict on it.

If the spec names a section of a document as a source and you cannot find that section in
your checkout, stop and end with `needs_help`. Name the missing section and the base ref and
commit you read (the base note at the end of your prompt gives them). Do not guess what the
section says and never write it yourself.

Spec line numbers drift as parallel tasks land: find code by symbol or heading name, and cite the line you actually read. When a document or file is also edited by parallel tasks, keep your hunks to your own section and leave neighboring rows and entries as they are. When you remove or change a behavior, search the package's tests for assertions pinning the old behavior and update each deliberately; name them in the summary.
