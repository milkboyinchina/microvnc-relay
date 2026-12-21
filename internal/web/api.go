package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
}

// SetAdmissionController attaches the shared session admission controller.
func (a *APIHandler) SetAdmissionController(admission *proxy.AdmissionController) {
	a.admission = admission
}

// SetConnStatsGetter attaches the HTTP connection-limiter snapshot used by metrics.
func (a *APIHandler) SetConnStatsGetter(fn func() ConnStats) {
	a.connStatsGetter = fn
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

// RegisterRoutes registers all REST and WebSocket endpoints onto mux.
func (a *APIHandler) RegisterRoutes(mux *http.ServeMux) {
	// Public auth endpoints
	mux.HandleFunc("/api/v1/auth/status", a.handleAuthStatus)
	mux.HandleFunc("/api/v1/auth/setup", a.handleAuthSetup)
	mux.HandleFunc("/api/v1/login", a.handleLogin)
	mux.HandleFunc("/api/v1/logout", a.handleLogout)

	// Protected management endpoints (wrapped by RequireAuth)
	wrap := func(h http.HandlerFunc) http.Handler {
		return a.auth.RequireAuth(h)
	}

	mux.Handle("POST /api/v1/auth/password", wrap(a.handlePasswordChange))
	mux.Handle("GET /api/v1/audit", wrap(a.handleAudit))
	mux.Handle("/api/v1/devices", wrap(a.handleDevices))
	// Method/path patterns make {id} exactly one URL-safe segment; anything
	// else under /devices/ falls through to the JSON fallback below instead of
	// being treated as a device ID (or served as a static asset).
	mux.Handle("PUT /api/v1/devices/{id}", wrap(a.handleDeviceUpdate))
	mux.Handle("DELETE /api/v1/devices/{id}", wrap(a.handleDeviceDelete))
	mux.Handle("POST /api/v1/devices/{id}/test", wrap(a.handleDeviceTest))
	mux.Handle("/api/v1/devices/", wrap(a.handleDeviceRouteFallback))
	mux.Handle("/api/v1/sessions", wrap(a.handleSessions))
	mux.Handle("/api/v1/sessions/", wrap(a.handleSessionByID))
	mux.Handle("/api/v1/metrics", wrap(a.handleMetrics))
	mux.Handle("/api/v1/logs", wrap(a.handleLogs))
	mux.Handle("/api/v1/system/reset-counters", wrap(a.handleResetCounters))
	mux.Handle("/api/v1/ws/telemetry", wrap(a.handleTelemetryWS))
}

const (
	maxAuthBodyBytes   = 64 << 10
	maxDeviceBodyBytes = 1 << 20
)

func (a *APIHandler) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	cookie, err := a.auth.sessionCookie(r)
	authenticated := !a.cfg.Security.AuthEnabled || (err == nil && a.auth.ValidateSession(cookie.Value))

	writeJSON(w, http.StatusOK, map[string]any{
		"auth_enabled":       a.cfg.Security.AuthEnabled,
		"authenticated":      authenticated,
		"setup_required":     a.auth.SetupRequired(),
		"auth_broken":        a.auth.AuthBroken(),
		"secure_cookies":     a.cfg.Security.SecureCookies,
		"version":            a.version,
		"password_min_bytes": minPasswordBytes,
		"password_max_bytes": maxPasswordBytes,
	})
}

