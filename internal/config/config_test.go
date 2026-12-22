package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadExampleConfig(t *testing.T) {
	// Root config.example.yaml must load and validate cleanly
	cfg, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatalf("Failed to load config.example.yaml: %v", err)
	}

	if !cfg.Features.WebUIEnabled {
		t.Errorf("Expected WebUIEnabled to be true in config.example.yaml")
	}
	if cfg.Features.TopologyMapEnabled {
		t.Errorf("Expected TopologyMapEnabled to default to false until Phase 3")
	}
	if cfg.Features.NoVNCEnabled {
		t.Errorf("Expected NoVNCEnabled to default to false until Phase 3")
	}
	if len(cfg.Devices) != 3 {
		t.Errorf("Expected 3 devices in config.example.yaml, got %d", len(cfg.Devices))
	}

	dev, ok := cfg.FindDevice("pi2-lab")
	if !ok {
		t.Fatalf("Device 'pi2-lab' not found")
	}
	if dev.Port != 5900 || dev.VirtualPort != 5910 {
		t.Errorf("Unexpected device ports: port=%d, virtual_port=%d", dev.Port, dev.VirtualPort)
	}
}

func TestAccessControlFiltering(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AccessControl.Enabled = true
	cfg.AccessControl.AllowedSubnets = []string{
		"100.64.0.0/10", // NetBird
		"192.168.1.0/24",
		"127.0.0.1",
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	tests := []struct {
		ip      string
		allowed bool
	}{
		{"100.64.0.5", true},
		{"100.127.255.254", true},
		{"192.168.1.50", true},
		{"192.168.2.1", false},
		{"127.0.0.1", true},
		{"8.8.8.8", false},
	}

	for _, tc := range tests {
		ip := net.ParseIP(tc.ip)
		if allowed := cfg.IsIPAllowed(ip); allowed != tc.allowed {
			t.Errorf("IsIPAllowed(%s) = %v; want %v", tc.ip, allowed, tc.allowed)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	t.Run("Duplicate Device ID", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{
			{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900},
			{ID: "dev1", Name: "Dev One Dup", Host: "10.0.0.2", Port: 5900},
		}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Expected error for duplicate device ID, got nil")
		}
	})

	t.Run("Virtual Port Conflict", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{
			{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, VirtualPort: 5910},
			{ID: "dev2", Name: "Dev Two", Host: "10.0.0.2", Port: 5900, VirtualPort: 5910},
		}
		err := cfg.Validate()
		if err == nil {
			t.Fatalf("Expected error for virtual port conflict, got nil")
		}
		// F57: the HTTP layer classifies conflicts with errors.Is, so the
		// typed sentinel must match.
		if !errors.Is(err, ErrConflict) {
			t.Errorf("expected ErrConflict, got %v", err)
		}
		// DEC14: the operator-facing text must not change when the error is typed.
		if want := `port collision: virtual_port 5910 conflict between device "dev1" and "dev2"`; err.Error() != want {
			t.Errorf("message changed: got %q, want %q", err.Error(), want)
		}
	})

	t.Run("Mode 2 ID Conflict", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{
			{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, Mode2ID: 1234},
			{ID: "dev2", Name: "Dev Two", Host: "10.0.0.2", Port: 5900, Mode2ID: 1234},
		}
		err := cfg.Validate()
		if err == nil {
			t.Fatalf("Expected error for mode2 ID conflict, got nil")
		}
		if !errors.Is(err, ErrConflict) {
			t.Errorf("expected ErrConflict, got %v", err)
		}
		if want := `mode2_id 1234 conflict between device "dev1" and "dev2"`; err.Error() != want {
			t.Errorf("message changed: got %q, want %q", err.Error(), want)
		}
	})

	t.Run("Invalid Subnet", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.AccessControl.Enabled = true
		cfg.AccessControl.AllowedSubnets = []string{"not-an-ip"}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Expected error for invalid CIDR subnet, got nil")
		}
	})

	t.Run("Virtual Port Conflicts With WebBind", func(t *testing.T) {
		cfg := DefaultConfig() // WebBind defaults to 0.0.0.0:8080
		cfg.Devices = []DeviceConfig{
			{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, VirtualPort: 8080},
		}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Expected error for virtual_port colliding with web_bind :8080, got nil")
		}
	})

	t.Run("Virtual Port Conflicts With Mode2 Ports", func(t *testing.T) {
		cfg := DefaultConfig() // Mode2ReversePort=5500, Mode2ViewerPort=5901
		cfg.Devices = []DeviceConfig{
			{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, VirtualPort: 5500},
		}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Expected error for virtual_port colliding with mode2_reverse_port :5500, got nil")
		}
		cfg.Devices[0].VirtualPort = 5901
		if err := cfg.Validate(); err == nil {
			t.Errorf("Expected error for virtual_port colliding with mode2_viewer_port :5901, got nil")
		}
	})
}

