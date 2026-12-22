---
name: refactor
description: Restructuring code while preserving observable behavior.
---
<!-- brigada: version=1.8.0 digest=f72ba54a71064353c98c707ab57e270ef7a0e8080739f761cd224056a793c1c7 -->

# refactor

1. Name public API surface code exposes — functions, types,
   flags, output, stored shapes — and carry it across unchanged:
   refactor makes no public API change.
2. Restructure in small steps, each leaving code building and
   behavior identical; move code before changing it, one commit-sized
   step at a time.
3. Leave existing tests untouched and passing; test that must
   change to pass marks behavior change, not refactor — stop and
   reconsider there.
4. Update docs only for renamed names docs still spell
   old way; add no new prose for moved code.
5. Add a CHANGELOG.md entry only when the task's spec
   asks for one; never claim behavior change.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
