# WebUI Screenshots

These are real, unedited headless-Chrome captures of the μVNC Relay WebUI
served by a throwaway loopback-only relay. Every target, host, IP address and
device name in the screenshots is **fake example data** (RFC 1918 addresses
such as `192.168.1.50`, device IDs such as `workbench-pi`, `nas-ssh`,
`lab-desktop`). The relay was bound to `127.0.0.1:18080` with Mode 1/Mode 2
disabled except for a temporary loopback echo target used to generate the
real 24 h bandwidth history shown in `dashboard.png`; that temporary target
was removed before the screenshots were taken. No mockups, compositing or
image editing were used.

All images are 1440×900 PNGs (viewport `1440x900`, device scale factor 1).

| File | Shows |
|---|---|
| `setup.png` | First-run "Initial Admin Setup" modal. The One-Time Setup Token field is empty and shows only its placeholder text. |
| `login.png` | "Authentication Required" login modal with empty Username and Password fields. |
| `dashboard.png` | Signed-in dashboard: Live telemetry badge (`● Live`), traffic/sub-system stats, a non-empty 24 h bandwidth chart (`Peak 10 MB / 6 min`) and the top of the Registered VNC Targets table. |
| `device-form.png` | "Add VNC Target" modal with the Device ID slug help, Mode 1 Virtual Port help, Mode 2 UltraVNC ID help, mode hint and the `vnc_server_type` informational note. |
| `device-table.png` | "Registered VNC Targets" table with all three example rows: status, Device ID & Name, Mode, Target Host : Port, Virtual Port / Mode 2 ID, Hop 2 Target RTT and actions; plus the empty Active VNC Client Sessions table. |

## Security notes

The screenshots contain no live setup token, no session cookie, no real
hostname or public IP, and no real username. The `admin` text visible in
`setup.png` is the application's built-in default value for the setup form;
the actual throwaway account used for capture was never rendered by the UI.

The relay runtime directory (`config.yaml`, `targets.yaml`, `auth.json`,
`relay.log` which contains the one-time setup token) lives outside the
repository and is never committed.

## How these were produced

Capture tool: Google Chrome `/usr/bin/google-chrome` driven by
`playwright-core` (headless, `--no-sandbox --disable-gpu`), viewport
`1440x900`.

Runtime setup (outside the repo):

```bash
# Build the relay
CGO_ENABLED=0 go build -o /tmp/opencode/bin/microvnc-relay ./cmd/microvnc-relay

# Throwaway runtime directory
mkdir -p /tmp/opencode/shots /tmp/opencode/out /tmp/opencode/pw
cd /tmp/opencode/shots
```

`/tmp/opencode/shots/config.yaml`:

```yaml
server:
  web_bind: "127.0.0.1:18080"
  vnc_bind: "127.0.0.1"
  targets_file: "targets.yaml"
security:
  auth_enabled: true
access_control:
  enabled: true
  allowed_subnets: ["127.0.0.1/32"]
logging:
  disk_logging: false
features:
  mode1_enabled: true   # used only to generate real 24 h chart traffic; set false otherwise
  mode2_enabled: false
```

`/tmp/opencode/shots/targets.yaml` (root key is `targets:`):

```yaml
targets:
  - id: "workbench-pi"
    name: "Workbench Pi"
    host: "192.168.1.50"
    port: 5900
    virtual_port: 5910
    mode2_id: 1234
    vnc_server_type: "x11vnc"
    enabled: true
  - id: "nas-ssh"
    name: "NAS Remote Console"
    host: "192.168.1.61"
    port: 5900
    virtual_port: 0
    mode2_id: 2234
    vnc_server_type: "tightvnc"
    enabled: true
  - id: "lab-desktop"
    name: "Lab Desktop"
    host: "192.168.1.52"
    port: 5900
    virtual_port: 5912
    mode2_id: 0
    vnc_server_type: "realvnc"
    enabled: true
```

Start the relay and read the one-time token from its stderr log:

```bash
nohup /tmp/opencode/bin/microvnc-relay -c config.yaml > relay.log 2>&1 &
# Setup token (never put this in a screenshot):
grep "One-time setup token" relay.log
```

Capture sequence:

1. **setup.png** — open `http://127.0.0.1:18080/` in a fresh browser context,
   wait for `#setup-modal` to be visible, do not type anything, and take the
   screenshot while `#setup-token` is empty (placeholder visible).
2. **login.png** — complete first-run setup once (via
   `POST /api/v1/auth/setup` with the token from `relay.log`), then open the
   page in a fresh browser context, wait for `#login-modal`, and take the
   screenshot with empty username/password fields.
3. **dashboard.png** — sign in through the login modal (one correct attempt;
   failed attempts trigger the login limiter), wait for
   `#ws-status-badge` to contain `Live`, wait for rows in `#devices-tbody`
   and for `#history-svg` to be unhidden, then screenshot. To populate the
   chart, a temporary Mode 1 target on `127.0.0.1:15900` with a local TCP echo
   server was created via `POST /api/v1/devices`, ~5 MiB was echoed through
   its virtual port, the upload flushed to the 1-minute history bucket
   (~60 s), and the temporary target was deleted via
   `DELETE /api/v1/devices/traffic-gen` before capture.
4. **device-form.png** — from the signed-in page click `#btn-add-device`,
   wait for `#device-modal` to be visible, screenshot the untouched modal.
5. **device-table.png** — close the modal, clear the in-memory event log via
   `POST /api/v1/system/reset-counters?scope=logs`, reload and sign in, scroll
   the "Registered VNC Targets" card into view below the sticky header, and
   screenshot.

Example Playwright core script skeleton (run with `NODE_PATH` pointing at a
`playwright-core` installation; never install dependencies into the repo):

```js
const { chromium } = require('playwright-core');
const browser = await chromium.launch({
  executablePath: '/usr/bin/google-chrome',
  headless: true,
  args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'],
});
const context = await browser.newContext({
  viewport: { width: 1440, height: 900 },
  deviceScaleFactor: 1,
});
const page = await context.newPage();
await page.goto('http://127.0.0.1:18080/', { waitUntil: 'networkidle' });
// ... wait for the modal/state, then:
await page.screenshot({ path: 'docs/images/<name>.png', type: 'png' });
await browser.close();
```

## Regenerate when the UI changes

1. Rebuild the relay and recreate the throwaway loopback config above (keep
   `auth.json`, `config.yaml`, `targets.yaml` and `relay.log` in
   `/tmp/opencode/shots/`, never in the repo).
2. Follow the capture sequence, keeping the viewport at `1440x900` and each
   file under 250 KB.
3. Open every new PNG and verify it visually: correct modal/table, no setup
   token or cookie, no real host/user data, nothing clipped or blank.
4. Commit only `docs/images/*.png` and this README.
