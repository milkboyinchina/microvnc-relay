# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Upgrade Notes

- **Breaking: device IDs are now validated as URL-safe slugs.** Every device ID must match `^[a-z0-9][a-z0-9._-]{0,63}$`: it must start with a lowercase letter or digit, may contain only `a-z`, `0-9`, `.`, `_`, and `-`, and may be at most 64 characters. IDs that loaded before this release but contain uppercase letters (e.g. `Lab-PC`) or leading punctuation (e.g. `_backup`, `-dev`) now fail validation and the relay refuses to start. There is no automatic normalization or migration: before upgrading, manually rewrite existing IDs in `config.yaml` / `targets.yaml` to lowercase slugs (e.g. `Lab-PC` → `lab-pc`). Device IDs are used in `/api/v1/devices/{id}` routes, so they must stay URL-safe.
- **Breaking: device names are now required.** Every device must carry a non-empty `name` in `config.yaml` / `targets.yaml`; names that are empty or whitespace-only now fail validation and the relay refuses to start, and `POST`/`PUT /api/v1/devices` without a name is rejected with `400` (`device %q has empty name`). Previously only the WebUI form's `required` attribute kept empty names out of the browser flow; the config validator, SIGHUP reload, and device API now enforce it server-side. There is no fallback to the device ID: before upgrading, give every device an explicit display name.

> Full migration guide (new optional keys, password policy 10–72 bytes, `targets_file` window, systemd user): [`docs/UPGRADING.md`](docs/UPGRADING.md).

### Added

- The device editor now exposes `vnc_server_type` as optional metadata, and the device table displays it when set (refactor-hardening C8, decision DEC5). It is informational only: proxying, pairing and validation ignore it.

### Changed

- `features.topology_map_enabled` and `features.novnc_enabled` are reserved no-ops until Phase 3 (the topology map and the `/ws/vnc/*` bridge do not exist). Enabling either now logs a load-time warning instead of silently doing nothing (refactor-hardening C8, finding F34).

### Deprecated

- **Top-level `targets_file` is deprecated in favor of `server.targets_file`** (refactor-hardening C12). The duplicated top-level `targets_file:` key still loads for backward compatibility, but the relay now warns at load time when it is the effective source, or when it is ignored because `server.targets_file` is set. Migrate by moving the value under `server:`; the top-level fallback will be removed in a future release.

### Removed

- Dead config APIs with no callers (refactor-hardening C7, finding F34): `Config.SetDevices`, `Config.ReloadTargets`, and `Config.SaveTargets` — device persistence goes through `ApplyDeviceTransaction`/`SaveTargetsFile` and SIGHUP reload through `Load` + `ApplyReload` — and `Pinger.ProbeDevice`, superseded by `ProbeDeviceNow`/`ProbeAll`. No production behavior change.

### Security

- Go toolchain bumped to 1.26.12 (`go.mod`) to clear four Go standard-library `net/http` vulnerabilities reported by govulncheck v1.11.0: GO-2026-7052, GO-2026-7051, GO-2026-7049 and GO-2026-6859. No application code change.
- Content Security Policy no longer allows inline styles: all 14 inline `style=` attributes moved to CSS classes (`.is-hidden`, `.setup-hint`, `.setup-note`), and `style-src 'unsafe-inline'` was dropped from the header (refactor-hardening R-D05, closed in Phase E).

### WebUI (refactor-hardening Phase D)

- Runtime identity in the dashboard: version, Go version, OS and architecture come from `/api/v1/metrics` (REST fallback when the WebSocket is down); the hardcoded `v0.1.0-alpha` and `ARMv7 / Linux` labels are gone.
- New `GET /api/v1/metrics/history` (auth-protected, `no-store`, 1,440 one-minute buckets from the existing ring) feeds a 24 h bandwidth chart aggregated into at most 240 six-minute bars; the history is never included in the 1 Hz WebSocket payload.
- Global 401 handling: a timer registry clears every scheduled task, the socket is nulled before close, the login modal opens focused, and re-login re-initializes exactly once.
- WebSocket badge states (`Connecting`/`Live`/`Stale`/`Reconnecting`/`Paused`/`Signed out`) with capped exponential backoff (1-30 s) that pauses while the tab is hidden or the user is signed out.
- `POST /api/v1/system/reset-counters` now takes `?scope=all|traffic|logs` (default `all`); "Reset Meters" and "Clear Logs" each confirm their own scope.
- Device form hardening: slug validation mirroring the server rule, conditional Mode 1/Mode 2 fields with live hints, inline per-field errors, guarded in-flight submit.
- Accessibility: dialog roles with focus trap/ESC/return-focus, `aria-live` toasts, skip link, `:focus-visible`, table captions, `prefers-reduced-motion`.
- Responsive layouts at 320/768/1440 px, toast cap (3) with duplicate collapse, table sort/filter with `aria-sort`, log auto-refresh with pause-on-scroll, subsystem gauges (heap, WS clients, Mode 2 pending, admission rejects, splice) and a dismissable bind-error banner.
- Frontend split into zero-build ES modules (`app.js`, `util.js`, `api.js`) covered by 28 `node:test` cases; workflow and manual QA matrix documented in `web/README.md`.

