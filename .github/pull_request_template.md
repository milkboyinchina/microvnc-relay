<!--
  Keep this template. Fill every section; delete the HTML comments.
  A PR without gate evidence and plan anchors is not ready for review.
-->

## Summary

<!-- What changes and why, in 2-4 sentences. -->

## Linked work

- Closes issue: #
- Plan task / finding: <!-- e.g. E2 (F61) from .agents/plans/... (do not paste .agents content in the PR) -->

## Plan anchors

<!-- One path:line per changed concern, e.g. internal/web/api.go:137-182 -->

| File anchor | What it covers |
|---|---|
| `path/to/file.go:12-34` | |

## Type of change

- [ ] Bug fix
- [ ] New feature
- [ ] Refactor (no behavior change)
- [ ] Security hardening
- [ ] Documentation only
- [ ] Build / CI / packaging

## How to verify

<!-- Manual steps, API calls, config used, expected result. -->

## Gate evidence

Paste the exact commands and their results (pass/fail). Never claim a check
passed without output.

```text
$ gofmt -l .
(no output)

$ go vet ./...
PASS

$ go test ./...
PASS

$ go test -race ./...
PASS

$ go test -tags dev ./...
PASS

$ node --test
PASS (N tests)
```

Cross-build matrix (`CGO_ENABLED=0`):

- [ ] `GOOS=linux GOARCH=arm GOARM=6` — pass
- [ ] `GOOS=linux GOARCH=arm GOARM=7` — pass
- [ ] `GOOS=linux GOARCH=arm64` — pass
- [ ] `GOOS=linux GOARCH=amd64` — pass
- [ ] `GOOS=windows GOARCH=amd64` — pass
- [ ] `go build -tags dev ./...` — pass

## Checklist

- [ ] Docs updated: `README.md` / `docs/API.md` / `docs/openapi.yaml` / `config.example.yaml` / `CHANGELOG.md` as applicable.
- [ ] No new runtime dependency (or a decision was made and recorded).
- [ ] No unbounded buffers/maps added; caps are documented.
- [ ] No disk caching added (framebuffer, clipboard, transient state).
- [ ] Linux-only syscalls are isolated in `*_linux.go` with `*_other.go` fallbacks.
- [ ] No secrets, `auth.json`, live `targets.yaml`/`config.yaml`, binaries or `.agents/` artifacts committed.
- [ ] Tests added or updated for the change (including `-race` where concurrency is involved).
