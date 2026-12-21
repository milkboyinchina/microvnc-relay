package web

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
)

// APIHandler coordinates REST and WebSocket endpoints for WebUI management.
type APIHandler struct {
	cfg              *config.Config
	configPath       string
	meter            *proxy.TrafficMeter
	pinger           *telemetry.Pinger
	appLogger        *logger.Logger
	auth             *AuthManager
	wsHub            *WSHub
	startTime        time.Time
	mode1Reloader    func([]config.DeviceConfig) error
	bindErrorsGetter func() map[string]string
	admission        *proxy.AdmissionController
	version          string
	limiter          *LoginRateLimiter
	audit            *auditRing
	connStatsGetter  func() ConnStats
	// mode2PendingGetter reports the Mode 2 pending-pool counts (reverse
	// servers and viewers waiting) for metrics; nil means Mode 2 is disabled
	// or unwired, and metrics then report 0/0 (plan D10b).
	mode2PendingGetter func() (server, viewer int)

	// deviceMu serializes whole device transactions (snapshot through
	// activation and rollback) so two concurrent admin mutations cannot
	// clobber each other between persist and rollback (F33/F55).
	deviceMu sync.Mutex
}

// SetAdmissionController attaches the shared session admission controller.
func (a *APIHandler) SetAdmissionController(admission *proxy.AdmissionController) {
	a.admission = admission
}

// SetConnStatsGetter attaches the HTTP connection-limiter snapshot used by metrics.
func (a *APIHandler) SetConnStatsGetter(fn func() ConnStats) {
	a.connStatsGetter = fn
}

// SetMode2PendingGetter attaches the Mode 2 pending-pool snapshot used by
// metrics (plan D10b). When unset, metrics report 0/0 (Mode 2 disabled).
func (a *APIHandler) SetMode2PendingGetter(fn func() (server, viewer int)) {
	a.mode2PendingGetter = fn
}

// NewAPIHandler initializes the API router and telemetry hub.
func NewAPIHandler(
	cfg *config.Config,
	configPath string,
	meter *proxy.TrafficMeter,
	pinger *telemetry.Pinger,
	appLogger *logger.Logger,
	auth *AuthManager,
	wsHub *WSHub,
	mode1Reloader func([]config.DeviceConfig) error,
	version string,
) *APIHandler {
	return &APIHandler{
		cfg:           cfg,
		configPath:    configPath,
		meter:         meter,
		pinger:        pinger,
		appLogger:     appLogger,
		auth:          auth,
		wsHub:         wsHub,
		startTime:     time.Now(),
		mode1Reloader: mode1Reloader,
		version:       version,
		limiter:       NewLoginRateLimiter(),
		audit:         newAuditRing(),
	}
}

// routeHandler pairs one HTTP method with the handler that serves it.
type routeHandler struct {
	method  string
	handler http.Handler
}

// registerRoute registers one handler per HTTP method for path and installs a
// method-less fallback for the same path. Go 1.22+ ServeMux prefers the method
// pattern when it matches, so the fallback only sees unsupported methods and
// answers them with the unified JSON 405 envelope plus an Allow header listing
// every supported method (finding F56).
//
// wrapFallback, when non-nil, wraps the fallback with the same middleware as
// the method handlers. Protected routes pass RequireAuth so an unauthenticated
// wrong-method request gets 401 (matching the subtree fallbacks) instead of
// leaking the 405/Allow shape; public routes pass nil. After authentication the
// answer is still the JSON 405 with Allow (R-C01).
func registerRoute(mux *http.ServeMux, path string, wrapFallback func(http.Handler) http.Handler, routes ...routeHandler) {
	allow := make([]string, 0, len(routes))
	for _, rt := range routes {
		mux.Handle(rt.method+" "+path, rt.handler)
		allow = append(allow, rt.method)
	}
	allowHeader := strings.Join(allow, ", ")
	var fallback http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", allowHeader)
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	})
	if wrapFallback != nil {
		fallback = wrapFallback(fallback)
	}
	mux.Handle(path, fallback)
}

