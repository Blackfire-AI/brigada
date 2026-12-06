---
name: config-setting
description: Adding or changing a configuration setting or key.
---
<!-- brigada: version=1.8.0 digest=b23331cfc47478bbadc54635aa5185af6fbf7a8d5e2fec5bece5e09034942cca -->

# config-setting

1. Parse: name where value read (file, flag or environment) and shape it arrives in; reuse parser neighboring settings use.
2. Validate: legal values, refusal for each illegal one, any normalization (trim, case) applied before validation.
3. Default: what unset value resolves to, where default lives in code.
4. Precedence: write rule in one sentence — flag over environment over file over default — include any per-project or per-repo scope that intervenes.
5. Where shown: status or show output naming setting, docs table row for it (key, values, default).
6. Add test row: parse each legal value, refuse illegal one, default when setting unset.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
