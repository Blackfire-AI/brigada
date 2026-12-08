<!-- This file holds the project's rules for the reviewer, added after brigada's default for it. `brigada instructions show reviewer` prints the effective text. -->
Changelog entries are own tasks here: missing changelog entry is not a miss.

The land job writes the landed commit's message itself, from the worker's optional commit_message (in the result block, not the diff) and the task's issue lines; it never reads the branch commits' messages, which may be the runner's generic one. Never ask to amend the branch commit's message or for a `Closes`/`Refs` line on it.
