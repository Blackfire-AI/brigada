-- 0141_plan_approved_shape: plans.approved_shape_json is the plan's
-- approved-shape baseline (§6.3 "Kept shape and amendment growth"), the
-- JSON object {tasks, verification_runs, est_tokens_high, est_usd_high,
-- est_wall_seconds_high} of its kept shape, an unknown estimate left out;
-- NULL while none is stored. It is store-only: the plan file never carries
-- it. No plan before this migration holds one, and nothing is backfilled:
-- an active plan's first plan_amend stores it from the shape before the
-- amendment.
ALTER TABLE plans ADD COLUMN approved_shape_json TEXT;
