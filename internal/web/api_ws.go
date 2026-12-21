package web

import (
	"log/slog"
	"net/http"
)

func (a *APIHandler) handleTelemetryWS(w http.ResponseWriter, r *http.Request) {
	if a.wsHub == nil {
		writeError(w, http.StatusServiceUnavailable, "WebSocket hub disabled")
		return
	}

	if err := a.wsHub.HandleUpgrade(w, r); err != nil {
		slog.Warn("WebSocket upgrade failed", "err", err)
	}
}
