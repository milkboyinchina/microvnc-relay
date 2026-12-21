# ADR 0004: Dual configuration files (config.yaml + targets.yaml)

- Status: Accepted
- Date: 2026-12-22
- Anchors: `internal/config/config.go:144-163`,
  `internal/config/config_load.go:60-95`, `internal/config/targets.go:20-63,114`,
  `internal/config/config_devices.go:78-105`,
  `internal/config/config_save.go:14-59`

## Context

`config.yaml` holds process-wide settings (binds, limits, security, feature
flags) that require a restart, while the device list changes at runtime
through the API and SIGHUP. Rewriting `config.yaml` on every device edit would
churn operator comments, secrets and unrelated settings.

## Decision

Keep two files:

- `config.yaml` is the static process configuration, written only on an
  explicit `Save` (`internal/config/config_save.go:14-59`).
- `targets.yaml` is the device list. Path precedence is
  `server.targets_file`, then the deprecated top-level `targets_file`, else
  `<dir of config.yaml>/targets.yaml` (`internal/config/targets.go:20-37`,
  `internal/config/config_load.go:60-77`).

When `targets.yaml` exists it replaces inline `devices:`; inline devices stay
as the single-file fallback (`internal/config/config_load.go:79-88`). Device
mutations persist atomically to `targets.yaml` (temp file + rename, 0600) and
never rewrite `config.yaml` (`internal/config/config_devices.go:78-105`).

## Consequences

- Two files to deploy and back up; the installer ships both.
- Inline `devices:` is silently ignored when `targets.yaml` exists, so
  operators must know the precedence.
- The top-level `targets_file` key is in a deprecation window (plan C12).
- Concurrent device edits are serialized by the config lock plus the WebUI
  transaction mutex.
