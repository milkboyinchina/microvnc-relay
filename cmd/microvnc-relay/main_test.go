package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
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

// ---------------------------------------------------------------------------
// E9: run() CLI surface — exit codes and seams extracted from main().
// ---------------------------------------------------------------------------

// captureOutput redirects os.Stdout and os.Stderr into buffers for the
// duration of fn and returns everything written to each. Both streams are
// restored via defer even if fn panics (R-E09), so a failing test can never
// leave the process writing to a dead pipe.
func captureOutput(t *testing.T, fn func()) (string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout, os.Stderr = wOut, wErr
	doneOut := make(chan string, 1)
	doneErr := make(chan string, 1)
	go func() {
		var buf strings.Builder
		_, _ = io.Copy(&buf, rOut)
		doneOut <- buf.String()
	}()
	go func() {
		var buf strings.Builder
		_, _ = io.Copy(&buf, rErr)
		doneErr <- buf.String()
	}()
	// Always restore the streams and close the pipes, even if fn panics.
	// On the normal path the explicit Close below runs first, making the
	// deferred Close a no-op; on the panic path the deferred Close is the
	// one that lets the copy goroutines drain and exit.
	defer func() {
		_ = wOut.Close()
		_ = wErr.Close()
		os.Stdout, os.Stderr = origOut, origErr
		_ = rOut.Close()
		_ = rErr.Close()
	}()
	fn()
	// Close the write ends so the copy goroutines reach EOF and deliver.
	_ = wOut.Close()
	_ = wErr.Close()
	return <-doneOut, <-doneErr
}

// captureStdout redirects os.Stdout into a buffer for the duration of fn and
// returns everything written. Stderr is captured and discarded.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	out, _ := captureOutput(t, fn)
	return out
}

// TestRunVersionFlag pins the --version exit code and output.
func TestRunVersionFlag(t *testing.T) {
	var code int
	out := captureStdout(t, func() { code = run([]string{"--version"}) })
	if code != 0 {
		t.Fatalf("--version exit code = %d; want 0", code)
	}
	if !strings.Contains(out, Version) {
		t.Errorf("--version output %q missing version %q", out, Version)
	}
}

// TestRunHelpFlagExitsZero pins flag.ExitOnError parity: -h exits 0. The
// usage text goes to stderr and is captured so it does not leak into the
// test output (R-E09); the assertion also proves the capture saw it.
func TestRunHelpFlagExitsZero(t *testing.T) {
	var code int
	_, errOut := captureOutput(t, func() { code = run([]string{"-h"}) })
	if code != 0 {
		t.Fatalf("-h exit code = %d; want 0", code)
	}
	if !strings.Contains(errOut, "Usage of microvnc-relay") {
		t.Errorf("-h stderr %q missing the usage text", errOut)
	}
}

// TestRunUnknownFlagExitsTwo pins flag.ExitOnError parity: parse errors exit
// 2. The error message and usage go to stderr and are captured so they do
// not leak into the test output (R-E09).
func TestRunUnknownFlagExitsTwo(t *testing.T) {
	var code int
	_, errOut := captureOutput(t, func() { code = run([]string{"--no-such-flag"}) })
	if code != 2 {
		t.Fatalf("unknown flag exit code = %d; want 2", code)
	}
	if !strings.Contains(errOut, "flag provided but not defined: -no-such-flag") {
		t.Errorf("unknown-flag stderr %q missing the parse error", errOut)
	}
}

