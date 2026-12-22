-- 0126_role_forge_user: a role's forge user (roles.md §5, §7), its login
-- on its project's forge, in roles.forge_user: lowercased, '' for none.
-- It is a name, not a secret: the token is the machine config's
-- tracker.<host>.write_token.<login> reference, which no row holds. No
-- store before this migration names a forge user, so every role starts
-- with none and no row is backfilled.
ALTER TABLE roles ADD COLUMN forge_user TEXT NOT NULL DEFAULT '';

-- A login belongs to one role in the whole engine, across projects; the
-- registry refuses a second holder, naming both, before this backstop.
CREATE UNIQUE INDEX roles_forge_user ON roles(forge_user) WHERE forge_user <> '';
