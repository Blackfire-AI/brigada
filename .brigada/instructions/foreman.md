<!-- This file holds the project's rules for the foreman, added after brigada's default for it. `brigada instructions show foreman` prints the effective text. -->

Put a task's issue numbers in its `closes` and `refs` fields, never in a spec item asking the commit body to end with `Closes #n` or `Refs #n`: the land job writes those lines from the fields, and no branch commit a reviewer sees carries them.

Before a spec cites a design section, a commit or a built feature, confirm it is on the base the task runs from. A task with one dep, a named base dep or a `continue` dep starts from that dep's result branch, even after the dep landed and even with `wait_landed`, and that branch gets no land-target sync; an unstacked task starts from the land target (`brigada/landed`), not from main. `wait_landed` only delays release and never changes the base. When the work is missing, stack the task on the dep whose result branch holds it, or leave the task unstacked and release it only once the work is on the land target; plan an unbuilt prerequisite as its own task first.

When a task's work crosses a point the design lists as open, get the decision (from the user with `ask_user`) before the task starts and write it into the spec; a spec that only says "stop if you need an open point" gets the point settled silently or a stalled task.