// TestMode2IDBounds covers plan §4.4: mode2_id must be 0-999999 (0 = no
// Mode 2 ID). The wire parser accepts any positive integer, so the bound is
// enforced by Validate — and therefore by Load, ApplyReload, and the device
// API, which all run through validateLocked.
func TestMode2IDBounds(t *testing.T) {
	tests := []struct {
		name    string
		mode2ID int
		wantErr string // exact error text; "" = must validate
	}{
		{"zero means no mode2 id", 0, ""},
		{"lower bound", 1, ""},
		{"upper bound", maxMode2ID, ""},
		{"negative rejected", -1, `device "dev1" has invalid mode2_id: -1 (valid range 0-999999)`},
		{"above ceiling rejected", maxMode2ID + 1, `device "dev1" has invalid mode2_id: 1000000 (valid range 0-999999)`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Devices = []DeviceConfig{
				{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, Mode2ID: tc.mode2ID},
			}
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v; want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil; want error %q", tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Errorf("message changed: got %q, want %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestApplyReloadRejectsOutOfRangeMode2ID pins the bound on the reload path:
// a candidate with mode2_id above the ceiling must be rejected and the
// running state preserved (the bound lives in validateLocked, which
// ApplyReload re-runs under the write lock).
func TestApplyReloadRejectsOutOfRangeMode2ID(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Devices = []DeviceConfig{
		{ID: "keep", Name: "Keep", Host: "10.0.0.1", Port: 5900, Mode2ID: 42},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("initial Validate: %v", err)
	}

	candidate := DefaultConfig()
	candidate.Devices = []DeviceConfig{
		{ID: "keep", Name: "Keep", Host: "10.0.0.1", Port: 5900, Mode2ID: maxMode2ID + 1},
	}
	if _, err := cfg.ApplyReload(candidate); err == nil {
		t.Fatal("expected ApplyReload to reject mode2_id above the ceiling")
	}
	if devs := cfg.GetDevices(); len(devs) != 1 || devs[0].Mode2ID != 42 {
		t.Fatalf("rejected reload mutated state: %+v", devs)
	}
}

// TestPortVirtualPortBounds covers R-E05: port and virtual_port are 0 or
// 1-65535 (docs/CONFIGURATION.md §9, docs/openapi.yaml). virtual_port 0 means
// "no Mode 1 listener"; port 0 is accepted only for a Mode 2 reverse-only
// device (mode2_id > 0 && virtual_port == 0). Negative values are rejected
// everywhere. Load, ApplyReload, and the device API all run through
// validateLocked, so this table pins every entry path at once.
func TestPortVirtualPortBounds(t *testing.T) {
	tests := []struct {
		name    string
		dev     DeviceConfig
		wantErr string // exact error text; "" = must validate
	}{
		{
			"normal device",
			DeviceConfig{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, VirtualPort: 5910},
			"",
		},
		{
			"reverse-only with port 0 (documented exception)",
			DeviceConfig{ID: "dev1", Name: "Dev One", Mode2ID: 1234, Port: 0},
			"",
		},
		{
			"reverse-only with a real port",
			DeviceConfig{ID: "dev1", Name: "Dev One", Mode2ID: 1234, Port: 5900},
			"",
		},
		{
			"negative virtual_port rejected",
			DeviceConfig{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, VirtualPort: -1},
			`device "dev1" has invalid virtual_port: -1 (valid range 0-65535)`,
		},
		{
			"negative virtual_port rejected even with mode2_id set",
			DeviceConfig{ID: "dev1", Name: "Dev One", Mode2ID: 1234, Port: 0, VirtualPort: -5},
			`device "dev1" has invalid virtual_port: -5 (valid range 0-65535)`,
		},
		{
			"negative port rejected on reverse-only device",
			DeviceConfig{ID: "dev1", Name: "Dev One", Mode2ID: 1234, Port: -1},
			`device "dev1" has invalid target port: -1 (valid range 0-65535)`,
		},
		{
			"port 0 rejected on normal device",
			DeviceConfig{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 0},
			`device "dev1" has invalid target port: 0`,
		},
		{
			"negative port rejected on normal device",
			DeviceConfig{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: -1},
			`device "dev1" has invalid target port: -1`,
		},
		{
			"virtual_port above ceiling rejected",
			DeviceConfig{ID: "dev1", Name: "Dev One", Host: "10.0.0.1", Port: 5900, VirtualPort: 65536},
			`device "dev1" has invalid virtual_port: 65536`,
		},
		{
			"port above ceiling rejected on reverse-only device",
			DeviceConfig{ID: "dev1", Name: "Dev One", Mode2ID: 1234, Port: 65536},
			`device "dev1" has invalid target port: 65536 (valid range 0-65535)`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Devices = []DeviceConfig{tc.dev}
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v; want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil; want error %q", tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Errorf("message changed: got %q, want %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestApplyReloadRejectsNegativePorts pins the R-E05 bounds on the reload
// path: a candidate with negative virtual_port or negative reverse-only port
// must be rejected and the running state preserved.
func TestApplyReloadRejectsNegativePorts(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Devices = []DeviceConfig{
		{ID: "keep", Name: "Keep", Host: "10.0.0.1", Port: 5900, VirtualPort: 5910},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("initial Validate: %v", err)
	}

	candidates := []DeviceConfig{
		{ID: "keep", Name: "Keep", Host: "10.0.0.1", Port: 5900, VirtualPort: -1},
		{ID: "keep", Name: "Keep", Mode2ID: 1234, Port: -1},
	}
	for i, cand := range candidates {
		candidate := DefaultConfig()
		candidate.Devices = []DeviceConfig{cand}
		if _, err := cfg.ApplyReload(candidate); err == nil {
			t.Fatalf("candidate %d: expected ApplyReload to reject %+v", i, cand)
		}
		if devs := cfg.GetDevices(); len(devs) != 1 || devs[0].VirtualPort != 5910 {
			t.Fatalf("candidate %d: rejected reload mutated state: %+v", i, devs)
		}
	}
}

// TestConflictErrorMatchesThroughWrapping pins the F57 contract: handlers
// classify with errors.Is, and Load wraps validation errors with %w
// (config_load.go:91), so the sentinel must survive wrapping.
func TestConflictErrorMatchesThroughWrapping(t *testing.T) {
	base := &ConflictError{Message: "port collision: example"}
	wrapped := fmt.Errorf("validate config: %w", base)
	if !errors.Is(wrapped, ErrConflict) {
		t.Fatalf("errors.Is(wrapped, ErrConflict) = false; err = %v", wrapped)
	}
	if wrapped.Error() != "validate config: port collision: example" {
		t.Errorf("message changed: got %q", wrapped.Error())
	}
	if errors.Is(base, ErrPersistence) {
		t.Error("ConflictError must not match ErrPersistence")
	}
}

func TestAtomicSaveAndReload(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "sub", "config.yaml")

	cfg := DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:9090"
	cfg.Devices = []DeviceConfig{
		{ID: "test-box", Name: "Test Box", Host: "192.168.1.100", Port: 5900, VirtualPort: 5950, Enabled: true},
	}

	if err := cfg.Save(configPath); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Verify file exists
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("Saved config file does not exist: %v", err)
	}

	// Reload and verify
	reloaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("Reload failed: %v", err)
	}

	if reloaded.Server.WebBind != "127.0.0.1:9090" {
		t.Errorf("WebBind = %q; want %q", reloaded.Server.WebBind, "127.0.0.1:9090")
	}
	if len(reloaded.Devices) != 1 || reloaded.Devices[0].ID != "test-box" {
		t.Errorf("Reloaded devices mismatch: %+v", reloaded.Devices)
	}
}

// addOrUpdateDevice is the test-only replacement for the removed exported
// Config.AddOrUpdateDevice mutator (R-C06). It stages the change through the
// same ApplyDeviceTransaction path production uses, so validation and rollback
// semantics stay identical.
func addOrUpdateDevice(cfg *Config, dev DeviceConfig) error {
	return cfg.ApplyDeviceTransaction(func(devices []DeviceConfig) ([]DeviceConfig, error) {
		for i := range devices {
			if devices[i].ID == dev.ID {
				devices[i] = dev
				return devices, nil
			}
		}
		return append(devices, dev), nil
	})
}

// deleteDevice is the test-only replacement for the removed exported
// Config.DeleteDevice mutator (R-C06).
func deleteDevice(cfg *Config, id string) bool {
	removed := false
	err := cfg.ApplyDeviceTransaction(func(devices []DeviceConfig) ([]DeviceConfig, error) {
		out := devices[:0]
		for _, d := range devices {
			if d.ID == id {
				removed = true
				continue
			}
			out = append(out, d)
		}
		return out, nil
	})
	return err == nil && removed
}

func TestDeviceCRUD(t *testing.T) {
	cfg := DefaultConfig()

	// Add device
	dev := DeviceConfig{ID: "dev-a", Name: "Dev A", Host: "192.168.1.10", Port: 5900, VirtualPort: 5915, Enabled: true}
	if err := addOrUpdateDevice(cfg, dev); err != nil {
		t.Fatalf("Add device failed: %v", err)
	}

	// Attempt to add a conflicting device on the same virtual_port -> must fail and roll back
	conflictDev := DeviceConfig{ID: "dev-b", Name: "Dev B", Host: "192.168.1.11", Port: 5900, VirtualPort: 5915, Enabled: true}
	if err := addOrUpdateDevice(cfg, conflictDev); err == nil {
		t.Fatalf("Expected port collision error when adding dev-b on port 5915")
	}
	if len(cfg.GetDevices()) != 1 {
		t.Fatalf("Expected rollback to preserve 1 device, got %d", len(cfg.GetDevices()))
	}

	if d, ok := cfg.FindDeviceByVirtualPort(5915); !ok || d.ID != "dev-a" {
		t.Errorf("FindDeviceByVirtualPort failed, got: %+v, ok=%v", d, ok)
	}

	// Update device
	dev.Port = 5901
	if err := addOrUpdateDevice(cfg, dev); err != nil {
		t.Fatalf("Update device failed: %v", err)
	}
	if d, ok := cfg.FindDevice("dev-a"); !ok || d.Port != 5901 {
		t.Errorf("Device port not updated: %+v", d)
	}

	// Delete device
	if !deleteDevice(cfg, "dev-a") {
		t.Errorf("DeleteDevice returned false for existing device")
	}
	if _, ok := cfg.FindDevice("dev-a"); ok {
		t.Errorf("Device 'dev-a' still exists after deletion")
	}
}

// TestDeviceVNCServerTypeBounds covers R-C02: the optional vnc_server_type
// metadata is bounded like name/host so it cannot bloat persisted config or the
// 1 Hz telemetry payload.
func TestDeviceVNCServerTypeBounds(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Devices = []DeviceConfig{{
		ID: "dev-a", Name: "Dev A", Host: "127.0.0.1", Port: 5900, Enabled: true,
	}}

	cfg.Devices[0].VNCServerType = strings.Repeat("x", maxDeviceVNCServerTypeLen)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("vnc_server_type at the limit must be valid: %v", err)
	}

	cfg.Devices[0].VNCServerType = strings.Repeat("x", maxDeviceVNCServerTypeLen+1)
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "vnc_server_type") {
		t.Fatalf("overlong vnc_server_type: err = %v, want a vnc_server_type bound error", err)
	}

	for _, bad := range []string{"bad\nvalue", "bad\x00value", "bad\tvalue"} {
		cfg.Devices[0].VNCServerType = bad
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "vnc_server_type") {
			t.Errorf("vnc_server_type %q: err = %v, want a control-character error", bad, err)
		}
	}
}

func TestLoadResolvesServerTargetsFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := `
server:
  web_bind: "127.0.0.1:8080"
  vnc_bind: "127.0.0.1"
  targets_file: "custom-targets.yaml"
features:
  mode1_enabled: false
  mode2_enabled: false
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := filepath.Join(dir, "custom-targets.yaml")
	if got := cfg.TargetsPath(); got != want {
		t.Fatalf("targets path = %q, want %q", got, want)
	}
}

func TestAdmissionLimitDefaultsAndCeilings(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConnectionLimits.MaxTotalSessions = 0
	cfg.ConnectionLimits.MaxSessionsPerDevice = 0
	cfg.ConnectionLimits.MaxPendingHandshakes = 0
	cfg.ConnectionLimits.MaxWSClients = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate defaults: %v", err)
	}
	if cfg.ConnectionLimits.MaxTotalSessions != 32 ||
		cfg.ConnectionLimits.MaxSessionsPerDevice != 8 ||
		cfg.ConnectionLimits.MaxPendingHandshakes != 64 ||
		cfg.ConnectionLimits.MaxWSClients != 8 {
		t.Fatalf("unexpected admission defaults: %+v", cfg.ConnectionLimits)
	}

	for name, mutate := range map[string]func(*ConnectionLimitsConfig){
		"max_total_sessions":      func(l *ConnectionLimitsConfig) { l.MaxTotalSessions = 257 },
		"max_sessions_per_device": func(l *ConnectionLimitsConfig) { l.MaxSessionsPerDevice = 65 },
		"max_pending_handshakes":  func(l *ConnectionLimitsConfig) { l.MaxPendingHandshakes = 513 },
		"max_ws_clients":          func(l *ConnectionLimitsConfig) { l.MaxWSClients = 65 },
	} {
		bad := DefaultConfig()
		mutate(&bad.ConnectionLimits)
		if err := bad.Validate(); err == nil {
			t.Errorf("expected %s above ceiling to be rejected", name)
		}
	}

	negative := DefaultConfig()
	negative.ConnectionLimits.MaxTotalSessions = -1
	if err := negative.Validate(); err == nil {
		t.Fatal("expected negative max_total_sessions to be rejected")
	}
}

func TestApplyDeviceTransactionPersistsCandidate(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.targetsPath = filepath.Join(dir, "targets.yaml")

	newDev := DeviceConfig{
		ID:          "new-dev",
		Name:        "New Dev",
		Host:        "127.0.0.1",
		Port:        5900,
		VirtualPort: 5910,
		Enabled:     true,
	}
	if err := cfg.ApplyDeviceTransaction(func(devices []DeviceConfig) ([]DeviceConfig, error) {
		return append(devices, newDev), nil
	}); err != nil {
		t.Fatalf("ApplyDeviceTransaction: %v", err)
	}

	persisted, err := LoadTargetsFile(cfg.targetsPath)
	if err != nil {
		t.Fatalf("LoadTargetsFile: %v", err)
	}
	if len(persisted) != 1 || persisted[0].ID != "new-dev" {
		t.Fatalf("unexpected persisted devices: %+v", persisted)
	}
	if len(cfg.GetDevices()) != 1 || cfg.GetDevices()[0].ID != "new-dev" {
		t.Fatalf("unexpected in-memory devices: %+v", cfg.GetDevices())
	}
}

func TestApplyDeviceTransactionRollsBackOnPersistFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	cfg := DefaultConfig()
	cfg.targetsPath = filepath.Join(blocker, "targets.yaml")
	cfg.Devices = []DeviceConfig{{
		ID:          "keep-me",
		Name:        "Keep Me",
		Host:        "127.0.0.1",
		Port:        5900,
		VirtualPort: 5910,
		Enabled:     true,
	}}

	err := cfg.ApplyDeviceTransaction(func(devices []DeviceConfig) ([]DeviceConfig, error) {
		return append(devices, DeviceConfig{
			ID:          "must-not-appear",
			Name:        "Must Not Appear",
			Host:        "127.0.0.1",
			Port:        5901,
			VirtualPort: 5911,
			Enabled:     true,
		}), nil
	})
	if !errors.Is(err, ErrPersistence) {
		t.Fatalf("expected ErrPersistence, got %v", err)
	}

	devices := cfg.GetDevices()
	if len(devices) != 1 || devices[0].ID != "keep-me" {
		t.Fatalf("failed transaction mutated in-memory devices: %+v", devices)
	}
}

func TestApplyReloadAppliesAccessControl(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AccessControl.Enabled = false
	if err := cfg.Validate(); err != nil {
		t.Fatalf("initial Validate: %v", err)
	}

	newCfg := DefaultConfig()
	newCfg.AccessControl.Enabled = true
	newCfg.AccessControl.AllowedSubnets = []string{"10.0.0.0/8"}
	if err := newCfg.Validate(); err != nil {
		t.Fatalf("new Validate: %v", err)
	}

	warnings, err := cfg.ApplyReload(newCfg)
	if err != nil {
		t.Fatalf("ApplyReload: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if !cfg.AccessControl.Enabled {
		t.Fatal("access control was not enabled by reload")
	}
	if !cfg.IsIPAllowed(net.ParseIP("10.1.2.3")) {
		t.Fatal("expected reloaded subnet to allow 10.1.2.3")
	}
	if cfg.IsIPAllowed(net.ParseIP("192.168.1.1")) {
		t.Fatal("expected reloaded subnet to reject 192.168.1.1")
	}
}

func TestApplyReloadRejectsInvalidCandidateAndPreservesState(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Devices = []DeviceConfig{{
		ID: "keep", Name: "Keep", Host: "127.0.0.1", Port: 5900, VirtualPort: 5910, Enabled: true,
	}}

	invalid := DefaultConfig()
	invalid.Devices = []DeviceConfig{
		{ID: "a", Name: "A", Host: "127.0.0.1", Port: 5900, VirtualPort: 5910, Enabled: true},
		{ID: "b", Name: "B", Host: "127.0.0.1", Port: 5901, VirtualPort: 5910, Enabled: true},
	}

	if _, err := cfg.ApplyReload(invalid); err == nil {
		t.Fatal("expected invalid reload to fail")
	}
	devices := cfg.GetDevices()
	if len(devices) != 1 || devices[0].ID != "keep" {
		t.Fatalf("invalid reload mutated state: %+v", devices)
	}
}

func TestApplyReloadWarnsOnRestartOnlyChange(t *testing.T) {
	cfg := DefaultConfig()
	newCfg := DefaultConfig()
	newCfg.Server.WebBind = "127.0.0.1:9999"

	warnings, err := cfg.ApplyReload(newCfg)
	if err != nil {
		t.Fatalf("ApplyReload: %v", err)
	}
	found := false
	for _, warning := range warnings {
		if strings.Contains(warning, "server") && strings.Contains(warning, "restart") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a restart warning for web_bind change, got %v", warnings)
	}
	if cfg.Server.WebBind == "127.0.0.1:9999" {
		t.Fatal("restart-only server setting must not be applied by reload")
	}
}

// TestRuntimeSnapshot covers A1: Runtime() returns a value copy of the
// hot-reloadable settings that later config changes cannot mutate.
func TestRuntimeSnapshot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConnectionLimits.MaxTotalSessions = 17
	cfg.Telemetry.TargetPingIntervalSec = 7

	rt := cfg.Runtime()
	if rt.Limits.MaxTotalSessions != 17 {
		t.Errorf("snapshot Limits.MaxTotalSessions = %d; want 17", rt.Limits.MaxTotalSessions)
	}
	if rt.PingInterval != 7*time.Second {
		t.Errorf("snapshot PingInterval = %v; want 7s", rt.PingInterval)
	}
	if !rt.BandwidthOn || !rt.ProbesOn {
		t.Errorf("snapshot feature flags = %+v; want both true from defaults", rt)
	}

	// The snapshot must be a value copy: later config changes (including an
	// ApplyReload) must not mutate an already-taken snapshot.
	cfg.ConnectionLimits.MaxTotalSessions = 99
	cfg.Telemetry.TargetPingIntervalSec = 1
	if rt.Limits.MaxTotalSessions != 17 || rt.PingInterval != 7*time.Second {
		t.Errorf("snapshot was mutated by later config change: %+v", rt)
	}
}

// TestRuntimeSnapshotConcurrentWithReload is the -race guard for A1: readers
// taking Runtime() snapshots while ApplyReload swaps values must not race.
func TestRuntimeSnapshotConcurrentWithReload(t *testing.T) {
	cfg := DefaultConfig()
	newCfg := DefaultConfig()
	newCfg.ConnectionLimits.MaxTotalSessions = 64

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				rt := cfg.Runtime()
				_ = rt.Limits.MaxTotalSessions
				_ = rt.PingInterval
				_ = rt.BandwidthOn
				_ = rt.ProbesOn
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 200; j++ {
			if _, err := cfg.ApplyReload(newCfg); err != nil {
				t.Errorf("ApplyReload: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

// TestInMemoryBufferLinesClamp covers A3: the RAM ring line count is clamped
// to 512; values <= 0 keep the 500 default.
func TestInMemoryBufferLinesClamp(t *testing.T) {
	tests := []struct {
		in   int
		want int
	}{
		{0, 500},     // <= 0 keeps the 500 default
		{-5, 500},    // negative falls back to the default
		{500, 500},   // within the ceiling
		{512, 512},   // exactly at the ceiling
		{513, 512},   // clamped
		{10000, 512}, // clamped
	}
	for _, tc := range tests {
		cfg := DefaultConfig()
		cfg.Logging.InMemoryBufferLines = tc.in
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(InMemoryBufferLines=%d): %v", tc.in, err)
		}
		if cfg.Logging.InMemoryBufferLines != tc.want {
			t.Errorf("InMemoryBufferLines %d -> %d; want %d", tc.in, cfg.Logging.InMemoryBufferLines, tc.want)
		}
	}
}

// TestLoadWarnsOnBufferLinesClamp covers R-03: Load must emit an
// operator-visible warning when in_memory_buffer_lines exceeds the 512
// ceiling instead of clamping silently. The config package has no logger,
// so the warning is a one-line write to warnWriter (os.Stderr in prod).
func TestLoadWarnsOnBufferLinesClamp(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := `
logging:
  in_memory_buffer_lines: 1000
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Logging.InMemoryBufferLines != maxInMemoryBufferLines {
		t.Errorf("InMemoryBufferLines = %d; want clamped %d", cfg.Logging.InMemoryBufferLines, maxInMemoryBufferLines)
	}
	out := buf.String()
	if !strings.Contains(out, "in_memory_buffer_lines") ||
		!strings.Contains(out, "1000") ||
		!strings.Contains(out, "512") {
		t.Errorf("expected a clamp warning naming the configured and ceiling values, got %q", out)
	}

	// Values within the ceiling must not warn.
	buf.Reset()
	inRangePath := filepath.Join(dir, "in-range.yaml")
	if err := os.WriteFile(inRangePath, []byte("logging:\n  in_memory_buffer_lines: 500\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := Load(inRangePath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no warning for an in-range value, got %q", buf.String())
	}
}

