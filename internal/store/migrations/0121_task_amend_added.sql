-- 0121_task_amend_added: which tasks an amendment added are still to be
-- judged by the plan review's verdict (design §6.2 and §6.3).
--
-- tasks.amend_added is 1 from plan_amend adding the task to a plan under
-- review until the verdict releases or holds it, and 0 otherwise. A
-- respecified task keeps its value, so the verdict holds an addition
-- past approval_max_tasks and never a task that was only respecified.
ALTER TABLE tasks ADD COLUMN amend_added INTEGER NOT NULL DEFAULT 0;
