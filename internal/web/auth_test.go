package web

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"golang.org/x/crypto/bcrypt"
)

func useFastBcrypt(t *testing.T) {
	t.Helper()
	old := authBcryptCost
	authBcryptCost = bcrypt.MinCost
	oldBudget := bcryptWaitBudget
	bcryptWaitBudget = 50 * time.Millisecond
	t.Cleanup(func() {
		authBcryptCost = old
		bcryptWaitBudget = oldBudget
	})
}

func newTestAuthManager(t *testing.T) (*AuthManager, string) {
	t.Helper()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Security.AuthEnabled = true
	cfg.Security.PasswordHash = ""
	cfg.Server.WebBind = "127.0.0.1:0"

	configPath := filepath.Join(dir, "config.yaml")
	return NewAuthManager(cfg, configPath), filepath.Join(dir, "auth.json")
}

func setupTokenForTest(t *testing.T, a *AuthManager) string {
	t.Helper()
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.setupToken == "" {
		t.Fatal("expected a non-empty setup token")
	}
	return a.setupToken
}

func TestAuthSetupRequiresTokenAndCreatesExclusiveFile(t *testing.T) {
	useFastBcrypt(t)
	a, authPath := newTestAuthManager(t)

	if !a.SetupRequired() {
		t.Fatal("expected setup_required on first run")
	}
	if a.AuthBroken() {
		t.Fatal("did not expect auth_broken on first run")
	}

	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", "wrong-token"); !errors.Is(err, ErrInvalidSetupToken) {
		t.Fatalf("expected ErrInvalidSetupToken, got %v", err)
	}
	if _, err := os.Stat(authPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("auth.json must not exist after a failed setup, err=%v", err)
	}

	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}
	if a.SetupRequired() {
		t.Fatal("setup_required must be false after setup")
	}
	if a.ValidateSetupToken(token) {
		t.Fatal("setup token must be consumed after successful setup")
	}

	info, err := os.Stat(authPath)
	if err != nil {
		t.Fatalf("stat auth.json: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("auth.json permissions are too broad: %o", info.Mode().Perm())
	}

	if ok, err := a.VerifyCredentials("admin", "password123"); err != nil || !ok {
		t.Fatalf("expected valid credentials, ok=%v err=%v", ok, err)
	}
	if ok, err := a.VerifyCredentials("admin", "wrong"); err != nil || ok {
		t.Fatalf("expected invalid credentials, ok=%v err=%v", ok, err)
	}

	// A second setup must fail even with the old token.
	if err := a.SetAdminCredentials("other", "password456", token); !errors.Is(err, ErrInvalidSetupToken) && !errors.Is(err, ErrAlreadyConfigured) {
		t.Fatalf("expected setup to be refused, got %v", err)
	}

	// A fresh manager reading the same file must be ready.
	a2 := NewAuthManager(a.cfg, filepath.Join(filepath.Dir(authPath), "config.yaml"))
	if a2.SetupRequired() {
		t.Fatal("setup must not be required when auth.json is valid")
	}
	if ok, err := a2.VerifyCredentials("admin", "password123"); err != nil || !ok {
		t.Fatalf("fresh manager rejected valid credentials, ok=%v err=%v", ok, err)
	}
}

func TestAuthTrimsUsernameWhitespace(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)

	if err := a.SetAdminCredentials("  admin  ", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}
	if got := a.CurrentUsername(); got != "admin" {
		t.Fatalf("stored username = %q, want trimmed %q", got, "admin")
	}
	if ok, err := a.VerifyCredentials(" admin ", "password123"); err != nil || !ok {
		t.Fatalf("VerifyCredentials with padded username: ok=%v err=%v", ok, err)
	}
	if ok, err := a.VerifyCredentials("admin", "wrong"); err != nil || ok {
		t.Fatalf("VerifyCredentials wrong password: ok=%v err=%v", ok, err)
	}
}

