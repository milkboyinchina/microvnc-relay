// Package proxy implements the relay's VNC data plane: Mode 1 port-mapped
// listeners, Mode 2 UltraVNC reverse/viewer pairing, and the shared forwarding
// engine, session meter and admission control.
//
// ForwardStream (internal/proxy/forwarder.go:79) relays bytes in both
// directions. On Linux a kernel splice(2) path
// (internal/proxy/proxy_linux.go:47) avoids userspace copies whenever QoS
// pacing is off and both ends are TCP; metering is derived from splice return
// values, so live counters do not force a copy. Other platforms and
// unsupported kernels fall back to a pooled 32 KiB userspace buffer
// (internal/proxy/forwarder.go:22,192). Half-close is explicit: one
// direction's EOF half-closes the peer and the opposite direction gets a
// bounded drain window (internal/proxy/forwarder.go:132).
//
// Everything is bounded: pending handshakes via Semaphore
// (internal/proxy/limits.go:15), process-wide session caps via
// AdmissionController (internal/proxy/limits.go:76), 64 pending Mode 2
// servers and viewers (internal/proxy/mode2_pairing.go:22-25), and 1,440
// one-minute bandwidth buckets (internal/proxy/meter.go:16).
package proxy
