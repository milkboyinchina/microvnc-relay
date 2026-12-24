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
| [docs/QUICKSTART.md](docs/QUICKSTART.md) | Build, first run, WebUI, systemd install |
| [docs/CONFIGURATION.md](docs/CONFIGURATION.md) | Every config key with type, default, meaning and reload behavior |
| [docs/API.md](docs/API.md) · [docs/openapi.yaml](docs/openapi.yaml) | REST/WebSocket reference and OpenAPI 3.1 spec |
| [docs/UPGRADING.md](docs/UPGRADING.md) | Migrating a pre-Phase-B config (new keys, password policy, `targets_file`) |
| [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) | Bind/auth/port/cross-compile/RSS failures and FAQ |
| [SECURITY.md](SECURITY.md) | Threat model and vulnerability disclosure |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Build, test and PR workflow |
| [blueprints/BLUEPRINT.md](blueprints/BLUEPRINT.md) | Architecture specification and roadmap |
| [docs/adr/](docs/adr/) | Architecture decision records |
| [CHANGELOG.md](CHANGELOG.md) | Release history |

---

## Why I Built This & Why VNC in 2026?

People often ask: *"Why build a VNC relay in 2026 when modern remote desktop tools like RDP and RustDesk exist?"*

The short answer comes down to **real-world production reliability on edge devices**:

1. **The Windows UAC Blackout Problem**:  
   If you have ever used RustDesk, AnyDesk, or TeamViewer to manage a remote Windows machine, you know the frustration: the moment an administrative **User Account Control (UAC)** prompt appears, or when the screen locks, the remote stream freezes or goes black. You are locked out unless someone physically clicks "Yes". VNC running as a system service hooks directly into the Windows Secure Desktop / Winlogon console—it captures UAC elevation dialogs reliably without dropping the session.
2. **RDP's Complexity & Session Locking**:  
   RDP requires Windows Pro/Enterprise licenses (blocked on Windows Home). More annoyingly, RDP forcibly locks the local physical monitor and creates a detached virtual session. When network links flutter, RDP frequently gets stuck in buggy "ghost" sessions or driver blackouts. On Linux, configuring `xrdp` alongside desktop display managers is notoriously brittle.
3. **Instant, Stateless Reconnection**:  
   VNC directly mirrors the physical console framebuffer. If your Wi-Fi or 4G connection drops, reconnecting takes one second and immediately displays the exact screen state without resetting the display driver or spawning a new session.
4. **Why Cloud Hypervisors (Proxmox, Hetzner, KVM) Still Use VNC**:  
   Cloud and VPS providers exclusively use VNC/noVNC for their emergency rescue consoles because it is agentless and works at the hypervisor level. It stays operational during BIOS boot, GRUB menus, kernel panics, BitLocker prompts, and Windows BSODs—scenarios where RDP and RustDesk daemons cannot even start.

### Protocol Comparison: Real-World Operational Trade-offs

| Protocol | Strengths (Pros) | Operational Gotchas (Cons) | Best Fit |
|---|---|---|---|
| **VNC (RFB)**<br>*(via μVNC Relay)* | • **Rock-solid UAC support**: Captures Windows elevation & lock screens without blacking out.<br>• **Instant reconnect**: Directly mirrors physical console; zero "ghost" session bugs.<br>• **Out-of-band reliability**: Works agentless through crashes & bootloaders.<br>• **Ultra-lean**: ~9 MB RSS measured on a Pi 2 (budget < 35 MB at rated load) with zero CPU-intensive video encoding. | • Higher bandwidth on heavy motion (dirty pixel rectangles vs video encoding).<br>• No native audio redirection. | **Unattended server administration, IoT/edge devices, home labs, rescue console** |
| **RDP** | • Very low bandwidth.<br>• Native audio & drive redirection.<br>• Smooth desktop rendering. | • **Licensing & setup**: Blocked on Windows Home.<br>• **Kicks out local screen**: Locks physical console.<br>• Buggy disconnects (orphaned ghost sessions). | **Corporate office workstations, terminal servers** |
| **RustDesk / AnyDesk** | • Smooth high-FPS video streaming (H.264/VP9).<br>• Built-in P2P rendezvous NAT traversal. | • **UAC blackouts**: Admin prompts freeze video unless running as elevated service.<br>• High CPU load on low-power SBCs (software video encoding).<br>• Fragile WebRTC renegotiation on flaky links. | **Ad-hoc helpdesk support, media/video streaming** |

---

## The Role of μVNC Relay: Modernizing VNC Without the Bloat

Raw VNC has great reliability, but historically suffered from three fatal flaws:
- **No NAT Traversal**: Machines behind firewalls cannot be reached without dangerous router port-forwarding.
- **Insecure Cleartext Transport**: Exposing port 5900 to the public internet is a major security risk.
- **No Central Management**: Managing multiple machines meant remembering individual IPs with zero visibility into link quality or active connections.

**`microvnc-relay` solves all three by acting as an ultra-lightweight zero-trust hub:**

```
 [Remote Viewer] ──(WireGuard / NetBird)──► [ μVNC Relay Hub ] ──(Local LAN / Mode 2 ID)──► [Target Machines]
 (TigerVNC or                              (Raspberry Pi / VPS)                             • Windows (UAC Safe)
  noVNC Browser)                            • < 10MB Process RSS                            • Linux (x11vnc)
                                            • 1Hz Telemetry & Meters                        • Hypervisors (QEMU/KVM)
                                            • Hop 1 & Hop 2 RTT                             • Headless SBCs
```

