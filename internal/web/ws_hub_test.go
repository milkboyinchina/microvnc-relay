package web

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type wsTestConn struct {
	conn net.Conn
	br   *bufio.Reader
}

func wsHandshake(t *testing.T, addr, origin, version string) (int, *wsTestConn) {
	t.Helper()

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ws server: %v", err)
	}

	req := fmt.Sprintf(
		"GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n",
		addr,
	)
	if version != "" {
		req += "Sec-WebSocket-Version: " + version + "\r\n"
	}
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	req += "\r\n"

	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		t.Fatalf("write ws handshake: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read ws status: %v", err)
	}

	var status int
	_, _ = fmt.Sscanf(statusLine, "HTTP/1.1 %d", &status)

	if status != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return status, nil
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			t.Fatalf("read ws headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}

	return status, &wsTestConn{conn: conn, br: br}
}

func TestWSHubRejectsCrossOrigin(t *testing.T) {
	hub := NewWSHub()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.HandleUpgrade(w, r)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	status, _ := wsHandshake(t, addr, "http://evil.example", "13")
	if status != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin websocket, got %d", status)
	}
	if hub.Stats().OriginRejected != 1 {
		t.Fatalf("expected one origin rejection, got %d", hub.Stats().OriginRejected)
	}
}

func TestWSHubRejectsMissingVersion(t *testing.T) {
	hub := NewWSHub()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.HandleUpgrade(w, r)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	status, _ := wsHandshake(t, addr, "", "")
	if status != http.StatusUpgradeRequired {
		t.Fatalf("expected 426 for missing websocket version, got %d", status)
	}
	if hub.Stats().VersionRejected != 1 {
		t.Fatalf("expected one version rejection, got %d", hub.Stats().VersionRejected)
	}
}

func TestWSHubEvictsOldestClientAtCap(t *testing.T) {
	hub := NewWSHub()
	hub.SetMaxClients(2)
	// The per-IP cap is exercised by its own test; this one needs three
	// sockets from the same address to reach the global eviction path.
	hub.SetMaxPerIP(8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.HandleUpgrade(w, r)
	}))
	defer srv.Close()
	defer hub.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	origin := "http://" + addr

	_, c1 := wsHandshake(t, addr, origin, "13")
	if c1 == nil {
		t.Fatal("first websocket was not upgraded")
	}
	defer c1.conn.Close()

	_, c2 := wsHandshake(t, addr, origin, "13")
	if c2 == nil {
		t.Fatal("second websocket was not upgraded")
	}
	defer c2.conn.Close()

	_, c3 := wsHandshake(t, addr, origin, "13")
	if c3 == nil {
		t.Fatal("third websocket was not upgraded")
	}
	defer c3.conn.Close()

	// The oldest client must receive a 1013 close frame.
	_ = c1.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var header [2]byte
	if _, err := io.ReadFull(c1.br, header[:]); err != nil {
		t.Fatalf("read eviction close frame header: %v", err)
	}
	if header[0]&0x0f != 0x8 {
		t.Fatalf("expected close opcode 0x8, got 0x%x", header[0]&0x0f)
	}
	length := int(header[1] & 0x7f)
	payload := make([]byte, length)
	if _, err := io.ReadFull(c1.br, payload); err != nil {
		t.Fatalf("read eviction close frame payload: %v", err)
	}
	if len(payload) < 2 || binary.BigEndian.Uint16(payload[:2]) != wsCloseTryAgainLater {
		t.Fatalf("expected close code %d, got %v", wsCloseTryAgainLater, payload)
	}

	stats := hub.Stats()
	if stats.Clients != 2 {
		t.Fatalf("expected 2 remaining clients, got %d", stats.Clients)
	}
	if stats.Evicted != 1 {
		t.Fatalf("expected 1 eviction, got %d", stats.Evicted)
	}
}