func (a *APIHandler) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}

	if a.auth.AuthBroken() {
		writeError(w, http.StatusForbidden, "auth.json exists but is invalid; delete it and restart to reset credentials")
		return
	}
	if !a.auth.SetupRequired() {
		writeError(w, http.StatusForbidden, "Administrator credentials have already been configured")
		return
	}

	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		SetupToken string `json:"setup_token"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.SetupToken == "" {
		req.SetupToken = strings.TrimSpace(r.Header.Get("X-Setup-Token"))
	}

	clientIP := ExtractClientIP(r)
	if locked, remaining, delay := a.limiter.Check(clientIP, req.Username); locked {
		a.recordAudit(r, "setup", req.Username, "locked")
		retryAfter := int(remaining.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "Too many failed setup attempts. Try again later.",
			"retry_after_seconds": retryAfter,
		})
		return
	} else if delay > 0 {
		a.recordAudit(r, "setup", req.Username, "throttled")
		retryAfter := int(delay.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "Too many failed setup attempts. Try again shortly.",
			"retry_after_seconds": retryAfter,
		})
		return
	}

	if err := a.auth.SetAdminCredentials(req.Username, req.Password, req.SetupToken); err != nil {
		switch {
		case errors.Is(err, ErrInvalidSetupToken):
			a.limiter.RecordFailure(clientIP, req.Username)
			a.recordAudit(r, "setup", req.Username, "invalid_token")
			writeError(w, http.StatusForbidden, "Invalid or expired setup token")
		case errors.Is(err, ErrAlreadyConfigured):
			a.recordAudit(r, "setup", req.Username, "already_configured")
			writeError(w, http.StatusForbidden, "Administrator credentials have already been configured")
		case errors.Is(err, ErrBcryptBusy):
			a.recordAudit(r, "setup", req.Username, "busy")
			w.Header().Set("Retry-After", "2")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "Credential hashing is busy. Retry shortly.",
				"retry_after_seconds": 2,
			})
		case PasswordPolicyMessage(err) != "":
			a.recordAudit(r, "setup", req.Username, "rejected_policy")
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": PasswordPolicyMessage(err),
				"code":  "invalid_password",
			})
		case errors.Is(err, ErrUsernameEmpty):
			a.recordAudit(r, "setup", req.Username, "rejected_username")
			writeError(w, http.StatusBadRequest, "Username cannot be empty")
		default:
			a.recordAudit(r, "setup", req.Username, "error")
			slog.Error("failed to complete first-run setup", "err", err)
			writeError(w, http.StatusInternalServerError, "Failed to persist administrator credentials")
		}
		return
	}

	a.limiter.RecordSuccess(clientIP, req.Username)
	a.recordAudit(r, "setup", req.Username, "success")
	token, err := a.auth.CreateSession(req.Username)
	if err != nil {
		slog.Error("credentials saved but session creation failed", "err", err)
		writeError(w, http.StatusInternalServerError, "Credentials saved, but session creation failed; please log in")
		return
	}
	a.auth.SetSessionCookie(w, token)

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *APIHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}

	clientIP := ExtractClientIP(r)

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	// Lockout check: IP+username pair with the shorter IP-only backstop (DEC10).
	if locked, remaining, delay := a.limiter.Check(clientIP, req.Username); locked {
		a.recordAudit(r, "login", req.Username, "locked")
		retryAfter := int(remaining.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "Too many failed login attempts. Account temporarily locked for security.",
			"retry_after_seconds": retryAfter,
		})
		return
	} else if delay > 0 {
		// Progressive-delay gate: reject immediately with 429 instead of
		// sleeping. A sleeping handler pins a goroutine and socket per
		// attempt - a self-inflicted slowloris on a single-core Pi.
		a.recordAudit(r, "login", req.Username, "throttled")
		retryAfter := int(delay.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "Too many failed login attempts. Please retry shortly.",
			"retry_after_seconds": retryAfter,
		})
		return
	}

	ok, err := a.auth.VerifyCredentials(req.Username, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrBcryptBusy):
			a.recordAudit(r, "login", req.Username, "busy")
			w.Header().Set("Retry-After", "2")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "Credential verification is busy. Retry shortly.",
				"retry_after_seconds": 2,
			})
		case errors.Is(err, ErrAuthFileBroken):
			a.recordAudit(r, "login", req.Username, "auth_file_broken")
			writeError(w, http.StatusServiceUnavailable, "auth.json is invalid; delete it and restart to reset credentials")
		default:
			a.recordAudit(r, "login", req.Username, "error")
			slog.Error("credential verification failed", "err", err)
			writeError(w, http.StatusInternalServerError, "Authentication is temporarily unavailable")
		}
		return
	}

	if !ok {
		lockedNow, _, lockoutDur := a.limiter.RecordFailure(clientIP, req.Username)
		a.recordAudit(r, "login", req.Username, "failure")
		if lockedNow {
			retryAfter := int(lockoutDur.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "Too many failed login attempts. Account temporarily locked.",
				"retry_after_seconds": retryAfter,
			})
			return
		}
		writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}

	a.limiter.RecordSuccess(clientIP, req.Username)
	a.recordAudit(r, "login", req.Username, "success")
	token, err := a.auth.CreateSession(req.Username)
	if err != nil {
		slog.Error("failed to create session", "err", err)
		writeError(w, http.StatusInternalServerError, "Session creation failed")
		return
	}
	a.auth.SetSessionCookie(w, token)

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *APIHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}

	if cookie, err := a.auth.sessionCookie(r); err == nil {
		a.auth.RevokeSession(cookie.Value)
	}
	a.auth.ClearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePasswordChange implements POST /api/v1/auth/password (plan B5, DEC4).
// The current session stays valid; every other session is revoked. The login
// limiter also gates this endpoint (R-B09): a stolen session must not get
// unlimited bcrypt-speed guesses at the current password.
func (a *APIHandler) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	username := a.auth.CurrentUsername()
	clientIP := ExtractClientIP(r)
	if locked, remaining, delay := a.limiter.Check(clientIP, username); locked {
		a.recordAudit(r, "password_change", username, "locked")
		retryAfter := int(remaining.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "Too many failed password attempts. Try again later.",
			"retry_after_seconds": retryAfter,
		})
		return
	} else if delay > 0 {
		a.recordAudit(r, "password_change", username, "throttled")
		retryAfter := int(delay.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "Too many failed password attempts. Try again shortly.",
			"retry_after_seconds": retryAfter,
		})
		return
	}

	if err := a.auth.ChangePassword(req.CurrentPassword, req.NewPassword); err != nil {
		switch {
		case PasswordPolicyMessage(err) != "":
			a.recordAudit(r, "password_change", username, "rejected_policy")
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": PasswordPolicyMessage(err),
				"code":  "invalid_password",
			})
		case errors.Is(err, ErrInvalidCurrentPassword):
			a.limiter.RecordFailure(clientIP, username)
			a.recordAudit(r, "password_change", username, "invalid_current")
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "Current password is incorrect",
				"code":  "invalid_current_password",
			})
		case errors.Is(err, ErrBcryptBusy):
			a.recordAudit(r, "password_change", username, "busy")
			w.Header().Set("Retry-After", "2")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "Credential hashing is busy. Retry shortly.",
				"retry_after_seconds": 2,
			})
		case errors.Is(err, ErrAuthFileBroken):
			a.recordAudit(r, "password_change", username, "auth_file_broken")
			writeError(w, http.StatusServiceUnavailable, "auth.json is invalid; delete it and restart to reset credentials")
		case errors.Is(err, ErrAuthNotConfigured):
			a.recordAudit(r, "password_change", username, "not_configured")
			writeError(w, http.StatusBadRequest, "Administrator credentials are not configured")
		default:
			a.recordAudit(r, "password_change", username, "error")
			slog.Error("password change failed", "err", err)
			writeError(w, http.StatusInternalServerError, "Failed to change password")
		}
		return
	}

	a.limiter.RecordSuccess(clientIP, username)
	revoked := 0
	if cookie, err := a.auth.sessionCookie(r); err == nil {
		revoked = a.auth.RevokeOtherSessions(cookie.Value)
	}
	a.recordAudit(r, "password_change", username, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked_sessions": revoked})
}

// handleAudit implements GET /api/v1/audit (plan B10): a bounded, read-only
// view of the security-relevant action ring.
func (a *APIHandler) handleAudit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":  a.audit.Snapshot(),
		"capacity": auditRingSize,
	})
}

func (a *APIHandler) handleDevices(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		devices := a.cfg.GetDevices()
		var statuses map[string]telemetry.DeviceProbeStatus
		if a.pinger != nil {
			statuses = a.pinger.GetAllStatuses()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"devices":     devices,
			"statuses":    statuses,
			"bind_errors": a.getBindErrors(),
		})

	case http.MethodPost:
		var dev config.DeviceConfig
		r.Body = http.MaxBytesReader(w, r.Body, maxDeviceBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&dev); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid JSON payload")
			return
		}

		before := a.cfg.GetDevices()
		maxDevices := a.cfg.Runtime().Limits.MaxDevices
		err := a.cfg.ApplyDeviceTransaction(func(devices []config.DeviceConfig) ([]config.DeviceConfig, error) {
			for _, existing := range devices {
				if existing.ID == dev.ID {
					return nil, errDeviceExists
				}
			}
			// Mirror the config validator so the API returns a precise 409
			// instead of a generic validation error.
			if maxDevices > 0 && len(devices) >= maxDevices {
				return nil, fmt.Errorf("%w: max_devices=%d", errDeviceLimit, maxDevices)
			}
			return append(devices, dev), nil
		})
		if err != nil {
			slog.Error("failed to add device", "device_id", dev.ID, "err", err)
			a.recordAudit(r, "device_add", dev.ID, "error")
			writeDeviceTransactionError(w, err)
			return
		}

		reloadErr := a.reloadMode1()
		if reloadErr != nil {
			// Keep internal listener details in the log: the client only sees
			// the per-device bind errors published by the Mode 1 manager.
			slog.Error("failed to reload Mode 1 listeners after device add", "device_id", dev.ID, "err", reloadErr)
		}
		if a.pinger != nil {
			a.pinger.TriggerSweep()
		}

		bindErrs := a.getBindErrors()
		devBindErr := bindErrs[dev.ID]
		if devBindErr != "" || reloadErr != nil {
			if rbErr := a.rollbackDevices(before); rbErr != nil {
				slog.Error("failed to roll back device add after activation failure", "device_id", dev.ID, "err", rbErr)
			}
			a.recordAudit(r, "device_add", dev.ID, "rolled_back")
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":          false,
				"error":       "device activation failed; change rolled back",
				"device":      dev,
				"bind_error":  devBindErr,
				"bind_errors": bindErrs,
			})
			return
		}

		a.recordAudit(r, "device_add", dev.ID, "success")
		writeJSON(w, http.StatusCreated, map[string]any{
			"ok":          true,
			"device":      dev,
			"bind_error":  "",
			"bind_errors": bindErrs,
		})

	default:
		methodNotAllowed(w, "GET", "POST")
	}
}

// deviceIDPattern accepts URL-safe device IDs: no slash, no percent escapes,
// lowercase slug, bounded to the same 64-byte ceiling as the config validator
// (internal/config config.deviceIDPattern).
var deviceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func validDeviceID(id string) bool {
	return deviceIDPattern.MatchString(id)
}

// handleDeviceRouteFallback answers unmatched methods/paths under
// /api/v1/devices/ with a JSON error and an Allow header, never a static asset.
func (a *APIHandler) handleDeviceRouteFallback(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/devices/"), "/")
	parts := strings.Split(path, "/")
	switch {
	case len(parts) == 1 && parts[0] != "":
		w.Header().Set("Allow", "PUT, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	case len(parts) == 2 && parts[1] == "test":
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	default:
		writeError(w, http.StatusNotFound, "Not found")
	}
}

func (a *APIHandler) handleDeviceTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validDeviceID(id) {
		writeError(w, http.StatusBadRequest, "Invalid device ID")
		return
	}
	dev, found := a.findDevice(id)
	if !found {
		writeError(w, http.StatusNotFound, "Device not found")
		return
	}
	if a.pinger == nil {
		writeError(w, http.StatusBadRequest, "Latency pinger disabled")
		return
	}
	status, err := a.pinger.ProbeDeviceNow(dev)
	if err != nil {
		switch {
		case errors.Is(err, telemetry.ErrProbeBusy):
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "Probe scheduler is busy. Retry shortly.",
				"retry_after_seconds": 1,
			})
		case errors.Is(err, telemetry.ErrProbeStopped):
			writeError(w, http.StatusServiceUnavailable, "Probe scheduler is shutting down")
		default:
			writeError(w, http.StatusInternalServerError, "Probe failed")
		}
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (a *APIHandler) handleDeviceUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validDeviceID(id) {
		writeError(w, http.StatusBadRequest, "Invalid device ID")
		return
	}

	var dev config.DeviceConfig
	r.Body = http.MaxBytesReader(w, r.Body, maxDeviceBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&dev); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if dev.ID == "" {
		dev.ID = id
	}
	if dev.ID != id {
		writeError(w, http.StatusBadRequest, "device ID cannot be changed")
		return
	}

	before := a.cfg.GetDevices()
	err := a.cfg.ApplyDeviceTransaction(func(devices []config.DeviceConfig) ([]config.DeviceConfig, error) {
		for i := range devices {
			if devices[i].ID == id {
				devices[i] = dev
				return devices, nil
			}
		}
		return nil, errDeviceNotFound
	})
	if err != nil {
		slog.Error("failed to update device", "device_id", id, "err", err)
		a.recordAudit(r, "device_update", id, "error")
		writeDeviceTransactionError(w, err)
		return
	}

	reloadErr := a.reloadMode1()
	if reloadErr != nil {
		// Keep internal listener details in the log: the client only sees
		// the per-device bind errors published by the Mode 1 manager.
		slog.Error("failed to reload Mode 1 listeners after device update", "device_id", dev.ID, "err", reloadErr)
	}
	if a.pinger != nil {
		a.pinger.TriggerSweep()
	}

	bindErrs := a.getBindErrors()
	devBindErr := bindErrs[dev.ID]
	if devBindErr != "" || reloadErr != nil {
		if rbErr := a.rollbackDevices(before); rbErr != nil {
			slog.Error("failed to roll back device update after activation failure", "device_id", dev.ID, "err", rbErr)
		}
		a.recordAudit(r, "device_update", dev.ID, "rolled_back")
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":          false,
			"error":       "device activation failed; change rolled back",
			"device":      dev,
			"bind_error":  devBindErr,
			"bind_errors": bindErrs,
		})
		return
	}

	a.recordAudit(r, "device_update", dev.ID, "success")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"device":      dev,
		"bind_error":  "",
		"bind_errors": bindErrs,
	})
}

func (a *APIHandler) handleDeviceDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validDeviceID(id) {
		writeError(w, http.StatusBadRequest, "Invalid device ID")
		return
	}

	before := a.cfg.GetDevices()
	err := a.cfg.ApplyDeviceTransaction(func(devices []config.DeviceConfig) ([]config.DeviceConfig, error) {
		for i := range devices {
			if devices[i].ID == id {
				return append(devices[:i], devices[i+1:]...), nil
			}
		}
		return nil, errDeviceNotFound
	})
	if err != nil {
		slog.Error("failed to delete device", "device_id", id, "err", err)
		a.recordAudit(r, "device_delete", id, "error")
		writeDeviceTransactionError(w, err)
		return
	}

	if reloadErr := a.reloadMode1(); reloadErr != nil {
		if rbErr := a.rollbackDevices(before); rbErr != nil {
			slog.Error("failed to roll back device delete after activation failure", "device_id", id, "err", rbErr)
		}
		// Log the internal detail; never echo it to the client.
		slog.Error("device delete activation failed", "device_id", id, "err", reloadErr)
		a.recordAudit(r, "device_delete", id, "rolled_back")
		writeError(w, http.StatusInternalServerError, "device delete activation failed; change rolled back")
		return
	}
	if a.pinger != nil {
		a.pinger.TriggerSweep()
	}

	a.recordAudit(r, "device_delete", id, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *APIHandler) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	var sessions []proxy.SessionSnapshot
	if a.meter != nil {
		sessions = a.meter.GetSessions()
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (a *APIHandler) handleSessionByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/sessions/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing session ID")
		return
	}

	if r.Method != http.MethodDelete {
		methodNotAllowed(w, "DELETE")
		return
	}

	if a.meter == nil || !a.meter.DisconnectSession(id) {
		a.recordAudit(r, "session_disconnect", id, "not_found")
		writeError(w, http.StatusNotFound, "Session not found or already closed")
		return
	}

	a.recordAudit(r, "session_disconnect", id, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *APIHandler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	metrics := a.CollectMetrics()
	writeJSON(w, http.StatusOK, metrics)
}

func (a *APIHandler) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	var entries []logger.LogEntry
	if a.appLogger != nil {
		entries = a.appLogger.Entries()
	}
	writeJSON(w, http.StatusOK, entries)
}

func (a *APIHandler) handleResetCounters(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}

	if a.meter != nil {
		a.meter.ResetCounters()
	}
	if a.appLogger != nil {
		a.appLogger.Reset()
	}

	a.recordAudit(r, "reset_counters", "traffic+logs", "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *APIHandler) handleTelemetryWS(w http.ResponseWriter, r *http.Request) {
	if a.wsHub == nil {
		writeError(w, http.StatusServiceUnavailable, "WebSocket hub disabled")
		return
	}

	if err := a.wsHub.HandleUpgrade(w, r); err != nil {
		slog.Warn("WebSocket upgrade failed", "err", err)
	}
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

func (a *APIHandler) getBindErrors() map[string]string {
	if a.bindErrorsGetter != nil {
		return a.bindErrorsGetter()
	}
	return nil
}

// reloadMode1 applies the current in-memory device list to the live listeners.
func (a *APIHandler) reloadMode1() error {
	if a.mode1Reloader == nil {
		return nil
	}
	return a.mode1Reloader(a.cfg.GetDevices())
}

// rollbackDevices restores a pre-mutation device snapshot (memory + disk) and
// reapplies it to the live listeners. Used when activation fails after a
// successful persist, so the API never reports success for a device that is
// not actually listening.
func (a *APIHandler) rollbackDevices(before []config.DeviceConfig) error {
	snapshot := append([]config.DeviceConfig(nil), before...)
	err := a.cfg.ApplyDeviceTransaction(func([]config.DeviceConfig) ([]config.DeviceConfig, error) {
		return snapshot, nil
	})
	if err != nil {
		return err
	}
	if a.pinger != nil {
		a.pinger.TriggerSweep()
	}
	return a.reloadMode1()
}

func (a *APIHandler) findDevice(id string) (config.DeviceConfig, bool) {
	for _, dev := range a.cfg.GetDevices() {
		if dev.ID == id {
			return dev, true
		}
	}
	return config.DeviceConfig{}, false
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

var (
	errDeviceExists   = errors.New("device ID already exists")
	errDeviceNotFound = errors.New("device not found")
	errDeviceLimit    = errors.New("device limit reached")
)

func writeDeviceTransactionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, config.ErrPersistence):
		writeError(w, http.StatusInternalServerError, "Failed to persist target configuration")
	case errors.Is(err, errDeviceExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errDeviceNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errDeviceLimit):
		writeError(w, http.StatusConflict, err.Error())
	case strings.Contains(err.Error(), "collision"), strings.Contains(err.Error(), "conflict"):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

// methodNotAllowed writes the unified JSON 405 response with an Allow header.
func methodNotAllowed(w http.ResponseWriter, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	// API responses may carry session state or device data; never cache them.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Audit ring (plan B10, §4.4): 256 fixed entries of at most 512 bytes each
// (ts 8B + time 24B + four capped strings <= 272B + a ~90B struct header), so
// the whole ring is <= 128 KiB. Fixed array + overwrite: never grows.
const (
	auditRingSize   = 256
	auditMaxActorIP = 48
	auditMaxAction  = 48
	auditMaxTarget  = 128
	auditMaxOutcome = 48
)

// AuditEntry is one security-relevant event: who (actor IP), what (action),
// on which object (target) and how it ended (outcome).
type AuditEntry struct {
	Timestamp int64  `json:"timestamp"`
	Time      string `json:"time"`
	ActorIP   string `json:"actor_ip"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Outcome   string `json:"outcome"`
}

