---
name: surface-parity
description: Keeping equivalent behavior consistent across multiple interfaces.
---
<!-- brigada: version=1.8.0 digest=3023177d29d87e6b5c9b2bce7dda6c897b53978e93567d0f69e7c7dee8027686 -->

# surface-parity

1. List sibling surfaces behavior belongs to among CLI, API, MCP tools, UI; name the one this change starts from. To find them all, search the repo for a sibling field or option that already reaches every surface and follow each place it appears: mirrored structs, tool or flag schemas, positional reads and writes, renderers, saved or exported files, and documents that tests compare against registered interfaces.
2. Add behavior to each applicable surface, following that surface's own conventions for options, errors, output.
3. For surface behavior cannot reach, say why not in summary — technical reason, not silence.
4. Test each added surface way that surface is tested, same expected behavior everywhere.
5. Keep names, defaults, error wording equivalent across surfaces, so user of two reads one feature.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
