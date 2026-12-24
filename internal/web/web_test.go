package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
	"golang.org/x/crypto/bcrypt"
)

func setupTestWebServer(t *testing.T, authEnabled bool) (*Server, *config.Config, *proxy.TrafficMeter, *logger.Logger) {
	t.Helper()
	return setupTestWebServerWithConfig(t, authEnabled, nil)
}

// setupTestWebServerWithConfig lets a test adjust the config before the server
// (and its background readers) start, avoiding races on live fields.
func setupTestWebServerWithConfig(t *testing.T, authEnabled bool, mutate func(*config.Config)) (*Server, *config.Config, *proxy.TrafficMeter, *logger.Logger) {
	t.Helper()

	cfg := config.DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:0"
	cfg.Features.WebUIEnabled = true
	cfg.Security.AuthEnabled = authEnabled
	cfg.Security.Username = "admin"
	// Precomputed bcrypt hash for "secret123" at cost 4. Using a low cost keeps
	// the HTTP integration suite fast; plaintext auto-upgrade is covered by
	// TestAuthPlaintextConfigHashIsUpgraded.
	cfg.Security.PasswordHash = "$2a$04$EbJ/8vBHPJSq.0Um0Ptyu.bo7EtTlnr0KnOtAE.NurZ0MzFbgnUsi"
	cfg.Devices = []config.DeviceConfig{
		{
			ID:          "lab-rpi",
			Name:        "Lab Pi",
			Host:        "127.0.0.1",
			Port:        5900,
			VirtualPort: 5910,
			Enabled:     true,
		},
	}

	if mutate != nil {
		mutate(cfg)
	}

	meter := proxy.NewTrafficMeter(true)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}

	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	reloaderCalled := false
	server, err := NewServer(
		cfg,
		"",
		meter,
		pinger,
		appLogger,
		func(devs []config.DeviceConfig) error {
			reloaderCalled = true
			return nil
		},
		"0.1.0-test",
	)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}

	_ = reloaderCalled
	return server, cfg, meter, appLogger
}

func TestStaticAssetsServing(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()

	// 1. GET / (index.html)
	resp, err := http.Get(addr + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "μVNC Relay") {
		t.Error("index.html does not contain 'μVNC Relay'")
	}

	// 2. GET /style.css
	respCSS, err := http.Get(addr + "/style.css")
	if err != nil {
		t.Fatalf("GET /style.css: %v", err)
	}
	defer respCSS.Body.Close()
	if respCSS.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for style.css, got %d", respCSS.StatusCode)
	}

	// 3. GET /app.js and its ES module dependencies
	for _, asset := range []string{"/app.js", "/util.js", "/api.js"} {
		respJS, err := http.Get(addr + asset)
		if err != nil {
			t.Fatalf("GET %s: %v", asset, err)
		}
		if respJS.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK for %s, got %d", asset, respJS.StatusCode)
		}
		_ = respJS.Body.Close()
	}
}

func TestAuthFlowAndProtection(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, true)
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()

	// 1. Access protected /api/v1/devices without cookie -> 401
	resp, err := http.Get(addr + "/api/v1/devices")
	if err != nil {
		t.Fatalf("GET /api/v1/devices: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", resp.StatusCode)
	}

	// 2. Invalid login -> 401
	badLogin, _ := json.Marshal(map[string]string{"username": "admin", "password": "wrongpassword"})
	respBad, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(badLogin))
	if err != nil {
		t.Fatalf("POST /api/v1/login: %v", err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", respBad.StatusCode)
	}

	// 3. Valid login -> 200 and session cookie
	goodLogin, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
	respGood, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(goodLogin))
	if err != nil {
		t.Fatalf("POST /api/v1/login: %v", err)
	}
	defer respGood.Body.Close()
	if respGood.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for valid login, got %d", respGood.StatusCode)
	}

	cookies := respGood.Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookieName {
			sessCookie = c
			break
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("expected non-empty uvnc_session cookie after successful login")
	}

	// 4. Access protected endpoint with session cookie -> 200 OK
	req, _ := http.NewRequest(http.MethodGet, addr+"/api/v1/devices", nil)
	req.AddCookie(sessCookie)
	client := &http.Client{}
	respAuthed, err := client.Do(req)
	if err != nil {
		t.Fatalf("authed GET /api/v1/devices: %v", err)
	}
	defer respAuthed.Body.Close()
	if respAuthed.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK with session cookie, got %d", respAuthed.StatusCode)
	}
}

func TestDeviceCRUDAndMetricsEndpoints(t *testing.T) {
	server, cfg, meter, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()

	// 1. GET /api/v1/devices
	resp, err := http.Get(addr + "/api/v1/devices")
	if err != nil {
		t.Fatalf("GET /api/v1/devices: %v", err)
	}
	defer resp.Body.Close()
	var devResp struct {
		Devices []config.DeviceConfig `json:"devices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&devResp)
	if len(devResp.Devices) != 1 || devResp.Devices[0].ID != "lab-rpi" {
		t.Fatalf("unexpected devices: %+v", devResp.Devices)
	}

	// 2. POST /api/v1/devices
	newDev := config.DeviceConfig{
		ID:          "kiosk-02",
		Name:        "Kiosk 2",
		Host:        "192.168.1.55",
		Port:        5900,
		VirtualPort: 5912,
		Enabled:     true,
	}
	body, _ := json.Marshal(newDev)
	respPost, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/v1/devices: %v", err)
	}
	defer respPost.Body.Close()
	if respPost.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", respPost.StatusCode)
	}

	if len(cfg.GetDevices()) != 2 {
		t.Fatalf("expected 2 devices in cfg, got %d", len(cfg.GetDevices()))
	}

	// 2b. POST /api/v1/devices with colliding virtual_port -> 409 Conflict.
	// This exercises the typed config.ErrConflict mapping (no message matching).
	conflictDev := config.DeviceConfig{
		ID:          "kiosk-conflict",
		Name:        "Kiosk Conflict",
		Host:        "192.168.1.56",
		Port:        5900,
		VirtualPort: 5912, // collides with kiosk-02
		Enabled:     true,
	}
	conflictBody, _ := json.Marshal(conflictDev)
	respConflict, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(conflictBody))
	if err != nil {
		t.Fatalf("POST conflict device: %v", err)
	}
	_ = respConflict.Body.Close()
	if respConflict.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on port collision, got %d", respConflict.StatusCode)
	}
	if len(cfg.GetDevices()) != 2 {
		t.Fatalf("expected devices count to remain 2 after conflict, got %d", len(cfg.GetDevices()))
	}

	// 3. DELETE /api/v1/devices/kiosk-02
	reqDel, _ := http.NewRequest(http.MethodDelete, addr+"/api/v1/devices/kiosk-02", nil)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatalf("DELETE device: %v", err)
	}
	_ = respDel.Body.Close()
	if respDel.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on delete, got %d", respDel.StatusCode)
	}
	if len(cfg.GetDevices()) != 1 {
		t.Fatalf("expected 1 device after delete, got %d", len(cfg.GetDevices()))
	}

	// 4. Session management and Disconnect
	sess := meter.RegisterSession("lab-rpi", "Lab Pi", "mode1", "127.0.0.1:54321", "127.0.0.1:5900", func() {})
	sess.AddRx(1024)
	sess.AddTx(2048)

	respSess, err := http.Get(addr + "/api/v1/sessions")
	if err != nil {
		t.Fatalf("GET /api/v1/sessions: %v", err)
	}
	defer respSess.Body.Close()
	var sList struct {
		Sessions []proxy.SessionSnapshot `json:"sessions"`
	}
	_ = json.NewDecoder(respSess.Body).Decode(&sList)
	if len(sList.Sessions) != 1 || sList.Sessions[0].SessionID != sess.ID {
		t.Fatalf("unexpected sessions list: %+v", sList.Sessions)
	}

	reqDisc, _ := http.NewRequest(http.MethodDelete, addr+"/api/v1/sessions/"+sess.ID, nil)
	respDisc, err := http.DefaultClient.Do(reqDisc)
	if err != nil {
		t.Fatalf("DELETE session: %v", err)
	}
	_ = respDisc.Body.Close()
	if respDisc.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on session disconnect, got %d", respDisc.StatusCode)
	}

	// 5. GET /api/v1/metrics
	respMet, err := http.Get(addr + "/api/v1/metrics")
	if err != nil {
		t.Fatalf("GET /api/v1/metrics: %v", err)
	}
	defer respMet.Body.Close()
	var metrics map[string]any
	_ = json.NewDecoder(respMet.Body).Decode(&metrics)
	if _, ok := metrics["memory_rss_bytes"]; !ok {
		t.Error("expected memory_rss_bytes in metrics response")
	}
	// B8/B11: limiter and connection-ceiling counters are observable.
	if _, ok := metrics["login_limiter"]; !ok {
		t.Error("expected login_limiter in metrics response")
	}
	if _, ok := metrics["http_connections"]; !ok {
		t.Error("expected http_connections in metrics response")
	}
	if _, ok := metrics["audit_entries"]; !ok {
		t.Error("expected audit_entries in metrics response")
	}
	// Phase D (§14.11): build/runtime identity (D1b) and Mode 2 pending
	// counts + heap sys (D10b) are exposed on the metrics endpoint.
	for _, key := range []string{"version", "go_version", "os", "arch", "heap_sys_mb", "mode2_pending"} {
		if _, ok := metrics[key]; !ok {
			t.Errorf("expected %s in metrics response", key)
		}
	}

	// 6. POST /api/v1/system/reset-counters
	respReset, err := http.Post(addr+"/api/v1/system/reset-counters", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/v1/system/reset-counters: %v", err)
	}
	_ = respReset.Body.Close()
	if respReset.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on reset, got %d", respReset.StatusCode)
	}
}

func TestWebSocketTelemetryUpgrade(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())

	// Connect TCP socket directly to perform RFC 6455 handshake
	conn, err := net.DialTimeout("tcp", server.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial server: %v", err)
	}
	defer conn.Close()

	handshake := "GET /api/v1/ws/telemetry HTTP/1.1\r\n" +
		"Host: " + server.Addr() + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"

	if _, err := conn.Write([]byte(handshake)); err != nil {
		t.Fatalf("write ws handshake: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read ws handshake response: %v", err)
	}

	respStr := string(buf[:n])
	if !strings.Contains(respStr, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols, got: %s", respStr)
	}
	if !strings.Contains(respStr, "Sec-WebSocket-Accept:") {
		t.Fatalf("expected Sec-WebSocket-Accept header in: %s", respStr)
	}
}

func TestFirstRunAuthSetupAndReset(t *testing.T) {
	useFastBcrypt(t)
	tmpDir := t.TempDir()
	configPath := tmpDir + "/config.yaml"
	authPath := tmpDir + "/auth.json"

	cfg := config.DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:0"
	cfg.Features.WebUIEnabled = true
	cfg.Security.AuthEnabled = true
	cfg.Security.PasswordHash = "" // Trigger setup_required!

	meter := proxy.NewTrafficMeter(false)
	appLogger, _ := logger.New(cfg.Logging, io.Discard)
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	server, err := NewServer(cfg, configPath, meter, pinger, appLogger, nil, "0.1.0-test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()

	// 1. GET /api/v1/auth/status -> setup_required: true
	resp, err := http.Get(addr + "/api/v1/auth/status")
	if err != nil {
		t.Fatalf("GET /auth/status: %v", err)
	}
	var st struct {
		AuthEnabled   bool `json:"auth_enabled"`
		Authenticated bool `json:"authenticated"`
		SetupRequired bool `json:"setup_required"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	_ = resp.Body.Close()

	if !st.SetupRequired {
		t.Fatal("expected setup_required: true on first run with empty password")
	}

	// 2. Access protected endpoint before setup -> 403 Forbidden
	respDev, err := http.Get(addr + "/api/v1/devices")
	if err != nil {
		t.Fatalf("GET /devices: %v", err)
	}
	_ = respDev.Body.Close()
	if respDev.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden before setup, got %d", respDev.StatusCode)
	}

	// The one-time setup token is printed to stdout/journal and kept in memory.
	server.auth.mu.RLock()
	setupToken := server.auth.setupToken
	server.auth.mu.RUnlock()
	if setupToken == "" {
		t.Fatal("expected a non-empty first-run setup token")
	}

	// 3. POST without the token -> 403 (token-only setup, no localhost bypass)
	noTokenPayload, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "mypassword123",
	})
	respNoToken, err := http.Post(addr+"/api/v1/auth/setup", "application/json", bytes.NewReader(noTokenPayload))
	if err != nil {
		t.Fatalf("POST /auth/setup without token: %v", err)
	}
	_ = respNoToken.Body.Close()
	if respNoToken.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without setup token, got %d", respNoToken.StatusCode)
	}

	// 4. POST with the correct token -> creates auth.json and logs in
	setupPayload, _ := json.Marshal(map[string]string{
		"username":    "admin",
		"password":    "mypassword123",
		"setup_token": setupToken,
	})
	respSetup, err := http.Post(addr+"/api/v1/auth/setup", "application/json", bytes.NewReader(setupPayload))
	if err != nil {
		t.Fatalf("POST /auth/setup: %v", err)
	}
	defer respSetup.Body.Close()
	if respSetup.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from setup, got %d", respSetup.StatusCode)
	}

	// Verify auth.json was created on disk
	if _, err := os.Stat(authPath); err != nil {
		t.Fatalf("expected auth.json to exist at %s: %v", authPath, err)
	}

	// 5. A second setup attempt must be refused even with the old token.
	respAgain, err := http.Post(addr+"/api/v1/auth/setup", "application/json", bytes.NewReader(setupPayload))
	if err != nil {
		t.Fatalf("POST /auth/setup again: %v", err)
	}
	_ = respAgain.Body.Close()
	if respAgain.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on second setup, got %d", respAgain.StatusCode)
	}

	// Verify session cookie was returned
	cookies := respSetup.Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookieName {
			sessCookie = c
			break
		}
	}
	if sessCookie == nil {
		t.Fatal("expected session cookie after setup")
	}

	// 4. Subsequent GET /api/v1/auth/status with cookie -> setup_required: false, authenticated: true
	req, _ := http.NewRequest(http.MethodGet, addr+"/api/v1/auth/status", nil)
	req.AddCookie(sessCookie)
	respAuthed, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authed status: %v", err)
	}
	var stAuthed struct {
		SetupRequired bool `json:"setup_required"`
		Authenticated bool `json:"authenticated"`
	}
	_ = json.NewDecoder(respAuthed.Body).Decode(&stAuthed)
	_ = respAuthed.Body.Close()

	if stAuthed.SetupRequired || !stAuthed.Authenticated {
		t.Fatalf("unexpected authed state: %+v", stAuthed)
	}

	// 6. B6: the one-time setup token must never be retrievable from the
	// in-memory log ring exposed by /api/v1/logs.
	reqLogs, _ := http.NewRequest(http.MethodGet, addr+"/api/v1/logs", nil)
	reqLogs.AddCookie(sessCookie)
	respLogs, err := http.DefaultClient.Do(reqLogs)
	if err != nil {
		t.Fatalf("GET /api/v1/logs: %v", err)
	}
	defer respLogs.Body.Close()
	rawLogs, _ := io.ReadAll(respLogs.Body)
	if strings.Contains(string(rawLogs), setupToken) {
		t.Fatalf("setup token leaked into /api/v1/logs: %s", rawLogs)
	}
}

