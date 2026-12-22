package web

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
)

// TestApplyReloadUnderMode1AndHTTPLoad is the -race guard for R-02 (A1): a
// SIGHUP-style ApplyReload must be safe while Mode 1 carries traffic and new
// HTTP connections are accepted. Both hot paths snapshot cfg.Runtime(), and
// ApplyReload swaps those values under the config write lock.
func TestApplyReloadUnderMode1AndHTTPLoad(t *testing.T) {
	// Minimal VNC target: greet and echo, like a server's early handshake.
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	defer target.Close()
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("RFB 003.008\n"))
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	targetPort := target.Addr().(*net.TCPAddr).Port

	virtualLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve virtual port: %v", err)
	}
	virtualPort := virtualLn.Addr().(*net.TCPAddr).Port
	_ = virtualLn.Close()

	dev := config.DeviceConfig{
		ID:          "reload-dev",
		Name:        "Reload Dev",
		Host:        "127.0.0.1",
		Port:        targetPort,
		VirtualPort: virtualPort,
		Enabled:     true,
	}

	cfg := config.DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:0"
	cfg.Server.VNCBind = "127.0.0.1"
	cfg.Features.Mode1Enabled = true
	cfg.Features.WebUIEnabled = true
	cfg.Features.LatencyProbesEnabled = false
	cfg.Security.AuthEnabled = false
	cfg.Devices = []config.DeviceConfig{dev}

	meter := proxy.NewTrafficMeter(true)
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	mode1 := proxy.NewMode1Manager(cfg, meter, discard)
	if err := mode1.Start(); err != nil {
		t.Fatalf("mode1.Start: %v", err)
	}
	defer mode1.Stop(context.Background())

	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, discard, nil, nil)

	server, err := NewServer(cfg, "", meter, pinger, appLogger, mode1.Reload, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())

	mode1Addr := mode1.ListenerAddr(dev.ID)
	if mode1Addr == "" {
		t.Fatal("Mode 1 listener did not start")
	}
	webAddr := server.Addr()

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Mode 1 traffic: connect, read the greeting, exchange a round trip.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn, err := net.DialTimeout("tcp", mode1Addr, time.Second)
			if err != nil {
				continue
			}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			greeting := make([]byte, 12)
			if _, err := io.ReadFull(conn, greeting); err == nil {
				_, _ = conn.Write([]byte("PING"))
				_, _ = io.ReadFull(conn, make([]byte, 4))
			}
			_ = conn.Close()
		}
	}()

	// New HTTP connections: keep-alive off so ConnState fires per request.
	wg.Add(1)
	go func() {
		defer wg.Done()
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := client.Get("http://" + webAddr + "/api/v1/auth/status")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}
	}()

	// Meter sampling races the reset-sized session counters with live streams.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				meter.SampleTick()
			}
		}
	}()

	// Reload loop: alternate hot-reloadable values, then reconcile Mode 1 the
	// way the SIGHUP handler does.
	for i := 0; i < 30; i++ {
		next := config.DefaultConfig()
		next.Devices = cfg.GetDevices()

		limits := cfg.Runtime().Limits
		limits.TCPKeepAliveSec = 5 + i%10
		limits.MaxTotalSessions = 10 + i
		next.ConnectionLimits = limits
		next.Telemetry.TargetPingIntervalSec = 1 + i%5

		if _, err := cfg.ApplyReload(next); err != nil {
			t.Fatalf("ApplyReload %d: %v", i, err)
		}
		if err := mode1.Reload(cfg.GetDevices()); err != nil {
			t.Fatalf("mode1.Reload %d: %v", i, err)
		}
		time.Sleep(time.Millisecond)
	}

	close(stop)
	wg.Wait()
}

