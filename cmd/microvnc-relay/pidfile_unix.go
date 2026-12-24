//go:build !windows

package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
)

// isRoot reports whether the process runs with uid 0.
func isRoot() bool {
	return os.Geteuid() == 0
}

// openPIDFileForRead opens path read-only without following symlinks, so a
// planted link cannot redirect the reload logic to an unrelated file.
func openPIDFileForRead(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- PID file path comes from fixed runtime/config directories and refuses symlinks
}

// createPIDFile creates or truncates path without following symlinks and with
// owner-only permissions.
func createPIDFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600) // #nosec G304 -- PID file path comes from fixed runtime/config directories and refuses symlinks
}

// verifyProcessName checks /proc/<pid>/comm before we signal a PID taken from
// a file: a stale or attacker-controlled PID file must not turn --reload into
// a signal to an unrelated process. Non-Linux unix has no /proc; it is a
// documented best-effort path.
func verifyProcessName(pid int) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return fmt.Errorf("cannot verify process name for pid %d: %w", pid, err)
	}
	comm := strings.TrimSpace(string(data))
	if !strings.Contains(comm, "microvnc-relay") && !strings.Contains(comm, "uvnc-relay") {
		return fmt.Errorf("pid %d belongs to %q, not μVNC Relay", pid, comm)
	}
	return nil
}
