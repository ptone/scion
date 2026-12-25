# Offline VM-Local Windows Desktop Comparison Harness

Playwright comparison harness for evaluating **TailRemote** (`--transport=tailremote`) vs. **loopback Windows VNC via noVNC** (`--transport=novnc`) on a disposable Windows VM using a matched synthetic editor workload (per `ptone/scion#12817`).

This harness runs **strictly offline and VM-local** against loopback URLs (`http://127.0.0.1:<port>/...`). It never boots cloud VMs, makes cloud/GCP calls, touches IAM, or writes credentials, tokens, passphrases, or cookies to stdout or JSON reports.

## Prerequisites

- **Node.js** `>= 20`
- **Playwright** (`playwright-core`, `playwright`, or `@playwright/test`) installed in any of:
  - `web/node_modules` (standard after `npm ci` in `web/`)
  - `NODE_PATH` or `PLAYWRIGHT_MODULE_PATH`
  - `.tools/node_modules` or `hack/e2e/windows-compare/node_modules`
- **Chromium** (system Chromium via `--chromium=/path/to/chromium` or `CHROMIUM_EXECUTABLE` / `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH`, or Playwright-managed Chromium)

## CLI Usage

Both `--flag=value` and `--flag value` syntax are supported.

### 1. Loopback Windows VNC / noVNC (`--transport=novnc`)

```bash
# LAN (unthrottled) baseline — runs typing, second-viewer, resize, reconnect
node hack/e2e/windows-compare/compare.mjs \
  --transport=novnc \
  --url="http://127.0.0.1:6080/vnc.html" \
  --observer-url="http://127.0.0.1:6080/vnc.html?view_only=true" \
  --scenario=all \
  --network=lan \
  --editor-x=320 --editor-y=220 \
  --out-dir=/tmp/win-compare-novnc-lan

# Constrained network profile (10 Mbps down / 5 Mbps up / 60 ms RTT via CDP)
node hack/e2e/windows-compare/compare.mjs \
  --transport=novnc \
  --url="http://127.0.0.1:6080/vnc.html" \
  --observer-url="http://127.0.0.1:6080/vnc.html?view_only=true" \
  --scenario=typing \
  --network=constrained \
  --type-delay-ms=40 \
  --out-dir=/tmp/win-compare-novnc-constrained
```

### 2. TailRemote Standard Browser Viewer (`--transport=tailremote`)

The harness auto-detects visible `<canvas>` or `<video>` surfaces across Shadow DOM by default (override with `--canvas-selector` if needed).

```bash
# LAN baseline
node hack/e2e/windows-compare/compare.mjs \
  --transport=tailremote \
  --url="http://127.0.0.1:8080/" \
  --scenario=all \
  --network=lan \
  --editor-x=320 --editor-y=220 \
  --out-dir=/tmp/win-compare-tailremote-lan

# Constrained network profile
node hack/e2e/windows-compare/compare.mjs \
  --transport=tailremote \
  --url="http://127.0.0.1:8080/" \
  --scenario=typing \
  --network=constrained \
  --out-dir=/tmp/win-compare-tailremote-constrained
```

### 3. Lock-Screen / Privacy Check (`--scenario=lock-privacy`)

`lock-privacy` is separated from `--scenario=all` by default so automated runs never hang waiting on a host lock. Run it explicitly with either a host-side lock command (`--lock-cmd`) or an interactive wait window (`--wait-for-lock-ms`):

```bash
# Automated host-side Windows lock trigger
node hack/e2e/windows-compare/compare.mjs \
  --transport=tailremote \
  --url="http://127.0.0.1:8080/" \
  --scenario=lock-privacy \
  --lock-cmd="rundll32.exe user32.dll,LockWorkStation" \
  --wait-for-lock-ms=3000 \
  --out-dir=/tmp/win-compare-tailremote-lock

# Interactive operator lock window (lock Windows within 8 seconds)
node hack/e2e/windows-compare/compare.mjs \
  --transport=novnc \
  --url="http://127.0.0.1:6080/vnc.html" \
  --scenario=lock-privacy \
  --wait-for-lock-ms=8000 \
  --out-dir=/tmp/win-compare-novnc-lock
```

### All Options

| Flag | Default | Description |
|---|---|---|
| `--transport` | *(required)* | `tailremote` or `novnc` |
| `--url` | *(required)* | Loopback viewer URL (`http://127.0.0.1:<port>/...`) |
| `--observer-url` | same as `--url` | Optional view-only URL/path for the observer context |
| `--scenario` | `all` | `all`, `typing`, `second-viewer`, `resize`, `reconnect`, or `lock-privacy` |
| `--network` | `lan` | `lan` (unthrottled) or `constrained` (10 Mbps down / 5 Mbps up / 60 ms RTT) |
| `--editor-x`, `--editor-y` | surface center | Click offset (px) inside the detected surface to focus the editor |
| `--canvas-selector` | auto (`canvas, video`) | Custom CSS selector (searched across light DOM and Shadow DOM) |
| `--out-dir` | `/tmp/win-compare-evidence` | Directory for `report.json` and surface-only PNG captures |
| `--chromium` | env / Playwright default | Explicit system Chromium binary path |
| `--type-delay-ms` | `40` | Target interval (ms) between synthetic keystrokes |
| `--text` | `WinCompare-Orchid-0123-abc` | Matched disposable synthetic string to type |
| `--lock-cmd` | *(none)* | Optional local command to trigger Windows session lock |
| `--wait-for-lock-ms` | `2000` (with `--lock-cmd`) / `5000` | Observation window (ms) for lock masking vs. stale-frame detection |
| `--first-frame-timeout-ms` | `15000` | Timeout (ms) waiting for first non-blank surface frame |
| `--key-timeout-ms` | `2000` | Per-keystroke timeout (ms) waiting for visible pixel change |

