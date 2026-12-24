# μVNC Relay HTTP API reference

This document is the reference for the `/api/v1` HTTP surface served by the
embedded WebUI (`internal/web`). It was written against the route table in
`internal/web/api.go:124-189` and the handlers in `internal/web/api_*.go`.
The companion machine-readable specification is [`openapi.yaml`](openapi.yaml)
(OpenAPI 3.1).

- **Base URL:** `http://<server.web_bind>` (default `0.0.0.0:8080`). When
  `features.webui_enabled: false` (Headless Pure Relay) the whole HTTP server,
  and therefore every endpoint below, is not started
  (`internal/web/server.go:355-358`).
- **Content type:** every JSON response is `application/json`. Request bodies
  are JSON unless stated otherwise.
- **Version:** the API is unversioned beyond the `/api/v1` prefix. Fields may be
  added in minor releases; clients must ignore unknown fields.

Source anchors are given as `path:line` for the handler that implements each
operation.

---

## 1. Cross-cutting behavior

### 1.1 Middleware stack

Every request passes through, outermost first
(`internal/web/server.go:93-101`):

| Order | Middleware | Effect |
|---:|---|---|
| 1 | `securityHeaders` | Adds CSP, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `Permissions-Policy`, `Cross-Origin-Opener-Policy: same-origin`, and HSTS when `secure_cookies` is enabled (`internal/web/server.go:152-169`). |
| 2 | `noStoreAPI` | For every path under `/api/`: `Cache-Control: no-store` and `Pragma: no-cache` (`internal/web/server.go:310-318`). JSON writers also set `Cache-Control: no-store` (`internal/web/api_helpers.go:25-31`). |
| 3 | `accessControl` | Rejects source IPs outside `access_control.allowed_subnets` with **403**. Runs before authentication. For `/api/*` the body is the JSON error envelope; assets get `text/plain` (`internal/web/server.go:179-195`). |
| 4 | `crossOriginGuard` | For `POST`/`PUT`/`DELETE`/`PATCH`: if `Origin` (or, when absent, `Referer`) is present it must match the request `Host`, otherwise **403** `{"error":"cross-origin request rejected"}`. Requests with neither header (curl, scripts) pass (`internal/web/server.go:201-227`). |

Clients behind a reverse proxy must preserve the real source address: the
server deliberately does not trust `X-Forwarded-For`
(`internal/web/rate_limit.go:90-101`).

### 1.2 Authentication

The management plane uses an in-memory session cookie
(`internal/web/auth.go:890-950`):

- Cookie name: `uvnc_session`; when `security.secure_cookies: true` the
  written cookie is `__Host-uvnc_session` (the legacy name is still accepted on
  reads during the transition).
- Attributes: `HttpOnly`, `SameSite=Strict`, `Path=/`, `MaxAge`/`Expires` from
  `security.session_timeout_minutes` (default 1440), `Secure` when configured.
- An optional idle timeout (`security.session_idle_timeout_minutes`) slides on
  every validated request.
- `security.auth_enabled: false` disables the session gate: `RequireAuth`
  passes every request through and `GET /api/v1/auth/status` reports
  `authenticated: true`.
- First-run setup is token-gated: the one-time token is printed to
  stderr/journal, never served over HTTP (`internal/web/auth.go:272-293`).
- Password policy: 10–72 bytes, not all whitespace, different from the
  username (`internal/web/auth.go:320-357`).

Protected requests can also fail with:

| Status | Body | When |
|---|---|---|
| 401 | `{"error":"unauthorized"}` | No/expired session while auth is enabled (`internal/web/auth.go:878-882`). |
| 403 | `{"error":"setup_required"}` | Auth is enabled but first-run setup is incomplete (`internal/web/auth.go:866-869`). |
| 503 | `{"error":"auth_file_broken","remedy":"delete auth.json and restart"}` | `auth.json` exists but is unreadable/invalid (`internal/web/auth.go:870-876`). |

