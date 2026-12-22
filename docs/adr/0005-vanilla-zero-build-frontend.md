# ADR 0005: Vanilla, zero-build frontend

- Status: Accepted
- Date: 2026-12-22
- Anchors: `web/embed.go:5-8`, `internal/web/server.go:83-91,140-147`,
  `web/dist/index.html`, `web/dist/app.js`, `web/dist/util.js`,
  `web/dist/api.js`

## Context

The relay ships as one static binary for ARMv6/ARMv7/ARM64/amd64/Windows.
Operators deploy from a tarball or a systemd unit, often offline, and the
device has no Node toolchain. The UI is a single-page dashboard talking to the
REST API and one telemetry WebSocket.

## Decision

Hand-write the UI as plain HTML, CSS and ES modules under `web/dist`, embed it
with `go:embed` (`web/embed.go:5-8`) and serve it directly through
`http.FileServer` (`internal/web/server.go:83-91`). No bundler, framework or
npm runtime dependency (plan DEC1/DEC15). `app.js` is the controller,
`util.js` holds pure helpers and `api.js` the fetch wrappers. Pure helpers are
tested with `node:test` in dev/CI only (DEC8).

## Consequences

- Builds are reproducible with the Go toolchain alone; no asset pipeline.
- No minification or type checking; the manual QA matrix covers layout.
- The strict CSP (`script-src 'self'`, `style-src 'self'`) works with
  external module files and class-based styling; there are no inline scripts
  or style attributes (`internal/web/server.go:139-149`, findings F52/R-D05).
- Cache busting is manual (query strings or renamed files).
