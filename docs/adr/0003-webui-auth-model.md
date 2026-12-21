# ADR 0003: WebUI authentication model

- Status: Accepted
- Date: 2026-12-22
- Anchors: `internal/web/auth.go:112-145,320-357,681-721`,
  `internal/web/rate_limit.go:42-60`, `internal/web/api_auth.go`,
  `internal/web/server.go:55-62`, `internal/config/config.go:36-55`

## Context

The WebUI administers VNC targets and sessions over a LAN or mesh overlay.
TLS is normally terminated outside the relay, so cookies may travel over plain
HTTP. There are no shipped default credentials, and the board cannot afford
unbounded work per login attempt.

## Decision

- `auth.json` next to `config.yaml` is the credential store (0600, created
  with `O_EXCL`). A legacy `security.password_hash` is migrated once and then
  scrubbed from `config.yaml` (`internal/web/auth.go:298-310`).
- First-run setup requires a one-time token written directly to stderr, never
  through the log ring (`internal/web/auth.go:312-322`).
- Passwords use bcrypt at cost 12 behind a single-slot semaphore; concurrent
  callers get `ErrBcryptBusy` after a short wait budget instead of parking
  goroutines (`internal/web/auth.go:47-51,722-760`).
- Password policy is 10–72 bytes, not all whitespace, and different from the
  username, reported through typed errors
  (`internal/web/auth.go:320-357`).
- Sessions live in memory with HttpOnly, `SameSite=Strict` cookies, an
  absolute timeout and an optional idle timeout
  (`internal/web/auth.go:812-950`).
- Login attempts are limited per IP+username with a shorter IP-only backstop
  (`internal/web/rate_limit.go:42-59`).
- Security events go to the bounded audit ring
  (`internal/web/api_helpers.go:37-64`).

## Consequences

- Restarting the relay drops all sessions; `auth.json` must be backed up.
- Setup is impossible without the token printed at first start.
- There is no external identity provider or RBAC; one administrator account.
- Brute-force protection is in-memory and resets on restart.
