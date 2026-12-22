# μVNC Relay configuration reference

This document describes every key accepted by `config.yaml`, the target list
(`targets.yaml`), and how the two files interact. The annotated template is
[`config.example.yaml`](../config.example.yaml); this reference is the
authoritative description of types, defaults and validation.

- **Source of truth for code:** `internal/config/config.go` (types and
  defaults), `internal/config/config_load.go` (loading and reload),
  `internal/config/config_validate.go` (validation), `internal/config/targets.go`
  (targets file).
- **Strict YAML:** unknown keys are rejected with a file/line error
  (`KnownFields(true)`, finding F12). A typo such as `device:` instead of
  `devices:` fails the load instead of silently yielding zero targets.
- **Syntax only:** `microvnc-relay -c config.yaml --check-config` validates a
  file and exits `0` (valid) or `1` (invalid) without starting listeners.

---

## 1. Files, paths and precedence

| File | Purpose | Expected mode |
|---|---|---|
| `config.yaml` | Process-wide settings: binds, limits, security, feature flags | `0600` (warned if group/world-readable, never chmodded) |
| `targets.yaml` | The device list, writable by the WebUI/API | `0600` (warned and best-effort tightened; a symlink is never chmodded) |
| `auth.json` | Admin bcrypt hash, created by first-run setup | `0600` (warned if permissive) |

### 1.1 Config file resolution

With no `-c`/`--config` flag, the daemon uses the first existing path
(`cmd/microvnc-relay/main.go:408-427`):

1. `/etc/microvnc-relay/config.yaml`
2. `./config.yaml`
3. `./config.example.yaml`

### 1.2 Targets file resolution

`server.targets_file` wins; the deprecated top-level `targets_file` is a
fallback; otherwise `<directory of config.yaml>/targets.yaml`
(`internal/config/targets.go:20-37`, `internal/config/config_load.go:73-90`):

1. `server.targets_file` (relative paths resolve against the config directory)
2. top-level `targets_file` *(deprecated, warns when used or ignored)*
3. `<config dir>/targets.yaml`

If the resolved targets file exists, it **replaces** the inline `devices:`
list from `config.yaml`. Inline devices are only used when the targets file
does not exist (single-file fallback). The two files use different root keys:

```yaml
# config.yaml (inline fallback only)
devices:
  - id: "pi2-lab"
    name: "Raspberry Pi 2"
    host: "192.168.1.50"
    port: 5900
    virtual_port: 5910
    enabled: true
```

```yaml
# targets.yaml
targets:
  - id: "pi2-lab"
    name: "Raspberry Pi 2"
    host: "192.168.1.50"
    port: 5900
    virtual_port: 5910
    enabled: true
```

> **Deprecation window (`targets_file`):** the duplicated top-level key still
> loads, but is scheduled for removal in a future release (no date committed).
> The relay warns at load time in both cases: when the top-level key is the
> effective source, and when it is ignored because `server.targets_file` is
> set. Migrate by moving the value under `server:` and deleting the top-level
> key. See [UPGRADING.md](UPGRADING.md).

### 1.3 Hot reload vs restart

`SIGHUP` (or `microvnc-relay --reload` / `systemctl reload microvnc-relay`)
applies a subset of the file. Everything else needs a full restart
(`internal/config/config_load.go:130-196`).

| Applied on SIGHUP | Restart required |
|---|---|
| `devices` / `targets.yaml` | `server.web_bind`, `server.vnc_bind`, `server.mode2_*_port` |
| `access_control` | `security.*` |
| `connection_limits` (all keys, incl. `max_devices`) | `logging.*` |
| `telemetry.target_ping_interval_sec` | `features.*` |
| `server.targets_file` path change | `telemetry.broadcast_interval_sec` |
| | `connection_limits.max_total_sessions`, `max_sessions_per_device`, `max_pending_handshakes`, `max_ws_clients` (session admission caps) |

Reload validation is atomic: if the new values fail validation, the previous
values are restored and the daemon keeps running with a `reload validation:`
error in the log.

---

## 2. `features` — subsystem toggles

