package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// FeaturesConfig manages modular subsystem toggles to run ultra-lean.
type FeaturesConfig struct {
	WebUIEnabled             bool `yaml:"webui_enabled"`
	TopologyMapEnabled       bool `yaml:"topology_map_enabled"`
	NoVNCEnabled             bool `yaml:"novnc_enabled"`
	Mode1Enabled             bool `yaml:"mode1_enabled"`
	Mode2Enabled             bool `yaml:"mode2_enabled"`
	LatencyProbesEnabled     bool `yaml:"latency_probes_enabled"`
	BandwidthMeteringEnabled bool `yaml:"bandwidth_metering_enabled"`
}

// ServerConfig manages network binding addresses and ports.
type ServerConfig struct {
	WebBind          string `yaml:"web_bind"`
	VNCBind          string `yaml:"vnc_bind"`
	Mode2ReversePort int    `yaml:"mode2_reverse_port"`
	Mode2ViewerPort  int    `yaml:"mode2_viewer_port"`
	// TargetsFile is the documented location for the dynamic targets file.
	// Config.TargetsFile remains as a legacy top-level fallback.
	TargetsFile string `yaml:"targets_file,omitempty"`
}

// SecurityConfig holds WebUI authentication credentials and parameters.
type SecurityConfig struct {
	AuthEnabled           bool   `yaml:"auth_enabled"`
	Username              string `yaml:"username"`
	PasswordHash          string `yaml:"password_hash"`
	SessionTimeoutMinutes int    `yaml:"session_timeout_minutes"`
	// SessionIdleTimeoutMinutes enables sliding idle expiry for WebUI
	// sessions (plan B9): a session unused for this long is rejected even
	// before its absolute session_timeout_minutes expiry. Zero (the default)
	// disables idle expiry. Optional key with a safe default (DEC14).
	SessionIdleTimeoutMinutes int `yaml:"session_idle_timeout_minutes"`
	// SecureCookies sets the Secure attribute on session cookies. Enable
	// when the WebUI is served over HTTPS (reverse proxy or overlay TLS).
	SecureCookies bool `yaml:"secure_cookies"`
	// AllowInsecureBind is the explicit opt-out for the B4 startup refusal
	// (findings F15/F28, decision DEC3). It permits the combination
	// auth_enabled: false + non-loopback server.web_bind + access_control
	// disabled. Default false: the insecure combination must be an explicit,
	// deliberate operator choice (DEC14: optional key, safe default).
	AllowInsecureBind bool `yaml:"allow_insecure_bind"`
}

// AccessControlConfig manages CIDR-based client IP filtering.
type AccessControlConfig struct {
	Enabled        bool     `yaml:"enabled"`
	AllowedSubnets []string `yaml:"allowed_subnets"`
	allowedNets    []*net.IPNet
}

// ConnectionLimitsConfig manages timeouts, keepalive, and QoS bandwidth limits.
type ConnectionLimitsConfig struct {
	TCPKeepAliveSec           int `yaml:"tcp_keepalive_sec"`
	TCPUserTimeoutSec         int `yaml:"tcp_user_timeout_sec"`
	DialTimeoutSec            int `yaml:"dial_timeout_sec"`
	IdleTimeoutSec            int `yaml:"idle_timeout_sec"`
	MaxSessionKBps            int `yaml:"max_session_kbps"`
	Mode2HandshakeTimeoutSec  int `yaml:"mode2_handshake_timeout_sec"`
	Mode2ViewerWaitTimeoutSec int `yaml:"mode2_viewer_wait_timeout_sec"`
	// Mode2ServerWaitTimeoutSec expires idle pending Mode 2 reverse servers
	// occupying pool slots (plan A12). Valid range 1-300, default 30.
	Mode2ServerWaitTimeoutSec int `yaml:"mode2_server_wait_timeout_sec"`
	HalfCloseTimeoutSec       int `yaml:"half_close_timeout_sec"`

	// Hard admission caps. These are deliberately configurable but bounded:
	// sync.Pool reuses buffers, it does not cap concurrency. Raising these
	// values invalidates the <35MB rated-load claim until re-measured.
	MaxTotalSessions     int `yaml:"max_total_sessions"`
	MaxSessionsPerDevice int `yaml:"max_sessions_per_device"`
	MaxPendingHandshakes int `yaml:"max_pending_handshakes"`
	MaxWSClients         int `yaml:"max_ws_clients"`
	// MaxDevices bounds the registered device count (plan A4). Device strings
	// are re-broadcast at 1 Hz and copied into probe maps and logs, so an
	// unbounded list undermines the RAM contract. Default 64, ceiling 256.
	MaxDevices int `yaml:"max_devices"`
}

