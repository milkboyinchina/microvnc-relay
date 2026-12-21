package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// mode2PacketLen is the standard 250-byte handshake buffer size used by UltraVNC Mode II and x11vnc.
	mode2PacketLen = 250
	// mode2ViewerGreeting is the 12-byte RFB greeting sent to Mode II viewers before they transmit ID:xxxx.
	mode2ViewerGreeting = "RFB 000.000\n"
	// defaultMode2HandshakeTimeoutSec is the fallback ID:xxxx handshake deadline
	// when connection_limits.mode2_handshake_timeout_sec is unset (<= 0).
	defaultMode2HandshakeTimeoutSec = 5
)

// handshakeTimeout returns the configured Mode 2 ID:xxxx handshake deadline.
func (m *Mode2Manager) handshakeTimeout() time.Duration {
	secs := m.cfg.Runtime().Limits.Mode2HandshakeTimeoutSec
	if secs <= 0 {
		secs = defaultMode2HandshakeTimeoutSec
	}
	return time.Duration(secs) * time.Second
}

// readMode2ID reads the UltraVNC Mode II "ID:xxxx" handshake from conn. The
// deadline is set from Accept() so a stalled peer cannot hold a handshake slot.
// It supports both standard 250-byte null-padded buffers (draining all 250 bytes
// so no padding leaks into the RFB stream) and newline-terminated strings.
func readMode2ID(conn net.Conn, deadline time.Time) (int, error) {
	if !deadline.IsZero() {
		_ = conn.SetReadDeadline(deadline)
	}

	var buf [mode2PacketLen]byte
	total := 0

	for total < mode2PacketLen {
		n, err := conn.Read(buf[total:])
		if n > 0 {
			total += n
			chunk := buf[:total]
			// If the peer sent a newline-terminated line without null padding, stop reading immediately
			// so we never consume subsequent RFB protocol bytes.
			if bytes.IndexByte(chunk, '\x00') == -1 && bytes.IndexByte(chunk, '\n') >= 0 {
				break
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && total > 0 {
				break
			}
			return 0, fmt.Errorf("read Mode 2 ID: %w", err)
		}
	}

	return parseMode2ID(buf[:total])
}

func parseMode2ID(raw []byte) (int, error) {
	// Truncate at first null byte or newline.
	if idx := bytes.IndexByte(raw, '\x00'); idx >= 0 {
		raw = raw[:idx]
	}
	if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
		raw = raw[:idx]
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, errors.New("empty Mode 2 ID payload")
	}

	upper := strings.ToUpper(s)
	if strings.HasPrefix(upper, "ID:") {
		s = strings.TrimSpace(s[3:])
	}

	id, err := strconv.Atoi(s)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid Mode 2 numeric ID %q", s)
	}
	return id, nil
}
