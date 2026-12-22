-- 0136_stale_land_ref_commit: a stale waiting-ref mark may name the
-- forgotten commit. The runner drops the ref only while that commit is on
-- the ref and absent from the target; a NULL mark keeps the unconditional
-- drop of older versions. The job column persists the commit carried by
-- the lease beside drop_waiting_ref.

ALTER TABLE stale_land_refs ADD COLUMN commit_sha TEXT;
ALTER TABLE jobs ADD COLUMN drop_waiting_commit TEXT NOT NULL DEFAULT '';
