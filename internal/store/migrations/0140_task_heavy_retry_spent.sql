-- 0140_task_heavy_retry_spent: tasks.heavy_retry_spent is 1 once the engine
-- queued the task's one extra heavy attempt (§8), 0 otherwise. A restart
-- the foreman or the user asks for resets it to 0; an automatic restart
-- keeps it. No store before this migration holds one, so there is nothing
-- to backfill.
ALTER TABLE tasks ADD COLUMN heavy_retry_spent INTEGER NOT NULL DEFAULT 0;