### Documentation & tests (refactor-hardening Phase E)

- New docs: `docs/API.md` + OpenAPI 3.1 spec (18 operations, request schemas split from responses, script-verified anchors), `docs/CONFIGURATION.md` (all 55 config keys), `docs/QUICKSTART.md`, `docs/TROUBLESHOOTING.md`, `docs/UPGRADING.md`; README/BLUEPRINT/CHANGELOG reconciled.
- Contributor docs: `CONTRIBUTING.md`, `CODEOWNERS`, issue and PR templates.
- Tests: logger-clone concurrency, SIGHUP-reload-under-traffic (torn-read detector), HTTP security matrix (JSON 401 without `Allow` leak, headless mode, ACL, `SameSite=Strict` cookie, exact CSP), CLI `run()` extraction with exit-code parity tests, and four new fuzz targets (`FuzzReadMode2ID`, `FuzzWSFrame`, `FuzzDeviceJSON`, `FuzzAuthJSON`) wired into CI.
- Benchmarks with allocation reporting (splice ~373 MB/s, userspace metered forwarder, meter tick, telemetry payload) and a CI coverage job (SHA-pinned artifact upload).
- `mode2_id` now validated as 0-999999 and `port`/`virtual_port` as 0 or 1-65535 (documented reverse-only exceptions); negative values rejected.

### Verification (Phase V, closed 2026-12-24)

Evidence: `.agents/report/2026-12-24-phase-v-final.md` (V1–V11 matrix) and `.agents/report/2026-12-22-phase-v-qa.md`; V7 attribution follows the independent QC correction in `.agents/report/2026-12-24-phase-v-qc.md`.

- Rated-load RSS verified on a physical Raspberry Pi 2 (ARMv7): 32 Mode 1 streams + 8 WebSocket clients peaked at 11,360 KB RSS (11,388 KB at 32 sessions with 7 WS; 11,408 KB post-teardown), with 219 FDs and 132 goroutines — far under the 35 MB budget (V7 PASS).
- Soak evidence: 7 h 09 m / 808 stages (of a planned 24 h) with max RSS 9,952 KB flat; the circuit-breaker abort was a workstation→Pi network flap and the relay never faulted (V8 PARTIAL PASS, accepted by the operator).
- The systemd `MemoryHigh=32M`/`MemoryMax=48M` chain was **verified effective on the Pi 2** during Phase V: the DTB bootargs carried `cgroup_disable=memory`, `cgroup_enable=memory` was added to `cmdline.txt`, and after reboot the memory controller is active with the limits persisting across restart and SIGHUP (V9 FIXED). Caveat: the Pi was afterwards restored to its pre-lease deployment, whose older unit predates those directives (finding F-V-04, still open) — so the memory controller is active on that host but the two limits are not currently set by its deployed unit.
- The Pi 1/Zero (ARMv6) physical soak remains deferred pending hardware (V10 DEFERRED).

### Documentation