func TestIndexHTMLModalNesting(t *testing.T) {
	data, err := os.ReadFile("../../web/dist/index.html")
	if err != nil {
		t.Fatalf("failed to read index.html: %v", err)
	}
	html := string(data)

	loginIdx := strings.Index(html, `id="login-modal"`)
	setupIdx := strings.Index(html, `id="setup-modal"`)
	if loginIdx == -1 || setupIdx == -1 {
		t.Fatalf("expected both login-modal and setup-modal in index.html (login: %d, setup: %d)", loginIdx, setupIdx)
	}
	if loginIdx >= setupIdx {
		t.Fatalf("expected login-modal to precede setup-modal")
	}

	// Between login-modal opening and setup-modal opening, all divs must be balanced
	between := html[loginIdx:setupIdx]
	openDivs := strings.Count(between, "<div")
	closeDivs := strings.Count(between, "</div>")

	if openDivs != closeDivs {
		t.Fatalf("login-modal is not properly closed before setup-modal: open <div count=%d, close </div> count=%d (diff=%d)",
			openDivs, closeDivs, openDivs-closeDivs,
		)
	}
}

func TestDeviceCRUDPersistFailureReturns500AndRollsBack(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	configPath := filepath.Join(dir, "config.yaml")
	configYAML := `
server:
  web_bind: "127.0.0.1:0"
  vnc_bind: "127.0.0.1"
  targets_file: "blocker/targets.yaml"
features:
  webui_enabled: true
  mode1_enabled: false
  mode2_enabled: false
  latency_probes_enabled: false
  bandwidth_metering_enabled: false
security:
  auth_enabled: false
devices:
  - id: "keep"
    name: "Keep"
    host: "127.0.0.1"
    port: 5900
    virtual_port: 5910
    enabled: true
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	meter := proxy.NewTrafficMeter(false)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	server, err := NewServer(cfg, configPath, meter, pinger, appLogger, nil, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()

	// POST must fail with 500 and leave the existing device list untouched.
	newDev := config.DeviceConfig{ID: "new", Name: "New", Host: "127.0.0.1", Port: 5901, VirtualPort: 5911, Enabled: true}
	body, _ := json.Marshal(newDev)
	respPost, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST device: %v", err)
	}
	_ = respPost.Body.Close()
	if respPost.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on persist failure, got %d", respPost.StatusCode)
	}

	devices := cfg.GetDevices()
	if len(devices) != 1 || devices[0].ID != "keep" {
		t.Fatalf("POST failure mutated devices: %+v", devices)
	}

	// PUT must fail with 500 and preserve the old name.
	updated := config.DeviceConfig{ID: "keep", Name: "Changed", Host: "127.0.0.1", Port: 5900, VirtualPort: 5910, Enabled: true}
	body, _ = json.Marshal(updated)
	reqPut, _ := http.NewRequest(http.MethodPut, addr+"/api/v1/devices/keep", bytes.NewReader(body))
	reqPut.Header.Set("Content-Type", "application/json")
	respPut, err := http.DefaultClient.Do(reqPut)
	if err != nil {
		t.Fatalf("PUT device: %v", err)
	}
	_ = respPut.Body.Close()
	if respPut.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on persist failure, got %d", respPut.StatusCode)
	}
	if dev, ok := cfg.FindDevice("keep"); !ok || dev.Name != "Keep" {
		t.Fatalf("PUT failure mutated device: %+v ok=%v", dev, ok)
	}

	// DELETE must fail with 500 and keep the device.
	reqDel, _ := http.NewRequest(http.MethodDelete, addr+"/api/v1/devices/keep", nil)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatalf("DELETE device: %v", err)
	}
	_ = respDel.Body.Close()
	if respDel.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 on persist failure, got %d", respDel.StatusCode)
	}
	if _, ok := cfg.FindDevice("keep"); !ok {
		t.Fatal("DELETE failure removed the device from memory")
	}
}

func TestDeviceActivationFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := `
server:
  web_bind: "127.0.0.1:0"
  vnc_bind: "127.0.0.1"
features:
  webui_enabled: true
  mode1_enabled: true
  mode2_enabled: false
  latency_probes_enabled: false
  bandwidth_metering_enabled: false
security:
  auth_enabled: false
devices: []
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	// Occupy a port so the Mode 1 activation must fail after persistence.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer blocker.Close()
	blockedPort := blocker.Addr().(*net.TCPAddr).Port

	meter := proxy.NewTrafficMeter(false)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	mode1 := proxy.NewMode1Manager(cfg, meter, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := mode1.Start(); err != nil {
		t.Fatalf("mode1.Start: %v", err)
	}
	defer mode1.Stop(context.Background())

	server, err := NewServer(cfg, configPath, meter, pinger, appLogger, mode1.Reload, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()
	dev := config.DeviceConfig{ID: "blocked", Name: "Blocked", Host: "127.0.0.1", Port: 5900, VirtualPort: blockedPort, Enabled: true}
	body, _ := json.Marshal(dev)
	resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST device: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on activation failure, got %d", resp.StatusCode)
	}
	if devices := cfg.GetDevices(); len(devices) != 0 {
		t.Fatalf("activation failure left device in memory: %+v", devices)
	}
	if _, ok := cfg.FindDevice("blocked"); ok {
		t.Fatal("activation failure left the blocked device in config")
	}

	// PUT must be transactional too: a valid device updated onto an occupied
	// port must remain at its previous virtual_port.
	freeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	freePort := freeLn.Addr().(*net.TCPAddr).Port
	_ = freeLn.Close()

	stable := config.DeviceConfig{ID: "stable", Name: "Stable", Host: "127.0.0.1", Port: 5900, VirtualPort: freePort, Enabled: true}
	stableBody, _ := json.Marshal(stable)
	respCreate, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(stableBody))
	if err != nil {
		t.Fatalf("POST stable device: %v", err)
	}
	_ = respCreate.Body.Close()
	if respCreate.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating stable device, got %d", respCreate.StatusCode)
	}

	updated := stable
	updated.VirtualPort = blockedPort
	updatedBody, _ := json.Marshal(updated)
	req, err := http.NewRequest(http.MethodPut, addr+"/api/v1/devices/stable", bytes.NewReader(updatedBody))
	if err != nil {
		t.Fatalf("build PUT: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	respUpdate, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT device: %v", err)
	}
	_ = respUpdate.Body.Close()
	if respUpdate.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on update activation failure, got %d", respUpdate.StatusCode)
	}
	got, ok := cfg.FindDevice("stable")
	if !ok {
		t.Fatal("stable device disappeared after failed update")
	}
	if got.VirtualPort != freePort {
		t.Fatalf("failed update changed virtual_port: got %d want %d", got.VirtualPort, freePort)
	}
}

func TestAPICacheControlAndUnifiedErrors(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	// API responses must never be cached.
	resp, err := http.Get(addr + "/api/v1/auth/status")
	if err != nil {
		t.Fatalf("GET auth status: %v", err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", got)
	}

	// A wrong method is a JSON error with an Allow header, not text/plain.
	req, _ := http.NewRequest(http.MethodPost, addr+"/api/v1/auth/status", nil)
	resp405, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST auth status: %v", err)
	}
	defer resp405.Body.Close()
	if resp405.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", resp405.StatusCode)
	}
	if allow := resp405.Header.Get("Allow"); allow != http.MethodGet {
		t.Fatalf("expected Allow: GET, got %q", allow)
	}
	if ct := resp405.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("expected JSON error, got Content-Type %q", ct)
	}
	var errBody map[string]string
	if err := json.NewDecoder(resp405.Body).Decode(&errBody); err != nil || errBody["error"] == "" {
		t.Fatalf("expected JSON error envelope, got %v (decode err %v)", errBody, err)
	}
}

