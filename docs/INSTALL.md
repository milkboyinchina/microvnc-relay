# Installation

How to obtain, build and run μVNC Relay on Linux, macOS and Windows. For a
ten-minute guided first run see [QUICKSTART.md](QUICKSTART.md); for every
configuration key see [CONFIGURATION.md](CONFIGURATION.md); for failures see
[TROUBLESHOOTING.md](TROUBLESHOOTING.md).

Commands marked **(untested)** were not executed on the stated platform while
this guide was written; they are standard platform commands or are derived
from the repository's own scripts and unit file. Everything else in this file
was run and verified on Linux (Go 1.26.12) on 2026-12-24.

---

## 1. Requirements

| OS | Architecture | Minimum RAM | Status |
|---|---|---|---|
| Linux (Debian, Ubuntu, Raspberry Pi OS, Armbian) | armhf (ARMv6), armv7, arm64, amd64 | 256 MB (Pi 1/Zero class; process budget < 25–35 MB RSS) | **Primary production target.** Full feature set: zero-copy `splice(2)` fast path, Hop 1 `TCP_INFO` RTT, SIGHUP live reload, systemd unit + installer script. |
| macOS | arm64, amd64 | Not measured (relay budget < 35 MB RSS at rated load) | Secondary. Builds and runs; SIGHUP reload works. No `splice(2)` fast path, no Hop 1 `TCP_INFO` RTT (§11). |
| Windows | amd64 | Not measured (relay budget < 35 MB RSS at rated load) | Secondary. Builds and runs. No SIGHUP reload (restart instead), no `splice(2)` fast path, no Hop 1 `TCP_INFO` RTT (§11). |

- **Go 1.26.12+** to build (`go.mod:3` pins `go 1.26.12`).
- No C compiler: the binary is pure Go (`CGO_ENABLED=0`), a single static
  executable with zero runtime dependencies.
- For the systemd install: systemd on the target, root (or sudo).

The Linux-first status is not cosmetic: the zero-copy fast path
(`internal/proxy/proxy_linux.go`, with the non-Linux fallback in
`internal/proxy/proxy_other.go`), the Hop 1 RTT probe
(`internal/telemetry/tcpinfo_linux.go` vs `tcpinfo_other.go`) and SIGHUP
reload (`cmd/microvnc-relay/signal_posix.go` vs `signal_windows.go`) are all
platform-gated. None of them is a requirement for correctness: every platform
builds and runs, and the non-Linux fallbacks preserve metering and half-close
behavior. **On Windows, WSL2 runs the Linux binary with the full Linux feature
set — see §7 "Windows via WSL".** See §11 for the full comparison.

## 2. Download a release binary

