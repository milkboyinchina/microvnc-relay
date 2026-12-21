package web

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/logger"
	"github.com/milkboyinchina/microvnc-relay/internal/proxy"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
	webassets "github.com/milkboyinchina/microvnc-relay/web"
)

// Server coordinates the embedded WebUI, REST API, and WebSocket streaming telemetry hub.
type Server struct {
	cfg        *config.Config
	configPath string
	httpServer *http.Server
	listener   net.Listener
	api        *APIHandler
	auth       *AuthManager
	wsHub      *WSHub
	stopCh     chan struct{}
	wg         sync.WaitGroup
	mu         sync.Mutex
	started    bool
	stopped    bool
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
	wsHub := NewWSHub()
	wsHub.SetMaxClients(cfg.ConnectionLimits.MaxWSClients)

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

	httpServer := &http.Server{
		Addr:              cfg.Server.WebBind,
		Handler:           noStoreAPI(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state == http.StateNew {
				// Snapshot per connection: SIGHUP can swap limits concurrently.
				limits := cfg.Runtime().Limits
				proxy.ConfigureTCPConn(conn, limits.TCPKeepAliveSec, limits.TCPUserTimeoutSec)
			}
		},
	}

	return &Server{
		cfg:        cfg,
		configPath: configPath,
		httpServer: httpServer,
		api:        api,
		auth:       auth,
		wsHub:      wsHub,
		stopCh:     make(chan struct{}),
	}, nil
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
