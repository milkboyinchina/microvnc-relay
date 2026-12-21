# Security Policy

Thank you for helping keep μVNC Relay (`microvnc-relay`) and its users safe.

This document defines the project's **threat model**, the **vulnerability
disclosure process**, and the **supply-chain** controls that are in place or
planned. For the full technical architecture, phased roadmap, and the audit
history that shaped these controls, see
[`blueprints/BLUEPRINT.md`](blueprints/BLUEPRINT.md).

---

## Supported versions

`microvnc-relay` is pre-1.0 software (currently `v0.1.0-alpha`). Security
fixes are applied to the latest `main` branch and the most recent tagged
release. Older alpha builds are **not** supported — upgrade to the latest
build before reporting or triaging an issue.

| Component | Status |
|---|---|
| Latest `main` | ✅ Supported |
| Latest tagged release | ✅ Supported |
| Older alpha / pre-release builds | ❌ Best-effort only |

---

## Threat model

`microvnc-relay` is a lightweight VNC proxy/gateway that runs on low-resource
hardware (Raspberry Pi class) and is **designed to sit on an encrypted mesh
overlay** (NetBird, WireGuard, Tailscale). It is **not** designed to be exposed
directly to the public internet. The README's security disclaimer is normative:
never expose raw VNC ports or the WebUI to the WAN without an encrypted overlay
or a reverse-proxy TLS termination.

### Trust boundaries

The project recognises three primary trust boundaries. A vulnerability is
assessed relative to the boundary it crosses.

1. **Mesh / network boundary (primary).**
   The encrypted mesh overlay is the primary trust boundary. Subnet ACLs
   (`access_control.allowed_subnets`) are a **secondary, defense-in-depth**
   restriction, *never* the primary trust boundary: any compromised mesh peer
   originates from the overlay range (e.g. `100.64.0.0/10` for NetBird), so an
   ACL alone cannot stop a compromised peer. See
   [`blueprints/BLUEPRINT.md`](blueprints/BLUEPRINT.md) (§ Phase 2a,
   "Authenticated Chain Trust").

2. **Admin session boundary (WebUI / REST API / WebSocket hub).**
   The management plane is protected by session authentication (bcrypt password
   hash in `auth.json`, session cookies, configurable timeout, login rate
   limiting). The trust boundary is the **authenticated admin session**. The
   daemon refuses to start with the fully insecure combination
   (`auth_enabled: false` + non-loopback `server.web_bind` + access control
   disabled) unless `security.allow_insecure_bind: true` is set explicitly
   (plan finding F15/F28, decision DEC3).

3. **Upstream target boundary.**
   The relay forwards VNC traffic to internal target hosts declared in
   `targets.yaml`. Those targets live on the internal network and are reached
   over the relay's Mode 1 / Mode 2 listeners. VNC itself provides weak or no
   encryption/authentication on many servers, so the relay relies on the mesh +
   ACL to protect the path and treats target reachability as a controlled
   capability (see the SSRF/inspect boundary notes in the blueprint).

### Assets

- **VNC session data** — screen rectangles and input events. Cleartext between
  the viewer and the target unless the target VNC server itself provides
  encryption; the mesh overlay is expected to protect the wire.
- **Admin credentials** — the bcrypt password hash in `auth.json` (owner-only,
  `0600`) and the one-time first-run setup token (printed to the journal, never
  to the in-memory log ring).
- **Topology / configuration** — `config.yaml` and `targets.yaml` describe the
  internal network layout and are treated as sensitive (owner-only, `0600`).
- **Availability** — the relay must stay within its < 35 MB RSS budget and must
  not leak sockets/goroutines; resource exhaustion is a security concern.

### Out of scope

The following are **out of scope** for this project's threat model:

- Physical access to the device or SD card.
- Compromise of the mesh overlay itself (NetBird / WireGuard / Tailscale) — the
  overlay is assumed trusted and encrypted.
- Vulnerabilities in the VNC protocol or in third-party VNC servers/targets.
- Public-WAN exposure of VNC ports or the WebUI (explicitly unsupported; see the
  README disclaimer).