// TestLoadWarnsOnReservedFeatureFlags covers C8/F34: topology_map_enabled and
// novnc_enabled are reserved no-ops until Phase 3, so enabling either must
// produce a load-time warning instead of silently doing nothing.
func TestLoadWarnsOnReservedFeatureFlags(t *testing.T) {
	dir := t.TempDir()

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	configPath := filepath.Join(dir, "reserved.yaml")
	configYAML := `
features:
  topology_map_enabled: true
  novnc_enabled: true
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := Load(configPath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	out := buf.String()
	for _, key := range []string{"topology_map_enabled", "novnc_enabled"} {
		if !strings.Contains(out, key) {
			t.Errorf("expected a reserved no-op warning for %s, got %q", key, out)
		}
	}
	if !strings.Contains(out, "reserved no-op") {
		t.Errorf("expected the warnings to say reserved no-op, got %q", out)
	}

	// The defaults (both false) must stay silent.
	buf.Reset()
	cleanPath := filepath.Join(dir, "clean.yaml")
	if err := os.WriteFile(cleanPath, []byte("telemetry:\n  broadcast_interval_sec: 1\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := Load(cleanPath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no warning with reserved flags disabled, got %q", buf.String())
	}
}

// TestLoadWarnsOnPermissiveConfigMode covers R-B02: config.yaml may hold a
// legacy password hash, so group/world-readable modes are reported.
func TestLoadWarnsOnPermissiveConfigMode(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("server:\n  web_bind: \"127.0.0.1:8080\"\n"), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.Chmod(configPath, 0640); err != nil {
		t.Fatalf("chmod config: %v", err)
	}

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	if _, err := Load(configPath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "config file") || !strings.Contains(out, "0640") {
		t.Errorf("expected a permissive-mode warning naming 0640, got %q", out)
	}

	// An owner-only config must stay silent.
	buf.Reset()
	if err := os.Chmod(configPath, 0600); err != nil {
		t.Fatalf("chmod config: %v", err)
	}
	if _, err := Load(configPath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no warning for an owner-only config, got %q", buf.String())
	}
}

// TestScrubLegacyPasswordHash covers R-B02: removing the legacy
// security.password_hash keeps the rest of the document (including comments)
// and the file mode.
func TestScrubLegacyPasswordHash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := `# operator comment
server:
  web_bind: "127.0.0.1:8080"
security:
  auth_enabled: true
  password_hash: "$2a$04$example"
  session_timeout_minutes: 60
`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if err := ScrubLegacyPasswordHash(path); err != nil {
		t.Fatalf("ScrubLegacyPasswordHash: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if strings.Contains(string(data), "password_hash") {
		t.Errorf("password_hash still present: %s", data)
	}
	for _, keep := range []string{"# operator comment", "web_bind", "auth_enabled", "session_timeout_minutes"} {
		if !strings.Contains(string(data), keep) {
			t.Errorf("scrub dropped %q: %s", keep, data)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("mode = %04o; want 0600 preserved", info.Mode().Perm())
	}

	// Idempotent when the key is absent, and a no-op for a missing file.
	if err := ScrubLegacyPasswordHash(path); err != nil {
		t.Fatalf("second scrub: %v", err)
	}
	if err := ScrubLegacyPasswordHash(filepath.Join(dir, "missing.yaml")); err != nil {
		t.Fatalf("missing file scrub: %v", err)
	}
}

// TestMaxDevicesDefaultAndCeiling covers A4: max_devices defaults to 64 and
// rejects values above the 256 ceiling.
func TestMaxDevicesDefaultAndCeiling(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.ConnectionLimits.MaxDevices != 64 {
		t.Fatalf("default MaxDevices = %d; want 64", cfg.ConnectionLimits.MaxDevices)
	}

	cfg.ConnectionLimits.MaxDevices = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.ConnectionLimits.MaxDevices != 64 {
		t.Errorf("MaxDevices 0 -> %d; want default 64", cfg.ConnectionLimits.MaxDevices)
	}

	cfg.ConnectionLimits.MaxDevices = 256
	if err := cfg.Validate(); err != nil {
		t.Fatalf("MaxDevices=256 should be accepted: %v", err)
	}

	over := DefaultConfig()
	over.ConnectionLimits.MaxDevices = 257
	if err := over.Validate(); err == nil {
		t.Error("expected MaxDevices=257 above the 256 ceiling to be rejected")
	}

	negative := DefaultConfig()
	negative.ConnectionLimits.MaxDevices = -1
	if err := negative.Validate(); err == nil {
		t.Error("expected negative MaxDevices to be rejected")
	}
}

// TestDeviceCountEnforcedAgainstMaxDevices covers A4 enforcement on the
// load/reload/API path (all of which go through validateLocked).
func TestDeviceCountEnforcedAgainstMaxDevices(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConnectionLimits.MaxDevices = 2
	for i := 0; i < 2; i++ {
		cfg.Devices = append(cfg.Devices, DeviceConfig{
			ID:          fmt.Sprintf("dev-%d", i),
			Name:        fmt.Sprintf("Dev %d", i),
			Host:        "127.0.0.1",
			Port:        5900,
			VirtualPort: 5910 + i,
			Enabled:     true,
		})
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("2 devices with max_devices=2 should pass: %v", err)
	}

	cfg.Devices = append(cfg.Devices, DeviceConfig{
		ID: "dev-2", Name: "Dev 2", Host: "127.0.0.1", Port: 5900, VirtualPort: 5912, Enabled: true,
	})
	if err := cfg.Validate(); err == nil {
		t.Error("expected device count above max_devices to be rejected")
	}
}

// TestDeviceIDSlugValidation covers A4/F11: device IDs must be URL-safe
// slugs so they cannot break the /api/v1/devices/{id} route.
func TestDeviceIDSlugValidation(t *testing.T) {
	valid := []string{
		"dev1", "pi-2", "a.b_c-d", "0", "z",
		strings.Repeat("a", 64), // exactly at the length bound
	}
	for _, id := range valid {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{{ID: id, Name: "Named Dev", Host: "127.0.0.1", Port: 5900}}
		if err := cfg.Validate(); err != nil {
			t.Errorf("id %q should be valid: %v", id, err)
		}
	}

	invalid := map[string]string{
		"Dev":                   "uppercase",
		"dev/1":                 "slash breaks the device route",
		"-dev":                  "leading hyphen",
		"_dev":                  "leading underscore",
		".dev":                  "leading dot",
		"dev 1":                 "space",
		"dev@home":              "at sign",
		strings.Repeat("a", 65): "one char above the length bound",
	}
	for id, why := range invalid {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{{ID: id, Name: "Named Dev", Host: "127.0.0.1", Port: 5900}}
		if err := cfg.Validate(); err == nil {
			t.Errorf("id %q (%s) should be rejected", id, why)
		}
	}
}

// TestDeviceNameAndHostBounds covers A4/F06: device strings stay bounded and
// hosts must be bare hostname/IP values.
func TestDeviceNameAndHostBounds(t *testing.T) {
	tests := []struct {
		name    string
		dev     DeviceConfig
		wantErr bool
	}{
		{"name at 128 runes", DeviceConfig{ID: "dev1", Name: strings.Repeat("n", 128), Host: "127.0.0.1", Port: 5900}, false},
		{"name above 128 runes", DeviceConfig{ID: "dev1", Name: strings.Repeat("n", 129), Host: "127.0.0.1", Port: 5900}, true},
		{"name counted in runes not bytes", DeviceConfig{ID: "dev1", Name: strings.Repeat("é", 128), Host: "127.0.0.1", Port: 5900}, false},
		{"host at 255 chars", DeviceConfig{ID: "dev1", Name: "Dev One", Host: strings.Repeat("h", 255), Port: 5900}, false},
		{"host above 255 chars", DeviceConfig{ID: "dev1", Name: "Dev One", Host: strings.Repeat("h", 256), Port: 5900}, true},
		{"host with URL scheme", DeviceConfig{ID: "dev1", Name: "Dev One", Host: "http://10.0.0.1", Port: 5900}, true},
		{"host with whitespace", DeviceConfig{ID: "dev1", Name: "Dev One", Host: "10.0.0.1 5900", Port: 5900}, true},
	}
	for _, tc := range tests {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{tc.dev}
		err := cfg.Validate()
		if tc.wantErr && err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("%s: unexpected validation error: %v", tc.name, err)
		}
	}
}

// TestDeviceNameMustBeNonEmpty covers R-05: device display names are required
// server-side, not just by the browser form's required attribute. Empty and
// whitespace-only names are rejected by Validate with an error naming the
// device; a non-empty name still passes.
func TestDeviceNameMustBeNonEmpty(t *testing.T) {
	for _, name := range []string{"", " ", "\t", " \t\n "} {
		cfg := DefaultConfig()
		cfg.Devices = []DeviceConfig{{ID: "dev1", Name: name, Host: "127.0.0.1", Port: 5900}}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("name %q should be rejected, got nil error", name)
			continue
		}
		if !strings.Contains(err.Error(), "empty name") || !strings.Contains(err.Error(), "dev1") {
			t.Errorf("name %q: expected an 'empty name' error naming dev1, got %v", name, err)
		}
	}

	cfg := DefaultConfig()
	cfg.Devices = []DeviceConfig{{ID: "dev1", Name: "Lab Pi", Host: "127.0.0.1", Port: 5900}}
	if err := cfg.Validate(); err != nil {
		t.Errorf("non-empty name should pass: %v", err)
	}
}

// TestACLFailClosedOnEmptySubnets covers A5/F04: an enabled ACL with zero
// valid CIDRs must fail validation instead of degrading to allow-all.
func TestACLFailClosedOnEmptySubnets(t *testing.T) {
	empty := DefaultConfig()
	empty.AccessControl.Enabled = true
	empty.AccessControl.AllowedSubnets = nil
	if err := empty.Validate(); err == nil {
		t.Error("expected enabled ACL with zero CIDRs to fail validation")
	}

	blank := DefaultConfig()
	blank.AccessControl.Enabled = true
	blank.AccessControl.AllowedSubnets = []string{"", "   "}
	if err := blank.Validate(); err == nil {
		t.Error("expected enabled ACL with only blank entries to fail validation")
	}

	// Runtime backstop: even without Validate, an enabled ACL with no parsed
	// nets must deny everything instead of allowing all.
	raw := DefaultConfig()
	raw.AccessControl.Enabled = true
	if raw.IsIPAllowed(net.ParseIP("10.0.0.1")) {
		t.Error("enabled ACL with no valid CIDRs must deny all, got allow")
	}
}

// TestLoadStrictYAMLUnknownField covers A6/F12: unknown keys must fail with
// file/line-aware errors instead of being silently ignored.
func TestLoadStrictYAMLUnknownField(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	// "device" is a typo for "devices"; strict decoding must reject it.
	configYAML := `
features:
  webui_enabled: true
device:
  - id: typo
    host: 127.0.0.1
    port: 5900
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(configPath)
	if err == nil {
		t.Fatal("expected unknown-field error for 'device:' typo, got nil")
	}
	if !strings.Contains(err.Error(), "device") {
		t.Errorf("error should name the unknown field, got: %v", err)
	}
	if !strings.Contains(err.Error(), "line") {
		t.Errorf("error should carry the line number, got: %v", err)
	}
	if !strings.Contains(err.Error(), configPath) {
		t.Errorf("error should carry the file path, got: %v", err)
	}
}

