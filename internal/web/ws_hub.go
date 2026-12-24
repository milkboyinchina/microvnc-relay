package web

import (
	"bufio"
	"crypto/sha1" // #nosec G505 -- RFC 6455 requires SHA-1 for Sec-WebSocket-Accept; not used as a security primitive
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	wsMagicGUID         = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	defaultMaxWSClients = 8
	// defaultMaxWSPerIP bounds one source address to two telemetry sockets so
	// a single host cannot occupy the global client cap (plan B11).
	defaultMaxWSPerIP = 2
	maxWSFrameBytes   = 4 * 1024
	// maxWSQueuedPayloadBytes caps one telemetry payload held in a send queue.
	maxWSQueuedPayloadBytes = 64 * 1024
	// wsSendQueueDepth is the number of payloads queued per client. Together
	// with maxWSQueuedPayloadBytes this bounds queued memory at 128 KiB per
	// client (8 MiB at the 64-client hard ceiling).
	wsSendQueueDepth = 2

	wsWriteTimeout      = 2 * time.Second
	wsCloseWriteTimeout = 250 * time.Millisecond
	wsPingInterval      = 30 * time.Second
	wsReadTimeout       = 90 * time.Second
	wsFrameRatePerSec   = 20
	wsFrameBurst        = 40

	wsCloseNormal          = 1000
	wsCloseGoingAway       = 1001
	wsCloseProtocolError   = 1002
	wsClosePolicyViolation = 1008
	wsCloseTooBig          = 1009
	wsCloseTryAgainLater   = 1013
)

type wsClient struct {
	conn    net.Conn
	bufr    *bufio.Reader
	bufw    *bufio.Writer
	writeMu sync.Mutex
	ip      string

	// send is drained by one writer goroutine. Broadcast never blocks on a
	// socket: it enqueues or evicts.
	send   chan []byte
	done   chan struct{}
	closed sync.Once

	createdAt time.Time
}

// wsFramePool recycles bounded inbound frame buffers. Telemetry clients send
// almost nothing, so this keeps the 1 Hz steady state allocation-free.
var wsFramePool = sync.Pool{
	New: func() any {
		buf := make([]byte, maxWSFrameBytes)
		return &buf
	},
}

// WSStats is a point-in-time snapshot of the telemetry WebSocket hub.
type WSStats struct {
	Clients          int    `json:"clients"`
	MaxClients       int    `json:"max_clients"`
	Evicted          uint64 `json:"evicted"`
	OriginRejected   uint64 `json:"origin_rejected"`
	VersionRejected  uint64 `json:"version_rejected"`
	OversizedDropped uint64 `json:"oversized_dropped"`
	IPRejected       uint64 `json:"ip_rejected"`
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(opcode, payload)
}

// writeFrameLocked writes one unmasked server frame. The caller holds writeMu.
func (c *wsClient) writeFrameLocked(opcode byte, payload []byte) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	defer func() {
		_ = c.conn.SetWriteDeadline(time.Time{})
	}()

	var headerBuf [10]byte
	header := headerBuf[:0]
	header = append(header, 0x80|opcode)

	length := len(payload)
	switch {
	case length <= 125:
		header = append(header, byte(length)) // #nosec G115 -- case guards length <= 125
	case length <= 65535:
		header = append(header, 126, byte(length>>8), byte(length)) // #nosec G115 -- case guards length <= 65535
	default:
		header = append(header, 127)
		binary.BigEndian.PutUint64(header[2:10], uint64(length)) // #nosec G115 -- length is non-negative
		header = header[:10]
	}

	if _, err := c.bufw.Write(header); err != nil {
		return err
	}
	if length > 0 {
		if _, err := c.bufw.Write(payload); err != nil {
			return err
		}
	}
	return c.bufw.Flush()
}

func (c *wsClient) writeTextFrame(payload []byte) error {
	return c.writeFrame(0x1, payload)
}

func (c *wsClient) writePongFrame(payload []byte) error {
	return c.writeFrame(0xA, payload)
}

func (c *wsClient) writePingFrame() error {
	return c.writeFrame(0x9, nil)
}

// enqueue offers a payload to the writer without blocking. A full queue means
// the peer cannot keep up and the caller evicts the client.
func (c *wsClient) enqueue(payload []byte) bool {
	select {
	case c.send <- payload:
		return true
	case <-c.done:
		return false
	default:
		return false
	}
}

// shutdown tears the client down exactly once. It only attempts a close frame
// when the writer lock is free (TryLock), so a stalled peer can never block the
// broadcaster; the connection close then unblocks the writer.
func (c *wsClient) shutdown(code uint16, reason string) {
	c.closed.Do(func() {
		if c.writeMu.TryLock() {
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsCloseWriteTimeout))
			if code == 0 {
				_ = c.writeFrameLocked(0x8, nil)
			} else {
				_ = c.writeCloseFrameLocked(code, reason)
			}
			_ = c.conn.SetWriteDeadline(time.Time{})
			c.writeMu.Unlock()
		}
		close(c.done)
		_ = c.conn.Close()
	})
}

