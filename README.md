<p align="center">
  <img src="assets/microvnc-relay-banner.jpg" alt="μVNC Relay - Old protocol. Zero copy. Pure speed." width="100%">
</p>

# μVNC Relay (`microvnc-relay`)

An ultra-lightweight TCP relay, UltraVNC repeater, and visual management hub with real-time bandwidth metering and two-hop latency tracking. Built in pure Go (`CGO_ENABLED=0`) for resource-constrained edge hardware like the **Raspberry Pi 2 (`armv7l`)**, 32-bit Armbian TV boxes, ARM64 boards, and low-spec VPS instances.

> [!NOTE]
> **Project Status: Alpha (`v0.1.0-alpha`) & Active Development**  
> `microvnc-relay` is in active development. Core stream forwarding, Mode 1/2 proxying, and WebUI telemetry are fully functional and empirically stress-tested on physical Raspberry Pi 2 hardware. APIs and configuration options may evolve. Feedback and contributions are welcome.

---

## Documentation

| Document | Contents |
|---|---|
| [docs/INSTALL.md](docs/INSTALL.md) | Install on Linux (systemd or not), macOS and Windows; verify, uninstall, platform limits |
| [docs/QUICKSTART.md](docs/QUICKSTART.md) | Build, first run, WebUI, systemd install |
| [docs/WHY.md](docs/WHY.md) | Why VNC in 2026, design rationale, footprint comparison |
| [docs/CONFIGURATION.md](docs/CONFIGURATION.md) | Every config key with type, default, meaning and reload behavior |
| [docs/API.md](docs/API.md) · [docs/openapi.yaml](docs/openapi.yaml) | REST/WebSocket reference and OpenAPI 3.1 spec |
| [docs/UPGRADING.md](docs/UPGRADING.md) | Migrating a pre-Phase-B config (new keys, password policy, `targets_file`) |
| [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) | Bind/auth/port/cross-compile/RSS failures and FAQ |
| [docs/SUPPORT.md](docs/SUPPORT.md) | Where to ask for help, how to file a useful bug report |
| [SECURITY.md](SECURITY.md) | Threat model and vulnerability disclosure |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Build, test and PR workflow |
| [blueprints/BLUEPRINT.md](blueprints/BLUEPRINT.md) | Architecture specification and roadmap |
| [docs/adr/README.md](docs/adr/README.md) | Architecture decision records (indexed) |
| [CHANGELOG.md](CHANGELOG.md) | Release history |

---

## Quick Start

