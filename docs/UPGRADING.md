# Upgrade notes

Applies when moving from a pre-Phase-B `v0.1.0-alpha` build (anything before
the refactor-hardening release) to the current tree. Every change below is
either a validation rule that can reject an old config or an optional key with
a safe default. The on-disk formats (`config.yaml`, `targets.yaml`,
`auth.json`) are unchanged, and no automatic migration rewrites your files,
with one exception: a legacy `security.password_hash` (and `username`) is
migrated once to `auth.json`, after which the hash is scrubbed from
`config.yaml` (§4; `internal/web/auth.go:238-270,295-310`,
`internal/config/config_save.go:67-123`).

**Before upgrading:** back up `/etc/microvnc-relay/` (`config.yaml`,
`targets.yaml`, `auth.json`) and keep the old binary until the new one runs.

---

## 1. Breaking-ish validation changes (check these first)

These are the only changes that can make a previously working config refuse
to start. Run `microvnc-relay -c config.yaml --check-config` before restarting.

### 1.1 Device IDs must be lowercase URL-safe slugs

Old: any string. New: `^[a-z0-9][a-z0-9._-]{0,63}$` (max 64 chars).
Uppercase (`Lab-PC`) and leading punctuation (`_backup`, `-dev`) are rejected.
There is no automatic normalization: rewrite the IDs in `config.yaml` /
`targets.yaml` (or the WebUI) to lowercase slugs first.

### 1.2 Device names are required

Old: optional in config (only the browser form required it). New: every device
needs a non-empty `name` (max 128 runes), enforced on load, SIGHUP reload and
the API. There is no fallback to the ID.

### 1.3 Unknown YAML keys are rejected

Old: typos were silently ignored (a `device:` list yielded zero targets). New:
strict decoding fails with file/line. Fix any typo before upgrading.

### 1.4 Access control fails closed

Old: `access_control.enabled: true` with an empty/invalid `allowed_subnets`
allowed everyone. New: the daemon refuses to start. Add a valid CIDR or disable
the ACL.

### 1.5 Inline `devices:` vs `targets.yaml`

Unchanged precedence, but now enforced strictly and documented: if
`targets.yaml` exists it replaces inline `devices:`; inline devices are the
single-file fallback. The installer still ships both files (see
[TROUBLESHOOTING.md](TROUBLESHOOTING.md)).

### 1.6 Device numeric fields are bounded

Newly rejected values (`internal/config/config_validate.go:190-211,253-258`):

- `mode2_id` below `0` or above `999999` (valid range `0`–`999999`; `0` = no
  Mode 2 pairing, six-digit UltraVNC IDs).
- `virtual_port` below `0` (on every device, including Mode 2 reverse-only).
- `port` below `0` or above `65535` on a Mode 2 reverse-only device.

Accepted values: `port` and `virtual_port` are `0` or `1`–`65535`:

- `virtual_port: 0` = no Mode 1 listener (any device).
- `port: 0` is accepted only for a Mode 2 reverse-only device
  (`mode2_id > 0 && virtual_port == 0`).
- Negative values are rejected everywhere with a `valid range 0-65535` error.

---

## 2. New optional keys (no action required)

All have safe defaults; existing configs stay valid. Full descriptions in
[CONFIGURATION.md](CONFIGURATION.md).

| Key | Default | What it adds |
|---|---|---|
| `security.session_idle_timeout_minutes` | `0` (off) | Sliding idle expiry on top of the absolute session timeout. |
| `security.allow_insecure_bind` | `false` | Explicit opt-out of the refusal when auth is off, the WebUI binds non-loopback, and the ACL is off. |
| `connection_limits.max_devices` | `64` (ceiling 256) | Bounds the registered device count. |
| `connection_limits.mode2_server_wait_timeout_sec` | `30` (`0`/negative → 30; above 300 rejected) | Expires idle pending Mode 2 reverse servers. |

`server.targets_file` is the documented targets path (the top-level key is now
deprecated, §3). `logging.in_memory_buffer_lines` is clamped to 512 (a warning
is printed above that).

## 3. `targets_file` deprecation window

- **Current:** both `server.targets_file` and the top-level `targets_file`
  load. If only the top-level key is set, the relay warns and uses it. If both
  are set, the top-level value is ignored with a warning.
- **Recommended:** move the value under `server:` and delete the top-level
  key:

  ```yaml
  server:
    targets_file: "targets.yaml"
  ```