// LoggingConfig manages log file settings and in-memory ring buffer capacity.
type LoggingConfig struct {
	DiskLogging         bool   `yaml:"disk_logging"`
	LogLevel            string `yaml:"log_level"`
	LogFile             string `yaml:"log_file"`
	MaxSizeMB           int    `yaml:"max_size_mb"`
	MaxBackups          int    `yaml:"max_backups"`
	InMemoryBufferLines int    `yaml:"in_memory_buffer_lines"`
}

// maxInMemoryBufferLines is the hard ceiling for the RAM log ring (plan §4.4):
// 512 entries x 2 KiB per entry keeps the ring at ~1 MiB including struct
// headers. Config values above it are clamped, not rejected.
const maxInMemoryBufferLines = 512

// warnWriter is the destination for operator warnings emitted during Load
// (finding R-03). Production writes to os.Stderr; tests substitute a buffer.
// The config package deliberately has no logger dependency, so this stays a
// plain one-line stderr write.
var warnWriter io.Writer = os.Stderr

// TelemetryConfig manages broadcast and target probing intervals.
type TelemetryConfig struct {
	BroadcastIntervalSec  int `yaml:"broadcast_interval_sec"`
	TargetPingIntervalSec int `yaml:"target_ping_interval_sec"`
}

// DeviceConfig specifies an upstream VNC target machine.
type DeviceConfig struct {
	ID            string `yaml:"id" json:"id"`
	Name          string `yaml:"name" json:"name"`
	Host          string `yaml:"host" json:"host"`
	Port          int    `yaml:"port" json:"port"`
	VirtualPort   int    `yaml:"virtual_port" json:"virtual_port"`
	Mode2ID       int    `yaml:"mode2_id" json:"mode2_id"`
	VNCServerType string `yaml:"vnc_server_type" json:"vnc_server_type"`
	Enabled       bool   `yaml:"enabled" json:"enabled"`
}

// Device string bounds (plan §4.4). Device names and hosts are re-broadcast
// at 1 Hz over WebSocket and copied into probe maps and logs, so they must
// stay bounded to protect the <35MB RAM contract.
const (
	maxDeviceIDLen   = 64
	maxDeviceNameLen = 128
	maxDeviceHostLen = 255
)

// deviceIDPattern is the URL-safe slug format for device IDs: they are used
// in /api/v1/devices/{id} routes, so uppercase, slashes and leading
// separators are rejected (finding F11).
var deviceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Config is the root application configuration structure.
type Config struct {
	mu               sync.RWMutex
	targetsPath      string
	TargetsFile      string                 `yaml:"targets_file,omitempty"`
	Features         FeaturesConfig         `yaml:"features"`
	Server           ServerConfig           `yaml:"server"`
	Security         SecurityConfig         `yaml:"security"`
	AccessControl    AccessControlConfig    `yaml:"access_control"`
	ConnectionLimits ConnectionLimitsConfig `yaml:"connection_limits"`
	Logging          LoggingConfig          `yaml:"logging"`
	Telemetry        TelemetryConfig        `yaml:"telemetry"`
	Devices          []DeviceConfig         `yaml:"devices"`
}

// RuntimeSettings is an immutable value snapshot of the hot-reloadable
// runtime values. Readers must use this snapshot instead of reading Config
// fields directly: ApplyReload mutates those fields under c.mu, so unlocked
// reads race with SIGHUP reloads (finding F02).
type RuntimeSettings struct {
	Limits       ConnectionLimitsConfig
	PingInterval time.Duration
	BandwidthOn  bool
	ProbesOn     bool
}