- **Zero Open Router Ports**: Designed to bind exclusively to private mesh networks like **NetBird** (WireGuard overlay `100.64.0.0/10`). All legacy VNC traffic is wrapped inside kernel-level ChaCha20-Poly1305 encryption.
- **Mode 2 Reverse Dial-Out**: Remote machines behind strict NAT dial out to relay port `:5500` with an ID token (`vncserver -connect <relay>:5500 -id 1234`). Viewers connect to port `:5901` with the matching ID, and the relay splices them together.
- **Mode 1 Generic TCP Port Forwarding**: Maps dedicated virtual ports (e.g. `:5910` $\to$ `192.168.1.50:5900`). Because Mode 1 is transparent zero-copy streaming, it works for **any raw TCP protocol** (VNC `:5900`, RDP `:3389/tcp`, SSH `:22`, HTTP `:80`).
- **Two-Hop Latency Engine**:
  - *Hop 1 (Client ↔ Relay)*: Microsecond RTT read directly from Linux kernel `TCP_INFO`.
  - *Hop 2 (Relay ↔ Target)*: Non-intrusive active TCP SYN handshake probes (~1.8ms).
- **Embedded WebUI**: Self-contained dark-mode management dashboard (~33 KB gzipped / ~122 KB raw across the five served files, measured) with live 1Hz WebSocket telemetry. The noVNC viewer and topology map are reserved for Phase 3; their flags default to `false` until implemented.

---

## Full-Stack Deployment Footprint: How We Compare

Many users compare tools based solely on binary size, but in production, what matters is the **entire server stack footprint** (including runtime, database, and background agents):

| Self-Hosted Solution & Components | Gateway / Server Stack RAM | Target Node Client RAM | Database Required? | Disk Footprint | 256MB–512MB SBC Viable? |
|---|---|---|---|---|---|
| **μVNC Relay + NetBird**<br>• `microvnc-relay` (Static Go binary)<br>• NetBird client (WireGuard overlay)<br>• Optional Docker container | **~25 MB – 35 MB total**<br>*(~9.7 MB relay + ~18 MB NetBird)* | **~12 MB – 15 MB**<br>*(Native `x11vnc` / `winvnc` service)* | **❌ None**<br>*(0 disk writes; in-memory ring buffers)* | **< 50 MB**<br>*(Two static Go binaries)* | **✅ Excellent**<br>*(Runs 24/7 on Pi 2 / Orange Pi Zero with 800MB+ free)* |
| **RustDesk Server Stack**<br>• `hbbs` (ID / Rendezvous server)<br>• `hbbr` (Relay server)<br>• SQLite database | **~45 MB – 70 MB** | **~100 MB – 250 MB**<br>*(Desktop video capture & encoder)* | **⚠️ SQLite** | ~120 MB | **⚠️ Marginal**<br>*(Server runs, but software video encoding chokes SBC targets)* |
| **MeshCentral Stack**<br>• Node.js runtime daemon<br>• MongoDB or NeDB | **~250 MB – 450 MB** | ~40 MB – 80 MB<br>*(MeshAgent)* | **⚠️ MongoDB / NeDB** | ~400 MB – 800 MB | **❌ Incompatible**<br>*(Node.js + Mongo exceeds 512MB budget)* |
| **Apache Guacamole Full Stack**<br>• `guacd` (C proxy daemon)<br>• Apache Tomcat (Java web app)<br>• PostgreSQL / MySQL database | **~500 MB – 1.2 GB+**<br>*(JVM heap + DB + guacd)* | **~12 MB – 15 MB**<br>*(Standard VNC server)* | **⚠️ PostgreSQL / MySQL** | **~1.5 GB – 3 GB**<br>*(Heavy JRE & DB storage)* | **❌ Impossible**<br>*(Immediate OOM thrashing / crash on edge hardware)* |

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

### Resolution Independence: Why 1080p and 4K Do Not Inflate RAM

Unlike gateways like Apache Guacamole that decode video frames into an uncompressed internal bitmap ($1920 \times 1080 \times 4\text{ bytes} \approx 8.3\text{ MB}$ per screen in memory):
- **Zero Framebuffer Caching**: `microvnc-relay` is a transparent byte-stream pipe. It never decodes RFB dirty rectangles or holds full screen frames in memory.
- **Fixed Bounded Chunking**: Streaming uses the Linux kernel `splice(2)` fast path with per-direction 16 KB pipes when available (metered bytes come from splice return values); the reusable `sync.Pool` of **32 KB buffers** is the userspace fallback and the QoS pacing path (`max_session_kbps`). Each active connection holds at most ~64 KB of transient TCP data in flight regardless of whether the remote desktop resolution is $640 \times 480$, $1080\text{p}$, or $4\text{K}$.
- **What Scales with Resolution**: Screen resolution and graphical motion scale **network bandwidth** (e.g., 2–15 Mbps per active 1080p stream) and **CPU packet handling** (~10%–25% CPU on a 900MHz Cortex-A7 under heavy redraws), while process RAM remains bounded **under 12 MB**.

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

Change the password while signed in via **Account → Change password**. If you are locked out, the reset is explicit:

```bash
sudo systemctl stop microvnc-relay
sudo rm /etc/microvnc-relay/auth.json
sudo systemctl start microvnc-relay
# read the newly printed setup token and complete setup again
```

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