func TestDeviceRoutesRejectExtraSegments(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	cases := []struct {
		method string
		path   string
		want   int
		allow  string
	}{
		// Extra path segments are never treated as a device ID.
		{http.MethodPut, "/api/v1/devices/lab-rpi/extra", http.StatusNotFound, ""},
		{http.MethodDelete, "/api/v1/devices/lab-rpi/extra/more", http.StatusNotFound, ""},
		// Wrong method on an existing route shape gets a JSON 405 + Allow.
		{http.MethodGet, "/api/v1/devices/lab-rpi", http.StatusMethodNotAllowed, "PUT, DELETE"},
		{http.MethodGet, "/api/v1/devices/lab-rpi/test", http.StatusMethodNotAllowed, "POST"},
		// Non-URL-safe IDs are rejected before any device action.
		{http.MethodPut, "/api/v1/devices/bad%2Fid", http.StatusBadRequest, ""},
	}

	for _, tc := range cases {
		req, err := http.NewRequest(tc.method, addr+tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: want %d, got %d", tc.method, tc.path, tc.want, resp.StatusCode)
		}
		if tc.allow != "" && resp.Header.Get("Allow") != tc.allow {
			t.Errorf("%s %s: want Allow %q, got %q", tc.method, tc.path, tc.allow, resp.Header.Get("Allow"))
		}
	}
}

// TestRouteMethodMatrix covers C6/F56: every registered path answers an
// unsupported method with the unified JSON 405 envelope plus an Allow header,
// and unknown API paths are JSON 404s instead of static-file text.
func TestRouteMethodMatrix(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	cases := []struct {
		method string
		path   string
		want   int
		allow  string
	}{
		{http.MethodPost, "/api/v1/auth/status", http.StatusMethodNotAllowed, "GET"},
		{http.MethodGet, "/api/v1/auth/setup", http.StatusMethodNotAllowed, "POST"},
		{http.MethodGet, "/api/v1/login", http.StatusMethodNotAllowed, "POST"},
		{http.MethodGet, "/api/v1/logout", http.StatusMethodNotAllowed, "POST"},
		{http.MethodDelete, "/api/v1/auth/password", http.StatusMethodNotAllowed, "POST"},
		{http.MethodPost, "/api/v1/audit", http.StatusMethodNotAllowed, "GET"},
		{http.MethodPut, "/api/v1/devices", http.StatusMethodNotAllowed, "GET, POST"},
		{http.MethodPatch, "/api/v1/devices/lab-rpi", http.StatusMethodNotAllowed, "PUT, DELETE"},
		{http.MethodGet, "/api/v1/devices/lab-rpi/test", http.StatusMethodNotAllowed, "POST"},
		{http.MethodPost, "/api/v1/sessions", http.StatusMethodNotAllowed, "GET"},
		{http.MethodGet, "/api/v1/sessions/sess-1", http.StatusMethodNotAllowed, "DELETE"},
		{http.MethodPost, "/api/v1/metrics", http.StatusMethodNotAllowed, "GET"},
		{http.MethodPost, "/api/v1/metrics/history", http.StatusMethodNotAllowed, "GET"},
		{http.MethodPost, "/api/v1/logs", http.StatusMethodNotAllowed, "GET"},
		{http.MethodGet, "/api/v1/system/reset-counters", http.StatusMethodNotAllowed, "POST"},
		// Unknown API paths are JSON, not the static file server's text 404.
		{http.MethodGet, "/api/v1/does-not-exist", http.StatusNotFound, ""},
	}

	for _, tc := range cases {
		req, err := http.NewRequest(tc.method, addr+tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
		if got := resp.Header.Get("Allow"); got != tc.allow {
			t.Errorf("%s %s: Allow %q, want %q", tc.method, tc.path, got, tc.allow)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s %s: Cache-Control %q, want no-store", tc.method, tc.path, got)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s %s: Content-Type %q, want JSON", tc.method, tc.path, ct)
		}
		var body map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["error"] == "" {
			t.Errorf("%s %s: want JSON error envelope, got %v (decode err %v)", tc.method, tc.path, body, err)
		}
		_ = resp.Body.Close()
	}
}

// TestRouteMethodMatrixRequiresAuth covers R-C01: with auth enabled, the
// method-less 405 fallback on protected routes is gated by RequireAuth, so an
// unauthenticated wrong-method request gets 401 like the subtree fallbacks.
// After authentication the response is still the JSON 405 + exact Allow.
func TestRouteMethodMatrixRequiresAuth(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, true)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	// Unauthenticated: protected wrong-method requests are 401, never 405,
	// and must not leak the Allow header.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/devices"},
		{http.MethodPatch, "/api/v1/devices/lab-rpi"},
		{http.MethodGet, "/api/v1/sessions/sess-1"},
		{http.MethodGet, "/api/v1/devices/lab-rpi/extra"}, // subtree fallback
	} {
		req, err := http.NewRequest(tc.method, addr+tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without session: status %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != "" {
			t.Errorf("%s %s without session: Allow %q leaked, want empty", tc.method, tc.path, allow)
		}
	}

	// Public routes keep their unauthenticated 405 + Allow.
	reqPub, _ := http.NewRequest(http.MethodPost, addr+"/api/v1/auth/status", nil)
	respPub, err := http.DefaultClient.Do(reqPub)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/status: %v", err)
	}
	_ = respPub.Body.Close()
	if respPub.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("public wrong method: status %d, want 405", respPub.StatusCode)
	}

	// Authenticated: the same requests reach the fallback and keep JSON 405 + Allow.
	token, err := server.auth.CreateSession("admin")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: server.auth.ActiveSessionCookieName(), Value: token}
	for _, tc := range []struct {
		method string
		path   string
		allow  string
	}{
		{http.MethodPut, "/api/v1/devices", "GET, POST"},
		{http.MethodPatch, "/api/v1/devices/lab-rpi", "PUT, DELETE"},
		{http.MethodGet, "/api/v1/sessions/sess-1", "DELETE"},
	} {
		req, err := http.NewRequest(tc.method, addr+tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s with session: status %d, want 405", tc.method, tc.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != tc.allow {
			t.Errorf("%s %s with session: Allow %q, want %q", tc.method, tc.path, got, tc.allow)
		}
		var body map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["error"] == "" {
			t.Errorf("%s %s with session: want JSON error envelope, got %v (decode err %v)", tc.method, tc.path, body, err)
		}
		_ = resp.Body.Close()
	}
}

// TestUnauthenticatedAPIRequestsReturnJSON401 covers E7: every protected API
// route answers an unauthenticated request with the JSON 401 envelope (never
// 403/405), without leaking the Allow header, and is uncacheable.
func TestUnauthenticatedAPIRequestsReturnJSON401(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, true)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	cases := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/auth/password"},
		{http.MethodGet, "/api/v1/audit"},
		{http.MethodGet, "/api/v1/devices"},
		{http.MethodPost, "/api/v1/devices"},
		{http.MethodPut, "/api/v1/devices/lab-rpi"},
		{http.MethodDelete, "/api/v1/devices/lab-rpi"},
		{http.MethodPost, "/api/v1/devices/lab-rpi/test"},
		{http.MethodGet, "/api/v1/sessions"},
		{http.MethodDelete, "/api/v1/sessions/sess-1"},
		{http.MethodGet, "/api/v1/metrics"},
		{http.MethodGet, "/api/v1/metrics/history"},
		{http.MethodGet, "/api/v1/logs"},
		{http.MethodPost, "/api/v1/system/reset-counters"},
		{http.MethodGet, "/api/v1/ws/telemetry"},
	}
	for _, tc := range cases {
		req, err := http.NewRequest(tc.method, addr+tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s: status %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != "" {
			t.Errorf("%s %s: Allow %q leaked on 401", tc.method, tc.path, allow)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s %s: Cache-Control %q, want no-store", tc.method, tc.path, got)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s %s: Content-Type %q, want JSON", tc.method, tc.path, ct)
		}
		var body map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["error"] != "unauthorized" {
			t.Errorf("%s %s: body %v (decode err %v), want {\"error\":\"unauthorized\"}", tc.method, tc.path, body, err)
		}
		_ = resp.Body.Close()
	}
}

// TestDeviceVNCServerTypeRejected covers R-C02 at the API boundary: an
// overlong or control-character vnc_server_type is rejected with 400 and is
// never persisted.
func TestDeviceVNCServerTypeRejected(t *testing.T) {
	server, cfg, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	for i, bad := range []string{strings.Repeat("x", 65), "bad\nvalue"} {
		dev := config.DeviceConfig{
			ID: fmt.Sprintf("vnc-type-%d", i), Name: "VNC Type", Host: "127.0.0.1",
			Port: 5900, VNCServerType: bad, Enabled: true,
		}
		body, _ := json.Marshal(dev)
		resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST device: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("vnc_server_type %q: status %d, want 400", bad, resp.StatusCode)
		}
		if _, ok := cfg.FindDevice(dev.ID); ok {
			t.Fatalf("vnc_server_type %q: rejected device was persisted", bad)
		}
	}
}

// TestDeviceMutationsAreSerialized covers C2/F33: snapshot -> persist ->
// activate -> rollback runs as one serialized unit, so concurrent admin
// mutations never overlap inside the transaction.
func TestDeviceMutationsAreSerialized(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:0"
	cfg.Features.WebUIEnabled = true
	cfg.Security.AuthEnabled = false
	cfg.Devices = nil

	var active, maxActive atomic.Int32
	reloader := func([]config.DeviceConfig) error {
		n := active.Add(1)
		for {
			cur := maxActive.Load()
			if n <= cur || maxActive.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		return nil
	}

	meter := proxy.NewTrafficMeter(false)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	server, err := NewServer(cfg, "", meter, pinger, appLogger, reloader, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dev := config.DeviceConfig{
				ID:          fmt.Sprintf("serial-%d", i),
				Name:        fmt.Sprintf("Serial %d", i),
				Host:        "127.0.0.1",
				Port:        5900,
				VirtualPort: 6200 + i,
				Enabled:     true,
			}
			body, _ := json.Marshal(dev)
			resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
			if err != nil {
				t.Errorf("POST device %d: %v", i, err)
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				t.Errorf("POST device %d: status %d, want 201", i, resp.StatusCode)
			}
		}(i)
	}
	wg.Wait()

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("device transactions overlapped: max concurrent activations = %d, want 1", got)
	}
}

func TestDeviceMaxDevicesEnforcedByAPI(t *testing.T) {
	server, cfg, _, _ := setupTestWebServerWithConfig(t, false, func(cfg *config.Config) {
		// The default device list already has one entry.
		cfg.ConnectionLimits.MaxDevices = 1
	})
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	body, _ := json.Marshal(config.DeviceConfig{
		ID: "second", Name: "Second", Host: "127.0.0.1", Port: 5901, Enabled: true,
	})
	resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST second device: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 at max_devices, got %d", resp.StatusCode)
	}
	var errBody map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	if !strings.Contains(errBody["error"], "max_devices") {
		t.Fatalf("expected max_devices detail, got %q", errBody["error"])
	}
	if _, ok := cfg.FindDevice("second"); ok {
		t.Fatal("device over the limit must not be stored")
	}
}

