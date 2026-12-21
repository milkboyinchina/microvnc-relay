# ADR 0001: Kernel splice for the forwarding hot path

- Status: Accepted
- Date: 2026-12-22
- Anchors: `internal/proxy/forwarder.go:160-235`,
  `internal/proxy/proxy_linux.go:20-178`, `internal/proxy/proxy_other.go:12`,
  `internal/proxy/splice_stats.go:5-15`

## Context

The relay runs on single-core ARMv6/ARMv7 boards with a < 35 MB RSS budget.
Every proxied VNC byte crosses the relay, so userspace copies cost CPU and
memory bandwidth that the board cannot spare. Bandwidth metering, QoS pacing
and idle timeouts must still work.

## Decision

On Linux, move bytes between two TCP sockets with `splice(2)` through a
16 KiB kernel pipe per direction (`internal/proxy/proxy_linux.go:33-38`,
`internal/proxy/proxy_linux.go:47`). Metered byte counts are derived from the
splice return values, so metering alone never forces a userspace copy
(`internal/proxy/forwarder.go:167-184`). The userspace path stays as a
fallback for non-Linux builds, non-TCP connections, QoS pacing
(`max_session_kbps > 0`), or when pipe/syscall setup fails
(`internal/proxy/forwarder.go:186-235`). Splice engagements and fallbacks are
counted for metrics (`internal/proxy/splice_stats.go:5-15`).

## Consequences

- No userspace buffer on the hot path; kernel pipe memory is bounded at
  2 × 16 KiB per session.
- Unsupported kernels degrade gracefully instead of failing the stream.
- QoS pacing keeps the slower userspace path by design.
- Metering accuracy is tied to successfully spliced bytes, not to reads in
  userspace.
