package proxy

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// FuzzParseMode2ID exercises the UltraVNC ID handshake parser with arbitrary
// bytes. It must reject invalid payloads without panicking.
func FuzzParseMode2ID(f *testing.F) {
	f.Add([]byte("ID:1234"))
	f.Add([]byte("ID:1234\n"))
	f.Add([]byte("1234\x00\x00"))
	f.Add([]byte(""))
	f.Add([]byte("ID:"))
	f.Add([]byte("ID:999999999999999999999999999"))

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = parseMode2ID(data)
	})
}

// fuzzMode2Conn is a stub net.Conn that replays a fixed byte slice and then
// reports EOF, so readMode2ID's 250-byte read loop terminates deterministically.
type fuzzMode2Conn struct {
	data []byte
	pos  int
}

func (c *fuzzMode2Conn) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.pos:])
	c.pos += n
	return n, nil
}

func (c *fuzzMode2Conn) Write(p []byte) (int, error)        { return len(p), nil }
func (c *fuzzMode2Conn) Close() error                       { return nil }
func (c *fuzzMode2Conn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (c *fuzzMode2Conn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (c *fuzzMode2Conn) SetDeadline(t time.Time) error      { return nil }
func (c *fuzzMode2Conn) SetReadDeadline(t time.Time) error  { return nil }
func (c *fuzzMode2Conn) SetWriteDeadline(t time.Time) error { return nil }

// FuzzReadMode2ID exercises the full Mode 2 handshake read loop (250-byte
// buffer, newline/null break, EOF handling) plus parseMode2ID, with arbitrary
// peer bytes. It must never panic, hang, or return a non-positive ID with a
// nil error.
func FuzzReadMode2ID(f *testing.F) {
	f.Add([]byte("ID:1234\n"))
	// Standard 250-byte null-padded handshake buffer.
	f.Add([]byte("ID:1234" + strings.Repeat("\x00", 243)))
	f.Add([]byte("1234\x00\x00"))
	f.Add([]byte(""))
	f.Add([]byte("ID:"))
	f.Add([]byte("ID:999999999999999999999999999"))
	f.Add([]byte("ID:-1\n"))
	f.Add([]byte("ID:0\n"))
	f.Add([]byte("\x00"))
	f.Add([]byte("ID:1234\x00RFB 003.008\n"))
	f.Add([]byte(strings.Repeat("A", 300)))
	f.Add([]byte("  ID:42  \n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		conn := &fuzzMode2Conn{data: data}
		id, err := readMode2ID(conn, time.Now().Add(time.Second))
		if err == nil && id <= 0 {
			t.Fatalf("readMode2ID returned id %d with nil error", id)
		}
	})
}
