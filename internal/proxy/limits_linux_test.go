//go:build linux

package proxy

import (
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestRejectConnUnwrapsMeteredConn proves the linger-0 option reaches the real
// TCP socket through the MeteredConn wrapper: the peer observes a reset
// instead of a clean FIN/EOF.
func TestRejectConnUnwrapsMeteredConn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	peer := <-accepted
	defer peer.Close()

	wrapped := NewMeteredConn(client, nil, nil)
	RejectConn(wrapped)

	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	_, readErr := peer.Read(buf)
	if !errors.Is(readErr, syscall.ECONNRESET) {
		t.Fatalf("expected ECONNRESET from linger-0 close, got %v", readErr)
	}
}

func TestSpliceStreamErrorClassification(t *testing.T) {
	if got := spliceStreamError("splice", io.EOF); got != io.EOF {
		t.Fatalf("EOF must pass through unchanged, got %v", got)
	}
	if got := spliceStreamError("splice", net.ErrClosed); !errors.Is(got, net.ErrClosed) {
		t.Fatalf("closed socket must stay recognizable, got %v", got)
	}
	fatal := spliceStreamError("splice write", unix.EPIPE)
	if !errors.Is(fatal, unix.EPIPE) {
		t.Fatalf("fatal error lost its cause: %v", fatal)
	}
	if !strings.Contains(fatal.Error(), "splice write") {
		t.Fatalf("fatal error lacks operation context: %v", fatal)
	}
}