// RegisterRoutes registers all REST and WebSocket endpoints onto mux using
// Go 1.22+ method/path patterns. Every route keeps its previous path and
// response contract; unsupported methods get a JSON 405 with Allow.
func (a *APIHandler) RegisterRoutes(mux *http.ServeMux) {
	// Protected management endpoints are wrapped by RequireAuth. wrapFallback
	// applies the same gate to the method-less 405 fallback, so an
	// unauthenticated wrong-method request is rejected with 401 before the
	// route shape is revealed (R-C01). Public auth routes pass nil.
	wrap := func(h http.HandlerFunc) http.Handler {
		return a.auth.RequireAuth(h)
	}
	wrapFallback := func(h http.Handler) http.Handler {
		return a.auth.RequireAuth(h)
	}

	// Public auth endpoints.
	registerRoute(mux, "/api/v1/auth/status", nil,
		routeHandler{http.MethodGet, http.HandlerFunc(a.handleAuthStatus)})
	registerRoute(mux, "/api/v1/auth/setup", nil,
		routeHandler{http.MethodPost, http.HandlerFunc(a.handleAuthSetup)})
	registerRoute(mux, "/api/v1/login", nil,
		routeHandler{http.MethodPost, http.HandlerFunc(a.handleLogin)})
	registerRoute(mux, "/api/v1/logout", nil,
		routeHandler{http.MethodPost, http.HandlerFunc(a.handleLogout)})

	// Protected management endpoints.
	registerRoute(mux, "/api/v1/auth/password", wrapFallback,
		routeHandler{http.MethodPost, wrap(a.handlePasswordChange)})
	registerRoute(mux, "/api/v1/audit", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleAudit)})
	registerRoute(mux, "/api/v1/devices", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleDevicesList)},
		routeHandler{http.MethodPost, wrap(a.handleDeviceCreate)})
	// Method/path patterns make {id} exactly one URL-safe segment; anything
	// else under /devices/ falls through to the JSON fallback below instead of
	// being treated as a device ID (or served as a static asset).
	registerRoute(mux, "/api/v1/devices/{id}", wrapFallback,
		routeHandler{http.MethodPut, wrap(a.handleDeviceUpdate)},
		routeHandler{http.MethodDelete, wrap(a.handleDeviceDelete)})
	registerRoute(mux, "/api/v1/devices/{id}/test", wrapFallback,
		routeHandler{http.MethodPost, wrap(a.handleDeviceTest)})
	mux.Handle("/api/v1/devices/", wrap(a.handleDeviceRouteFallback))
	registerRoute(mux, "/api/v1/sessions", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleSessions)})
	registerRoute(mux, "/api/v1/sessions/{id}", wrapFallback,
		routeHandler{http.MethodDelete, wrap(a.handleSessionDisconnect)})
	// Preserve the pre-pattern answers for "/sessions/" (missing ID) and
	// extra path segments that {id} cannot match.
	mux.Handle("/api/v1/sessions/", wrap(a.handleSessionRouteFallback))
	registerRoute(mux, "/api/v1/metrics", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleMetrics)})
	// D2b (plan §14.11): the 24 h bandwidth ring, served on demand. Kept off
	// the 1 Hz WebSocket payload by contract; auth-protected like every other
	// management endpoint, and no-store via writeJSON + the noStoreAPI middleware.
	registerRoute(mux, "/api/v1/metrics/history", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleMetricsHistory)})
	registerRoute(mux, "/api/v1/logs", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleLogs)})
	registerRoute(mux, "/api/v1/system/reset-counters", wrapFallback,
		routeHandler{http.MethodPost, wrap(a.handleResetCounters)})
	registerRoute(mux, "/api/v1/ws/telemetry", wrapFallback,
		routeHandler{http.MethodGet, wrap(a.handleTelemetryWS)})

	// Unknown API paths get a JSON 404 instead of the static file server's
	// text/plain 404.
	mux.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "Not found")
	}))
}

const (
	maxAuthBodyBytes   = 64 << 10
	maxDeviceBodyBytes = 1 << 20
)