### 1.3 Error envelope

All handler-generated errors are JSON:

```json
{"error": "human readable message"}
```

Some errors add a machine-readable `code` or other fields:
`{"error": "...", "code": "invalid_password" | "invalid_current_password"}`,
`{"error": "...", "retry_after_seconds": 2}` for 429 responses. Validation
errors from the device/config layer use the message text only
(`internal/web/api_helpers.go:33-35`, `internal/web/api_devices.go:362-377`).

### 1.4 Method handling (405 + `Allow`)

Each path is registered per method with Go 1.22 `ServeMux` patterns plus a
method-less fallback (`internal/web/api.go:87-119`). An unsupported method on a
known path returns:

- HTTP **405**, `Content-Type: application/json`, body
  `{"error":"Method not allowed"}`, and an `Allow` header listing the supported
  methods in registration order.

For **protected** paths the 405 fallback is itself wrapped in `RequireAuth`, so
an unauthenticated wrong-method request gets **401** without an `Allow` header
(no route-shape leak). With a valid session it gets the 405 + `Allow`
(`internal/web/api.go:99-118`, verified by `TestRouteMethodMatrix` and
`TestRouteMethodMatrixRequiresAuth` in `internal/web/web_test.go:872-1015`).

Unknown paths under `/api/` return **404** `{"error":"Not found"}` as JSON
instead of the static file server's text 404 (`internal/web/api.go:184-188`).

### 1.5 Rate limiting and `Retry-After`

Login, setup and password change share one bounded in-memory limiter keyed by
IP+username (15-minute lockout) with a shorter IP-only backstop (2 minutes)
(`internal/web/rate_limit.go:18-25,45-76`). Limiter keys trim and case-fold the
username, unmap IPv4-mapped IPv6, group IPv6 by /64, and cap the map at 256
entries; when every entry is locked new attempts fail closed.

After 3 failed attempts for a pair a **time-based progressive delay** applies:
the handler returns **429** with a JSON body and `Retry-After` without verifying
credentials while the delay is active. The delay is 1.5 s after the 3rd
failure, 3 s after the 4th, capped at 30 s; once it expires attempts proceed
normally, so the correct password is accepted after waiting. The 5th failure
reaches the 15-minute pair lockout (plus the 2-minute IP-only backstop), which
rejects all attempts until it expires. A successful login or password change
clears the pair's failure state. `ErrBcryptBusy` also returns 429 with
`Retry-After: 2` while another bcrypt operation is in flight.

### 1.6 Endpoint summary

18 operations on 16 paths. "Auth" means the `RequireAuth` session gate.

| Method | Path | Auth | Success | Handler anchor |
|---|---|---|---|---|
| GET | `/api/v1/auth/status` | no | 200 | `internal/web/api_auth.go:13-27` |
| POST | `/api/v1/auth/setup` | no | 200 | `internal/web/api_auth.go:30-120` |
| POST | `/api/v1/login` | no | 200 | `internal/web/api_auth.go:123-209` |
| POST | `/api/v1/logout` | no | 200 | `internal/web/api_auth.go:212-218` |
| POST | `/api/v1/auth/password` | yes | 200 | `internal/web/api_auth.go:224-300` |
| GET | `/api/v1/audit` | yes | 200 | `internal/web/api_auth.go:304-309` |
| GET | `/api/v1/devices` | yes | 200 | `internal/web/api_devices.go:17-28` |
| POST | `/api/v1/devices` | yes | 201 | `internal/web/api_devices.go:31-93` |
| PUT | `/api/v1/devices/{id}` | yes | 200 | `internal/web/api_devices.go:155-225` |
| DELETE | `/api/v1/devices/{id}` | yes | 200 | `internal/web/api_devices.go:227-267` |
| POST | `/api/v1/devices/{id}/test` | yes | 200 | `internal/web/api_devices.go:121-153` |
| GET | `/api/v1/sessions` | yes | 200 | `internal/web/api_metrics.go:19-25` |
| DELETE | `/api/v1/sessions/{id}` | yes | 200 | `internal/web/api_metrics.go:28-59` |
| GET | `/api/v1/metrics` | yes | 200 | `internal/web/api_metrics.go:62-65` |
| GET | `/api/v1/metrics/history` | yes | 200 | `internal/web/api_metrics.go:77-89` |
| GET | `/api/v1/logs` | yes | 200 | `internal/web/api_metrics.go:92-98` |
| POST | `/api/v1/system/reset-counters` | yes | 200 | `internal/web/api_metrics.go:120-146` |
| GET | `/api/v1/ws/telemetry` | yes | 101 | `internal/web/api_ws.go:8-17` |

