-- 0127_role_schedules: a role's schedules (roles.md §5 "Schedules"), the
-- cron entries that wake it at a time. A role holds at most 5; the engine
-- checks the entries (name, cron, tz, text) before it stores them, and
-- UNIQUE(role_id, name) is the backstop for a repeated name. The rows go
-- with the role (ON DELETE CASCADE), as role_inbox does.
--
-- next_due is the next matching instant, in the store's time format, found
-- from the time the entry was added or its cron or tz changed: the first
-- match strictly after that time, so an entry never fires for the past. A
-- change of text alone keeps next_due and the last_* columns. last_fired_at,
-- last_outcome and last_job record the last firing; they are empty here
-- ('' and NULL) because nothing fires from this table yet. No store before
-- this migration holds a schedule, so there is nothing to backfill.
CREATE TABLE role_schedules (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    role_id       INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,                 -- ^[a-z0-9][a-z0-9-]*$, at most 40 bytes; unique within the role
    cron          TEXT NOT NULL,                 -- five numeric fields, as internal/schedule parses them
    tz            TEXT NOT NULL DEFAULT '',      -- an IANA zone name; '' is UTC
    text          TEXT NOT NULL,                 -- what the wake says to the role
    next_due      TEXT NOT NULL,                 -- the next matching instant, UTC, the store's time format
    last_fired_at TEXT,                          -- when the last firing happened; NULL = never fired
    last_outcome  TEXT NOT NULL DEFAULT '',      -- how the last firing ended; '' = never fired
    last_job      INTEGER,                       -- the job of the last firing; NULL = none
    UNIQUE (role_id, name)
);
