-- 0122_events_kind_index: an index on events(kind, project_id), so the
-- status reads that look for one kind of event — a role's last record
-- outcome or budget hold, a project's last foreman outage — probe the
-- index instead of scanning the whole append-only log once per role or
-- project (design §11). id is the rowid, so the index keeps each kind's
-- rows in id order too.
CREATE INDEX idx_events_kind_project ON events(kind, project_id);