`Allow` values per path: `auth/status` → `GET`; `auth/setup`, `login`,
`logout`, `auth/password`, `system/reset-counters` → `POST`; `audit`, `sessions`,
`metrics`, `metrics/history`, `logs`, `ws/telemetry` → `GET`; `devices` →
`GET, POST`; `devices/{id}` → `PUT, DELETE`; `devices/{id}/test` → `POST`;
`sessions/{id}` → `DELETE`.

---

## 2. Authentication endpoints

### GET /api/v1/auth/status

Reports the auth configuration and the caller's session state. Public.

`internal/web/api_auth.go:13-27`

**Response 200**

```json
{
  "auth_enabled": true,
  "authenticated": false,
  "setup_required": false,
  "auth_broken": false,
  "secure_cookies": false,
  "version": "0.1.0-alpha",
  "password_min_bytes": 10,
  "password_max_bytes": 72
}
```

| Field | Type | Meaning |
|---|---|---|
| `auth_enabled` | bool | `security.auth_enabled`. |
| `authenticated` | bool | True when auth is disabled or the session cookie is valid. |
| `setup_required` | bool | First-run setup has not completed. |
| `auth_broken` | bool | `auth.json` exists but is invalid. |
| `secure_cookies` | bool | Cookie is `Secure` and named `__Host-uvnc_session`. |
| `version` | string | Build version injected at link time. |
| `password_min_bytes` / `password_max_bytes` | int | 10 / 72 (bcrypt limit). |

No other status is produced by the handler.

### POST /api/v1/auth/setup

Completes first-run setup. Public, but only valid while `setup_required` is
true and a one-time token is pending.

`internal/web/api_auth.go:30-120`

**Request**

```json
{"username": "admin", "password": "correct horse battery", "setup_token": "<token>"}
```

`setup_token` may instead be sent as the `X-Setup-Token` header. Body limited
to 64 KiB.

**Response 200** `{"ok": true}` and `Set-Cookie` with a new session.

**Status codes**

| Status | Body / condition |
|---|---|
| 400 | `{"error":"Invalid JSON payload"}` |
| 400 | `{"error":"<policy message>","code":"invalid_password"}` (10–72 bytes, whitespace, same as username) |
| 400 | `{"error":"Username cannot be empty"}` |
| 403 | `{"error":"Invalid or expired setup token"}` |
| 403 | `{"error":"Administrator credentials have already been configured"}` |
| 403 | `{"error":"auth.json exists but is invalid; delete it and restart to reset credentials"}` |
| 429 | `{"error":"Too many failed setup attempts. ...","retry_after_seconds":N}` + `Retry-After` |
| 429 | `{"error":"Credential hashing is busy. Retry shortly.","retry_after_seconds":2}` |
| 500 | `{"error":"Failed to persist administrator credentials"}` |
| 500 | `{"error":"Credentials saved, but session creation failed; please log in"}` |

### POST /api/v1/login

Exchanges username/password for a session cookie. Public.

`internal/web/api_auth.go:123-209`

