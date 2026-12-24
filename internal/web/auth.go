package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"golang.org/x/crypto/bcrypt"
)

const (
	// sessionCookieName is the legacy cookie name. It is still accepted on
	// reads during the __Host- transition (plan B9).
	sessionCookieName = "uvnc_session"
	// secureSessionCookieName is used when secure_cookies is enabled: the
	// __Host- prefix pins the cookie to the exact origin with path=/ and Secure.
	secureSessionCookieName = "__Host-uvnc_session"
	maxSessions             = 64
	setupTokenBytes         = 32

	// Password policy (plan §4.6). bcrypt only consumes the first 72 bytes,
	// so a longer password would be silently truncated and must be rejected.
	minPasswordBytes = 10
	maxPasswordBytes = 72

	// maxBcryptWaiters bounds the goroutines queued for the single bcrypt slot.
	maxBcryptWaiters = 8
)

// bcryptWaitBudget is how long a request may wait for the single bcrypt slot
// before giving up with ErrBcryptBusy. A short wait lets a legitimate login
// ride out one in-flight compare instead of being denied, while the bounded
// waiter pool keeps an attacker from parking goroutines. It is a variable so
// tests can shorten it.
var bcryptWaitBudget = 750 * time.Millisecond

// authBcryptCost is the bcrypt work factor used for new password hashes.
// Tests lower it to keep the race-detector suite fast; production keeps 12.
var authBcryptCost = 12

var (
	// ErrAlreadyConfigured is returned when first-run setup is attempted after
	// auth.json already exists (or after setup has completed).
	ErrAlreadyConfigured = errors.New("administrator credentials already configured")

	// ErrInvalidSetupToken is returned when the one-time setup token is missing
	// or does not match the token printed to stdout/journal at first start.
	ErrInvalidSetupToken = errors.New("invalid or expired setup token")

	// ErrBcryptBusy is returned when another bcrypt operation is in flight and
	// the bounded wait budget or waiter pool is exhausted. The caller should
	// reject the request rather than queueing a goroutine forever on a
	// single-core ARMv6 system.
	ErrBcryptBusy = errors.New("credential verification is busy")

	// ErrAuthFileBroken is returned when auth.json exists but cannot be parsed.
	// Setup is hard-disabled in this state; the operator must remove the file
	// and restart to reset credentials.
	ErrAuthFileBroken = errors.New("auth.json exists but is invalid")

	// ErrInvalidCurrentPassword is returned when a password change presents
	// the wrong current password.
	ErrInvalidCurrentPassword = errors.New("current password is incorrect")

	// ErrAuthNotConfigured is returned when a credential operation runs before
	// first-run setup completed (or while auth is disabled).
	ErrAuthNotConfigured = errors.New("administrator credentials are not configured")

	// Password policy errors (plan B5). They are typed so the HTTP layer maps
	// them to a 400 with a fixed public message and never echoes bcrypt text.
	ErrWeakPassword           = errors.New("password must be at least 10 bytes")
	ErrPasswordTooLong        = errors.New("password must be at most 72 bytes")
	ErrPasswordWhitespace     = errors.New("password must not be all whitespace")
	ErrPasswordSameAsUsername = errors.New("password must differ from the username")
	ErrUsernameEmpty          = errors.New("username cannot be empty")
)

type authState int

const (
	authStateReady authState = iota
	authStateSetupRequired
	authStateBroken
)

type sessionEntry struct {
	token     string
	username  string
	createdAt time.Time
	expiresAt time.Time
	lastSeen  time.Time
}

