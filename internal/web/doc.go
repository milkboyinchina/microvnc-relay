// Package web is the relay's control plane: the embedded WebUI, the REST API,
// authentication, the audit ring, and the telemetry WebSocket hub.
//
// Files: server.go (HTTP server, middleware, connection ceiling), api*.go
// (routes and handlers for auth, devices, metrics, WebSocket and shared
// helpers), auth.go (bcrypt credentials, sessions, first-run setup, password
// policy), rate_limit.go (bounded brute-force limiter), ws_hub.go (bounded
// RFC 6455 telemetry fan-out).
//
// Middleware order is security headers -> no-store for API responses -> access
// control -> cross-origin guard (internal/web/server.go:93-101); the ACL runs
// before any auth or bcrypt work. Memory is bounded: the audit ring holds 256
// fixed entries (internal/web/api_helpers.go:41), each WebSocket client queues
// at most two 64 KiB payloads (internal/web/ws_hub.go:28-33), and the HTTP
// listener admits 256 concurrent connections
// (internal/web/server.go:26). API responses are JSON and never cached.
package web
