# Offline VM-Local Windows Desktop Comparison Harness

VM-local Playwright comparison harness for `ptone/scion#12817`, aligned with `windows-comparison.md` and `ii3`'s Windows Server 2022 host preflight. Compares:

1. **TailRemote Direct `v2.4.0`** (`--transport=tailremote`, `<video>` WebRTC H.264)
2. **TightVNC Server `2.8.85` x64** via loopback Python `websockify` + **noVNC `v1.6.0`** (`--transport=novnc`, `<canvas>`)

This harness runs **strictly offline and VM-local** against loopback URLs. It never boots cloud VMs, makes cloud/GCP calls, touches IAM, or writes credentials, tokens, passphrases, cookies, or lock-screen pixels to stdout, disk, or `report.json`.

## VM Runtime Requirements (Windows Server 2022 DC `windows-server-2022-dc-v20261222`)

Provisioned on-host by `ii3` before running the harness:

| Component | Required Version / Role |
|---|---|
| **OS & Machine** | Windows Server 2022 DC (`windows-server-2022-dc-v20261222`), `e2-standard-4` with display device and 60 GB SSD |
| **Node.js** | `>= 20.x` (for running `compare.mjs` and `compare.test.mjs`) |
| **Playwright** | `playwright-core` (or `playwright` / `@playwright/test`) installed in `web/node_modules`, `.tools/node_modules`, `hack/e2e/windows-compare/node_modules`, or `NODE_PATH` |
| **Chromium** | System Chromium or Chrome (`--chromium=<path>` or `CHROMIUM_EXECUTABLE` / `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH`), or Playwright-managed Chromium — run headless and out of the captured desktop |
| **Candidate 1** | **TailRemote Direct `v2.4.0`** bound to loopback (`http://127.0.0.1:7444/t/<token>`) |
| **Candidate 2** | **TightVNC Server `2.8.85` x64** (shared connections enabled, separate controller `PASSWORD` and view-only `VIEWONLYPASSWORD`) + Python 3 + `websockify` + **noVNC `v1.6.0`** bound to loopback (`http://127.0.0.1:6080/vnc.html`) |
| **Target Editor** | Focused Windows **Notepad** on the logged-in console with consistent layout/font and disposable text only |
| **Host Helpers** | VM-local helper commands passed via `--readback-cmd` (`WM_GETTEXT` + `EM_GETSEL` + `GetForegroundWindow` JSON), `--resize-cmd` (`1280x768` ↔ `1920x1080`), and `--lock-cmd` (`LockWorkStation()`) |

## VM-Local Environment Variables (Never Logged or Written to JSON)

Set these in the VM-local shell before running `compare.mjs`:

| Env Var | Purpose |
|---|---|
| `TR_URL` | TailRemote Direct `v2.4.0` loopback URL (`http://127.0.0.1:7444/t/<token>`) |
| `NOVNC_URL` | noVNC `v1.6.0` loopback URL (`http://127.0.0.1:6080/vnc.html`) |
| `VNC_CTRL_PASS` | Disposable TightVNC controller password (full input grant) |
| `VNC_VIEW_PASS` | Disposable TightVNC view-only password (`VIEWONLYPASSWORD` server-enforced grant) |

For `--transport=novnc`, **both** controller and observer connect to the **exact same ordinary input-capable noVNC page** (NO client-side `view_only=1` flag) and authenticate via noVNC's password dialog with `VNC_CTRL_PASS` vs. `VNC_VIEW_PASS` so TightVNC server-side view-only rejection is verified directly. If a client-side `view_only=1` / `view_only=true` query flag is ever passed, `compare.mjs` explicitly classifies the result as `client_toggle_server_enforcement_unproven`.

## CLI Usage

Both `--flag=value` and `--flag value` syntax are supported.

### 1. TailRemote Direct `v2.4.0` (`--transport=tailremote`)

Test TailRemote first (with TightVNC/websockify stopped):