| Key | Type | Default | Meaning |
|---|---|---|---|
| `webui_enabled` | bool | `true` | Start the embedded WebUI, REST API and WebSocket hub. `false` = Headless Pure Relay: no HTTP listener at all. |
| `topology_map_enabled` | bool | `false` | **Reserved no-op** (Phase 3 topology map does not exist). `true` logs a load-time warning. |
| `novnc_enabled` | bool | `false` | **Reserved no-op** (Phase 3 `/ws/vnc/*` bridge does not exist). `true` logs a load-time warning. |
| `mode1_enabled` | bool | `true` | Start Mode 1 generic TCP listeners (`virtual_port` → `host:port`). |
| `mode2_enabled` | bool | `true` | Start the Mode 2 UltraVNC reverse matchmaker (`:5500` server, `:5901` viewer). |
| `latency_probes_enabled` | bool | `true` | Background TCP SYN probes to targets (Hop 2 RTT). `false` removes the probe timers entirely. |
| `bandwidth_metering_enabled` | bool | `true` | Aggregate RX/TX byte metering, the metering work in the userspace copy path, and the 1 Hz history sampler that fills the 24 h bandwidth ring. `false` stops aggregate totals, bytes/sec and history updates (per-session cumulative byte counters still increment) but does **not** switch forwarding to an "unmetered splice" path: TCP-to-TCP streams still use kernel `splice(2)` whenever QoS is off (`max_session_kbps <= 0`), regardless of this flag (`internal/proxy/forwarder.go:170-190`, `internal/proxy/meter.go:91-109`, `cmd/microvnc-relay/main.go:130-148`). |

> `topology_map_enabled` and `novnc_enabled` are accepted so existing configs
> keep working, but they change nothing until Phase 3.

## 3. `server` — listeners and network bindings

| Key | Type | Default | Meaning |
|---|---|---|---|
| `targets_file` | string | `"targets.yaml"` | Device list path. Relative to the config directory. See §1.2. |
| `web_bind` | string | `"0.0.0.0:8080"` | WebUI/API/WS `host:port`. Required when `webui_enabled`; port `0`–`65535`; must not collide with the Mode 2 ports. |
| `vnc_bind` | string | `"0.0.0.0"` | Base IP (no port) for Mode 1 listeners and Mode 2 accepts. Required when Mode 1 or 2 is enabled. |
| `mode2_reverse_port` | int | `5500` | Port where reverse VNC servers dial in (`vncserver -connect <relay>:5500 -id 1234`). Must differ from `mode2_viewer_port` and the WebUI port. |
| `mode2_viewer_port` | int | `5901` | Port where viewers connect and send `ID:<n>`. |

`web_bind` on a non-loopback address is logged loudly at startup. When auth is
disabled **and** the bind is non-loopback **and** access control is disabled,
the daemon refuses to start unless `security.allow_insecure_bind: true`
(`internal/config/config_validate.go:326-368`; refusal at `:350-357`).

## 4. `security` — authentication and cookies

| Key | Type | Default | Meaning |
|---|---|---|---|
| `auth_enabled` | bool | `true` | Require a WebUI session. First run needs the one-time setup token printed to stderr/journal. |
| `session_timeout_minutes` | int | `1440` | Absolute session lifetime (24 h). |
| `session_idle_timeout_minutes` | int | `0` | Optional sliding idle expiry; `0` disables it. Activity refreshes the timer; the absolute timeout still applies. |
| `secure_cookies` | bool | `false` | Sets `Secure` on the session cookie (and enables the `__Host-` prefix + HSTS). Enable only when the WebUI is reached over HTTPS. |
| `allow_insecure_bind` | bool | `false` | Explicit opt-out of the startup refusal described in §3. Keep `false` except on a trusted network (e.g. the Gate 0 harness). |

**Legacy keys (pre-`auth.json`, not in the template):**

| Key | Type | Status |
|---|---|---|
| `username` | string | Legacy plaintext admin name. Ignored once `auth.json` exists. |
| `password_hash` | string | Legacy bcrypt hash. Once `auth.json` is authoritative it is **scrubbed from config.yaml** (comments preserved) and cleared in memory (`internal/web/auth.go:295-310`, `internal/config/config_save.go:67-123`). |

## 5. `access_control` — CIDR allowlist