// Runtime returns a consistent value snapshot of the hot-reloadable settings
// under the read lock. Call sites must read only from this snapshot, never
// from the Config directly, while traffic is live.
func (c *Config) Runtime() RuntimeSettings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return RuntimeSettings{
		Limits:       c.ConnectionLimits,
		PingInterval: time.Duration(c.Telemetry.TargetPingIntervalSec) * time.Second,
		BandwidthOn:  c.Features.BandwidthMeteringEnabled,
		ProbesOn:     c.Features.LatencyProbesEnabled,
	}
}

// ErrPersistence marks a failure to write configuration to disk. Handlers map
// this to HTTP 500 rather than a validation error.
var ErrPersistence = errors.New("persist configuration")

// DeviceMutation receives a copy of the current device list and returns the
// candidate list to validate and persist.
type DeviceMutation func([]DeviceConfig) ([]DeviceConfig, error)

// DefaultConfig returns a fully populated configuration with production-safe defaults.
func DefaultConfig() *Config {
	return &Config{
		Features: FeaturesConfig{
			WebUIEnabled: true,
			// Reserved for Phase 3. Keep these false until the topology map and
			// /ws/vnc/* bridge actually exist; a default-true no-op flag
			// misleads operators (Gate 0 audit F8).
			TopologyMapEnabled:       false,
			NoVNCEnabled:             false,
			Mode1Enabled:             true,
			Mode2Enabled:             true,
			LatencyProbesEnabled:     true,
			BandwidthMeteringEnabled: true,
		},
		Server: ServerConfig{
			WebBind:          "0.0.0.0:8080",
			VNCBind:          "0.0.0.0",
			Mode2ReversePort: 5500,
			Mode2ViewerPort:  5901,
		},
		Security: SecurityConfig{
			// No default credentials: a fresh install must complete first-run
			// setup (auth.json) before any session can be issued. Preloading a
			// known default hash bypasses the first-run setup gate (audit F8).
			AuthEnabled:           true,
			SessionTimeoutMinutes: 1440,
		},
		AccessControl: AccessControlConfig{
			Enabled: false,
			AllowedSubnets: []string{
				"100.64.0.0/10",
				"192.168.0.0/16",
				"10.0.0.0/8",
				"127.0.0.1/32",
			},
		},
		ConnectionLimits: ConnectionLimitsConfig{
			TCPKeepAliveSec:           15,
			TCPUserTimeoutSec:         30,
			DialTimeoutSec:            5,
			IdleTimeoutSec:            0,
			MaxSessionKBps:            0,
			Mode2HandshakeTimeoutSec:  5,
			Mode2ViewerWaitTimeoutSec: 10,
			Mode2ServerWaitTimeoutSec: 30,
			HalfCloseTimeoutSec:       5,
			MaxTotalSessions:          32,
			MaxSessionsPerDevice:      8,
			MaxPendingHandshakes:      64,
			MaxWSClients:              8,
			MaxDevices:                64,
		},
		Logging: LoggingConfig{
			DiskLogging:         false,
			LogLevel:            "info",
			LogFile:             "/var/log/microvnc-relay/app.log",
			MaxSizeMB:           5,
			MaxBackups:          2,
			InMemoryBufferLines: 500,
		},
		Telemetry: TelemetryConfig{
			BroadcastIntervalSec:  1,
			TargetPingIntervalSec: 15,
		},
		Devices: []DeviceConfig{},
	}
}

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

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	checkConfigFileMode(path)

	if err := decodeConfigStrict(path, data, cfg); err != nil {
		return nil, err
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
	// server.targets_file; the top-level targets_file is kept for backward
	// compatibility with older configs.
	targetsFile := strings.TrimSpace(cfg.Server.TargetsFile)
	if targetsFile == "" {
		targetsFile = cfg.TargetsFile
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

// Validate ensures all configuration values are semantically correct and consistent.
func (c *Config) Validate() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.validateLocked()
}

func (c *Config) validateLocked() error {
	// Server validation
	var webPort int
	if c.Features.WebUIEnabled {
		if c.Server.WebBind == "" {
			return errors.New("server.web_bind must be specified when webui_enabled is true")
		}
		_, portStr, err := net.SplitHostPort(c.Server.WebBind)
		if err != nil {
			return fmt.Errorf("invalid server.web_bind %q: %w", c.Server.WebBind, err)
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 0 || p > 65535 {
			return fmt.Errorf("invalid server.web_bind port %q", portStr)
		}
		webPort = p
	}

	if (c.Features.Mode1Enabled || c.Features.Mode2Enabled) && strings.TrimSpace(c.Server.VNCBind) == "" {
		return errors.New("server.vnc_bind must be specified when Mode 1 or Mode 2 is enabled")
	}

	if c.Features.Mode2Enabled {
		if c.Server.Mode2ReversePort <= 0 || c.Server.Mode2ReversePort > 65535 {
			return fmt.Errorf("invalid mode2_reverse_port: %d", c.Server.Mode2ReversePort)
		}
		if c.Server.Mode2ViewerPort <= 0 || c.Server.Mode2ViewerPort > 65535 {
			return fmt.Errorf("invalid mode2_viewer_port: %d", c.Server.Mode2ViewerPort)
		}
		if c.Server.Mode2ReversePort == c.Server.Mode2ViewerPort {
			return errors.New("mode2_reverse_port and mode2_viewer_port cannot be identical")
		}
		if webPort > 0 && webPort == c.Server.Mode2ReversePort {
			return fmt.Errorf("port collision: server.web_bind port %d conflicts with mode2_reverse_port %d", webPort, c.Server.Mode2ReversePort)
		}
		if webPort > 0 && webPort == c.Server.Mode2ViewerPort {
			return fmt.Errorf("port collision: server.web_bind port %d conflicts with mode2_viewer_port %d", webPort, c.Server.Mode2ViewerPort)
		}
	}

	// Access control CIDR parsing
	c.AccessControl.allowedNets = nil
	if c.AccessControl.Enabled {
		for _, subnet := range c.AccessControl.AllowedSubnets {
			trimmed := strings.TrimSpace(subnet)
			if trimmed == "" {
				continue
			}
			_, ipNet, err := net.ParseCIDR(trimmed)
			if err != nil {
				// Try parsing as single IP
				ip := net.ParseIP(trimmed)
				if ip == nil {
					return fmt.Errorf("invalid allowed_subnet: %q", subnet)
				}
				bits := 32
				if ip.To4() == nil {
					bits = 128
				}
				ipNet = &net.IPNet{
					IP:   ip,
					Mask: net.CIDRMask(bits, bits),
				}
			}
			c.AccessControl.allowedNets = append(c.AccessControl.allowedNets, ipNet)
		}
		// Fail closed (finding F04): an enabled ACL with zero valid CIDRs
		// must never degrade to allow-all. Startup logs this error.
		if len(c.AccessControl.allowedNets) == 0 {
			return errors.New("access_control.enabled is true but no valid allowed_subnets are configured; refusing to run with a fail-open ACL")
		}
	}

	// Logging validation
	if c.Logging.InMemoryBufferLines <= 0 {
		c.Logging.InMemoryBufferLines = 500
	}
	// Hard ceiling (plan §4.4): values above 512 are clamped, not rejected.
	if c.Logging.InMemoryBufferLines > maxInMemoryBufferLines {
		c.Logging.InMemoryBufferLines = maxInMemoryBufferLines
	}

	// Connection limits defaults
	if c.ConnectionLimits.TCPKeepAliveSec <= 0 {
		c.ConnectionLimits.TCPKeepAliveSec = 15
	}
	if c.ConnectionLimits.TCPUserTimeoutSec <= 0 {
		c.ConnectionLimits.TCPUserTimeoutSec = 30
	}
	if c.ConnectionLimits.DialTimeoutSec <= 0 {
		c.ConnectionLimits.DialTimeoutSec = 5
	}
	if c.ConnectionLimits.Mode2HandshakeTimeoutSec <= 0 {
		c.ConnectionLimits.Mode2HandshakeTimeoutSec = 5
	}
	if c.ConnectionLimits.Mode2ViewerWaitTimeoutSec <= 0 {
		c.ConnectionLimits.Mode2ViewerWaitTimeoutSec = 10
	}
	if c.ConnectionLimits.Mode2ServerWaitTimeoutSec <= 0 {
		c.ConnectionLimits.Mode2ServerWaitTimeoutSec = 30
	} else if c.ConnectionLimits.Mode2ServerWaitTimeoutSec > 300 {
		return fmt.Errorf("invalid mode2_server_wait_timeout_sec: %d (valid range 1-300)", c.ConnectionLimits.Mode2ServerWaitTimeoutSec)
	}
	if c.ConnectionLimits.HalfCloseTimeoutSec <= 0 {
		c.ConnectionLimits.HalfCloseTimeoutSec = 5
	}

	var limitErr error
	if c.ConnectionLimits.MaxTotalSessions, limitErr = boundedLimit("max_total_sessions", c.ConnectionLimits.MaxTotalSessions, 32, 256); limitErr != nil {
		return limitErr
	}
	if c.ConnectionLimits.MaxSessionsPerDevice, limitErr = boundedLimit("max_sessions_per_device", c.ConnectionLimits.MaxSessionsPerDevice, 8, 64); limitErr != nil {
		return limitErr
	}
	if c.ConnectionLimits.MaxPendingHandshakes, limitErr = boundedLimit("max_pending_handshakes", c.ConnectionLimits.MaxPendingHandshakes, 64, 512); limitErr != nil {
		return limitErr
	}
	if c.ConnectionLimits.MaxWSClients, limitErr = boundedLimit("max_ws_clients", c.ConnectionLimits.MaxWSClients, 8, 64); limitErr != nil {
		return limitErr
	}
	if c.ConnectionLimits.MaxDevices, limitErr = boundedLimit("max_devices", c.ConnectionLimits.MaxDevices, 64, 256); limitErr != nil {
		return limitErr
	}

	// Telemetry defaults
	if c.Telemetry.BroadcastIntervalSec <= 0 {
		c.Telemetry.BroadcastIntervalSec = 1
	}
	if c.Telemetry.TargetPingIntervalSec <= 0 {
		c.Telemetry.TargetPingIntervalSec = 15
	}

	// Device validation and uniqueness checks
	if len(c.Devices) > c.ConnectionLimits.MaxDevices {
		return fmt.Errorf("device count %d exceeds max_devices %d", len(c.Devices), c.ConnectionLimits.MaxDevices)
	}
	seenIDs := make(map[string]bool)
	seenVirtualPorts := make(map[int]string)
	seenMode2IDs := make(map[int]string)

	for i, dev := range c.Devices {
		if strings.TrimSpace(dev.ID) == "" {
			return fmt.Errorf("device at index %d has empty id", i)
		}
		if !deviceIDPattern.MatchString(dev.ID) {
			return fmt.Errorf("device at index %d has invalid id %q: expected a lowercase slug matching %s (max %d chars)", i, dev.ID, deviceIDPattern.String(), maxDeviceIDLen)
		}
		if seenIDs[dev.ID] {
			return fmt.Errorf("duplicate device id: %q", dev.ID)
		}
		seenIDs[dev.ID] = true

		// R-05: display names are required, not just browser-enforced. An
		// empty or whitespace-only name is rejected here so the config load,
		// SIGHUP reload, and device API all refuse it; there is no fallback
		// to the device ID.
		if strings.TrimSpace(dev.Name) == "" {
			return fmt.Errorf("device %q has empty name", dev.ID)
		}
		if utf8.RuneCountInString(dev.Name) > maxDeviceNameLen {
			return fmt.Errorf("device %q has a name longer than %d characters", dev.ID, maxDeviceNameLen)
		}

		isMode2ReverseOnly := dev.Mode2ID > 0 && dev.VirtualPort == 0
		host := strings.TrimSpace(dev.Host)
		if !isMode2ReverseOnly {
			if host == "" {
				return fmt.Errorf("device %q has empty host", dev.ID)
			}
			if dev.Port <= 0 || dev.Port > 65535 {
				return fmt.Errorf("device %q has invalid target port: %d", dev.ID, dev.Port)
			}
		}
		if host != "" {
			if len(host) > maxDeviceHostLen {
				return fmt.Errorf("device %q has a host longer than %d characters", dev.ID, maxDeviceHostLen)
			}
			if strings.Contains(host, "://") {
				return fmt.Errorf("device %q has host %q with a URL scheme; use a bare hostname or IP", dev.ID, host)
			}
			if strings.ContainsAny(host, " \t\r\n") {
				return fmt.Errorf("device %q has host %q containing whitespace", dev.ID, host)
			}
		}

		if dev.VirtualPort > 0 {
			if dev.VirtualPort > 65535 {
				return fmt.Errorf("device %q has invalid virtual_port: %d", dev.ID, dev.VirtualPort)
			}
			if webPort > 0 && dev.VirtualPort == webPort {
				return fmt.Errorf("port collision: virtual_port %d for device %q conflicts with WebUI server port (%s)", dev.VirtualPort, dev.ID, c.Server.WebBind)
			}
			if c.Features.Mode2Enabled && dev.VirtualPort == c.Server.Mode2ReversePort {
				return fmt.Errorf("port collision: virtual_port %d for device %q conflicts with Mode 2 reverse port (%d)", dev.VirtualPort, dev.ID, c.Server.Mode2ReversePort)
			}
			if c.Features.Mode2Enabled && dev.VirtualPort == c.Server.Mode2ViewerPort {
				return fmt.Errorf("port collision: virtual_port %d for device %q conflicts with Mode 2 viewer port (%d)", dev.VirtualPort, dev.ID, c.Server.Mode2ViewerPort)
			}
			if existingID, ok := seenVirtualPorts[dev.VirtualPort]; ok {
				return fmt.Errorf("port collision: virtual_port %d conflict between device %q and %q", dev.VirtualPort, existingID, dev.ID)
			}
			seenVirtualPorts[dev.VirtualPort] = dev.ID
		}

		if dev.Mode2ID > 0 {
			if existingID, ok := seenMode2IDs[dev.Mode2ID]; ok {
				return fmt.Errorf("mode2_id %d conflict between device %q and %q", dev.Mode2ID, existingID, dev.ID)
			}
			seenMode2IDs[dev.Mode2ID] = dev.ID
		}
	}

	return nil
}

// boundedLimit applies a safe default and a hard safety ceiling to an
// admission limit. Zero means "use the default", never "unlimited".
func boundedLimit(name string, value, defaultValue, ceiling int) (int, error) {
	if value < 0 {
		return 0, fmt.Errorf("%s cannot be negative: %d", name, value)
	}
	if value == 0 {
		return defaultValue, nil
	}
	if value > ceiling {
		return 0, fmt.Errorf("%s %d exceeds safety ceiling %d", name, value, ceiling)
	}
	return value, nil
}

// IsIPAllowed checks if an incoming remote IP address is permitted under access control rules.
func (c *Config) IsIPAllowed(ip net.IP) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.AccessControl.Enabled {
		return true
	}
	if len(c.AccessControl.allowedNets) == 0 {
		// Fail closed (finding F04): an enabled ACL without valid parsed
		// nets denies everything instead of silently allowing all. Validate
		// rejects such configs at load; this is the runtime backstop.
		return false
	}
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}

	for _, ipNet := range c.AccessControl.allowedNets {
		if ipNet.Contains(ip) {
			return true
		}
	}

	return false
}