> **No release has been published yet (as of 2026-12-24).** `git tag -l` is
> empty and `gh release list` returns nothing. The release workflow now exists
> (`.github/workflows/release.yml`): pushing a `v*.*.*` tag, or running it
> manually via `workflow_dispatch` with a version input, builds the seven
> assets below and attaches them plus `checksums.txt` to a GitHub Release.
> It has never run yet, so there is nothing to download until the maintainer
> publishes the first tag. Until then, build from source (§3). Watch the
> [GitHub Releases page](https://github.com/milkboyinchina/microvnc-relay/releases)
> for the first published release.

Once a release is published, its assets are built by
`.github/workflows/release.yml` and named to match what the systemd installer
already resolves from `uname -m` (`scripts/install-systemd.sh:32-40`), so a
downloaded Linux binary can be passed straight to the installer without
renaming:

| Release asset | Platform | Architecture | Matches on the target |
|---|---|---|---|
| `microvnc-relay-linux-armhf` | Linux | ARMv6 (`GOARM=6`) | `uname -s` = `Linux`, `uname -m` = `armv6l` (Raspberry Pi 1 / Zero) |
| `microvnc-relay-linux-armv7` | Linux | ARMv7 (`GOARM=7`) | `uname -s` = `Linux`, `uname -m` = `armv7l` (Raspberry Pi 2 and other 32-bit ARMv7) |
| `microvnc-relay-linux-arm64` | Linux | arm64 | `uname -s` = `Linux`, `uname -m` = `aarch64` |
| `microvnc-relay-linux-amd64` | Linux | amd64 | `uname -s` = `Linux`, `uname -m` = `x86_64` |
| `microvnc-relay-windows-amd64.exe` | Windows | amd64 | 64-bit Windows (`PROCESSOR_ARCHITECTURE` = `AMD64`; `uname` does not apply) |
| `microvnc-relay-darwin-arm64` | macOS | arm64 | `uname -s` = `Darwin`, `uname -m` = `arm64` (Apple silicon) |
| `microvnc-relay-darwin-amd64` | macOS | amd64 | `uname -s` = `Darwin`, `uname -m` = `x86_64` (Intel Mac) |

The Linux `uname -m` values come from `scripts/install-systemd.sh:32-40`
(`x86_64` also matches the Linux host that verified this guide). The macOS
(`Darwin`, `arm64`, `x86_64`) and Windows identifiers are the standard
platform values; they were not checked on macOS/Windows hardware here.

Download the asset for your target together with `checksums.txt` from the
same release and verify the SHA-256 before running it. On **Linux**, run
`sha256sum -c` (verified on this host on 2026-12-24 against a checksum list
in the release's exact `<sha256>  <filename>` format; `--ignore-missing`
skips assets you did not download):

```bash
sha256sum -c --ignore-missing checksums.txt
# microvnc-relay-linux-armv7: OK
```

On **macOS**, the system utility is `shasum` **(untested on macOS hardware —
only its checksum format was exercised on Linux below)**; download all assets
or expect `FAILED open or read` for the ones you did not download:

```bash
shasum -a 256 -c checksums.txt
# microvnc-relay-darwin-arm64: OK
```

On **Windows** there is no built-in `sha256sum`; compare the value with the
matching line of `checksums.txt` using PowerShell **(untested)**:
`Get-FileHash .\microvnc-relay-windows-amd64.exe -Algorithm SHA256`.

The installer also falls back to a plain `./microvnc-relay` if the
architecture-specific name is absent (`scripts/install-systemd.sh:60-68`).
Then continue with §4 (Linux systemd) or run the binary per §6 (macOS) / §7
(Windows).

## 3. Build from source

All builds below set `CGO_ENABLED=0` (static binary, no libc dependency) and
stamp the version with `-ldflags "-s -w -X main.Version=$(git describe --tags
--always)"`. Without the stamp the binary reports the default `0.1.0-alpha`
(`cmd/microvnc-relay/main.go:25`).

### Linux

Native build:

```bash
CGO_ENABLED=0 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" \
  -o microvnc-relay ./cmd/microvnc-relay
./microvnc-relay --version
# μVNC Relay (microvnc-relay) version <stamp> (dev_build=false)
```

Cross-build matrix (the four Linux targets, named as the installer expects
them; all four verified to compile on 2026-12-24):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay-linux-armhf ./cmd/microvnc-relay
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay-linux-armv7 ./cmd/microvnc-relay
CGO_ENABLED=0 GOOS=linux GOARCH=arm64       go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay-linux-arm64 ./cmd/microvnc-relay
CGO_ENABLED=0 GOOS=linux GOARCH=amd64       go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay-linux-amd64 ./cmd/microvnc-relay
```

An ARMv7 binary (`GOARM=7`) crashes with `SIGILL` on ARMv6 hardware — match
the architecture to the target (see
[TROUBLESHOOTING.md](TROUBLESHOOTING.md), "Wrong binary on the Pi" section).

A dev build with the debug bridge (`go build -tags dev ...`) exists for
development only; never ship it.

### macOS

Cross-compile from a Linux or Windows host (both verified to compile on
2026-12-24; the `--version` output itself was only verified on Linux — the
code path is the same `fmt.Printf`):

```bash
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay-darwin-arm64 ./cmd/microvnc-relay
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay-darwin-amd64 ./cmd/microvnc-relay
```

On a Mac, run the plain native build from §Linux with `-o microvnc-relay`.

### Windows

Cross-compile from Linux (verified on 2026-12-24; produces a PE32+ console
executable):

```bash
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay.exe ./cmd/microvnc-relay
```

Native builds on Windows **(untested)** — PowerShell:

```powershell
$env:CGO_ENABLED = "0"
go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o microvnc-relay.exe ./cmd/microvnc-relay
```

cmd.exe **(untested)**:

```bat
set CGO_ENABLED=0
for /f %%i in ('git describe --tags --always') do set VER=%%i
go build -ldflags "-s -w -X main.Version=%VER%" -o microvnc-relay.exe ./cmd/microvnc-relay
```

## 4. Linux: systemd (Debian, Ubuntu, Raspberry Pi OS, Armbian)

Two paths: the installer script, or the manual steps it performs. Both are
**(untested)** on this guide's host — they require root on a systemd target
and were derived by reading `scripts/install-systemd.sh` and
`packaging/systemd/microvnc-relay.service`.

### 4a. Installer script

```bash
# Build the binary matching your target first (armv7 example, §3), then:
sudo bash scripts/install-systemd.sh ./microvnc-relay-linux-armv7

# Explicit config/targets (defaults: ./config.example.yaml, ./targets.example.yaml):
sudo bash scripts/install-systemd.sh ./microvnc-relay-linux-armv7 ./config.yaml ./targets.yaml

# Keep the service running as root (skip the Stage 2 uvnc migration):
sudo bash scripts/install-systemd.sh --keep-root ./microvnc-relay-linux-armv7
```

What the script does, in order (`scripts/install-systemd.sh:70-194`):

1. Copies the binary to `/usr/local/bin/microvnc-relay` (mode 0755).
2. Creates `/etc/microvnc-relay/`, copies `config.yaml` and `targets.yaml`
   with mode **0600**, and preserves existing files if present.
3. Creates `/run/microvnc-relay/` (mode 0750) for the PID file.
4. Enables `net.ipv4.tcp_mtu_probing=1` via
   `/etc/sysctl.d/99-microvnc-relay.conf` (existing settings preserved).
5. Warns if the memory cgroup is unavailable — the unit's `MemoryHigh` /
   `MemoryMax` would be inert.
6. **Stage 2 (default):** creates the `uvnc` system user/group, chowns
   `/etc/microvnc-relay` and `/run/microvnc-relay` to it, and writes the
   drop-in `/etc/systemd/system/microvnc-relay.service.d/10-uvnc-stage2.conf`
   (`User=uvnc`, `CAP_NET_BIND_SERVICE` only). `--keep-root` skips this and
   removes any existing drop-in.
7. Installs the unit to `/etc/systemd/system/microvnc-relay.service`, runs
   `daemon-reload`, `enable`, and `try-restart`.

Then start and watch it:

```bash
sudo systemctl start microvnc-relay
sudo journalctl -u microvnc-relay -f
```

The shipped unit (`packaging/systemd/microvnc-relay.service:25-31`) sets
`GOMEMLIMIT=24MiB`, `GOGC=50`, `MemoryHigh=32M`, `MemoryMax=48M`,
`MemorySwapMax=0`, `LimitNOFILE=65536`, `LimitCORE=0`, `TasksMax=256`, plus
Stage 1 sandboxing (`ProtectSystem=strict`, `PrivateTmp`, …) and
`RuntimeDirectory=microvnc-relay`.

### 4b. Manual install (what the script does, by hand)

```bash
# 1. Binary
sudo install -m 0755 microvnc-relay-linux-armv7 /usr/local/bin/microvnc-relay

# 2. Config directory
sudo mkdir -p /etc/microvnc-relay

# 3. Config + targets, owner-only (the daemon warns on looser modes)
sudo cp config.yaml  /etc/microvnc-relay/config.yaml
sudo cp targets.yaml /etc/microvnc-relay/targets.yaml
sudo chmod 0600 /etc/microvnc-relay/config.yaml /etc/microvnc-relay/targets.yaml

# 4. Unit file
sudo install -m 0644 packaging/systemd/microvnc-relay.service \
  /etc/systemd/system/microvnc-relay.service

# 5. Enable and start
sudo systemctl daemon-reload
sudo systemctl enable --now microvnc-relay
```

The manual path skips the `uvnc` user, the Stage 2 drop-in and the MTU-probing
sysctl; the service runs as root (Stage 1 hardening only). `/run/microvnc-relay`
is created by the unit's `RuntimeDirectory=` directive on every start.

### Reading the first-run setup token (systemd)

```bash
sudo journalctl -u microvnc-relay -n 50 | grep -i "setup token"
```

See §8 for what to do with it.

### Reset the admin password (systemd)

If the password is **forgotten** (this is not the HTTP 429 rate-limit lockout —
see §8), delete the credential file and re-run setup:

```bash
sudo systemctl stop microvnc-relay
sudo rm /etc/microvnc-relay/auth.json
sudo systemctl start microvnc-relay
sudo journalctl -u microvnc-relay -n 50 | grep -i "setup token"
```

The relay prints a **new** one-time setup token (different from any previous
one), `GET /api/v1/auth/status` reports `setup_required: true` again, and the
WebUI setup form re-opens. Complete setup with the new token; `auth.json` is
recreated with mode 0600. The mechanism was verified end-to-end on Linux on
2026-12-24 with a foreground throwaway relay; the `systemctl`/`journalctl`
wrapper is the standard systemd form and inherits this section's **(untested)**
status on the guide's host.

## 5. Linux: without systemd

Run the binary directly in the foreground:

```bash
./microvnc-relay -c /path/to/config.yaml
```

A minimal config that starts a WebUI-protected relay (verified to start on
2026-12-24; devices then live in `targets.yaml` next to the config, or inline
under `devices:`):

```yaml
features:
  webui_enabled: true
server:
  web_bind: "127.0.0.1:8080"
  vnc_bind: "0.0.0.0"
security:
  auth_enabled: true
```

If you omit `-c`, the config is auto-detected in this order
(`cmd/microvnc-relay/main.go:408-425`): `/etc/microvnc-relay/config.yaml`,
then `./config.yaml`, then `./config.example.yaml` (relative to the process's
working directory).

**OpenRC / runit:** the shipped unit file and installer script assume systemd;
this repository provides no script for other init systems. Under OpenRC or
runit, supervise the binary yourself (an OpenRC init script, or a runit service
directory whose `run` script execs `microvnc-relay -c /etc/microvnc-relay/config.yaml`),
and handle the PID file and SIGHUP reload (`microvnc-relay --reload`) manually
if you want live reload.

**Reset the admin password:** if the password is **forgotten** (not the HTTP
429 limiter — see §8), stop the foreground process (Ctrl-C), delete `auth.json`
from the directory holding the `config.yaml` you passed with `-c` (or the
auto-detected one), and restart:

```bash
rm /path/to/config-dir/auth.json
./microvnc-relay -c /path/to/config.yaml
# read the new "One-time setup token:" line from the terminal output
```

Verified on Linux on 2026-12-24 (foreground run, loopback-only relay): the new
token differs from the old one and setup re-opens.

## 6. macOS

1. **Obtain the binary**: cross-compile (§3) or build natively on the Mac.
2. **Make it executable** **(untested)**:

   ```bash
   chmod +x ./microvnc-relay-darwin-arm64
   ```

3. **Gatekeeper**: a binary downloaded from the internet carries the
   quarantine attribute and may be blocked. Remove it **(untested)**:

   ```bash
   xattr -d com.apple.quarantine ./microvnc-relay
   ```

4. **Run in the foreground**:

   ```bash
   ./microvnc-relay -c ./config.yaml
   ```

   `/etc/microvnc-relay/config.yaml` will not exist on macOS, so auto-detection
   (§5) resolves to `./config.yaml` next to where you run the binary, falling
   back to `./config.example.yaml`.

5. **Live reload works on macOS.** `cmd/microvnc-relay/signal_posix.go` is
   built with `//go:build !windows` and sends a real `syscall.Kill(pid,
   syscall.SIGHUP)`, so `microvnc-relay --reload` and `kill -HUP <pid>` behave
   as on Linux. (Code-verified; not run on macOS hardware.)

6. **Run at login via launchd** **(untested example)** — save as
   `~/Library/LaunchAgents/com.microvnc.relay.plist`:

   ```xml
   <?xml version="1.0" encoding="UTF-8"?>
   <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
     "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
   <plist version="1.0">
   <dict>
     <key>Label</key>
     <string>com.microvnc.relay</string>
     <key>ProgramArguments</key>
     <array>
       <string>/usr/local/bin/microvnc-relay</string>
       <string>-c</string>
       <string>/usr/local/etc/microvnc-relay/config.yaml</string>
     </array>
     <key>RunAtLoad</key><true/>
     <key>KeepAlive</key><true/>
     <key>StandardOutPath</key><string>/tmp/microvnc-relay.log</string>
     <key>StandardErrorPath</key><string>/tmp/microvnc-relay.log</string>
   </dict>
   </plist>
   ```

   Load it with `launchctl load ~/Library/LaunchAgents/com.microvnc.relay.plist`.
   The first-run setup token goes to stderr, i.e. into the log file above.

7. **Limitations on macOS** (see §11): no `splice(2)` zero-copy fast path —
   all forwarding uses the userspace pooled-buffer path, bandwidth metering
   still works (`internal/proxy/proxy_other.go`); Hop 1 `TCP_INFO` RTT reports
   0 / unavailable (`internal/telemetry/tcpinfo_other.go`).

**Reset the admin password (macOS)** — if the password is **forgotten** (not
the HTTP 429 limiter, §8): stop the relay (Ctrl-C in the foreground terminal,
or `launchctl unload ~/Library/LaunchAgents/com.microvnc.relay.plist` if you
loaded the job from step 6), delete `auth.json` from the directory holding the
`config.yaml` you passed (for the common case next to the binary, `./auth.json`),
then restart and read the new token from the terminal output (or the launchd
log file from step 6):

```bash
rm ./auth.json
./microvnc-relay -c ./config.yaml
```

**(untested)** — not run on macOS hardware. The mechanism (delete `auth.json`
→ new token → setup re-opens) was verified on Linux on 2026-12-24; the macOS
commands are the standard foreground/launchd forms.

## 7. Windows

1. **Obtain `microvnc-relay.exe`**: cross-compile from Linux (§3) or build
   natively.

2. **Where `config.yaml` goes**: `/etc/microvnc-relay/config.yaml` does not
   exist on Windows, so auto-detection resolves to `./config.yaml` — relative
   to the process's **working directory**. Put `config.yaml` beside the exe
   and run from that directory, or pass `-c` with an absolute path.

3. **Run** **(untested)** — PowerShell:

   ```powershell
   .\microvnc-relay.exe -c .\config.yaml
   ```

   cmd.exe **(untested)**:

   ```bat
   microvnc-relay.exe -c config.yaml
   ```

4. **Firewall** **(untested example)** — allow inbound connections to the
   relay's ports:

   ```powershell
   New-NetFirewallRule -DisplayName "microvnc-relay" -Direction Inbound -Program "C:\path\to\microvnc-relay.exe" -Action Allow
   ```

5. **Run at logon via Task Scheduler** **(untested example)**:

   ```bat
   schtasks /Create /TN "microvnc-relay" /TR "C:\path\to\microvnc-relay.exe -c C:\path\to\config.yaml" /SC ONLOGON
   ```

6. **Limitations on Windows** (see §11):
   - **No live reload.** `--reload` fails with "live reload via SIGHUP signal
     is not supported on Windows" (`cmd/microvnc-relay/signal_windows.go:7-9`).
     Restart the process instead — wording consistent with
     [TROUBLESHOOTING.md](TROUBLESHOOTING.md), "Windows build fails or
     `--reload` does not work".
   - The PID file is still written on Windows (`pidfile_windows.go` creates it
     normally), but `sendReloadSignal` always errors and `isProcessAlive`
     returns `false`, so `--reload` can never succeed there — the PID file is
     only useful for your own process management.
   - No `splice(2)` fast path (userspace pooled-buffer path; metering still
     works — `internal/proxy/proxy_other.go`).
   - Hop 1 `TCP_INFO` RTT reports 0 / unavailable
     (`internal/telemetry/tcpinfo_other.go`).

**Reset the admin password (Windows)** — if the password is **forgotten** (not
the HTTP 429 limiter, §8): stop the relay (Ctrl+C in the console window, or end
the task via Task Manager if it runs in the background), delete `auth.json` from
the folder that holds your `config.yaml`, then restart `microvnc-relay.exe` and
read the new "One-time setup token:" line from the console output.

PowerShell **(untested)**:

```powershell
Remove-Item .\auth.json
.\microvnc-relay.exe -c .\config.yaml
```

cmd.exe **(untested)**:

```bat
del auth.json
microvnc-relay.exe -c config.yaml
```

The mechanism (delete `auth.json` → new token → setup re-opens) was verified on
Linux on 2026-12-24; the Windows commands were not run on Windows.

### Windows via WSL

**WSL2 runs a real Linux kernel**, so inside a WSL2 distribution you run the
**Linux binary** (§3 Linux target matching your distro's architecture) and get
the full Linux feature set — not the reduced Windows feature set above:

- `splice(2)` zero-copy fast path (same as native Linux)
- Hop 1 `TCP_INFO` RTT
- SIGHUP live reload (`--reload`)
- systemd integration, if enabled in `/etc/wsl.conf`:

  ```ini
  [boot]
  systemd=true
  ```

  Then restart the distribution (`wsl --shutdown` in PowerShell) and follow §4.

**WSL1 does not implement `splice(2)`** — it translates Linux syscalls to
Windows and returns `ENOSYS` for unsupported ones. The relay handles this
automatically: on the first `splice(2)` call it treats `ENOSYS`/`EINVAL` as
"not available on this kernel" and falls back to the userspace pooled-buffer
path with metering intact (`internal/proxy/proxy_linux.go:118-124`). It runs,
but without the zero-copy fast path — **use WSL2**.

To confirm which path is active, check the metrics after a session has
connected (`GET /api/v1/metrics`): `splice_directions_total` > 0 means the
kernel fast path is in use; `splice_fallbacks_total` > 0 means the userspace
fallback was taken.

> **Networking note:** under WSL2's default NAT mode, ports bound inside WSL2
> are reachable from the Windows host via `localhost`, but other LAN hosts need
> a Windows port proxy (`netsh interface portproxy add ...`) and a firewall
> rule. Windows 11 22H2+ with `networkingMode=mirrored` in `.wslconfig` exposes
> WSL2 listeners on the LAN like a native process.

## 8. First run

This section applies to every platform; the platform sections above point here.

**Setup token.** On first start with `security.auth_enabled: true` the relay
prints a one-time setup token to stderr/journal
(`internal/web/auth.go:286`):

```
  FIRST-RUN SETUP REQUIRED
  One-time setup token: <64 hex chars>
