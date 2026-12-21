//go:build windows

package main

import "os"

// isRoot has no meaning on Windows.
func isRoot() bool { return false }

func openPIDFileForRead(path string) (*os.File, error) { return os.Open(path) }

func createPIDFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

// verifyProcessName is a no-op on Windows; sendReloadSignal already reports
// that SIGHUP-based reload is unsupported there.
func verifyProcessName(int) error { return nil }
