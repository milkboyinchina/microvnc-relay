package config

import (
	"bytes"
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
			ID:            "test-pi",
			Name:          "Test Pi",
			Host:          "192.168.1.100",
			Port:          5900,
			VirtualPort:   5915,
			VNCServerType: "x11vnc",
			Enabled:       true,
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
	if loaded[0].VNCServerType != "x11vnc" {
		t.Errorf("vnc_server_type lost across Save/Load: %q", loaded[0].VNCServerType)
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

// TestLoadTargetsFileWarnsAndTightensPermissiveMode covers B12b (finding
// F22): a group/world-readable targets.yaml must produce an operator warning
// and be best-effort tightened to 0600.
func TestLoadTargetsFileWarnsAndTightensPermissiveMode(t *testing.T) {
	dir := t.TempDir()
	targetsPath := filepath.Join(dir, "targets.yaml")
	if err := os.WriteFile(targetsPath, []byte("targets: []\n"), 0644); err != nil {
		t.Fatalf("write targets: %v", err)
	}
	// WriteFile applies umask; force the mode deterministically.
	if err := os.Chmod(targetsPath, 0644); err != nil {
		t.Fatalf("chmod targets: %v", err)
	}

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	if _, err := LoadTargetsFile(targetsPath); err != nil {
		t.Fatalf("LoadTargetsFile: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "permissive mode") || !strings.Contains(out, "0644") {
		t.Errorf("expected permissive-mode warning naming 0644, got %q", out)
	}

	info, err := os.Stat(targetsPath)
	if err != nil {
		t.Fatalf("stat targets: %v", err)
	}
	if info.Mode().Perm() != ExpectedTargetsMode {
		t.Errorf("mode = %04o; want %04o after best-effort tighten", info.Mode().Perm(), ExpectedTargetsMode)
	}
}

// TestLoadTargetsFileSilentOnOwnerOnly covers B12b: an owner-only targets
// file must not warn.
func TestLoadTargetsFileSilentOnOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	targetsPath := filepath.Join(dir, "targets.yaml")
	if err := os.WriteFile(targetsPath, []byte("targets: []\n"), 0600); err != nil {
		t.Fatalf("write targets: %v", err)
	}
	if err := os.Chmod(targetsPath, 0600); err != nil {
		t.Fatalf("chmod targets: %v", err)
	}

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	if _, err := LoadTargetsFile(targetsPath); err != nil {
		t.Fatalf("LoadTargetsFile: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no warning for owner-only file, got %q", buf.String())
	}
}

// TestLoadWarnsOnPermissiveTargetsMode covers the config.Load path: the
// warning must surface when Load picks up a loose targets.yaml next to the
// config file.
func TestLoadWarnsOnPermissiveTargetsMode(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	targetsPath := filepath.Join(dir, "targets.yaml")

	configYAML := "server:\n  web_bind: \"127.0.0.1:8080\"\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(targetsPath, []byte("targets: []\n"), 0640); err != nil {
		t.Fatalf("write targets: %v", err)
	}
	if err := os.Chmod(targetsPath, 0640); err != nil {
		t.Fatalf("chmod targets: %v", err)
	}

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	if _, err := Load(configPath); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(buf.String(), "permissive mode") {
		t.Errorf("expected permissive-mode warning via Load, got %q", buf.String())
	}
}

// TestLoadTargetsFileDoesNotChmodSymlink covers R-B03: a symlinked targets file
// is reported but never chmodded, so the link target's mode cannot be changed
// from the config directory.
func TestLoadTargetsFileDoesNotChmodSymlink(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real-targets.yaml")
	if err := os.WriteFile(realPath, []byte("targets: []\n"), 0644); err != nil {
		t.Fatalf("write targets: %v", err)
	}
	if err := os.Chmod(realPath, 0644); err != nil {
		t.Fatalf("chmod targets: %v", err)
	}
	linkPath := filepath.Join(dir, "targets.yaml")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	orig := warnWriter
	var buf bytes.Buffer
	warnWriter = &buf
	defer func() { warnWriter = orig }()

	if _, err := LoadTargetsFile(linkPath); err != nil {
		t.Fatalf("LoadTargetsFile: %v", err)
	}
	if !strings.Contains(buf.String(), "symlink") {
		t.Errorf("expected a symlink warning, got %q", buf.String())
	}

	info, err := os.Stat(realPath)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if info.Mode().Perm() != 0644 {
		t.Errorf("target mode = %04o; want 0644 untouched", info.Mode().Perm())
	}
}