// TestDeviceAPIRejectsEmptyName covers R-05: the REST API rejects devices with
// empty or whitespace-only names with 400 instead of relying on the browser
// form's required attribute. Rejected writes must not mutate the device list.
func TestDeviceAPIRejectsEmptyName(t *testing.T) {
	server, cfg, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	for _, name := range []string{"", "   ", "\t\n"} {
		// POST: a new device with an empty name must be rejected.
		body, _ := json.Marshal(config.DeviceConfig{
			ID: "nameless", Name: name, Host: "192.168.1.55", Port: 5900, VirtualPort: 5912, Enabled: true,
		})
		resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST device with name %q: %v", name, err)
		}
		var errBody map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST name %q: expected 400, got %d", name, resp.StatusCode)
		}
		if !strings.Contains(errBody["error"], "empty name") {
			t.Fatalf("POST name %q: expected 'empty name' detail, got %q", name, errBody["error"])
		}

		// PUT: updating an existing device to an empty name must be rejected too.
		putBody, _ := json.Marshal(config.DeviceConfig{
			ID: "lab-rpi", Name: name, Host: "127.0.0.1", Port: 5900, VirtualPort: 5910, Enabled: true,
		})
		req, _ := http.NewRequest(http.MethodPut, addr+"/api/v1/devices/lab-rpi", bytes.NewReader(putBody))
		req.Header.Set("Content-Type", "application/json")
		respPut, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT device with name %q: %v", name, err)
		}
		respPut.Body.Close()
		if respPut.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT name %q: expected 400, got %d", name, respPut.StatusCode)
		}
	}

	if _, ok := cfg.FindDevice("nameless"); ok {
		t.Fatal("empty-name device must not be stored")
	}
	// The rejected PUT must leave the existing device untouched.
	if dev, ok := cfg.FindDevice("lab-rpi"); !ok || dev.Name != "Lab Pi" {
		t.Fatalf("rejected PUT mutated the device: %+v ok=%v", dev, ok)
	}
}

// TestDeviceAPIVNCServerTypeMetadata covers C8/DEC5: vnc_server_type is
// optional display metadata. It must round-trip through device create/update
// and the devices list without touching the routing fields.
func TestDeviceAPIVNCServerTypeMetadata(t *testing.T) {
	server, cfg, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	dev := config.DeviceConfig{
		ID: "meta-dev", Name: "Metadata Dev", Host: "127.0.0.1", Port: 5900,
		VNCServerType: "x11vnc", Enabled: true,
	}
	body, _ := json.Marshal(dev)
	resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST device: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST device: got %d, want %d", resp.StatusCode, http.StatusCreated)
	}
	if stored, ok := cfg.FindDevice("meta-dev"); !ok || stored.VNCServerType != "x11vnc" {
		t.Fatalf("stored device lost vnc_server_type: %+v ok=%v", stored, ok)
	}

	// PUT updates the metadata and keeps the routing fields.
	dev.VNCServerType = "tightvnc"
	body, _ = json.Marshal(dev)
	req, _ := http.NewRequest(http.MethodPut, addr+"/api/v1/devices/meta-dev", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	respPut, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT device: %v", err)
	}
	respPut.Body.Close()
	if respPut.StatusCode != http.StatusOK {
		t.Fatalf("PUT device: got %d, want %d", respPut.StatusCode, http.StatusOK)
	}
	if stored, ok := cfg.FindDevice("meta-dev"); !ok || stored.VNCServerType != "tightvnc" {
		t.Fatalf("PUT did not update vnc_server_type: %+v ok=%v", stored, ok)
	}

	// GET /api/v1/devices returns the metadata to the UI.
	respList, err := http.Get(addr + "/api/v1/devices")
	if err != nil {
		t.Fatalf("GET devices: %v", err)
	}
	defer respList.Body.Close()
	var list struct {
		Devices []config.DeviceConfig `json:"devices"`
	}
	if err := json.NewDecoder(respList.Body).Decode(&list); err != nil {
		t.Fatalf("decode devices: %v", err)
	}
	for _, d := range list.Devices {
		if d.ID == "meta-dev" {
			if d.VNCServerType != "tightvnc" {
				t.Errorf("list vnc_server_type = %q; want tightvnc", d.VNCServerType)
			}
			return
		}
	}
	t.Fatal("meta-dev not returned by GET /api/v1/devices")
}

// TestValidDeviceIDRequiresLowercaseSlug covers R-10: the route/API check and
// the config validator must agree on the lowercase slug format.
func TestValidDeviceIDRequiresLowercaseSlug(t *testing.T) {
	for _, id := range []string{"lab-rpi", "a", "kiosk-02", "dev_1.x", strings.Repeat("a", 64)} {
		if !validDeviceID(id) {
			t.Errorf("validDeviceID(%q) = false; want true", id)
		}
	}
	for _, id := range []string{"Lab-Rpi", "UPPER", "-leading", ".dot", "_under", "bad/id", "", strings.Repeat("a", 65)} {
		if validDeviceID(id) {
			t.Errorf("validDeviceID(%q) = true; want false", id)
		}
	}
}