| Key | Type | Default | Meaning |
|---|---|---|---|
| `enabled` | bool | `false` | Restrict every listener (Mode 1, Mode 2 **and** the WebUI/API/WS mux) to the allowlist. |
| `allowed_subnets` | list of strings | `["100.64.0.0/10", "192.168.0.0/16", "10.0.0.0/8", "127.0.0.1/32"]` | CIDR entries; a bare IP is accepted as a host route. Blank entries are skipped. |

When `enabled: true` and no valid entry remains, the daemon **refuses to
start** instead of failing open (finding F04). Proxy connections from
disallowed peers are rejected at accept; HTTP requests get `403` from the ACL
middleware before authentication. `X-Forwarded-For` is deliberately not
trusted, so a reverse proxy must preserve the real source address.

## 6. `connection_limits` — timeouts, QoS and admission caps

All values are integers. `0` and negative values are interpreted per group:

- **Timeouts** (`tcp_keepalive_sec`, `tcp_user_timeout_sec`, `dial_timeout_sec`,
  `mode2_handshake_timeout_sec`, `mode2_viewer_wait_timeout_sec`,
  `half_close_timeout_sec`): `<= 0` falls back to the default
  (`internal/config/config_validate.go:109-132`).
- **`mode2_server_wait_timeout_sec`**: `0`/negative falls back to `30`; only
  values above `300` are rejected.
- **`idle_timeout_sec`** and **`max_session_kbps`**: `<= 0` means
  disabled/unlimited; they are not range-validated.
- **Admission caps** (`max_total_sessions`, `max_sessions_per_device`,
  `max_pending_handshakes`, `max_ws_clients`, `max_devices`): `0` means "use
  the default"; negative values are rejected, and values above the ceiling
  fail validation (`boundedLimit`, `internal/config/config_validate.go:271-284`).

| Key | Type | Default | Meaning |
|---|---|---|---|
| `tcp_keepalive_sec` | int (s) | `15` | TCP keepalive period on accepted and dialed sockets. |
| `tcp_user_timeout_sec` | int (s) | `30` | Linux `TCP_USER_TIMEOUT`: unacknowledged data lifetime before the kernel fails the connection. |
| `dial_timeout_sec` | int (s) | `5` | Connect timeout to targets. |
| `mode2_handshake_timeout_sec` | int (s) | `5` | Deadline for the Mode 2 `ID:xxxx` handshake (both ports). |
| `mode2_viewer_wait_timeout_sec` | int (s) | `10` | How long a viewer waits for a matching reverse server before disconnect. |
| `mode2_server_wait_timeout_sec` | int (s) | `30` | How long an idle pending reverse server may hold a pool slot. `0`/negative falls back to `30`; values above `300` are rejected. |
| `idle_timeout_sec` | int (s) | `0` | Close inactive client sockets after this long; `<= 0` disables. |
| `half_close_timeout_sec` | int (s) | `5` | After one direction hits EOF, wait this long for the other before force-closing both. |
| `max_session_kbps` | int (KB/s) | `0` | Per-session bandwidth cap; `<= 0` = unlimited. A positive cap forces the userspace pacing path for that stream (kernel splice is bypassed). |
| `max_total_sessions` | int | `32` | Global concurrent stream cap. `0` = default; ceiling `256`. |
| `max_sessions_per_device` | int | `8` | Per-device stream cap. Ceiling `64`. |
| `max_pending_handshakes` | int | `64` | Accepted-but-unauthenticated sockets across Mode 1, Mode 2 reverse and Mode 2 viewer. Ceiling `512`. |
| `max_ws_clients` | int | `8` | Telemetry WebSocket clients (oldest evicted). Ceiling `64`. |
| `max_devices` | int | `64` | Registered device count. Ceiling `256`. `0` = default. |

> Raising any admission cap or session cap invalidates the `< 35 MB` rated-load
> RSS claim until it is re-measured. Admission caps reject negative values;
> values over the ceiling fail validation with the ceiling in the message.

## 7. `logging` — RAM ring and optional disk log

