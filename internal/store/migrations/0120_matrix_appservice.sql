-- 0120_matrix_appservice: the secrets of the engine's Matrix application
-- service (design §11 and §19.7, 'The application-service route').
--
-- matrix_appservice holds at most one row, id 1: the service id
-- brigada-<8 lowercase hex>, which is also the registration's
-- sender_localpart, and the as_token and hs_token, kept as they are since
-- the engine presents them to the homeserver. The engine generates the
-- row the first time it needs it and keeps it from then on, so a rerun of
-- brigada roles appservice-registration writes the same tokens and id.
-- The tokens reach only the registration file the engine writes; no
-- command output, API answer, plan file, log, status, event, error or
-- history reads them out. No service existed before this migration, so it
-- seeds no row.
CREATE TABLE matrix_appservice (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    service_id TEXT NOT NULL CHECK (service_id GLOB 'brigada-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    as_token   TEXT NOT NULL CHECK (as_token <> ''),
    hs_token   TEXT NOT NULL CHECK (hs_token <> '' AND hs_token <> as_token),
    created_at TEXT NOT NULL
);