// TestLoadStrictYAMLEmptyFile ensures an empty config file still loads with
// defaults under strict decoding (Decode returns io.EOF, not an error).
func TestLoadStrictYAMLEmptyFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(""), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("empty config should load with defaults: %v", err)
	}
	if cfg.ConnectionLimits.MaxDevices != 64 {
		t.Errorf("defaults lost on empty file: %+v", cfg.ConnectionLimits)
	}
}

// TestMode2ServerWaitTimeout covers A12: mode2_server_wait_timeout_sec
// defaults to 30 and accepts only the 1-300 range.
func TestMode2ServerWaitTimeout(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec != 30 {
		t.Fatalf("default = %d; want 30", cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec)
	}

	cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec != 30 {
		t.Errorf("0 -> %d; want default 30", cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec)
	}

	for _, v := range []int{1, 300} {
		ok := DefaultConfig()
		ok.ConnectionLimits.Mode2ServerWaitTimeoutSec = v
		if err := ok.Validate(); err != nil {
			t.Errorf("mode2_server_wait_timeout_sec=%d should be valid: %v", v, err)
		}
	}

	for _, v := range []int{301, 1000} {
		bad := DefaultConfig()
		bad.ConnectionLimits.Mode2ServerWaitTimeoutSec = v
		if err := bad.Validate(); err == nil {
			t.Errorf("mode2_server_wait_timeout_sec=%d above 300 should be rejected", v)
		}
	}
}