```

- systemd install: `sudo journalctl -u microvnc-relay -n 50 | grep -i "setup token"`.
- Foreground run (macOS/Windows/no-systemd): read the terminal output.

The token is never served over HTTP and is discarded once setup completes.

**Create the admin account.** Open the WebUI at `http://<web_bind>/` (the
example config binds `0.0.0.0:8080`), paste the token, and choose an
administrator username and password. Password policy
(`internal/web/auth.go:320-357`): **10–72 bytes**, not all whitespace, and
different from the username. Credentials are stored as a bcrypt hash in
`auth.json` (mode 0600) next to `config.yaml`.

> **There are no default credentials.** If `auth.json` is lost or the password
> is forgotten, setup re-opens with a new token; see the reset procedure in
> [TROUBLESHOOTING.md](TROUBLESHOOTING.md) and the per-platform sections §4–§7.

### Two different "lockouts" — do not confuse them

- **You forgot the password.** Recovery is the reset above: stop the relay,
  delete `auth.json` (next to `config.yaml`), restart, and complete setup again
  with the newly printed token. Per-platform commands: §4 (Linux systemd), §5
  (Linux foreground), §6 (macOS), §7 (Windows).
- **You are rate-limited (HTTP 429 "too many attempts").** This is the
  in-memory login limiter, *not* a lost credential — you still know the
  password. Measured on 2026-12-24: after 3 failed logins for the same
  IP+username, further attempts — **including the correct password** — are
  rejected with 429 (`Retry-After: 2`) until the 5-minute failure window lapses
  (a known, unfixed quirk: the limiter checks the failure count before it
  verifies credentials). Restarting the service clears it immediately (the
  limiter is never persisted). **Do not delete `auth.json`** for a 429: that
  discards a perfectly good credential.

