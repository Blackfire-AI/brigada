---
name: dependency
description: Adding, upgrading, or removing a software dependency.
---

# dependency

1. State need: what new/changed dependency is for, why existing one or
   standard library not cover it.
2. Update lockfile (and manifest) with exact version; record any
   transitive change it pulls in.
3. Check license of everything added: compatible with project's, and
   reflected in license notices (NOTICE, THIRD_PARTY_NOTICES or project's
   equivalent).
4. Check new versions for known vulnerabilities with project's scanner
   or advisory database; record result.
5. Run package's tests; note any transitive effect on imports or
   behavior change causes.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