// EvaluateWebUIExposure checks the WebUI exposure posture (plan B4, findings
// F15/F28) and returns operator warnings plus a refusal error for the one
// combination that must not run: authentication disabled AND a non-loopback
// server.web_bind AND access control disabled — unless
// security.allow_insecure_bind is explicitly true (DEC3 keeps the 0.0.0.0
// example bind for headless devices but makes the fully insecure combination
// an opt-in choice).
//
// Warnings are returned even when the config is allowed to start; the caller
// (main) logs them through slog. A non-nil refusal means "do not start".
func (c *Config) EvaluateWebUIExposure() ([]string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.Features.WebUIEnabled {
		// Headless Pure Relay mode: no WebUI, no exposure to assess.
		return nil, nil
	}

	var warnings []string
	authDisabled := !c.Security.AuthEnabled
	nonLoopback := !webBindIsLoopback(c.Server.WebBind)
	aclDisabled := !c.AccessControl.Enabled

	if authDisabled {
		warnings = append(warnings,
			"security.auth_enabled is false: the WebUI, REST API and WebSocket hub accept unauthenticated connections")
	}
	if nonLoopback {
		warnings = append(warnings, fmt.Sprintf(
			"server.web_bind %q exposes the WebUI on a non-loopback interface; restrict access_control.allowed_subnets or bind to a loopback/overlay address",
			c.Server.WebBind))
	}

	if authDisabled && nonLoopback && aclDisabled {
		if c.Security.AllowInsecureBind {
			warnings = append(warnings,
				"security.allow_insecure_bind is true: running without auth, on a non-loopback bind, with no access control is an explicit operator choice")
		} else {
			return warnings, errors.New(
				"refusing to start: security.auth_enabled is false while server.web_bind is non-loopback and access_control is disabled; enable auth or access control, or set security.allow_insecure_bind: true on a trusted network only")
		}
	}

	// F28: credentials must not cross an unencrypted non-loopback link.
	if !authDisabled && nonLoopback && !c.Security.SecureCookies {
		warnings = append(warnings, fmt.Sprintf(
			"credentials cross an unencrypted non-loopback link (server.web_bind %q, security.secure_cookies is false); serve the WebUI over HTTPS or enable secure_cookies",
			c.Server.WebBind))
	}

	return warnings, nil
}