- Social engineering against operators.

---

## Reporting a vulnerability

**Please do not open a public GitHub issue for a security vulnerability.**

1. **Primary channel — GitHub private vulnerability reporting.**
   Open the repository's **Security** tab and use **"Report a vulnerability"**
   (GitHub Security Advisories). This keeps the report private until a fix is
   available. If the button is not visible, private reporting has not yet been
   enabled by the maintainer — use the fallback below.

2. **Fallback — contact the maintainer.**
   Reach the repository owner (`milkboyinchina`) through their GitHub profile
   and request a private channel. Do **not** post exploit details, payloads,
   or affected configuration in a public issue, pull request, or discussion.

When reporting, please include (where applicable):

- A description of the vulnerability and its impact.
- The affected component and version/commit.
- Minimal, reproducible steps or a proof of concept.
- Any suggested mitigation.

### What to expect

- **Acknowledgement** as soon as practical after the report is received.
- **Triage**: the report is assessed against the threat model above and
  assigned a severity.
- **Fix & disclosure**: a fix is prepared on a private branch; once a released
  version contains the fix, a public security advisory (GitHub Security
  Advisory or release note) is published with credit to the reporter unless
  anonymity is requested.
- **Coordinated timing**: we aim to coordinate the public disclosure date with
  the reporter so users have time to upgrade.

---

## Supply-chain security

Controls currently in place (plan findings F24/F25):

- **Pinned CI actions.** All GitHub Actions in `.github/workflows/ci.yml` are
  pinned to full commit SHAs (with the upstream version in a trailing comment),
  so a moved tag cannot silently change the build.
- **Pinned security tooling.** `govulncheck` (and the other lint/scan tools)
  are installed at fixed module versions; `govulncheck` runs on every push/PR.
- **Dependency automation.** `.github/dependabot.yml` tracks the `gomod` and
  `github-actions` ecosystems on a weekly schedule.
- **Static analysis.** `go vet`, `staticcheck`, `gosec`, and `actionlint` run
  in CI (lint gates start non-blocking and are flipped to required once the
  backlog is triaged — see the plan).

### Planned for Phase 4 (not yet implemented)

- **SBOM generation.** Produce a Software Bill of Materials (e.g. CycloneDX or
  SPDX) for each release so consumers can inventory dependencies.
- **Release signing.** Sign release artifacts (e.g. cosign/sigstore or GPG
  signatures plus checksums) so users can verify provenance and integrity of
  downloaded binaries.

These are tracked as Phase 4 packaging items in
[`blueprints/BLUEPRINT.md`](blueprints/BLUEPRINT.md) and the hardening plan;
they are **planned**, not shipped, and should not be relied on yet.

---

## Security-relevant configuration defaults

Operators should be aware of the following defaults and hardening knobs
(described fully in [`config.example.yaml`](config.example.yaml)):

- `security.auth_enabled: true` — WebUI authentication on by default.
- `security.secure_cookies: false` — set to `true` when serving over HTTPS.
- `security.allow_insecure_bind: false` — the explicit opt-out for the startup
  refusal; leave `false` except on a trusted network.
- `access_control.enabled` / `allowed_subnets` — secondary network restriction.
- `logging.disk_logging: false` — no disk writes by default (flash-wear
  protection); enabling it writes to an operator-chosen `log_file`.
- File modes: `auth.json` `0600`, `targets.yaml` `0600`, `config.yaml` `0600`.
  The daemon warns about group/world-readable config files and best-effort
  tightens group/world-readable target files (never through a symlink).
- systemd: the service is hardened (`ProtectSystem=strict`, `NoNewPrivileges`,
  `SystemCallArchitectures=native`, memory caps) and can run as the dedicated
  `uvnc` user with only `CAP_NET_BIND_SERVICE` (plan B7 / DEC9). A syscall
  allow-list (`SystemCallFilter`) is deliberately not enabled yet: it needs an
  on-hardware soak first because the relay uses `splice(2)` and `TCP_INFO`.

---

*This policy describes intended security posture. It is not a guarantee. See
the README's Limitation of Liability for the full disclaimer.*
