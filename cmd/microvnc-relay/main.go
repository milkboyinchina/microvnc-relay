package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
	"github.com/milkboyinchina/microvnc-relay/internal/web"
)

// Version is the current application version (overridden by -ldflags at build time).
var Version = "0.1.0-alpha"

func main() {
	os.Exit(run(os.Args[1:]))
}

// run parses CLI arguments and dispatches the requested action. It returns
// the process exit code (E9: extracted from main so the CLI surface is
// unit-testable without spawning a subprocess). Exit codes match the
// pre-refactor os.Exit values:
//
//	0  --version, -h/--help, successful --reload, valid --check-config,
//	   clean daemon shutdown
//	1  config load failure, insecure-exposure refusal, logger failure,
//	   startup port collision, --reload failure
//	2  flag parse error (parity with flag.ExitOnError)
func run(args []string) int {
	var (
		configPath  string
		pidFile     string
		showVersion bool
		checkConfig bool
		doReload    bool
	)

	fs := flag.NewFlagSet("microvnc-relay", flag.ContinueOnError)
	fs.StringVar(&configPath, "config", "", "Path to YAML configuration file")
	fs.StringVar(&configPath, "c", "", "Path to YAML configuration file (shorthand)")
	fs.StringVar(&pidFile, "pid-file", "", "PID file path used by the daemon and --reload (default: runtime or config directory)")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")
	fs.BoolVar(&showVersion, "v", false, "Print version and exit (shorthand)")
	fs.BoolVar(&checkConfig, "check-config", false, "Validate configuration file and exit (0 = valid, 1 = invalid)")
	fs.BoolVar(&doReload, "reload", false, "Send reload signal (SIGHUP) to running daemon and exit")
	fs.BoolVar(&doReload, "r", false, "Send reload signal (SIGHUP) to running daemon (shorthand)")
	if err := fs.Parse(args); err != nil {
		// flag.ExitOnError (the previous behavior) prints the message and
		// usage to stderr, then exits 0 for -h and 2 for any other error.
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if showVersion {
		fmt.Printf("μVNC Relay (microvnc-relay) version %s (dev_build=%v)\n", Version, IsDevBuild)
		return 0
	}

	if doReload {
		// Resolve the same config path the daemon would use so --reload and
		// the daemon agree on the config-directory PID fallback.
		return handleCLIReload(resolveConfigPath(configPath), pidFile)
	}

	return runDaemon(configPath, pidFile, checkConfig)
}

// runDaemon is the long-running daemon path extracted from main (E9). It
// returns the exit code main would have passed to os.Exit: 0 on clean
// shutdown, 1 on any startup failure.
func runDaemon(configPath, pidFile string, checkConfig bool) int {
	printBanner()

	// Locate config file
	resolvedConfig := resolveConfigPath(configPath)

	cfg, err := config.Load(resolvedConfig)
	if err != nil {
		slog.Error("Failed to load configuration", "path", resolvedConfig, "error", err)
		return 1
	}

	if checkConfig {
		fmt.Printf("Configuration %s is valid (%d device(s))\n", resolvedConfig, len(cfg.Devices))
		return 0
	}

	// Initialize dual logger (stderr + fixed O(1) in-memory ring buffer)
	appLogger, err := logger.New(cfg.Logging, os.Stderr)
	if err != nil {
		slog.Error("Failed to initialize logger", "error", err)
		return 1
	}
	defer appLogger.Close()
	appLogger.SetAsDefault()

	// B4 (findings F15/F28): warn loudly on insecure WebUI exposure and
	// refuse the dangerous combination (auth off + non-loopback bind + ACL
	// off) unless security.allow_insecure_bind is explicitly true. Runs
	// before the PID file is written so a refusal never leaves one behind.
	if err := checkWebUIExposure(cfg); err != nil {
		slog.Error("Refusing to start with an insecure WebUI exposure", "error", err)
		return 1
	}

	pidPath := writePIDFile(resolvedConfig, pidFile)
	if pidPath != "" {
		defer os.Remove(pidPath)
		slog.Debug("Registered process PID file", "path", pidPath, "pid", os.Getpid())
	}

	slog.Info("Loaded configuration", "path", resolvedConfig)
	logConfigurationSummary(cfg)

	// Initialize traffic meter and 24h ring buffer
	meter := proxy.NewTrafficMeter(cfg.Features.BandwidthMeteringEnabled)
	admission := proxy.NewAdmissionController(cfg.ConnectionLimits)
	// One process-wide gate for accepted-but-unauthenticated sockets. Mode 1,
	// Mode 2 reverse, and Mode 2 viewer all draw from the same capacity.
	handshakeSem := proxy.NewSemaphore(cfg.ConnectionLimits.MaxPendingHandshakes)
	stopMeter := make(chan struct{})
	if cfg.Features.BandwidthMeteringEnabled {
		go func() {
			ticker := time.NewTicker(1 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					meter.SampleTick()
				case <-stopMeter:
					return
				}
			}
		}()
	}

	// Start Mode 1 Port-Mapped Proxy Engine
	mode1Mgr := proxy.NewMode1Manager(cfg, meter, slog.Default())
	mode1Mgr.SetAdmissionController(admission)
	mode1Mgr.SetHandshakeSemaphore(handshakeSem)
	if err := mode1Mgr.Start(); err != nil {
		slog.Warn("[PORT COLLISION] One or more Mode 1 listeners failed to bind at startup", "error", err)
	}

	// Start Mode 2 UltraVNC ID Reverse Matchmaker
	mode2Mgr := proxy.NewMode2Manager(cfg, meter, slog.Default())
	mode2Mgr.SetAdmissionController(admission)
	mode2Mgr.SetHandshakeSemaphore(handshakeSem)
	if err := mode2Mgr.Start(); err != nil {
		slog.Error("[PORT COLLISION] Failed to start Mode 2 repeater listeners", "error", err)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		runShutdown(stopCtx, buildShutdownSteps(shutdownOps{
			stopMode1:       mode1Mgr.Stop,
			stopMeterTicker: func() { close(stopMeter) },
		}))
		cancel()
		return 1
	}

	// Start Two-Hop Latency Engine (Hop 2 TCP SYN pinger; Hop 1 TCP_INFO sampled in meter.SampleTick)
	pinger := telemetry.NewPinger(
		cfg,
		slog.Default(),
		meter.UpdateDeviceTargetRTT,
		mode2Mgr.HasPendingServer,
	)
	pinger.Start()

	// Start Embedded WebUI, REST API, and WebSocket Telemetry Hub
	webServer, err := web.NewServer(
		cfg,
		resolvedConfig,
		meter,
		pinger,
		appLogger,
		mode1Mgr.Reload,
		Version,
	)
	if err != nil {
		slog.Error("Failed to initialize WebUI server", "error", err)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		runShutdown(stopCtx, buildShutdownSteps(shutdownOps{
			stopPinger:      pinger.Stop,
			stopMode2:       mode2Mgr.Stop,
			stopMode1:       mode1Mgr.Stop,
			stopMeterTicker: func() { close(stopMeter) },
		}))
		cancel()
		return 1
	}
	webServer.SetBindErrorsGetter(mode1Mgr.GetBindErrors)
	webServer.SetAdmissionController(admission)
	// D10b (plan §14.11): expose Mode 2 pending-pool counts in metrics. The
	// manager only populates its pools while its listeners run, so a disabled
	// Mode 2 naturally reports 0/0.
	webServer.SetMode2PendingGetter(func() (server, viewer int) {
		return mode2Mgr.PendingServerCount(), mode2Mgr.PendingViewerCount()
	})

	if err := webServer.Start(); err != nil {
		slog.Error("[PORT COLLISION] Failed to start WebUI server listener", "error", err)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		runShutdown(stopCtx, buildShutdownSteps(shutdownOps{
			stopPinger:      pinger.Stop,
			stopMode2:       mode2Mgr.Stop,
			stopMode1:       mode1Mgr.Stop,
			stopMeterTicker: func() { close(stopMeter) },
		}))
		cancel()
		return 1
	}

	// Setup OS signal handling for clean teardown and SIGHUP config reload
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	slog.Info("μVNC Relay initialized successfully. Waiting for shutdown signal...")

	reloadOps := sighupReloadOps{
		cfg:         cfg,
		configPath:  resolvedConfig,
		reloadMode1: mode1Mgr.Reload,
		pinger:      pinger,
	}
	for {
		sig := <-sigChan
		if sig == syscall.SIGHUP {
			handleSIGHUP(reloadOps)
			continue
		}
		slog.Info("Received shutdown signal", "signal", sig.String())
		break
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	runShutdown(shutdownCtx, buildShutdownSteps(shutdownOps{
		stopWeb:            webServer.Stop,
		stopAcceptingMode1: mode1Mgr.StopAccepting,
		stopAcceptingMode2: mode2Mgr.StopAccepting,
		beginMeterShutdown: meter.BeginShutdown,
		shutdownMeter:      meter.Shutdown,
		stopMode1:          mode1Mgr.Stop,
		stopMode2:          mode2Mgr.Stop,
		stopPinger:         pinger.Stop,
		stopMeterTicker:    func() { close(stopMeter) },
	}))
	slog.Info("Shutting down μVNC Relay gracefully.")
	return 0
}

// sighupReloadOps are the collaborators one SIGHUP reload cycle needs. They
// are injected so the exact reload path can be unit-tested without a running
// daemon (E9).
type sighupReloadOps struct {
	cfg         *config.Config
	configPath  string
	reloadMode1 func([]config.DeviceConfig) error
	pinger      *telemetry.Pinger
}

// handleSIGHUP runs one SIGHUP reload cycle — the exact sequence the signal
// loop performs: config.Load from the resolved path, cfg.ApplyReload, Mode 1
// rebind, and pinger refresh. An unloadable or rejected candidate is logged
// and the loop simply continues; the running state is untouched.
func handleSIGHUP(ops sighupReloadOps) {
	slog.Info("Received SIGHUP, reloading configuration", "path", ops.configPath, "targets_path", ops.cfg.TargetsPath())
	reloaded, err := config.Load(ops.configPath)
	if err != nil {
		slog.Error("Failed to reload configuration on SIGHUP", "error", err)
		return
	}

	warnings, err := ops.cfg.ApplyReload(reloaded)
	for _, warning := range warnings {
		slog.Warn("configuration change requires restart", "detail", warning)
	}
	if err != nil {
		slog.Error("Rejected configuration reload", "error", err)
		return
	}

	if err := ops.reloadMode1(ops.cfg.GetDevices()); err != nil {
		slog.Warn("[PORT COLLISION] One or more Mode 1 listeners failed to bind during reload", "error", err)
	}
	ops.pinger.SetInterval(ops.cfg.Runtime().PingInterval)
	ops.pinger.TriggerSweep()
	slog.Info("Configuration hot-reloaded successfully",
		"devices", len(ops.cfg.GetDevices()),
		"access_control_enabled", ops.cfg.AccessControl.Enabled,
	)
}

// shutdownStep is one ordered teardown action.
type shutdownStep struct {
	name string
	run  func(context.Context) error
}

// shutdownOps are the teardown actions, injected so the ordering can be
// asserted by a unit test without real listeners. Nil fields are skipped.
type shutdownOps struct {
	stopWeb            func(context.Context) error
	stopAcceptingMode1 func()
	stopAcceptingMode2 func()
	beginMeterShutdown func()
	shutdownMeter      func(context.Context) ([]string, error)
	stopMode1          func(context.Context) error
	stopMode2          func(context.Context) error
	stopPinger         func()
	stopMeterTicker    func()
}

// buildShutdownSteps fixes the teardown order: WebUI first, then stop
// admitting sessions, drain active streams, stop the listener/handler groups,
// and finally stop background workers and the meter ticker.
func buildShutdownSteps(ops shutdownOps) []shutdownStep {
	return []shutdownStep{
		{name: "webui", run: ops.stopWeb},
		{name: "mode1-stop-accepting", run: func(context.Context) error {
			if ops.stopAcceptingMode1 != nil {
				ops.stopAcceptingMode1()
			}
			return nil
		}},
		{name: "mode2-stop-accepting", run: func(context.Context) error {
			if ops.stopAcceptingMode2 != nil {
				ops.stopAcceptingMode2()
			}
			return nil
		}},
		{name: "meter-begin-shutdown", run: func(context.Context) error {
			if ops.beginMeterShutdown != nil {
				ops.beginMeterShutdown()
			}
			return nil
		}},
		{name: "meter-sessions", run: func(ctx context.Context) error {
			if ops.shutdownMeter == nil {
				return nil
			}
			remaining, err := ops.shutdownMeter(ctx)
			if err != nil {
				return fmt.Errorf("%d session(s) remaining: %w", len(remaining), err)
			}
			slog.Info("All active sessions closed")
			return nil
		}},
		{name: "mode1-stop", run: ops.stopMode1},
		{name: "mode2-stop", run: ops.stopMode2},
		{name: "pinger-stop", run: func(context.Context) error {
			if ops.stopPinger != nil {
				ops.stopPinger()
			}
			return nil
		}},
		{name: "meter-ticker", run: func(context.Context) error {
			if ops.stopMeterTicker != nil {
				ops.stopMeterTicker()
			}
			return nil
		}},
	}
}

// runShutdown executes every step in order. A failing step is logged and does
// not skip the remaining teardown.
func runShutdown(ctx context.Context, steps []shutdownStep) {
	for _, step := range steps {
		if step.run == nil {
			continue
		}
		if err := step.run(ctx); err != nil {
			slog.Warn("shutdown step failed", "step", step.name, "err", err)
		}
	}
}

func printBanner() {
	banner := `
 ╔══════════════════════════════════════════════════════════════════╗
 ║  __  ____      ____  _   _  ____   ____     _                    ║
 ║ |  \/  \ \    / /  \| \ | |/ ___| |  _ \___| | __ _ _   _        ║
 ║ | |\/| |\ \  / /| |) |  \| | |     | |_) / _ \ |/ _` + "`" + ` | | | |       ║
 ║ | |  | | \ \/ / |  _ <| |\  | |___  |  _ <  __/ | (_| | |_| |       ║
 ║ |_|  |_|  \__/  |_| \_\_| \_|\____| |_| \_\___|_|\__,_|\__, |       ║
 ║                                                        |___/     ║
 ║ μVNC Relay %-12s - Ultra-Lightweight VNC Proxy & Gateway ║
 ╚══════════════════════════════════════════════════════════════════╝
`
	fmt.Printf(banner, "v"+Version)
}

func resolveConfigPath(customPath string) string {
	if customPath != "" {
		return customPath
	}

	// Priority list of standard locations
	candidates := []string{
		"/etc/microvnc-relay/config.yaml",
		"./config.yaml",
		"./config.example.yaml",
	}

	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}

	return "./config.example.yaml"
}