// TestDeviceMutationDoesNotLeakReloadError covers R-01: a Mode 1 reload error
// is logged, never serialized into bind_error.
func TestDeviceMutationDoesNotLeakReloadError(t *testing.T) {
	const secret = "internal-listener-detail"

	cfg := config.DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:0"
	cfg.Features.WebUIEnabled = true
	cfg.Security.AuthEnabled = false
	cfg.Devices = nil

	meter := proxy.NewTrafficMeter(false)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	server, err := NewServer(cfg, "", meter, pinger, appLogger, func([]config.DeviceConfig) error {
		return errors.New(secret)
	}, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	defer server.Stop(context.Background())

	addr := "http://" + server.Addr()
	dev := config.DeviceConfig{ID: "leak-check", Name: "Leak Check", Host: "127.0.0.1", Port: 5900, VirtualPort: 5999, Enabled: true}
	body, _ := json.Marshal(dev)
	resp, err := http.Post(addr+"/api/v1/devices", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST device: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if strings.Contains(string(raw), secret) {
		t.Fatalf("internal reload error leaked to the client: %s", raw)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode response %q: %v", raw, err)
	}
	if be, _ := payload["bind_error"].(string); be != "" {
		t.Fatalf("bind_error = %q; want empty (no per-device bind failure)", be)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on activation failure, got %d", resp.StatusCode)
	}
	if _, ok := cfg.FindDevice("leak-check"); ok {
		t.Fatal("activation failure must roll the device back")
	}
}

func TestCollectMetricsNilMeter(t *testing.T) {
	cfg := config.DefaultConfig()
	api := NewAPIHandler(cfg, "", nil, nil, nil, nil, nil, nil, "test")

	// Ensure CollectMetrics does not panic when meter is nil
	metrics := api.CollectMetrics()
	if metrics == nil {
		t.Fatal("expected non-nil metrics map")
	}
	if count, ok := metrics["active_sessions_count"].(int); !ok || count != 0 {
		t.Fatalf("expected active_sessions_count to be 0, got %v", metrics["active_sessions_count"])
	}
}

// TestCollectMetricsBuildAndMode2Fields covers the Phase D contract (§14.11):
// D1b build/runtime identity keys (version, go_version, os, arch) and D10b
// mode2_pending shape plus heap_sys_mb.
func TestCollectMetricsBuildAndMode2Fields(t *testing.T) {
	cfg := config.DefaultConfig()
	api := NewAPIHandler(cfg, "", nil, nil, nil, nil, nil, nil, "test")

	metrics := api.CollectMetrics()

	// D1b: version/go_version/os/arch are always present and non-empty.
	for _, key := range []string{"version", "go_version", "os", "arch"} {
		got, ok := metrics[key].(string)
		if !ok || got == "" {
			t.Errorf("metrics[%q] = %v (%T), want a non-empty string", key, metrics[key], metrics[key])
		}
	}
	// D1b amendment (§14.11): "version" prefers the ldflags-injected
	// APIHandler.version (the value /api/v1/auth/status returns), not the
	// build-info fallback.
	if got := metrics["version"]; got != "test" {
		t.Errorf("metrics[\"version\"] = %v, want %q (ldflags source)", got, "test")
	}
	if got := metrics["os"]; got != runtime.GOOS {
		t.Errorf("metrics[\"os\"] = %v, want %q", got, runtime.GOOS)
	}
	if got := metrics["arch"]; got != runtime.GOARCH {
		t.Errorf("metrics[\"arch\"] = %v, want %q", got, runtime.GOARCH)
	}

	// D10b: without a wired Mode 2 manager the pending pool reports 0/0.
	assertMode2Pending(t, metrics, 0, 0)

	// D10b: heap_sys_mb is present and positive.
	sysMB, ok := metrics["heap_sys_mb"].(float64)
	if !ok || sysMB <= 0 {
		t.Errorf("metrics[\"heap_sys_mb\"] = %v (%T), want a positive float", metrics["heap_sys_mb"], metrics["heap_sys_mb"])
	}

	// D10b: a wired getter is reflected in the payload.
	api.SetMode2PendingGetter(func() (server, viewer int) { return 3, 5 })
	assertMode2Pending(t, api.CollectMetrics(), 3, 5)

	// The wire shape must survive a JSON round-trip (the frontend consumes it).
	data, err := json.Marshal(api.CollectMetrics())
	if err != nil {
		t.Fatalf("marshal metrics: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal metrics: %v", err)
	}
	assertMode2Pending(t, decoded, 3, 5)
}

// assertMode2Pending checks the mode2_pending object shape, accepting both the
// in-process int values and the float64 values produced by JSON decoding.
func assertMode2Pending(t *testing.T, metrics map[string]any, wantServer, wantViewer int) {
	t.Helper()
	raw, ok := metrics["mode2_pending"].(map[string]any)
	if !ok {
		t.Fatalf("metrics[\"mode2_pending\"] = %v (%T), want an object", metrics["mode2_pending"], metrics["mode2_pending"])
	}
	for _, tc := range []struct {
		key  string
		want int
	}{{"server", wantServer}, {"viewer", wantViewer}} {
		var got int
		switch v := raw[tc.key].(type) {
		case int:
			got = v
		case float64:
			got = int(v)
		default:
			t.Errorf("mode2_pending[%q] = %v (%T), want a number", tc.key, raw[tc.key], raw[tc.key])
			continue
		}
		if got != tc.want {
			t.Errorf("mode2_pending[%q] = %d, want %d", tc.key, got, tc.want)
		}
	}
}

// TestCollectMetricsVersionFallback covers the D1b amendment (plan §14.11):
// when no ldflags version was injected, metrics fall back to the
// ReadBuildInfo/"dev" logic instead of reporting an empty string.
func TestCollectMetricsVersionFallback(t *testing.T) {
	cfg := config.DefaultConfig()
	api := NewAPIHandler(cfg, "", nil, nil, nil, nil, nil, nil, "")

	metrics := api.CollectMetrics()
	got, ok := metrics["version"].(string)
	if !ok || got == "" {
		t.Fatalf("metrics[\"version\"] = %v (%T), want a non-empty fallback", metrics["version"], metrics["version"])
	}
	if got != buildVersion() {
		t.Errorf("metrics[\"version\"] = %q, want buildVersion() %q", got, buildVersion())
	}
}

// TestMetricsHistoryEndpoint covers D2b (plan §14.11): GET
// /api/v1/metrics/history returns the locked contract
// {"slot_seconds":60,"slots":1440,"buckets":[...]} with Cache-Control:
// no-store. Buckets are fed through the meter's real SampleTick path (60
// 1 Hz ticks flush one minute bucket) and must come back oldest first.
func TestMetricsHistoryEndpoint(t *testing.T) {
	server, _, meter, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	type historyResp struct {
		SlotSeconds int                     `json:"slot_seconds"`
		Slots       int                     `json:"slots"`
		Buckets     []proxy.BandwidthBucket `json:"buckets"`
	}
	getHistory := func() historyResp {
		t.Helper()
		resp, err := http.Get(addr + "/api/v1/metrics/history")
		if err != nil {
			t.Fatalf("GET /api/v1/metrics/history: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		var hist historyResp
		if err := json.NewDecoder(resp.Body).Decode(&hist); err != nil {
			t.Fatalf("decode history: %v", err)
		}
		return hist
	}

	// Empty ring: the locked constants and an empty (never null) bucket list.
	empty := getHistory()
	if empty.SlotSeconds != 60 {
		t.Errorf("slot_seconds = %d, want 60", empty.SlotSeconds)
	}
	if empty.Slots != 1440 {
		t.Errorf("slots = %d, want 1440", empty.Slots)
	}
	if empty.Buckets == nil {
		t.Error("buckets = null, want [] for an empty ring")
	}
	if len(empty.Buckets) != 0 {
		t.Errorf("buckets = %d entries, want 0 for an empty ring", len(empty.Buckets))
	}

	// Push two 1-minute buckets through the real SampleTick path: 60 ticks at
	// 1 Hz flush the accumulated bytes as one bucket.
	sess := meter.RegisterSession("lab-rpi", "Lab Pi", "mode1", "127.0.0.1:54321", "127.0.0.1:5900", func() {})
	sess.AddRx(1024)
	sess.AddTx(2048)
	for i := 0; i < 60; i++ {
		meter.SampleTick()
	}
	sess.AddRx(512)
	sess.AddTx(256)
	for i := 0; i < 60; i++ {
		meter.SampleTick()
	}

	hist := getHistory()
	if len(hist.Buckets) != 2 {
		t.Fatalf("buckets = %d entries, want 2", len(hist.Buckets))
	}
	// Chronological order (oldest first) and exact accumulated bytes.
	if hist.Buckets[0].RxBytes != 1024 || hist.Buckets[0].TxBytes != 2048 {
		t.Errorf("oldest bucket = {rx:%d tx:%d}, want {rx:1024 tx:2048}",
			hist.Buckets[0].RxBytes, hist.Buckets[0].TxBytes)
	}
	if hist.Buckets[1].RxBytes != 512 || hist.Buckets[1].TxBytes != 256 {
		t.Errorf("newest bucket = {rx:%d tx:%d}, want {rx:512 tx:256}",
			hist.Buckets[1].RxBytes, hist.Buckets[1].TxBytes)
	}
	if hist.Buckets[0].Timestamp > hist.Buckets[1].Timestamp {
		t.Errorf("buckets out of order: %d > %d", hist.Buckets[0].Timestamp, hist.Buckets[1].Timestamp)
	}
	now := time.Now().Unix()
	for i, b := range hist.Buckets {
		if b.Timestamp <= now-300 || b.Timestamp > now {
			t.Errorf("bucket %d timestamp %d outside [%d, %d]", i, b.Timestamp, now-300, now)
		}
	}
}

// TestMetricsHistoryRequiresAuth covers D2b's auth gate: the history endpoint
// is a protected management endpoint (401 without a session, 200 with one).
func TestMetricsHistoryRequiresAuth(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, true)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	// Unauthenticated -> 401.
	resp, err := http.Get(addr + "/api/v1/metrics/history")
	if err != nil {
		t.Fatalf("GET /api/v1/metrics/history: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized without session, got %d", resp.StatusCode)
	}

	// Login -> session cookie -> 200 with no-store.
	goodLogin, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
	respGood, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(goodLogin))
	if err != nil {
		t.Fatalf("POST /api/v1/login: %v", err)
	}
	defer respGood.Body.Close()
	if respGood.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for valid login, got %d", respGood.StatusCode)
	}
	var sessCookie *http.Cookie
	for _, c := range respGood.Cookies() {
		if c.Name == sessionCookieName {
			sessCookie = c
			break
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("expected non-empty session cookie after successful login")
	}

	req, _ := http.NewRequest(http.MethodGet, addr+"/api/v1/metrics/history", nil)
	req.AddCookie(sessCookie)
	respAuthed, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authed GET /api/v1/metrics/history: %v", err)
	}
	defer respAuthed.Body.Close()
	if respAuthed.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK with session cookie, got %d", respAuthed.StatusCode)
	}
	if got := respAuthed.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

// TestTelemetryPayloadOmitsHistory pins the D2b contract clause that the
// 1,440-bucket history must NEVER ride the 1 Hz WebSocket payload
// (BuildTelemetryPayload), even when the ring is full.
func TestTelemetryPayloadOmitsHistory(t *testing.T) {
	cfg := config.DefaultConfig()
	meter := proxy.NewTrafficMeter(true)
	api := NewAPIHandler(cfg, "", meter, nil, nil, nil, nil, nil, "test")

	// Fill the ring through the real SampleTick path.
	sess := meter.RegisterSession("lab-rpi", "Lab Pi", "mode1", "127.0.0.1:54321", "127.0.0.1:5900", func() {})
	sess.AddRx(100)
	sess.AddTx(50)
	for i := 0; i < 60; i++ {
		meter.SampleTick()
	}
	// Sanity: the history endpoint's source really has a bucket.
	if snap := meter.Snapshot(true); len(snap.History24h) != 1 {
		t.Fatalf("ring holds %d buckets, want 1 (test setup broken)", len(snap.History24h))
	}

	payload := api.BuildTelemetryPayload()
	if bytes.Contains(payload, []byte("history_24h")) || bytes.Contains(payload, []byte("buckets")) {
		t.Fatalf("1 Hz WS payload must not contain history buckets: %s", payload)
	}

	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	for _, key := range []string{"history", "history_24h", "buckets"} {
		if _, ok := decoded[key]; ok {
			t.Errorf("payload top level must not contain %q", key)
		}
	}
	if metrics, ok := decoded["metrics"].(map[string]any); ok {
		if _, ok := metrics["history_24h"]; ok {
			t.Error("payload metrics must not contain history_24h")
		}
	}
}

// TestSecurityHeaders covers B2: every hardening header is present on asset
// and API responses, and HSTS is only sent when secure cookies are enabled.
// TestNewServerWiresSessionIdleTimeout covers R-B01: the optional
// security.session_idle_timeout_minutes key reaches the AuthManager.
func TestNewServerWiresSessionIdleTimeout(t *testing.T) {
	server, _, _, _ := setupTestWebServerWithConfig(t, true, func(cfg *config.Config) {
		cfg.Security.SessionIdleTimeoutMinutes = 30
	})
	defer server.Stop(context.Background())

	if got := server.auth.idleTimeout; got != 30*time.Minute {
		t.Fatalf("auth idle timeout = %v, want 30m", got)
	}
}

// TestHeadlessModeDoesNotListen covers E7's headless case: with
// features.webui_enabled=false (Headless Pure Relay), Start opens no listener,
// Addr stays empty (so no HTTP route is reachable), and Stop is clean.
func TestHeadlessModeDoesNotListen(t *testing.T) {
	server, cfg, _, _ := setupTestWebServerWithConfig(t, false, func(cfg *config.Config) {
		cfg.Features.WebUIEnabled = false
	})
	defer server.Stop(context.Background())

	if cfg.Features.WebUIEnabled {
		t.Fatal("test setup did not disable the WebUI")
	}
	if addr := server.Addr(); addr != "" {
		t.Fatalf("headless mode must not listen, got address %q", addr)
	}
	server.mu.Lock()
	listener := server.listener
	started := server.started
	server.mu.Unlock()
	if listener != nil {
		t.Fatalf("headless mode opened a listener: %v", listener.Addr())
	}
	if !started {
		t.Fatal("Start must mark the server started even when the WebUI is disabled")
	}
	if err := server.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestSecurityHeaders(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	// Pin the exact policy: changing it is a deliberate security decision.
	// 'unsafe-inline' must never come back (R-D05 moved the last inline
	// styles to classes in style.css).
	const wantCSP = "default-src 'self'; script-src 'self'; style-src 'self'; " +
		"img-src 'self' data:; connect-src 'self' ws: wss:; " +
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	if contentSecurityPolicy != wantCSP {
		t.Fatalf("contentSecurityPolicy = %q, want %q", contentSecurityPolicy, wantCSP)
	}
	if strings.Contains(contentSecurityPolicy, "unsafe-inline") {
		t.Fatalf("CSP must not allow inline styles or scripts: %q", contentSecurityPolicy)
	}

	want := map[string]string{
		"Content-Security-Policy":    wantCSP,
		"X-Content-Type-Options":     "nosniff",
		"X-Frame-Options":            "DENY",
		"Referrer-Policy":            "no-referrer",
		"Permissions-Policy":         "camera=(), microphone=(), geolocation=()",
		"Cross-Origin-Opener-Policy": "same-origin",
	}
	for _, path := range []string{"/", "/app.js", "/style.css", "/api/v1/auth/status"} {
		resp, err := http.Get(addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		for header, value := range want {
			if got := resp.Header.Get(header); got != value {
				t.Errorf("%s: header %s = %q, want %q", path, header, got, value)
			}
		}
		if got := resp.Header.Get("Strict-Transport-Security"); got != "" {
			t.Errorf("%s: HSTS must be absent without secure cookies, got %q", path, got)
		}
		_ = resp.Body.Close()
	}

	// Secure cookies (i.e. HTTPS deployment) enables HSTS.
	secureServer, _, _, _ := setupTestWebServerWithConfig(t, false, func(cfg *config.Config) {
		cfg.Security.SecureCookies = true
	})
	defer secureServer.Stop(context.Background())
	resp, err := http.Get("http://" + secureServer.Addr() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Strict-Transport-Security"); got != "max-age=63072000" {
		t.Errorf("HSTS = %q, want max-age only (no includeSubDomains)", got)
	}
}

// TestCSPNoInlineStyleConcession covers F52/R-D05: the dashboard markup has no
// inline style attributes, so the CSP can stay at style-src 'self'. Elements
// that start hidden keep their ids and are hidden by the .is-hidden class,
// which the controller overrides through the CSSOM.
func TestCSPNoInlineStyleConcession(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("../../web/dist", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(data)
	}
	html := read("index.html")
	css := read("style.css")

	if n := strings.Count(html, `style="`) + strings.Count(html, "style='"); n != 0 {
		t.Errorf("index.html still has %d inline style attributes", n)
	}
	for _, class := range []string{".is-hidden", ".setup-hint", ".setup-note"} {
		if !strings.Contains(css, class) {
			t.Errorf("style.css is missing %s", class)
		}
	}
	// Every element that used to carry an inline display/font-size style must
	// still exist: the styling moved, the markup did not.
	for _, id := range []string{
		"btn-signin", "btn-account", "btn-logout", "auth-disabled-banner",
		"device-modal", "device-form-error", "login-modal", "login-error",
		"setup-modal", "setup-error", "password-modal", "password-error",
	} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("index.html lost element id=%q", id)
		}
	}
	// The modal manager must not rely on the inline display property being
	// pre-set: it would treat every class-hidden modal as open (R-D05).
	app := read("app.js")
	if !strings.Contains(app, "getComputedStyle(el).display") {
		t.Error("app.js isModalOpen must use the computed display, not el.style.display")
	}
}

// TestAccessControlMiddleware covers B1: allowed and denied source addresses,
// IPv4-mapped IPv6 normalization, and the JSON-vs-text denial bodies.
func TestAccessControlMiddleware(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.AccessControl.Enabled = true
	cfg.AccessControl.AllowedSubnets = []string{"127.0.0.1/32", "::1/128", "10.0.0.0/8"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	h := accessControl(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name       string
		remoteAddr string
		path       string
		want       int
	}{
		{"loopback v4", "127.0.0.1:4444", "/", http.StatusOK},
		{"loopback v6", "[::1]:4444", "/", http.StatusOK},
		{"v4-mapped v6", "[::ffff:127.0.0.1]:4444", "/", http.StatusOK},
		{"allowed subnet", "10.1.2.3:4444", "/api/v1/devices", http.StatusOK},
		{"denied asset", "192.168.1.10:4444", "/", http.StatusForbidden},
		{"denied api", "192.168.1.10:4444", "/api/v1/devices", http.StatusForbidden},
		{"denied v6", "[2001:db8::1]:4444", "/", http.StatusForbidden},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.RemoteAddr = tc.remoteAddr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.want)
		}
		if tc.want == http.StatusForbidden && strings.HasPrefix(tc.path, "/api/") {
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["error"] == "" {
				t.Errorf("%s: expected JSON error envelope, got %q", tc.name, rec.Body.String())
			}
		}
	}

	// Fail closed: enabled ACL with no valid CIDR denies every address.
	failClosed := config.DefaultConfig()
	failClosed.AccessControl.Enabled = true
	failClosed.AccessControl.AllowedSubnets = nil
	h = accessControl(failClosed, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:4444"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("fail-closed ACL: status %d, want 403", rec.Code)
	}

	// Disabled ACL allows every peer.
	disabled := config.DefaultConfig()
	disabled.AccessControl.Enabled = false
	h = accessControl(disabled, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req = httptest.NewRequest(http.MethodGet, "/api/v1/devices", nil)
	req.RemoteAddr = "192.168.1.10:4444"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled ACL: status %d, want 200", rec.Code)
	}
}