type authFilePayload struct {
	Username     string    `json:"username"`
	PasswordHash string    `json:"password_hash"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// AuthManager manages WebUI authentication sessions, bcrypt credentials, and
// token-gated first-run setup.
//
// Security properties:
//   - No default credentials are shipped.
//   - First-run setup requires a one-time token printed to stdout/journal.
//   - auth.json is created with O_EXCL, so a concurrent setup cannot win.
//   - Once auth.json exists, setup is hard-disabled, even if the file is corrupt.
//   - Only one bcrypt hash/compare runs at a time; concurrent attempts get 429.
type AuthManager struct {
	cfg          *config.Config
	configPath   string
	authFilePath string

	mu           sync.RWMutex
	state        authState
	username     string
	passwordHash string
	setupToken   string
	sessions     map[string]sessionEntry
	setupMu      sync.Mutex
	passwordMu   sync.Mutex
	bcryptSem    chan struct{}
	bcryptQueued chan struct{}

	// idleTimeout, when positive, expires a session that has not been seen
	// for this long. Zero disables it (default: absolute timeout only).
	idleTimeout time.Duration

	// setupTokenOut receives the one-time setup token directly. It is never
	// routed through the slog handler, whose records land in the in-memory
	// ring served by /api/v1/logs (plan B6).
	setupTokenOut io.Writer
}

// NewAuthManager initializes AuthManager and loads or detects credentials.
func NewAuthManager(cfg *config.Config, configPath string) *AuthManager {
	return newAuthManagerWithTokenOutput(cfg, configPath, os.Stderr)
}

// newAuthManagerWithTokenOutput lets tests capture the one-time setup token
// without going through the slog ring (plan B6).
func newAuthManagerWithTokenOutput(cfg *config.Config, configPath string, tokenOut io.Writer) *AuthManager {
	authPath := ""
	if configPath != "" {
		authPath = filepath.Join(filepath.Dir(configPath), "auth.json")
	}
	if tokenOut == nil {
		tokenOut = os.Stderr
	}

	a := &AuthManager{
		cfg:           cfg,
		configPath:    configPath,
		authFilePath:  authPath,
		sessions:      make(map[string]sessionEntry),
		bcryptSem:     make(chan struct{}, 1),
		bcryptQueued:  make(chan struct{}, maxBcryptWaiters),
		setupTokenOut: tokenOut,
	}
	a.initCredentials()
	return a
}

// SetSessionIdleTimeout enables idle expiry for sessions. Zero disables it.
// It is wired from security.session_idle_timeout_minutes by NewServer.
func (a *AuthManager) SetSessionIdleTimeout(d time.Duration) {
	a.mu.Lock()
	a.idleTimeout = d
	a.mu.Unlock()
}

func (a *AuthManager) initCredentials() {
	if !a.cfg.Security.AuthEnabled {
		a.state = authStateReady
		return
	}

	// 1. Prefer auth.json. If it exists but is invalid, refuse setup: a
	// corrupt file must not re-open the takeover window. The operator resets
	// by deleting the file and restarting.
	if a.authFilePath != "" {
		data, err := os.ReadFile(a.authFilePath)
		if err == nil {
			// B12a: credentials readable by group/others are a security
			// problem; warn loudly at load (the fix is an operator chmod).
			if info, statErr := os.Stat(a.authFilePath); statErr == nil {
				if perm := info.Mode().Perm(); perm&0o077 != 0 {
					slog.Warn("SECURITY: auth.json is accessible by group or others; expected 0600",
						"path", a.authFilePath,
						"mode", fmt.Sprintf("%04o", perm),
					)
				}
			}
			var payload authFilePayload
			if json.Unmarshal(data, &payload) == nil && payload.Username != "" && isBcryptHash(payload.PasswordHash) {
				a.username = payload.Username
				a.passwordHash = payload.PasswordHash
				a.state = authStateReady
				// Precompute the timing-equalizer hash so the first failed
				// login does not pay for two bcrypt rounds.
				_ = dummyPasswordHashFor(a.passwordHash)
				slog.Info("loaded WebUI admin credentials from auth file", "path", a.authFilePath)
				// auth.json is authoritative: drop any legacy hash left in
				// config.yaml by an earlier upgrade (plan B12).
				a.scrubLegacyPasswordHash()
				return
			}
			a.state = authStateBroken
			slog.Error("auth.json exists but is invalid; first-run setup is hard-disabled",
				"path", a.authFilePath,
				"remedy", "stop the service, delete auth.json, start the service, and use the newly printed setup token",
			)
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			a.state = authStateBroken
			slog.Error("cannot read auth.json; first-run setup is hard-disabled",
				"path", a.authFilePath,
				"err", err,
				"remedy", "fix permissions or delete auth.json and restart",
			)
			return
		}
	}

	// 2. Backward compatibility: load a hash from config.yaml, upgrade
	// plaintext, and persist it to auth.json with O_EXCL.
	if a.cfg.Security.PasswordHash != "" {
		username := strings.TrimSpace(a.cfg.Security.Username)
		if username == "" {
			username = "admin"
		}
		hash := a.cfg.Security.PasswordHash
		if !isBcryptHash(hash) {
			if newHash, err := bcrypt.GenerateFromPassword([]byte(hash), authBcryptCost); err == nil {
				hash = string(newHash)
			}
		}
		a.username = username
		a.passwordHash = hash
		a.state = authStateReady
		// Precompute the timing-equalizer hash at the stored cost.
		_ = dummyPasswordHashFor(a.passwordHash)

		if a.authFilePath != "" {
			if err := a.writeAuthFileExclusive(username, hash); err != nil {
				if !errors.Is(err, ErrAlreadyConfigured) {
					slog.Error("failed to persist config credentials to auth.json", "path", a.authFilePath, "err", err)
				}
			} else {
				// The credentials now live in auth.json; remove the legacy
				// plaintext-or-hash value from config.yaml (plan B12).
				a.scrubLegacyPasswordHash()
			}
		}
		slog.Info("loaded WebUI admin credentials from config", "username", username)
		return
	}

	// 3. No credentials anywhere: generate a one-time setup token. The token is
	// printed directly to stderr/journal (never through the slog handler, whose
	// records land in the RAM ring served by /api/v1/logs), never served over
	// HTTP, and never written to disk.
	token, err := generateSetupToken()
	if err != nil {
		a.state = authStateBroken
		slog.Error("failed to generate first-run setup token", "err", err)
		return
	}
	a.setupToken = token
	a.state = authStateSetupRequired
	if a.setupTokenOut != nil {
		fmt.Fprintf(a.setupTokenOut, "\n  FIRST-RUN SETUP REQUIRED\n")
		fmt.Fprintf(a.setupTokenOut, "  One-time setup token: %s\n", token)
		fmt.Fprintf(a.setupTokenOut, "  Enter it in the WebUI setup dialog (or POST /api/v1/auth/setup).\n")
		fmt.Fprintf(a.setupTokenOut, "  Read it again from the service journal (journalctl -u microvnc-relay).\n\n")
	}
	slog.Warn("FIRST-RUN SETUP REQUIRED: administrator credentials are not configured",
		"instructions", "use the one-time setup token printed to stderr/journal",
	)
}

// scrubLegacyPasswordHash removes security.password_hash from config.yaml
// once auth.json holds the credentials (plan B12, finding F22). Failures are
// logged, never fatal: the hash is already safely stored in auth.json.
func (a *AuthManager) scrubLegacyPasswordHash() {
	if a.configPath == "" || a.cfg.Security.PasswordHash == "" {
		return
	}
	if err := config.ScrubLegacyPasswordHash(a.configPath); err != nil {
		slog.Warn("could not scrub legacy security.password_hash from config.yaml",
			"path", a.configPath, "err", err)
		return
	}
	a.cfg.Security.PasswordHash = ""
	slog.Info("removed legacy security.password_hash from config.yaml; auth.json is authoritative",
		"path", a.configPath)
}

func generateSetupToken() (string, error) {
	buf := make([]byte, setupTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// validatePassword enforces the shared password policy (plan B5, DEC4):
// 10-72 bytes, not all whitespace, and different from the username. It returns
// typed sentinel errors so the HTTP layer can answer 400 with a fixed public
// message instead of bcrypt's internal text.
func validatePassword(username, password string) error {
	if len(password) < minPasswordBytes {
		return ErrWeakPassword
	}
	if len(password) > maxPasswordBytes {
		return ErrPasswordTooLong
	}
	if strings.TrimSpace(password) == "" {
		return ErrPasswordWhitespace
	}
	if strings.EqualFold(strings.TrimSpace(password), strings.TrimSpace(username)) {
		return ErrPasswordSameAsUsername
	}
	return nil
}

// PasswordPolicyMessage returns the public, user-facing text for a password
// policy error, or "" when err is not a policy error.
func PasswordPolicyMessage(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrWeakPassword):
		return "Password must be at least 10 characters"
	case errors.Is(err, ErrPasswordTooLong):
		return "Password must be at most 72 bytes (bcrypt limit)"
	case errors.Is(err, ErrPasswordWhitespace):
		return "Password must not be all whitespace"
	case errors.Is(err, ErrPasswordSameAsUsername):
		return "Password must differ from the username"
	default:
		return ""
	}
}

// SetupRequired returns true if initial administrator setup must be completed.
func (a *AuthManager) SetupRequired() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg.Security.AuthEnabled && a.state == authStateSetupRequired
}

// AuthBroken returns true when auth.json exists but is unusable.
func (a *AuthManager) AuthBroken() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg.Security.AuthEnabled && a.state == authStateBroken
}

// CurrentUsername returns the configured administrator username.
func (a *AuthManager) CurrentUsername() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.username
}

// ValidateSetupToken reports whether token matches the current one-time token.
func (a *AuthManager) ValidateSetupToken(token string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.state != authStateSetupRequired || a.setupToken == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a.setupToken), []byte(token)) == 1
}

// SetAdminCredentials completes first-run setup. It requires the one-time
// setup token, hashes the password outside the state lock, and creates
// auth.json with O_EXCL so concurrent setups cannot overwrite each other.
func (a *AuthManager) SetAdminCredentials(username, password, setupToken string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return ErrUsernameEmpty
	}
	if err := validatePassword(username, password); err != nil {
		return err
	}
	if !a.ValidateSetupToken(setupToken) {
		return ErrInvalidSetupToken
	}

	// Hash outside the state lock. One bcrypt operation at a time; a concurrent
	// request is rejected immediately rather than pinned to a goroutine.
	if err := a.acquireBcrypt(); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), authBcryptCost)
	a.releaseBcrypt()
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	a.setupMu.Lock()
	defer a.setupMu.Unlock()

	// Re-check under the setup lock: the token may have been consumed or the
	// file may have appeared while we were hashing.
	a.mu.RLock()
	state := a.state
	expectedToken := a.setupToken
	a.mu.RUnlock()
	if state != authStateSetupRequired {
		return ErrAlreadyConfigured
	}
	if expectedToken == "" || subtle.ConstantTimeCompare([]byte(expectedToken), []byte(setupToken)) != 1 {
		return ErrInvalidSetupToken
	}

	if err := a.writeAuthFileExclusive(username, string(hash)); err != nil {
		return err
	}

	a.mu.Lock()
	a.username = username
	a.passwordHash = string(hash)
	a.state = authStateReady
	a.setupToken = ""
	a.mu.Unlock()

	// Precompute the timing-equalizer hash at the new credential's cost.
	_ = dummyPasswordHashFor(string(hash))

	slog.Info("WebUI administrator credentials saved",
		"path", a.authFilePath,
		"reset", "stop the service, delete auth.json, start the service, and use the newly printed setup token",
	)
	return nil
}

// writeAuthFileExclusive creates auth.json atomically and fails if it already
// exists. It never overwrites an existing credential file.
func (a *AuthManager) writeAuthFileExclusive(username, passwordHash string) error {
	if a.authFilePath == "" {
		return errors.New("auth file path is not configured")
	}

	payload := authFilePayload{
		Username:     username,
		PasswordHash: passwordHash,
		UpdatedAt:    time.Now(),
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal auth payload: %w", err)
	}

	dir := filepath.Dir(a.authFilePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("create auth directory: %w", err)
	}

	f, err := os.OpenFile(a.authFilePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrAlreadyConfigured
		}
		return fmt.Errorf("create auth file exclusively: %w", err)
	}

	removeOnError := true
	defer func() {
		if removeOnError {
			_ = os.Remove(a.authFilePath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write auth file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync auth file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close auth file: %w", err)
	}

	removeOnError = false
	return nil
}

// writeAuthFileAtomic replaces auth.json with a temp file + rename, keeping
// mode 0600. Used by password changes, where the file already exists.
func (a *AuthManager) writeAuthFileAtomic(username, passwordHash string) error {
	if a.authFilePath == "" {
		return errors.New("auth file path is not configured")
	}

	payload := authFilePayload{
		Username:     username,
		PasswordHash: passwordHash,
		UpdatedAt:    time.Now(),
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal auth payload: %w", err)
	}

	dir := filepath.Dir(a.authFilePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("create auth directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "auth-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary auth file: %w", err)
	}
	tmpName := tmp.Name()
	removeOnError := true
	defer func() {
		if removeOnError {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temporary auth file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary auth file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary auth file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary auth file: %w", err)
	}
	if err := os.Rename(tmpName, a.authFilePath); err != nil {
		return fmt.Errorf("replace auth file: %w", err)
	}

	removeOnError = false
	return nil
}

// ChangePassword verifies the current password and replaces it with a
// policy-checked new one, rewriting auth.json atomically. The caller is
// responsible for revoking other sessions (see RevokeOtherSessions).
func (a *AuthManager) ChangePassword(currentPassword, newPassword string) error {
	if !a.cfg.Security.AuthEnabled {
		return ErrAuthNotConfigured
	}

	// Serialize changes so two concurrent requests cannot both verify the
	// old password and then race the file rewrite (last writer wins).
	a.passwordMu.Lock()
	defer a.passwordMu.Unlock()

	a.mu.RLock()
	state := a.state
	username := a.username
	storedHash := a.passwordHash
	a.mu.RUnlock()

	if state == authStateBroken {
		return ErrAuthFileBroken
	}
	if state != authStateReady || storedHash == "" {
		return ErrAuthNotConfigured
	}
	if err := validatePassword(username, newPassword); err != nil {
		return err
	}

	// Verify the current password with exactly one bcrypt compare.
	if err := a.acquireBcrypt(); err != nil {
		return err
	}
	verifyErr := bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(currentPassword))
	a.releaseBcrypt()
	if verifyErr != nil {
		return ErrInvalidCurrentPassword
	}

	// Hash the new password outside the state lock.
	if err := a.acquireBcrypt(); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), authBcryptCost)
	a.releaseBcrypt()
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}

	if err := a.writeAuthFileAtomic(username, string(hash)); err != nil {
		return err
	}

	a.mu.Lock()
	a.passwordHash = string(hash)
	a.mu.Unlock()

	// Refresh the timing equalizer for the new cost.
	_ = dummyPasswordHashFor(string(hash))

	slog.Info("WebUI administrator password changed", "username", username)
	return nil
}

// RevokeOtherSessions invalidates every session except keepToken and returns
// how many were revoked. Used after a password change so stolen sessions die
// while the current browser stays logged in.
func (a *AuthManager) RevokeOtherSessions(keepToken string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	revoked := 0
	for token := range a.sessions {
		if token != keepToken {
			delete(a.sessions, token)
			revoked++
		}
	}
	return revoked
}

// dummyHashCache caches throwaway bcrypt hashes per cost. Comparing against a
// dummy hash when the username does not match keeps a failed login at one
// bcrypt round either way, so the response time does not reveal whether an
// account exists. The cost is derived from the stored credential: a legacy
// hash hashed at a different cost must not re-open the timing gap.
var dummyHashCache sync.Map // map[int][]byte

// dummyPassword is the throwaway plaintext hashed for the timing equalizer.
const dummyPassword = "microvnc-relay-timing-equalizer" // #nosec G101 -- throwaway hash input for timing equalization, not a credential

// dummyPasswordHash returns a cached dummy bcrypt hash at cost.
func dummyPasswordHash(cost int) []byte {
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		cost = bcrypt.DefaultCost
	}
	if cached, ok := dummyHashCache.Load(cost); ok {
		return cached.([]byte)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(dummyPassword), cost)
	if err != nil {
		return nil
	}
	actual, _ := dummyHashCache.LoadOrStore(cost, hash)
	return actual.([]byte)
}

// dummyPasswordHashFor derives the timing-equalizer cost from a stored hash.
func dummyPasswordHashFor(storedHash string) []byte {
	cost := bcrypt.DefaultCost
	if c, err := bcrypt.Cost([]byte(storedHash)); err == nil {
		cost = c
	}
	return dummyPasswordHash(cost)
}

// VerifyCredentials checks username and password against the stored bcrypt
// hash. The state lock is released before the (expensive) bcrypt compare so
// session validation is never blocked for a full bcrypt round.
func (a *AuthManager) VerifyCredentials(username, password string) (bool, error) {
	if !a.cfg.Security.AuthEnabled {
		return true, nil
	}

	a.mu.RLock()
	state := a.state
	storedUser := strings.TrimSpace(a.username)
	storedHash := a.passwordHash
	a.mu.RUnlock()

	switch state {
	case authStateSetupRequired:
		return false, nil
	case authStateBroken:
		return false, ErrAuthFileBroken
	}

	// Always run exactly one bcrypt compare: on a username mismatch use the
	// dummy hash instead of returning early (timing oracle for user
	// enumeration). Usernames are trimmed to match SetAdminCredentials.
	credentialMatches := storedHash != "" && strings.TrimSpace(username) == storedUser
	hashToCheck := storedHash
	if !credentialMatches {
		if dummy := dummyPasswordHashFor(storedHash); dummy != nil {
			hashToCheck = string(dummy)
		}
	}

	if err := a.acquireBcrypt(); err != nil {
		return false, err
	}
	defer a.releaseBcrypt()

	err := bcrypt.CompareHashAndPassword([]byte(hashToCheck), []byte(password))
	if !credentialMatches {
		return false, nil
	}
	return err == nil, nil
}

func (a *AuthManager) acquireBcrypt() error {
	// Fast path: the slot is free.
	select {
	case a.bcryptSem <- struct{}{}:
		return nil
	default:
	}

	// Bounded wait: join a small waiter pool, then wait at most
	// bcryptWaitBudget for the slot. This keeps a legitimate login from
	// being denied while one compare is in flight without letting an
	// attacker park unbounded goroutines.
	select {
	case a.bcryptQueued <- struct{}{}:
	default:
		return ErrBcryptBusy
	}
	defer func() { <-a.bcryptQueued }()

	timer := time.NewTimer(bcryptWaitBudget)
	defer timer.Stop()

	select {
	case a.bcryptSem <- struct{}{}:
		return nil
	case <-timer.C:
		return ErrBcryptBusy
	}
}

func (a *AuthManager) releaseBcrypt() {
	select {
	case <-a.bcryptSem:
	default:
	}
}

// CreateSession generates a secure random 32-byte hex token and records it with
// an expiration. The active session map is capped; the oldest session is
// evicted when full.
func (a *AuthManager) CreateSession(username string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	token := hex.EncodeToString(buf)

	timeoutMin := a.cfg.Security.SessionTimeoutMinutes
	if timeoutMin <= 0 {
		timeoutMin = 1440
	}
	now := time.Now()

	a.mu.Lock()
	defer a.mu.Unlock()

	for tok, s := range a.sessions {
		if now.After(s.expiresAt) {
			delete(a.sessions, tok)
		}
	}

	if len(a.sessions) >= maxSessions {
		var oldestToken string
		var oldestCreated time.Time
		for tok, s := range a.sessions {
			if oldestToken == "" || s.createdAt.Before(oldestCreated) {
				oldestToken = tok
				oldestCreated = s.createdAt
			}
		}
		if oldestToken != "" {
			delete(a.sessions, oldestToken)
		}
	}

	a.sessions[token] = sessionEntry{
		token:     token,
		username:  username,
		createdAt: now,
		expiresAt: now.Add(time.Duration(timeoutMin) * time.Minute),
		lastSeen:  now,
	}

	return token, nil
}

// ValidateSession verifies if the session token is valid and active. When an
// idle timeout is configured, the session expires after a period without use
// and lastSeen slides forward on every validation.
func (a *AuthManager) ValidateSession(token string) bool {
	if !a.cfg.Security.AuthEnabled {
		return true
	}
	if token == "" {
		return false
	}

	now := time.Now()

	a.mu.RLock()
	state := a.state
	s, ok := a.sessions[token]
	idleTimeout := a.idleTimeout
	a.mu.RUnlock()

	if state != authStateReady || !ok {
		return false
	}

	if now.After(s.expiresAt) || (idleTimeout > 0 && now.Sub(s.lastSeen) > idleTimeout) {
		a.mu.Lock()
		delete(a.sessions, token)
		a.mu.Unlock()
		return false
	}

	if idleTimeout > 0 {
		a.mu.Lock()
		if cur, still := a.sessions[token]; still {
			cur.lastSeen = now
			a.sessions[token] = cur
		}
		a.mu.Unlock()
	}

	return true
}

// RevokeSession deletes an active session.
func (a *AuthManager) RevokeSession(token string) {
	a.mu.Lock()
	delete(a.sessions, token)
	a.mu.Unlock()
}

// RequireAuth wraps an http.Handler with session cookie authentication.
func (a *AuthManager) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.Security.AuthEnabled {
			next.ServeHTTP(w, r)
			return
		}

		if a.SetupRequired() {
			writeError(w, http.StatusForbidden, "setup_required")
			return
		}
		if a.AuthBroken() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "auth_file_broken",
				"remedy": "delete auth.json and restart",
			})
			return
		}

		cookie, err := a.sessionCookie(r)
		if err != nil || !a.ValidateSession(cookie.Value) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ActiveSessionCookieName returns the cookie name written on login: the
// __Host- prefixed name when secure cookies are enabled, else the legacy name.
func (a *AuthManager) ActiveSessionCookieName() string {
	if a.cfg.Security.SecureCookies {
		return secureSessionCookieName
	}
	return sessionCookieName
}

// sessionCookieCandidates lists the names accepted on reads, active name
// first. During the __Host- transition the legacy cookie is still honoured so
// existing sessions survive an upgrade.
func (a *AuthManager) sessionCookieCandidates() []string {
	if a.cfg.Security.SecureCookies {
		return []string{secureSessionCookieName, sessionCookieName}
	}
	return []string{sessionCookieName, secureSessionCookieName}
}

// sessionCookie finds the first non-empty session cookie on the request.
func (a *AuthManager) sessionCookie(r *http.Request) (*http.Cookie, error) {
	for _, name := range a.sessionCookieCandidates() {
		if c, err := r.Cookie(name); err == nil && c.Value != "" {
			return c, nil
		}
	}
	return nil, http.ErrNoCookie
}

// SetSessionCookie writes the HTTP-only session cookie to the response.
func (a *AuthManager) SetSessionCookie(w http.ResponseWriter, token string) {
	timeoutMin := a.cfg.Security.SessionTimeoutMinutes
	if timeoutMin <= 0 {
		timeoutMin = 1440
	}
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- HttpOnly and SameSite are set; Secure follows security.secure_cookies for LAN/HTTP deployments
		Name:     a.ActiveSessionCookieName(),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.cfg.Security.SecureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   timeoutMin * 60,
		Expires:  time.Now().Add(time.Duration(timeoutMin) * time.Minute),
	})
}

// ClearSessionCookie clears both session cookie names so a logout works
// during the __Host- transition regardless of which one the browser holds.
func (a *AuthManager) ClearSessionCookie(w http.ResponseWriter) {
	for _, name := range []string{sessionCookieName, secureSessionCookieName} {
		http.SetCookie(w, &http.Cookie{ // #nosec G124 -- HttpOnly and SameSite are set; Secure follows security.secure_cookies for LAN/HTTP deployments
			Name:     name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   name == secureSessionCookieName || a.cfg.Security.SecureCookies,
			SameSite: http.SameSiteStrictMode,
			MaxAge:   -1,
			Expires:  time.Unix(1, 0),
		})
	}
}

func isBcryptHash(s string) bool {
	return strings.HasPrefix(s, "$2a$") || strings.HasPrefix(s, "$2b$") || strings.HasPrefix(s, "$2y$")
}