// writeCloseFrameLocked writes a close frame while the caller already owns writeMu.
func (c *wsClient) writeCloseFrameLocked(code uint16, reason string) error {
	if len(reason) > 123 {
		reason = reason[:123]
	}
	var closeBuf [125]byte
	payload := closeBuf[:2+len(reason)]
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	return c.writeFrameLocked(0x8, payload)
}

// writePump owns all outbound writes for one client: queued payloads, periodic
// pings, and a bounded close-frame attempt during shutdown.
func (c *wsClient) writePump() {
	ping := time.NewTicker(wsPingInterval)
	defer ping.Stop()

	for {
		select {
		case payload, ok := <-c.send:
			if !ok {
				return
			}
			if err := c.writeTextFrame(payload); err != nil {
				c.shutdown(wsCloseGoingAway, "")
				return
			}
		case <-ping.C:
			if err := c.writePingFrame(); err != nil {
				c.shutdown(wsCloseGoingAway, "")
				return
			}
		case <-c.done:
			return
		}
	}
}

// WSHub coordinates pure Go RFC 6455 WebSocket clients for real-time telemetry
// streaming. The client count is strictly bounded; when full, the oldest
// client is evicted with a 1013 close frame.
type WSHub struct {
	mu      sync.RWMutex
	clients map[*wsClient]struct{}
	// perIP counts live clients per normalized source address. Entries are
	// deleted at zero, so the map is bounded by maxClients.
	perIP    map[string]int
	maxPerIP int
	closed   bool

	maxClients int

	evicted          atomic.Uint64
	originRejected   atomic.Uint64
	versionRejected  atomic.Uint64
	oversizedDropped atomic.Uint64
	ipRejected       atomic.Uint64
}

// NewWSHub initializes the WebSocket broadcast hub.
func NewWSHub() *WSHub {
	return &WSHub{
		clients:    make(map[*wsClient]struct{}),
		perIP:      make(map[string]int),
		maxClients: defaultMaxWSClients,
		maxPerIP:   defaultMaxWSPerIP,
	}
}

// SetMaxClients changes the hard client cap. Values <= 0 restore the default.
func (h *WSHub) SetMaxClients(n int) {
	if n <= 0 {
		n = defaultMaxWSClients
	}
	h.mu.Lock()
	h.maxClients = n
	h.mu.Unlock()
}

// SetMaxPerIP changes the per-source-address cap. Values <= 0 disable it.
func (h *WSHub) SetMaxPerIP(n int) {
	h.mu.Lock()
	h.maxPerIP = n
	h.mu.Unlock()
}

// Stats returns a snapshot of client count and rejection/eviction counters.
func (h *WSHub) Stats() WSStats {
	h.mu.RLock()
	clients := len(h.clients)
	maxClients := h.maxClients
	h.mu.RUnlock()

	return WSStats{
		Clients:          clients,
		MaxClients:       maxClients,
		Evicted:          h.evicted.Load(),
		OriginRejected:   h.originRejected.Load(),
		VersionRejected:  h.versionRejected.Load(),
		OversizedDropped: h.oversizedDropped.Load(),
		IPRejected:       h.ipRejected.Load(),
	}
}

// releaseIPLocked decrements a per-IP slot. The caller holds h.mu.
func (h *WSHub) releaseIPLocked(ip string) {
	if n := h.perIP[ip]; n > 1 {
		h.perIP[ip] = n - 1
	} else {
		delete(h.perIP, ip)
	}
}