- **Removal:** the top-level fallback is scheduled for removal in a future
  release (no date committed). After that, a config with only the top-level
  key will fall back to `<config dir>/targets.yaml` instead of the configured
  file.

## 4. Password policy and credentials

- **Policy changed from a 6-character minimum to 10–72 bytes** (bcrypt's hard
  limit), not all whitespace, and different from the username. Applies to
  first-run setup and to the new `POST /api/v1/auth/password` endpoint.
- Existing shorter passwords still log in (the policy is enforced when a
  password is set), but change them from **Account → Change password**.
- A legacy `security.password_hash` (and `username`) in `config.yaml` is
  migrated once to `auth.json`; after that the key is scrubbed from
  `config.yaml` and a warning is logged if the file is group/world-readable.
  Expected modes: `auth.json`, `targets.yaml`, `config.yaml` all `0600`.
- The setup token is printed to stderr/journal only; it is never stored in the
  in-memory log ring.

## 5. Sessions and cookies

- Cookie `SameSite` is now `Strict`; when `secure_cookies: true` the cookie is
  `__Host-uvnc_session` (the old `uvnc_session` name is accepted on reads
  during the transition) and HSTS is sent.
- Upgrading invalidates existing sessions in practice (new attributes/name):
  expect to log in once more.
- `session_timeout_minutes` still defaults to 1440.

## 6. systemd and memory limits

- The unit now sets `GOMEMLIMIT=24MiB` (was `48MiB`), `GOGC=50`,
  `MemoryHigh=32M`, `MemoryMax=48M` (was `128M`), `MemorySwapMax=0`,
  `LimitCORE=0`, `TasksMax=256` and Stage 1 sandboxing
  (`ProtectSystem=strict`, `ProtectKernel*`, `RestrictSUIDSGID`, …).
- Re-running `scripts/install-systemd.sh` (as root) also performs the Stage 2
  migration: creates the `uvnc` system user, chowns `/etc/microvnc-relay` and
  `/run/microvnc-relay`, and installs the `10-uvnc-stage2.conf` drop-in
  (`User=uvnc`, `CAP_NET_BIND_SERVICE`). Pass `--keep-root` to stay on the
  root unit.
- Because `/etc` is read-only for the service, `auth.json` and `targets.yaml`
  must stay writable via `ReadWritePaths=/etc/microvnc-relay`.
- Verify the memory cgroup is enabled; otherwise the two memory limits are
  inert (the installer warns).

## 7. Recommended upgrade procedure

```bash
# 0. Stop nothing yet; back up first
sudo cp -a /etc/microvnc-relay /etc/microvnc-relay.bak

# 1. Build/install the new binary and unit
sudo bash scripts/install-systemd.sh ./microvnc-relay-linux-armv7

# 2. Fix config before restarting (slug IDs, names, unknown keys, ACL)
microvnc-relay -c /etc/microvnc-relay/config.yaml --check-config

# 3. Restart and watch the journal
sudo systemctl restart microvnc-relay
sudo journalctl -u microvnc-relay -f
```

Then verify:

- [ ] WebUI loads and you can log in (password change works).
- [ ] Devices/sessions appear in the WebUI (targets file was read).
- [ ] If ACL was enabled, your IP is in `allowed_subnets` (otherwise 403).
- [ ] `systemctl show microvnc-relay -p MemoryHigh -p MemoryMax` shows 32M/48M
      and the memory cgroup is available.
- [ ] Mode 1 and Mode 2 connections still work end to end.
- [ ] `sudo microvnc-relay -c /etc/microvnc-relay/config.yaml --reload`
      reports a sent signal and the log shows the reload result.

## 8. Rollback

The file formats did not change, so the old binary still reads the same
`config.yaml`/`targets.yaml`/`auth.json` (new optional keys are ignored by
older non-strict decoders). To roll back:

```bash
sudo systemctl stop microvnc-relay
sudo cp -a /etc/microvnc-relay.bak/. /etc/microvnc-relay/
sudo rm -f /etc/systemd/system/microvnc-relay.service.d/10-uvnc-stage2.conf
sudo install -m 0755 /path/to/old/microvnc-relay /usr/local/bin/microvnc-relay
sudo systemctl daemon-reload && sudo systemctl start microvnc-relay
```

Caveat: if the new binary already scrubbed a legacy `security.password_hash`
from `config.yaml`, the backup copy is what restores it; `auth.json` remains
the authoritative credential either way.
