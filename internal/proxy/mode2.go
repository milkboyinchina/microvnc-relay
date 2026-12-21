package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
)

// Mode2Manager implements the UltraVNC Repeater Mode II reverse ID matchmaker.
// Target VNC servers behind NAT connect outbound to Mode2ReversePort (default 5500) and send "ID:xxxx".
// VNC viewers connect to Mode2ViewerPort (default 5901), receive "RFB 000.000\n", send "ID:xxxx",
// and are spliced directly to the matching target server socket.
type Mode2Manager struct {
	cfg   *config.Config
	meter *TrafficMeter
	log   *slog.Logger

	mu             sync.Mutex
	reverseLn      net.Listener
	viewerLn       net.Listener
	pendingServers map[int]*pendingServer
	pendingViewers map[int]*pendingViewer

	stopCh    chan struct{}
	acceptWG  sync.WaitGroup
	connWG    sync.WaitGroup
	stopped   bool
	admission *AdmissionController

	handshakeSem *Semaphore
}

// NewMode2Manager initializes a Mode 2 UltraVNC reverse ID matchmaker.
func NewMode2Manager(cfg *config.Config, meter *TrafficMeter, log *slog.Logger) *Mode2Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Mode2Manager{
		cfg:            cfg,
		meter:          meter,
		log:            log,
		pendingServers: make(map[int]*pendingServer),
		pendingViewers: make(map[int]*pendingViewer),
		stopCh:         make(chan struct{}),
		handshakeSem:   NewSemaphore(cfg.ConnectionLimits.MaxPendingHandshakes),
	}
}

// SetAdmissionController attaches the process-wide session admission controller.
// It must be called before Start.
func (m *Mode2Manager) SetAdmissionController(admission *AdmissionController) {
	m.admission = admission
}

// SetHandshakeSemaphore attaches the process-wide pending-handshake gate shared
// with Mode 1. Both the reverse-server and viewer accept paths draw from the
// same capacity.
func (m *Mode2Manager) SetHandshakeSemaphore(sem *Semaphore) {
	if sem != nil {
		m.handshakeSem = sem
	}
}

// Start opens the Mode 2 reverse server listener and viewer listener if Mode2Enabled is true.
func (m *Mode2Manager) Start() error {
	if !m.cfg.Features.Mode2Enabled {
		m.log.Info("Mode 2 repeater disabled by feature flag")
		return nil
	}

	bindHost := m.cfg.Server.VNCBind
	if bindHost == "" {
		bindHost = "0.0.0.0"
	}

	revAddr := net.JoinHostPort(bindHost, fmt.Sprintf("%d", m.cfg.Server.Mode2ReversePort))
	revLn, err := net.Listen("tcp", revAddr)
	if err != nil {
		return fmt.Errorf("listen Mode 2 reverse server port %s: %w", revAddr, err)
	}

	viewAddr := net.JoinHostPort(bindHost, fmt.Sprintf("%d", m.cfg.Server.Mode2ViewerPort))
	viewLn, err := net.Listen("tcp", viewAddr)
	if err != nil {
		_ = revLn.Close()
		return fmt.Errorf("listen Mode 2 viewer port %s: %w", viewAddr, err)
	}

	m.mu.Lock()
	m.reverseLn = revLn
	m.viewerLn = viewLn
	m.mu.Unlock()

	m.log.Info("started Mode 2 UltraVNC repeater listeners",
		"reverse_server_listen", revLn.Addr().String(),
		"viewer_listen", viewLn.Addr().String(),
	)

	m.acceptWG.Add(3)
	go m.acceptReverseLoop(revLn)
	go m.acceptViewerLoop(viewLn)
	go m.expirePendingLoop()

	return nil
}

func (m *Mode2Manager) acceptReverseLoop(ln net.Listener) {
	defer m.acceptWG.Done()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-m.stopCh:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				m.log.Warn("Mode 2 reverse server accept error", "err", err)
				continue
			}
		}

		deadline := time.Now().Add(m.handshakeTimeout())
		_ = conn.SetDeadline(deadline)

		m.connWG.Add(1)
		go func(c net.Conn, d time.Time) {
			defer m.connWG.Done()
			m.handleReverseServer(c, d)
		}(conn, deadline)
	}
}

func (m *Mode2Manager) acceptViewerLoop(ln net.Listener) {
	defer m.acceptWG.Done()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-m.stopCh:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				m.log.Warn("Mode 2 viewer accept error", "err", err)
				continue
			}
		}

		deadline := time.Now().Add(m.handshakeTimeout())
		_ = conn.SetDeadline(deadline)

		m.connWG.Add(1)
		go func(c net.Conn, d time.Time) {
			defer m.connWG.Done()
			m.handleViewer(c, d)
		}(conn, deadline)
	}
}

// PendingServerCount returns the number of reverse servers waiting for a viewer.
func (m *Mode2Manager) PendingServerCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pendingServers)
}

// PendingViewerCount returns the number of viewers waiting for a reverse server.
func (m *Mode2Manager) PendingViewerCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pendingViewers)
}

// HasPendingServer reports whether a reverse VNC server is currently waiting in the pool for mode2ID.
func (m *Mode2Manager) HasPendingServer(mode2ID int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps, ok := m.pendingServers[mode2ID]
	if !ok {
		return false
	}
	if !isSocketAlive(ps.conn) {
		_ = ps.conn.Close()
		delete(m.pendingServers, mode2ID)
		m.log.Info("pruned disconnected Mode 2 reverse server from waiting pool", "mode2_id", mode2ID)
		return false
	}
	return true
}

// ReverseAddr returns the bound address of the Mode 2 reverse server listener, or empty if not running.
func (m *Mode2Manager) ReverseAddr() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reverseLn != nil {
		return m.reverseLn.Addr().String()
	}
	return ""
}

// ViewerAddr returns the bound address of the Mode 2 viewer listener, or empty if not running.
func (m *Mode2Manager) ViewerAddr() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.viewerLn != nil {
		return m.viewerLn.Addr().String()
	}
	return ""
}

// StopAccepting closes both Mode 2 listeners and prevents new handshakes.
// Waiting servers and viewers are closed by Stop.
func (m *Mode2Manager) StopAccepting() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.stopped {
		return
	}
	m.stopped = true
	close(m.stopCh)
	if m.reverseLn != nil {
		_ = m.reverseLn.Close()
	}
	if m.viewerLn != nil {
		_ = m.viewerLn.Close()
	}
}

// Stop closes listeners, disconnects waiting servers/viewers, and waits for
// accept loops and handlers bounded by ctx.
func (m *Mode2Manager) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.StopAccepting()

	m.mu.Lock()
	for id, ps := range m.pendingServers {
		_ = ps.conn.Close()
		delete(m.pendingServers, id)
	}
	for id, pv := range m.pendingViewers {
		pv.cancel()
		_ = pv.conn.Close()
		delete(m.pendingViewers, id)
	}
	m.mu.Unlock()

	m.acceptWG.Wait()

	done := make(chan struct{})
	go func() {
		m.connWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("mode2 shutdown timed out with active handlers: %w", ctx.Err())
	}
}