// webBindIsLoopback reports whether a web_bind host is loopback. An empty
// host (":8080", all interfaces), a public IP, or a resolvable hostname is
// treated as non-loopback; malformed binds are rejected by Validate before
// this runs.
func webBindIsLoopback(bind string) bool {
	host, _, err := net.SplitHostPort(bind)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

// Save writes the current configuration to disk atomically using a temporary file.
func (c *Config) Save(path string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config to yaml: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	// Write to temporary file in the same directory to allow atomic rename
	tmpFile, err := os.CreateTemp(dir, "config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary config file: %w", err)
	}
	tmpName := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write temp config: %w", err)
	}

	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		os.Remove(tmpName)
		return fmt.Errorf("sync temp config: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp config: %w", err)
	}

	// Atomic rename replaces target file safely across power loss
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("atomic rename config: %w", err)
	}

	return nil
}

// ScrubLegacyPasswordHash removes security.password_hash from the config file
// on disk once credentials have been migrated to auth.json (plan B12,
// finding F22). It edits the YAML node tree so comments and unrelated keys are
// preserved, and replaces the file atomically with its existing mode. A
// missing file or absent key is a no-op.
func ScrubLegacyPasswordHash(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parse config yaml %s: %w", path, err)
	}
	if !removeYAMLMappingKey(&doc, "security", "password_hash") {
		return nil
	}

	out, err := marshalYAMLNode(&doc)
	if err != nil {
		return fmt.Errorf("marshal config yaml: %w", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, "config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary config file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmpFile.Write(out); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Chmod(tmpName, info.Mode().Perm()); err != nil {
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("atomic rename config: %w", err)
	}
	return nil
}

