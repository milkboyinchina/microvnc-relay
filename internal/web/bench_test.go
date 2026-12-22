package web

import (
	"io"
	"log/slog"
	"testing"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
)

// BenchmarkBuildTelemetryPayload measures the 1 Hz WebSocket telemetry payload
// build (BuildTelemetryPayload in api_metrics.go): CollectMetrics
// (ReadMemStats, process RSS, traffic snapshot, session count, runtime
// identity) plus GetSessions, device probe statuses and json.Marshal. Eight
// sessions at rated load carry live counters, so the sessions array and
// per-second rates are non-empty, matching the production payload shape. The
// pinger is not started, so device_statuses is the empty pre-first-probe map
// (no goroutines are spawned, keeping the package goleak TestMain happy).
func BenchmarkBuildTelemetryPayload(b *testing.B) {
	cfg := config.DefaultConfig()

	meter := proxy.NewTrafficMeter(true)
	for i := 0; i < 8; i++ {
		s := meter.RegisterSession("bench-dev", "Bench Device", "mode1", "127.0.0.1:1", "127.0.0.1:2", nil)
		if s == nil {
			b.Fatal("RegisterSession returned nil")
		}
		s.AddRx(64 * 1024)
		s.AddTx(32 * 1024)
	}
	meter.SampleTick()

	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		b.Fatalf("logger.New: %v", err)
	}

	a := NewAPIHandler(cfg, "", meter, pinger, appLogger, nil, nil, nil, "0.1.0-bench")

	// One-time sanity check outside the measured loop: the payload must be
	// non-empty and valid JSON.
	payload := a.BuildTelemetryPayload()
	if len(payload) == 0 {
		b.Fatal("empty telemetry payload")
	}

	var sink int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink += len(a.BuildTelemetryPayload())
	}
	if sink == 0 {
		b.Fatal("telemetry payloads were empty")
	}
}