- New `docs/INSTALL.md`: installation on Linux (systemd and non-systemd), macOS and Windows, with per-platform limitations, first-run setup-token handling, and admin password reset per platform.
- New `## Quick Start` section in `README.md` with verified build-and-run commands for Linux, macOS and Windows, plus the WebUI dashboard screenshot.
- Five real WebUI screenshots in `docs/images/` (first-run setup, login, dashboard, add-target form, target table) with a regeneration guide in `docs/images/README.md`.
- The README's case-study narrative moved to `docs/WHY.md`; new `docs/SUPPORT.md` (where to ask, file issues, security disclosure) and an ADR index at `docs/adr/README.md`.
- Corrected the README `targets.yaml` example: the root key is `targets:`, not `devices:` — the loader requires `targets:`.
- Removed instructions for a production Docker image that does not exist from `README.md`, `docs/TROUBLESHOOTING.md`, `config.example.yaml` and the embedded WebUI; the only Dockerfile is the dev-only compose harness.
- Hardware benchmark numbers in `README.md` now carry provenance (measurement date and source report); unmeasured platforms are marked "Not yet measured" instead of quoting unsourced figures.
- Admin password reset and login-throttle behaviour documented per platform in `docs/INSTALL.md`: restarting the daemon clears the in-memory login limiter immediately; otherwise it only lapses when the 5-minute failure window expires.

### Gate 0 — Phase 1 Audit Hardening

> **Historical note (October 2026):** the status below described the project when Gate 0 was written (commit `b264112`, 2026-10-21) and is preserved as a snapshot, not rewritten. For the current verification status see the `Verification (Phase V)` subsection under [Unreleased] above.

> **Gate 0 status: code-complete; evidence not yet closed.** CI is green on `f9a6a65` (run 39535071455): amd64 test/race/vet, QEMU arm32, GOARM=6 QEMU, all cross-builds, govulncheck, fuzz, and the dev compose harness. The committed 24h soak artifact reports 2,920 stages, max RSS 10,084 KB, and no circuit breaker, but its producing runner has not yet been reconciled with `scripts/soak.sh`. Rated-load RSS (32 streams + 8 WebSocket clients) and the systemd `MemoryHigh=32M`/`MemoryMax=48M` chain remain unverified: no artifact exists, and the deployed unit used `GOMEMLIMIT=48MiB`/`MemoryMax=128M` with the memory cgroup unavailable. The Pi 1/Zero (ARMv6) physical soak is deferred pending hardware; the `GOARM=6` binary passes the QEMU arm/v7 + `GOARM=6` suite and starts on a Pi 2 (ARMv7) without `SIGILL`, and is expected to work on Pi 1, but the previous ARMv6 smoke-test RSS/stream numbers are retracted pending a reproducible transcript.

#### Security
- Token-only first-run setup: a one-time token is printed to stdout/journal; `auth.json` is created with `O_EXCL` and setup is hard-disabled once it exists. No default credentials.
- Bcrypt work is serialized by a one-slot semaphore; concurrent compares get `429` instead of pinning goroutines.
- Login limiter keys IPv6 by `/64`, normalizes IPv4-mapped addresses, bounds the map at 256 entries, and evicts the least-offending unlocked entry.
- Active sessions are capped at 64 with oldest-eviction; WebSocket clients are capped at 8 with oldest-eviction (`1013` close).
- Same-host WebSocket `Origin` validation, `Sec-WebSocket-Version: 13`, and a 4KB frame cap.
- Systemd unit can write `auth.json`, `targets.yaml`, and the PID file under `ProtectSystem=full`.

#### Added
- Transactional device CRUD: validate → atomic persist → activate; if the new/changed listener cannot bind, the change is rolled back (memory + `targets.yaml`) and the API returns `409` instead of a success with `bind_error`.
- SIGHUP applies devices, access-control CIDRs, connection limits, and the target probe interval; restart-only changes warn explicitly.
- Documented `server.targets_file` resolution with legacy top-level fallback.
- One shared 4-slot probe scheduler with `TriggerSweep`, per-host jitter (±20%), and `SO_LINGER=0` probes.
- Keepalive (15s) and Linux `TCP_USER_TIMEOUT=30s` on every accepted/dialed socket; EOF-driven `CloseWrite` with a bounded drain.
- Authoritative session registry: stop admission, disconnect all, drain within a bounded grace period, report stragglers.
- Hard admission caps: 32 global / 8 per device / 64 process-wide pending handshakes (Mode 1, Mode 2 reverse, and Mode 2 viewer share one semaphore) / 8 WebSocket clients; overload telemetry.
- Mode 2: Accept-time handshake deadlines, bounded pending-viewer queue with timeout, duplicate-ID takeover with `MSG_PEEK`, and single-owner `ack`/`done` pairing.
- Linux splice-metered forwarding with per-direction 16KB pipes and live byte counters from splice return values; QoS remains the only userspace pacing path.
- Splice engagement/fallback metrics, admission metrics, and WebSocket rejection metrics.
- CI: cross-build matrix (ARMv6/ARMv7/ARM64/AMD64/Windows), amd64 race, QEMU ARM tests, `govulncheck`, `goleak`, fuzz targets, dev builds, and a Docker compose integration job.
- Dev-only Docker harness: Hub → Site DMZ → Floor Pi topology, synthetic VNC targets, RST/drop fault endpoints, direct/chained/abrupt-disconnect/RST/drop/netem/loop scenarios.
- Installer applies `net.ipv4.tcp_mtu_probing=1`, checks the memory cgroup, and prints the first-run token command.
- `scripts/prepare-cloned-image.sh` resets machine-id and removes copied credentials/identity state.
- `scripts/soak.sh` and `scripts/verify-pi2.sh` collect RSS, cgroup memory, Slab, FDs, goroutines, disk writes, HTTP reachability, and heartbeat latency. `scripts/soak.sh` now records git commit, Go version, stress-binary SHA-256, the exact command line, and per-stage ok/err/tx counters.