// marshalYAMLNode encodes a YAML node tree with the repository's 2-space
// indentation style.
func marshalYAMLNode(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// removeYAMLMappingKey deletes a nested mapping key from a YAML document node
// and reports whether it existed.
func removeYAMLMappingKey(doc *yaml.Node, path ...string) bool {
	node := doc
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) == 0 {
			return false
		}
		node = node.Content[0]
	}
	for depth, key := range path {
		if node.Kind != yaml.MappingNode {
			return false
		}
		found := false
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value != key {
				continue
			}
			if depth == len(path)-1 {
				node.Content = append(node.Content[:i], node.Content[i+2:]...)
				return true
			}
			node = node.Content[i+1]
			found = true
			break
		}
		if !found {
			return false
		}
	}
	return false
}

// FindDevice returns a copy of the registered device matching the given ID.
func (c *Config) FindDevice(id string) (DeviceConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, d := range c.Devices {
		if d.ID == id {
			return d, true
		}
	}
	return DeviceConfig{}, false
}

// FindDeviceByVirtualPort locates a device configured on the specified virtual port.
func (c *Config) FindDeviceByVirtualPort(port int) (DeviceConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, d := range c.Devices {
		if d.VirtualPort == port && d.Enabled {
			return d, true
		}
	}
	return DeviceConfig{}, false
}

