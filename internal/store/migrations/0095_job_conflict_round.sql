-- 0095_job_conflict_round: a conflict round's fix job (§7.1 conflict
-- rounds). jobs.conflict_ref is the published ref the landing's squash
-- conflicted on — the land target, or the waiting ref under the ask and
-- never gates — which the job's grant names so the runner merges its head
-- into the worktree before the worker starts; NULL for every other job.
-- jobs.merged_head is the head of that ref the runner merged, read from
-- the job's result when it completes, so the review after the round can
-- name it; NULL until then and for every other job. Every job that
-- predates the columns is no conflict round.
ALTER TABLE jobs ADD COLUMN conflict_ref TEXT;
ALTER TABLE jobs ADD COLUMN merged_head TEXT;
