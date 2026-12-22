# Backups and recovery

## 10. Backups and recovery

[Back to the guide](../GUIDE.md) · [Previous: The record and stats](09-record.md) · [Next: The foreman's harness](11-foreman-harness.md)

Set `snapshot_dir` in the config file to an absolute directory outside the state directory. A running engine then copies the whole store there through SQLite's backup interface, as `store-<UTC time>.db`, whenever there is no snapshot or the newest one is more than a day old, and keeps the last seven. The check looks at the directory, so an engine that idles out and restarts still snapshots daily. A failed snapshot is retried an hour later.

If the store is lost or damaged, stop the engine, then:

```sh
brigada recover
```

- `--snapshot-dir DIR` names a directory other than the config's.
- `--repo <origin-url>`, repeatable, names a repo whose plan files to apply beyond those of the snapshot's projects. With no snapshot, at least one `--repo` is required: the bare command has nothing to rebuild from.

`recover` moves the old store aside, restores the newest snapshot into a fresh store, and applies the plan files from the repos' `brigada/plans` branches, with the newer of snapshot and file winning. It refuses while the engine runs.

`recover` itself runs git with your own credentials and the engine stopped: it asks the remote for the default branch (`git ls-remote --symref <repo> HEAD`) only of a `--repo` repository the snapshot does not know, and fetches the plan files of the projects. A failure for one repository is a warning in the report while the others are still recovered ([how recover runs git](../design/13-lifecycle.md#the-engines-own-git)).

**Restored:** everything in the snapshot, as of the moment it was taken, and, from the plan files after that, the plans, their task states, branches and open questions.

**Not restored:**

- what happened after the snapshot, other than plans rebuilt from their files;
- transcripts and check logs, if their files are lost: the snapshot copies the SQLite store only, and those live in `artifacts/` in the state directory;
- task specs and check commands for tasks rebuilt from a plan file, which carries neither. A task that was mid-flight (running, checking or reviewing) has no job any more and waits at `needs_foreman` for the foreman.

With no snapshot at all, the store starts empty and is rebuilt from plan files alone, so messages, transcripts and outcomes are gone and the dispatcher's scores start again from the prior.

Recovery also raises the *fence epoch*, a counter that makes every lease from before the recovery invalid, so a runner that was running through it cannot write into the rebuilt store. Dispatch is held for one lease window, so such runners stop their workers first. The tokens are not in the store, so clients, runners and the foreman keep working, and runners register again on their next poll.

[Back to the guide](../GUIDE.md) · [Previous: The record and stats](09-record.md) · [Next: The foreman's harness](11-foreman-harness.md)
