-- 0099_retro_landing_texts: a landed retro's texts wait with its landing
-- record until its commit is published (design §14.4, §12.3).
--
-- landings.retro_texts is the JSON list of the role files and skills the
-- land job's completion carried for a landed retro member, as the runner
-- read them from the landed commit; '' when it carried none and on every
-- other landing. landings.retro_pending is 1 while a retro's landing
-- waits for its publication to apply them, and 0 once the application
-- ran or failed, and on every landing that is no retro's.
ALTER TABLE landings ADD COLUMN retro_texts TEXT NOT NULL DEFAULT '';
ALTER TABLE landings ADD COLUMN retro_pending INTEGER NOT NULL DEFAULT 0 CHECK (retro_pending IN (0, 1));
