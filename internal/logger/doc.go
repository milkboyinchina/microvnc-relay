// Package logger implements the relay's slog handler: structured lines to
// stderr, an optional size-rotated disk file (off by default to protect
// SD/eMMC flash), and the fixed-capacity in-memory ring served by
// /api/v1/logs.
//
// Memory bounds (plan §4.4):
//   - one stored line is capped at 2 KiB and sanitized
//     (internal/logger/logger.go:26), and the ring holds at most 512 entries
//     (internal/logger/logger.go:23), so it stays around 1 MiB including
//     per-entry headers;
//   - the ring is a telemetry.RingBuffer allocated once
//     (internal/logger/logger.go:79) and never grows.
//
// WithAttrs/WithGroup clones share one logSink
// (internal/logger/logger.go:42), so concurrent handlers serialize on the same
// mutex instead of racing on rotating-file state.
package logger