// checkWebUIExposure logs the B4 exposure warnings via slog and returns the
// refusal error when the configuration must not start (nil otherwise). The
// policy itself lives in config.EvaluateWebUIExposure so it stays testable
// without a running daemon.
func checkWebUIExposure(cfg *config.Config) error {
	warnings, refusal := cfg.EvaluateWebUIExposure()
	for _, warning := range warnings {
		slog.Warn(warning)
	}
	return refusal
}

func logConfigurationSummary(cfg *config.Config) {
	slog.Info("Subsystem Feature Flags",
		"webui", cfg.Features.WebUIEnabled,
		"topology_map", cfg.Features.TopologyMapEnabled,
		"novnc", cfg.Features.NoVNCEnabled,
		"mode1_proxy", cfg.Features.Mode1Enabled,
		"mode2_reverse", cfg.Features.Mode2Enabled,
		"latency_probes", cfg.Features.LatencyProbesEnabled,
		"bandwidth_meter", cfg.Features.BandwidthMeteringEnabled,
		"dev_debug_bridge", IsDevBuild,
	)

	slog.Info("Network Configuration",
		"web_bind", cfg.Server.WebBind,
		"vnc_bind", cfg.Server.VNCBind,
		"mode2_reverse_port", cfg.Server.Mode2ReversePort,
		"mode2_viewer_port", cfg.Server.Mode2ViewerPort,
		"registered_devices", len(cfg.Devices),
	)

	slog.Info("Storage & Limits",
		"disk_logging", cfg.Logging.DiskLogging,
		"in_memory_log_lines", cfg.Logging.InMemoryBufferLines,
		"access_control_enabled", cfg.AccessControl.Enabled,
		"tcp_keepalive_sec", cfg.ConnectionLimits.TCPKeepAliveSec,
		"dial_timeout_sec", cfg.ConnectionLimits.DialTimeoutSec,
	)
}