func TestAuthPlaintextConfigHashIsUpgraded(t *testing.T) {
	useFastBcrypt(t)
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Security.AuthEnabled = true
	cfg.Security.Username = "admin"
	cfg.Security.PasswordHash = "secret123" // legacy plaintext config value
	authPath := filepath.Join(dir, "auth.json")
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := "# operator comment\nsecurity:\n  auth_enabled: true\n  password_hash: secret123\nserver:\n  web_bind: \"127.0.0.1:8080\"\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	a := NewAuthManager(cfg, configPath)
	if a.SetupRequired() {
		t.Fatal("plaintext config credentials must not require first-run setup")
	}
	if ok, err := a.VerifyCredentials("admin", "secret123"); err != nil || !ok {
		t.Fatalf("plaintext upgrade credentials are not usable, ok=%v err=%v", ok, err)
	}

	data, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("expected auth.json after plaintext upgrade: %v", err)
	}
	if !bytes.Contains(data, []byte("$2")) {
		t.Fatalf("expected a bcrypt hash in auth.json, got %s", data)
	}

	// R-B02: the legacy hash is scrubbed from config.yaml once auth.json owns
	// the credentials, while the rest of the file survives.
	scrubbed, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if bytes.Contains(scrubbed, []byte("password_hash")) {
		t.Fatalf("legacy password_hash still in config.yaml: %s", scrubbed)
	}
	if !bytes.Contains(scrubbed, []byte("# operator comment")) || !bytes.Contains(scrubbed, []byte("web_bind")) {
		t.Fatalf("scrub dropped unrelated config content: %s", scrubbed)
	}

	// A later start with auth.json present must also scrub a re-introduced
	// legacy hash (the state left by pre-fix deployments).
	if err := os.WriteFile(configPath, []byte("security:\n  password_hash: secret123\n"), 0600); err != nil {
		t.Fatalf("rewrite config.yaml: %v", err)
	}
	cfg.Security.PasswordHash = "secret123"
	_ = NewAuthManager(cfg, configPath)
	scrubbed, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if bytes.Contains(scrubbed, []byte("password_hash")) {
		t.Fatalf("legacy password_hash not scrubbed when auth.json exists: %s", scrubbed)
	}
}

func TestAuthCorruptFileHardDisablesSetup(t *testing.T) {
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(authPath, []byte("{not valid json"), 0600); err != nil {
		t.Fatalf("write corrupt auth.json: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Security.AuthEnabled = true
	cfg.Security.PasswordHash = ""
	a := NewAuthManager(cfg, filepath.Join(dir, "config.yaml"))

	if a.SetupRequired() {
		t.Fatal("setup must be hard-disabled when auth.json exists but is corrupt")
	}
	if !a.AuthBroken() {
		t.Fatal("expected auth_broken for corrupt auth.json")
	}
	if ok, err := a.VerifyCredentials("admin", "anything"); !errors.Is(err, ErrAuthFileBroken) || ok {
		t.Fatalf("expected ErrAuthFileBroken, ok=%v err=%v", ok, err)
	}
}

func TestAuthConcurrentSetupHasSingleWinner(t *testing.T) {
	useFastBcrypt(t)
	a, authPath := newTestAuthManager(t)
	token := setupTokenForTest(t, a)

	const attempts = 8
	var wg sync.WaitGroup
	results := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- a.SetAdminCredentials("admin", "password123", token)
		}()
	}
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("expected exactly one setup winner, got %d", successes)
	}

	info, err := os.Stat(authPath)
	if err != nil {
		t.Fatalf("stat auth.json: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("auth.json must not be empty")
	}
	if ok, err := a.VerifyCredentials("admin", "password123"); err != nil || !ok {
		t.Fatalf("winner credentials are not usable, ok=%v err=%v", ok, err)
	}
}

func TestAuthBcryptBusyIsRejected(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}

	// Simulate another bcrypt operation in flight.
	a.bcryptSem <- struct{}{}
	if ok, err := a.VerifyCredentials("admin", "password123"); ok || !errors.Is(err, ErrBcryptBusy) {
		t.Fatalf("expected ErrBcryptBusy, ok=%v err=%v", ok, err)
	}
	<-a.bcryptSem

	if ok, err := a.VerifyCredentials("admin", "password123"); err != nil || !ok {
		t.Fatalf("expected valid credentials after release, ok=%v err=%v", ok, err)
	}
}

func TestAuthVerifyAlwaysRunsBcryptOnUserMismatch(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}

	// Hold the single bcrypt slot. A username mismatch must still attempt the
	// (dummy) compare and report busy instead of returning early.
	a.bcryptSem <- struct{}{}
	if ok, err := a.VerifyCredentials("nobody", "password123"); ok || !errors.Is(err, ErrBcryptBusy) {
		t.Fatalf("expected ErrBcryptBusy on username mismatch, ok=%v err=%v", ok, err)
	}
	<-a.bcryptSem

	// With the slot free the dummy compare runs and rejects the login.
	if ok, err := a.VerifyCredentials("nobody", "password123"); err != nil || ok {
		t.Fatalf("expected rejection for unknown user, ok=%v err=%v", ok, err)
	}
}