// HandleUpgrade upgrades an incoming HTTP request to an RFC 6455 WebSocket
// connection. Cross-origin requests are rejected before hijacking.
func (h *WSHub) HandleUpgrade(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return errors.New("websocket upgrade requires GET")
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, http.StatusBadRequest, "missing or invalid Upgrade header")
		return errors.New("missing or invalid Upgrade header")
	}
	if !headerTokenContains(r.Header.Values("Connection"), "upgrade") {
		writeError(w, http.StatusBadRequest, "missing Connection: Upgrade header")
		return errors.New("missing Connection: Upgrade header")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		h.versionRejected.Add(1)
		writeError(w, http.StatusUpgradeRequired, "unsupported websocket version")
		return errors.New("missing or unsupported Sec-WebSocket-Version")
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			h.originRejected.Add(1)
			writeError(w, http.StatusForbidden, "cross-origin websocket rejected")
			return errors.New("cross-origin websocket rejected")
		}
	}

	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "missing Sec-WebSocket-Key")
		return errors.New("missing Sec-WebSocket-Key")
	}
	if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 16 {
		writeError(w, http.StatusBadRequest, "invalid Sec-WebSocket-Key")
		return errors.New("invalid Sec-WebSocket-Key")
	}

	ip := normalizeLimiterKey(ExtractClientIP(r))

	// Reserve the per-IP slot before hijacking so concurrent upgrades cannot
	// overshoot the cap. Every later error path releases it.
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("hub is closed")
	}
	if h.maxPerIP > 0 && h.perIP[ip] >= h.maxPerIP {
		h.mu.Unlock()
		h.ipRejected.Add(1)
		writeError(w, http.StatusTooManyRequests, "too many websocket connections from this address")
		return fmt.Errorf("per-IP websocket cap reached for %s", ip)
	}
	h.perIP[ip]++
	h.mu.Unlock()

	releaseIP := func() {
		h.mu.Lock()
		h.releaseIPLocked(ip)
		h.mu.Unlock()
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		releaseIP()
		return errors.New("server does not support hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		releaseIP()
		return fmt.Errorf("hijack error: %w", err)
	}

	hash := sha1.New() // #nosec G401 -- RFC 6455 requires SHA-1 for Sec-WebSocket-Accept; not used as a security primitive
	hash.Write([]byte(key + wsMagicGUID))
	acceptKey := base64.StdEncoding.EncodeToString(hash.Sum(nil))

	response := fmt.Sprintf(
		"HTTP/1.1 101 Switching Protocols\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: %s\r\n\r\n",
		acceptKey,
	)
	if _, err := rw.WriteString(response); err != nil {
		releaseIP()
		_ = conn.Close()
		return err
	}
	if err := rw.Flush(); err != nil {
		releaseIP()
		_ = conn.Close()
		return err
	}

	client := &wsClient{
		conn:      conn,
		bufr:      rw.Reader,
		bufw:      rw.Writer,
		ip:        ip,
		send:      make(chan []byte, wsSendQueueDepth),
		done:      make(chan struct{}),
		createdAt: time.Now(),
	}

	var evicted *wsClient
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		releaseIP()
		_ = conn.Close()
		return errors.New("hub is closed")
	}
	if h.maxClients > 0 && len(h.clients) >= h.maxClients {
		for existing := range h.clients {
			if evicted == nil || existing.createdAt.Before(evicted.createdAt) {
				evicted = existing
			}
		}
		if evicted != nil {
			delete(h.clients, evicted)
			h.releaseIPLocked(evicted.ip)
			h.evicted.Add(1)
		}
	}
	h.clients[client] = struct{}{}
	h.mu.Unlock()

	if evicted != nil {
		evicted.shutdown(wsCloseTryAgainLater, "try again later")
	}

	go client.writePump()
	go h.readPump(client)
	return nil
}

// headerTokenContains reports whether a comma-separated header token list
// contains value, case-insensitively.
func headerTokenContains(values []string, value string) bool {
	for _, v := range values {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return true
			}
		}
	}
	return false
}

// frameBudget is a token bucket enforcing a maximum inbound frame rate.
type frameBudget struct {
	tokens float64
	last   time.Time
	rate   float64
	burst  float64
}

func newFrameBudget(rate, burst int, now time.Time) *frameBudget {
	return &frameBudget{tokens: float64(burst), last: now, rate: float64(rate), burst: float64(burst)}
}

