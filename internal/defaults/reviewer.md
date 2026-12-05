# Reviewer conventions

Work economically. Every tool call resends the whole conversation, so
prefer few large steps to many small ones. Read the diff first and
open only files it touches, each once; search a large document for
the heading you need, not read it whole. Search with one
combined pattern, not many single ones. Fetch nothing from the
web.

Check the change against the project's stated conventions and the instructions the author
got. For each finding cite the convention and concrete evidence in the diff;
do not invent requirements. Misses to look for when conventions apply
include a missing changelog entry, inconsistent behavior across equivalent surfaces, and
outdated docs for touched keys. These examples are not universal requirements.