// TestDummyHashTracksStoredCost covers R-14: the timing equalizer must run at
// the stored credential's bcrypt cost, including legacy hashes of another cost.
func TestDummyHashTracksStoredCost(t *testing.T) {
	stored, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("generate stored hash: %v", err)
	}

	dummy := dummyPasswordHashFor(string(stored))
	if dummy == nil {
		t.Fatal("expected a non-nil dummy hash")
	}
	got, err := bcrypt.Cost(dummy)
	if err != nil || got != bcrypt.MinCost {
		t.Fatalf("dummy cost = %d, %v; want %d", got, err, bcrypt.MinCost)
	}

	// The same cost is served from the cache.
	if again := dummyPasswordHashFor(string(stored)); string(again) != string(dummy) {
		t.Fatal("expected the cached dummy hash for the same cost")
	}
}

func TestAuthSessionCapEvictsOldest(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}

	first, err := a.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < maxSessions; i++ {
		time.Sleep(time.Millisecond)
		if _, err := a.CreateSession("admin"); err != nil {
			t.Fatalf("CreateSession %d: %v", i, err)
		}
	}

	if a.ValidateSession(first) {
		t.Fatal("oldest session should have been evicted at the cap")
	}
}

// TestPasswordPolicy covers B5: 10-72 bytes, not all whitespace, and not equal
// to the username.
func TestPasswordPolicy(t *testing.T) {
	cases := []struct {
		name     string
		username string
		password string
		want     error
	}{
		{"valid", "admin", "correct horse battery", nil},
		{"minimum length", "admin", strings.Repeat("a", 10), nil},
		{"maximum length", "admin", strings.Repeat("a", 72), nil},
		{"too short", "admin", "short", ErrWeakPassword},
		{"empty", "admin", "", ErrWeakPassword},
		{"too long", "admin", strings.Repeat("a", 73), ErrPasswordTooLong},
		{"all whitespace", "admin", strings.Repeat(" ", 12), ErrPasswordWhitespace},
		{"same as username", "administrator", "Administrator", ErrPasswordSameAsUsername},
	}
	for _, tc := range cases {
		got := validatePassword(tc.username, tc.password)
		if !errors.Is(got, tc.want) || (tc.want == nil && got != nil) {
			t.Errorf("%s: validatePassword(%q) = %v, want %v", tc.name, tc.password, got, tc.want)
		}
	}
}

// TestAuthSetupRejectsWeakPasswordBeforeBcrypt covers B5: policy failures are
// typed 400s and never run bcrypt (so they can never surface ErrBcryptBusy or
// raw bcrypt text).
func TestAuthSetupRejectsWeakPasswordBeforeBcrypt(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)

	// Occupy the bcrypt slot: a too-long password must still fail with the
	// policy error, proving validation happens before hashing.
	a.bcryptSem <- struct{}{}
	err := a.SetAdminCredentials("admin", strings.Repeat("x", 73), token)
	<-a.bcryptSem
	if !errors.Is(err, ErrPasswordTooLong) {
		t.Fatalf("expected ErrPasswordTooLong, got %v", err)
	}
	if strings.Contains(err.Error(), "$2") {
		t.Fatalf("policy error leaked bcrypt text: %v", err)
	}

	if err := a.SetAdminCredentials("admin", "short", token); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword, got %v", err)
	}
}