// handleCLIReload sends SIGHUP to a running daemon and returns the exit
// code: 0 on success, 1 when no daemon is found or the signal cannot be
// sent. Extracted from os.Exit calls so run() can be unit-tested (E9).
func handleCLIReload(configPath, pidFile string) int {
	pid, path, err := findRunningPID(configPath, pidFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: μVNC Relay daemon is not running (%v)\n", err)
		return 1
	}

	if err := sendReloadSignal(pid); err != nil {
		fmt.Fprintf(os.Stderr, "Error: failed to send reload signal to PID %d: %v\n", pid, err)
		return 1
	}

	fmt.Printf("✓ Reload signal (SIGHUP) sent to μVNC Relay (PID %d, %s). Reload is asynchronous: check the daemon log for the result.\n", pid, path)
	return 0
}

// pidFileCandidates returns PID locations in priority order. An explicit
// -pid-file is the only candidate when set, so the daemon and --reload always
// agree on one path. When running as root, /tmp is deliberately excluded: a
// world-writable directory must not decide which process gets a signal.
func pidFileCandidates(configPath, explicit string) []string {
	if explicit != "" {
		return []string{explicit}
	}
	candidates := []string{
		"/run/microvnc-relay/microvnc-relay.pid",
		"/run/microvnc-relay.pid",
		"/var/run/microvnc-relay.pid",
	}
	if configPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(configPath), "microvnc-relay.pid"))
	}
	if dir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "microvnc-relay.pid"))
	}
	if !isRoot() {
		candidates = append(candidates, filepath.Join(os.TempDir(), "microvnc-relay.pid"))
	}
	return candidates
}