**Request** `{"username": "admin", "password": "..."}` (≤ 64 KiB)

**Response 200** `{"ok": true}` + `Set-Cookie`.

**Status codes**

| Status | Body / condition |
|---|---|
| 400 | `{"error":"Invalid JSON payload"}` |
| 401 | `{"error":"Invalid credentials"}` |
| 429 | Lockout/throttle: `{"error":"Too many failed login attempts. ...","retry_after_seconds":N}` + `Retry-After` |
| 429 | Bcrypt busy: `{"error":"Credential verification is busy. Retry shortly.","retry_after_seconds":2}` |
| 503 | `{"error":"auth.json is invalid; delete it and restart to reset credentials"}` |
| 500 | `{"error":"Authentication is temporarily unavailable"}` / `{"error":"Session creation failed"}` |

### POST /api/v1/logout

Revokes the presented session (if any) and clears both cookie names. Public
and idempotent. `internal/web/api_auth.go:212-218`

**Response 200** `{"ok": true}` plus an expired `Set-Cookie` for both
`uvnc_session` and `__Host-uvnc_session` (`ClearSessionCookie`,
`internal/web/auth.go:937-950`).

### POST /api/v1/auth/password

Changes the administrator password. Requires auth. The current session stays
valid; all other sessions are revoked.

`internal/web/api_auth.go:224-300`

**Request**

```json
{"current_password": "...", "new_password": "..."}
```

**Response 200** `{"ok": true, "revoked_sessions": 2}`

**Status codes**

| Status | Body / condition |
|---|---|
| 400 | `{"error":"Invalid JSON payload"}` |
| 400 | `{"error":"<policy message>","code":"invalid_password"}` |
| 400 | `{"error":"Current password is incorrect","code":"invalid_current_password"}` |
| 400 | `{"error":"Administrator credentials are not configured"}` |
| 401 | `{"error":"unauthorized"}` (session gate) |
| 429 | Lockout/throttle or bcrypt busy (`Retry-After`) |
| 503 | `{"error":"auth.json is invalid; delete it and restart to reset credentials"}` |
| 500 | `{"error":"Failed to change password"}` |

### GET /api/v1/audit

Returns the bounded security audit ring. Requires auth.
`internal/web/api_auth.go:304-309`

**Response 200**

```json
{"entries": [{"timestamp": 1766400000000, "time": "2026-12-22 05:00:00",
              "actor_ip": "100.64.0.5", "action": "device_add",
              "target": "lab-rpi", "outcome": "success"}],
 "capacity": 256}
```

Entries are chronological (oldest first), at most 256. `timestamp` is Unix
milliseconds. Recorded actions include `login`, `setup`, `password_change`,
`device_add`, `device_update`, `device_delete`, `session_disconnect` and
`reset_counters`; outcomes are action-specific (`success`, `failure`,
`invalid_token`, `locked`, `throttled`, `busy`, `rolled_back`, `error`,
`not_found`, ...). Ring definition: `internal/web/api_helpers.go:37-135`.

---

## 3. Device endpoints

Device objects (`config.DeviceConfig`, `internal/config/config.go:119-128`):

```json
{
  "id": "lab-rpi",
  "name": "Lab Raspberry Pi",
  "host": "192.168.1.50",
  "port": 5900,
  "virtual_port": 5910,
  "mode2_id": 0,
  "vnc_server_type": "",
  "enabled": true
}
```

Validation (enforced on load, reload and every API call,
`internal/config/config_validate.go:159-266`):

- `id`: required, matches `^[a-z0-9][a-z0-9._-]{0,63}$`, unique
  (case-sensitive).
- `name`: required and non-empty after trimming, ≤ 128 runes.
- `host`: required (≤ 255 chars, bare hostname/IP, no `scheme://`, no
  whitespace) unless the device is Mode 2 reverse-only (`mode2_id > 0` and
  `virtual_port == 0`).