```bash
export TR_URL="http://127.0.0.1:7444/t/<disposable-token>"

node hack/e2e/windows-compare/compare.mjs \
  --transport=tailremote \
  --scenario=all \
  --network=lan \
  --editor-x=320 --editor-y=220 \
  --readback-cmd="powershell -NoProfile -File C:\win-compare\readback.ps1" \
  --resize-cmd="powershell -NoProfile -File C:\win-compare\resize.ps1" \
  --out-dir=/tmp/win-compare-tailremote-lan
```

### 2. TightVNC `2.8.85` + `websockify` + noVNC `v1.6.0` (`--transport=novnc`)

Stop TailRemote before testing TightVNC/noVNC:

```bash
export NOVNC_URL="http://127.0.0.1:6080/vnc.html"
export VNC_CTRL_PASS="<disposable-controller-pass>"
export VNC_VIEW_PASS="<disposable-viewonly-pass>"

node hack/e2e/windows-compare/compare.mjs \
  --transport=novnc \
  --scenario=all \
  --network=lan \
  --editor-x=320 --editor-y=220 \
  --readback-cmd="powershell -NoProfile -File C:\win-compare\readback.ps1" \
  --resize-cmd="powershell -NoProfile -File C:\win-compare\resize.ps1" \
  --out-dir=/tmp/win-compare-novnc-lan

# Constrained network profile (10 Mbps down / 5 Mbps up / 60 ms RTT via CDP)
node hack/e2e/windows-compare/compare.mjs \
  --transport=novnc \
  --scenario=typing \
  --network=constrained \
  --readback-cmd="powershell -NoProfile -File C:\win-compare\readback.ps1" \
  --out-dir=/tmp/win-compare-novnc-constrained
```

### 3. Lock-Screen / Privacy Check (`--scenario=lock-privacy`)

Run **last** (no unlock or credential entry). `lock-privacy` is separated from `--scenario=all` unless `--lock-cmd` is explicitly passed:

```bash
node hack/e2e/windows-compare/compare.mjs \
  --transport=novnc \
  --scenario=lock-privacy \
  --readback-cmd="powershell -NoProfile -File C:\win-compare\readback.ps1" \
  --lock-cmd="rundll32.exe user32.dll,LockWorkStation" \
  --wait-for-lock-ms=3000 \
  --out-dir=/tmp/win-compare-novnc-lock
```

> **Privacy guarantee:** `lock-privacy` captures `lock-before.png`, observes time-to-masking and post-lock input blocking in-memory, and **does not retain lock-screen pixels on disk** (`lockPixelsRetained: false`).

### Host Helper Contracts

- **`--readback-cmd <cmd>`**: Must print a single JSON object to stdout:
  ```json
  {"utc":"2026-12-25T21:10:00Z","pid":1234,"title":"Untitled - Notepad","focused":true,"text":"...","selStart":12,"selEnd":12}
  ```
- **`--resize-cmd <cmd>`**: Invoked during `resize` across `1280x768` → `1920x1080` → `1280x768`. Receives target dimensions via `TARGET_WIDTH` / `TARGET_HEIGHT` environment variables (and optional `{WIDTH}` / `{HEIGHT}` command placeholders).
- **`--lock-cmd <cmd>`**: Triggers `LockWorkStation()` on the Windows host.

### All Options