// writeClientFrame sends one masked (or deliberately unmasked) client frame.
func (c *wsTestConn) writeClientFrame(t *testing.T, fin bool, rsv byte, opcode byte, payload []byte, masked bool) {
	t.Helper()
	b0 := opcode | rsv
	if fin {
		b0 |= 0x80
	}
	frame := []byte{b0}
	var maskBit byte
	if masked {
		maskBit = 0x80
	}
	switch n := len(payload); {
	case n <= 125:
		frame = append(frame, maskBit|byte(n))
	case n <= 65535:
		frame = append(frame, maskBit|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, maskBit|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		frame = append(frame, ext[:]...)
	}
	if masked {
		mask := [4]byte{0x12, 0x34, 0x56, 0x78}
		frame = append(frame, mask[:]...)
		for i, b := range payload {
			frame = append(frame, b^mask[i%4])
		}
	} else {
		frame = append(frame, payload...)
	}
	if _, err := c.conn.Write(frame); err != nil {
		t.Fatalf("write client frame: %v", err)
	}
}

// readServerFrame reads one unmasked server frame.
func readServerFrame(t *testing.T, br *bufio.Reader) (byte, []byte) {
	t.Helper()
	var header [2]byte
	if _, err := io.ReadFull(br, header[:]); err != nil {
		t.Fatalf("read server frame header: %v", err)
	}
	opcode := header[0] & 0x0f
	length := int(header[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read server frame length: %v", err)
		}
		length = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read server frame length: %v", err)
		}
		length = int(binary.BigEndian.Uint64(ext[:]))
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatalf("read server frame payload: %v", err)
	}
	return opcode, payload
}

func newWSHubServer(t *testing.T) (*WSHub, string) {
	t.Helper()
	hub := NewWSHub()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.HandleUpgrade(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(hub.Close)
	return hub, strings.TrimPrefix(srv.URL, "http://")
}

func TestWSHubRejectsUnmaskedClientFrame(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()

	c.writeClientFrame(t, true, 0, 0x9, []byte("ping"), false)
	opcode, payload := readServerFrame(t, c.br)
	if opcode != 0x8 || binary.BigEndian.Uint16(payload[:2]) != wsCloseProtocolError {
		t.Fatalf("expected close 1002 for unmasked frame, got opcode 0x%x payload %v", opcode, payload)
	}
}

func TestWSHubRejectsNonzeroRSV(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()

	c.writeClientFrame(t, true, 0x40, 0x9, nil, true)
	opcode, payload := readServerFrame(t, c.br)
	if opcode != 0x8 || binary.BigEndian.Uint16(payload[:2]) != wsCloseProtocolError {
		t.Fatalf("expected close 1002 for RSV bits, got opcode 0x%x payload %v", opcode, payload)
	}
}

func TestWSHubRejectsOversizedControlFrame(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()

	// A ping with a 126-byte payload must use extended length encoding and is
	// illegal for a control frame regardless of its actual size.
	payload := make([]byte, 126)
	c.writeClientFrame(t, true, 0, 0x9, payload, true)
	opcode, got := readServerFrame(t, c.br)
	if opcode != 0x8 || binary.BigEndian.Uint16(got[:2]) != wsCloseProtocolError {
		t.Fatalf("expected close 1002 for oversized control frame, got opcode 0x%x payload %v", opcode, got)
	}
}

func TestWSHubPingPong(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()

	c.writeClientFrame(t, true, 0, 0x9, []byte("hi"), true)
	opcode, payload := readServerFrame(t, c.br)
	if opcode != 0xA || string(payload) != "hi" {
		t.Fatalf("expected pong with payload, got opcode 0x%x payload %q", opcode, payload)
	}
}

func TestWSHubRejectsInvalidCloseCode(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()

	payload := []byte{0x03, 0xED} // 1005 is reserved and must never appear on the wire
	c.writeClientFrame(t, true, 0, 0x8, payload, true)
	opcode, got := readServerFrame(t, c.br)
	if opcode != 0x8 || binary.BigEndian.Uint16(got[:2]) != wsCloseProtocolError {
		t.Fatalf("expected close 1002 for invalid close code, got opcode 0x%x payload %v", opcode, got)
	}
}

// TestHandleUpgradeFailuresWriteHTTPError covers R-07: rejected upgrades must
// answer with an HTTP error instead of an empty 200.
func TestHandleUpgradeFailuresWriteHTTPError(t *testing.T) {
	hub := NewWSHub()
	const goodKey = "dGhlIHNhbXBsZSBub25jZQ=="
	cases := []struct {
		name    string
		headers map[string]string
	}{
		{
			name:    "missing upgrade",
			headers: map[string]string{"Connection": "Upgrade", "Sec-WebSocket-Key": goodKey, "Sec-WebSocket-Version": "13"},
		},
		{
			name:    "missing connection",
			headers: map[string]string{"Upgrade": "websocket", "Sec-WebSocket-Key": goodKey, "Sec-WebSocket-Version": "13"},
		},
		{
			name:    "missing key",
			headers: map[string]string{"Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Version": "13"},
		},
		{
			name:    "invalid key",
			headers: map[string]string{"Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Key": "not-base64", "Sec-WebSocket-Version": "13"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			if err := hub.HandleUpgrade(rec, req); err == nil {
				t.Fatal("expected HandleUpgrade to fail")
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("expected JSON error body, got Content-Type %q", ct)
			}
		})
	}
}

// TestValidCloseCodeRegistered covers R-08: 1012-1014 are registered codes
// (the hub itself sends 1013), while 1004-1006 and 1015 stay invalid on wire.
func TestValidCloseCodeRegistered(t *testing.T) {
	for _, code := range []uint16{1000, 1001, 1002, 1003, 1007, 1011, 1012, 1013, 1014, 3000, 4999} {
		if !validCloseCode(code) {
			t.Errorf("validCloseCode(%d) = false; want true", code)
		}
	}
	for _, code := range []uint16{0, 999, 1004, 1005, 1006, 1015, 2999, 5000} {
		if validCloseCode(code) {
			t.Errorf("validCloseCode(%d) = true; want false", code)
		}
	}
}

// TestWSHubEchoesEmptyClose covers R-08: a close with no status code is
// answered with an empty close payload, not an invented 1000.
func TestWSHubEchoesEmptyClose(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()
	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))

	c.writeClientFrame(t, true, 0, 0x8, nil, true)
	opcode, payload := readServerFrame(t, c.br)
	if opcode != 0x8 {
		t.Fatalf("expected close opcode 0x8, got 0x%x", opcode)
	}
	if len(payload) != 0 {
		t.Fatalf("expected empty close echo, got payload %v", payload)
	}
}