- `port`: 0 or 1–65535. `1`–`65535` for normal devices; `0` is accepted only
  for a Mode 2 reverse-only device (`mode2_id > 0` and `virtual_port == 0`).
  Negative or > 65535 values are rejected everywhere (`valid range 0-65535`).
- `virtual_port`: 0 or 1–65535. `0` = no Mode 1 listener (any device);
  `1`–`65535` otherwise, unique, and must not collide with the WebUI or Mode 2
  ports. Negative or > 65535 values are rejected everywhere.
- `mode2_id`: 0–999999. `0` = no Mode 2 pairing; positive values (six digits
  max) must be unique across devices.
- `vnc_server_type`: optional, ≤ 64 bytes, no control characters.

The device count is capped by `connection_limits.max_devices` (default 64,
hard ceiling 256).

All device endpoints require auth and are serialized by one transaction lock
(`internal/web/api_devices.go:297-319`): persist → activate listeners →
rollback on activation failure. The response always reflects the final state.

### GET /api/v1/devices

`internal/web/api_devices.go:17-28`

**Response 200**

```json
{
  "devices": [ { /* Device */ } ],
  "statuses": {
    "lab-rpi": {"device_id": "lab-rpi", "online": true, "target_rtt_ms": 1.8,
                "last_checked": "2026-12-22T05:00:00Z", "last_error": ""}
  },
  "bind_errors": {"lab-rpi": "listen tcp 0.0.0.0:5910: bind: address already in use"}
}
```

`statuses` maps device ID → latest Hop 2 probe
(`telemetry.DeviceProbeStatus`, `internal/telemetry/pinger.go:33-39`);
`bind_errors` contains Mode 1 virtual-port bind failures. Both maps are
`{}` when empty in a normal daemon; they are `null` only if the component is
not wired.

### POST /api/v1/devices

Creates a device. Body ≤ 1 MiB.

`internal/web/api_devices.go:31-93`

**Request** a device object: `id` and `name` are required; `host` and `port`
are required unless the device is Mode 2 reverse-only. Omitted optional fields
decode to their zero values (`0`, `""`, `false`).

**Response 201**

```json
{"ok": true, "device": { /* Device */ }, "bind_error": "", "bind_errors": {}}
```

**Response 409 (activation failed, change rolled back)**

```json
{"ok": false, "error": "device activation failed; change rolled back",
 "device": { /* Device */ }, "bind_error": "...", "bind_errors": {"id": "..."}}
```

**Other status codes**

| Status | Condition |
|---|---|
| 400 | Invalid JSON, or validation error (message from the config validator) |
| 409 | `device ID already exists`, `device limit reached: max_devices=N`, or `config.ErrConflict` (e.g. virtual port collision) |
| 500 | `{"error":"Failed to persist target configuration"}` |

### PUT /api/v1/devices/{id}

Replaces a device. `{id}` must be a valid slug; the body `id` may be omitted
(it defaults to the path) but may not differ from the path.

`internal/web/api_devices.go:155-225`

**Response 200** `{"ok": true, "device": {...}, "bind_error": "", "bind_errors": {}}`

**Response 409 (rollback)** same shape as POST.

**Status codes:** 400 invalid ID / invalid JSON / `device ID cannot be
changed` / validation; 404 `device not found`; 409 conflict or rollback; 500
persistence failure.

### DELETE /api/v1/devices/{id}

`internal/web/api_devices.go:227-267`

**Response 200** `{"ok": true}`

**Status codes:** 400 invalid ID; 404 `device not found`; 409 conflict; 500
`{"error":"device delete activation failed; change rolled back"}`.

### POST /api/v1/devices/{id}/test

Runs an immediate Hop 2 TCP probe for one device.
`internal/web/api_devices.go:121-153`

**Response 200** a `DeviceProbeStatus` object (fields in §6.2).

**Status codes**

