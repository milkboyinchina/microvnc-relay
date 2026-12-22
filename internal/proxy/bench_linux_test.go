//go:build linux

package proxy

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkSpliceMetered measures spliceMetered (proxy_linux.go) directly: a
// 1 MiB payload is written into the feeder socket and moved to a discard sink
// through the kernel pipe via splice(2), with the onBytes callback accounting
// each chunk. This runs the real kernel splice path on loopback TCP; if the
// kernel refuses splice (EINVAL/ENOSYS) spliceMetered reports handled=false
// and the benchmark fails loudly instead of silently measuring the userspace
// fallback. The listeners, payload and discard server are set up once outside
// the loop; connections are per-iteration because spliceMetered consumes the
// feeder to EOF by contract.
func BenchmarkSpliceMetered(b *testing.B) {
	sinkLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen sink: %v", err)
	}
	feedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen feeder: %v", err)
	}

	// Discard server for the sink side. Handler goroutines are tracked so
	// Cleanup can wait for them (the package TestMain runs
	// goleak.VerifyTestMain).
	var handlers sync.WaitGroup
	sinkDone := make(chan struct{})
	go func() {
		defer close(sinkDone)
		for {
			c, err := sinkLn.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func(c net.Conn) {
				defer handlers.Done()
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()

	b.Cleanup(func() {
		_ = sinkLn.Close()
		_ = feedLn.Close()
		<-sinkDone
		handlers.Wait()
	})

	payload := make([]byte, 1<<20) // 1 MiB
	for i := range payload {
		payload[i] = byte(i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		feedPeer, err := net.DialTimeout("tcp", feedLn.Addr().String(), 2*time.Second)
		if err != nil {
			b.Fatalf("dial feeder: %v", err)
		}
		feedRelay, err := feedLn.Accept()
		if err != nil {
			b.Fatalf("accept feeder: %v", err)
		}
		sinkConn, err := net.DialTimeout("tcp", sinkLn.Addr().String(), 2*time.Second)
		if err != nil {
			b.Fatalf("dial sink: %v", err)
		}

		var moved atomic.Uint64
		feedErr := make(chan error, 1)
		go func() {
			_, err := feedPeer.Write(payload)
			// FIN after the queued payload -> EOF for the splice reader.
			_ = feedPeer.Close()
			feedErr <- err
		}()

		handled, total, err := spliceMetered(
			sinkConn.(*net.TCPConn),
			feedRelay.(*net.TCPConn),
			func(n uint64) { moved.Add(n) },
			0,
		)
		if ferr := <-feedErr; ferr != nil {
			b.Fatalf("feed write: %v", ferr)
		}
		_ = feedRelay.Close()
		_ = sinkConn.Close()

		if err != nil {
			b.Fatalf("spliceMetered: %v", err)
		}
		if !handled {
			b.Fatal("splice did not engage (handled=false); kernel splice unavailable on this host")
		}
		if total != int64(len(payload)) || moved.Load() != uint64(len(payload)) {
			b.Fatalf("splice moved %d bytes (callback %d), want %d", total, moved.Load(), len(payload))
		}
	}
}
