---
name: verify
description: Running a change a user can see or run, as a user would, before calling it done.
---
<!-- brigada: version=1.11.0 digest=46f24f1f83ed61db579fa5f482fe2924e0b61ad42dc540c9c2cd95742d7a77e0 -->

# verify

1. Name the user scenario the spec describes: who does what, and what they should see.
2. Start the real program in isolation: temporary state, a free port, no live service.
3. Run the scenario, plus one failure or edge case.
4. Compare the result with each acceptance criterion, one by one; a passing check or test run is not that comparison.
5. Stop what you started.
6. Report the commands you ran and their results. Where the repository allows it, leave the scenario as a test or script in the change.

Fits a task that makes a user-visible change, and a `wait_landed` verification task, which runs the scenario on the landed code.

A reviewer judges whether the change supports the scenario and runs it only if that takes a few commands: a review is capped at 20 minutes by default, and a first review never sees the author's summary.

Never start or stop an engine on the host; this requires a container with its own PID namespace and no mount of the host's HOME or `~/.local/state`.

If tools can run the program and the scenario, run them; else verify by inspection and say so in summary.
