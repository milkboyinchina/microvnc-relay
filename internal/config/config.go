package config

import (
	"errors"
	"io"
	"net"
	"os"
	"regexp"
	"sync"
	"time"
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
	// maxDeviceVNCServerTypeLen bounds the optional vnc_server_type metadata
	// string. It matches the WebUI maxlength; without a server-side bound a
	// 1 MiB API body could persist ~1 MB per device and break the <35MB RSS
	// contract (R-C02).
	maxDeviceVNCServerTypeLen = 64
)

// deviceIDPattern is the URL-safe slug format for device IDs: they are used
// in /api/v1/devices/{id} routes, so uppercase, slashes and leading
// separators are rejected (finding F11).
var deviceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Config is the root application configuration structure.
type Config struct {
	mu          sync.RWMutex
	targetsPath string
	// TargetsFile is the deprecated top-level targets_file key. The
	// documented location is server.targets_file (ServerConfig.TargetsFile).
	// This fallback still loads during the C12 migration window, but Load
	// warns whenever it is the effective source or is ignored because
	// server.targets_file is set. Do not use it in new configs; the fallback
	// is scheduled for removal in a future release.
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
