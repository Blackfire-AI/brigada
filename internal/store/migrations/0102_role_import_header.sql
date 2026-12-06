-- 0102_role_import_header: the brigada header an imported role file carried
-- (design §5.9 'Upgrade to the base layer', 'Converting a full copy').
--
-- The client strips a role file's `<!-- brigada: version=… digest=… -->`
-- header before an import, so the stored text never holds it. It now sends
-- the header's version and digest beside the text, and the import records
-- them on the role's row:
--   role_instructions.header_version  the defaults version the file's header
--                                     named;
--   role_instructions.header_digest   the digest of the default text it named.
-- Both are NULL for a row whose last write carried no header: a re-import of
-- a headerless file, a local set, a retro's text, or a seeded row (whose
-- settings_version already names its defaults version). Every write that
-- replaces the text clears them. Status reads header_version to name
-- `brigada instructions convert <role>` for a role on base none whose
-- imported text came from a shipped default. Rows that predate the
-- migration have no recorded header, which is what NULL says: nothing is
-- backfilled, the next import records it.
ALTER TABLE role_instructions ADD COLUMN header_version TEXT;
ALTER TABLE role_instructions ADD COLUMN header_digest TEXT;
