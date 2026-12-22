-- 0132_role_definition_failure: the first time a role's pending wake could
-- not read its definition file (roles.md §5). The sweep retries only roles
-- with this mark; a queued turn, a person taking over, or no message left
-- that can wake the role by itself clears it. Existing roles stay NULL: an
-- unreadable definition already waiting at the upgrade is marked by its next
-- event, not retried for a failure the old schema did not record.
ALTER TABLE roles ADD COLUMN definition_failed_at TEXT; -- first failed wake's time; NULL = no unreadable-definition retry