// TestNewLimitsKeysRoundTrip ensures the new connection_limits keys decode
// from YAML and survive a Save/Load cycle under strict decoding.
func TestNewLimitsKeysRoundTrip(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := `
connection_limits:
  max_devices: 100
  mode2_server_wait_timeout_sec: 45
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ConnectionLimits.MaxDevices != 100 {
		t.Errorf("max_devices = %d; want 100", cfg.ConnectionLimits.MaxDevices)
	}
	if cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec != 45 {
		t.Errorf("mode2_server_wait_timeout_sec = %d; want 45", cfg.ConnectionLimits.Mode2ServerWaitTimeoutSec)
	}

	outPath := filepath.Join(dir, "out", "config.yaml")
	if err := cfg.Save(outPath); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := Load(outPath)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if reloaded.ConnectionLimits.MaxDevices != 100 || reloaded.ConnectionLimits.Mode2ServerWaitTimeoutSec != 45 {
		t.Errorf("round trip lost new keys: %+v", reloaded.ConnectionLimits)
	}
}

// TestWebBindIsLoopback covers the host classification used by the B4
// exposure check: loopback literals are loopback, everything else (including
// an empty host meaning "all interfaces") is not.
func TestWebBindIsLoopback(t *testing.T) {
	tests := []struct {
		bind string
		want bool
	}{
		{"127.0.0.1:8080", true},
		{"[::1]:8080", true},
		{"localhost:8080", true},
		{"LOCALHOST:8080", true},
		{"0.0.0.0:8080", false},
		{":8080", false}, // empty host binds all interfaces
		{"100.64.0.1:8080", false},
		{"192.168.1.10:8080", false},
		{"relay.example.com:8080", false}, // hostname is not provably loopback
		{"not-a-bind", false},             // malformed: Validate rejects it earlier
	}
	for _, tc := range tests {
		if got := webBindIsLoopback(tc.bind); got != tc.want {
			t.Errorf("webBindIsLoopback(%q) = %v; want %v", tc.bind, got, tc.want)
		}
	}
}

// TestEvaluateWebUIExposure covers B4 (findings F15/F28): warnings for auth
// disabled and non-loopback binds, the F28 cleartext-credentials warning,
// and the refusal for auth disabled + non-loopback + ACL disabled unless
// security.allow_insecure_bind is explicitly true.
func TestEvaluateWebUIExposure(t *testing.T) {
	t.Run("default config warns non-loopback and cleartext credentials", func(t *testing.T) {
		cfg := DefaultConfig() // auth on, 0.0.0.0:8080, secure_cookies false
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal != nil {
			t.Fatalf("unexpected refusal: %v", refusal)
		}
		joined := strings.Join(warnings, "\n")
		if !strings.Contains(joined, "non-loopback") {
			t.Errorf("expected non-loopback warning, got %v", warnings)
		}
		if !strings.Contains(joined, "unencrypted") {
			t.Errorf("expected F28 cleartext-credentials warning, got %v", warnings)
		}
		if strings.Contains(joined, "auth_enabled is false") {
			t.Errorf("no auth warning expected with auth enabled, got %v", warnings)
		}
	})

	t.Run("loopback bind with auth on is silent", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Server.WebBind = "127.0.0.1:8080"
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal != nil {
			t.Fatalf("unexpected refusal: %v", refusal)
		}
		if len(warnings) != 0 {
			t.Errorf("expected no warnings for loopback+auth, got %v", warnings)
		}
	})

	t.Run("auth disabled on loopback warns but runs", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Server.WebBind = "127.0.0.1:8080"
		cfg.Security.AuthEnabled = false
		cfg.AccessControl.Enabled = false
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal != nil {
			t.Fatalf("loopback bind must not be refused: %v", refusal)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "auth_enabled is false") {
			t.Errorf("expected a single auth warning, got %v", warnings)
		}
	})

	t.Run("fully insecure combination is refused", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Server.WebBind = "0.0.0.0:8080"
		cfg.Security.AuthEnabled = false
		cfg.AccessControl.Enabled = false
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal == nil {
			t.Fatal("expected refusal for auth off + non-loopback + ACL off")
		}
		if !strings.Contains(refusal.Error(), "allow_insecure_bind") {
			t.Errorf("refusal should name the override key, got %q", refusal)
		}
		if len(warnings) == 0 {
			t.Errorf("expected warnings alongside the refusal, got none")
		}
	})

	t.Run("allow_insecure_bind overrides the refusal", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Server.WebBind = "0.0.0.0:8080"
		cfg.Security.AuthEnabled = false
		cfg.AccessControl.Enabled = false
		cfg.Security.AllowInsecureBind = true
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal != nil {
			t.Fatalf("allow_insecure_bind must permit the combination: %v", refusal)
		}
		joined := strings.Join(warnings, "\n")
		if !strings.Contains(joined, "allow_insecure_bind is true") {
			t.Errorf("expected an explicit opt-out warning, got %v", warnings)
		}
	})

	t.Run("ACL enabled prevents the refusal", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Server.WebBind = "0.0.0.0:8080"
		cfg.Security.AuthEnabled = false
		cfg.AccessControl.Enabled = true
		cfg.AccessControl.AllowedSubnets = []string{"192.168.0.0/16"}
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal != nil {
			t.Fatalf("ACL enabled must prevent refusal: %v", refusal)
		}
		if len(warnings) == 0 {
			t.Errorf("expected auth/non-loopback warnings, got none")
		}
	})

	t.Run("headless mode is never assessed", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Features.WebUIEnabled = false
		cfg.Server.WebBind = "0.0.0.0:8080"
		cfg.Security.AuthEnabled = false
		cfg.AccessControl.Enabled = false
		warnings, refusal := cfg.EvaluateWebUIExposure()
		if refusal != nil || len(warnings) != 0 {
			t.Errorf("headless mode must be silent, got warnings=%v refusal=%v", warnings, refusal)
		}
	})
}

// TestAllowInsecureBindRoundTrip ensures the new optional key decodes from
// YAML and survives Save/Load under strict decoding (DEC14: optional with a
// safe false default).
func TestAllowInsecureBindRoundTrip(t *testing.T) {
	dir := t.TempDir()

	// Absent key -> false default.
	plainPath := filepath.Join(dir, "plain.yaml")
	if err := os.WriteFile(plainPath, []byte("server:\n  web_bind: \"127.0.0.1:8080\"\n"), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(plainPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Security.AllowInsecureBind {
		t.Error("allow_insecure_bind must default to false")
	}

	// Present key -> decoded and round-tripped.
	setPath := filepath.Join(dir, "set.yaml")
	if err := os.WriteFile(setPath, []byte("security:\n  allow_insecure_bind: true\n"), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg2, err := Load(setPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg2.Security.AllowInsecureBind {
		t.Error("allow_insecure_bind: true did not decode")
	}
	outPath := filepath.Join(dir, "out", "config.yaml")
	if err := cfg2.Save(outPath); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := Load(outPath)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if !reloaded.Security.AllowInsecureBind {
		t.Error("allow_insecure_bind lost across Save/Load")
	}
}

// TestLoadWarnsOnDeprecatedTopLevelTargetsFile covers C12: the top-level
// targets_file key is deprecated in favor of server.targets_file. It still
// loads during the migration window, but Load must warn when it is the
// effective source or when it is ignored because server.targets_file is set.
func TestLoadWarnsOnDeprecatedTopLevelTargetsFile(t *testing.T) {
	dir := t.TempDir()

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	// 1. Legacy-only key: still loaded (migration window), but warned.
	configPath := filepath.Join(dir, "legacy.yaml")
	configYAML := `
targets_file: "legacy-targets.yaml"
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load legacy targets_file: %v", err)
	}
	if want := filepath.Join(dir, "legacy-targets.yaml"); cfg.TargetsPath() != want {
		t.Errorf("targets path = %q, want %q (legacy key must still resolve)", cfg.TargetsPath(), want)
	}
	out := buf.String()
	if !strings.Contains(out, "deprecated") || !strings.Contains(out, "legacy-targets.yaml") {
		t.Errorf("expected a deprecation warning naming the legacy key, got %q", out)
	}

	// 2. Both keys set: server.targets_file wins, the legacy key is ignored,
	// and the warning names both keys.
	buf.Reset()
	bothPath := filepath.Join(dir, "both.yaml")
	bothYAML := `
targets_file: "legacy-targets.yaml"
server:
  targets_file: "server-targets.yaml"
`
	if err := os.WriteFile(bothPath, []byte(bothYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg2, err := Load(bothPath)
	if err != nil {
		t.Fatalf("Load both keys: %v", err)
	}
	if want := filepath.Join(dir, "server-targets.yaml"); cfg2.TargetsPath() != want {
		t.Errorf("targets path = %q, want %q (server.targets_file must win)", cfg2.TargetsPath(), want)
	}
	out = buf.String()
	if !strings.Contains(out, "deprecated") || !strings.Contains(out, "ignored") {
		t.Errorf("expected an ignored-key deprecation warning, got %q", out)
	}

	// 3. server.targets_file only: no deprecation warning.
	buf.Reset()
	cleanPath := filepath.Join(dir, "clean.yaml")
	cleanYAML := `
server:
  targets_file: "server-targets.yaml"
`
	if err := os.WriteFile(cleanPath, []byte(cleanYAML), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := Load(cleanPath); err != nil {
		t.Fatalf("Load clean config: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no warning for server.targets_file only, got %q", buf.String())
	}
}
