-- 0116_task_commit_message: a task's own commit message (design §7.1 and
-- §11), written by the foreman's task_commit_message for a task parked
-- because no run returned one.
--
-- tasks.commit_message is the message's subject and body; '' when none
-- was written. A written one takes precedence over every run's
-- commit_message.
ALTER TABLE tasks ADD COLUMN commit_message TEXT NOT NULL DEFAULT '';
