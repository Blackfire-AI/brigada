-- 0097_retro_source: the source `retro` of a role text and a skill
-- (design §14.4, §13.1). A landed retro, once its commit is published,
-- stores the role texts and the SKILL.md texts it changed with the
-- source 'retro', the landed commit (retro_commit) and the digest of the
-- text each replaced (replaced_digest, '' for a skill the retro added),
-- shown as `(retro <commit>)`.
--
-- role_instructions.source also admits 'retro'; SQLite cannot alter a
-- CHECK in place, so Go edits it in this migration's transaction
-- (widenRoleSourceRetro), as 0071 did for the tasks state. skills gains
-- a source of its own, 'imported' for every row an import wrote — every
-- skill that predates the column — or 'retro'. retro_commit and
-- replaced_digest are '' on every row whose source is not 'retro', and
-- an import or a local set that replaces a retro row clears them.
ALTER TABLE role_instructions ADD COLUMN retro_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE role_instructions ADD COLUMN replaced_digest TEXT NOT NULL DEFAULT '';

ALTER TABLE skills ADD COLUMN source TEXT NOT NULL DEFAULT 'imported' CHECK (source IN ('imported', 'retro'));
ALTER TABLE skills ADD COLUMN retro_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE skills ADD COLUMN replaced_digest TEXT NOT NULL DEFAULT '';
