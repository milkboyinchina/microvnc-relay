package web

import (
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
)

// handleSessions implements GET /api/v1/sessions.
func (a *APIHandler) handleSessions(w http.ResponseWriter, _ *http.Request) {
	var sessions []proxy.SessionSnapshot
	if a.meter != nil {
		sessions = a.meter.GetSessions()
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

// handleSessionDisconnect implements DELETE /api/v1/sessions/{id}.
func (a *APIHandler) handleSessionDisconnect(w http.ResponseWriter, r *http.Request) {
	a.disconnectSession(w, r, r.PathValue("id"))
}

// handleSessionRouteFallback preserves the pre-pattern answers for shapes the
// {id} pattern cannot match: "/api/v1/sessions/" (missing ID) and extra
// segments (never a real session ID). Extra-segment DELETE requests go through
// disconnectSession so the session_disconnect audit record is kept (R-C03);
// the response stays 404 because no such session exists.
func (a *APIHandler) handleSessionRouteFallback(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/sessions/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing session ID")
		return
	}
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, http.MethodDelete)
		return
	}
	a.disconnectSession(w, r, id)
}

func (a *APIHandler) disconnectSession(w http.ResponseWriter, r *http.Request, id string) {
	if a.meter == nil || !a.meter.DisconnectSession(id) {
		a.recordAudit(r, "session_disconnect", id, "not_found")
		writeError(w, http.StatusNotFound, "Session not found or already closed")
		return
	}

	a.recordAudit(r, "session_disconnect", id, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleMetrics implements GET /api/v1/metrics.
func (a *APIHandler) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	metrics := a.CollectMetrics()
	writeJSON(w, http.StatusOK, metrics)
}

// metricsHistorySlotSeconds is the width of one 24 h history bucket: the meter
// flushes one BandwidthBucket per 60 SampleTick calls at 1 Hz
// (internal/proxy/meter.go SampleTick).
const metricsHistorySlotSeconds = 60

// handleMetricsHistory implements GET /api/v1/metrics/history (plan D2b,
// §14.11): the 24 h bandwidth ring — at most 1,440 one-minute buckets, oldest
// first — served on demand from the meter's existing ring via Snapshot(true).
// The history is deliberately NOT part of the 1 Hz WebSocket payload
// (BuildTelemetryPayload); the UI fetches this endpoint instead.
func (a *APIHandler) handleMetricsHistory(w http.ResponseWriter, _ *http.Request) {
	buckets := []proxy.BandwidthBucket{}
	if a.meter != nil {
		if history := a.meter.Snapshot(true).History24h; history != nil {
			buckets = history
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"slot_seconds": metricsHistorySlotSeconds,
		"slots":        proxy.HistorySlots24h,
		"buckets":      buckets,
	})
}

// handleLogs implements GET /api/v1/logs.
func (a *APIHandler) handleLogs(w http.ResponseWriter, _ *http.Request) {
	var entries []logger.LogEntry
	if a.appLogger != nil {
		entries = a.appLogger.Entries()
	}
	writeJSON(w, http.StatusOK, entries)
}

// resetScopes are the accepted values of the ?scope= query parameter of
// POST /api/v1/system/reset-counters (plan D5b, §14.11). "all" preserves the
// pre-D5b behavior (traffic meter + log ring) for compatibility; the frontend
// sends "traffic" for "Reset Meters" and "logs" for "Clear Logs".
const (
	resetScopeAll     = "all"
	resetScopeTraffic = "traffic"
	resetScopeLogs    = "logs"
)

// handleResetCounters implements POST /api/v1/system/reset-counters with an
// optional ?scope=all|traffic|logs selector (plan D5b, §14.11):
//
//   - all (default): reset the cumulative traffic meter and the in-memory log
//     ring — the pre-D5b behavior, kept for compatibility.
//   - traffic: reset only the meter (TrafficMeter.ResetCounters).
//   - logs: reset only the logger ring (Logger.Reset).
//
// The response echoes the applied scope and the audit entry records it. An
// unknown scope is rejected with a JSON 400 and resets nothing.
func (a *APIHandler) handleResetCounters(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = resetScopeAll
	}

	switch scope {
	case resetScopeAll, resetScopeTraffic, resetScopeLogs:
	default:
		writeError(w, http.StatusBadRequest, "Invalid scope: use all, traffic, or logs")
		return
	}

	if scope == resetScopeAll || scope == resetScopeTraffic {
		if a.meter != nil {
			a.meter.ResetCounters()
		}
	}
	if scope == resetScopeAll || scope == resetScopeLogs {
		if a.appLogger != nil {
			a.appLogger.Reset()
		}
	}

	a.recordAudit(r, "reset_counters", scope, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scope": scope})
}

// CollectMetrics gathers process RSS, Go runtime memory, uptime, traffic
// totals, build/runtime identity (D1b), and Mode 2 pending-pool counts (D10b).
func (a *APIHandler) CollectMetrics() map[string]any {
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	rssBytes := readProcessRSSBytes()
	if rssBytes == 0 {
		rssBytes = memStats.Sys
	}

	var traffic proxy.TrafficSnapshot
	if a.meter != nil {
		traffic = a.meter.Snapshot(false)
	}

	var activeSessionsCount int
	if a.meter != nil {
		activeSessionsCount = len(a.meter.GetSessions())
	}

	metrics := map[string]any{
		"uptime_seconds":        int64(time.Since(a.startTime).Seconds()),
		"memory_rss_bytes":      rssBytes,
		"memory_rss_mb":         float64(rssBytes) / (1024 * 1024),
		"heap_alloc_mb":         float64(memStats.Alloc) / (1024 * 1024),
		"goroutines":            runtime.NumGoroutine(),
		"total_rx_bytes_sec":    traffic.TotalRxBytesSec,
		"total_tx_bytes_sec":    traffic.TotalTxBytesSec,
		"total_cumulative_rx":   traffic.TotalCumulativeRx,
		"total_cumulative_tx":   traffic.TotalCumulativeTx,
		"active_sessions_count": activeSessionsCount,
		// D1b (plan §14.11) + amendment: build/runtime identity so the UI never
		// hardcodes version or architecture labels. "version" prefers the
		// ldflags-injected APIHandler.version (the same value
		// /api/v1/auth/status returns) and only falls back to build-info
		// detection when it is empty.
		"version":    a.versionLabel(),
		"go_version": runtime.Version(),
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
	}

	// D10b (plan §14.11): Mode 2 pending-pool counts. Without a wired manager
	// (Mode 2 disabled or tests) the pool reports 0/0.
	mode2Pending := map[string]any{"server": 0, "viewer": 0}
	if a.mode2PendingGetter != nil {
		servers, viewers := a.mode2PendingGetter()
		mode2Pending["server"] = servers
		mode2Pending["viewer"] = viewers
	}
	metrics["mode2_pending"] = mode2Pending
	// D10b: total memory obtained from the OS for the Go runtime.
	metrics["heap_sys_mb"] = float64(memStats.Sys) / (1024 * 1024)

	if a.wsHub != nil {
		ws := a.wsHub.Stats()
		metrics["ws_clients"] = ws.Clients
		metrics["ws_max_clients"] = ws.MaxClients
		metrics["ws_evictions"] = ws.Evicted
		metrics["ws_origin_rejections"] = ws.OriginRejected
		metrics["ws_version_rejections"] = ws.VersionRejected
		metrics["ws_oversized_dropped"] = ws.OversizedDropped
		metrics["ws_ip_rejections"] = ws.IPRejected
	}
	if a.limiter != nil {
		metrics["login_limiter"] = a.limiter.Snapshot()
	}
	if a.connStatsGetter != nil {
		metrics["http_connections"] = a.connStatsGetter()
	}
	if a.audit != nil {
		metrics["audit_entries"] = a.audit.Len()
	}
	if a.admission != nil {
		metrics["admission"] = a.admission.Snapshot()
	}

	spliceDirections, spliceFallbacks := proxy.SpliceStats()
	metrics["splice_directions_total"] = spliceDirections
	metrics["splice_fallbacks_total"] = spliceFallbacks

	return metrics
}

// BuildTelemetryPayload creates the 1Hz JSON snapshot pushed to connected WebUI clients.
func (a *APIHandler) BuildTelemetryPayload() []byte {
	metrics := a.CollectMetrics()
	var sessions []proxy.SessionSnapshot
	if a.meter != nil {
		sessions = a.meter.GetSessions()
	}
	var statuses map[string]telemetry.DeviceProbeStatus
	if a.pinger != nil {
		statuses = a.pinger.GetAllStatuses()
	}

	payload := map[string]any{
		"metrics":         metrics,
		"sessions":        sessions,
		"device_statuses": statuses,
		"bind_errors":     a.getBindErrors(),
	}

	data, _ := json.Marshal(payload)
	return data
}

// versionLabel returns the version string for the metrics payload. Per the D1b
// amendment (plan §14.11), it prefers the ldflags-injected APIHandler.version
// (api.go — the same value /api/v1/auth/status returns) so a release binary
// reports its real version even under a plain `go build`; the build-info
// detection is only the fallback for an empty ldflags value.
func (a *APIHandler) versionLabel() string {
	if a.version != "" {
		return a.version
	}
	return buildVersion()
}

// buildVersion returns the version recorded in the binary's build info. It is
// the fallback for versionLabel when no ldflags version was injected.
// Module builds via `go install pkg@version` carry a real version; a plain
// `go build` reports "(devel)" and source checkouts report nothing, both of
// which surface as "dev" (plan D1b contract, §14.11).
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

func readProcessRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) >= 2 {
		residentPages, err := strconv.ParseUint(fields[1], 10, 64)
		if err == nil {
			pageSize := os.Getpagesize()
			if pageSize <= 0 {
				return 0
			}
			pages := uint64(pageSize) // #nosec G115 -- validated positive OS page size
			if residentPages > ^uint64(0)/pages {
				return 0
			}
			return residentPages * pages
		}
	}
	return 0
}