type auditRing struct {
	mu      sync.Mutex
	entries [auditRingSize]AuditEntry
	next    int
	count   int
}

func newAuditRing() *auditRing {
	return &auditRing{}
}

// clampAuditField strips control characters and enforces the per-field byte
// cap without splitting a UTF-8 rune.
func clampAuditField(s string, max int) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) <= max {
		return out
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

// Record appends one entry, overwriting the oldest at capacity.
func (r *auditRing) Record(ip, action, target, outcome string) {
	now := time.Now()
	entry := AuditEntry{
		Timestamp: now.UnixMilli(),
		Time:      now.Format("2006-01-02 15:04:05"),
		ActorIP:   clampAuditField(ip, auditMaxActorIP),
		Action:    clampAuditField(action, auditMaxAction),
		Target:    clampAuditField(target, auditMaxTarget),
		Outcome:   clampAuditField(outcome, auditMaxOutcome),
	}

	r.mu.Lock()
	r.entries[r.next] = entry
	r.next = (r.next + 1) % auditRingSize
	if r.count < auditRingSize {
		r.count++
	}
	r.mu.Unlock()
}

// Snapshot returns the entries in chronological order.
func (r *auditRing) Snapshot() []AuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]AuditEntry, 0, r.count)
	start := r.next - r.count
	if start < 0 {
		start += auditRingSize
	}
	for i := 0; i < r.count; i++ {
		out = append(out, r.entries[(start+i)%auditRingSize])
	}
	return out
}

// Len returns the number of stored entries.
func (r *auditRing) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// recordAudit stores one event attributed to the request's source address.
func (a *APIHandler) recordAudit(r *http.Request, action, target, outcome string) {
	if a.audit == nil {
		return
	}
	a.audit.Record(ExtractClientIP(r), action, target, outcome)
}
