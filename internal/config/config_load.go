package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// ExpectedConfigMode is the expected permission mode for config.yaml: it can
// hold a legacy security.password_hash, so it is treated as a secret.
const ExpectedConfigMode os.FileMode = 0o600

// checkConfigFileMode warns when config.yaml is group/world-readable (plan
// B12, finding F22). Unlike targets.yaml it is never chmodded: the operator
// owns the file and may have deliberate read-only or orchestration-managed
// permissions.
func checkConfigFileMode(path string) {
	info, err := os.Stat(path)
	if err != nil {
		return // unreadable path: Load reports the read error
	}
	mode := info.Mode().Perm()
	if mode&0o077 == 0 {
		return // owner-only: expected
	}
	fmt.Fprintf(warnWriter,
		"warning: config file %s has permissive mode %04o (group/world-readable); expected %04o owner-only\n",
		path, mode, ExpectedConfigMode)
}

// Load reads and parses a YAML configuration file from the specified path.
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path) // #nosec G304 -- operator-configured config file path
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	checkConfigFileMode(path)

	if err := decodeConfigStrict(path, data, cfg); err != nil {
		return nil, err
	}

	// Reserved feature flags (plan C8, finding F34): the Phase 3 topology map
	// and the noVNC /ws/vnc bridge do not exist yet, so enabling them changes
	// nothing. Warn at load time so an operator never believes the feature is
	// active just because the flag is true.
	if cfg.Features.TopologyMapEnabled {
		fmt.Fprintf(warnWriter,
			"warning: features.topology_map_enabled is a reserved no-op (Phase 3 topology map is not implemented); set it to false\n")
	}
	if cfg.Features.NoVNCEnabled {
		fmt.Fprintf(warnWriter,
			"warning: features.novnc_enabled is a reserved no-op (/ws/vnc bridge is not implemented); set it to false\n")
	}

	// Operator-visible warning (finding R-03): Validate clamps values above
	// the hard ceiling silently. Surface the clamp once at load time so the
	// operator knows the configured value was not honored.
	if cfg.Logging.InMemoryBufferLines > maxInMemoryBufferLines {
		fmt.Fprintf(warnWriter,
			"warning: logging.in_memory_buffer_lines %d exceeds the hard ceiling %d; clamped to %d\n",
			cfg.Logging.InMemoryBufferLines, maxInMemoryBufferLines, maxInMemoryBufferLines)
	}

	// Resolve standalone targets file path. The documented location is
	// server.targets_file. The top-level targets_file is deprecated (plan
	// C12): it still loads during the migration window, but Load warns so
	// operators can migrate before the fallback is removed.
	targetsFile := strings.TrimSpace(cfg.Server.TargetsFile)
	if legacy := strings.TrimSpace(cfg.TargetsFile); legacy != "" {
		if targetsFile == "" {
			fmt.Fprintf(warnWriter,
				"warning: top-level targets_file %q is deprecated; it is still loaded, but move it under server.targets_file before a future release removes the fallback\n",
				legacy)
			targetsFile = legacy
		} else {
			fmt.Fprintf(warnWriter,
				"warning: top-level targets_file %q is deprecated and ignored because server.targets_file %q is set; remove the top-level key\n",
				legacy, targetsFile)
		}
	}
	cfg.targetsPath = ResolveTargetsPath(path, targetsFile)

	// If standalone targets.yaml exists on disk, load targets from it
	if _, err := os.Stat(cfg.targetsPath); err == nil {
		targets, err := LoadTargetsFile(cfg.targetsPath)
		if err != nil {
			return nil, fmt.Errorf("load targets file %s: %w", cfg.targetsPath, err)
		}
		cfg.Devices = targets
	} else if len(cfg.Devices) > 0 {
		// Backwards compatibility: loaded inline from config.yaml devices key
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	return cfg, nil
}

// decodeConfigStrict decodes config YAML with unknown-field rejection
// (finding F12): a typo such as "device:" instead of "devices:" must fail
// loudly instead of silently yielding zero targets. The error carries the
// file path; the YAML decoder contributes the line number.
func decodeConfigStrict(path string, data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // empty file: keep the defaults
		}
		return fmt.Errorf("parse config yaml %s: %w", path, err)
	}
	return nil
}

// ApplyReload applies the hot-reloadable fields from newCfg and returns a list
// of changes that require a full restart. Devices, access control, connection
// limits, and the target ping interval are applied atomically; if validation of
// the new values fails, the old values are restored.
func (c *Config) ApplyReload(newCfg *Config) ([]string, error) {
	if newCfg == nil {
		return nil, errors.New("reload config is nil")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var warnings []string
	addWarning := func(detail string) {
		warnings = append(warnings, detail)
	}

	if c.Server.WebBind != newCfg.Server.WebBind ||
		c.Server.VNCBind != newCfg.Server.VNCBind ||
		c.Server.Mode2ReversePort != newCfg.Server.Mode2ReversePort ||
		c.Server.Mode2ViewerPort != newCfg.Server.Mode2ViewerPort {
		addWarning("server bind/port settings changed; full restart required")
	}
	if c.Security != newCfg.Security {
		addWarning("security settings changed; full restart required")
	}
	if c.Logging != newCfg.Logging {
		addWarning("logging settings changed; full restart required")
	}
	if c.Features != newCfg.Features {
		addWarning("feature flags changed; full restart required")
	}
	if c.Telemetry.BroadcastIntervalSec != newCfg.Telemetry.BroadcastIntervalSec {
		addWarning("telemetry.broadcast_interval_sec changed; full restart required")
	}
	if c.ConnectionLimits.MaxTotalSessions != newCfg.ConnectionLimits.MaxTotalSessions ||
		c.ConnectionLimits.MaxSessionsPerDevice != newCfg.ConnectionLimits.MaxSessionsPerDevice ||
		c.ConnectionLimits.MaxPendingHandshakes != newCfg.ConnectionLimits.MaxPendingHandshakes ||
		c.ConnectionLimits.MaxWSClients != newCfg.ConnectionLimits.MaxWSClients {
		addWarning("session admission caps changed; full restart required")
	}

	backupDevices := c.Devices
	backupACL := c.AccessControl
	backupLimits := c.ConnectionLimits
	backupPingInterval := c.Telemetry.TargetPingIntervalSec
	backupTargetsFile := c.TargetsFile
	backupServerTargetsFile := c.Server.TargetsFile
	backupTargetsPath := c.targetsPath

	c.Devices = append([]DeviceConfig(nil), newCfg.Devices...)
	c.AccessControl = newCfg.AccessControl
	c.ConnectionLimits = newCfg.ConnectionLimits
	c.Telemetry.TargetPingIntervalSec = newCfg.Telemetry.TargetPingIntervalSec
	c.TargetsFile = newCfg.TargetsFile
	c.Server.TargetsFile = newCfg.Server.TargetsFile
	c.targetsPath = newCfg.targetsPath

	if err := c.validateLocked(); err != nil {
		c.Devices = backupDevices
		c.AccessControl = backupACL
		c.ConnectionLimits = backupLimits
		c.Telemetry.TargetPingIntervalSec = backupPingInterval
		c.TargetsFile = backupTargetsFile
		c.Server.TargetsFile = backupServerTargetsFile
		c.targetsPath = backupTargetsPath
		return warnings, fmt.Errorf("reload validation: %w", err)
	}

	return warnings, nil
}

// TargetsPath returns the path to the active targets file.
func (c *Config) TargetsPath() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.targetsPath
}