#### Changed
- Go directive bumped to `1.26.10` after `govulncheck` found a callable standard-library `x509.Certificate.Verify` vulnerability in the 1.26.9 toolchain (and earlier 1.26.0 issues).
- Default `tcp_keepalive_sec` is now 15; added `tcp_user_timeout_sec` (30) and `half_close_timeout_sec` (5).
- `max_session_kbps` is documented as the only remaining non-splice forwarding mode.
- `blueprints/BLUEPRINT.md` Gate 0 code items are marked complete; evidence closure (rated load, systemd, soak provenance, ARMv6 hardware) and chain-control-plane harness scenarios remain tracked as open items. CI is green on `f9a6a65`.

#### Fixed
- `server.targets_file` was documented but silently ignored; now resolved and tested.
- `VerifyCredentials` held the auth write lock during bcrypt, blocking session validation.
- CRUD persistence failures returned `5xx` but left ghost devices in memory.
- Probe goroutines created by CRUD handlers bypassed the scheduler and leaked on shutdown.
- Pinger sweeps outlived `Stop()` and could overlap.
- Mode 1/2 accept loops could call `WaitGroup.Add` after shutdown began waiting.
- Mode 2 had a prune-vs-pair socket race and no viewer wait/duplicate-ID policy.
- Systemd `ProtectSystem=full` made `/etc` read-only, breaking credential and target persistence.
- `PrivateTmp` hid the `/tmp` PID fallback; the runtime directory is now `/run/microvnc-relay`.
- A flaky Mode 1 byte-counter test snapshotted before the forwarding goroutine finished.
- Half-close test flake (`client read pong: EOF`) was a test/relay socket-sharing race: the test now uses separate client/server endpoints so `ForwardStream`'s deferred close cannot discard unread bytes.
- TCP_INFO RTT test now skips the positive-value assertion when an emulated loopback reports zero RTT (QEMU arm32/arm64), instead of failing the ARM matrix.
- QEMU arm64 ThreadSanitizer job removed from the required matrix; it aborted with `unsupported VMA range`. arm64 race coverage is tracked on real hardware, while amd64 race remains required.
- noVNC and topology-map flags now default to `false` and are documented as Phase 3 until the `/ws/vnc/*` bridge and map exist.
- Compose harness now distinguishes RST from drop via the Site DMZ fault log, requires the A→B→A loop in CI, and bounds loop CPU/RSS.
- `scripts/soak.sh` now records heartbeat latency and aborts on two consecutive >500ms beats, emits per-stage ok/err/tx counters, holds a 30s stage cadence, and checks end-of-run FDs against baseline.
- WebSocket frame payload/header buffers now use bounded pools instead of per-frame allocations.
- Dead duplicate `setupDebugBridge` in `cmd/microvnc-relay` removed; the live dev bridge is `internal/web/debug_dev.go`.

### Security Hardening (refactor-hardening Phase B)

#### Added
- `security.session_idle_timeout_minutes` (default `0` = disabled): optional sliding idle expiry for WebUI sessions. Activity refreshes the session; `session_timeout_minutes` remains the absolute limit.
- `POST /api/v1/auth/password` now shares the login rate limiter (IP+username lockout and progressive delay), so a stolen session cannot brute-force the current password at bcrypt speed.

