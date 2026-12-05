-- 0100_landing_check_reuse: an identical tree is not checked again
-- (design §7.1).
--
-- jobs.check_record is, on a work or fix job whose check ran and passed,
-- the digest of what that check ran: the check command and the setup the
-- runner ran before it, as the runner reported it with the completion.
-- '' on every other job, on a job whose check did not run or did not
-- pass, and on every job that predates the column — whose landing
-- therefore runs its check as before.
--
-- landings.check_reused_job is the job whose passing check the landing
-- reused instead of running the check again: the job that pushed the
-- approved head, when the squashed result had that head's tree and the
-- recorded command and setup were the ones the land job would run. 0 on a
-- landing that ran its check (or had none to run), and on every landing
-- that predates the column.
ALTER TABLE jobs ADD COLUMN check_record TEXT NOT NULL DEFAULT '';
ALTER TABLE landings ADD COLUMN check_reused_job INTEGER NOT NULL DEFAULT 0;
