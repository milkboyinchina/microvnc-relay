package web

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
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
