package web

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
)

// handleAuthStatus implements GET /api/v1/auth/status.
func (a *APIHandler) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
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

// handleAuthSetup implements POST /api/v1/auth/setup.
func (a *APIHandler) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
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
	req.Username = strings.TrimSpace(req.Username)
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

// handleLogin implements POST /api/v1/login.
func (a *APIHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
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
	req.Username = strings.TrimSpace(req.Username)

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

// handleLogout implements POST /api/v1/logout.
func (a *APIHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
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
