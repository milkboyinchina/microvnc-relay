# Troubleshooting & FAQ

Common failures, their causes and fixes. Commands assume the systemd install;
for a foreground run replace `journalctl -u microvnc-relay` with the terminal
output. For configuration details see [CONFIGURATION.md](CONFIGURATION.md).

---

## 1. Startup and configuration

### "Failed to load configuration" / `parse config yaml ...: field X not found`

Strict YAML rejects unknown keys. The error names the file, line and key, so
fix the typo (`devices:` vs `device:`, a key indented under the wrong section,
an old key that was removed). Check without starting:

```bash
microvnc-relay -c /etc/microvnc-relay/config.yaml --check-config
```

Remember the two roots: `targets:` in `targets.yaml`, `devices:` in
`config.yaml`.

### "validate config: access_control.enabled is true but no valid allowed_subnets..."

The ACL fails closed by design: an enabled allowlist with no parsable CIDR
refuses to start. Add at least one valid CIDR or disable access control. A bare
IP is accepted (`192.168.1.5` becomes a host route); a typo is not.

### "refusing to start: security.auth_enabled is false while server.web_bind is non-loopback and access_control is disabled"

You asked for an unauthenticated WebUI on a routable address with no ACL. Pick
one: enable auth, enable access control, bind to loopback, or set
`security.allow_insecure_bind: true` on a trusted network only.

### "invalid server.web_bind" / "port collision"

`web_bind` must be `host:port` with a port in 0–65535, and its port must differ
from `mode2_reverse_port` and `mode2_viewer_port`. The error message names the
conflicting values. `virtual_port` conflicts are also rejected at load.

### Port already in use (`bind: address already in use`)

Another process owns the port:

```bash
sudo ss -ltnp | grep -E ':(8080|5500|5901|5910)\b'
```

Stop it or change the port. Mode 1 bind failures are logged as
`[PORT COLLISION]` warnings and the daemon keeps running for the other
listeners; Mode 2 listener failure is fatal. The WebUI shows bind errors in a
banner.

### "bind: permission denied" on a port below 1024

Unprivileged users cannot bind privileged ports. Run as root, grant
`CAP_NET_BIND_SERVICE` (the systemd Stage 2 drop-in already does), or choose a
`virtual_port` ≥ 1024.

### I edited `devices:` in config.yaml but the relay ignores it

A `targets.yaml` exists, and it replaces the inline list. Edit the targets file
(or remove it), or use the WebUI. Resolution order: `server.targets_file` →
deprecated top-level `targets_file` → `<config dir>/targets.yaml`.

### "top-level targets_file ... is deprecated"

Move the value under `server:` and delete the top-level key. It still loads
during the migration window but will be removed in a future release.

---

## 2. WebUI and authentication

### I cannot find the setup token

It is printed to stderr (journal for a systemd install, terminal for a foreground
run), not to the WebUI:

```bash
sudo journalctl -u microvnc-relay -n 100 | grep -i "setup token"
```

It appears only while setup is required. If `auth.json` already exists, setup
is disabled and the token is gone.

### Locked out: HTTP 429 / "too many attempts"

This is the **login rate limiter**, not a lost credential — you still know the
password. Measured on 2026-12-24 against a loopback relay:

- 3 failed logins for the same IP+username return 401, then a **progressive
  delay** starts: the next attempt within the retry window returns 429 with
  `Retry-After` and body
  `{"error":"Too many failed login attempts. Please retry shortly.","retry_after_seconds":N}`.
  The delay starts at 1.5 s after the 3rd failure, doubles to 3 s after the
  4th, and is capped at 30 s.
- **The correct password is accepted again once `Retry-After` has passed**
  (only the short delay window rejects it, not the whole failure window).
  Waiting the advertised few seconds is enough.
- A **5th failed attempt** triggers the full **15-minute pair lockout** (plus
  the shorter 2-minute IP-only backstop); during that lockout even the correct
  password gets 429 with a ~900 s `Retry-After`.
- Separately, while another bcrypt check is in flight the handler returns 429
  `Retry-After: 2` ("Credential verification is busy"); retry after those 2 s.
- The limiter is **in memory only and never persisted**: restarting the daemon
  clears it immediately. Otherwise failure state clears on a successful login
  or after the 5-minute failure window lapses from the first failed attempt.

The limiter is keyed by IP+username (15 min lockout ceiling) with a 2 min
IP-only backstop. Usernames are trimmed and the limiter key is case-folded.
If every tracked entry is locked, new attempts are rejected until entries
expire; the saturation counter is visible in metrics.

**Do not delete `auth.json` for a 429** — that discards a valid credential. If
you actually forgot the password, use "Forgot the admin password" below.

### 401, 403 or 503 from the API

| Status | Body | Meaning |
|---|---|---|
| 401 | `unauthorized` | No/expired session. Log in again. |
| 403 | `setup_required` | First-run setup is incomplete. Complete it with the token. |
| 403 | `cross-origin request rejected` | `Origin`/`Referer` does not match the request host. Open the WebUI on the same host/port you are calling. |
| 403 | `Forbidden` (ACL) | Your source IP is outside `access_control.allowed_subnets`. |
| 503 | `auth_file_broken` | `auth.json` is unreadable/invalid. Delete it and restart to re-run setup. |

