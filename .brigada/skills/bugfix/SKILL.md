---
name: bugfix
description: Correcting behavior that fails for a particular case.
---
<!-- brigada: version=1.8.0 digest=c36c6f4b815f3e3de7af8d6d2ab523be158b7fde460b323ca312151cb3dc9503 -->

# bugfix

1. Reproduce bug with new test that fails on the current code;
   name test after broken behavior.
2. Find the cause: read failing path, cite wrong file and line,
   check neighboring code for same fault.
3. Fix at cause, not symptom; keep change
   minimal, match surrounding style.
4. Run new test around fix: must fail before fix, pass
   after it. Run package's other tests too.
5. Update docs when fix changes documented behavior.
   Add a CHANGELOG.md entry only when the task's spec
   asks for one.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
