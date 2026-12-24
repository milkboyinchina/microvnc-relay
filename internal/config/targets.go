package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// TargetsConfigFile represents the top-level structure of targets.yaml.
type TargetsConfigFile struct {
	Targets []DeviceConfig `yaml:"targets"`
}

// ResolveTargetsPath determines the path to targets.yaml based on configPath and explicit override.
func ResolveTargetsPath(configPath, explicitOverride string) string {
	if strings.TrimSpace(explicitOverride) != "" {
		if filepath.IsAbs(explicitOverride) {
			return explicitOverride
		}
		if configPath != "" {
			return filepath.Join(filepath.Dir(configPath), explicitOverride)
		}
		return explicitOverride
	}

	if configPath != "" {
		return filepath.Join(filepath.Dir(configPath), "targets.yaml")
	}

	return "./targets.yaml"
}

// LoadTargetsFile reads and parses a standalone targets.yaml file.
func LoadTargetsFile(path string) ([]DeviceConfig, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- operator-configured targets file path
	if err != nil {
		return nil, err
	}

	// B12b (finding F22): targets.yaml lists internal VNC target hosts and
	// ports. Warn — and best-effort tighten — when it is group/world-readable.
	checkTargetsFileMode(path)

	// Reject unknown keys: a `devices:` typo must fail loudly instead of
	// silently yielding zero targets.
	var tf TargetsConfigFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&tf); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil // empty file: no targets, not an error
		}
		return nil, fmt.Errorf("parse targets yaml %s: %w", path, err)
	}

	return tf.Targets, nil
}

// ExpectedTargetsMode is the expected permission mode for targets.yaml:
// owner-only. SaveTargetsFile already writes 0600 (os.CreateTemp default);
// files created by hand or by older installers may be looser.
const ExpectedTargetsMode os.FileMode = 0o600

// checkTargetsFileMode warns when a targets file is group/world-readable and
// best-effort tightens it to 0600 (plan B12b, finding F22). A 0640 file is
// acceptable only when the group is exclusively the service account; the
// portable rule is owner-only, so any group/other bit triggers the warning.
// Warnings go to warnWriter (os.Stderr in production), matching the config
// package's no-logger-dependency convention.
func checkTargetsFileMode(path string) {
	info, err := os.Lstat(path)
	if err != nil {
		return // unreadable path: LoadTargetsFile reports the read error
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// Never chmod through a symlink: that would change the mode of a file
		// outside the config directory. Report the target's mode for the
		// warning, but leave the link and its target untouched.
		target, statErr := os.Stat(path)
		if statErr != nil {
			return
		}
		if mode := target.Mode().Perm(); mode&0o077 != 0 {
			fmt.Fprintf(warnWriter,
				"warning: targets file %s (symlink) has permissive mode %04o (group/world-readable); expected %04o owner-only; not tightening a symlink, chmod the target instead\n",
				path, mode, ExpectedTargetsMode)
		}
		return
	}
	mode := info.Mode().Perm()
	if mode&0o077 == 0 {
		return // owner-only: expected
	}

	fmt.Fprintf(warnWriter,
		"warning: targets file %s has permissive mode %04o (group/world-readable); expected %04o owner-only\n",
		path, mode, ExpectedTargetsMode)

	if chmodErr := os.Chmod(path, ExpectedTargetsMode); chmodErr != nil {
		fmt.Fprintf(warnWriter,
			"warning: could not tighten %s to %04o (%v); run: chmod %04o %s\n",
			path, ExpectedTargetsMode, chmodErr, ExpectedTargetsMode, path)
		return
	}
	fmt.Fprintf(warnWriter, "warning: tightened %s to %04o\n", path, ExpectedTargetsMode)
}

// SaveTargetsFile atomically writes targets to the specified path without touching config.yaml.
func SaveTargetsFile(path string, targets []DeviceConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("targets file path cannot be empty")
	}

	tf := TargetsConfigFile{Targets: targets}
	data, err := yaml.Marshal(&tf)
	if err != nil {
		return fmt.Errorf("marshal targets to yaml: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("create targets dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, "targets-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary targets file: %w", err)
	}
	tmpName := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp targets: %w", err)
	}

	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("sync temp targets: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp targets: %w", err)
	}

	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("atomic rename targets: %w", err)
	}

	return nil
}
