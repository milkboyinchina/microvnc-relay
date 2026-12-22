package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"golang.org/x/crypto/bcrypt"
)

// ---------------------------------------------------------------------------
// FuzzWSFrame — telemetry WebSocket frame parser (readPump).
// ---------------------------------------------------------------------------

// fuzzWSConn is a stub net.Conn that replays a fixed byte slice and then
// reports EOF. Write discards output, so readPump's pong/close/shutdown paths
// can never block on a peer.
type fuzzWSConn struct {
	data   []byte
	pos    int
	closed bool
}

func (c *fuzzWSConn) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.pos:])
	c.pos += n
	return n, nil
}

func (c *fuzzWSConn) Write(p []byte) (int, error) { return len(p), nil }

func (c *fuzzWSConn) Close() error {
	c.closed = true
	return nil
}

func (c *fuzzWSConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (c *fuzzWSConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (c *fuzzWSConn) SetDeadline(t time.Time) error      { return nil }
func (c *fuzzWSConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *fuzzWSConn) SetWriteDeadline(t time.Time) error { return nil }

// fuzzWSMaskedFrame builds a valid RFC 6455 client-to-server frame (masked,
// as the protocol requires) for seeding the frame parser.
func fuzzWSMaskedFrame(fin bool, opcode byte, payload []byte) []byte {
	var frame []byte
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	frame = append(frame, b0)
	n := len(payload)
	switch {
	case n <= 125:
		frame = append(frame, byte(0x80|n))
	case n <= 0xFFFF:
		frame = append(frame, byte(0x80|126), byte(n>>8), byte(n))
	default:
		frame = append(frame, byte(0x80|127), 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	mask := [4]byte{0x37, 0xfe, 0xa5, 0x13}
	frame = append(frame, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	return frame
}

// FuzzWSFrame feeds arbitrary bytes to the telemetry WebSocket frame parser
// (readPump) over a stub connection. It must never panic, hang, or leak state:
// every return path unregisters the client and closes the connection.
func FuzzWSFrame(f *testing.F) {
	// Valid masked frames: text, ping (triggers a pong write), pong, close 1000.
	f.Add(fuzzWSMaskedFrame(true, 0x1, []byte("hello")))
	f.Add(fuzzWSMaskedFrame(true, 0x9, []byte("ping")))
	f.Add(fuzzWSMaskedFrame(true, 0xA, nil))
	f.Add(fuzzWSMaskedFrame(true, 0x8, []byte{0x03, 0xE8}))
	// Protocol-error seeds: invalid close code, 1-byte close payload, unknown
	// data opcode, oversized control frame, oversized data frame.
	f.Add(fuzzWSMaskedFrame(true, 0x8, []byte{0x00, 0x64}))
	f.Add(fuzzWSMaskedFrame(true, 0x8, []byte{0x03}))
	f.Add(fuzzWSMaskedFrame(true, 0x3, []byte("x")))
	f.Add(fuzzWSMaskedFrame(true, 0x9, bytes.Repeat([]byte("p"), 200)))
	f.Add(fuzzWSMaskedFrame(true, 0x1, bytes.Repeat([]byte("a"), 5000)))
	// Fragmented message: first fragment (fin=0) then final continuation.
	f.Add(append(
		fuzzWSMaskedFrame(false, 0x1, []byte("frag")),
		fuzzWSMaskedFrame(true, 0x0, []byte("!"))...,
	))
	// Raw edge cases: immediate EOF, unmasked frame, nonzero RSV, 127-length
	// overflow, truncated mask.
	f.Add([]byte{})
	f.Add([]byte{0x81, 0x00})
	f.Add([]byte{0xC1, 0x81, 0, 0, 0, 0})
	f.Add([]byte{0x81, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x7F})
	f.Add([]byte{0x81, 0x85, 0x11, 0x22})

	f.Fuzz(func(t *testing.T, data []byte) {
		conn := &fuzzWSConn{data: data}
		h := NewWSHub()
		c := &wsClient{
			conn:      conn,
			bufr:      bufio.NewReader(conn),
			bufw:      bufio.NewWriter(conn),
			ip:        "192.0.2.1",
			send:      make(chan []byte, wsSendQueueDepth),
			done:      make(chan struct{}),
			createdAt: time.Now(),
		}
		h.mu.Lock()
		h.clients[c] = struct{}{}
		h.perIP[c.ip]++
		h.mu.Unlock()

		pumpDone := make(chan struct{})
		go func() {
			defer close(pumpDone)
			h.readPump(c)
		}()
		<-pumpDone

		if got := h.ClientCount(); got != 0 {
			t.Fatalf("readPump returned but %d client(s) still registered", got)
		}
		if !conn.closed {
			t.Fatal("readPump returned without closing the connection")
		}
	})
}

// ---------------------------------------------------------------------------
// FuzzDeviceJSON — POST /api/v1/devices binding.
// ---------------------------------------------------------------------------

// FuzzDeviceJSON feeds arbitrary bytes to the device-create binding:
// MaxBytesReader + JSON decode into config.DeviceConfig + the serialized
// device transaction (duplicate/limit checks, config validation, error
// mapping). It must always answer with a bounded HTTP status and a JSON
// envelope, never panic or hang.
func FuzzDeviceJSON(f *testing.F) {
	f.Add([]byte(`{"id":"kiosk-01","name":"Kiosk","host":"192.168.1.10","port":5900,"virtual_port":5901,"mode2_id":1,"vnc_server_type":"tigervnc","enabled":true}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(``))
	f.Add([]byte(`null`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{"id":"A!","host":"h","port":70000,"virtual_port":-1,"mode2_id":-5}`))
	// Lone surrogates decode to invalid UTF-8 in the struct fields.
	f.Add([]byte(`{"id":"\ud800","name":"\ud800","host":"\ud800"}`))
	f.Add([]byte(`{"port":"not-an-int"}`))
	f.Add([]byte(`{"id":123,"name":456}`))
	f.Add([]byte(`{"virtual_port":1e400}`))
	// Oversized fields against the validator ceilings.
	f.Add([]byte(`{"id":"` + strings.Repeat("a", 300) + `"}`))
	f.Add([]byte(`{"name":"` + strings.Repeat("x", 5000) + `"}`))
	// Port collisions: WebUI port (8080) and Mode 2 reverse port (5500).
	f.Add([]byte(`{"id":"vp-web","virtual_port":8080}`))
	f.Add([]byte(`{"id":"vp-m2","virtual_port":5500}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg := config.DefaultConfig()
		api := NewAPIHandler(cfg, "", nil, nil, nil, nil, nil, nil, "fuzz")
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/devices", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")

		api.handleDeviceCreate(w, r)

		resp := w.Result()
		if resp.StatusCode < 100 || resp.StatusCode > 599 {
			t.Fatalf("unexpected status code %d", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("unexpected content type %q", ct)
		}
	})
}

// ---------------------------------------------------------------------------
// FuzzAuthJSON — auth.json parsing surface.
// ---------------------------------------------------------------------------

// FuzzAuthJSON feeds arbitrary bytes to the auth.json parsing surface:
// json.Unmarshal into authFilePayload (including the RFC 3339 updated_at
// field), the acceptance gate (non-empty username + bcrypt-prefixed hash,
// auth.go:207), and the timing-equalizer cost derivation (parse-only
// bcrypt.Cost, auth.go:672).
//
// The expensive bcrypt.GenerateFromPassword branches are intentionally
// excluded: the cost is attacker-influenced via the stored hash (a fuzzed
// $2a$31$ hash would turn a parse fuzz into a multi-minute bcrypt), so only
// the O(1) parse paths are exercised here.
func FuzzAuthJSON(f *testing.F) {
	const validHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	f.Add([]byte(`{"username":"admin","password_hash":"` + validHash + `","updated_at":"2026-12-22T00:00:00Z"}`))
	f.Add([]byte(`{"username":"","password_hash":"` + validHash + `"}`))
	f.Add([]byte(`{"username":"admin","password_hash":"not-a-hash"}`))
	f.Add([]byte(`{"username":"admin","password_hash":"$2a$10$short"}`))
	f.Add([]byte(`{"username":"admin","password_hash":"$2a$31$AAAAAAAAAAAAAAAAAAAAAA.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(``))
	f.Add([]byte(`null`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{"updated_at":"not-a-time"}`))
	f.Add([]byte(`{"username":123,"password_hash":456}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		var payload authFilePayload
		if err := json.Unmarshal(data, &payload); err != nil {
			return // garbage input: the loader treats the file as corrupt
		}
		// Acceptance gate exactly as initCredentials applies it.
		if payload.Username != "" && isBcryptHash(payload.PasswordHash) {
			// Cost derivation is parse-only; never hash an attacker-chosen cost.
			_, _ = bcrypt.Cost([]byte(payload.PasswordHash))
		}
	})
}