func (b *frameBudget) allow(now time.Time) bool {
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (h *WSHub) readPump(c *wsClient) {
	defer func() {
		h.removeClient(c)
		c.shutdown(wsCloseGoingAway, "")
	}()

	_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	budget := newFrameBudget(wsFrameRatePerSec, wsFrameBurst, time.Now())
	fragmented := false

	for {
		var header [2]byte
		if _, err := io.ReadFull(c.bufr, header[:]); err != nil {
			return
		}
		if !budget.allow(time.Now()) {
			c.shutdown(wsClosePolicyViolation, "frame rate exceeded")
			return
		}

		fin := header[0]&0x80 != 0
		opcode := header[0] & 0x0f
		masked := header[1]&0x80 != 0
		length := int64(header[1] & 0x7f)

		if header[0]&0x70 != 0 {
			c.shutdown(wsCloseProtocolError, "nonzero RSV")
			return
		}
		// RFC 6455 5.1: every client-to-server frame must be masked.
		if !masked {
			c.shutdown(wsCloseProtocolError, "client frames must be masked")
			return
		}

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.bufr, ext[:]); err != nil {
				return
			}
			length = int64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.bufr, ext[:]); err != nil {
				return
			}
			raw := binary.BigEndian.Uint64(ext[:])
			if raw > maxWSFrameBytes {
				c.shutdown(wsCloseTooBig, "frame too large")
				return
			}
			length = int64(raw)
		}

		if length < 0 || length > maxWSFrameBytes {
			c.shutdown(wsCloseTooBig, "frame too large")
			return
		}

		isControl := opcode >= 0x8
		if isControl {
			// RFC 6455 5.5: control frames are never fragmented and carry
			// at most 125 bytes.
			if !fin || length > 125 {
				c.shutdown(wsCloseProtocolError, "invalid control frame")
				return
			}
			switch opcode {
			case 0x8, 0x9, 0xA:
			default:
				c.shutdown(wsCloseProtocolError, "unknown control opcode")
				return
			}
		} else {
			switch opcode {
			case 0x0: // continuation
				if !fragmented {
					c.shutdown(wsCloseProtocolError, "unexpected continuation frame")
					return
				}
				if fin {
					fragmented = false
				}
			case 0x1, 0x2: // text / binary
				if fragmented {
					c.shutdown(wsCloseProtocolError, "new data frame during fragmented message")
					return
				}
				fragmented = !fin
			default:
				c.shutdown(wsCloseProtocolError, "unknown data opcode")
				return
			}
		}

		var mask [4]byte
		if _, err := io.ReadFull(c.bufr, mask[:]); err != nil {
			return
		}

		payloadBuf := wsFramePool.Get().(*[]byte)
		payload := (*payloadBuf)[:int(length)]
		if length > 0 {
			if _, err := io.ReadFull(c.bufr, payload); err != nil {
				wsFramePool.Put(payloadBuf)
				return
			}
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}

		switch opcode {
		case 0x8: // close
			// code 0 means the peer sent no status code: echo an empty close
			// frame instead of inventing 1000 (RFC 6455 5.5.1).
			var code uint16
			if len(payload) == 1 {
				wsFramePool.Put(payloadBuf)
				c.shutdown(wsCloseProtocolError, "invalid close payload")
				return
			}
			if len(payload) >= 2 {
				code = binary.BigEndian.Uint16(payload[:2])
				if !validCloseCode(code) {
					wsFramePool.Put(payloadBuf)
					c.shutdown(wsCloseProtocolError, "invalid close code")
					return
				}
				if !utf8.Valid(payload[2:]) {
					wsFramePool.Put(payloadBuf)
					c.shutdown(wsCloseProtocolError, "invalid close reason")
					return
				}
			}
			wsFramePool.Put(payloadBuf)
			c.shutdown(code, "")
			return
		case 0x9: // ping
			_ = c.writePongFrame(payload)
		case 0xA: // pong
		case 0x1, 0x2, 0x0: // telemetry clients send no data; discard
		}
		wsFramePool.Put(payloadBuf)

		_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	}
}

// validCloseCode reports whether code is a close status a peer may send.
// 1012-1014 are registered (service restart / try again later / bad gateway)
// and the hub itself sends 1013 when it evicts a client.
func validCloseCode(code uint16) bool {
	switch {
	case code >= 1000 && code <= 1003:
		return true
	case code >= 1007 && code <= 1014:
		return true
	case code >= 3000 && code <= 4999:
		return true
	default:
		return false
	}
}

func (h *WSHub) removeClient(c *wsClient) {
	h.mu.Lock()
	// Only release the per-IP slot if this client still owns one: an evicted
	// client was already unregistered (and its slot released) under the lock.
	if _, registered := h.clients[c]; registered {
		delete(h.clients, c)
		h.releaseIPLocked(c.ip)
	}
	h.mu.Unlock()
}

// Broadcast sends a JSON payload frame to all active WebSocket clients without
// blocking on any socket. A client whose send queue is full is evicted.
func (h *WSHub) Broadcast(payload []byte) {
	if len(payload) > maxWSQueuedPayloadBytes {
		// Never queue an oversized payload; telemetry is far below this cap.
		// Count the drop so a silent bound cannot hide a producer bug.
		h.oversizedDropped.Add(1)
		return
	}

	h.mu.RLock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	for _, c := range clients {
		if !c.enqueue(payload) {
			h.removeClient(c)
			h.evicted.Add(1)
			c.shutdown(wsCloseTryAgainLater, "slow client")
		}
	}
}

// ClientCount returns the number of currently connected WebSocket telemetry subscribers.
func (h *WSHub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// Close disconnects all active clients and shuts down the hub.
func (h *WSHub) Close() {
	h.mu.Lock()
	h.closed = true
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.clients = make(map[*wsClient]struct{})
	h.perIP = make(map[string]int)
	h.mu.Unlock()

	for _, c := range clients {
		c.shutdown(wsCloseGoingAway, "server shutting down")
	}
}