Full 429 guidance is in [TROUBLESHOOTING.md](TROUBLESHOOTING.md).

**Exposure rule (why the relay may refuse to start).**
`EvaluateWebUIExposure` (`internal/config/config_validate.go:326-360`) refuses
to start when **all three** hold: `security.auth_enabled: false`, a non-loopback
`server.web_bind`, and `access_control.enabled: false` — unless
`security.allow_insecure_bind: true` is set explicitly.

**What actually happens with the unmodified example config** (verified on
2026-12-24): `config.example.yaml` sets `auth_enabled: true`
(`config.example.yaml:88`) with `web_bind: "0.0.0.0:8080"` and
`access_control.enabled: false`, so the relay **starts normally** and logs two
warnings — the non-loopback bind warning, and the F28 warning that credentials
cross an unencrypted non-loopback link (`secure_cookies: false`). It does not
refuse. For production, restrict `access_control.allowed_subnets`, bind to a
loopback/overlay address, or serve the WebUI over HTTPS.

## 9. Verify it works

**1. The HTTP surface is up.** There is no `/health` endpoint — the route
table (`internal/web/api.go:137-189`) has none. The documented liveness check
is the public `GET /api/v1/auth/status` (response shape documented in
[API.md](API.md), lines 145–176):

```bash
curl -s http://127.0.0.1:8080/api/v1/auth/status
```