| Status | Body / condition |
|---|---|
| 400 | `{"error":"Invalid device ID"}` / `{"error":"Latency pinger disabled"}` |
| 404 | `{"error":"Device not found"}` |
| 429 | `{"error":"Probe scheduler is busy. Retry shortly.","retry_after_seconds":1}` + `Retry-After: 1` |
| 503 | `{"error":"Probe scheduler is shutting down"}` |
| 500 | `{"error":"Probe failed"}` |

### Device subtree fallbacks

Path shapes that the `{id}` pattern cannot match are handled explicitly
(`internal/web/api_devices.go:104-119`), after auth:

| Request | Response |
|---|---|
| `/api/v1/devices/<id>/` or one extra segment, any method other than the registered ones | 405 + `Allow: PUT, DELETE` |
| `/api/v1/devices/<id>/test` with a non-POST method | 405 + `Allow: POST` |
| `/api/v1/devices/...` anything else | 404 `{"error":"Not found"}` |

---

## 4. Session, metrics, logs, reset

### GET /api/v1/sessions

`internal/web/api_metrics.go:19-25`

**Response 200** `{"sessions": [ { /* Session */ } ]}` — `[]` when none.

### DELETE /api/v1/sessions/{id}

Closes an active VNC session. `internal/web/api_metrics.go:28-59`

**Response 200** `{"ok": true}`

**Status codes:** 400 `{"error":"Missing session ID"}` for `/sessions/`;
404 `{"error":"Session not found or already closed"}`; 405 + `Allow: DELETE`
for non-DELETE on a subtree path. Extra path segments are treated as a
(non-existent) session ID: DELETE still records an audit entry and returns 404.

### GET /api/v1/metrics

Process, traffic and admission metrics, plus build identity.
`internal/web/api_metrics.go:62-65,150-231`

**Response 200** (illustrative; nested objects abbreviated)

```json
{
  "uptime_seconds": 3600,
  "memory_rss_bytes": 9123456,
  "memory_rss_mb": 8.7,
  "heap_alloc_mb": 2.1,
  "goroutines": 24,
  "total_rx_bytes_sec": 1048576,
  "total_tx_bytes_sec": 524288,
  "total_cumulative_rx": 123456789,
  "total_cumulative_tx": 98765432,
  "active_sessions_count": 2,
  "version": "0.1.0-alpha",
  "go_version": "go1.26.12",
  "os": "linux",
  "arch": "arm",
  "mode2_pending": {"server": 0, "viewer": 0},
  "heap_sys_mb": 6.4,
  "ws_clients": 1,
  "ws_max_clients": 8,
  "ws_evictions": 0,
  "ws_origin_rejections": 0,
  "ws_version_rejections": 0,
  "ws_oversized_dropped": 0,
  "ws_ip_rejections": 0,
  "login_limiter": {"tracked": 0, "failures": 0, "locked_rejections": 0,
                    "delay_rejections": 0, "saturated_rejections": 0},
  "http_connections": {"limit": 256, "active": 3, "accepted": 42, "rejected": 0},
  "audit_entries": 7,
  "admission": {"max_total_sessions": 32, "max_sessions_per_device": 4,
                "max_pending_handshakes": 8, "max_ws_clients": 8,
                "total_sessions": 2, "per_device": {"lab-rpi": 2},
                "rejected_global": 0, "rejected_per_device": 0,
                "rejected_handshake": 0, "rejected_ws": 0},
  "splice_directions_total": 4,
  "splice_fallbacks_total": 0
}
```

Key reference (all top-level keys are always present for a fully wired daemon;
`ws_*`, `login_limiter`, `http_connections`, `audit_entries` and `admission`
are omitted only when the corresponding component is not wired):

