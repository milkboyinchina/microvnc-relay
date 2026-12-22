package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxMode2ID is the upper bound for a device's mode2_id (plan §4.4):
// UltraVNC Mode II IDs are six digits, and 0 means "no Mode 2 ID". The wire
// parser (proxy.parseMode2ID) accepts any positive integer, so the bound is
// enforced here — on config load, SIGHUP reload, and every device API
// transaction, which all run through validateLocked.
const maxMode2ID = 999999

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
			return conflictf("port collision: server.web_bind port %d conflicts with mode2_reverse_port %d", webPort, c.Server.Mode2ReversePort)
		}
		if webPort > 0 && webPort == c.Server.Mode2ViewerPort {
			return conflictf("port collision: server.web_bind port %d conflicts with mode2_viewer_port %d", webPort, c.Server.Mode2ViewerPort)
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

		// R-E05: port and virtual_port are 0 or 1-65535 (docs/CONFIGURATION.md
		// §9, docs/openapi.yaml). virtual_port 0 means "no Mode 1 listener";
		// negative values are rejected everywhere, including on reverse-only
		// devices, so the check runs before the reverse-only classification.
		if dev.VirtualPort < 0 {
			return fmt.Errorf("device %q has invalid virtual_port: %d (valid range 0-65535)", dev.ID, dev.VirtualPort)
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
		} else if dev.Port < 0 || dev.Port > 65535 {
			// Reverse-only devices may omit the target (port 0), but a
			// negative or oversized port is still invalid.
			return fmt.Errorf("device %q has invalid target port: %d (valid range 0-65535)", dev.ID, dev.Port)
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

		// R-C02: vnc_server_type is optional metadata, but it is persisted and
		// re-broadcast, so it needs the same length/control-character bounds as
		// name and host. The UI maxlength is the same 64.
		if len(dev.VNCServerType) > maxDeviceVNCServerTypeLen {
			return fmt.Errorf("device %q has a vnc_server_type longer than %d characters", dev.ID, maxDeviceVNCServerTypeLen)
		}
		if strings.ContainsFunc(dev.VNCServerType, unicode.IsControl) {
			return fmt.Errorf("device %q has a vnc_server_type containing control characters", dev.ID)
		}

		if dev.VirtualPort > 0 {
			if dev.VirtualPort > 65535 {
				return fmt.Errorf("device %q has invalid virtual_port: %d", dev.ID, dev.VirtualPort)
			}
			if webPort > 0 && dev.VirtualPort == webPort {
				return conflictf("port collision: virtual_port %d for device %q conflicts with WebUI server port (%s)", dev.VirtualPort, dev.ID, c.Server.WebBind)
			}
			if c.Features.Mode2Enabled && dev.VirtualPort == c.Server.Mode2ReversePort {
				return conflictf("port collision: virtual_port %d for device %q conflicts with Mode 2 reverse port (%d)", dev.VirtualPort, dev.ID, c.Server.Mode2ReversePort)
			}
			if c.Features.Mode2Enabled && dev.VirtualPort == c.Server.Mode2ViewerPort {
				return conflictf("port collision: virtual_port %d for device %q conflicts with Mode 2 viewer port (%d)", dev.VirtualPort, dev.ID, c.Server.Mode2ViewerPort)
			}
			if existingID, ok := seenVirtualPorts[dev.VirtualPort]; ok {
				return conflictf("port collision: virtual_port %d conflict between device %q and %q", dev.VirtualPort, existingID, dev.ID)
			}
			seenVirtualPorts[dev.VirtualPort] = dev.ID
		}

		// Plan §4.4: mode2_id is 0-999999 (0 = no Mode 2 ID). Negative or
		// oversized values are rejected before the uniqueness check below;
		// without this bound only duplicates were caught.
		if dev.Mode2ID < 0 || dev.Mode2ID > maxMode2ID {
			return fmt.Errorf("device %q has invalid mode2_id: %d (valid range 0-%d)", dev.ID, dev.Mode2ID, maxMode2ID)
		}

		if dev.Mode2ID > 0 {
			if existingID, ok := seenMode2IDs[dev.Mode2ID]; ok {
				return conflictf("mode2_id %d conflict between device %q and %q", dev.Mode2ID, existingID, dev.ID)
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
