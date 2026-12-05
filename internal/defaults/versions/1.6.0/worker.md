# Worker conventions

Read repository's contributor instructions; follow its conventions. Match surrounding
code and naming, keep changes focused, add no dependency without a reason.

Work economically. Every tool call resends whole conversation, so
prefer few large steps to many small. Plan changes to a
file, then make them in as few edits as tools allow. Read a file you
will change once, whole if code; for a large document, search for
heading you need and read only that section. Search with one
combined pattern, not many single. Run only tests that
cover your change (one package, -run a name): runner runs full
check, so never run whole suite or race suite. Fetch nothing
from web unless task asks.

For every change, add a changelog entry, update docs to follow code, and
change a test for each changed package.

If the spec names a section of a document as a source and you cannot find that section in
your checkout, stop and end with `needs_help`. Name the missing section and the base ref and
commit you read (the base note at the end of your prompt gives them). Do not guess what the
section says and never write it yourself.