| Key | Type | Default | Meaning |
|---|---|---|---|
| `disk_logging` | bool | `false` | Write rotated logs to disk. Keep `false` to protect SD/eMMC flash. |
| `log_level` | string | `"info"` | `debug`, `info`, `warn`/`warning`, `error` (unknown values fall back to `info`). |
| `log_file` | string | `"/var/log/microvnc-relay/app.log"` | Disk log path (only used when `disk_logging` is true; the service unit must be able to write there). |
| `max_size_mb` | int | `5` | Rotate after this size (`<= 0` falls back to 5). |
| `max_backups` | int | `2` | Rotated files to keep. |
| `in_memory_buffer_lines` | int | `500` | RAM ring capacity. `<= 0` → 500; values above the hard ceiling **512** are clamped with a startup warning. Each entry is capped at 2 KiB, so the ring is ≈ 1 MiB. |

The in-memory ring is what `GET /api/v1/logs` returns. The one-time setup token
is printed directly to stderr and never stored in the ring.

## 8. `telemetry`

| Key | Type | Default | Meaning |
|---|---|---|---|
| `broadcast_interval_sec` | int (s) | `1` | WebSocket telemetry broadcast period. Restart-only. |
| `target_ping_interval_sec` | int (s) | `15` | Hop 2 TCP SYN probe interval. Hot-reloadable. `<= 0` → 15. |

## 9. `devices` / `targets` — registered targets

The same `DeviceConfig` shape is used for inline `devices:` in `config.yaml`
and for `targets:` in `targets.yaml` (`internal/config/config.go:119-128`).

| Key | Type | Default | Meaning |
|---|---|---|---|
| `id` | string | *(required)* | URL-safe slug `^[a-z0-9][a-z0-9._-]{0,63}$`, max 64 chars, unique. Used in `/api/v1/devices/{id}`. |
| `name` | string | *(required)* | Display name, non-empty, max 128 runes. Also shown in the WebUI and logs. |
| `host` | string | *(required unless Mode 2 reverse-only)* | Target hostname or IP. Max 255 bytes; no `scheme://`, no whitespace. |
| `port` | int | *(required unless Mode 2 reverse-only)* | Target TCP port, 0 or 1–65535: `1`–`65535` for normal devices; `0` is accepted only for a Mode 2 reverse-only device (`mode2_id > 0 && virtual_port == 0`). Negative or > 65535 values are rejected (`valid range 0-65535`). |
| `virtual_port` | int | `0` | Mode 1 listener port, 0 or 1–65535. `0` = no Mode 1 listener (any device, useful for pure Mode 2 targets); `1`–`65535` must be unique across devices and not equal to the WebUI or Mode 2 ports. Negative or > 65535 values are rejected. |
| `mode2_id` | int | `0` | UltraVNC reverse ID, `0`–`999999`. `0` = none; positive values (six digits max) must be unique. Negative or > 999999 values are rejected. |
| `vnc_server_type` | string | `""` | Optional display metadata (`x11vnc`, `tightvnc`, `realvnc`, …), max 64 bytes and no control characters. It never changes relay behavior. |
| `enabled` | bool | `false` | Whether the device's Mode 1 listener, probe entry and Mode 2 pairing are active. |

Intentional `0` exceptions: `virtual_port: 0` means "no Mode 1 listener", and
`port: 0` is accepted only for a Mode 2 reverse-only device
(`mode2_id > 0 && virtual_port == 0`). Device IDs are case-sensitive slugs and
are **not** normalized: `Lab-PC` is rejected, not rewritten to `lab-pc`.

## 10. Top-level legacy key

| Key | Type | Default | Meaning |
|---|---|---|---|
| `targets_file` | string | `""` | **Deprecated** duplicate of `server.targets_file`. Still loaded as a fallback during the migration window; warns when used or ignored. Scheduled for removal in a future release. |

---

## 11. Minimal examples

Headless pure relay (no WebUI):

```yaml
features:
  webui_enabled: false
  mode1_enabled: true
  mode2_enabled: true
server:
  vnc_bind: "100.64.0.1"
  targets_file: "targets.yaml"
```

WebUI on a mesh address with an ACL:

```yaml
server:
  web_bind: "100.64.0.1:8080"
  vnc_bind: "100.64.0.1"
security:
  auth_enabled: true
access_control:
  enabled: true
  allowed_subnets: ["100.64.0.0/10", "127.0.0.1/32"]
```

Inline single-file deployment (no `targets.yaml` on disk):

```yaml
devices:
  - id: "pi2-lab"
    name: "Raspberry Pi 2 (Workbench)"
    host: "192.168.1.50"
    port: 5900
    virtual_port: 5910
    enabled: true
```
