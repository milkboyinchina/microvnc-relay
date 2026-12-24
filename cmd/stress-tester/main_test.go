package main

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// startTestEchoServer runs a minimal echo target like cmd/synthetic-vnc
// -mode echo: it sends the RFB greeting, echoes every chunk, and reports each
// connection's final read error on the returned channel (nil = clean EOF from
// the client's FIN; non-nil = reset/truncation).
func startTestEchoServer(t *testing.T, corruptByte bool) (string, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	results := make(chan error, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if _, err := io.WriteString(c, "RFB 003.008\n"); err != nil {
					results <- err
					return
				}
				buf := make([]byte, 32*1024)
				corrupted := false
				for {
					n, rerr := c.Read(buf)
					if n > 0 {
						if corruptByte && !corrupted {
							buf[0] ^= 0xff
							corrupted = true
						}
						if _, werr := c.Write(buf[:n]); werr != nil {
							results <- werr
							return
						}
					}
					if rerr != nil {
						if rerr == io.EOF {
							results <- nil
						} else {
							results <- rerr
						}
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), results
}

func TestPumpStreamRemoteDrainsEchoAndClosesCleanly(t *testing.T) {
	addr, results := startTestEchoServer(t, false)
	const total = 256 * 1024
	st := &stats{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// verifyEcho=false matches the remote soak configuration: the bytes must
	// still be drained so Close sends FIN instead of RST.
	pumpStream(ctx, addr, total, 0, false, st)

	if ok, errCount := st.streamsOK.Load(), st.streamsErr.Load(); ok != 1 || errCount != 0 {
		t.Fatalf("pumpStream ok=%d err=%d samples=%v; want ok=1 err=0", ok, errCount, st.samples)
	}
	if got, want := st.bytesRx.Load(), uint64(12+total); got != want {
		t.Fatalf("bytesRx=%d want %d (greeting + drained echo)", got, want)
	}
	select {
	case err := <-results:
		if err != nil {
			t.Fatalf("echo target saw %v; want clean EOF from FIN, not RST", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("echo target did not observe client close")
	}
}

func TestPumpStreamVerifyEchoValidatesPayload(t *testing.T) {
	addr, results := startTestEchoServer(t, false)
	const total = 96 * 1024
	st := &stats{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pumpStream(ctx, addr, total, 0, true, st)

	if ok, errCount := st.streamsOK.Load(), st.streamsErr.Load(); ok != 1 || errCount != 0 {
		t.Fatalf("pumpStream ok=%d err=%d samples=%v; want ok=1 err=0", ok, errCount, st.samples)
	}
	if got, want := st.bytesRx.Load(), uint64(12+total); got != want {
		t.Fatalf("bytesRx=%d want %d", got, want)
	}
	select {
	case err := <-results:
		if err != nil {
			t.Fatalf("echo target saw %v; want clean EOF", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("echo target did not observe client close")
	}
}

func TestPumpStreamVerifyEchoDetectsCorruption(t *testing.T) {
	addr, _ := startTestEchoServer(t, true)
	st := &stats{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pumpStream(ctx, addr, 64*1024, 0, true, st)

	if ok, errCount := st.streamsOK.Load(), st.streamsErr.Load(); ok != 0 || errCount != 1 {
		t.Fatalf("pumpStream ok=%d err=%d; want ok=0 err=1", ok, errCount)
	}
	st.mu.Lock()
	samples := strings.Join(st.samples, "; ")
	st.mu.Unlock()
	if !strings.Contains(samples, "echo mismatch") {
		t.Fatalf("samples=%q; want echo mismatch", samples)
	}
}
