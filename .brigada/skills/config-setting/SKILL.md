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

## Project checklist: every place a new key must reach

A config-file key is wired only when every hop keeps it. These guards fail
when one place is left out:

- Engine-backed keys travel FileConfig (`loadConfigFile`,
  internal/lifecycle/config.go) → `engineConfig` (cmd/brigada/cmdengine.go)
  → `Config.EngineConfig` (internal/lifecycle/lifecycle.go) → `engine.New`
  (internal/engine/engine.go). `TestConfigKeysReachTheirTerminals`
  (cmd/brigada/configkeys_test.go) follows one row per key family to its
  terminal; `TestNewKeepsEveryConfigField`
  (internal/engine/confignew_test.go) walks every engine.Config field by
  reflection, so a field New does not copy fails with no test edit.
- `notify` and `notify.webhook` stop at lifecycle.Config.Notify /
  NotifyWebhook (`notify.Resolve` inside lifecycle.Run). `idle_minutes`
  stops at FileConfig.IdleMinutes and engineConfig's Idle passthrough; the
  flag-over-file selection is inline in runEngine. Legacy `messaging.*`
  keys stop at FileConfig.Warnings (or fail `messaging.* = on` at load).
- `tools.`, `permission.`, `read_scope.` and `env.` never reach
  lifecycle.Config or engine.Config; they are consumed runner/attach/init
  side. Wire FileConfig.Tools/Permission/ReadScope/Env and the resolvers
  FileConfig.AgentPermission, FileConfig.AgentReadScope,
  lifecycle.ResolvePermission (the deprecated tools. alias merges into
  Permission at loadConfigFile's tail) and lifecycle.ResolveHarnessEnv.
- The canonical family set is derived from loadConfigFile's switch by
  go/ast; a new case clause needs a table row, a COMPATIBILITY key and a
  GUIDE config-file row. `TestCompatConfigKeys` (cmd/brigada/compat_test.go)
  pins the frozen '**The config file**' key list both ways at family
  granularity, with `excludedConfigKeys` for accepted keys outside the
  frozen 1.x surface. `TestGuideConfigFileTable` and
  `TestGuideProjectSettingsTable` (cmd/brigada/guideconfig_test.go) pin
  GUIDE's two settings tables: the config-file table against the loader,
  the Project settings table against the keys settingsViewTx renders
  (engine.SettingKeys plus `instructions_base` and `skills_dir`).
- Precedence: machine-config keys follow flag > config file > default
  (`--state-dir` over the file's `state_dir`, `--idle-minutes` over the
  file's `idle_minutes`). Store-held project settings follow design
  13-lifecycle §13.1: local override > last imported `.brigada/project.yaml`
  value > built-in default — including where a project setting overrides a
  machine value (a project's `foreman_wakes_per_day` over the config file's).
  Do not apply the store-import rule to config-file keys.

If tools can run relevant tests, commands or checks, run them; else verify by inspection and say so in summary.
