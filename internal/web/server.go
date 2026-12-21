package web

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
	webassets "github.com/milkboyinchina/microvnc-relay/web"
)

// maxHTTPConnections bounds concurrent WebUI HTTP connections (plan B11).
// Excess accepted sockets are closed immediately and counted.
const maxHTTPConnections = 256

// Server coordinates the embedded WebUI, REST API, and WebSocket streaming telemetry hub.
type Server struct {
	cfg         *config.Config
	configPath  string
	httpServer  *http.Server
	listener    net.Listener
	api         *APIHandler
	auth        *AuthManager
	wsHub       *WSHub
	connLimiter *connLimiter
	stopCh      chan struct{}
	wg          sync.WaitGroup
	mu          sync.Mutex
	started     bool
	stopped     bool
}

// NewServer initializes the HTTP Server, AuthManager, WSHub, and REST API handlers.
func NewServer(
	cfg *config.Config,
	configPath string,
	meter *proxy.TrafficMeter,
	pinger *telemetry.Pinger,
	appLogger *logger.Logger,
	mode1Reloader func([]config.DeviceConfig) error,
	version string,
) (*Server, error) {
	auth := NewAuthManager(cfg, configPath)
	// B9: optional sliding idle timeout. Zero (default) keeps only the
	// absolute session_timeout_minutes expiry.
	if minutes := cfg.Security.SessionIdleTimeoutMinutes; minutes > 0 {
		auth.SetSessionIdleTimeout(time.Duration(minutes) * time.Minute)
	}
	wsHub := NewWSHub()
	wsHub.SetMaxClients(cfg.ConnectionLimits.MaxWSClients)

	connLimiter := newConnLimiter(maxHTTPConnections)

	api := NewAPIHandler(
		cfg,
		configPath,
		meter,
		pinger,
		appLogger,
		auth,
		wsHub,
		mode1Reloader,
		version,
	)
	api.SetConnStatsGetter(connLimiter.Stats)

	mux := http.NewServeMux()
	api.RegisterRoutes(mux)
	mountDebugBridge(mux)

	// Mount embedded WebUI static assets
	distFS, err := fs.Sub(webassets.DistFS, "dist")
	if err != nil {
		return nil, fmt.Errorf("mount embedded dist filesystem: %w", err)
	}
	fileServer := http.FileServer(http.FS(distFS))

	// Serve index.html and static files at root
	mux.Handle("/", fileServer)

	// Middleware order, outermost first:
	//   security headers  -> applies to every response, including denials
	//   no-store (API)    -> API/auth responses are never cached, even when
	//                        the ACL below denies them (R-B06)
	//   access control    -> before auth/bcrypt, covers assets + API + WS (B1)
	//   cross-origin gate -> rejects state-changing cross-site requests (B3)
	handler := securityHeaders(cfg.Security.SecureCookies,
		noStoreAPI(accessControl(cfg,
			crossOriginGuard(mux))))

	httpServer := &http.Server{
		Addr:              cfg.Server.WebBind,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state == http.StateNew {
				// Snapshot per connection: SIGHUP can swap limits concurrently.
				limits := cfg.Runtime().Limits
				// The listener wraps conns to enforce the connection ceiling;
				// socket options need the underlying *net.TCPConn.
				if lc, ok := conn.(*limitedConn); ok {
					conn = lc.Conn
				}
				proxy.ConfigureTCPConn(conn, limits.TCPKeepAliveSec, limits.TCPUserTimeoutSec)
			}
		},
	}

	return &Server{
		cfg:         cfg,
		configPath:  configPath,
		httpServer:  httpServer,
		api:         api,
		auth:        auth,
		wsHub:       wsHub,
		connLimiter: connLimiter,
		stopCh:      make(chan struct{}),
	}, nil
}

// contentSecurityPolicy is the strict policy for the embedded dashboard. The
// single 'unsafe-inline' style concession covers inline style attributes until
// they move to classes (finding F52, plan D7).
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"connect-src 'self' ws: wss:; " +
	"frame-ancestors 'none'; " +
	"base-uri 'none'; " +
	"form-action 'self'"

// securityHeaders adds browser hardening headers to every response (plan B2).
// HSTS is only sent when secure cookies are enabled, i.e. when the operator has
// declared that the WebUI is served over HTTPS.
func securityHeaders(secureCookies bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if secureCookies {
			// The plan (§4.7) specifies max-age only; includeSubDomains is
			// deliberately omitted so a relay deployment cannot force HSTS
			// onto unrelated sibling hosts.
			h.Set("Strict-Transport-Security", "max-age=63072000")
		}
		next.ServeHTTP(w, r)
	})
}

// accessControl enforces access_control.allowed_subnets on the whole WebUI
// mux: static assets, auth, API and the WebSocket upgrade. It runs before any
// auth/bcrypt work so disallowed peers cost nothing (plan B1, DEC2).
//
// IsIPAllowed takes the config read lock internally and fails closed when the
// ACL is enabled without valid CIDRs, so this stays race-free across SIGHUP.
// Reverse proxies must preserve the real source address; X-Forwarded-For is
// deliberately not trusted.
func accessControl(cfg *config.Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIPAddr(r)
		if cfg.IsIPAllowed(ip) {
			next.ServeHTTP(w, r)
			return
		}

		clientIP := ExtractClientIP(r)
		slog.Warn("WebUI connection denied by access control", "ip", clientIP, "path", r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusForbidden, "Forbidden")
			return
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
	})
}