### Forgot the admin password

Preferred: sign in and use **Account → Change password** (10–72 bytes; other
sessions are revoked). If you cannot sign in, delete `auth.json` and restart —
setup re-opens with a **new** one-time token (verified end-to-end on Linux on
2026-12-24: the new token differs from the old one and
`GET /api/v1/auth/status` reports `setup_required: true` again).

systemd install:

```bash
sudo systemctl stop microvnc-relay
sudo rm /etc/microvnc-relay/auth.json
sudo systemctl start microvnc-relay
sudo journalctl -u microvnc-relay -n 50 | grep -i "setup token"
```

Foreground / source run (any platform): stop the process (Ctrl-C), delete
`auth.json` from the directory holding the `config.yaml` you passed, restart,
and read the new token from the terminal output. macOS and Windows variants
(Windows has no `systemctl`/`sudo`/`rm`) are in [INSTALL.md](INSTALL.md) §4–§7.

Then complete setup again with the new token. Anyone with access to that
directory could do the same, which is why it is `0600` and owner-only.

> This is **not** the HTTP 429 rate-limit lockout above. If you know the
> password but get 429, do **not** delete `auth.json` — wait for the window to
> lapse or restart the service. If login *seems* to succeed then 401s, it may
> be the secure-cookie issue below, not a forgotten password.

### Session cookie is not sent (login seems to succeed then 401)

`security.secure_cookies: true` sets `Secure`, so the browser drops the cookie
over plain HTTP. Set it to `false` for HTTP, or serve the WebUI over HTTPS.
After an upgrade the cookie name changes to `__Host-uvnc_session` when secure
cookies are on; existing sessions are invalidated, so log in again.

### The dashboard shows "Signed out" / the WebSocket reconnects forever

The session expired. Log in again; the UI stops reconnecting once it sees the
401. If it persists, check the browser console for a CSP or mixed-content
error.

---

## 3. Mode 1 / Mode 2 connections

### Viewer disconnects after ~10 s in Mode 2

The viewer waits `mode2_viewer_wait_timeout_sec` (default 10) for a matching
reverse server. Check that the target dialed the reverse port with the same
`ID:<n>` and that the device is `enabled: true` (a registered but disabled
`mode2_id` is rejected). Increase the timeout if the target is slow to appear.

### Reverse server disconnects immediately

- Handshake must complete within `mode2_handshake_timeout_sec` (default 5).
- A duplicate `ID:<n>` evicts the older server (takeover, logged).
- An idle pending server expires after `mode2_server_wait_timeout_sec`
  (default 30).
- Confirm the target really speaks UltraVNC Mode 2 (`vncserver -connect
  <relay>:5500 -id <n>`), not plain RFB.

### Mode 1 connects but the VNC client hangs

The relay is transparent: it does not speak RFB. Test the path with a raw TCP
client to the target port first, then check the relay log for dial timeouts
(`dial_timeout_sec`, default 5), ACL rejects, or the per-device session cap
(`max_sessions_per_device`, default 8). A VNC server that only accepts
localhost will reject the relay's source address.

### Sessions stay open after the client dies

Keepalive (15 s) and `TCP_USER_TIMEOUT` (30 s) reap dead peers; a half-open
socket can linger up to roughly those bounds. `idle_timeout_sec` (default 0 =
off) adds an application-level idle close if you need a tighter bound.

### Soak run shows heartbeat RTT spikes or watchdog aborts while the relay looks healthy

`scripts/soak.sh` and `cmd/stress-tester -watchdog=true` probe the workstation→relay
path (`/api/v1/auth/status` over HTTP), not the relay's CPU. A flaky Wi-Fi or
overlay path (e.g. NetBird) can show RTT spikes of hundreds of milliseconds to
several seconds while the relay stays near 10 MB RSS with low CPU. Check the path
from the workstation (`ping`, overlay status, `curl` to the relay), then compare
with the relay's own `/api/v1/metrics`. Thresholds: `soak.sh` aborts after two
consecutive heartbeats above 500 ms or two failed probes; `stress-tester` aborts
above 1500 ms RTT or two missed 1 Hz probes (3 s timeout each). If `/auth/status`
is fast from the Pi itself and from another host, treat the abort as an
environmental link issue rather than a relay regression.

---

## 4. Cross-compile and build issues

### `go build` fails with cgo or a C compiler error

Always build with `CGO_ENABLED=0`. The project is pure Go; any cgo requirement
is a regression.

### Wrong binary on the Pi: `SIGILL` or "exec format error"

- `GOARCH=arm` needs the right `GOARM`: `6` for Pi 1/Zero (ARMv6), `7` for Pi 2
  and most 32-bit Armbian boards. An ARMv7 binary (`GOARM=7`) crashes with
  `SIGILL` on ARMv6.