// TestSetupTokenPrintedDirectlyNotToRing covers B6: the one-time token goes to
// the injected stderr writer, never through the slog handler that feeds
// /api/v1/logs.
func TestSetupTokenPrintedDirectlyNotToRing(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Security.AuthEnabled = true
	cfg.Security.PasswordHash = ""

	appLogger, err := logger.New(cfg.Logging, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	old := slog.Default()
	slog.SetDefault(slog.New(appLogger))
	defer slog.SetDefault(old)

	var tokenOut bytes.Buffer
	a := newAuthManagerWithTokenOutput(cfg, filepath.Join(dir, "config.yaml"), &tokenOut)
	token := setupTokenForTest(t, a)

	if !strings.Contains(tokenOut.String(), token) {
		t.Fatal("expected the setup token to be printed directly to the token writer")
	}
	for _, entry := range appLogger.Entries() {
		if strings.Contains(entry.Formatted, token) {
			t.Fatalf("setup token leaked into the in-memory log ring: %s", entry.Formatted)
		}
	}
}

// TestSessionCookieAttributes covers B9: SameSite=Strict, Expires, HttpOnly,
// and the __Host- prefix when secure cookies are enabled.
func TestSessionCookieAttributes(t *testing.T) {
	a, _ := newTestAuthManager(t)

	rec := httptest.NewRecorder()
	a.SetSessionCookie(rec, "token-1")
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one cookie, got %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookieName {
		t.Fatalf("insecure cookie name = %q, want %q", c.Name, sessionCookieName)
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("SameSite = %v, want Strict", c.SameSite)
	}
	if c.Expires.IsZero() {
		t.Fatal("expected an Expires attribute")
	}
	if !c.HttpOnly {
		t.Fatal("expected HttpOnly")
	}
	if c.Secure {
		t.Fatal("did not expect Secure without secure_cookies")
	}

	// Secure mode: __Host- prefix, Secure, path=/.
	a.cfg.Security.SecureCookies = true
	rec = httptest.NewRecorder()
	a.SetSessionCookie(rec, "token-2")
	c = rec.Result().Cookies()[0]
	if c.Name != secureSessionCookieName {
		t.Fatalf("secure cookie name = %q, want %q", c.Name, secureSessionCookieName)
	}
	if !c.Secure || c.Path != "/" {
		t.Fatalf("__Host- cookie requires Secure and Path=/; got secure=%v path=%q", c.Secure, c.Path)
	}

	// Backward-compatible read: the legacy cookie is still honoured while the
	// __Host- name is active.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "legacy"})
	if got, err := a.sessionCookie(req); err != nil || got.Value != "legacy" {
		t.Fatalf("legacy cookie not honoured during transition: %v %v", got, err)
	}

	// Clearing logs out both names.
	rec = httptest.NewRecorder()
	a.ClearSessionCookie(rec)
	if got := len(rec.Result().Cookies()); got != 2 {
		t.Fatalf("expected both cookie names cleared, got %d", got)
	}
}

// TestSessionIdleTimeout covers B9's optional sliding idle expiry.
func TestSessionIdleTimeout(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}

	a.SetSessionIdleTimeout(80 * time.Millisecond)
	session, err := a.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if !a.ValidateSession(session) {
		t.Fatal("fresh session must be valid")
	}
	// Activity slides lastSeen forward.
	time.Sleep(50 * time.Millisecond)
	if !a.ValidateSession(session) {
		t.Fatal("session must survive while active")
	}
	time.Sleep(50 * time.Millisecond)
	if !a.ValidateSession(session) {
		t.Fatal("sliding refresh should keep an active session alive")
	}
	// No activity for longer than the idle timeout expires it.
	time.Sleep(100 * time.Millisecond)
	if a.ValidateSession(session) {
		t.Fatal("idle session must expire")
	}
}

// TestAuthFilePermissionWarning covers B12a: a group/world-readable auth.json
// is reported at load.
func TestAuthFilePermissionWarning(t *testing.T) {
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	hash, err := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("generate hash: %v", err)
	}
	payload := fmt.Sprintf(`{"username":"admin","password_hash":%q}`, hash)
	if err := os.WriteFile(authPath, []byte(payload), 0600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	if err := os.Chmod(authPath, 0644); err != nil {
		t.Fatalf("chmod auth.json: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Security.AuthEnabled = true

	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	_ = NewAuthManager(cfg, filepath.Join(dir, "config.yaml"))
	if !strings.Contains(buf.String(), "auth.json is accessible by group or others") {
		t.Fatalf("expected a permission warning, got %q", buf.String())
	}
}

// TestAuthBcryptWaitBudgetBoundsBusy covers B8: a held slot makes the caller
// wait for the budget, then fail with ErrBcryptBusy instead of waiting forever.
func TestAuthBcryptWaitBudgetBoundsBusy(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}

	a.bcryptSem <- struct{}{}
	start := time.Now()
	if _, err := a.VerifyCredentials("admin", "password123"); !errors.Is(err, ErrBcryptBusy) {
		t.Fatalf("expected ErrBcryptBusy, got %v", err)
	}
	<-a.bcryptSem
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("busy wait was not bounded: %v", elapsed)
	}
}

// TestChangePasswordConcurrentSingleWinner covers the serialization of
// password changes: concurrent requests all verifying the same old password
// must not race the auth.json rewrite.
func TestChangePasswordConcurrentSingleWinner(t *testing.T) {
	useFastBcrypt(t)
	a, _ := newTestAuthManager(t)
	token := setupTokenForTest(t, a)
	if err := a.SetAdminCredentials("admin", "password123", token); err != nil {
		t.Fatalf("SetAdminCredentials: %v", err)
	}

	const attempts = 4
	var wg sync.WaitGroup
	results := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- a.ChangePassword("password123", fmt.Sprintf("new-password-%d", i))
		}(i)
	}
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("expected exactly one successful change, got %d", successes)
	}
}