// crossOriginGuard rejects state-changing requests whose Origin (or, when
// absent, Referer) does not match the request host (plan B3, DEC7). Requests
// with neither header - curl, scripts, the Gate 0 harness - are allowed and
// rely on the session cookie plus SameSite=Strict.
func crossOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
			if !sameOriginRequest(r) {
				writeError(w, http.StatusForbidden, "cross-origin request rejected")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// sameOriginRequest compares the Origin/Referer host with the request Host.
// The URL "null" origin (sandboxed iframe) parses to an empty host and is
// rejected.
func sameOriginRequest(r *http.Request) bool {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		u, err := url.Parse(ref)
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
	}
	return true
}

// ConnStats is a snapshot of the WebUI HTTP connection limiter.
type ConnStats struct {
	Limit    int    `json:"limit"`
	Active   int64  `json:"active"`
	Accepted uint64 `json:"accepted"`
	Rejected uint64 `json:"rejected"`
}

// connLimiter bounds concurrent HTTP connections. It is a fixed-capacity
// semaphore: excess accepted sockets are closed immediately instead of
// queueing, so a slowloris flood cannot pin memory or FDs.
type connLimiter struct {
	limit    int
	sem      chan struct{}
	active   atomic.Int64
	accepted atomic.Uint64
	rejected atomic.Uint64
}

func newConnLimiter(limit int) *connLimiter {
	if limit <= 0 {
		limit = maxHTTPConnections
	}
	return &connLimiter{limit: limit, sem: make(chan struct{}, limit)}
}

// Wrap returns a listener that applies the connection ceiling to inner.
func (l *connLimiter) Wrap(inner net.Listener) net.Listener {
	return &limitedListener{Listener: inner, limiter: l}
}

// Stats returns the current connection counts for metrics.
func (l *connLimiter) Stats() ConnStats {
	return ConnStats{
		Limit:    l.limit,
		Active:   l.active.Load(),
		Accepted: l.accepted.Load(),
		Rejected: l.rejected.Load(),
	}
}

type limitedListener struct {
	net.Listener
	limiter *connLimiter
}

func (ln *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := ln.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case ln.limiter.sem <- struct{}{}:
			ln.limiter.active.Add(1)
			ln.limiter.accepted.Add(1)
			return &limitedConn{Conn: conn, limiter: ln.limiter}, nil
		default:
			ln.limiter.rejected.Add(1)
			_ = conn.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	limiter *connLimiter
	once    sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		<-c.limiter.sem
		c.limiter.active.Add(-1)
	})
	return err
}

// noStoreAPI prevents browsers and proxies from caching API/auth responses,
// including errors that bypass writeJSON (e.g. WebSocket upgrade rejections).
func noStoreAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// SetBindErrorsGetter attaches a callback to inspect Mode 1 virtual port bind collisions.
func (s *Server) SetBindErrorsGetter(fn func() map[string]string) {
	if s.api != nil {
		s.api.bindErrorsGetter = fn
	}
}

// SetAdmissionController attaches the shared session admission controller so
// metrics can report cap pressure and rejection counters.
func (s *Server) SetAdmissionController(admission *proxy.AdmissionController) {
	if s.api != nil {
		s.api.SetAdmissionController(admission)
	}
}

// SetMode2PendingGetter attaches the Mode 2 pending-pool counts so metrics can
// report waiting reverse servers and viewers (plan D10b). When unset, metrics
// report 0/0 (Mode 2 disabled or unwired).
func (s *Server) SetMode2PendingGetter(fn func() (server, viewer int)) {
	if s.api != nil {
		s.api.SetMode2PendingGetter(fn)
	}
}

// Start opens the HTTP listener and starts the 1Hz WebSocket telemetry broadcaster.
// If features.webui_enabled is false, Start is a no-op (Headless Pure Relay mode).
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started || s.stopped {
		return nil
	}
	s.started = true

	if !s.cfg.Features.WebUIEnabled {
		slog.Info("WebUI server disabled by feature flag (running in Headless Pure Relay profile)")
		return nil
	}

	ln, err := net.Listen("tcp", s.cfg.Server.WebBind)
	if err != nil {
		return fmt.Errorf("listen WebUI %s: %w", s.cfg.Server.WebBind, err)
	}
	if s.connLimiter != nil {
		ln = s.connLimiter.Wrap(ln)
	}
	s.listener = ln

	slog.Info("started WebUI dashboard and REST/WebSocket server",
		"bind", ln.Addr().String(),
		"auth_enabled", s.cfg.Security.AuthEnabled,
	)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("WebUI server terminated unexpectedly", "err", err)
		}
	}()

	// 1Hz WebSocket telemetry broadcaster (only marshals JSON if clients are connected)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		interval := time.Duration(s.cfg.Telemetry.BroadcastIntervalSec) * time.Second
		if interval <= 0 {
			interval = 1 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				if s.wsHub.ClientCount() > 0 {
					payload := s.api.BuildTelemetryPayload()
					s.wsHub.Broadcast(payload)
				}
			case <-s.stopCh:
				return
			}
		}
	}()

	return nil
}

// Addr returns the bound address of the WebUI server, or empty if not listening.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return ""
}

// Stop gracefully shuts down the HTTP server, disconnects WebSocket clients, and waits for background workers.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	close(s.stopCh)
	s.wsHub.Close()
	s.mu.Unlock()

	var err error
	if s.httpServer != nil && s.listener != nil {
		err = s.httpServer.Shutdown(ctx)
	}

	s.wg.Wait()
	return err
}
