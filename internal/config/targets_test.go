package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStandaloneTargetsLoadAndSave(t *testing.T) {
	tmpDir := t.TempDir()
	targetsPath := filepath.Join(tmpDir, "targets.yaml")

	devices := []DeviceConfig{
		{
			ID:          "test-pi",
			Name:        "Test Pi",
			Host:        "192.168.1.100",
			Port:        5900,
			VirtualPort: 5915,
			Enabled:     true,
		},
		{
			ID:      "test-mode2",
			Name:    "Mode2 Only",
			Mode2ID: 9999,
			Enabled: true,
		},
	}

	if err := SaveTargetsFile(targetsPath, devices); err != nil {
		t.Fatalf("SaveTargetsFile failed: %v", err)
	}

	loaded, err := LoadTargetsFile(targetsPath)
	if err != nil {
		t.Fatalf("LoadTargetsFile failed: %v", err)
	}

	if len(loaded) != 2 {
		t.Fatalf("expected 2 targets, got %d", len(loaded))
	}
	if loaded[0].ID != "test-pi" || loaded[1].Mode2ID != 9999 {
		t.Errorf("unexpected loaded targets content: %+v", loaded)
	}
}

func TestLoadTargetsFileRejectsUnknownKeys(t *testing.T) {
	tmpDir := t.TempDir()
	targetsPath := filepath.Join(tmpDir, "targets.yaml")

	// `devices:` is the config.yaml key; in targets.yaml it is a typo that
	// used to be silently discarded, leaving zero targets.
	badYAML := `
devices:
  - id: "typo-device"
    host: "10.0.0.1"
    port: 5900
`
	if err := os.WriteFile(targetsPath, []byte(badYAML), 0640); err != nil {
		t.Fatalf("write targets failed: %v", err)
	}

	if _, err := LoadTargetsFile(targetsPath); err == nil {
		t.Fatal("expected unknown-key error for devices: in targets.yaml")
	} else if !strings.Contains(err.Error(), "devices") {
		t.Fatalf("expected error to name the unknown field, got: %v", err)
	}
}

func TestLoadTargetsFileEmptyIsNotAnError(t *testing.T) {
	tmpDir := t.TempDir()
	targetsPath := filepath.Join(tmpDir, "targets.yaml")
	if err := os.WriteFile(targetsPath, nil, 0640); err != nil {
		t.Fatalf("write empty targets failed: %v", err)
	}

	targets, err := LoadTargetsFile(targetsPath)
	if err != nil {
		t.Fatalf("empty targets file should not error: %v", err)
	}
	if len(targets) != 0 {
		t.Fatalf("expected no targets, got %d", len(targets))
	}
}

func TestDualConfigLoadPrecedence(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	targetsPath := filepath.Join(tmpDir, "targets.yaml")

	configYAML := `
server:
  web_bind: "127.0.0.1:8080"
devices:
  - id: "inline-device"
    name: "Inline Device"
    host: "10.0.0.1"
    port: 5900
    enabled: true
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config failed: %v", err)
	}

	// 1. Without targets.yaml, inline devices from config.yaml are loaded
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load config failed: %v", err)
	}
	if len(cfg.Devices) != 1 || cfg.Devices[0].ID != "inline-device" {
		t.Errorf("expected inline device, got %+v", cfg.Devices)
	}

	// 2. Now create targets.yaml -> it takes precedence over inline devices
	standaloneTargets := []DeviceConfig{
		{
			ID:          "standalone-target",
			Name:        "Standalone Target",
			Host:        "10.0.0.2",
			Port:        5900,
			VirtualPort: 5930,
			Enabled:     true,
		},
	}
	if err := SaveTargetsFile(targetsPath, standaloneTargets); err != nil {
		t.Fatalf("SaveTargetsFile failed: %v", err)
	}

	cfg2, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load config with targets.yaml failed: %v", err)
	}
	if len(cfg2.Devices) != 1 || cfg2.Devices[0].ID != "standalone-target" {
		t.Errorf("expected standalone target, got %+v", cfg2.Devices)
	}
}
