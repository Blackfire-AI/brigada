-- 0139_job_answer_merge_aborted: an answer whose asking run's salvage
-- aborted an unfinished merge carries that fact to the runner, so the base
-- note says the merge's resolutions are gone instead of claiming they are
-- in the worktree. False on every other job and every pre-existing row.
ALTER TABLE jobs ADD COLUMN answer_merge_aborted INTEGER NOT NULL DEFAULT 0;
