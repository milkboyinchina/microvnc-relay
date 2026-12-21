// Package config owns the relay's configuration model: strict YAML loading,
// semantic validation, SIGHUP hot reload, and the device registry that the
// proxy and WebUI share.
//
// Files: config.go (types, defaults, runtime snapshot), config_load.go (Load,
// ApplyReload), config_validate.go (validation, ACL parsing, device bounds),
// config_devices.go (thread-safe lookup and serialized mutations),
// config_save.go (atomic config.yaml writes), targets.go (standalone
// targets.yaml), config_errors.go (typed errors for the HTTP layer).
//
// Invariants:
//   - Runtime() (internal/config/config.go:179) returns an immutable snapshot
//     of every hot-reloadable value. Live readers must use it instead of
//     reading Config fields directly: ApplyReload
//     (internal/config/config_load.go:130-196) mutates them under the config lock.
//   - An enabled access_control with no valid CIDR fails closed
//     (internal/config/config_validate.go:88).
//   - Device strings and counts are bounded
//     (internal/config/config.go:134-141,
//     internal/config/config_validate.go:153) to protect the <35 MB RSS
//     contract.
//   - The package has no logger dependency: warnings go to stderr through
//     warnWriter (internal/config/config.go:110).
package config
