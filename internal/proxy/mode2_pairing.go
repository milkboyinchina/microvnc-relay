package proxy

import (
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
)

const (
	// defaultMode2ViewerWaitTimeoutSec is how long a viewer waits for a reverse
	// server to dial in before being disconnected.
	defaultMode2ViewerWaitTimeoutSec = 10
	// defaultMode2ServerWaitTimeoutSec is how long a reverse server may sit
	// unmatched before its pool slot is reclaimed (plan A12).
	defaultMode2ServerWaitTimeoutSec = 30
	// pendingServerSweepInterval bounds how long an expired server keeps a slot.
	pendingServerSweepInterval = 5 * time.Second
	// maxPendingServers caps the in-memory pool of waiting reverse VNC servers.
	maxPendingServers = 64
	// maxPendingViewers caps the queue of viewers waiting for a reverse server.
	maxPendingViewers = 64
)

type pendingServer struct {
	mode2ID     int
	conn        net.Conn
	connectedAt time.Time
}

// pendingViewer is a viewer that has completed the ID handshake but has no
// matching reverse server yet. Ownership is transferred exactly once: the
// pairing handler removes it from the map, sends the server on ready, and waits
// for ack (viewer owns the server) or done (viewer disappeared; pairing closes
// the server).
type pendingViewer struct {
	mode2ID   int
	conn      net.Conn
	ready     chan net.Conn
	acked     chan struct{}
	done      chan struct{}
	createdAt time.Time

	ackOnce  sync.Once
	doneOnce sync.Once
}

func newPendingViewer(mode2ID int, conn net.Conn) *pendingViewer {
	return &pendingViewer{
		mode2ID:   mode2ID,
		conn:      conn,
		ready:     make(chan net.Conn, 1),
		acked:     make(chan struct{}),
		done:      make(chan struct{}),
		createdAt: time.Now(),
	}
}

func (pv *pendingViewer) ack() {
	pv.ackOnce.Do(func() { close(pv.acked) })
}

func (pv *pendingViewer) cancel() {
	pv.doneOnce.Do(func() { close(pv.done) })
}

// expirePendingLoop reclaims reverse-server pool slots that were never matched
// to a viewer. Without it a half-open socket can occupy one of the 64 slots
// indefinitely (finding F31).
func (m *Mode2Manager) expirePendingLoop() {
	defer m.acceptWG.Done()
	ticker := time.NewTicker(pendingServerSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.expirePendingServers(time.Now())
		case <-m.stopCh:
			return
		}
	}
}

// serverWaitTimeout returns the configured idle lifetime of an unmatched
// reverse server, read from the hot-reload snapshot.
func (m *Mode2Manager) serverWaitTimeout() time.Duration {
	secs := m.cfg.Runtime().Limits.Mode2ServerWaitTimeoutSec
	if secs <= 0 {
		secs = defaultMode2ServerWaitTimeoutSec
	}
	return time.Duration(secs) * time.Second
}

// expirePendingServers closes waiting reverse servers older than the timeout.
func (m *Mode2Manager) expirePendingServers(now time.Time) {
	timeout := m.serverWaitTimeout()

	m.mu.Lock()
	defer m.mu.Unlock()
	for id, ps := range m.pendingServers {
		waited := now.Sub(ps.connectedAt)
		if waited < timeout {
			continue
		}
		_ = ps.conn.Close()
		delete(m.pendingServers, id)
		m.log.Info("expired idle Mode 2 reverse server",
			"mode2_id", id,
			"waited", waited.Round(time.Second).String(),
			"timeout", timeout.String(),
		)
	}
}

func (m *Mode2Manager) viewerWaitTimeout() time.Duration {
	secs := m.cfg.Runtime().Limits.Mode2ViewerWaitTimeoutSec
	if secs <= 0 {
		secs = defaultMode2ViewerWaitTimeoutSec
	}
	return time.Duration(secs) * time.Second
}

