# ADR 0002: Fixed-capacity ring buffers for long-running state

- Status: Accepted
- Date: 2026-12-22
- Anchors: `internal/telemetry/ringbuffer.go:5-84`,
  `internal/logger/logger.go:20-29,79`, `internal/proxy/meter.go:14-17,424-433`,
  `internal/web/api_helpers.go:37-64`

## Context

The relay is expected to run for days on flash-backed hardware. Logs, probe
history, bandwidth history and audit events arrive continuously; unbounded
slices or maps would grow until the < 35 MB RSS budget is exhausted, and disk
caching is forbidden.

## Decision

Every long-running collection is a fixed-capacity structure allocated once at
startup, overwriting the oldest entry in O(1):

- generic `telemetry.RingBuffer[T]` (`internal/telemetry/ringbuffer.go:5`) for
  the in-memory log ring (`internal/logger/logger.go:79`) and the 24 h
  bandwidth history (`internal/proxy/meter.go:16,425-433`);
- a fixed `[256]AuditEntry` array with an overwrite index for the audit ring
  (`internal/web/api_helpers.go:37-64`).

Capacities carry hard ceilings: 512 log entries × 2 KiB per line
(`internal/logger/logger.go:20-29`), 1,440 one-minute bandwidth buckets, and
256 audit entries × 512 B fixed fields.

## Consequences

- Memory stays constant regardless of uptime or traffic.
- Oldest data is lost by design; `/api/v1/logs` and `/api/v1/audit` expose a
  bounded snapshot, not full history.
- Snapshot copies cost O(n) only when requested.
- Capacity changes are restart-only.