| Key | Type | Source |
|---|---|---|
| `uptime_seconds` | int64 | Seconds since the API handler was created. |
| `memory_rss_bytes` | uint64 | Resident set from `/proc/self/statm`; falls back to Go `Sys` when unavailable. |
| `memory_rss_mb` | float | `memory_rss_bytes / 1048576`. |
| `heap_alloc_mb` | float | `runtime.MemStats.Alloc` in MiB. |
| `goroutines` | int | `runtime.NumGoroutine()`. |
| `total_rx_bytes_sec` / `total_tx_bytes_sec` | uint64 | Current aggregate throughput. |
| `total_cumulative_rx` / `total_cumulative_tx` | uint64 | Byte totals since start or last reset. |
| `active_sessions_count` | int | Active proxy sessions. |
| `version` | string | ldflags version, else build-info version, else `"dev"` (`internal/web/api_metrics.go:261-280`). |
| `go_version` | string | `runtime.Version()` (e.g. `go1.26.12`). |
| `os` / `arch` | string | `runtime.GOOS` / `runtime.GOARCH`. |
| `mode2_pending` | object `{server, viewer}` | Waiting reverse servers / viewers; `0/0` when Mode 2 is disabled. |
| `heap_sys_mb` | float | `runtime.MemStats.Sys` in MiB (total memory obtained from the OS). |
| `ws_clients` / `ws_max_clients` | int | Current / configured WebSocket client cap. |
| `ws_evictions` | uint64 | Slow/overflow evictions. |
| `ws_origin_rejections` | uint64 | Cross-origin upgrade attempts rejected. |
| `ws_version_rejections` | uint64 | Wrong `Sec-WebSocket-Version`. |
| `ws_oversized_dropped` | uint64 | Payloads above the 64 KiB queue cap (dropped). |
| `ws_ip_rejections` | uint64 | Per-IP cap rejections. |
| `login_limiter` | object | `{tracked, failures, locked_rejections, delay_rejections, saturated_rejections}` (`internal/web/rate_limit.go:36-43`). |
| `http_connections` | object | `{limit, active, accepted, rejected}` for the 256-connection limiter (`internal/web/server.go:229-235`). |
| `audit_entries` | int | Entries currently in the audit ring. |
| `admission` | object | Session admission snapshot (`internal/proxy/limits.go:59-71`). |
| `splice_directions_total` | uint64 | Kernel zero-copy splice directions completed. |
| `splice_fallbacks_total` | uint64 | Times splice fell back to userspace copy. |

### GET /api/v1/metrics/history

The 24-hour bandwidth ring, served on demand. It is deliberately **not** part
of the 1 Hz WebSocket payload. `internal/web/api_metrics.go:77-89`

**Response 200**

```json
{
  "slot_seconds": 60,
  "slots": 1440,
  "buckets": [
    {"timestamp": 1766397600, "rx_bytes": 1048576, "tx_bytes": 524288}
  ]
}
```

`buckets` holds at most 1,440 one-minute aggregates, oldest first
(`proxy.HistorySlots24h`, `internal/proxy/meter.go:14-24`); `timestamp` is Unix
seconds. Empty history is `[]`.

### GET /api/v1/logs

The in-memory log ring (`internal/web/api_metrics.go:92-98`). The response is a
**top-level JSON array**, not an envelope:

```json
[{"timestamp": 1766400000000, "time": "2026-12-22 05:00:00",
  "level": "INFO", "formatted": "started WebUI dashboard ..."}]
```

`timestamp` is Unix milliseconds. The ring is bounded: at most 512 entries
(config default 500, clamped to the 512 hard ceiling) × 2 KiB per entry
(≈ 1 MiB total).

### POST /api/v1/system/reset-counters

Resets counters with an optional scope selector
(`internal/web/api_metrics.go:120-146`):

| Query | Effect |
|---|---|
| `?scope=all` (or omitted) | Reset traffic meter **and** log ring (legacy behavior). |
| `?scope=traffic` | Reset the traffic meter (throughput + 24 h history) only. |
| `?scope=logs` | Clear the log ring only. |