// findRunningPID locates a live μVNC Relay PID. Symlinked or stale PID files
// are skipped; /proc/<pid>/comm is checked before the PID is trusted.
func findRunningPID(configPath, explicit string) (int, string, error) {
	candidates := pidFileCandidates(configPath, explicit)

	var stale []string
	for _, p := range candidates {
		f, err := openPIDFileForRead(p)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, 64))
		_ = f.Close()
		if readErr != nil {
			stale = append(stale, fmt.Sprintf("%s (unreadable: %v)", p, readErr))
			continue
		}

		var pid int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err != nil || pid <= 0 {
			stale = append(stale, fmt.Sprintf("%s (invalid content)", p))
			continue
		}
		if !isProcessAlive(pid) {
			stale = append(stale, fmt.Sprintf("%s (pid %d not running)", p, pid))
			continue
		}
		if err := verifyProcessName(pid); err != nil {
			stale = append(stale, fmt.Sprintf("%s (%v)", p, err))
			continue
		}
		return pid, p, nil
	}

	if len(stale) > 0 {
		return 0, "", fmt.Errorf("no live μVNC Relay process; stale: %s", strings.Join(stale, "; "))
	}
	return 0, "", errors.New("PID file not found")
}

// writePIDFile creates the first usable PID file with O_NOFOLLOW and 0600.
func writePIDFile(configPath, explicit string) string {
	pidStr := fmt.Sprintf("%d\n", os.Getpid())
	for _, p := range pidFileCandidates(configPath, explicit) {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			continue
		}
		f, err := createPIDFile(p)
		if err != nil {
			continue
		}
		_, writeErr := f.WriteString(pidStr)
		closeErr := f.Close()
		if writeErr == nil && closeErr == nil {
			return p
		}
		_ = os.Remove(p)
	}
	return ""
}
