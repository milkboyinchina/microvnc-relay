# Support

Support for μVNC Relay (`microvnc-relay`) happens through the repository's issue tracker. The project is an alpha maintained by one person, so please read the expectations below before filing.

> [!IMPORTANT]
> **Do not report security vulnerabilities as public issues.** Use the private disclosure process in [SECURITY.md](../SECURITY.md) instead.

## Where to ask and file

- **Usage questions, bug reports and feature requests:** open an issue in the [repository issue tracker](https://github.com/milkboyinchina/microvnc-relay/issues/new/choose). Blank issues are disabled, so pick the matching template:
  - [Bug report template](../.github/ISSUE_TEMPLATE/bug_report.yml) — a defect in normal (non-security) operation.
  - [Feature request template](../.github/ISSUE_TEMPLATE/feature_request.yml) — a proposed capability or improvement. It asks for the problem, proposed solution, alternatives considered, area, impact on the project contract (static Go binary, zero disk caching, < 35 MB RSS, zero-build frontend, no new runtime dependencies) and any extra context.
- **Security vulnerabilities:** report privately as described in [SECURITY.md](../SECURITY.md), never in a public issue, pull request or discussion.

Before filing, check the [README](../README.md), the [API reference](API.md), [configuration reference](CONFIGURATION.md), [troubleshooting guide](TROUBLESHOOTING.md) and existing issues. For build, test and pull-request guidance see [CONTRIBUTING.md](../CONTRIBUTING.md).

## Identifying your build

Two ways to identify the exact build you are running:

- `microvnc-relay --version` prints the version and whether it is a dev build (for example `μVNC Relay (microvnc-relay) version 0.1.0-alpha (dev_build=false)`). If you built from source, `git rev-parse --short HEAD` gives the commit.
- The public `GET /api/v1/auth/status` endpoint returns the running version in its JSON response, for example `"version": "0.1.0-alpha"`; the version is injected at link time. See the [API reference](API.md) for the response fields.

## What to include in a bug report

The bug report template requires:

1. **Summary** — one or two sentences describing the defect.
2. **Steps to reproduce** — exact commands, clicks or API calls, including the config keys involved.
3. **Expected behavior** and **actual behavior** — include error messages and HTTP status codes.
4. **Version / commit** — the output of `microvnc-relay --version` or `git rev-parse --short HEAD`.
5. **Platform** — Raspberry Pi 1/Zero (`GOARM=6`), Raspberry Pi 2 (`GOARM=7`), other ARMv7, ARM64, Linux x86-64, Windows x86-64 or other.
6. **How you are running it** — systemd service (`install-systemd.sh`), Docker/Compose, built from source, downloaded binary or other.
7. **Relevant logs (redacted)** — for example `journalctl -u microvnc-relay -n 100` or the WebUI log viewer. Remove the setup token, passwords, session values and private addresses.
8. **Relevant configuration (redacted)** — only the config keys involved (connection limits, feature flags, device entry, and so on).
9. The template's checklist: you searched existing issues, removed secrets, and confirmed this is not a security vulnerability.

## What to expect

`microvnc-relay` is pre-1.0 software (currently `v0.1.0-alpha`) maintained by a single person. Issues and pull requests are handled on a best-effort basis; no response time and no SLA are promised. Security fixes are applied to the latest `main` branch and the most recent tagged release, and older alpha builds are not supported — see the supported-versions policy in [SECURITY.md](../SECURITY.md).
