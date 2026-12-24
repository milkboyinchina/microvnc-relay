# Web UI assets (`web/dist`)

The μVNC Relay dashboard is a **zero-build** frontend: hand-written HTML, CSS and
native ES modules, embedded into the Go binary with `go:embed` (`web/embed.go`).
There is no bundler, no transpiler, no `node_modules`, and no npm step.

| File | Role |
|---|---|
| `dist/index.html` | Dashboard shell: header, stats, tables, logs, modals |
| `dist/style.css` | All styling, including responsive breakpoints |
| `dist/app.js` | Controller: DOM wiring, WebSocket, tables, chart, forms |
| `dist/util.js` | Pure helpers (formatting, history aggregation, filter/sort, toasts) |
| `dist/api.js` | The single `fetch` funnel and the global 401 policy |

## Editing workflow

1. Edit the files in `web/dist/` directly.
2. Reload the dashboard in the browser (hard refresh) while the relay runs, or
   rebuild the binary because the assets are embedded:
   `go build ./cmd/microvnc-relay`.
3. No asset generation step: the served files are exactly the files in the tree.

Module graph: `index.html` loads `/app.js` as `type="module"`; `app.js` imports
`./util.js` and `./api.js`. Keep it that way (DEC1/DEC15) - a new dependency or
a build step needs a plan decision first.

## Tests

Pure helpers are covered by Node's built-in test runner (`node:test`, DEC8).
The test files are `.mjs` so no `package.json`/`type: module` is required, and
they import the served modules directly from `../dist/util.js`.

```sh
# From the repository root (Node >= 18, no dependencies to install):
node --test                          # auto-discovers web/test/*.test.mjs
node --test "web/test/*.test.mjs"     # or name the files explicitly

# Syntax-check the modules without running them:
node --input-type=module --check < web/dist/app.js
node --input-type=module --check < web/dist/util.js
node --input-type=module --check < web/dist/api.js
```

> Note: Node 24's test runner treats positional arguments as files/globs, so the
> bare directory form (`node --test web/test/`) fails with `MODULE_NOT_FOUND`.
> Use `node --test` or the quoted glob above.

Go-side static-asset markers (required element IDs, module wiring) stay in
`internal/web/web_test.go`.

## Manual QA matrix (browser-only behavior)

DEC8 keeps `node:test` for pure helpers and a documented manual matrix for
everything that needs a real browser. Run each row before a release; record
pass/fail in the Phase V report.

| # | Area | Steps | Expected |
|---|---|---|---|
| 1 | Header identity | Load the dashboard signed in | Version shows the server's real version (not `v0.1.0-alpha`); Hardware Profile shows `<arch> / <os>` and the Go version as reported by the server (e.g. `go1.26.12`, never `Go go...`); `unknown` only before the first frame |
| 2 | Telemetry badge | Watch the badge, then stop the relay for ~15 s | Starts `Connecting`, becomes `Live · Ns`, turns `Stale` after missed frames, then `Reconnecting in Ns` with backoff; no unbounded reconnect storm |
| 3 | Hidden tab | Switch to another tab while disconnected | Badge reads `Paused (tab hidden)`; returning reconnects immediately |
| 4 | Stats gauges | Generate traffic / connect a WS client | Heap Sys, WebSocket Clients (`n / max`), Mode 2 Pending (`server / viewer`), Admission Rejects (with breakdown) and Splice Directions/fallbacks all update at ~1 Hz |
| 5 | Bind-error banner | Configure two devices on the same Mode 1 virtual port | Red banner lists `device-id: <error>`; `Dismiss` hides it; it stays hidden for the same error and reappears when the error changes or a new one appears; disappears when resolved |
| 6 | Reset Meters | Click `Reset Meters` | Confirmation names meters + 24 h history (and says sessions/logs are kept); after accept, RX/TX totals and the chart reset; the log is unchanged |
| 7 | Clear Logs | Click `Clear Logs` | Confirmation names the in-memory log ring only (meters/history kept); after accept the log viewer empties; the chart is unchanged |
| 8 | 24 h chart | Open the dashboard with history | Single SVG with RX/TX bars, peak label, axis labels; empty state reads "No traffic recorded"; no layout jump at 320 px |
| 9 | Tables | Type in each filter; click headers (and Enter/Space on a focused header) | Rows filter case-insensitively; sort toggles asc/desc; `aria-sort` follows the active column; badge shows `filtered/total` |
| 10 | Logs | Enable Auto-refresh, scroll up, scroll back down | Refreshes every 3 s while pinned to the bottom; `⏸ paused (scrolled)` while scrolled up; resumes at the bottom |
| 11 | Toasts | Trigger several identical and different actions quickly | At most three visible; identical message+type collapses with `(×N)`; oldest disappears first; `aria-live` region announces without stealing focus |
| 12 | Modals | Open Add/Edit, Login, Setup and Account dialogs | `role="dialog"` + `aria-modal`; Tab/Shift+Tab stay trapped; Escape closes dismissible dialogs (not Setup); focus returns to the opener |
| 13 | Device form | Submit invalid ID/host/port, then a valid Mode 2 reverse-only device | Inline field errors, no native bubble; host/port not required when Mode 2-only; submit button shows in-flight state and restores afterwards |
| 14 | Auth-aware UI | Sign out / expire the session (delete cookie and act) | Add/Reset/Clear disabled with a reason, tables show signed-out state, login modal opens once, WS stops reconnecting |
| 15 | Responsive | 320 / 768 / 1440 px widths | No page-level horizontal overflow; form rows stack; header wraps; tables scroll inside their region with the hint; toasts fit the viewport |
| 16 | Accessibility | Keyboard only; enable reduced motion | Skip link works; every control reachable with a visible `:focus-visible` ring; animations reduced under `prefers-reduced-motion` |
| 17 | Password change | Account → change password with a wrong current password, then a valid one | Inline error for wrong password; success toast and other sessions revoked |
| 18 | First-run setup | Fresh `auth.json` absent | Setup modal is non-dismissible, accepts the startup token, rejects short/mismatched passwords inline |