#### Changed
- `scripts/install-systemd.sh` installs `config.yaml` as `0600`, restarts a running unit with `systemctl try-restart` after installing the unit/drop-in, and removes a stale Stage 2 drop-in when re-run with `--keep-root` (otherwise the service kept running as `uvnc`).

#### Security
- The daemon warns when `config.yaml` is group/world-readable (expected `0600`), alongside the existing `auth.json` / `targets.yaml` warnings.
- A legacy `security.password_hash` is scrubbed from `config.yaml` once `auth.json` is authoritative (credentials preserved, comments kept).
- `targets.yaml` permission tightening now uses `lstat` and never `chmod`s through a symlink.
- The WebUI shows the cleartext-credentials warning when auth is enabled, the dashboard is non-loopback, and `secure_cookies` is off; password length checks count UTF-8 bytes like the server.
- HSTS is sent as `max-age=63072000` only (no `includeSubDomains`), and API responses denied by the access-control middleware still carry `Cache-Control: no-store`.

## [0.1.0-alpha] - 2026-10-16

### Added
- Comprehensive architecture specification and blueprints in `blueprints/BLUEPRINT.md`.
- Complete reference configuration template in `config.example.yaml` featuring:
  - Granular feature toggles (`webui_enabled`, `topology_map_enabled`, `novnc_enabled`, `mode1_enabled`, `mode2_enabled`, `latency_probes_enabled`, `bandwidth_metering_enabled`).
  - CIDR subnet allowlist access control.
  - Connection timeouts (TCP keepalive, dial timeout, idle timeout) and QoS bandwidth capping.
  - Ephemeral memory logging controls for flash wearout protection.
- Apache License, Version 2.0.
- Project `README.md` with capabilities overview, hardware target matrix, competitive comparison table (vs. RustDesk, TeamViewer, RDP), and security architecture.
- Prominent Security Disclaimer and Limitation of Liability in `README.md`.
- Build and ignore rules in `.gitignore` for Go, WebUI, and multi-architecture binary artifacts (`microvnc-relay*`, `uvnc-relay*`).
- Milestone 1 scaffolding: Go module `github.com/milkboyinchina/microvnc-relay` with pure-Go dependencies (`gopkg.in/yaml.v3`, `golang.org/x/crypto`, `golang.org/x/sys`).
- Configuration package (`internal/config`) with full YAML parsing, CIDR subnet access control, connection limits, and atomic save via temporary file replacement.
- Comprehensive unit test suite in `internal/config/config_test.go` verifying access control, port conflict detection, and atomic persistence.
- Compile-time debug bridge stubs (`cmd/microvnc-relay/debug_dev.go` vs `debug_prod.go`) isolating `pprof` diagnostic routes to `-tags dev` builds.
- CLI entrypoint (`cmd/microvnc-relay/main.go`) with ASCII startup banner, automatic config resolution, and OS signal handling.
- Milestone 2 ephemeral state & telemetry foundation:
  - Generic thread-safe fixed-capacity circular ring buffer (`internal/telemetry/ringbuffer.go`) with $O(1)$ overwrite and zero unbounded slice growth.
  - Dual structured `slog.Handler` (`internal/logger/logger.go`) writing to `stderr` and an in-memory ring buffer (default 500 lines) with optional size-rotated disk logging (`disk_logging: false` by default).
  - Atomic byte metering, active session registry, and 1,440-slot (24h) bandwidth history ring buffer (`internal/proxy/meter.go`).
- Milestone 3 core RFB proxy engine (`internal/proxy`):
  - Bidirectional stream forwarder (`internal/proxy/forwarder.go`) with deadlock-free socket teardown, Linux kernel `splice(2)` zero-copy in unmetered headless mode, and zero-allocation 32KB `sync.Pool` buffers for real-time byte metering, QoS bandwidth caps (`max_session_kbps`), and idle timeout enforcement (`idle_timeout_sec`).
  - Mode 1 Port-Mapped Proxy manager (`internal/proxy/mode1.go`) with dynamic virtual port binding, live `Reload(devices)` without dropping unchanged listeners, CIDR allowlist enforcement, and initial TCP dial RTT measurement.
  - Mode 2 UltraVNC ID reverse matchmaker (`internal/proxy/mode2.go`) on `:5500` (reverse server pool) and `:5901` (viewer port with `"RFB 000.000\n"` greeting and 250-byte `"ID:xxxx"` handshake parsing).
  - End-to-end integration tests (`internal/proxy/proxy_test.go`) covering Mode 1 forwarding, live listener reload, CIDR rejection, Mode 2 UltraVNC matchmaking, QoS pacing, and idle timeout teardown.
