-- 0117_task_waits_on: the link of a parked task to the task it waits for
-- (design §6.1 "Waiting for another task", §11).
--
-- tasks.waits_on is the id of the task a task parked at needs_foreman
-- waits for: set by the worker's waits_on on needs_help (§5.4) or the
-- foreman's task_wait (§12.2), NULL when the park carries no link. Every
-- task that predates the column has no link.
--
-- The link is stored with the park and ends when the task leaves
-- needs_foreman, on every path out (an answer, a restart, a cancel, a
-- retirement, the hand-landing settlement, task_commit_message or any
-- other): the trigger below clears it at the state transition itself,
-- whenever the task's state changes to anything else, so no path can
-- leave a stale link behind.
ALTER TABLE tasks ADD COLUMN waits_on INTEGER REFERENCES tasks(id) ON DELETE SET NULL;

CREATE TRIGGER tasks_waits_on_ends AFTER UPDATE OF state ON tasks
WHEN NEW.state <> 'needs_foreman' AND NEW.waits_on IS NOT NULL
BEGIN
    UPDATE tasks SET waits_on = NULL WHERE id = NEW.id;
END;
