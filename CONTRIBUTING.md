# Contributing to μVNC Relay

Thanks for helping improve `microvnc-relay`. This project is a single static Go
binary with a zero-build vanilla frontend, tuned for very small hardware
(Raspberry Pi 1/2 class). Contributions are expected to keep that shape.

By contributing you agree that your work is licensed under the
[Apache License 2.0](LICENSE), the same as the project.

## 1. Before you start

- Read [`README.md`](README.md) for what the relay does and
  [`SECURITY.md`](SECURITY.md) for the threat model.
- For anything non-trivial, open an issue first (bug report or feature request
  template) so the approach can be agreed before code is written.
- Security problems must **not** be filed publicly: follow
  [`SECURITY.md`](SECURITY.md).

## 2. Prerequisites

| Tool | Version | Needed for |
|---|---|---|
| Go | `go.mod` toolchain (Go 1.26+) | build, tests, cross-builds |
| Node.js | ≥ 18 (24 used in this repo) | `node:test` frontend helper tests, module syntax checks |
| Python | 3.x | `scripts/check-docs.sh` documentation guards |
| Docker / Compose | current | optional Gate 0 data-plane harness |

No `npm install` is required: the frontend has no dependencies.

## 3. Build

```bash
# Build everything (all packages, current platform)
go build ./...

# Build the daemon binary
go build -o microvnc-relay ./cmd/microvnc-relay

# Dev build with the debug bridge (pprof + fault injection)
go build -tags dev -o microvnc-relay-dev ./cmd/microvnc-relay
```

The frontend is embedded with `go:embed` from `web/dist/`; there is no asset
generation step. Edit `web/dist/*` directly and rebuild the binary.

## 4. Test

Run the full local gate before opening a pull request:

```bash
gofmt -l .                       # must print nothing
go vet ./...
go test ./...
go test -race ./...
go test -tags dev ./...
```

Frontend helper tests and syntax checks (Node ≥ 18):

```bash
node --test                         # auto-discovers web/test/*.test.mjs
node --input-type=module --check < web/dist/app.js
node --input-type=module --check < web/dist/util.js
node --input-type=module --check < web/dist/api.js
```

> Node 24's test runner treats positional arguments as files/globs, so
> `node --test web/test/` fails with `MODULE_NOT_FOUND`. Use `node --test` or
> `node --test "web/test/*.test.mjs"`.

Documentation integrity guards (relative links, documented YAML examples,
version drift, image sizes, release asset names, Go source anchors):

```bash
bash scripts/check-docs.sh       # all 6 checks must print PASS
```

This script also runs in CI as the blocking `docs checks` job.

## 5. Cross-build matrix

Every change must compile for every supported target. `CGO_ENABLED=0` is
mandatory (pure-Go static binary):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64        go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64        go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64      go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64       go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64       go build ./...
CGO_ENABLED=0 go build -tags dev ./...
```

Linux-specific syscalls (socket inspection, splice) must stay in
`*_linux.go` files with graceful fallbacks in `*_other.go`.

## 6. Integration harness (optional but recommended for proxy changes)

```bash
bash scripts/gate0-compose.sh               # 4-relay topology + synthetic VNC targets
GATE0_WITH_NETEM=1 bash scripts/gate0-compose.sh   # + 50ms / 1% loss
GATE0_WITH_LOOP=1  bash scripts/gate0-compose.sh   # + A→B→A loop, admission caps contain it
```

The harness image is built with `-tags dev` and is not a production image.

## 7. Code style

- **Go**: `gofmt` clean, `go vet` clean. Stdlib first; the runtime dependency
  set is fixed (`golang.org/x/crypto`, `golang.org/x/sys`, `gopkg.in/yaml.v3`,
  test-only `go.uber.org/goleak`). Do not add a runtime dependency without an
  explicit decision.
- **Files, not packages**: split mixed-concern files within the same package
  (`api_devices.go`, `config_validate.go`, ...) instead of moving packages.
- **JSON errors**: handlers use the shared `writeJSON`/`writeError` envelope
  (`{"error": "..."}`), never `http.Error` for API paths. 405 responses keep the
  `Allow` header.
- **No unbounded memory**: ring buffers are fixed-capacity, per-entry sizes are
  capped, and any new buffer must be bounded and documented.
- **No disk caching**: never write framebuffer data, clipboard payloads or
  transient session state to disk; disk logging stays off by default.
- **Frontend**: zero-build ES modules only (`app.js`, `util.js`, `api.js`).
  No bundler, no framework, no npm dependency. Keep pure helpers in `util.js`
  so `node:test` can cover them.
- **Docs**: user-facing behavior changes update `README.md`,
  `docs/API.md`/`docs/openapi.yaml` (API), `config.example.yaml` (config) and
  `CHANGELOG.md`.

## 8. Commit conventions

Commits follow a Conventional-Commits style prefix with a scope, matching the
existing history:

```
<type>(<scope>): <short imperative summary>
```

Common types: `feat`, `fix`, `refactor`, `security`, `docs`, `test`, `chore`.
Scopes used in this repo: `webui`, `web`, `proxy`, `config`, `logger`,
`telemetry`, `ci`, `docs`, `systemd`, ...

Rules:

- One logical change per commit; keep the message body focused on *why*.
- Reference the plan task or finding ID when the work belongs to a hardening
  plan (e.g. `E2`, `F61`).
- Do **not** push to `main` directly, and never force-push.
- Never commit generated binaries, `auth.json`, `targets.yaml` (live),
  `config.yaml` (live), soak artifacts or `.agents/` content.

## 9. Pull requests

Use the PR template (`.github/pull_request_template.md`). A PR is ready for
review only when it includes:

1. A summary and the linked issue/plan task.
2. **Gate evidence**: the exact commands run (`gofmt`, `go vet`, `go test`,
   `-race`, dev tag, cross-builds, frontend checks) and their results.
3. **Plan anchors**: `path:line` references for each change when it implements
   a plan task.
4. Docs updated where behavior changed.

`CODEOWNERS` requests review from the maintainers; CI (`.github/workflows/ci.yml`)
must be green.

## 10. Agent working artifacts (`.agents/`)

This repository is also worked on by coding agents. Their working artifacts
(plans, reports, handoffs, coms threads, code maps) live under `.agents/`,
which is gitignored:

| Artifact | Directory |
|---|---|
| Plan | `.agents/plans/` |
| Report | `.agents/report/` |
| Handoff | `.agents/handoff/` |
| Inter-agent messages | `.agents/coms/` |

Never create plan/report/handoff files in the repository root or in unrelated
directories, and never commit `.agents/` content (or `AGENTS.md`) in a pull
request. Human-authored docs belong in `docs/` or the root as described above.

## 11. Questions

Open an issue (see [docs/SUPPORT.md](docs/SUPPORT.md)), or read the architecture notes in
[`blueprints/BLUEPRINT.md`](blueprints/BLUEPRINT.md) and the ADRs in
[`docs/adr/`](docs/adr/).
