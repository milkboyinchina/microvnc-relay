# Quickstart

From a clean checkout to a running relay in about ten minutes. For every
configuration key see [CONFIGURATION.md](CONFIGURATION.md); for the HTTP
surface see [API.md](API.md); for failures see
[TROUBLESHOOTING.md](TROUBLESHOOTING.md).

---

## 1. Requirements

- **Go 1.26.12+** to build (`go.mod` pins the toolchain directive).
- **Linux** for production. Windows builds compile and run, but `--reload`
  (SIGHUP) is not supported there, and Hop 1 `TCP_INFO` RTT falls back to a
  no-op on non-Linux platforms.
- No C compiler: the binary is pure Go (`CGO_ENABLED=0`), stdlib plus four
  pinned modules.
- For the systemd install: systemd on the target, root (or sudo).

## 2. Build

Native build for the machine you are on:

```bash
CGO_ENABLED=0 go build -o microvnc-relay ./cmd/microvnc-relay
```

With a version stamp (otherwise the binary reports `0.1.0-alpha`):

```bash
CGO_ENABLED=0 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" \
  -o microvnc-relay ./cmd/microvnc-relay
```

Cross-build matrix (all must stay green):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64   go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64   go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64  go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64  go build ./...
```

A dev build with the debug bridge (pprof, fault injection, synthetic VNC
targets) is `go build -tags dev ./cmd/microvnc-relay`. Never ship it.

## 3. First run

```bash
cp config.example.yaml config.yaml
# edit config.yaml: set server.web_bind / server.vnc_bind to your address
./microvnc-relay -c config.yaml
```

`config.yaml` next to the binary is also auto-detected (resolution order:
`/etc/microvnc-relay/config.yaml`, `./config.yaml`, `./config.example.yaml`).

On first start with `security.auth_enabled: true` the relay prints a one-time
**setup token** to stderr/journal. It is not served over HTTP and is discarded
once setup completes:

```bash
journalctl -u microvnc-relay -n 50 | grep -i "setup token"
# or, for a foreground run, read the terminal output
```

Open the WebUI (`http://<web_bind>/`), paste the token, and create the
administrator username and password. Password policy: **10–72 bytes**, not all
whitespace, different from the username. Credentials are stored as a bcrypt
hash in `auth.json` (0600) next to `config.yaml`.

> There are no default credentials. If `auth.json` is lost or the password is
> forgotten, stop the relay, delete `auth.json` (next to `config.yaml`) and
> restart — setup re-opens with a new one-time token. The exact commands
> differ by platform (systemd, foreground, macOS, Windows): see
> [INSTALL.md](INSTALL.md) §4–§7 and [TROUBLESHOOTING.md](TROUBLESHOOTING.md).
> An HTTP 429 "too many attempts" is the login limiter, not a lost credential
> — do not delete `auth.json` for it.

## 4. Use the WebUI

- **Devices** → *Add target*: `id` (lowercase slug), `name`, `host`, `port`,
  `virtual_port` (Mode 1 listener), optional `mode2_id` and `vnc_server_type`.
  Edits persist to `targets.yaml`, never to `config.yaml`.
- **Sessions**: live streams with RX/TX and RTT; disconnect a client.
- **Logs / Metrics**: in-memory log ring, 1 Hz telemetry, 24 h bandwidth chart.
- **Account**: change the admin password (revokes the other sessions).
- Clients connect to the relay's Mode 1 port (`<relay>:5910`) or, for Mode 2,
  the reverse server dials `:5500` with an ID and the viewer connects to
  `:5901` with the same ID.

## 5. Install as a systemd service

The installer copies the binary, `config.yaml` and `targets.yaml`, enables MTU
probing, warns if the memory cgroup is unavailable, and (by default) migrates
the service to the dedicated `uvnc` user with only `CAP_NET_BIND_SERVICE`
(Stage 2). `--keep-root` keeps the hardened root unit (Stage 1 only).

```bash
# Build the matching binary first (armv7 example), then:
sudo bash scripts/install-systemd.sh ./microvnc-relay-linux-armv7
# keep root instead:
sudo bash scripts/install-systemd.sh --keep-root ./microvnc-relay-linux-armv7

sudo systemctl start microvnc-relay
sudo journalctl -u microvnc-relay -f
```

Installed paths: `/usr/local/bin/microvnc-relay`,
`/etc/microvnc-relay/{config.yaml,targets.yaml,auth.json}`,
`/run/microvnc-relay/` (PID file), unit
`/etc/systemd/system/microvnc-relay.service`.

Daily operations:

```bash
sudo systemctl reload microvnc-relay     # SIGHUP: targets, ACL, limits, probe interval
sudo systemctl restart microvnc-relay    # binds, security, features, logging
microvnc-relay -c /etc/microvnc-relay/config.yaml --check-config
microvnc-relay -c /etc/microvnc-relay/config.yaml --reload
```

The shipped unit sets `GOMEMLIMIT=24MiB`, `GOGC=50`, `MemoryHigh=32M`,
`MemoryMax=48M`; verify the memory cgroup is enabled on your image or the two
memory limits are inert.

## 6. CLI flags

| Flag | Meaning |
|---|---|
| `-c`, `--config <path>` | Config file (default: auto-detection, §3). |
| `--pid-file <path>` | PID file for the daemon and `--reload` (default: `/run/microvnc-relay/microvnc-relay.pid`, then fallbacks; `/tmp` only when not root). |
| `--check-config` | Validate the config, print the device count, exit 0/1. |
| `-r`, `--reload` | Send SIGHUP to the running daemon and exit. The result is asynchronous: check the daemon log. |
| `-v`, `--version` | Print version and dev-build flag. |

## 7. Headless pure relay

No WebUI, no HTTP listener, lowest memory:

```yaml
features:
  webui_enabled: false
server:
  vnc_bind: "100.64.0.1"
  targets_file: "targets.yaml"
access_control:
  enabled: true
  allowed_subnets: ["100.64.0.0/10"]
```

Run the same binary; manage targets by editing `targets.yaml` and sending
`--reload` (or `systemctl reload`).

## 8. Where to go next

- [CONFIGURATION.md](CONFIGURATION.md) — every key, default and range.
- [API.md](API.md) / [openapi.yaml](openapi.yaml) — REST + WebSocket reference.
- [UPGRADING.md](UPGRADING.md) — migrating an older config.
- [TROUBLESHOOTING.md](TROUBLESHOOTING.md) — bind, auth, cross-compile and RSS issues.
- `web/README.md` — editing the zero-build frontend and running its tests.
- ADRs in [`docs/adr/`](adr/) — why splice, ring buffers, dual config, etc.