- `exec format error` means the wrong architecture (e.g. arm64 binary on a
  32-bit OS).
- Check with `file microvnc-relay-linux-armv7` and `uname -m`.

### Windows build fails or `--reload` does not work

`GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...` must compile. Live
reload uses SIGHUP, which Windows does not have: the binary reports "live
reload via SIGHUP signal is not supported on Windows". Restart the process
instead. Hop 1 RTT also has a non-Linux fallback stub.

### `go vet`/tests fail only with the dev tag

Run both modes before blaming your change:

```bash
go vet ./... && go test ./...
go vet -tags dev ./... && go test -tags dev ./...
```

Dev-only code (pprof, synthetic targets, fault injection) lives behind
`//go:build dev`; production builds must not reference it.

---

## 5. Memory and RSS

### RSS is above the expected ~9 MB

The budget is **< 35 MB at rated load** (≤ 32 streams, ≤ 8 WebSocket
clients), not an idle constant. Check:

```bash
ps -o pid,rss,vsz,cmd -C microvnc-relay
cat /proc/$(pgrep -x microvnc-relay)/status | grep -E 'VmRSS|VmHWM'
systemctl show microvnc-relay -p MemoryHigh -p MemoryMax -p MemoryCurrent
```

Typical causes: many concurrent streams, a large device list, a raised
admission cap, disk logging with a large buffer, or a Go heap above
`GOMEMLIMIT`. The shipped unit sets `GOMEMLIMIT=24MiB` and `GOGC=50`; the
workspace root also has `scripts/verify-pi2.sh` for a full snapshot.

### `MemoryHigh`/`MemoryMax` do nothing

The memory cgroup is not enabled on the image (`grep memory /proc/cgroups`).
The installer warns about this; enable the cgroup in the kernel command line
or rely on `GOMEMLIMIT`/`GOGC`. Verify with `systemctl show`.

### I raised `max_total_sessions`/`max_devices`/`max_ws_clients` and memory grew

Expected: the `< 35 MB` claim is defined at the default rated load. Raising
caps (or `in_memory_buffer_lines`, which is clamped at 512) requires
re-measuring RSS before reusing the claim.

---

## 6. Logging and reload

### Where are the logs?

- stderr/journal: `journalctl -u microvnc-relay -f`
- In-memory ring (default 500 entries, max 512, 2 KiB each): WebUI log viewer or
  `GET /api/v1/logs`
- Disk (opt-in only): set `logging.disk_logging: true` and make sure
  `log_file`'s directory is writable by the service user (`ReadWritePaths` in
  the unit).

### `--reload` says the daemon is not running

The PID file is searched at `/run/microvnc-relay/microvnc-relay.pid`, then
`/run/microvnc-relay.pid`, `/var/run/microvnc-relay.pid`, the config
directory, `$XDG_RUNTIME_DIR`, and (non-root only) `/tmp`. Pass
`--pid-file` to match a custom daemon path. A stale PID file is reported
with its reason. `systemctl reload microvnc-relay` avoids the lookup entirely.

### The reload printed success but nothing changed

`--reload` only sends SIGHUP; it cannot see the result. Check the daemon log
for `Reload` lines. Bind addresses, security, features and logging are
restart-only by design (see [CONFIGURATION.md §1.3](CONFIGURATION.md#13-hot-reload-vs-restart)).

---

## 7. FAQ

**Does it need a database?** No. Two YAML files, one JSON credentials file,
in-memory rings. Zero disk writes by default.

**Can I expose it to the internet?** No. Put it on an encrypted mesh
(NetBird/WireGuard/Tailscale) or behind a TLS reverse proxy; never expose raw
VNC or the WebUI to the WAN.

**Does it terminate TLS?** No, by design. Use the overlay or a reverse proxy.

**Does it relay UDP / RDP-UDP?** No, TCP only. RDP over TCP works; the UDP
transport boost does not.

**Can I load-balance between targets?** No: one `virtual_port` maps to one
`host:port`. Use HAProxy upstream.

**How many devices/streams?** Defaults: 64 devices, 32 total streams, 8 per
device, 8 WebSocket clients, 64 pending handshakes. Ceilings are enforced
(256 devices, 256 streams, 64 per device, 64 WS, 512 pending).

**Where is the state?** Nothing is cached from the VNC stream. Devices live in
`targets.yaml`, credentials in `auth.json`, logs/metrics in RAM.

**Is Windows supported?** It cross-compiles and is a secondary target, but
production operation is Linux-first (splice, `TCP_INFO`, SIGHUP reload). The
native Windows build runs with a userspace fallback — `splice(2)` is a fast
path, not a hard requirement, and metering still works. For the full Linux
feature set on Windows, run the **Linux binary under WSL2** (WSL1 lacks
`splice(2)` and falls back automatically). See
[INSTALL.md](INSTALL.md#windows-via-wsl) §7.

**How do I report a security issue?** See [SECURITY.md](../SECURITY.md) (never
a public issue with exploit details).