// TestWSHubAcceptsClientClose1013 covers R-08: a peer-sent 1013 must not be
// treated as a protocol error.
func TestWSHubAcceptsClientClose1013(t *testing.T) {
	_, addr := newWSHubServer(t)
	_, c := wsHandshake(t, addr, "http://"+addr, "13")
	if c == nil {
		t.Fatal("websocket was not upgraded")
	}
	defer c.conn.Close()
	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))

	c.writeClientFrame(t, true, 0, 0x8, []byte{0x03, 0xF5}, true) // 1013
	opcode, payload := readServerFrame(t, c.br)
	if opcode != 0x8 || len(payload) < 2 || binary.BigEndian.Uint16(payload[:2]) != wsCloseTryAgainLater {
		t.Fatalf("expected close echo %d, got opcode 0x%x payload %v", wsCloseTryAgainLater, opcode, payload)
	}
}

func TestFrameBudget(t *testing.T) {
	now := time.Now()
	b := newFrameBudget(20, 40, now)
	for i := 0; i < 40; i++ {
		if !b.allow(now) {
			t.Fatalf("burst frame %d was denied", i)
		}
	}
	if b.allow(now) {
		t.Fatal("expected budget exhausted after burst")
	}
	if !b.allow(now.Add(100 * time.Millisecond)) {
		t.Fatal("expected a token to refill after 100ms at 20 frames/s")
	}
}

// blockingConn blocks Write until released or closed.
type blockingConn struct {
	block     chan struct{}
	started   chan struct{}
	startOnce sync.Once
	closed    chan struct{}
	closeOnce sync.Once
}

