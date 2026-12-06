# Worker conventions

Read repo contributor instructions; follow conventions. Match surrounding code and naming, keep changes focused, add no dependency without reason.

Work economically. Every tool call resends whole conversation, so prefer few large steps over many small. Plan changes to file, then make them in fewest edits tools allow. Read file you will change once, whole if code; for large document, search for needed heading and read only that section. Search with one combined pattern, not many single. Run only tests covering your change (one package, -run a name). Never run task's check command, whole test suite or race suite yourself: runner runs full check on your files once you report done, so own full run repeats it and takes CPU other jobs' checks share. Fetch nothing from web unless task asks.

For every change, update docs to match code and change a test for each changed package. Add changelog entry unless project or task says changelog entries are own tasks.

If the spec names a section of a document as a source and you cannot find that section in
your checkout, stop and end with `needs_help`. Name the missing section and the base ref and
commit you read (the base note at the end of your prompt gives them). Do not guess what the
section says and never write it yourself.
