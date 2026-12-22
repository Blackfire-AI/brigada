-- 0130_releases: the release job's record (§7.1 "The release job", §11).
-- `releases` holds one row per accepted release request, from the request
-- to how it settled; a refused request has no row. No store before this
-- migration holds a release, so there is nothing to backfill.
--
-- state is where the release stands:
--   requested      accepted; no candidate commit yet
--   ci_wait        the candidate is on its branch and waits for green CI
--   held           green CI, waiting for the user's approval
--   pushing        the candidate is being pushed to the default branch
--   after_release  pushed; the after_release command is to run or runs
--   settled        over; outcome says how
-- A release is live until it is settled, and a project has at most one
-- live release: the partial unique index below.
--
-- outcome is '' until the release settles, then one word. It carries no
-- CHECK, so a later outcome needs no migration: released, not_on_target
-- (the sha is not in the land target, or names no single commit),
-- already_released (it is already in the default branch), conflict, red,
-- ci_timeout, rejected, default_moved, push_refused and error (a phase
-- whose errors outlasted its retries, whose job ended without an answer,
-- or whose branches the remote does not have).
--
-- commit_issues holds one JSON object once phase 1 has read the released
-- commits: {"issues": [{"number": N, "commits": [{"sha": "...",
-- "subject": "..."}]}], "left_out": K}. Its default, [], is a release
-- whose commits were never read: no issues and none left out.
--
-- A release's runner job is a task-less job of kind 'release', which
-- always names its project. SQLite cannot alter a CHECK in place; Go edits
-- the jobs kind and pairing CHECKs in the migration's transaction
-- (widenReleaseChecks), leaving every row, index and foreign key reference
-- untouched, as 0105 did for 'role'.
CREATE TABLE releases (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused: the id names the candidate branch and the commit trailer
    project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    requester          TEXT NOT NULL CHECK (requester IN ('role', 'user')), -- who asked
    requester_role_id  INTEGER REFERENCES roles(id) ON DELETE SET NULL, -- the asking role; NULL for the user, and once the role is removed
    requester_address  TEXT NOT NULL DEFAULT '',   -- the asking role's address at the request; '' for the user
    sha                TEXT NOT NULL,              -- the commit as asked: 7 to 40 hexadecimal digits
    resolved_sha       TEXT NOT NULL DEFAULT '',   -- the full commit id it resolved to; '' until resolved
    issues             TEXT NOT NULL DEFAULT '[]', -- JSON array of the issue numbers the request names
    commit_issues      TEXT NOT NULL DEFAULT '[]', -- JSON array of the issue numbers the released commits name
    land_target        TEXT NOT NULL,              -- the branch released from, as set at the request
    default_branch     TEXT NOT NULL,              -- the branch released to, as recorded at the request
    old_default_head   TEXT NOT NULL DEFAULT '',   -- the default branch's head the candidate was merged onto
    candidate_commit   TEXT NOT NULL DEFAULT '',   -- the candidate merge commit M
    candidate_branch   TEXT NOT NULL DEFAULT '',   -- the branch M was pushed to
    state              TEXT NOT NULL DEFAULT 'requested'
                       CHECK (state IN ('requested', 'ci_wait', 'held', 'pushing', 'after_release', 'settled')),
    outcome            TEXT NOT NULL DEFAULT '',   -- how it settled; '' while live
    reason             TEXT NOT NULL DEFAULT '',   -- the outcome's words: a conflict's files, git's text of a refused push
    ci_wait_started_at TEXT,                       -- when the CI wait began; NULL before it
    ci_result          TEXT NOT NULL DEFAULT '',   -- the last CI answer for M; '' = none read
    ci_url             TEXT NOT NULL DEFAULT '',   -- that answer's status page
    ci_reason          TEXT NOT NULL DEFAULT '',   -- why CI is not green, or could not be read
    approved_gate      TEXT,                       -- the value gate_release had when the user approved; NULL until then
    push_unclear       INTEGER NOT NULL DEFAULT 0 CHECK (push_unclear IN (0, 1)), -- 1: a push of M to the default branch may have reached the remote and gave no clear answer
    after_release      TEXT NOT NULL DEFAULT '',   -- the after_release command's result; '' = none
    candidate_job      INTEGER REFERENCES jobs(id) ON DELETE SET NULL, -- the job that makes the candidate
    push_job           INTEGER REFERENCES jobs(id) ON DELETE SET NULL, -- the job that pushes it to the default branch
    after_release_job  INTEGER REFERENCES jobs(id) ON DELETE SET NULL, -- the job that runs after_release
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    settled_at         TEXT,                       -- when it settled; NULL while live
    CHECK ((requester = 'role') = (requester_address <> '')),
    CHECK (requester = 'role' OR requester_role_id IS NULL),
    CHECK ((state = 'settled') = (settled_at IS NOT NULL)),
    CHECK (state <> 'settled' OR outcome <> '')
);

-- One live release per project.
CREATE UNIQUE INDEX releases_live ON releases(project_id) WHERE state <> 'settled';
-- A project's releases, newest last.
CREATE INDEX releases_project ON releases(project_id, id);