func (m *Mode2Manager) handleReverseServer(serverConn net.Conn, deadline time.Time) {
	if deadline.IsZero() {
		deadline = time.Now().Add(m.handshakeTimeout())
		_ = serverConn.SetDeadline(deadline)
	}

	releaseHandshake, ok := acquireHandshakeSlot(m.handshakeSem, m.admission, m.log, serverConn,
		"Mode 2 reverse server rejected: pending handshake cap reached",
		"server_ip", serverConn.RemoteAddr().String(),
	)
	if !ok {
		return
	}
	defer releaseHandshake()

	remoteIP := ExtractRemoteIP(serverConn.RemoteAddr())
	if !m.cfg.IsIPAllowed(remoteIP) {
		m.log.Warn("rejected Mode 2 reverse server outside CIDR allowlist",
			"server_ip", serverConn.RemoteAddr().String(),
		)
		_ = serverConn.Close()
		return
	}

	serverLimits := m.cfg.Runtime().Limits
	ConfigureTCPConn(serverConn, serverLimits.TCPKeepAliveSec, serverLimits.TCPUserTimeoutSec)

	mode2ID, err := readMode2ID(serverConn, deadline)
	if err != nil {
		m.log.Warn("invalid Mode 2 reverse server handshake",
			"server_ip", serverConn.RemoteAddr().String(),
			"err", err,
		)
		_ = serverConn.Close()
		return
	}
	_ = serverConn.SetDeadline(time.Time{})

	// Verify if a registered device with this Mode2ID is explicitly disabled.
	if dev, found := m.findDeviceByMode2ID(mode2ID); found && !dev.Enabled {
		m.log.Warn("rejected Mode 2 reverse server for disabled device",
			"device_id", dev.ID,
			"mode2_id", mode2ID,
		)
		_ = serverConn.Close()
		return
	}

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		_ = serverConn.Close()
		return
	}

	// A viewer is already waiting: hand the server to it. The viewer
	// acknowledges ownership before the pairing handler returns.
	if pv, ok := m.pendingViewers[mode2ID]; ok {
		delete(m.pendingViewers, mode2ID)
		m.mu.Unlock()

		pv.ready <- serverConn
		select {
		case <-pv.acked:
			m.log.Info("paired waiting Mode 2 viewer with reverse server",
				"mode2_id", mode2ID,
				"server_addr", serverConn.RemoteAddr().String(),
			)
			return
		case <-pv.done:
			_ = serverConn.Close()
			m.log.Info("Mode 2 viewer disappeared during pairing; closed reverse server",
				"mode2_id", mode2ID,
			)
			return
		}
	}

	// Prune any dead waiting sockets if approaching capacity limit.
	if len(m.pendingServers) >= maxPendingServers {
		for id, ps := range m.pendingServers {
			if !isSocketAlive(ps.conn) {
				_ = ps.conn.Close()
				delete(m.pendingServers, id)
			}
		}
	}
	if len(m.pendingServers) >= maxPendingServers {
		m.mu.Unlock()
		m.log.Warn("rejected Mode 2 reverse server: waiting pool capacity reached",
			"max_capacity", maxPendingServers,
			"server_addr", serverConn.RemoteAddr().String(),
		)
		_ = serverConn.Close()
		return
	}

	if prev, exists := m.pendingServers[mode2ID]; exists {
		if isSocketAlive(prev.conn) {
			m.log.Warn("Mode 2 duplicate reverse ID: evicting older waiting server (takeover)",
				"mode2_id", mode2ID,
				"old_server", prev.conn.RemoteAddr().String(),
				"new_server", serverConn.RemoteAddr().String(),
			)
		} else {
			m.log.Info("Mode 2 replacing dead waiting reverse server", "mode2_id", mode2ID)
		}
		_ = prev.conn.Close()
		delete(m.pendingServers, mode2ID)
	}

	m.pendingServers[mode2ID] = &pendingServer{
		mode2ID:     mode2ID,
		conn:        serverConn,
		connectedAt: time.Now(),
	}
	m.mu.Unlock()

	m.log.Info("Mode 2 reverse VNC server registered and waiting for viewer",
		"mode2_id", mode2ID,
		"server_addr", serverConn.RemoteAddr().String(),
	)
}

