package proxy

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
)

// benchPayloadSize is the number of bytes relayed per iteration of the
// forwarder benchmark: 256 KiB, a large VNC framebuffer update.
const benchPayloadSize = 256 * 1024

// fillBenchPayload returns a deterministic benchPayloadSize-byte buffer so the
// setup cost stays outside the measured loop.
func fillBenchPayload() []byte {
	payload := make([]byte, benchPayloadSize)
	for i := range payload {
		payload[i] = byte('a' + i%26)
	}
	return payload
}

// BenchmarkForwardStreamUserspaceMetered measures the userspace relay copy
// path of ForwardStream (copyDirection in forwarder.go). The client leg is
// wrapped in a MeteredConn, which defeats the *net.TCPConn type assertions in
// copyDirection, so every chunk goes through the pooled 32 KiB buffer loop
// with atomic session/meter callbacks - the same path QoS-paced
// (MaxSessionKBps) and idle-deadlined (IdleTimeoutSec) streams take when the
// splice fast path cannot be used.
//
// Each iteration relays a 256 KiB payload round-trip (client -> target ->
// client) over a loopback TCP pair and waits for the full ForwardStream
// teardown, so the measurement includes session register/unregister, both
// copy directions, and the MeteredConn counters. The listeners, payload
// buffer and meter are set up once outside the loop; connections are
// per-iteration because ForwardStream closes both legs by contract.
func BenchmarkForwardStreamUserspaceMetered(b *testing.B) {
	clientLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen client side: %v", err)
	}
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen target side: %v", err)
	}

	// Echo target: everything written is read back, so both copy directions
	// carry payload. Handler goroutines are tracked so Cleanup can wait for
	// them (the package TestMain runs goleak.VerifyTestMain).
	var handlers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := targetLn.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func(c net.Conn) {
				defer handlers.Done()
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	b.Cleanup(func() {
		_ = clientLn.Close()
		_ = targetLn.Close()
		<-acceptDone
		handlers.Wait()
	})

	limits := config.DefaultConfig().ConnectionLimits
	limits.IdleTimeoutSec = 0
	limits.MaxSessionKBps = 0
	payload := fillBenchPayload()
	echoBuf := make([]byte, benchPayloadSize)

	meter := NewTrafficMeter(true)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clientConn, err := net.DialTimeout("tcp", clientLn.Addr().String(), 2*time.Second)
		if err != nil {
			b.Fatalf("dial client side: %v", err)
		}
		relaySide, err := clientLn.Accept()
		if err != nil {
			b.Fatalf("accept client side: %v", err)
		}
		targetConn, err := net.DialTimeout("tcp", targetLn.Addr().String(), 2*time.Second)
		if err != nil {
			b.Fatalf("dial target side: %v", err)
		}

		// MeteredConn wrap: forces the userspace copy path and adds per-chunk
		// atomic callbacks on top of the session counters.
		var mcReads, mcWrites atomic.Uint64
		meteredClient := NewMeteredConn(relaySide,
			func(n uint64) { mcReads.Add(n) },
			func(n uint64) { mcWrites.Add(n) },
		)

		sess := meter.RegisterSession("bench-dev", "Bench Device", "mode1", "127.0.0.1:0", "127.0.0.1:0", nil)
		if sess == nil {
			b.Fatal("RegisterSession returned nil")
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			ForwardStream(meteredClient, targetConn, sess, limits, true)
		}()

		if _, err := clientConn.Write(payload); err != nil {
			b.Fatalf("write payload: %v", err)
		}
		_ = clientConn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(clientConn, echoBuf); err != nil {
			b.Fatalf("read echo: %v", err)
		}
		_ = clientConn.Close()
		<-done
		meter.UnregisterSession(sess.ID)

		if mcReads.Load() != benchPayloadSize || mcWrites.Load() != benchPayloadSize {
			b.Fatalf("MeteredConn counters wrong: read=%d write=%d want=%d",
				mcReads.Load(), mcWrites.Load(), benchPayloadSize)
		}
	}
}

// BenchmarkTrafficMeterSampleTick measures the 1 Hz SampleTick work at the
// rated-load session count (32): per-iteration byte deltas on every session
// plus the tick itself (meter lock, session snapshot, delta swap, per-second
// stores). Sessions carry no client conn, so no TCP_INFO syscall is sampled -
// this isolates the meter's own bookkeeping from the kernel probe.
func BenchmarkTrafficMeterSampleTick(b *testing.B) {
	const sessions = 32
	tm := NewTrafficMeter(true)
	for i := 0; i < sessions; i++ {
		if tm.RegisterSession("bench-dev", "Bench Device", "mode1", "127.0.0.1:1", "127.0.0.1:2", nil) == nil {
			b.Fatal("RegisterSession returned nil")
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tm.ForEachSession(func(s *Session) {
			s.AddRx(64 * 1024)
			s.AddTx(32 * 1024)
		})
		tm.SampleTick()
	}
}

// BenchmarkTrafficMeterCounterReads measures the read paths behind
// /api/v1/metrics and /api/v1/sessions: Snapshot(false) (atomic counter
// reads) plus GetSessions (per-session snapshot copies under the read lock),
// with 32 registered sessions carrying live counters.
func BenchmarkTrafficMeterCounterReads(b *testing.B) {
	const sessions = 32
	tm := NewTrafficMeter(true)
	for i := 0; i < sessions; i++ {
		s := tm.RegisterSession("bench-dev", "Bench Device", "mode1", "127.0.0.1:1", "127.0.0.1:2", nil)
		if s == nil {
			b.Fatal("RegisterSession returned nil")
		}
		s.AddRx(64 * 1024)
		s.AddTx(32 * 1024)
	}
	tm.SampleTick()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = tm.Snapshot(false)
		_ = tm.GetSessions()
	}
}