// TestAccessControlOnWebUIMux is the integration half of B1: the ACL covers
// static assets, the API and the auth endpoints of the real server, before auth.
func TestAccessControlOnWebUIMux(t *testing.T) {
	t.Run("allowed loopback", func(t *testing.T) {
		server, _, _, _ := setupTestWebServerWithConfig(t, true, func(cfg *config.Config) {
			cfg.AccessControl.Enabled = true
			cfg.AccessControl.AllowedSubnets = []string{"127.0.0.1/32"}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
		defer server.Stop(context.Background())
		addr := "http://" + server.Addr()

		for _, path := range []string{"/", "/app.js", "/api/v1/auth/status"} {
			resp, err := http.Get(addr + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("%s: status %d, want 200 for an allowed peer", path, resp.StatusCode)
			}
		}
		// Protected API: ACL passed, auth rejects -> 401 (not 403).
		resp, err := http.Get(addr + "/api/v1/devices")
		if err != nil {
			t.Fatalf("GET devices: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET devices: status %d, want 401 (ACL allowed, auth denied)", resp.StatusCode)
		}
	})

	t.Run("denied peer fails closed", func(t *testing.T) {
		server, _, _, _ := setupTestWebServerWithConfig(t, true, func(cfg *config.Config) {
			cfg.AccessControl.Enabled = true
			// No Validate() runs here, so allowedNets stays empty and the
			// runtime backstop must fail closed for every peer.
			cfg.AccessControl.AllowedSubnets = []string{"10.0.0.0/8"}
		})
		defer server.Stop(context.Background())

		for _, path := range []string{"/", "/app.js", "/style.css", "/api/v1/auth/status", "/api/v1/login", "/api/v1/devices", "/api/v1/ws/telemetry"} {
			resp, err := http.Get("http://" + server.Addr() + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s: status %d, want 403 (ACL must cover the whole mux)", path, resp.StatusCode)
			}
			// securityHeaders is the outermost middleware: even a denial
			// carries the hardening headers (B2).
			if got := resp.Header.Get("Content-Security-Policy"); got != contentSecurityPolicy {
				t.Errorf("%s: CSP = %q on ACL denial, want %q", path, got, contentSecurityPolicy)
			}
			// R-B06: ACL denials on the API must still be uncacheable.
			if strings.HasPrefix(path, "/api/") {
				if got := resp.Header.Get("Cache-Control"); got != "no-store" {
					t.Errorf("%s: Cache-Control = %q, want no-store on ACL denial", path, got)
				}
			}
		}
	})
}

// TestCrossOriginGuard covers B3: cross-origin state-changing requests are
// rejected while curl-style requests (no Origin/Referer) keep working.
func TestCrossOriginGuard(t *testing.T) {
	h := crossOriginGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	cases := []struct {
		name    string
		method  string
		origin  string
		referer string
		want    int
	}{
		{"curl no headers", http.MethodPost, "", "", http.StatusNoContent},
		{"same origin", http.MethodPost, "http://relay.local:8080", "", http.StatusNoContent},
		{"cross origin", http.MethodPost, "http://evil.example", "", http.StatusForbidden},
		{"null origin", http.MethodPost, "null", "", http.StatusForbidden},
		{"cross referer", http.MethodPost, "", "http://evil.example/x", http.StatusForbidden},
		{"same referer", http.MethodPost, "", "http://relay.local:8080/x", http.StatusNoContent},
		{"get is exempt", http.MethodGet, "http://evil.example", "", http.StatusNoContent},
		{"delete cross origin", http.MethodDelete, "http://evil.example", "", http.StatusForbidden},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://relay.local:8080/api/v1/login", nil)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.referer != "" {
			req.Header.Set("Referer", tc.referer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}

// TestLoginRejectsCrossOrigin is the integration half of B3.
func TestLoginRejectsCrossOrigin(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	body, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
	req, _ := http.NewRequest(http.MethodPost, addr+"/api/v1/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin login: status %d, want 403", resp.StatusCode)
	}

	// curl compatibility: no Origin/Referer still logs in.
	respCurl, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST login (curl-like): %v", err)
	}
	defer respCurl.Body.Close()
	if respCurl.StatusCode != http.StatusOK {
		t.Fatalf("curl-like login: status %d, want 200", respCurl.StatusCode)
	}
	// The session cookie is the CSRF backstop: HttpOnly + SameSite=Strict.
	cookie := sessionCookieFor(t, respCurl.Cookies())
	if cookie == nil {
		t.Fatal("login returned no session cookie")
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie SameSite = %v, want Strict", cookie.SameSite)
	}
	if !cookie.HttpOnly {
		t.Error("session cookie must be HttpOnly")
	}
}

// newAuthServerWithConfigFile builds a server with a real config directory so
// auth.json can be written, with the admin password "secret123".
func newAuthServerWithConfigFile(t *testing.T) (*Server, string) {
	t.Helper()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Server.WebBind = "127.0.0.1:0"
	cfg.Features.WebUIEnabled = true
	cfg.Security.AuthEnabled = true
	cfg.Security.Username = "admin"
	hash, err := bcrypt.GenerateFromPassword([]byte("secret123"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("generate hash: %v", err)
	}
	cfg.Security.PasswordHash = string(hash)
	cfg.Devices = nil

	meter := proxy.NewTrafficMeter(false)
	appLogger, err := logger.New(cfg.Logging, io.Discard)
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	pinger := telemetry.NewPinger(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	configPath := filepath.Join(dir, "config.yaml")
	server, err := NewServer(cfg, configPath, meter, pinger, appLogger, nil, "test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop(context.Background()) })
	return server, dir
}

func sessionCookieFor(t *testing.T, cookies []*http.Cookie) *http.Cookie {
	t.Helper()
	for _, c := range cookies {
		if c.Name == sessionCookieName || c.Name == secureSessionCookieName {
			return c
		}
	}
	return nil
}

// loginCookie performs a login and returns the session cookie.
func loginCookie(t *testing.T, addr, user, pass string) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	resp, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login %q: status %d, want 200", user, resp.StatusCode)
	}
	c := sessionCookieFor(t, resp.Cookies())
	if c == nil {
		t.Fatal("login returned no session cookie")
	}
	return c
}

// TestPasswordChangeEndpoint covers B5 end to end: typed 400s, atomic rewrite,
// other-session revocation and old-password invalidation.
func TestPasswordChangeEndpoint(t *testing.T) {
	useFastBcrypt(t)
	server, dir := newAuthServerWithConfigFile(t)
	addr := "http://" + server.Addr()

	current := loginCookie(t, addr, "admin", "secret123")
	other := loginCookie(t, addr, "admin", "secret123")

	change := func(cookie *http.Cookie, cur, next string) *http.Response {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"current_password": cur, "new_password": next})
		req, _ := http.NewRequest(http.MethodPost, addr+"/api/v1/auth/password", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST password: %v", err)
		}
		return resp
	}

	// Wrong current password: typed 400.
	resp := change(current, "wrong-password", "a-brand-new-passphrase")
	var payload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || payload["code"] != "invalid_current_password" {
		t.Fatalf("wrong current: status %d code %v", resp.StatusCode, payload["code"])
	}

	// Policy failure: 400, no bcrypt text.
	resp = change(current, "secret123", "short")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("weak password: status %d, want 400", resp.StatusCode)
	}
	if strings.Contains(string(raw), "$2") {
		t.Fatalf("bcrypt text leaked: %s", raw)
	}
	if !strings.Contains(string(raw), "invalid_password") {
		t.Fatalf("expected invalid_password code, got %s", raw)
	}

	// Success.
	resp = change(current, "secret123", "a-brand-new-passphrase")
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid change: status %d, want 200", resp.StatusCode)
	}

	info, err := os.Stat(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatalf("stat auth.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("auth.json mode = %04o, want 0600", perm)
	}

	authed := func(c *http.Cookie) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, addr+"/api/v1/devices", nil)
		req.AddCookie(c)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET devices: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := authed(current); got != http.StatusOK {
		t.Fatalf("current session: status %d, want 200 (must stay valid)", got)
	}
	if got := authed(other); got != http.StatusUnauthorized {
		t.Fatalf("other session: status %d, want 401 (must be revoked)", got)
	}

	// Old password is dead, the new one works.
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret123"})
	respOld, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST login old: %v", err)
	}
	_ = respOld.Body.Close()
	if respOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password: status %d, want 401", respOld.StatusCode)
	}
	_ = loginCookie(t, addr, "admin", "a-brand-new-passphrase")
}