// FindDeviceByMode2ID locates a device configured with the given UltraVNC Mode 2 ID.
func (c *Config) FindDeviceByMode2ID(id int) (DeviceConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, d := range c.Devices {
		if d.Mode2ID == id && d.Enabled {
			return d, true
		}
	}
	return DeviceConfig{}, false
}

// AddOrUpdateDevice updates an existing device or appends a new device, re-validating the configuration.
// If validation fails (e.g. due to port collision), the change is rolled back cleanly.
func (c *Config) AddOrUpdateDevice(dev DeviceConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	backup := make([]DeviceConfig, len(c.Devices))
	copy(backup, c.Devices)

	found := false
	for i, d := range c.Devices {
		if d.ID == dev.ID {
			c.Devices[i] = dev
			found = true
			break
		}
	}
	if !found {
		c.Devices = append(c.Devices, dev)
	}

	if err := c.validateLocked(); err != nil {
		c.Devices = backup
		return err
	}

	return nil
}

// ApplyDeviceTransaction validates and persists a candidate device list before
// committing it to memory. A failed validation or write leaves the current
// in-memory configuration untouched.
func (c *Config) ApplyDeviceTransaction(mut DeviceMutation) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	candidate, err := mut(append([]DeviceConfig(nil), c.Devices...))
	if err != nil {
		return err
	}
	if candidate == nil {
		candidate = []DeviceConfig{}
	}

	backup := c.Devices
	c.Devices = candidate
	if err := c.validateLocked(); err != nil {
		c.Devices = backup
		return err
	}

	if c.targetsPath != "" {
		if err := SaveTargetsFile(c.targetsPath, candidate); err != nil {
			c.Devices = backup
			return fmt.Errorf("%w: %v", ErrPersistence, err)
		}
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

// DeleteDevice removes a device by ID. Returns true if removed, false if not found.
func (c *Config) DeleteDevice(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	for i, d := range c.Devices {
		if d.ID == id {
			c.Devices = append(c.Devices[:i], c.Devices[i+1:]...)
			return true
		}
	}
	return false
}

// GetDevices returns a thread-safe copy of all registered devices.
func (c *Config) GetDevices() []DeviceConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make([]DeviceConfig, len(c.Devices))
	copy(result, c.Devices)
	return result
}