// TestRunCheckConfigExitCodes covers --check-config: valid config exits 0,
// invalid config and missing file exit 1.
func TestRunCheckConfigExitCodes(t *testing.T) {
	dir := t.TempDir()

	valid := filepath.Join(dir, "config.yaml")
	validYAML := `
server:
  web_bind: "127.0.0.1:0"
  vnc_bind: "127.0.0.1"
features:
  webui_enabled: true
  mode1_enabled: true
  mode2_enabled: false
  latency_probes_enabled: false
  bandwidth_metering_enabled: false
security:
  auth_enabled: false
devices:
  - id: "dev1"
    name: "Dev One"
    host: "10.0.0.1"
    port: 5900
`
	if err := os.WriteFile(valid, []byte(validYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if code := run([]string{"--check-config", "-c", valid}); code != 0 {
		t.Errorf("valid config exit code = %d; want 0", code)
	}

	// Duplicate device IDs fail validation → Load error → exit 1.
	dup := filepath.Join(dir, "dup.yaml")
	dupYAML := strings.Replace(validYAML, `    port: 5900`,
		"    port: 5900\n  - id: \"dev1\"\n    name: \"Dev Dup\"\n    host: \"10.0.0.2\"\n    port: 5900", 1)
	if err := os.WriteFile(dup, []byte(dupYAML), 0o600); err != nil {
		t.Fatalf("write dup config: %v", err)
	}
	if code := run([]string{"--check-config", "-c", dup}); code != 1 {
		t.Errorf("duplicate-ID config exit code = %d; want 1", code)
	}

	// Missing file → Load error → exit 1.
	if code := run([]string{"--check-config", "-c", filepath.Join(dir, "missing.yaml")}); code != 1 {
		t.Errorf("missing config exit code = %d; want 1", code)
	}
}

// TestRunReloadWithoutDaemonExitsOne covers the --reload failure path. An
// explicit -pid-file is the only candidate, so the outcome is deterministic
// regardless of what lives in /run or /tmp.
func TestRunReloadWithoutDaemonExitsOne(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "missing.pid")
	if code := run([]string{"--reload", "-pid-file", pidPath}); code != 1 {
		t.Fatalf("--reload without a running daemon exit code = %d; want 1", code)
	}
}

// TestRunReloadSignalsRunningDaemon covers the --reload success path: the
// test binary's comm ("microvnc-relay.test") passes verifyProcessName, so
// its own PID is a valid reload target. R-E09: instead of only checking the
// exit code, the test catches SIGHUP in-process via signal.Notify and
// asserts actual delivery; cleanup restores the prior SIGHUP disposition.
func TestRunReloadSignalsRunningDaemon(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SIGHUP delivery and /proc process-name verification are Linux-only")
	}

	// Catch SIGHUP so delivery is observable. Save/restore the disposition:
	// signal.Stop reverts to the default handler, so re-Ignore only if
	// SIGHUP was already ignored before this test ran.
	wasIgnored := signal.Ignored(syscall.SIGHUP)
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGHUP)
	t.Cleanup(func() {
		signal.Stop(sigChan)
		if wasIgnored {
			signal.Ignore(syscall.SIGHUP)
		}
	})

	pidPath := filepath.Join(t.TempDir(), "daemon.pid")
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	var code int
	out := captureStdout(t, func() { code = run([]string{"--reload", "-pid-file", pidPath}) })
	if code != 0 {
		t.Fatalf("--reload exit code = %d; want 0", code)
	}
	if !strings.Contains(out, "Reload signal (SIGHUP) sent") {
		t.Errorf("--reload stdout %q missing the sent-confirmation", out)
	}

	// sendReloadSignal is a synchronous kill(pid, SIGHUP), so the signal is
	// already queued by the time run() returned; the timeout only absorbs
	// runtime signal-forwarding jitter.
	select {
	case sig := <-sigChan:
		if sig != syscall.SIGHUP {
			t.Errorf("received %v; want SIGHUP", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SIGHUP was not delivered to the process within 2s of --reload")
	}
}

// TestPIDFileCandidatesIncludeXDGRuntimeDir pins the XDG_RUNTIME_DIR seam:
// the runtime dir is a PID candidate for both the daemon and --reload.
func TestPIDFileCandidatesIncludeXDGRuntimeDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("XDG_RUNTIME_DIR is a POSIX convention")
	}
	xdg := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)

	candidates := pidFileCandidates("/etc/microvnc-relay/config.yaml", "")
	want := filepath.Join(xdg, "microvnc-relay.pid")
	for _, c := range candidates {
		if c == want {
			return
		}
	}
	t.Fatalf("expected XDG candidate %q in %v", want, candidates)
}

// TestHandleSIGHUPAppliesReload exercises the extracted SIGHUP handler:
// config.Load from disk + ApplyReload + Mode 1 reconcile + pinger refresh,
// the exact sequence the signal loop runs.
func TestHandleSIGHUPAppliesReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	writeCfg := func(pingSec int, devID string) {
		yaml := fmt.Sprintf(`server:
  web_bind: "127.0.0.1:0"
  vnc_bind: "127.0.0.1"
features:
  webui_enabled: true
  mode1_enabled: true
  mode2_enabled: false
  latency_probes_enabled: false
  bandwidth_metering_enabled: false
security:
  auth_enabled: false
telemetry:
  target_ping_interval_sec: %d
devices:
  - id: %q
    name: "Dev"
    host: "10.0.0.1"
    port: 5900
`, pingSec, devID)
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}

	writeCfg(15, "dev1")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("initial Load: %v", err)
	}
	if got := cfg.Runtime().PingInterval; got != 15*time.Second {
		t.Fatalf("initial PingInterval = %v; want 15s", got)
	}

	writeCfg(30, "dev2")
	var gotDevices []config.DeviceConfig
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	handleSIGHUP(sighupReloadOps{
		cfg:         cfg,
		configPath:  cfgPath,
		reloadMode1: func(devs []config.DeviceConfig) error { gotDevices = devs; return nil },
		pinger:      pinger,
	})

	if got := cfg.Runtime().PingInterval; got != 30*time.Second {
		t.Errorf("PingInterval after SIGHUP = %v; want 30s", got)
	}
	if len(gotDevices) != 1 || gotDevices[0].ID != "dev2" {
		t.Errorf("reloadMode1 received %+v; want exactly the reloaded dev2", gotDevices)
	}
}

// TestHandleSIGHUPKeepsStateOnBadConfig pins the rejection semantics: an
// unloadable candidate is logged and skipped; the running state survives and
// Mode 1 is not rebound.
func TestHandleSIGHUPKeepsStateOnBadConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("telemetry:\n  target_ping_interval_sec: 15\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("initial Load: %v", err)
	}

	// Corrupt the file: Load must fail on the next SIGHUP.
	if err := os.WriteFile(cfgPath, []byte("devices: [unclosed\n"), 0o600); err != nil {
		t.Fatalf("corrupt config: %v", err)
	}

	rebound := false
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	handleSIGHUP(sighupReloadOps{
		cfg:         cfg,
		configPath:  cfgPath,
		reloadMode1: func([]config.DeviceConfig) error { rebound = true; return nil },
		pinger:      pinger,
	})

	if rebound {
		t.Error("Mode 1 rebind must not run when the candidate config fails to load")
	}
	if got := cfg.Runtime().PingInterval; got != 15*time.Second {
		t.Errorf("PingInterval changed after failed reload: %v; want 15s", got)
	}
}