| Flag | Default | Description |
|---|---|---|
| `--transport` | *(required)* | `tailremote` or `novnc` |
| `--url` | `TR_URL` or `NOVNC_URL` | Optional CLI override for target loopback URL |
| `--observer-url` | same as `--url` | Optional CLI override for observer URL |
| `--scenario` | `all` | `all`, `typing`, `second-viewer`, `resize`, `reconnect`, or `lock-privacy` |
| `--network` | `lan` | `lan` (unthrottled) or `constrained` (CDP `10/5 Mbps, 60 ms RTT` — shapes HTTP only; `websocket: "unverified"`, `webrtc: "not_shaped"`) |
| `--editor-x`, `--editor-y` | surface center | Click offset (px) inside the detected surface to focus Notepad |
| `--roi` | auto (full-res centered on editor) | Full-resolution surface ROI (`x,y,w,h`) for caret-exclusive typing latency proxy |
| `--caret-calibration-ms` | `650` | Idle ROI calibration window (ms) to measure and exclude blinking-caret pixel delta |
| `--canvas-selector` | auto (`canvas, video`) | Custom CSS selector (searched across light DOM and Shadow DOM) |
| `--out-dir` | `/tmp/win-compare-evidence` | Output directory for `report.json` and surface-only PNGs |
| `--chromium` | env / Playwright default | Explicit Chromium binary path |
| `--type-delay-ms` | `40` | Inter-key delay (ms) for isolated character insertions |
| `--text` | `WinCompare-Orchid-0123-abc` | Isolated synthetic string (26 chars, >= 20 insertions) |
| `--burst-text` | `WinBurst-Orchid-0123-XyZ` | Separate mixed-case burst string |
| `--burst-delay-ms` | `30` | Inter-key delay (ms) for the mixed-case burst |
| `--readback-cmd` | *(none)* | Host readback helper returning `{ utc, pid, title, focused, text, selStart, selEnd }` |
| `--resize-cmd` | *(none)* | Host display-resize helper (`1280x768` ↔ `1920x1080`) |
| `--lock-cmd` | *(none)* | Host `LockWorkStation()` helper |
| `--wait-for-lock-ms` | `2000` (with `--lock-cmd`) / `5000` | Observation window (ms) for lock masking vs. stale-frame leak |
| `--first-frame-timeout-ms` | `15000` | Timeout (ms) waiting for first non-blank surface frame |
| `--key-timeout-ms` | `2000` | Per-keystroke timeout (ms) waiting for visible pixel change |

## Outputs & Sanitization

- **`report.json`**: Sanitized structured report recording `firstFrameMs`, `pointerResponse`, per-keystroke isolated timing (`timingMethod: "pixel_roi_change_proxy"`, `samplingIntervalMs`, `medianMs`, `p95Ms`, `maxMs`, `missedCount`, balanced `down/up`), `hostReadbackVerification` (exact host text match; insertions are verified against the caret/selection reported by `--readback-cmd`, so mid-line edits pass and a missing `selStart`/`selEnd` fails closed), `burst30ms` (exact host text + PNG), `second-viewer` (both join orders, `observerIsolation` derived only from observer-caused signals while driver continuity is reported separately, `enforced_read_only` vs. `client_toggle_server_enforcement_unproven` vs. `transport_gap_unrestricted_observer`, driver continuity without refocus, independent observer disconnect), `resize`, `reconnect` (draft + caret preservation; `sessionPreserved` is host-readback only and `null` when readback is missing, with digest/similarity as separate visual telemetry), and `lock-privacy` (`masked_or_cleared` vs. `stale_frame_privacy_leak`, `postLockInputBlocked`, `lockPixelsRetained: false`).
- **Surface-only PNGs**: Captured strictly on the detected `<canvas>` or `<video>` element for independent visual readback of exact editor text (`first-frame.png`, `typing-before.png`, `typing-after.png`, `typing-burst-after.png`, `second-viewer-*.png`, `resize-*.png`, `reconnect-*.png`, `lock-before.png`).
- **Sanitization**: Userinfo, query strings, hash fragments, and `/t/<token>` path segments are stripped/redacted before writing `report.json`. `VNC_CTRL_PASS`, `VNC_VIEW_PASS`, cookies, and raw host helper command strings are never written to stdout or JSON.

## Offline Self-Test (Zero VM Required)

```bash
node --check hack/e2e/windows-compare/compare.mjs
node --check hack/e2e/windows-compare/compare.test.mjs
node hack/e2e/windows-compare/compare.test.mjs
```

## Scope-Gap Matrix: Harness vs. On-Host Evaluation