## Outputs & Sanitization

- **`report.json`**: Structured JSON containing sanitized config, timing statistics (`firstFrameMs`, `pointerResponse`, per-keystroke `keyDownTs`/`keyUpTs`/`holdMs`/`visibleChangeTs`/`keyToVisibleEditMs` with `medianMs`/`p95Ms`/`maxMs`, `reconnectMs`, `maskLatencyMs`), balanced `down/up` counts, observer isolation classification (`enforced_read_only` vs. `transport_gap_unrestricted_observer`), and lock-privacy classification (`masked_or_cleared` vs. `stale_frame_privacy_leak`).
- **Surface-only PNGs**: Captured strictly on the detected `<canvas>` or `<video>` element (`first-frame.png`, `typing-before.png`, `typing-after.png`, `second-viewer-*.png`, `resize-*.png`, `reconnect-*.png`, `lock-before.png`, `lock-after.png`) for independent visual readback of exact text and privacy masking.
- **Sanitization**: Userinfo, query strings, and URL fragments are stripped before writing `report.json`. Cookies, VNC passphrases, and raw `--lock-cmd` strings are never written to stdout or JSON.

## Offline Self-Test (Zero VM Required)

Run the built-in self-test suite against a local loopback mock server simulating both noVNC (`<canvas>`) and TailRemote (`<video>` inside Shadow DOM):

```bash
node --check hack/e2e/windows-compare/compare.mjs
node --check hack/e2e/windows-compare/compare.test.mjs
node hack/e2e/windows-compare/compare.test.mjs
```

## Scope-Gap Matrix: Harness vs. On-Host Evaluation

| Evaluation Dimension (`ptone/scion#12817`) | Measured Directly by This Harness | Captured On-Host by `ii3` / `vdi-architect` |
|---|---|---|
| **First usable frame (`firstFrameMs`)** | Yes — navigation to first non-blank `<canvas>` / `<video>` frame + PNG | Confirm cold-start vs. warm-session host readiness |
| **Key-to-visible-edit latency (median, p95, max)** | Yes — per-keystroke `rAF` pixel digest delta from `keyDownTs` + balanced `down/up` counts | Cross-check against host-side input injection logs if anomalies occur |
| **Pointer click-to-visible-change response** | Yes — single click-to-visible-change sample (`pointerResponse`) | Multi-step drag/select smoothness during uncoached human pass |
| **Exact text & dropped/repeated/stuck keys** | Yes — surface-only before/after PNGs + `missedCount` + `balancedDownUp` | Independent human/architect visual readback of `typing-after.png` |
| **Second-viewer non-displacing Watch (both orders)** | Yes — `driver-then-observer` & `observer-then-driver` in separate `BrowserContext`s | Confirm broker/host session state and viewer count |
| **Observer restrictions (click, type, clipboard)** | Yes — classifies `enforced_read_only` vs. `transport_gap_unrestricted_observer` | Verify file-transfer blocking and independent viewer revocation on host |
| **Resize accuracy (`1280x720` → `1440x900` → `1024x640`)** | Yes — checks clipping, usability, dimension adaptation, and post-resize edit | Inspect font/UI crispness across DPI steps |
| **Reconnect continuity (`reconnectMs` + draft survival)** | Yes — closes context, opens fresh context, compares visual similarity & post-reconnect edit | Confirm same Windows session ID and unattended idle recovery |
| **Lock-screen / privacy masking** | Yes — before/after PNGs + classifies `masked_or_cleared` vs. `stale_frame_privacy_leak` | Verify unattended startup, locked-session capture behavior, and explicit recovery |
| **Constrained network profile** | Yes — Playwright CDP `10 Mbps down / 5 Mbps up / 60 ms RTT` | Optional OS-level traffic shaping (`tc`/Clumsy) for non-HTTP/WebRTC UDP transports |
| **TailRemote single-stream, licensing, maintenance & input routing** | **No (Scope Gap)** — browser client cannot inspect host architecture or licenses | Assess whether a supported TailRemote interface keeps one private host stream, fans out to independent viewers, routes all input through Scion, and price any fork/transcoding vs. VNC |
| **Host CPU & bandwidth telemetry (1 vs. 2 viewers)** | **No (Scope Gap)** — browser has no host process/NIC counters | Capture Windows PerfMon / Task Manager CPU, memory, and NIC Mbps with 1 then 2 viewers |
| **Windows 100% vs. 150% DPI scaling readability** | **No (Scope Gap)** — harness controls browser viewport, not Windows OS DPI | Switch Windows display scaling between 100% and 150% and evaluate text readability |
| **Software vs. GPU rendering split** | **No (Scope Gap)** — depends on VM/host display driver configuration | Run software rendering first, then GPU-accelerated rendering, and report results separately |
| **Scroll smoothness & uncoached human editing pass** | **No (Scope Gap)** — synthetic typing does not replace human ergonomics | Have a person edit code, select text, scroll, and hand control back without coaching |