// SetDevices replaces the in-memory device list after validating for conflicts.
func (c *Config) SetDevices(devs []DeviceConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	backup := c.Devices
	copied := make([]DeviceConfig, len(devs))
	copy(copied, devs)
	c.Devices = copied

	if err := c.validateLocked(); err != nil {
		c.Devices = backup
		return err
	}
	return nil
}

// TargetsPath returns the path to the active targets file.
func (c *Config) TargetsPath() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.targetsPath
}

// ReloadTargets re-reads the targets file from disk, validates it, and updates c.Devices.
func (c *Config) ReloadTargets() ([]DeviceConfig, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.targetsPath == "" {
		return c.Devices, nil
	}

	if _, err := os.Stat(c.targetsPath); err != nil {
		return c.Devices, nil
	}

	targets, err := LoadTargetsFile(c.targetsPath)
	if err != nil {
		return nil, err
	}

	backup := c.Devices
	c.Devices = targets
	if err := c.validateLocked(); err != nil {
		c.Devices = backup
		return nil, err
	}

	result := make([]DeviceConfig, len(c.Devices))
	copy(result, c.Devices)
	return result, nil
}

// SaveTargets atomically writes the registered devices strictly to targets.yaml.
func (c *Config) SaveTargets() error {
	c.mu.RLock()
	path := c.targetsPath
	devs := make([]DeviceConfig, len(c.Devices))
	copy(devs, c.Devices)
	c.mu.RUnlock()

	if path == "" {
		path = "./targets.yaml"
	}
	return SaveTargetsFile(path, devs)
}