func (m *Mode2Manager) handleViewer(viewerConn net.Conn, deadline time.Time) {
	if deadline.IsZero() {
		deadline = time.Now().Add(m.handshakeTimeout())
		_ = viewerConn.SetDeadline(deadline)
	}

	releaseHandshake, ok := acquireHandshakeSlot(m.handshakeSem, m.admission, m.log, viewerConn,
		"Mode 2 viewer rejected: pending handshake cap reached",
		"viewer_ip", viewerConn.RemoteAddr().String(),
	)
	if !ok {
		return
	}
	defer releaseHandshake()

	remoteIP := ExtractRemoteIP(viewerConn.RemoteAddr())
	if !m.cfg.IsIPAllowed(remoteIP) {
		m.log.Warn("rejected Mode 2 viewer outside CIDR allowlist",
			"viewer_ip", viewerConn.RemoteAddr().String(),
		)
		_ = viewerConn.Close()
		return
	}

	viewerLimits := m.cfg.Runtime().Limits
	ConfigureTCPConn(viewerConn, viewerLimits.TCPKeepAliveSec, viewerLimits.TCPUserTimeoutSec)

	_ = viewerConn.SetWriteDeadline(deadline)
	if _, err := io.WriteString(viewerConn, mode2ViewerGreeting); err != nil {
		m.log.Warn("failed to write Mode 2 viewer greeting",
			"viewer_ip", viewerConn.RemoteAddr().String(),
			"err", err,
		)
		_ = viewerConn.Close()
		return
	}

	mode2ID, err := readMode2ID(viewerConn, deadline)
	if err != nil {
		m.log.Warn("invalid Mode 2 viewer ID handshake",
			"viewer_ip", viewerConn.RemoteAddr().String(),
			"err", err,
		)
		_ = viewerConn.Close()
		return
	}

	dev, found := m.findDeviceByMode2ID(mode2ID)
	if found && !dev.Enabled {
		m.log.Warn("rejected Mode 2 viewer for disabled device",
			"device_id", dev.ID,
			"mode2_id", mode2ID,
		)
		_ = viewerConn.Close()
		return
	}

	// The ID is parsed; the pending-viewer queue now bounds this connection.
	releaseHandshake()
	_ = viewerConn.SetDeadline(time.Time{})

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		_ = viewerConn.Close()
		return
	}

	// A reverse server is already waiting: remove it under the lock and become
	// its single owner.
	if ps, ok := m.pendingServers[mode2ID]; ok {
		delete(m.pendingServers, mode2ID)
		m.mu.Unlock()

		if !isSocketAlive(ps.conn) {
			_ = ps.conn.Close()
			_ = viewerConn.Close()
			m.log.Warn("Mode 2 waiting reverse server disconnected before viewer arrived",
				"mode2_id", mode2ID,
				"viewer_ip", viewerConn.RemoteAddr().String(),
			)
			return
		}
		m.spliceSession(ps.conn, viewerConn, mode2ID, dev, found)
		return
	}

	// No server yet. Prune dead viewers if the queue is full.
	if len(m.pendingViewers) >= maxPendingViewers {
		for id, pv := range m.pendingViewers {
			if !isSocketAlive(pv.conn) {
				delete(m.pendingViewers, id)
				pv.cancel()
				_ = pv.conn.Close()
			}
		}
	}
	if len(m.pendingViewers) >= maxPendingViewers {
		m.mu.Unlock()
		m.log.Warn("rejected Mode 2 viewer: waiting queue capacity reached",
			"max_capacity", maxPendingViewers,
			"viewer_ip", viewerConn.RemoteAddr().String(),
		)
		_ = viewerConn.Close()
		return
	}

	if prev, exists := m.pendingViewers[mode2ID]; exists {
		m.log.Warn("Mode 2 duplicate viewer ID: evicting older waiting viewer (takeover)",
			"mode2_id", mode2ID,
			"old_viewer", prev.conn.RemoteAddr().String(),
			"new_viewer", viewerConn.RemoteAddr().String(),
		)
		delete(m.pendingViewers, mode2ID)
		prev.cancel()
		_ = prev.conn.Close()
	}

	pv := newPendingViewer(mode2ID, viewerConn)
	m.pendingViewers[mode2ID] = pv
	m.mu.Unlock()

	defer pv.cancel()

	timer := time.NewTimer(m.viewerWaitTimeout())
	defer timer.Stop()

	var serverConn net.Conn
	select {
	case serverConn = <-pv.ready:
		pv.ack()
	case <-pv.done:
		_ = viewerConn.Close()
		m.log.Info("Mode 2 pending viewer cancelled", "mode2_id", mode2ID)
		return
	case <-timer.C:
		m.mu.Lock()
		current, ok := m.pendingViewers[mode2ID]
		if ok && current == pv {
			delete(m.pendingViewers, mode2ID)
			m.mu.Unlock()
			pv.cancel()
			_ = viewerConn.Close()
			m.log.Warn("Mode 2 viewer timed out waiting for reverse server",
				"mode2_id", mode2ID,
				"viewer_ip", viewerConn.RemoteAddr().String(),
			)
			return
		}
		m.mu.Unlock()

		// Pairing won the race and removed us. Wait briefly for the handoff.
		select {
		case serverConn = <-pv.ready:
			pv.ack()
		case <-time.After(time.Second):
			_ = viewerConn.Close()
			return
		}
	case <-m.stopCh:
		m.mu.Lock()
		if current, ok := m.pendingViewers[mode2ID]; ok && current == pv {
			delete(m.pendingViewers, mode2ID)
		}
		m.mu.Unlock()
		pv.cancel()
		_ = viewerConn.Close()
		return
	}

	_ = viewerConn.SetDeadline(time.Time{})
	_ = serverConn.SetDeadline(time.Time{})
	m.spliceSession(serverConn, viewerConn, mode2ID, dev, found)
}

