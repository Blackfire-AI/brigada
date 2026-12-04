-- 0096_retro_offers: the retro's store (design §14.1, §11).
--
-- tasks.retro marks a retro task: an implement task with the retro
-- field set (§6.1, §14), 1 for a retro and 0 for every other task.
-- Every task that predates the column is no retro.
--
-- retro_offers holds one row per offer the engine made (§14.1): the
-- project, the offered tasks in the order they settled — a JSON array
-- of {"task_id", "flags": [...]}, at most 12 — and when it was offered.
-- An offer ends one of two ways: retro_task_id names the retro task
-- bound to it, or lapsed_at is the engine clock when the next plan's
-- close let it lapse (retro_lapsed); an offer with neither is open, and
-- a project has at most one open offer. applied_commit is the landed
-- commit of the bound retro once its texts were applied (§14.4), NULL
-- until then. The task ids carry no foreign key, as a publication's job
-- does not (0092): the offer is the record of what was offered.
--
-- retro_cursors keeps the retro cursor of each project (§14.1): the
-- last task given to a retro (task_id) and the moment it settled
-- (settled_at), the position in the order tasks settled. Tasks at or
-- before it are never offered again. A project with no row has no
-- cursor yet: every flagged task it settled counts. The row is written
-- when an offer is bound, and by a recovery that had no snapshot.
ALTER TABLE tasks ADD COLUMN retro INTEGER NOT NULL DEFAULT 0 CHECK (retro IN (0, 1));

CREATE TABLE retro_offers (
    id             INTEGER PRIMARY KEY,
    project_id     INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    tasks          TEXT NOT NULL DEFAULT '[]',
    offered_at     TEXT NOT NULL,
    retro_task_id  INTEGER,
    lapsed_at      TEXT,
    applied_commit TEXT,
    CHECK (retro_task_id IS NULL OR lapsed_at IS NULL)
);

CREATE INDEX idx_retro_offers_project ON retro_offers(project_id, id);
CREATE UNIQUE INDEX idx_retro_offers_task ON retro_offers(retro_task_id) WHERE retro_task_id IS NOT NULL;
CREATE UNIQUE INDEX idx_retro_offers_open ON retro_offers(project_id) WHERE retro_task_id IS NULL AND lapsed_at IS NULL;

CREATE TABLE retro_cursors (
    project_id  INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    task_id     INTEGER NOT NULL,
    settled_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);
