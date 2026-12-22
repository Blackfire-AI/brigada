-- 0138_job_is_answer: the fix job that carries the foreman's answer to
-- the worker's question (§3). jobs.is_answer marks it so the runner runs
-- its worker even when a conflict merge is clean: between the question
-- and the answer the target can move and a conflicted merge become clean,
-- and the answer must still reach the worker. False on every other job,
-- and on every job that predates the column.
ALTER TABLE jobs ADD COLUMN is_answer INTEGER NOT NULL DEFAULT 0;