func (m *Mode2Manager) spliceSession(serverConn, viewerConn net.Conn, mode2ID int, dev config.DeviceConfig, found bool) {
	deviceID := fmt.Sprintf("mode2-%d", mode2ID)
	deviceName := fmt.Sprintf("ID:%d", mode2ID)
	if found {
		deviceID = dev.ID
		deviceName = dev.Name
	}

	if m.admission != nil {
		releaseAdmission, ok := m.admission.TryAcquire(deviceID)
		if !ok {
			m.log.Warn("Mode 2 rejected: session admission cap reached",
				"mode2_id", mode2ID,
				"device_id", deviceID,
			)
			RejectConn(viewerConn)
			_ = serverConn.Close()
			return
		}
		defer releaseAdmission()
	}

	closeBoth := func() {
		_ = viewerConn.Close()
		_ = serverConn.Close()
	}

	var sess *Session
	if m.meter != nil {
		sess = m.meter.RegisterSession(
			deviceID,
			deviceName,
			"mode2",
			viewerConn.RemoteAddr().String(),
			serverConn.RemoteAddr().String(),
			closeBoth,
		)
		if sess == nil {
			m.log.Warn("Mode 2 session rejected during shutdown", "mode2_id", mode2ID, "device_id", deviceID)
			closeBoth()
			return
		}
		defer m.meter.UnregisterSession(sess.ID)
	}

	m.log.Info("Mode 2 session matched and spliced",
		"session_id", func() string {
			if sess != nil {
				return sess.ID
			}
			return "unmetered"
		}(),
		"mode2_id", mode2ID,
		"device_id", deviceID,
		"viewer", viewerConn.RemoteAddr().String(),
		"server", serverConn.RemoteAddr().String(),
	)

	settings := m.cfg.Runtime()
	ForwardStream(
		viewerConn,
		serverConn,
		sess,
		settings.Limits,
		settings.BandwidthOn,
	)

	m.log.Info("Mode 2 session closed",
		"mode2_id", mode2ID,
		"device_id", deviceID,
	)
}

func (m *Mode2Manager) findDeviceByMode2ID(mode2ID int) (config.DeviceConfig, bool) {
	for _, dev := range m.cfg.GetDevices() {
		if dev.Mode2ID == mode2ID {
			return dev, true
		}
	}
	return config.DeviceConfig{}, false
}