Linux is the primary target. macOS and Windows build and run, but are secondary —
`splice(2)` is an optimization, not a requirement: non-Linux builds fall back to a
userspace pooled-buffer path with metering intact ([platform limitations](docs/INSTALL.md#11-limitations-by-platform)).
On Windows, **WSL2** runs the Linux binary with the full Linux feature set (splice,
`TCP_INFO` RTT, SIGHUP reload) — see [Windows via WSL](docs/INSTALL.md#windows-via-wsl).

![μVNC Relay dashboard: live 1 Hz telemetry, a 24 h bandwidth chart, and the registered VNC targets table](docs/images/dashboard.png)

*The embedded WebUI served by the single static binary. More views:
[first-run setup](docs/images/setup.png) · [login](docs/images/login.png) ·
[add-target form](docs/images/device-form.png) · [target table](docs/images/device-table.png)
— see [docs/images/README.md](docs/images/README.md).*

**Build and run from source** (requires Go, version pinned in `go.mod`):

```bash
CGO_ENABLED=0 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" \
  -o microvnc-relay ./cmd/microvnc-relay
./microvnc-relay -c config.yaml
```

**Linux (Debian, Ubuntu, Raspberry Pi OS, Armbian) — install as a systemd service:**

```bash
CGO_ENABLED=0 GOARCH=arm GOARM=7 go build -o microvnc-relay-linux-armv7 ./cmd/microvnc-relay
sudo bash scripts/install-systemd.sh ./microvnc-relay-linux-armv7
sudo systemctl start microvnc-relay
sudo journalctl -u microvnc-relay -n 50 | grep -i "setup token"
```

**Windows (PowerShell):**

```powershell
$env:CGO_ENABLED=0; go build -ldflags "-s -w" -o microvnc-relay.exe ./cmd/microvnc-relay
.\microvnc-relay.exe -c .\config.yaml
```

**macOS:**

```bash
CGO_ENABLED=0 go build -ldflags "-s -w" -o microvnc-relay ./cmd/microvnc-relay
chmod +x ./microvnc-relay && ./microvnc-relay -c ./config.yaml
```

Then open `http://<web_bind>/`, paste the one-time setup token, and create the
administrator account. There are **no default credentials**.

Full instructions — including firewall rules, launchd/Task Scheduler setup,
uninstall and rollback — are in **[docs/INSTALL.md](docs/INSTALL.md)**. No tagged
releases are published yet: a release workflow now exists, but nothing is
released until the maintainer pushes the first tag — see
[Download a release binary](docs/INSTALL.md#2-download-a-release-binary) for
the asset names and checksum verification, or build from source for now.

---

## Why μVNC Relay?

VNC remains the reliable choice for unattended Windows administration (UAC prompts and lock screens never black out) and out-of-band rescue consoles on hypervisors and edge devices. `microvnc-relay` modernizes it into a zero-copy, sub-35 MB RSS hub with no open router ports, no database, and no disk writes. Read [docs/WHY.md](docs/WHY.md) for the full rationale and footprint comparisons.

---

## Real-World Hardware Benchmarks: Raspberry Pi 2 (`armv7l`)

These measurements were captured directly on physical hardware on **2026-10-17** (Raspberry Pi 2 Model B, quad-core Cortex-A7 @ 900MHz, Debian 12 Bookworm, NetBird mesh overlay) under a stepped ramp of 0 → 2 → 5 → 10 concurrent streams with a 64 KB payload per stream. Source: `.agents/report/2026-10-17-stress-harness-phase2-remote-pi2.md` (lines 12–17, 26–27, 35–42). Newer Phase V rated-load and soak evidence (measured 2026-12-22) is in `.agents/report/2026-12-24-phase-v-final.md` (V7–V8) and the second table below:

| Metric | Measured Physical Value | Target Budget | Status |
|---|---|---|---|
| **Idle Process RSS** | **8.66 MB** | < 15.0 MB | **PASS** (Baseline idle) |
| **Active Load RSS (2 Streams)** | **8.80 MB** (8,800 kB) | < 35.0 MB | **PASS** (< 26% of budget) |
| **Active Load RSS (5 Streams)** | **8.88 MB** (8,880 kB) | < 35.0 MB | **PASS** (< 26% of budget) |
| **Active Load RSS (10 Streams)** | **8.97 MB** (8,976 kB) | < 35.0 MB | **PASS** (+316 kB delta over 10 streams) |
| **Dynamic Heap/Stack (`RssAnon`)** | **2.61 MB** (2,680 kB) | Bounded via `GOMEMLIMIT=24MiB` + `GOGC=50` | Zero uncontrolled growth |
| **Clean Binary Code (`RssFile`)** | **6.15 MB** (6,296 kB) | Clean file-backed pages | Pure Go static executable |
| **Host System Free RAM** | **849 MB – 850 MB** free | > 500 MB safe margin | **PASS** (Zero OOM pressure) |
| **Teardown & FD Reclamation** | Returned to **11 FDs** post-test | Zero socket leak | **PASS** (Zero zombie sessions) |
| **Hop 2 TCP Dial RTT** | **1.61 ms – 3.21 ms** | Real-time SYN inspection | Microsecond precision |
| **Disk & Swap Activity** | **0 bytes** (Zero disk writes) | Zero flash wear | **PASS** (MicroSD wearout protected) |

### Phase V Rated Load & Soak (measured 2026-12-22)

Source: `.agents/report/2026-12-24-phase-v-final.md` (V7–V8); raw artifacts under `.agents/report/phase-v-artifacts/`.

| Test | Load | Measured Physical Value | Target Budget | Status |
|---|---|---|---|---|
| **V7 Rated Load** | 32 Mode 1 streams + 8 WebSocket clients | **11,360 KB RSS** at 32 sessions + 8 WS (peak `VmHWM` **11,360 KB**); **11,388 KB** at 32 sessions with 7 WS; **11,408 KB** post-teardown (0 sessions, 0 WS, ≈ 11.1 MB); **219 FDs**; **132 goroutines** | < 35 MB | **PASS** |
| **V8 Soak** | 7 h 09 m / 808 stages (planned 24 h) | Max RSS **9,952 KB** (≈ 9.7 MB), flat across the run (3.3× under the 32,768 KB threshold) | < 32 MB | **PARTIAL PASS** (circuit breaker aborted after a workstation→Pi network flap; relay never faulted) |

---

## Configuration & NetBird Recipe

`microvnc-relay` separates static daemon settings (`config.yaml`) from dynamic target machines (`targets.yaml`) so adding or editing targets via the WebUI or CLI never touches your bind addresses or security policies:

```yaml
# /etc/microvnc-relay/config.yaml
server:
  web_bind: "100.64.0.1:8080"  # Bind to your NetBird wt0 interface
  vnc_bind: "100.64.0.1"       # Listeners accessible only via WireGuard mesh
  mode2_reverse_port: 5500     # Reverse VNC target machines connect here
  mode2_viewer_port: 5901      # Viewers connect here specifying matching ID
  targets_file: "targets.yaml" # Dedicated target list (top-level targets_file is deprecated)

security:
  auth_enabled: true           # First run requires the one-time token printed in the journal/terminal
  session_timeout_minutes: 1440
  session_idle_timeout_minutes: 0  # optional sliding idle expiry (0 = off)

access_control:
  enabled: true
  allowed_subnets:
    - "100.64.0.0/10"          # NetBird overlay subnet only
    - "127.0.0.1/32"           # also applied to the WebUI, REST API and WebSocket
```

### First-Run Setup (Token-Only)

A fresh install has **no default credentials**. On first start the relay prints a one-time setup token:

```bash
# systemd install:
sudo journalctl -u microvnc-relay -n 50 | grep -i "setup token"
# foreground run: look for "One-time setup token:" in the terminal output
```

Paste that token into the WebUI setup form along with the new administrator username and password (10–72 bytes). The token is held in memory only, is never served over HTTP, and is invalidated as soon as setup completes.

Change the password while signed in via **Account → Change password**. If you
**forgot the password**, the reset is explicit (systemd install shown — macOS,
Windows and no-systemd variants are in [docs/INSTALL.md](docs/INSTALL.md)):

```bash
sudo systemctl stop microvnc-relay
sudo rm /etc/microvnc-relay/auth.json
sudo systemctl start microvnc-relay
# read the newly printed setup token and complete setup again
```

An **HTTP 429 "too many attempts"** is a different thing: the in-memory login
limiter, not a lost credential. You still know the password — wait out the
advertised `Retry-After` (a short progressive delay after 3 failures; a 5th
failure triggers a 15-minute lockout) or restart the service, and do **not**
delete `auth.json` for it ([docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md)).

```yaml
# /etc/microvnc-relay/targets.yaml
targets:
  - id: "workbench-pi"
    name: "Workbench Pi 2"
    host: "192.168.1.50"
    port: 5900                 # Can be 5900 (VNC), 3389 (RDP), 22 (SSH)
    virtual_port: 5910         # Connect via 100.64.0.1:5910
    mode2_id: 1234
    enabled: true
```

### Hot-Reload vs. Restart
- **Adding/Editing Devices**: Can be done live in the WebUI (with instant port-conflict detection and status toasts) or by editing `targets.yaml` and running `microvnc-relay --reload` (or `sudo systemctl reload microvnc-relay`). Active connections on other ports will **not** be dropped.
- **System Settings** (`server.*`, `features.*`, `security.*`): Require `sudo systemctl restart microvnc-relay`.
- **Config Validation**: Test your configuration and check for port collisions before restarting with `microvnc-relay -c config.yaml --check-config` (exit code `0` = valid).

---

## Development & Gate 0 Verification

Run the fast checks:

```bash
go test ./...
go vet ./...
go test -race ./...
```

Cross-build the full matrix:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
```

### Dev-only Docker Data-Plane Harness

`deploy/dev/compose.yaml` builds a four-relay topology (`Hub ➔ Site DMZ ➔ Floor Pi ➔ target`) plus synthetic VNC targets. Each relay binds the real per-hop ports in its own container netns; only the Hub and Site DMZ publish host ports.

```bash
bash scripts/gate0-compose.sh

# optional tc netem 50ms / 1% loss
GATE0_WITH_NETEM=1 bash scripts/gate0-compose.sh

# optional A -> B -> A loop; admission caps contain it
GATE0_WITH_LOOP=1 bash scripts/gate0-compose.sh
```

This image is built with `-tags dev` and includes `synthetic-vnc`, fault injection (`/debug/fault/rst`, `/debug/fault/drop`), and pprof. It is **not** the production image; production containerization stays in Phase 4.

### Soak Testing

Run from a workstation, never from the Pi itself:

```bash
bash scripts/soak.sh \
  --relay 100.100.131.74 \
  --duration 86400 \
  --streams 10 \
  --ssh-host nb-api-apipi
```

The script repeatedly drives 30s stream ramps (1 MiB per stream at a 0.25 MB/s cap by default), records RSS/cgroup memory/Slab/FD/HTTP reachability/heartbeat latency/stage counters to CSV, and aborts on two consecutive failed HTTP checks, two heartbeats above 500ms, RSS above 32MB, or available RAM below 400MB. It also checks that end-of-run FDs return to baseline. Each run writes a matching `.log` containing the git commit, Go version, stress-binary SHA-256, exact command line, and per-stage output.

On the relay host, `scripts/verify-pi2.sh` reports RSS, cgroup memory, kernel Slab, FDs, goroutines (dev build), disk writes, and API health.

### Cloned SD/eMMC Images

`scripts/prepare-cloned-image.sh` regenerates the machine-id, deletes `auth.json`, and removes the future relay identity state file so a cloned card does not share credentials or identity. It deliberately leaves `targets.yaml` for manual review.

## Explicit Non-Goals (Delegate Outward)

To ensure this daemon remains under 35MB RSS and never wears out MicroSD flash storage:
- **No UDP Relay**: TCP-only byte streaming. UDP / WireGuard traffic stays on NetBird natively.
- **No Load Balancing**: Strictly 1 virtual port $\to$ 1 target machine. Use HAProxy upstream if you need load balancing.
- **No TLS Termination**: Transport encryption is offloaded to NetBird's kernel-level ChaCha20-Poly1305.

---

## Hardware Targets

> **ARMv6 status (Raspberry Pi 1 / Zero)**: The `GOARM=6` binary cross-compiles, passes the QEMU `linux/arm/v7` + `GOARM=6` test suite, and starts on a Raspberry Pi 2 (ARMv7) without `SIGILL`. A physical 24h soak and a 256MB memory-envelope measurement on a real Pi 1/Zero are still **deferred**. It is expected to work on Pi 1 hardware, but that is not yet physically verified.

| Platform | Architecture | System RAM | Process Budget | Measured RSS |
|---|---|---|---|---|
| **Raspberry Pi 1 (A/B/B+) & Pi Zero / Zero W** | ARMv6 (`armv6l` / `armhf`, `GOARM=6`) | 256MB – 512MB | < 25 MB | **Not yet measured** (build + QEMU verified; physical soak pending) |
| **Raspberry Pi 2 / Orange Pi Zero LTS** | ARMv7 (`armv7l`, `GOARM=7`) | 256MB – 512MB | < 30 MB | **~8.9 MB** (Raspberry Pi 2, 10 streams, 2026-10-17; **11,360 KB** at 32 sessions + 8 WS / **11,408 KB** post-teardown, 2026-12-22; Orange Pi Zero LTS not yet measured) |
| **Armbian TV Boxes** | ARMv7 / ARM64 | 512MB – 1GB | < 35 MB | **Not yet measured** |
| **Raspberry Pi 3/4/5** | ARM64 (`aarch64`) | 1GB – 8GB | < 35 MB | **Not yet measured** |
| **Linux Servers & Workstations** | x86-64 (`amd64`) | 1GB+ | < 40 MB | **Not yet measured** |

---

## 🔒 Security Disclaimer & Limitation of Liability

```
THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE, AND NONINFRINGEMENT. IN NO EVENT SHALL
THE AUTHORS BE LIABLE FOR ANY CLAIM, DAMAGES, OR OTHER LIABILITY ARISING
FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE.
```

- **User Responsibility**: You are solely responsible for access controls, interface binding, and firewall rules.
- **No Public WAN Exposure**: Never expose raw VNC ports or the WebUI directly to the public internet without an encrypted overlay (NetBird, WireGuard, Tailscale) or reverse proxy TLS.
- **Limitation of Liability**: The authors and contributors accept no liability for security incidents, data loss, downtime, or hardware damage.

---

## License

This project is licensed under the **Apache License, Version 2.0**. See the [LICENSE](LICENSE) file for details.