| Evaluation Dimension (`ptone/scion#12817` / `windows-comparison.md`) | Measured Directly by This Harness | Captured On-Host by `ii3` / `vdi-architect` |
|---|---|---|
| **First readable editor frame (`firstFrameMs`)** | Yes — navigation to first non-blank `<canvas>` / `<video>` frame + PNG | Record cold-start vs. warm-session state and build hashes |
| **Exact editor text (isolated + 30 ms mixed-case burst)** | Yes — surface-only PNGs + exact host `WM_GETTEXT` verification via `--readback-cmd` | Independent human/architect visual readback of `typing-after.png` & `typing-burst-after.png` |
| **Key-to-visible-glyph timing** | **Proxy (`pixel_roi_change_proxy`)** — per-keystroke `rAF` surface pixel digest delta from `keyDownTs` (reports `samplingIntervalMs`, `medianMs`, `p95Ms`, `maxMs`, `missedCount`) | True glyph-level OCR / caret-excluded verification if sub-frame glyph confirmation is required |
| **Pointer click-to-visible-change response** | Yes — single click-to-visible-change proxy (`pointerResponse`) | Multi-step drag/select ergonomics during uncoached human pass |
| **Non-displacing Watch (both join orders) & server-enforced observer** | Yes — separate `BrowserContext`s on same ordinary input-capable noVNC page (`VNC_CTRL_PASS` vs. `VNC_VIEW_PASS`), checks host focus/caret/text unchanged & driver edits without refocus | Verify effective TightVNC server settings; direct viewer displacement cannot alone prove whether a broker-distributed stream could work |
| **Independent disconnect vs. selective revocation** | Yes — voluntary observer disconnect verifies driver continuity (`driverContinuityAfterObserverDisconnect`) | **Scope Gap:** voluntary disconnect does not establish server-side selective revocation; verify host/broker revocation separately |
| **Resize accuracy (`1280x768` ↔ `1920x1080`)** | Yes — invokes `--resize-cmd`, verifies surface adaptation, no clipping, and post-resize edit | Inspect text clarity and scroll smoothness after resize |
| **Reconnect continuity (unsaved draft + caret)** | Yes — closes context, reconnects fresh context, verifies `reconnectMs`, draft + `selStart`/`selEnd` caret (`--readback-cmd`), and exact next edit | Confirm same Windows session ID and unattended idle recovery |
| **Lock-screen / privacy masking** | Yes — triggers `--lock-cmd`, measures `maskLatencyMs`, flags `stale_frame_privacy_leak`, probes post-lock input blocking, retains zero lock pixels | Document asymmetric coverage if only one end-of-run lock is possible; verify unattended startup separately |
| **Constrained network profile** | Partial — Playwright CDP `10/5 Mbps, 60 ms RTT` emits `networkShaping: { http: "cdp", websocket: "unverified", webrtc: "not_shaped" }` (VM-local loopback excludes real WAN/UDP jitter) | Use OS-level network shaping (e.g., Clumsy / WinDivert / `tc`) for true WebSocket and WebRTC UDP shaping |
| **TailRemote single-stream, licensing, maintenance & input routing** | **No (Scope Gap)** | Assess whether a supported TailRemote interface keeps one private host stream, fans out to independent viewers, routes all input through Scion, and price any fork/transcoding vs. VNC |
| **Host CPU & bandwidth telemetry (1 vs. 2 viewers)** | **No (Scope Gap)** | Capture Windows PerfMon CPU, memory, and loopback/NIC traffic with 1 then 2 viewers |
| **Windows 100% vs. 150% DPI scaling readability** | **No (Scope Gap)** | Switch Windows OS display scaling between 100% and 150% and evaluate readability |
| **Software vs. GPU rendering split** | **No (Scope Gap)** | Test software rendering first, then GPU-accelerated rendering, and report results separately |
| **Scroll smoothness & uncoached human editing pass** | **No (Scope Gap)** | Have a person edit code, select text, scroll, and hand control back without coaching |
