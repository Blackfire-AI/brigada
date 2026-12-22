-- 0105_roles: the role registry (roles.md §5). A role is a settings
-- entry, never code: `roles` holds one row per role the user added, and
-- the engine reads its definition file at turn time, so only the file's
-- path is stored, never its text. project_id is the project the role is
-- bound to, NULL for a role bound to none. The name is the definition
-- header's `role` field (roles.md §3), unique within its project and
-- unique among the roles bound to no project: two partial indexes,
-- since a UNIQUE over a NULL project would let every such name repeat.
--
-- `role_inbox` is a role's inbox, shaped on foreman_inbox (0013): one
-- row per event a role's turn must carry, following it through the turn
-- as pending, delivered and consumed; job_id names the turn a delivered
-- row belongs to and attempts counts the failed turns that carried it.
--
-- A role's turn is a task-less job of kind 'role'. SQLite cannot alter a
-- CHECK in place; Go edits the jobs kind and pairing CHECKs in the
-- migration's transaction (widenRoleChecks), leaving every row, index
-- and foreign key reference untouched, as 0084 did for 'sync'. No store
-- before this migration holds a role, so there is nothing to backfill.
CREATE TABLE roles (
    id              INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused: 'role:<id>' keys the role's session and turns
    name            TEXT NOT NULL,                 -- the definition header's `role` field (roles.md §3)
    project_id      INTEGER REFERENCES projects(id) ON DELETE CASCADE, -- the project the role is bound to; NULL = bound to none (roles.md §5)
    definition_path TEXT NOT NULL,                 -- absolute path of the user's definition file, read at turn time and never copied
    performer       TEXT NOT NULL CHECK (performer IN ('agent', 'person')), -- who fills the role now (roles.md §5)
    harness         TEXT NOT NULL DEFAULT '',      -- an agent performer's CLI; '' for a person
    model           TEXT NOT NULL DEFAULT '',      -- an agent performer's model; '' for a person
    effort          TEXT NOT NULL DEFAULT '',      -- an agent performer's reasoning-effort level; '' = the CLI's own default
    person_label    TEXT NOT NULL DEFAULT '',      -- a person performer's label; '' for an agent
    session         TEXT NOT NULL CHECK (session IN ('fresh', 'resume')), -- fresh: every turn a new session; resume: turns continue one (roles.md §5)
    abilities       TEXT NOT NULL DEFAULT '[]',    -- JSON array of ability names from the catalogue (roles.md §7), stored as given
    wakes           TEXT,                          -- JSON, stored as given; NULL = none given
    budgets         TEXT,                          -- JSON, stored as given; NULL = none given
    record_repo     TEXT NOT NULL DEFAULT '',      -- storage: the git repository holding the role's record (roles.md §6); stored only
    record_dir      TEXT NOT NULL DEFAULT '',      -- storage: the record's folder in that repository; stored only
    communication   TEXT,                          -- JSON communication settings, stored only; NULL = none given
    session_gen     INTEGER NOT NULL DEFAULT 0,    -- the role's session generation, bumped when its session rotates
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL
);

-- A name is unique within its project, and unique among the roles bound
-- to no project.
CREATE UNIQUE INDEX roles_project_name ON roles(project_id, name) WHERE project_id IS NOT NULL;
CREATE UNIQUE INDEX roles_projectless_name ON roles(name) WHERE project_id IS NULL;

CREATE TABLE role_inbox (
    event_id INTEGER PRIMARY KEY REFERENCES events(id),
    role_id  INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    state    TEXT NOT NULL,                        -- pending, delivered or consumed, as foreman_inbox
    job_id   INTEGER REFERENCES jobs(id),          -- the turn a delivered row belongs to
    attempts INTEGER NOT NULL DEFAULT 0            -- the failed turns that carried the row
);

-- The wake's two reads: a role's pending rows, and the live turn that
-- answers for them.
CREATE INDEX role_inbox_pending ON role_inbox(role_id, state);