**Response 200** `{"ok": true, "scope": "traffic"}`

**400** `{"error":"Invalid scope: use all, traffic, or logs"}` for any other
value (nothing is reset). The applied scope is recorded in the audit ring.

---

## 5. WebSocket telemetry

### GET /api/v1/ws/telemetry

RFC 6455 WebSocket upgrade. Requires auth (checked before the upgrade).
`internal/web/api_ws.go:8-17`, hub in `internal/web/ws_hub.go`.

The client sends nothing meaningful; the server pushes one JSON **text**
frame per `telemetry.broadcast_interval_sec` (default 1 s):

```json
{
  "metrics": { /* same object as GET /api/v1/metrics */ },
  "sessions": [ { /* Session */ } ],
  "device_statuses": {"lab-rpi": { /* DeviceProbeStatus */ }},
  "bind_errors": {"lab-rpi": "..."}
}
```

The 24 h history is intentionally excluded from this payload.

**Handshake responses (before 101):**

| Status | Condition |
|---|---|
| 400 | Missing/invalid `Upgrade`, missing `Connection: Upgrade`, missing `Sec-WebSocket-Key`, or key not base64 of 16 bytes |
| 403 | `Origin` present and its host differs from the request host |
| 405 + `Allow: GET` | Wrong method (route fallback) |
| 426 | `Sec-WebSocket-Version` is not `13` |
| 429 | Per-IP WebSocket cap reached (`connection_limits.max_ws_clients` is the global cap; 2 per IP by default) |
| 503 | `{"error":"WebSocket hub disabled"}` |

**After upgrade:**

- Global cap: when full, the oldest client is evicted with close code
  `1013`; a slow client with a full send queue is also evicted with `1013`.
- Server pings every 30 s; a client that sends nothing for 90 s is closed.
- Inbound frames must be masked, ≤ 4 KiB, and within 20 frames/s (burst 40);
  violations close with `1002`/`1008`/`1009` as appropriate.

---

## 6. Data types

### 6.1 Session (`proxy.SessionSnapshot`, `internal/proxy/meter.go:26-41`)

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | Unique stream ID. |
| `device_id`, `device_name` | string | Target device. |
| `mode` | string | `mode1` / `mode2` (as recorded by the proxy). |
| `client_ip` | string | Viewer address. |
| `client_rtt_ms` | float | Hop 1 RTT from `TCP_INFO` (0 when unavailable). |
| `target_ip` | string | Upstream address. |
| `target_rtt_ms` | float | Hop 2 RTT from the SYN prober. |
| `rx_bytes_total`, `tx_bytes_total` | uint64 | Cumulative per session. |
| `rx_bytes_sec`, `tx_bytes_sec` | uint64 | Current rate. |
| `duration_seconds` | int64 | Session age. |

### 6.2 Device probe status (`telemetry.DeviceProbeStatus`, `internal/telemetry/pinger.go:33-39`)

`device_id` (string), `online` (bool), `target_rtt_ms` (float),
`last_checked` (RFC 3339 timestamp), `last_error` (string, omitted when empty).

### 6.3 Log entry (`logger.LogEntry`, `internal/logger/logger.go:31-37`)

`timestamp` (Unix ms), `time` (string), `level` (string), `formatted` (string,
≤ 2 KiB).

### 6.4 Bandwidth bucket (`proxy.BandwidthBucket`, `internal/proxy/meter.go:19-24`)

`timestamp` (Unix seconds), `rx_bytes`, `tx_bytes` (uint64).

---

## 7. Related documentation

- `docs/openapi.yaml` — OpenAPI 3.1 description of the same surface.
- `docs/adr/0003-webui-auth-model.md` — auth design rationale.
- `docs/adr/0004-dual-configuration-files.md` — `config.yaml` vs `targets.yaml`.
- `SECURITY.md` — threat model and disclosure process.
- `README.md` — quickstart and deployment configuration.
