-- 0128_pause_abandoned: what the engine keeps to find its own drain pause
-- abandoned (§8.3 "An abandoned drain", §11), on the pause's own row in
-- pauses. Only the engine's live pause (project_id NULL) is ever stamped;
-- on every other row, and on every pause older than these columns, the
-- three are NULL, so a live drain pause an older binary left starts with
-- no ended job, no event and no entry, and its 5 minutes run from the
-- later of its start and the engine's.
--
-- last_job_ended_at is when a job, of any project or none, last stopped
-- being leased or running under the pause: the moment it ended, not the
-- sweep that saw it. NULL while none has.
ALTER TABLE pauses ADD COLUMN last_job_ended_at TEXT;

-- abandoned_at is when the pause was first found abandoned, in the
-- transaction that appended its one drain_abandoned event: while it is
-- set no second event, and so no second notification, is made.
ALTER TABLE pauses ADD COLUMN abandoned_at TEXT;

-- abandoned_raised_at is when the engine that runs now raised the needs-you
-- entry, which stands while this is set on a live pause of origin drain.
-- An engine's start clears it (RecordInstance): the entry returns 5
-- minutes after that start while the pause still stands.
ALTER TABLE pauses ADD COLUMN abandoned_raised_at TEXT;
