package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
)

func TestBuildShutdownStepsOrder(t *testing.T) {
	var order []string
	record := func(name string) { order = append(order, name) }

	ops := shutdownOps{
		stopWeb:            func(context.Context) error { record("webui"); return nil },
		stopAcceptingMode1: func() { record("mode1-stop-accepting") },
		stopAcceptingMode2: func() { record("mode2-stop-accepting") },
		beginMeterShutdown: func() { record("meter-begin-shutdown") },
		shutdownMeter: func(context.Context) ([]string, error) {
			record("meter-sessions")
			return nil, nil
		},
		stopMode1:       func(context.Context) error { record("mode1-stop"); return nil },
		stopMode2:       func(context.Context) error { record("mode2-stop"); return nil },
		stopPinger:      func() { record("pinger-stop") },
		stopMeterTicker: func() { record("meter-ticker") },
	}

	runShutdown(context.Background(), buildShutdownSteps(ops))

	want := []string{
		"webui",
		"mode1-stop-accepting",
		"mode2-stop-accepting",
		"meter-begin-shutdown",
		"meter-sessions",
		"mode1-stop",
		"mode2-stop",
		"pinger-stop",
		"meter-ticker",
	}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("shutdown order mismatch:\n got %v\nwant %v", order, want)
	}
}

func TestRunShutdownContinuesAfterFailure(t *testing.T) {
	var ran []string
	steps := []shutdownStep{
		{name: "first", run: func(context.Context) error {
			ran = append(ran, "first")
			return errors.New("boom")
		}},
		{name: "second", run: func(context.Context) error {
			ran = append(ran, "second")
			return nil
		}},
	}

	runShutdown(context.Background(), steps)

	if !reflect.DeepEqual(ran, []string{"first", "second"}) {
		t.Fatalf("expected all steps to run despite failure, got %v", ran)
	}
}

func TestPIDFileCandidatesPreferRuntimeDir(t *testing.T) {
	candidates := pidFileCandidates("/etc/microvnc-relay/config.yaml", "")
	if len(candidates) == 0 || candidates[0] != "/run/microvnc-relay/microvnc-relay.pid" {
		t.Fatalf("expected systemd runtime dir first, got %v", candidates)
	}

	wantConfigDir := filepath.Join("/etc/microvnc-relay", "microvnc-relay.pid")
	found := false
	for _, c := range candidates {
		if c == wantConfigDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected config-dir fallback %q in %v", wantConfigDir, candidates)
	}
}

// TestPIDFileCandidatesExplicitWins covers R-12: -pid-file is the single
// candidate for both the daemon and --reload.
func TestPIDFileCandidatesExplicitWins(t *testing.T) {
	explicit := filepath.Join(t.TempDir(), "custom.pid")
	candidates := pidFileCandidates("/etc/microvnc-relay/config.yaml", explicit)
	if len(candidates) != 1 || candidates[0] != explicit {
		t.Fatalf("expected only the explicit pid file, got %v", candidates)
	}
}

// TestWritePIDFileHonorsExplicitPath covers R-12: the daemon writes -pid-file.
func TestWritePIDFileHonorsExplicitPath(t *testing.T) {
	explicit := filepath.Join(t.TempDir(), "daemon.pid")
	if got := writePIDFile("", explicit); got != explicit {
		t.Fatalf("writePIDFile returned %q; want %q", got, explicit)
	}
	data, err := os.ReadFile(explicit)
	if err != nil {
		t.Fatalf("read explicit pid file: %v", err)
	}
	if strings.TrimSpace(string(data)) != fmt.Sprintf("%d", os.Getpid()) {
		t.Fatalf("pid file content %q; want %d", data, os.Getpid())
	}
	// --reload resolves the same explicit path.
	if runtime.GOOS == "linux" {
		pid, path, err := findRunningPID("", explicit)
		if err != nil || pid != os.Getpid() || path != explicit {
			t.Fatalf("findRunningPID(explicit) = %d, %q, %v", pid, path, err)
		}
	}
}

func TestFindRunningPIDRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("O_NOFOLLOW is not enforced on Windows")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "real.pid")
	if err := os.WriteFile(target, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatalf("write pid target: %v", err)
	}
	link := filepath.Join(dir, "link.pid")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	if _, _, err := findRunningPID("", link); err == nil {
		t.Fatal("expected a symlinked PID file to be rejected")
	}
}

func TestFindRunningPIDAcceptsSelf(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process-name verification reads /proc on Linux only")
	}

	pidPath := filepath.Join(t.TempDir(), "microvnc-relay.pid")
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	pid, path, err := findRunningPID("", pidPath)
	if err != nil {
		t.Fatalf("expected own PID to be accepted: %v", err)
	}
	if pid != os.Getpid() || path != pidPath {
		t.Fatalf("unexpected result pid=%d path=%q", pid, path)
	}
}

func TestFindRunningPIDRejectsUnrelatedProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process-name verification reads /proc on Linux only")
	}

	// PID 1 is init/systemd in every normal environment. If this sandbox is
	// exotic enough that PID 1 looks like the relay, skip instead of lying.
	if comm, err := os.ReadFile("/proc/1/comm"); err == nil && strings.Contains(string(comm), "microvnc-relay") {
		t.Skip("PID 1 in this environment is the relay")
	}

	pidPath := filepath.Join(t.TempDir(), "pid")
	if err := os.WriteFile(pidPath, []byte("1\n"), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	if _, _, err := findRunningPID("", pidPath); err == nil {
		t.Fatal("expected PID 1 to be rejected as not μVNC Relay")
	}
}

func TestFindRunningPIDReportsStale(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "pid")
	// Above the default kernel PID ceiling: never a live process.
	if err := os.WriteFile(pidPath, []byte("999999999\n"), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	_, _, err := findRunningPID("", pidPath)
	if err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale PID report, got %v", err)
	}
}

// captureSlogWarnings runs fn with slog's default handler redirected into a
// buffer and returns everything it logged at Warn level or above.
func captureSlogWarnings(t *testing.T, fn func()) string {
	t.Helper()
	var buf strings.Builder
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(orig)
	fn()
	return buf.String()
}

// TestCheckWebUIExposureRefusesInsecureCombination covers B4 wiring: the
// dangerous combination (auth off + non-loopback bind + ACL off) must be
// refused, warnings must reach the log, and security.allow_insecure_bind
// must be the only override.
func TestCheckWebUIExposureRefusesInsecureCombination(t *testing.T) {
	insecure := func() *config.Config {
		cfg := config.DefaultConfig()
		cfg.Server.WebBind = "0.0.0.0:8080"
		cfg.Security.AuthEnabled = false
		cfg.AccessControl.Enabled = false
		return cfg
	}

	t.Run("refuses without the opt-out", func(t *testing.T) {
		cfg := insecure()
		out := captureSlogWarnings(t, func() {
			if err := checkWebUIExposure(cfg); err == nil {
				t.Fatal("expected refusal for the insecure combination")
			}
		})
		if !strings.Contains(out, "auth_enabled is false") {
			t.Errorf("expected auth warning in log output, got %q", out)
		}
	})

	t.Run("allows with allow_insecure_bind", func(t *testing.T) {
		cfg := insecure()
		cfg.Security.AllowInsecureBind = true
		out := captureSlogWarnings(t, func() {
			if err := checkWebUIExposure(cfg); err != nil {
				t.Fatalf("allow_insecure_bind must permit startup: %v", err)
			}
		})
		if !strings.Contains(out, "allow_insecure_bind is true") {
			t.Errorf("expected explicit opt-out warning in log output, got %q", out)
		}
	})

	t.Run("safe configuration is silent", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.Server.WebBind = "127.0.0.1:8080"
		out := captureSlogWarnings(t, func() {
			if err := checkWebUIExposure(cfg); err != nil {
				t.Fatalf("loopback+auth must start cleanly: %v", err)
			}
		})
		if out != "" {
			t.Errorf("expected no warnings for loopback+auth, got %q", out)
		}
	})
}