// TestPasswordChangeEndpointRateLimited covers R-B09: wrong current passwords
// are gated by the login limiter, so a stolen session cannot brute-force the
// current password at bcrypt speed.
func TestPasswordChangeEndpointRateLimited(t *testing.T) {
	useFastBcrypt(t)
	server, _ := newAuthServerWithConfigFile(t)
	server.api.limiter.baseDelay = 25 * time.Millisecond
	addr := "http://" + server.Addr()
	cookie := loginCookie(t, addr, "admin", "secret123")

	change := func(current, newPass string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{
			"current_password": current,
			"new_password":     newPass,
		})
		req, _ := http.NewRequest(http.MethodPost, addr+"/api/v1/auth/password", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST password: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Three wrong guesses arm the progressive-delay gate.
	for i := 0; i < 3; i++ {
		if got := change("wrong-password", "a-brand-new-passphrase"); got != http.StatusBadRequest {
			t.Fatalf("attempt %d: status %d, want 400", i+1, got)
		}
	}
	if got := change("wrong-password", "a-brand-new-passphrase"); got != http.StatusTooManyRequests {
		t.Fatalf("after 3 failures: status %d, want 429 from the limiter", got)
	}
	// After the advertised retry window the correct current password must be
	// accepted (the old limiter blocked it for the full 5-minute window).
	time.Sleep(2*25*time.Millisecond + 10*time.Millisecond)
	if got := change("secret123", "a-brand-new-passphrase"); got != http.StatusOK {
		t.Fatalf("after delay expiry with correct password: status %d, want 200", got)
	}
}

func TestLoginTrimsUsernameWhitespace(t *testing.T) {
	useFastBcrypt(t)
	server, _ := newAuthServerWithConfigFile(t)
	addr := "http://" + server.Addr()

	if c := loginCookie(t, addr, "  admin  ", "secret123"); c == nil {
		t.Fatal("login with padded username must succeed")
	}
}

func postLogin(addr, user, pass string) (*http.Response, error) {
	body, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	return http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(body))
}

