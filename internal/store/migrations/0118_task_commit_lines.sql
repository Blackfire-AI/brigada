-- 0118_task_commit_lines: the lines a task requires in its landed commit
-- message (design §6.1 and §11).
--
-- tasks.commit_lines is a JSON array of whole lines, set by plan_create
-- and plan_amend's add and respec; '[]' for none, as on every task that
-- predates the column.
ALTER TABLE tasks ADD COLUMN commit_lines TEXT NOT NULL DEFAULT '[]';