// TestSIGHUPReloadUnderTraffic is the E6 -race guard: the complete SIGHUP
// path — config.Load from a file on disk followed by cfg.ApplyReload — must
// be safe while Mode 1 carries traffic and the HTTP API is read
// concurrently. Two invariants are asserted:
//
//  1. No torn reads: every Runtime() snapshot observed by a concurrent
//     reader must be exactly one generation. ApplyReload swaps all hot
//     fields under the write lock, so a snapshot mixing fields from two
//     different reloads can only mean a torn read.
//  2. Atomic visibility: the moment ApplyReload returns, cfg.Runtime() must
//     reflect the new generation exactly.
//
// Non-vacuity (R-E08): the torn-read detector counts every Runtime() sample
// and the Mode 1 traffic goroutine counts successful round trips; both must
// be > 0 (asserted before close(stop)), so a broken reload path cannot pass
// by having the detectors never fire.
//
// If the reload path raced (e.g. ApplyReload mutated fields without the
// lock, or a reader bypassed Runtime()), the -race detector would flag the
// concurrent access and the generation check would observe torn tuples.
func TestSIGHUPReloadUnderTraffic(t *testing.T) {
	// Minimal VNC target: greet and echo, like a server's early handshake.
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	defer target.Close()
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("RFB 003.008\n"))
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	targetPort := target.Addr().(*net.TCPAddr).Port

	virtualLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve virtual port: %v", err)
	}
	virtualPort := virtualLn.Addr().(*net.TCPAddr).Port
	_ = virtualLn.Close()

	// Generation values: each reload swaps all three hot fields together, so
	// a torn read (fields from two different generations) is detectable.
	const generations = 30
	gen := func(i int) (keepAlive, maxSessions, pingSec int) {
		return 5 + i, 100 + i, 10 + 5*i
	}
	known := make(map[[3]int]bool, generations+1)
	for i := 0; i <= generations; i++ {
		ka, ms, ping := gen(i)
		known[[3]int{ka, ms, ping}] = true
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeConfig := func(i int) {
		ka, ms, ping := gen(i)
		yaml := fmt.Sprintf(`server:
  web_bind: "127.0.0.1:0"
  vnc_bind: "127.0.0.1"
features:
  webui_enabled: true
  mode1_enabled: true
  mode2_enabled: false
  latency_probes_enabled: false
  bandwidth_metering_enabled: true
security:
  auth_enabled: false
connection_limits:
  tcp_keepalive_sec: %d
  max_total_sessions: %d
telemetry:
  target_ping_interval_sec: %d
devices:
  - id: "reload-dev"
    name: "Reload Dev"
    host: "127.0.0.1"
    port: %d
    virtual_port: %d
    enabled: true
`, ka, ms, ping, targetPort, virtualPort)
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatalf("write config gen %d: %v", i, err)
		}
	}
	writeConfig(0)

	// The exact SIGHUP path: Load from disk, then ApplyReload.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("initial config.Load: %v", err)
	}

	meter := proxy.NewTrafficMeter(true)
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	mode1 := proxy.NewMode1Manager(cfg, meter, discard)
	if err := mode1.Start(); err != nil {
		t.Fatalf("mode1.Start: %v", err)
	}
	defer mode1.Stop(context.Background())

	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, discard, nil, nil)

	server, err := NewServer(cfg, "", meter, pinger, appLogger, mode1.Reload, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())

	mode1Addr := mode1.ListenerAddr("reload-dev")
	if mode1Addr == "" {
		t.Fatal("Mode 1 listener did not start")
	}
	webAddr := server.Addr()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	// torn/apiServed are the invariant counters; observed/roundTrips are the
	// non-vacuity guards (R-E08): if the detectors never fired, a broken
	// reload path could pass silently.
	var torn, apiServed, observed, roundTrips atomic.Int64

	// Torn-read detector: every Runtime() snapshot must be exactly one
	// generation. A snapshot mixing generations means a torn read.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			rt := cfg.Runtime()
			observed.Add(1)
			key := [3]int{rt.Limits.TCPKeepAliveSec, rt.Limits.MaxTotalSessions, int(rt.PingInterval.Seconds())}
			if !known[key] {
				torn.Add(1)
			}
		}
	}()

	// Mode 1 traffic: connect, read the greeting, exchange a round trip.
	// A successful round trip (greeting + "PING" echo) is counted so the
	// pre-stop assertion can prove the data plane was actually exercised.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn, err := net.DialTimeout("tcp", mode1Addr, time.Second)
			if err != nil {
				continue
			}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			greeting := make([]byte, 12)
			if _, err := io.ReadFull(conn, greeting); err == nil {
				_, _ = conn.Write([]byte("PING"))
				echo := make([]byte, 4)
				if _, err := io.ReadFull(conn, echo); err == nil && string(echo) == "PING" {
					roundTrips.Add(1)
				}
			}
			_ = conn.Close()
		}
	}()

	// HTTP API reads: GET /api/v1/devices exercises GetDevices (read lock)
	// against ApplyReload's device-slice swap.
	wg.Add(1)
	go func() {
		defer wg.Done()
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := client.Get("http://" + webAddr + "/api/v1/devices")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					apiServed.Add(1)
				}
			}
		}
	}()

	// Meter sampling races the reset-sized session counters with live streams.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				meter.SampleTick()
			}
		}
	}()

	// Reload loop: the full SIGHUP path — write the next generation to disk,
	// config.Load, cfg.ApplyReload, Mode 1 reconcile — then assert the new
	// values are atomically visible. The pinger-refresh leg of the real
	// handleSIGHUP (SetInterval + TriggerSweep) is covered by
	// TestHandleSIGHUPAppliesReload in cmd/microvnc-relay; this test covers
	// the config/reload legs under -race.
	for i := 1; i <= generations; i++ {
		writeConfig(i)
		next, err := config.Load(cfgPath)
		if err != nil {
			t.Fatalf("config.Load gen %d: %v", i, err)
		}
		if _, err := cfg.ApplyReload(next); err != nil {
			t.Fatalf("ApplyReload gen %d: %v", i, err)
		}
		if err := mode1.Reload(cfg.GetDevices()); err != nil {
			t.Fatalf("mode1.Reload gen %d: %v", i, err)
		}

		ka, ms, ping := gen(i)
		rt := cfg.Runtime()
		if rt.Limits.TCPKeepAliveSec != ka ||
			rt.Limits.MaxTotalSessions != ms ||
			rt.PingInterval != time.Duration(ping)*time.Second {
			t.Fatalf("gen %d not atomically visible: keepalive=%d sessions=%d ping=%v (want %d/%d/%ds)",
				i, rt.Limits.TCPKeepAliveSec, rt.Limits.MaxTotalSessions, rt.PingInterval, ka, ms, ping)
		}
		time.Sleep(time.Millisecond)
	}

	// Non-vacuity guards (R-E08): asserted while the reloads are still
	// running (before close(stop)), so a detector that never fired — or a
	// data plane that never served — fails the test instead of passing it.
	if n := observed.Load(); n == 0 {
		t.Fatal("torn-read detector observed no Runtime() snapshots during 30 reloads; the test was vacuous")
	}
	if n := roundTrips.Load(); n == 0 {
		t.Fatal("Mode 1 served no successful round trip during 30 reloads; the test was vacuous")
	}

	close(stop)
	wg.Wait()

	if n := torn.Load(); n != 0 {
		t.Fatalf("%d torn Runtime() observations: fields from different generations were visible together", n)
	}
	if n := apiServed.Load(); n == 0 {
		t.Fatal("the HTTP API served no successful request during 30 reloads")
	}

	// The server must still be healthy after all reloads.
	resp, err := http.Get("http://" + webAddr + "/api/v1/devices")
	if err != nil {
		t.Fatalf("final API request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("final API status = %d; want 200 (body %s)", resp.StatusCode, body)
	}

	// Mode 1 must still proxy after all reloads. Listeners are unchanged
	// across generations, so this succeeds immediately; the retry only
	// absorbs scheduling jitter.
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", mode1Addr, time.Second)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			greeting := make([]byte, 12)
			if _, err := io.ReadFull(conn, greeting); err == nil && string(greeting) == "RFB 003.008\n" {
				_, _ = conn.Write([]byte("PING"))
				echo := make([]byte, 4)
				if _, err := io.ReadFull(conn, echo); err == nil && string(echo) == "PING" {
					_ = conn.Close()
					break
				}
			}
			_ = conn.Close()
		}
		if time.Now().After(deadline) {
			t.Fatal("Mode 1 proxy did not serve a session after 30 reloads")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
