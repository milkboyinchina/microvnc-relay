# Why μVNC Relay?

This page explains why VNC still matters in 2026, how μVNC Relay modernizes it without the bloat, and how its deployment footprint compares to alternative remote-access stacks. It is the long-form rationale behind the project; see the [README](../README.md) for installation, configuration and usage.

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

### Resolution Independence: Why 1080p and 4K Do Not Inflate RAM

Unlike gateways like Apache Guacamole that decode video frames into an uncompressed internal bitmap ($1920 \times 1080 \times 4\text{ bytes} \approx 8.3\text{ MB}$ per screen in memory):
- **Zero Framebuffer Caching**: `microvnc-relay` is a transparent byte-stream pipe. It never decodes RFB dirty rectangles or holds full screen frames in memory.
- **Fixed Bounded Chunking**: Streaming uses the Linux kernel `splice(2)` fast path with per-direction 16 KB pipes when available (metered bytes come from splice return values); the reusable `sync.Pool` of **32 KB buffers** is the userspace fallback and the QoS pacing path (`max_session_kbps`). Each active connection holds at most ~64 KB of transient TCP data in flight regardless of whether the remote desktop resolution is $640 \times 480$, $1080\text{p}$, or $4\text{K}$.
- **What Scales with Resolution**: Screen resolution and graphical motion scale **network bandwidth** (e.g., 2–15 Mbps per active 1080p stream) and **CPU packet handling** (~10%–25% CPU on a 900MHz Cortex-A7 under heavy redraws), while process RAM remains bounded **under 12 MB**.
