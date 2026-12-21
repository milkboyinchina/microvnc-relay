package web

import (
	"encoding/json"
	"net/http"
	"os"
	"runtime"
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

// handleLogs implements GET /api/v1/logs.
func (a *APIHandler) handleLogs(w http.ResponseWriter, _ *http.Request) {
	var entries []logger.LogEntry
	if a.appLogger != nil {
		entries = a.appLogger.Entries()
	}
	writeJSON(w, http.StatusOK, entries)
}

// handleResetCounters implements POST /api/v1/system/reset-counters.
func (a *APIHandler) handleResetCounters(w http.ResponseWriter, r *http.Request) {
	if a.meter != nil {
		a.meter.ResetCounters()
	}
	if a.appLogger != nil {
		a.appLogger.Reset()
	}

	a.recordAudit(r, "reset_counters", "traffic+logs", "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// CollectMetrics gathers process RSS, Go runtime memory, uptime, and traffic totals.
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
	}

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
func readProcessRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) >= 2 {
		residentPages, err := strconv.ParseUint(fields[1], 10, 64)
		if err == nil {
			return residentPages * uint64(os.Getpagesize())
		}
	}
	return 0
}