func newBlockingConn() *blockingConn {
	return &blockingConn{
		block:   make(chan struct{}),
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (c *blockingConn) Read([]byte) (int, error) { <-c.closed; return 0, io.EOF }
func (c *blockingConn) Write(p []byte) (int, error) {
	c.startOnce.Do(func() { close(c.started) })
	select {
	case <-c.block:
		return len(p), nil
	case <-c.closed:
		return 0, net.ErrClosed
	}
}
func (c *blockingConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}
func (c *blockingConn) LocalAddr() net.Addr              { return testAddr("local") }
func (c *blockingConn) RemoteAddr() net.Addr             { return testAddr("remote") }
func (c *blockingConn) SetDeadline(time.Time) error      { return nil }
func (c *blockingConn) SetReadDeadline(time.Time) error  { return nil }
func (c *blockingConn) SetWriteDeadline(time.Time) error { return nil }

type testAddr string

func (a testAddr) Network() string { return "test" }
func (a testAddr) String() string  { return string(a) }

func newTestWSClient(conn net.Conn) *wsClient {
	return &wsClient{
		conn:      conn,
		bufr:      bufio.NewReader(conn),
		bufw:      bufio.NewWriter(conn),
		send:      make(chan []byte, wsSendQueueDepth),
		done:      make(chan struct{}),
		createdAt: time.Now(),
	}
}

func TestWSClientSendQueueBounded(t *testing.T) {
	conn := newBlockingConn()
	c := newTestWSClient(conn)
	go c.writePump()
	defer c.shutdown(wsCloseGoingAway, "")

	payload := make([]byte, 8)
	if !c.enqueue(payload) {
		t.Fatal("first payload should be accepted")
	}
	<-conn.started // writer is now blocked in Write

	for i := 0; i < wsSendQueueDepth; i++ {
		if !c.enqueue(payload) {
			t.Fatalf("queue should accept %d payloads", wsSendQueueDepth)
		}
	}
	if c.enqueue(payload) {
		t.Fatal("queue exceeded its configured depth")
	}
}

func TestWSHubBroadcastEvictsStalledClient(t *testing.T) {
	hub := NewWSHub()
	conn := newBlockingConn()
	c := newTestWSClient(conn)
	hub.clients[c] = struct{}{}
	go c.writePump()

	// Oversized payloads are dropped, never queued or evicted, and the drop is
	// counted (R-11).
	hub.Broadcast(make([]byte, maxWSQueuedPayloadBytes+1))
	if hub.ClientCount() != 1 || hub.Stats().Evicted != 0 {
		t.Fatal("oversized payload must be dropped without evicting the client")
	}
	if got := hub.Stats().OversizedDropped; got != 1 {
		t.Fatalf("expected oversized drop to be counted once, got %d", got)
	}

	payload := make([]byte, 16)
	hub.Broadcast(payload)
	<-conn.started // writer blocked; queue is now free to fill
	hub.Broadcast(payload)
	hub.Broadcast(payload)
	hub.Broadcast(payload) // queue full -> evict

	if got := hub.ClientCount(); got != 0 {
		t.Fatalf("expected stalled client to be evicted, %d remain", got)
	}
	if got := hub.Stats().Evicted; got != 1 {
		t.Fatalf("expected 1 eviction, got %d", got)
	}
}

// TestWSHubPerIPCap covers B11: one source address may hold at most two
// telemetry sockets; the third upgrade is rejected with 429 and counted.
func TestWSHubPerIPCap(t *testing.T) {
	hub, addr := newWSHubServer(t)
	origin := "http://" + addr

	var held []*wsTestConn
	for i := 0; i < defaultMaxWSPerIP; i++ {
		_, c := wsHandshake(t, addr, origin, "13")
		if c == nil {
			t.Fatalf("connection %d was not upgraded", i)
		}
		held = append(held, c)
	}
	defer func() {
		for _, c := range held {
			_ = c.conn.Close()
		}
	}()

	status, c := wsHandshake(t, addr, origin, "13")
	if c != nil {
		_ = c.conn.Close()
		t.Fatal("third connection from the same IP must be rejected")
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", status)
	}
	if got := hub.Stats().IPRejected; got != 1 {
		t.Fatalf("IPRejected = %d, want 1", got)
	}
}

// hubPerIPSlots sums the per-address reservations. It must return to zero once
// every client is gone (R-B07).
func hubPerIPSlots(hub *WSHub) int {
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	total := 0
	for _, n := range hub.perIP {
		total += n
	}
	return total
}

func waitForHubCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestWSHubPerIPSlotReleaseOnClientClose covers R-B07: closing a telemetry
// socket releases its per-IP reservation so the slot is reusable.
func TestWSHubPerIPSlotReleaseOnClientClose(t *testing.T) {
	hub, addr := newWSHubServer(t)
	origin := "http://" + addr

	_, c1 := wsHandshake(t, addr, origin, "13")
	if c1 == nil {
		t.Fatal("first websocket was not upgraded")
	}
	_, c2 := wsHandshake(t, addr, origin, "13")
	if c2 == nil {
		t.Fatal("second websocket was not upgraded")
	}
	if got := hubPerIPSlots(hub); got != 2 {
		t.Fatalf("per-IP slots = %d, want 2", got)
	}

	_ = c1.conn.Close()
	_ = c2.conn.Close()
	waitForHubCondition(t, "per-IP slots released after client close", func() bool {
		return hubPerIPSlots(hub) == 0
	})

	// With the cap lowered to one, a new upgrade only succeeds if the closed
	// clients' slots were actually released.
	hub.SetMaxPerIP(1)
	_, c3 := wsHandshake(t, addr, origin, "13")
	if c3 == nil {
		t.Fatal("released per-IP slot was not reusable")
	}
	_ = c3.conn.Close()
}

// TestWSHubPerIPSlotReleaseOnEviction covers R-B07: evicting the oldest client
// at the global cap releases that client's per-IP reservation exactly once.
func TestWSHubPerIPSlotReleaseOnEviction(t *testing.T) {
	hub, addr := newWSHubServer(t)
	hub.SetMaxClients(1)
	hub.SetMaxPerIP(8)
	origin := "http://" + addr

	_, c1 := wsHandshake(t, addr, origin, "13")
	if c1 == nil {
		t.Fatal("first websocket was not upgraded")
	}
	_, c2 := wsHandshake(t, addr, origin, "13")
	if c2 == nil {
		t.Fatal("second websocket was not upgraded")
	}

	// HandleUpgrade flushes the 101 before registering the client and evicting
	// the oldest one, so the handshake can return while the eviction is still
	// in flight. Wait for the settled state before asserting (R-C05). The
	// production ordering is intentionally left unchanged in this fix-up.
	waitForHubCondition(t, "eviction settled", func() bool {
		return hub.ClientCount() == 1 && hubPerIPSlots(hub) == 1
	})
	if got := hub.ClientCount(); got != 1 {
		t.Fatalf("clients = %d, want 1 after eviction", got)
	}
	if got := hubPerIPSlots(hub); got != 1 {
		t.Fatalf("per-IP slots = %d, want 1 (evicted client released)", got)
	}

	_ = c2.conn.Close()
	waitForHubCondition(t, "per-IP slots released after evicted survivor closes", func() bool {
		return hubPerIPSlots(hub) == 0
	})
	_ = c1.conn.Close()
}

// TestWSHubPerIPSlotsClearedOnClose covers R-B07: hub shutdown drops every
// per-IP reservation.
func TestWSHubPerIPSlotsClearedOnClose(t *testing.T) {
	hub, addr := newWSHubServer(t)
	origin := "http://" + addr

	_, c1 := wsHandshake(t, addr, origin, "13")
	if c1 == nil {
		t.Fatal("first websocket was not upgraded")
	}
	_, c2 := wsHandshake(t, addr, origin, "13")
	if c2 == nil {
		t.Fatal("second websocket was not upgraded")
	}
	if got := hubPerIPSlots(hub); got != 2 {
		t.Fatalf("per-IP slots = %d, want 2", got)
	}

	hub.Close()
	if got := hubPerIPSlots(hub); got != 0 {
		t.Fatalf("per-IP slots after Close = %d, want 0", got)
	}
	if got := hub.ClientCount(); got != 0 {
		t.Fatalf("clients after Close = %d, want 0", got)
	}

	_ = c1.conn.Close()
	_ = c2.conn.Close()
}