- Milestone 4 two-hop latency engine (`internal/telemetry`):
  - Hop 1 (Client $\leftrightarrow$ Relay) zero-packet Linux kernel `TCP_INFO` RTT inspector (`internal/telemetry/tcpinfo_linux.go`) via `unix.GetsockoptTCPInfo(fd, SOL_TCP, TCP_INFO)` with cross-platform fallback stub (`internal/telemetry/tcpinfo_other.go`).
  - Hop 2 (Relay $\leftrightarrow$ Target) non-intrusive TCP SYN handshake pinger (`internal/telemetry/pinger.go`) with configurable polling interval (`target_ping_interval_sec`), on-demand single-device probe support, Mode 2 waiting-server awareness, and bounded status map pruning.
  - Unit tests (`internal/telemetry/pinger_test.go`) verifying kernel `TCP_INFO` extraction, online/offline target detection, map pruning, and `latency_probes_enabled: false` feature gating.
- Milestone 5 embedded WebUI & REST / WebSocket Hub (`internal/web` and `web/dist`):
  - Self-contained, responsive vanilla SPA (`web/dist/index.html`, `style.css`, `app.js`) with zero CDN dependencies embedded into binary via `//go:embed`.
  - Pure-Go RFC 6455 WebSocket hub (`internal/web/ws_hub.go`) streaming 1Hz telemetry payloads (instantaneous and cumulative throughput, active streams, Hop 1 & Hop 2 RTTs, and OS process RSS) to connected dashboards without serialization overhead when idle.
  - REST API (`internal/web/api.go`): full device CRUD with atomic config save and live Mode 1 reloader invocation, immediate target test probes, active session listing and force-disconnect, system memory inspection, and event log ring buffer streaming.
  - Authentication manager (`internal/web/auth.go`) supporting bcrypt password hashes, automatic plaintext-to-bcrypt upgrade, and HTTP-only session cookies.
  - Integration test suite (`internal/web/web_test.go`) verifying static asset serving, auth protection, device CRUD, session termination, and WebSocket upgrades.
- Milestone 6 systemd service & deployment assets (`packaging/systemd`, `scripts`):
  - Systemd service unit (`packaging/systemd/microvnc-relay.service`) with `MemoryMax=128M` cgroup ceiling, `GOMEMLIMIT=48MiB`, `Restart=always`, and `After=network-online.target netbird.service`.
  - Multi-target static cross-compilation matrix verification across `linux/arm` (`GOARM=7`), `linux/arm64`, `linux/amd64`, and `windows/amd64`.
- WebUI Dashboard & Authentication Hardening:
  - Fixed missing `json:"..."` struct tags on `config.DeviceConfig` preventing target attributes (`virtual_port`, `enabled`, `mode2_id`) from serializing and binding properly.
  - Implemented First-Run WebUI Administrator Setup modal (`#setup-modal`) and `POST /api/v1/auth/setup` endpoint to securely configure credentials without plaintext defaults.
  - Added dedicated `auth.json` file storage (`0600` permissions) with automatic bcrypt hashing and simple file-deletion password reset capability (`rm auth.json`).
  - Added frontend fallback handling in `web/dist/app.js` and added `TestFirstRunAuthSetupAndReset` integration test.
- Stress Testing, Benchmarking & Engine Hardening:
  - Implemented standalone load harness (`cmd/stress-tester`) with automated circuit breaker / dead man's switch.
  - Added automated race-detected stress tests (`internal/proxy/stress_test.go`) covering concurrent forwarding, Mode 2 race conditions, and abrupt disconnections.
  - Empirically verified physical Raspberry Pi 2 hardware scaling across 2, 5, and 10 concurrent streams with RSS capped under 9.0 MB and zero file descriptor leaks.
  - Added `--check-config` CLI flag for dry-run configuration validation.
  - Added configurable `connection_limits.mode2_handshake_timeout_sec` (default 5s).
