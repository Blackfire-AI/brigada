---
name: early-verification
description: Plans that change rendered copy or UI, verified on representative surfaces before the full rollout.
---
<!-- brigada: version=1.8.0 digest=edf9ea9df2322b8f2f66f361d8f71aae0ce67cc84061b86f9c792da46ec07f3d -->

# early-verification

1. Finish first implementation batch, then stop and verify before
   full rollout; defect found after rollout costs every
   surface, one found now costs batch.
2. Pick representative surfaces, check each in every target language
   and viewport class: one long token, one wide table, one pluralized
   or monetary value expose whole problem classes.
3. Look for overflow/truncation, wrapping, plural and number
   forms, currency and date formats, missing or untranslated keys.
4. Report findings as one batch, not one at a time, so rollout
   fixes classes once.
5. Carry fixes into rollout, then verify again on surfaces
   that failed.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
