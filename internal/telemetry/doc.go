// Package telemetry provides the relay's observability primitives: a generic
// fixed-capacity ring buffer and the Hop 2 TCP SYN probe engine.
//
// RingBuffer (internal/telemetry/ringbuffer.go:8) allocates its backing array
// once and overwrites the oldest entry in O(1); it backs the in-memory log ring
// and the 24 h bandwidth history. Pinger (internal/telemetry/pinger.go:66)
// probes registered targets through a four-slot semaphore
// (internal/telemetry/pinger.go:16) shared by the background scheduler, manual
// sweeps and the /test endpoint; exhaustion returns ErrProbeBusy instead of
// queueing goroutines. TCP_INFO extraction is split per OS
// (internal/telemetry/tcpinfo_linux.go, internal/telemetry/tcpinfo_other.go)
// so cross-builds never break.
package telemetry
