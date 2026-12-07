-- 0104_retro_decline: the foreman's decline of a retro offer (design
-- §14.1, §11).
--
-- retro_offers gains the decline as a third way an offer ends:
-- declined_at is the engine clock when the foreman's retro_decline
-- answered the offer, and decline_reason the reason it gave, never
-- empty; both are NULL on an offer not declined, and set together. An
-- offer ends bound (retro_task_id), lapsed (lapsed_at) or declined
-- (declined_at), never two of them; an offer with none of the three is
-- open, and a project has at most one open offer. A decline moves the
-- retro cursor (retro_cursors) to the offer's last task, as a bind does.
--
-- SQLite cannot widen a table's CHECK in place, so the table is rebuilt
-- and every row copied as it was: an offer made before this migration,
-- open, bound or lapsed, is not declined and keeps every column.
CREATE TABLE retro_offers_new (
    id             INTEGER PRIMARY KEY,
    project_id     INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    tasks          TEXT NOT NULL DEFAULT '[]',
    offered_at     TEXT NOT NULL,
    retro_task_id  INTEGER,
    lapsed_at      TEXT,
    applied_commit TEXT,
    declined_at    TEXT,
    decline_reason TEXT,
    CHECK ((retro_task_id IS NOT NULL) + (lapsed_at IS NOT NULL) + (declined_at IS NOT NULL) <= 1),
    CHECK ((declined_at IS NULL) = (decline_reason IS NULL)),
    CHECK (decline_reason IS NULL OR trim(decline_reason) <> '')
);

INSERT INTO retro_offers_new (id, project_id, tasks, offered_at, retro_task_id, lapsed_at, applied_commit)
    SELECT id, project_id, tasks, offered_at, retro_task_id, lapsed_at, applied_commit FROM retro_offers;
DROP TABLE retro_offers;
ALTER TABLE retro_offers_new RENAME TO retro_offers;

CREATE INDEX idx_retro_offers_project ON retro_offers(project_id, id);
CREATE UNIQUE INDEX idx_retro_offers_task ON retro_offers(retro_task_id) WHERE retro_task_id IS NOT NULL;
CREATE UNIQUE INDEX idx_retro_offers_open ON retro_offers(project_id)
    WHERE retro_task_id IS NULL AND lapsed_at IS NULL AND declined_at IS NULL;