// TestLoginProgressiveDelayExpiresAndCorrectPasswordSucceeds covers the
// correct-password-429 fix: the progressive delay expires after Retry-After,
// and a correct password is accepted instead of staying blocked for the
// 5-minute failure window.
func TestLoginProgressiveDelayExpiresAndCorrectPasswordSucceeds(t *testing.T) {
	useFastBcrypt(t)
	server, _ := newAuthServerWithConfigFile(t)
	server.api.limiter.baseDelay = 40 * time.Millisecond
	addr := "http://" + server.Addr()

	for i := 0; i < progressiveDelayThreshold; i++ {
		resp, err := postLogin(addr, "admin", "wrong-password")
		if err != nil {
			t.Fatalf("bad login %d: %v", i+1, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad login %d: status %d, want 401", i+1, resp.StatusCode)
		}
	}

	// Immediately after 3 failures the gate rejects even the correct password.
	for _, pass := range []string{"wrong-password", "secret123"} {
		resp, err := postLogin(addr, "admin", pass)
		if err != nil {
			t.Fatalf("throttled login: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("before delay expiry (%q): status %d, want 429", pass, resp.StatusCode)
		}
		if resp.Header.Get("Retry-After") == "" {
			t.Fatal("throttled response must include Retry-After")
		}
	}

	// After the delay expires the correct password works and clears state.
	time.Sleep(2*40*time.Millisecond + 10*time.Millisecond)
	resp, err := postLogin(addr, "admin", "secret123")
	if err != nil {
		t.Fatalf("post-delay login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after delay expiry: status %d, want 200", resp.StatusCode)
	}
	if sessionCookieFor(t, resp.Cookies()) == nil {
		t.Fatal("post-delay login returned no session cookie")
	}
}

// TestLoginLockoutReachableAfterDelayWaits proves the 15-minute lockout is no
// longer unreachable behind an always-on delay gate: attempts proceed after
// each wait and the 5th failure locks the account.
func TestLoginLockoutReachableAfterDelayWaits(t *testing.T) {
	useFastBcrypt(t)
	server, _ := newAuthServerWithConfigFile(t)
	server.api.limiter.baseDelay = 30 * time.Millisecond
	addr := "http://" + server.Addr()

	for i := 0; i < progressiveDelayThreshold; i++ {
		resp, err := postLogin(addr, "admin", "wrong-password")
		if err != nil {
			t.Fatalf("bad login %d: %v", i+1, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad login %d: status %d, want 401", i+1, resp.StatusCode)
		}
	}

	// 4th attempt before the first delay expires is throttled.
	resp, err := postLogin(addr, "admin", "wrong-password")
	if err != nil {
		t.Fatalf("throttled 4th: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("4th attempt before wait: status %d, want 429", resp.StatusCode)
	}

	time.Sleep(2*30*time.Millisecond + 10*time.Millisecond)
	resp, err = postLogin(addr, "admin", "wrong-password")
	if err != nil {
		t.Fatalf("4th after wait: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("4th attempt after first wait: status %d, want 401", resp.StatusCode)
	}

	// The 5th attempt is delayed again (doubled) before it can be counted.
	resp, err = postLogin(addr, "admin", "wrong-password")
	if err != nil {
		t.Fatalf("throttled 5th: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("5th attempt before second wait: status %d, want 429", resp.StatusCode)
	}

	time.Sleep(3*30*time.Millisecond + 10*time.Millisecond)
	resp, err = postLogin(addr, "admin", "wrong-password")
	if err != nil {
		t.Fatalf("5th after wait: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("5th failure: status %d, want 429 lockout", resp.StatusCode)
	}

	// Once locked, even the correct password is rejected until lockout expiry.
	resp, err = postLogin(addr, "admin", "secret123")
	if err != nil {
		t.Fatalf("locked correct login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct password during lockout: status %d, want 429", resp.StatusCode)
	}
}

// TestSessionExtraSegmentDeleteAudits covers R-C03: a DELETE with extra path
// segments keeps the 404 answer but is still recorded in the audit ring
// (the {id} pattern cannot match, so it must not bypass disconnectSession).
func TestSessionExtraSegmentDeleteAudits(t *testing.T) {
	server, _, _, _ := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	req, err := http.NewRequest(http.MethodDelete, addr+"/api/v1/sessions/extra/segment", nil)
	if err != nil {
		t.Fatalf("build DELETE: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}

	entries := server.api.audit.Snapshot()
	for _, entry := range entries {
		if entry.Action == "session_disconnect" && entry.Target == "extra/segment" && entry.Outcome == "not_found" {
			return
		}
	}
	t.Fatalf("missing session_disconnect/extra/segment/not_found audit entry: %+v", entries)
}

// TestAuditRing covers B10: fixed-capacity overwrite, bounded fields, and the
// authenticated /api/v1/audit endpoint recording login outcomes.
func TestAuditRing(t *testing.T) {
	ring := newAuditRing()
	if got := ring.Len(); got != 0 {
		t.Fatalf("new ring Len = %d", got)
	}
	for i := 0; i < auditRingSize+44; i++ {
		ring.Record("10.0.0.1", "device_add", fmt.Sprintf("dev-%d", i), "success")
	}
	if got := ring.Len(); got != auditRingSize {
		t.Fatalf("Len = %d, want %d", got, auditRingSize)
	}
	entries := ring.Snapshot()
	if len(entries) != auditRingSize {
		t.Fatalf("Snapshot len = %d", len(entries))
	}
	// Oldest 44 were overwritten; the oldest retained entry is dev-44.
	if entries[0].Target != "dev-44" {
		t.Fatalf("oldest entry = %q, want dev-44", entries[0].Target)
	}
	if entries[len(entries)-1].Target != fmt.Sprintf("dev-%d", auditRingSize+43) {
		t.Fatalf("newest entry = %q", entries[len(entries)-1].Target)
	}

	// Field caps and control-character stripping.
	ring.Record("192.0.2.1", "a\x1b[31mb", strings.Repeat("t", 1000), strings.Repeat("o", 1000))
	last := ring.Snapshot()[ring.Len()-1]
	if len(last.Target) > auditMaxTarget || len(last.Outcome) > auditMaxOutcome {
		t.Fatalf("fields not bounded: %d %d", len(last.Target), len(last.Outcome))
	}
	if strings.Contains(last.Action, "\x1b") {
		t.Fatal("control characters must be stripped")
	}
	if last.ActorIP != "192.0.2.1" {
		t.Fatalf("actor_ip = %q", last.ActorIP)
	}
}

// TestAuditEndpointRecordsLogins is the live half of B10.
func TestAuditEndpointRecordsLogins(t *testing.T) {
	useFastBcrypt(t)
	server, _ := newAuthServerWithConfigFile(t)
	addr := "http://" + server.Addr()

	// One failed login, then one success.
	bad, _ := json.Marshal(map[string]string{"username": "admin", "password": "wrong"})
	respBad, err := http.Post(addr+"/api/v1/login", "application/json", bytes.NewReader(bad))
	if err != nil {
		t.Fatalf("POST bad login: %v", err)
	}
	_ = respBad.Body.Close()

	sess := loginCookie(t, addr, "admin", "secret123")

	// A device mutation must be audited too.
	devBody, _ := json.Marshal(config.DeviceConfig{
		ID: "audit-dev", Name: "Audit Dev", Host: "127.0.0.1", Port: 5900, VirtualPort: 5991, Enabled: true,
	})
	reqDev, _ := http.NewRequest(http.MethodPost, addr+"/api/v1/devices", bytes.NewReader(devBody))
	reqDev.Header.Set("Content-Type", "application/json")
	reqDev.AddCookie(sess)
	respDev, err := http.DefaultClient.Do(reqDev)
	if err != nil {
		t.Fatalf("POST device: %v", err)
	}
	_ = respDev.Body.Close()
	if respDev.StatusCode != http.StatusCreated {
		t.Fatalf("POST device: status %d, want 201", respDev.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, addr+"/api/v1/audit", nil)
	req.AddCookie(sess)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET audit: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET audit: status %d", resp.StatusCode)
	}
	var payload struct {
		Entries  []AuditEntry `json:"entries"`
		Capacity int          `json:"capacity"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	if payload.Capacity != auditRingSize {
		t.Fatalf("capacity = %d, want %d", payload.Capacity, auditRingSize)
	}

	outcomes := map[string]bool{}
	deviceAudited := false
	for _, e := range payload.Entries {
		if e.Action == "login" {
			outcomes[e.Outcome] = true
		}
		if e.Action == "device_add" && e.Target == "audit-dev" && e.Outcome == "success" {
			deviceAudited = true
		}
	}
	if !outcomes["success"] || !outcomes["failure"] {
		t.Fatalf("expected login success and failure audit entries, got %v", outcomes)
	}
	if !deviceAudited {
		t.Fatal("expected a device_add success audit entry")
	}
}

// TestConnLimiterCeiling covers B11: the listener closes excess connections and
// reports them instead of growing without bound.
func TestConnLimiterCeiling(t *testing.T) {
	limiter := newConnLimiter(2)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	wrapped := limiter.Wrap(ln)
	t.Cleanup(func() { _ = wrapped.Close() })

	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := wrapped.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	addr := ln.Addr().String()
	dial := func() net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return c
	}

	client1 := dial()
	defer client1.Close()
	server1 := <-accepted
	defer server1.Close()

	client2 := dial()
	defer client2.Close()
	server2 := <-accepted
	defer server2.Close()

	if stats := limiter.Stats(); stats.Active != 2 || stats.Limit != 2 {
		t.Fatalf("stats = %+v, want 2 active of 2", stats)
	}

	// Third connection is accepted by the kernel, then closed by the limiter.
	client3 := dial()
	defer client3.Close()
	_ = client3.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client3.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected the over-limit connection to be closed")
	}
	if got := limiter.Stats().Rejected; got != 1 {
		t.Fatalf("Rejected = %d, want 1", got)
	}

	// Releasing a server-side connection frees a slot for the next one.
	_ = server1.Close()
	deadline := time.Now().Add(2 * time.Second)
	for limiter.Stats().Active != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	client4 := dial()
	defer client4.Close()
	select {
	case server4 := <-accepted:
		_ = server4.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("expected a new connection after a slot was released")
	}
}

// TestSecurityUIMarkers covers B4b/B5's frontend half without a JS test runner
// (DEC8 keeps node:test for Phase D): the auth-disabled banner, the account
// entry point and the change-password modal must exist and be wired.
func TestSecurityUIMarkers(t *testing.T) {
	htmlData, err := os.ReadFile("../../web/dist/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(htmlData)

	// C10/DEC1: the dashboard is three ES modules loaded directly by
	// index.html - no bundler and no build step.
	js := ""
	for _, name := range []string{"app.js", "util.js", "api.js"} {
		data, err := os.ReadFile(filepath.Join("../../web/dist", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		js += string(data)
	}

	for _, marker := range []string{
		`id="auth-disabled-banner"`,
		`id="auth-banner-title"`,
		`id="btn-account"`,
		`id="password-modal"`,
		`id="password-form"`,
		`minlength="10"`,
		`maxlength="72"`,
		`<script type="module" src="/app.js"></script>`,
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("index.html is missing %s", marker)
		}
	}
	for _, marker := range []string{
		"updateAuthPosture",
		"/api/v1/auth/password",
		"isLoopbackHost",
		"passwordByteLength",
		"secure_cookies",
		"setUnauthorizedHandler",
		"export function formatBytes",
		"export async function apiFetch",
	} {
		if !strings.Contains(js, marker) {
			t.Errorf("frontend modules are missing %s", marker)
		}
	}
}

// TestResetCountersScopes covers D5b (plan §14.11): POST
// /api/v1/system/reset-counters accepts ?scope=all|traffic|logs with "all" as
// the default (the legacy traffic+logs behavior), echoes the applied scope,
// records it in the audit ring, and rejects unknown scopes with a JSON 400
// without resetting anything.
func TestResetCountersScopes(t *testing.T) {
	server, _, meter, appLogger := setupTestWebServer(t, false)
	defer server.Stop(context.Background())
	addr := "http://" + server.Addr()

	const probeRx, probeTx = 4096, 8192

	// seedState puts a non-zero cumulative meter reading and a marked log-ring
	// entry in place, so each scope's effect can be observed independently.
	// It first zeroes both stores so every case starts from the same baseline
	// (the meter's cumulative counters would otherwise accumulate across cases).
	seedState := func() {
		meter.ResetCounters()
		appLogger.Reset()
		sess := meter.RegisterSession("lab-rpi", "Lab Pi", "mode1", "127.0.0.1:54321", "127.0.0.1:5900", func() {})
		if sess == nil {
			t.Fatal("RegisterSession returned nil")
		}
		sess.AddRx(probeRx)
		sess.AddTx(probeTx)
		slog.New(appLogger).Info("d5b-scope-probe")
	}

	cumulative := func() (rx, tx uint64) {
		snap := meter.Snapshot(false)
		return snap.TotalCumulativeRx, snap.TotalCumulativeTx
	}
	ringHasProbe := func() bool {
		for _, e := range appLogger.Entries() {
			if strings.Contains(e.Formatted, "d5b-scope-probe") {
				return true
			}
		}
		return false
	}

	postScope := func(scope string) *http.Response {
		t.Helper()
		url := addr + "/api/v1/system/reset-counters"
		if scope != "" {
			url += "?scope=" + scope
		}
		resp, err := http.Post(url, "application/json", nil)
		if err != nil {
			t.Fatalf("POST %s: %v", url, err)
		}
		return resp
	}

	cases := []struct {
		scope     string
		wantScope string
		wantMeter bool // true: the meter must be zeroed
		wantRing  bool // true: the log ring must be cleared
	}{
		{"", "all", true, true},             // default = legacy traffic+logs
		{"traffic", "traffic", true, false}, // meter only, ring untouched
		{"logs", "logs", false, true},       // ring only, meter untouched
	}
	for _, tc := range cases {
		seedState()
		resp := postScope(tc.scope)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("scope=%q: status %d, want 200", tc.scope, resp.StatusCode)
		}
		var body struct {
			OK    bool   `json:"ok"`
			Scope string `json:"scope"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("scope=%q: decode reset response: %v", tc.scope, err)
		}
		resp.Body.Close()
		if !body.OK || body.Scope != tc.wantScope {
			t.Fatalf("scope=%q: response ok=%v scope=%q, want ok=true scope=%q",
				tc.scope, body.OK, body.Scope, tc.wantScope)
		}
		rx, tx := cumulative()
		if tc.wantMeter && (rx != 0 || tx != 0) {
			t.Fatalf("scope=%q: meter not reset (rx=%d tx=%d)", tc.scope, rx, tx)
		}
		if !tc.wantMeter && (rx != probeRx || tx != probeTx) {
			t.Fatalf("scope=%q: meter must stay untouched, got rx=%d tx=%d", tc.scope, rx, tx)
		}
		if tc.wantRing && len(appLogger.Entries()) != 0 {
			t.Fatalf("scope=%q: log ring not cleared (%d entries)", tc.scope, len(appLogger.Entries()))
		}
		if !tc.wantRing && !ringHasProbe() {
			t.Fatalf("scope=%q: log ring must stay untouched (probe entry missing)", tc.scope)
		}
	}

	// Unknown scope: JSON 400, nothing reset.
	seedState()
	resp := postScope("bogus")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("scope=bogus: status %d, want 400", resp.StatusCode)
	}
	var errBody map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&errBody); err != nil {
		t.Fatalf("scope=bogus: decode error body: %v", err)
	}
	resp.Body.Close()
	if errBody["error"] == "" {
		t.Fatalf("scope=bogus: expected JSON error envelope, got %v", errBody)
	}
	if rx, tx := cumulative(); rx != probeRx || tx != probeTx {
		t.Fatalf("scope=bogus: meter must stay untouched, got rx=%d tx=%d", rx, tx)
	}
	if !ringHasProbe() {
		t.Fatal("scope=bogus: log ring must stay untouched (probe entry missing)")
	}

	// The audit ring records the scope of every successful reset, in order.
	respAudit, err := http.Get(addr + "/api/v1/audit")
	if err != nil {
		t.Fatalf("GET /api/v1/audit: %v", err)
	}
	defer respAudit.Body.Close()
	var audit struct {
		Entries []AuditEntry `json:"entries"`
	}
	if err := json.NewDecoder(respAudit.Body).Decode(&audit); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	var targets []string
	for _, e := range audit.Entries {
		if e.Action == "reset_counters" {
			targets = append(targets, e.Target)
		}
	}
	wantTargets := []string{"all", "traffic", "logs"}
	if len(targets) != len(wantTargets) {
		t.Fatalf("audit reset_counters targets = %v, want %v", targets, wantTargets)
	}
	for i := range wantTargets {
		if targets[i] != wantTargets[i] {
			t.Fatalf("audit reset_counters targets = %v, want %v", targets, wantTargets)
		}
	}
}

// TestAccessibilityResponsiveAndToastMarkers covers D7/D8/D12's frontend half
// without a browser test runner (DEC8 keeps the visual matrix manual): dialog
// semantics, live regions, reduced-motion/breakpoint CSS and the bounded toast
// stack must stay present in the embedded assets.
func TestAccessibilityResponsiveAndToastMarkers(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("../../web/dist", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(data)
	}
	html := read("index.html")
	css := read("style.css")
	app := read("app.js")
	util := read("util.js")

	for _, marker := range []string{
		// D7: dialog semantics, captions, keyboard affordances.
		`role="dialog"`,
		`aria-modal="true"`,
		`aria-labelledby="device-modal-title"`,
		`aria-labelledby="login-modal-title"`,
		`aria-labelledby="password-modal-title"`,
		`<caption class="sr-only">`,
		`class="skip-link"`,
		`id="btn-signin"`,
		// D12: favicon and meta description.
		`rel="icon"`,
		`name="description"`,
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("index.html is missing %s", marker)
		}
	}

	for _, marker := range []string{
		// D7
		`:focus-visible`,
		`@media (prefers-reduced-motion: reduce)`,
		`.sr-only`,
		// D8
		`@media (max-width: 1024px)`,
		`@media (max-width: 640px)`,
		`.scroll-hint`,
	} {
		if !strings.Contains(css, marker) {
			t.Errorf("style.css is missing %s", marker)
		}
	}

	for _, marker := range []string{
		`aria-live`,
		`planToastStack`,
		`MAX_VISIBLE_TOASTS`,
		`modalStack`,
		`event.key === 'Escape'`,
	} {
		if !strings.Contains(app, marker) {
			t.Errorf("app.js is missing %s", marker)
		}
	}
	for _, marker := range []string{`planToastStack`, `MAX_VISIBLE_TOASTS`} {
		if !strings.Contains(util, marker) {
			t.Errorf("util.js is missing %s", marker)
		}
	}
}

// TestPhaseDUIMetricsMarkers covers the frontend half of D1/D5/D10 without a
// browser: the hardcoded version/arch labels are gone, the metrics and
// bind-error hooks exist, and each destructive action sends its own reset
// scope. The pure helper logic is covered by node:test in web/test/.
func TestPhaseDUIMetricsMarkers(t *testing.T) {
	htmlData, err := os.ReadFile("../../web/dist/index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(htmlData)

	for _, marker := range []string{
		`id="relay-version">unknown<`,
		`id="stat-arch-info">unknown<`,
		`id="stat-go-version"`,
		`id="stat-heap-sys"`,
		`id="stat-ws-clients"`,
		`id="stat-mode2-pending"`,
		`id="stat-admission-rejects"`,
		`id="stat-splice-directions"`,
		`id="stat-splice-fallbacks"`,
		`id="bind-error-banner"`,
		`id="bind-error-dismiss"`,
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("index.html is missing %s", marker)
		}
	}
	for _, stale := range []string{"v0.1.0-alpha", "ARMv7 / Linux"} {
		if strings.Contains(html, stale) {
			t.Errorf("index.html still hardcodes %q", stale)
		}
	}

	appData, err := os.ReadFile("../../web/dist/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	app := string(appData)
	for _, marker := range []string{
		"function applyMetrics",
		"function applyRuntimeInfo",
		"function fetchMetricsSnapshot",
		"function updateBindErrorBanner",
		"/api/v1/system/reset-counters?scope=traffic",
		"/api/v1/system/reset-counters?scope=logs",
	} {
		if !strings.Contains(app, marker) {
			t.Errorf("app.js is missing %s", marker)
		}
	}

	utilData, err := os.ReadFile("../../web/dist/util.js")
	if err != nil {
		t.Fatalf("read util.js: %v", err)
	}
	util := string(utilData)
	for _, marker := range []string{
		"export function bindErrorSignature",
		"export function shortID",
		"export function isReverseOnlyMode2",
	} {
		if !strings.Contains(util, marker) {
			t.Errorf("util.js is missing %s", marker)
		}
	}
}
