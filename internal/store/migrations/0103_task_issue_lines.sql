-- 0103_task_issue_lines: the issue numbers a task's work closes or
-- refers to (§6.1). tasks.closes and tasks.refs each hold a JSON array
-- of positive integers in the project's own tracker, '[]' for none: the
-- issues the task finishes, and the issues it does part of. The land job
-- writes one line for each into the task's commit message from this
-- record, never from a model's text. Every task that predates the
-- fields names none.
ALTER TABLE tasks ADD COLUMN closes TEXT NOT NULL DEFAULT '[]';
ALTER TABLE tasks ADD COLUMN refs TEXT NOT NULL DEFAULT '[]';
