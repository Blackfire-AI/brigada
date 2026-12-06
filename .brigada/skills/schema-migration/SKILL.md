---
name: schema-migration
description: Changing a persistent schema or data migration.
---
<!-- brigada: version=1.8.0 digest=d5daf01ee436cd5d80e02ef7b5014669097d4559f677a8a579a032b745a7d064 -->

# schema-migration

1. Take next migration number in sequence; never renumber or
   reuse existing migration, even to tidy.
   Number from the highest migration on your own base, gapless
   (store refuses to open with a gap); a number named in spec is a
   hint, since parallel plans may take it. If spec says base carries
   a migration it lacks, stop with `needs_help` naming it; never
   take a number to paper over a gap.
2. Write migration to run once, in order, inside same
   transaction that bumps schema version.
3. Migrate old data in same migration (backfill, transform or
   seed) and test on old data: store built from migrations before
   yours, opened by new code, must come up correct.
4. Document where the state lives: table and column migration
   touches, in schema's own comments and design's terms.
5. Never loosen or delete check to make test pass; if check
   wrong, change it in own migration and say so in summary.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