Verified output on 2026-12-24 (adjust host:port to your `server.web_bind`):

```json
{"auth_broken":false,"auth_enabled":true,"authenticated":false,"password_max_bytes":72,"password_min_bytes":10,"secure_cookies":false,"setup_required":true,"version":"95dd17f"}
```

The `version` field reflects the `-ldflags` stamp from §3 (`setup_required`
flips to `false` after you complete first-run setup, §8).

**2. Mode 1 forwarding works.** Point a VNC client at the relay's virtual port
for a registered device — the example config's `pi2-lab` listens on
`<relay-ip>:5910` and forwards to `192.168.1.50:5900`. Verified locally on
2026-12-24: with a device registered against a local test listener, connecting
to the virtual port (15910) delivered the target's `RFB 003.008` banner
through the relay. A real VNC client connection **(untested — needs a live
VNC server target)**.

**3. The device is visible in the WebUI.** Open `http://<web_bind>/` →
**Devices** lists registered targets; **Sessions** shows live streams with
RX/TX and RTT once a client connects.

## 10. Uninstall, upgrade and rollback

### systemd (Linux)

**Uninstall** (derived from the paths the installer writes;
**untested**). Back up `/etc/microvnc-relay/` first if you want to keep
credentials and targets — `auth.json` lives there:

```bash
sudo systemctl disable --now microvnc-relay
sudo rm /etc/systemd/system/microvnc-relay.service
sudo rm -rf /etc/systemd/system/microvnc-relay.service.d   # Stage 2 drop-in
sudo rm /usr/local/bin/microvnc-relay
sudo rm -rf /etc/microvnc-relay
sudo systemctl daemon-reload
```

The `uvnc` system user is not removed by the installer; delete it manually
(`sudo userdel uvnc && sudo groupdel uvnc`) if you want a full cleanup.

**Roll back Stage 2 → root** (from the installer's own header,
`scripts/install-systemd.sh:9-11`):

```bash
sudo rm /etc/systemd/system/microvnc-relay.service.d/10-uvnc-stage2.conf
sudo systemctl daemon-reload && sudo systemctl restart microvnc-relay
```

**Upgrade**: back up `/etc/microvnc-relay/` (`config.yaml`, `targets.yaml`,
`auth.json`), keep the old binary until the new one runs, validate the config
with `microvnc-relay -c /etc/microvnc-relay/config.yaml --check-config`, then
replace the binary (re-running `scripts/install-systemd.sh` as root also
re-applies the Stage 2 migration). Config migration notes — validation rules
that can reject an older config, new optional keys, the `targets_file`
deprecation window and the password-policy change — are in
[UPGRADING.md](UPGRADING.md).

