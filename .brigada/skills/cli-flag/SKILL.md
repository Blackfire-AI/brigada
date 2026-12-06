---
name: cli-flag
description: Adding or changing a command-line flag or argument.
---
<!-- brigada: version=1.8.0 digest=9c0e0f5cbbaf7563a14f1b641fd141c1bc5ef46eca72311dd25db194ed363ef8 -->

# cli-flag

1. Register the flag on command with type and default, beside siblings, using command's own flag-adding helper.
2. Write help text (one-line abstract) and usage text (long line with value placeholder) in command's existing voice.
3. Update docs: command's synopsis and explanatory sentence under it, plus any flag table listing command's flags.
4. Add success test that runs command with flag and asserts behavior it causes, and usage-error test that runs it with flag misspelled, missing, or given invalid value and asserts error.
5. State compatibility in summary: default when flag absent, earlier spellings kept or removed, any environment or config equivalent.
6. Check sibling surfaces — same behavior on CLI, API, MCP tools, UI — and add flag to each that applies, or say in summary why surface does not take it.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