### macOS / Windows

No service manager integration is scripted for either platform. Stop the
process (foreground Ctrl-C, `launchctl unload` on macOS, Task Scheduler end
task on Windows), then delete the binary and its `config.yaml` / `targets.yaml`
/ `auth.json`. Upgrading is a binary replacement; follow
[UPGRADING.md](UPGRADING.md) for config changes.

## 11. Limitations by platform

| Capability | Linux | macOS | Windows |
|---|---|---|---|
| Zero-copy `splice(2)` fast path | Yes | No — userspace pooled-buffer path¹ | No — userspace pooled-buffer path¹ |
| Hop 1 `TCP_INFO` RTT | Yes | No — reports 0 / unavailable² | No — reports 0 / unavailable² |
| Live reload (SIGHUP) | Yes (`systemctl reload`, `--reload`) | Yes (`--reload`, `kill -HUP`)³ | No — restart instead⁴ |
| systemd integration | Yes (unit + `scripts/install-systemd.sh`) | No (launchd instead) | No (Task Scheduler instead) |
| Memory cgroup limits (`MemoryHigh`/`MemoryMax`) | Yes (shipped unit) | No | No |

¹ `internal/proxy/proxy_other.go` (`//go:build !linux`): `spliceMetered`
returns `handled=false` and increments `spliceFallbacks`; callers fall back to
the userspace `sync.Pool` buffer path while preserving metering and half-close
behavior. Bandwidth metering still works on macOS/Windows.

² `internal/telemetry/tcpinfo_other.go` (`//go:build !linux`):
`ExtractTCPInfoRTT` returns `(0, nil)` — Hop 1 RTT is a no-op off Linux.

³ `cmd/microvnc-relay/signal_posix.go` (`//go:build !windows`): real
`syscall.Kill(pid, SIGHUP)`; code-verified, not run on macOS hardware.

⁴ `cmd/microvnc-relay/signal_windows.go:7-13`: `sendReloadSignal` returns
"live reload via SIGHUP signal is not supported on Windows" and
`isProcessAlive` returns `false`.

The systemd row cites `packaging/systemd/microvnc-relay.service` and
`scripts/install-systemd.sh`, which exist only for Linux targets.

**Windows via WSL.** WSL2 runs a real Linux kernel, so the **Linux binary**
inside WSL2 has the full Linux column: `splice(2)`, `TCP_INFO` RTT, SIGHUP
reload, and systemd (with `systemd=true` in `/etc/wsl.conf`). WSL1 does not
implement `splice(2)`; the relay detects `ENOSYS`/`EINVAL` on the first call and
falls back to the userspace path automatically, like native Windows. See §7
"Windows via WSL".
