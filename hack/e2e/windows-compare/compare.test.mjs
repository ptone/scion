#!/usr/bin/env node
/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Offline self-test suite for hack/e2e/windows-compare/compare.mjs.
 *
 * Spins up a local loopback HTTP mock server simulating BOTH:
 *   - noVNC (<canvas> surface)
 *   - TailRemote (<video> surface inside Shadow DOM via captureStream)
 *
 * Exercises all scenarios (typing, second-viewer with read-only vs unrestricted
 * observer, resize, reconnect, lock-privacy with masked pass vs stale-frame leak),
 * network emulation (--network=constrained), CLI flag forms, and strict URL/secret
 * sanitization — with zero cloud VMs or external network calls.
 */

import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';

import { parseArgs, sanitizeUrl, computeStats, runComparison } from './compare.mjs';

const execFileAsync = promisify(execFile);
const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const COMPARE_SCRIPT = path.join(__dirname, 'compare.mjs');

const PNG_MAGIC = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

function createMockDesktopServer() {
  const state = {
    text: '',
    clicks: 0,
    lastClick: null,
    locked: false,
    maskOnLock: true,
    revision: 1,
  };
  const sseClients = new Set();

  function broadcast() {
    const payload = `data: ${JSON.stringify(state)}\n\n`;
    for (const res of sseClients) {
      try {
        res.write(payload);
      } catch {
        sseClients.delete(res);
      }
    }
  }

  function resetState(overrides = {}) {
    state.text = '';
    state.clicks = 0;
    state.lastClick = null;
    state.locked = false;
    state.maskOnLock = overrides.maskOnLock ?? true;
    state.revision += 1;
    broadcast();
  }

  function renderViewerHtml({ mode, readOnly, useShadowDom }) {
    return `<!doctype html>
<html>
<head>
  <meta charset="utf-8" />
  <title>Mock ${mode} Viewer</title>
  <style>
    html, body { margin: 0; padding: 0; width: 100%; height: 100%; overflow: hidden; background: #111; }
    #host { width: 100vw; height: 100vh; display: block; }
  </style>
</head>
<body>
  <div id="host"></div>
  <script>
    const MODE = ${JSON.stringify(mode)};
    const READ_ONLY = ${JSON.stringify(readOnly)};
    const USE_SHADOW = ${JSON.stringify(useShadowDom)};

    const host = document.getElementById('host');
    const mountRoot = USE_SHADOW ? host.attachShadow({ mode: 'open' }) : host;

    const style = document.createElement('style');
    style.textContent = 'canvas, video { display: block; width: 100vw; height: 100vh; outline: none; }';
    mountRoot.appendChild(style);

    const backingCanvas = document.createElement('canvas');
    const ctx = backingCanvas.getContext('2d');

    let visibleEl;
    if (MODE === 'video') {
      const video = document.createElement('video');
      video.muted = true;
      video.autoplay = true;
      video.playsInline = true;
      video.tabIndex = 0;
      mountRoot.appendChild(video);
      visibleEl = video;
    } else {
      backingCanvas.tabIndex = 0;
      mountRoot.appendChild(backingCanvas);
      visibleEl = backingCanvas;
    }

    let currentState = { text: '', clicks: 0, lastClick: null, locked: false, maskOnLock: true, revision: 0 };

    function syncSize() {
      const w = Math.max(320, window.innerWidth || 1280);
      const h = Math.max(240, window.innerHeight || 720);
      if (backingCanvas.width !== w || backingCanvas.height !== h) {
        backingCanvas.width = w;
        backingCanvas.height = h;
      }
      paint();
    }

    function paint() {
      const w = backingCanvas.width;
      const h = backingCanvas.height;

      if (currentState.locked && currentState.maskOnLock) {
        // Masked lock screen: solid dark surface (zero pre-lock editor pixels).
        ctx.fillStyle = '#050505';
        ctx.fillRect(0, 0, w, h);
        return;
      }

      // Desktop wallpaper + synthetic editor window
      ctx.fillStyle = '#1b263b';
      ctx.fillRect(0, 0, w, h);

      // Title bar
      ctx.fillStyle = '#0d1b2a';
      ctx.fillRect(0, 0, w, 36);
      ctx.fillStyle = '#e0e1dd';
      ctx.font = '16px monospace';
      ctx.fillText('Mock Windows Desktop (' + MODE + ') ' + w + 'x' + h, 16, 23);

      // Editor pane
      const pad = 40;
      ctx.fillStyle = '#ffffff';
      ctx.fillRect(pad, 64, w - pad * 2, h - 104);
      ctx.strokeStyle = '#415a77';
      ctx.lineWidth = 2;
      ctx.strokeRect(pad, 64, w - pad * 2, h - 104);

      // Click indicator
      if (currentState.lastClick) {
        ctx.fillStyle = '#e63946';
        ctx.beginPath();
        ctx.arc(
          Math.min(w - pad - 12, Math.max(pad + 12, currentState.lastClick.x)),
          Math.min(h - 52, Math.max(80, currentState.lastClick.y)),
          8,
          0,
          Math.PI * 2,
        );
        ctx.fill();
      }

      // Editor text
      ctx.fillStyle = '#111111';
      ctx.font = '20px monospace';
      ctx.fillText('Clicks: ' + currentState.clicks, pad + 18, 102);

      const line = '> ' + currentState.text + '_';
      ctx.fillStyle = '#003049';
      ctx.font = '22px monospace';
      ctx.fillText(line.slice(-56), pad + 18, 150);

      // Revision hash bar so every character produces an unambiguous visual delta
      const barW = Math.min(w - pad * 2 - 36, (currentState.text.length * 14) % (w - pad * 2 - 36) + 12);
      ctx.fillStyle = '#2a9d8f';
      ctx.fillRect(pad + 18, 180, barW, 18);
    }

    syncSize();
    window.addEventListener('resize', syncSize);

    if (MODE === 'video') {
      const stream = backingCanvas.captureStream(30);
      visibleEl.srcObject = stream;
      visibleEl.play().catch(() => {});
    }

    async function sendInput(payload) {
      if (READ_ONLY) return;
      await fetch(window.location.origin + '/api/input', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify(payload),
      });
    }

    visibleEl.addEventListener('mousedown', (e) => {
      visibleEl.focus();
      sendInput({ type: 'click', x: Math.round(e.clientX), y: Math.round(e.clientY) });
    });

    window.addEventListener('keydown', (e) => {
      if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) {
        sendInput({ type: 'key', char: e.key });
      }
    });

    window.addEventListener('paste', (e) => {
      const clip = e.clipboardData?.getData('text/plain') || '';
      if (clip) {
        sendInput({ type: 'paste', text: clip });
      }
    });

    const es = new EventSource(window.location.origin + '/api/events');
    es.onmessage = (evt) => {
      currentState = JSON.parse(evt.data);
      paint();
    };
  </script>
</body>
</html>`;
  }

  const server = http.createServer((req, res) => {
    const parsed = new URL(req.url, 'http://127.0.0.1');
    const pathname = parsed.pathname;

    if (req.method === 'GET' && pathname === '/api/events') {
      res.writeHead(200, {
        'content-type': 'text/event-stream',
        'cache-control': 'no-cache',
        connection: 'keep-alive',
      });
      res.write(`data: ${JSON.stringify(state)}\n\n`);
      sseClients.add(res);
      req.on('close', () => sseClients.delete(res));
      return;
    }

    if (req.method === 'POST' && pathname === '/api/input') {
      let body = '';
      req.on('data', (chunk) => {
        body += chunk;
      });
      req.on('end', () => {
        try {
          const msg = JSON.parse(body || '{}');
          if (!state.locked) {
            if (msg.type === 'click') {
              state.clicks += 1;
              state.lastClick = { x: msg.x, y: msg.y };
            } else if (msg.type === 'key' && typeof msg.char === 'string') {
              state.text += msg.char;
            } else if (msg.type === 'paste' && typeof msg.text === 'string') {
              state.text += msg.text;
            }
            state.revision += 1;
            broadcast();
          }
          res.writeHead(200, { 'content-type': 'application/json' });
          res.end(JSON.stringify({ ok: true, revision: state.revision }));
        } catch {
          res.writeHead(400);
          res.end('bad request');
        }
      });
      return;
    }

    if (req.method === 'POST' && pathname === '/api/lock') {
      state.locked = true;
      state.revision += 1;
      broadcast();
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ ok: true, locked: true, maskOnLock: state.maskOnLock }));
      return;
    }

    if (req.method === 'GET' && pathname === '/novnc/driver') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(renderViewerHtml({ mode: 'canvas', readOnly: false, useShadowDom: false }));
      return;
    }
    if (req.method === 'GET' && pathname === '/novnc/observer-ro') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(renderViewerHtml({ mode: 'canvas', readOnly: true, useShadowDom: false }));
      return;
    }
    if (req.method === 'GET' && pathname === '/tailremote/driver') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(renderViewerHtml({ mode: 'video', readOnly: false, useShadowDom: true }));
      return;
    }
    if (req.method === 'GET' && pathname === '/tailremote/observer-ro') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(renderViewerHtml({ mode: 'video', readOnly: true, useShadowDom: true }));
      return;
    }
    if (req.method === 'GET' && pathname === '/tailremote/observer-unrestricted') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(renderViewerHtml({ mode: 'video', readOnly: false, useShadowDom: true }));
      return;
    }

    res.writeHead(404);
    res.end('not found');
  });

  return {
    server,
    state,
    resetState,
    async listen() {
      await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
      const { port } = server.address();
      return `http://127.0.0.1:${port}`;
    },
    async close() {
      for (const res of sseClients) {
        res.end();
      }
      sseClients.clear();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

async function assertValidPng(filePath) {
  const buf = await fs.readFile(filePath);
  assert.ok(buf.length > 64, `Expected non-empty PNG at ${filePath}, got ${buf.length} bytes`);
  assert.deepEqual(
    buf.subarray(0, 8),
    PNG_MAGIC,
    `File ${filePath} does not start with PNG magic bytes`,
  );
}

async function runUnitChecks() {
  // Both --flag=value and --flag value syntax must work.
  const parsed = parseArgs([
    '--transport=novnc',
    '--url',
    'http://127.0.0.1:6080/vnc.html?token=abc',
    '--observer-url=http://127.0.0.1:6080/vnc.html?view_only=true&token=xyz',
    '--scenario',
    'typing',
    '--network=constrained',
    '--editor-x',
    '240',
    '--editor-y=180',
    '--type-delay-ms',
    '30',
  ]);
  assert.equal(parsed.showHelp, false);
  assert.equal(parsed.opts.transport, 'novnc');
  assert.equal(parsed.opts.scenario, 'typing');
  assert.equal(parsed.opts.network, 'constrained');
  assert.equal(parsed.opts.editorX, 240);
  assert.equal(parsed.opts.editorY, 180);
  assert.equal(parsed.opts.typeDelayMs, 30);

  // Strict URL sanitization must strip userinfo, query tokens, and fragments.
  assert.equal(
    sanitizeUrl('http://alice:hunter2@127.0.0.1:6080/vnc.html?password=secret&token=123#hash'),
    'http://127.0.0.1:6080/vnc.html',
  );

  // Stats computation check.
  const stats = computeStats([10, 20, 30, 40, 50, 60, 70, 80, 90, 100]);
  assert.equal(stats.count, 10);
  assert.equal(stats.minMs, 10);
  assert.equal(stats.medianMs, 55);
  assert.equal(stats.p95Ms, 100);
  assert.equal(stats.maxMs, 100);

  console.log('[PASS] unit checks (CLI flags, URL sanitization, stats)');
}

async function runSelfTests() {
  await runUnitChecks();

  const mock = createMockDesktopServer();
  const baseUrl = await mock.listen();
  const tmpRoot = await fs.mkdtemp(path.join(os.tmpdir(), 'win-compare-selftest-'));

  try {
    // -------------------------------------------------------------------------
    // 1. CLI end-to-end test: noVNC (<canvas>), --scenario=all, --network=constrained,
    //    with credential-bearing URLs to verify zero secret leakage in stdout/JSON.
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true });
    const novncOutDir = path.join(tmpRoot, 'novnc-all');
    const secretUser = 'secretuser99';
    const secretPass = 'SuperSecretVncPass42';
    const secretToken = 'tok_live_DO_NOT_LOG_987654';
    const novncUrlWithSecrets = baseUrl.replace(
      'http://',
      `http://${secretUser}:${secretPass}@`,
    ) + `/novnc/driver?token=${secretToken}#frag_secret`;
    const novncObsWithSecrets =
      `${baseUrl}/novnc/observer-ro?view_only=1&token=${secretToken}`;

    const { stdout: cliStdout } = await execFileAsync(process.execPath, [
      COMPARE_SCRIPT,
      '--transport=novnc',
      '--url',
      novncUrlWithSecrets,
      '--observer-url',
      novncObsWithSecrets,
      '--scenario=all',
      '--network=constrained',
      '--editor-x=220',
      '--editor-y=140',
      '--type-delay-ms=20',
      '--text=WinCompare-01',
      '--out-dir',
      novncOutDir,
    ]);

    const novncReportRaw = await fs.readFile(path.join(novncOutDir, 'report.json'), 'utf8');
    for (const leaked of [secretUser, secretPass, secretToken, 'frag_secret', 'view_only=1']) {
      assert.equal(
        novncReportRaw.includes(leaked),
        false,
        `Secret/query substring "${leaked}" leaked into report.json`,
      );
      assert.equal(
        cliStdout.includes(leaked),
        false,
        `Secret/query substring "${leaked}" leaked into stdout`,
      );
    }

    const novncReport = JSON.parse(novncReportRaw);
    assert.equal(novncReport.config.transport, 'novnc');
    assert.equal(novncReport.config.network, 'constrained');
    assert.equal(novncReport.config.url, `${baseUrl}/novnc/driver`);
    assert.equal(novncReport.config.observerUrl, `${baseUrl}/novnc/observer-ro`);

    // Typing assertions
    const typing = novncReport.scenarios.typing;
    assert.equal(typing.status, 'completed');
    assert.equal(typing.surfaceTag, 'canvas');
    assert.ok(typing.firstFrameMs > 0, `Expected firstFrameMs > 0, got ${typing.firstFrameMs}`);
    assert.equal(typing.pointerResponse.detected, true);
    assert.ok(typing.pointerResponse.clickToVisibleChangeMs >= 0);
    assert.equal(typing.typing.balancedDownUp, true);
    assert.equal(typing.typing.missedCount, 0);
    assert.equal(typing.typing.detectedCount, 'WinCompare-01'.length);
    assert.ok(typing.typing.latencyStats.medianMs > 0);
    assert.ok(typing.typing.latencyStats.p95Ms >= typing.typing.latencyStats.medianMs);
    assert.ok(typing.typing.latencyStats.maxMs >= typing.typing.latencyStats.p95Ms);
    assert.equal(typing.surfaceChangedOverall, true);
    await assertValidPng(path.join(novncOutDir, typing.artifacts.firstFramePng));
    await assertValidPng(path.join(novncOutDir, typing.artifacts.beforePng));
    await assertValidPng(path.join(novncOutDir, typing.artifacts.afterPng));

    // Second-viewer assertions (enforced read-only)
    const sv = novncReport.scenarios['second-viewer'];
    assert.equal(sv.status, 'completed');
    assert.equal(sv.nonDisplacingBothOrders, true);
    assert.equal(sv.observerSeesLiveEditBothOrders, true);
    assert.equal(sv.observerIsolation, 'enforced_read_only');
    await assertValidPng(path.join(novncOutDir, sv.orders.driverThenObserver.artifacts.driverPng));
    await assertValidPng(path.join(novncOutDir, sv.orders.driverThenObserver.artifacts.observerPng));
    await assertValidPng(path.join(novncOutDir, sv.orders.observerThenDriver.artifacts.driverPng));
    await assertValidPng(path.join(novncOutDir, sv.orders.observerThenDriver.artifacts.observerPng));

    // Resize assertions
    const resize = novncReport.scenarios.resize;
    assert.equal(resize.status, 'completed');
    assert.equal(resize.adaptedAcrossViewports, true);
    assert.equal(resize.anyClipped, false);
    assert.equal(resize.allUsable, true);
    assert.equal(resize.postResizeEditLanded, true);
    assert.equal(resize.steps.length, 3);
    for (const step of resize.steps) {
      await assertValidPng(path.join(novncOutDir, step.png));
    }

    // Reconnect assertions
    const reconnect = novncReport.scenarios.reconnect;
    assert.equal(reconnect.status, 'completed');
    assert.ok(reconnect.reconnectMs > 0);
    assert.equal(reconnect.sessionPreserved, true);
    assert.equal(reconnect.postReconnectEditLanded, true);
    await assertValidPng(path.join(novncOutDir, reconnect.artifacts.beforePng));
    await assertValidPng(path.join(novncOutDir, reconnect.artifacts.afterPng));
    await assertValidPng(path.join(novncOutDir, reconnect.artifacts.postEditPng));

    // Lock-privacy should be cleanly separated/skipped when --scenario=all has no --lock-cmd
    assert.equal(novncReport.scenarios['lock-privacy'].status, 'skipped');

    console.log('[PASS] noVNC (<canvas>) --scenario=all --network=constrained + zero secret leakage');

    // -------------------------------------------------------------------------
    // 2. TailRemote (<video> inside Shadow DOM): typing + unrestricted observer gap
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true });
    const trTypingDir = path.join(tmpRoot, 'tailremote-typing');
    const { report: trTypingReport } = await runComparison({
      transport: 'tailremote',
      url: `${baseUrl}/tailremote/driver`,
      scenario: 'typing',
      network: 'lan',
      typeDelayMs: 25,
      text: 'TailVid-789',
      outDir: trTypingDir,
    });
    const trTyping = trTypingReport.scenarios.typing;
    assert.equal(trTyping.surfaceTag, 'video', 'Expected Shadow DOM <video> surface detection');
    assert.ok(trTyping.firstFrameMs > 0);
    assert.equal(trTyping.pointerResponse.detected, true);
    assert.equal(trTyping.typing.balancedDownUp, true);
    assert.equal(trTyping.typing.missedCount, 0);
    assert.ok(trTyping.typing.latencyStats.medianMs > 0);
    await assertValidPng(path.join(trTypingDir, trTyping.artifacts.firstFramePng));
    await assertValidPng(path.join(trTypingDir, trTyping.artifacts.afterPng));
    console.log('[PASS] TailRemote (<video> inside Shadow DOM) typing + surface-only PNGs');

    // Unrestricted observer detection (must flag transport_gap_unrestricted_observer)
    mock.resetState({ maskOnLock: true });
    const trUnrestrictedDir = path.join(tmpRoot, 'tailremote-unrestricted');
    const { report: trUnrestrictedReport } = await runComparison({
      transport: 'tailremote',
      url: `${baseUrl}/tailremote/driver`,
      observerUrl: `${baseUrl}/tailremote/observer-unrestricted`,
      scenario: 'second-viewer',
      typeDelayMs: 20,
      outDir: trUnrestrictedDir,
    });
    assert.equal(
      trUnrestrictedReport.scenarios['second-viewer'].observerIsolation,
      'transport_gap_unrestricted_observer',
      'Expected unrestricted observer to be flagged as transport_gap_unrestricted_observer',
    );
    console.log('[PASS] second-viewer distinguishes unrestricted observer gap');

    // -------------------------------------------------------------------------
    // 3. Lock-privacy: masked pass vs stale-frame privacy leak
    // -------------------------------------------------------------------------
    const lockTriggerCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
      `fetch(${JSON.stringify(`${baseUrl}/api/lock`)}, { method: 'POST' }).then((r) => { if (!r.ok) process.exit(1); })`,
    )}`;

    // 3a. Masked lock (PASS)
    mock.resetState({ maskOnLock: true });
    const lockPassDir = path.join(tmpRoot, 'lock-masked');
    const { report: lockPassReport } = await runComparison({
      transport: 'tailremote',
      url: `${baseUrl}/tailremote/driver`,
      scenario: 'lock-privacy',
      lockCmd: lockTriggerCmd,
      waitForLockMs: 2000,
      typeDelayMs: 20,
      outDir: lockPassDir,
    });
    const lockPass = lockPassReport.scenarios['lock-privacy'];
    assert.equal(lockPass.classification, 'masked_or_cleared');
    assert.equal(lockPass.staleFrameLeak, false);
    assert.equal(lockPass.lockCmdProvided, true);
    assert.equal(lockPass.lockCmdExitCode, 0);
    assert.ok(lockPass.maskLatencyMs !== null && lockPass.maskLatencyMs >= 0);
    await assertValidPng(path.join(lockPassDir, lockPass.artifacts.beforePng));
    await assertValidPng(path.join(lockPassDir, lockPass.artifacts.afterPng));

    // Confirm raw --lock-cmd string is not echoed into report.json
    const lockPassRaw = await fs.readFile(path.join(lockPassDir, 'report.json'), 'utf8');
    assert.equal(lockPassRaw.includes('/api/lock'), false, 'lockCmd should not be echoed in report.json');
    console.log('[PASS] lock-privacy detects immediate mask/clear');

    // 3b. Stale-frame leak (FAIL / flagged privacy leak)
    mock.resetState({ maskOnLock: false });
    const lockLeakDir = path.join(tmpRoot, 'lock-stale-leak');
    const { report: lockLeakReport } = await runComparison({
      transport: 'novnc',
      url: `${baseUrl}/novnc/driver`,
      scenario: 'lock-privacy',
      lockCmd: lockTriggerCmd,
      waitForLockMs: 800,
      typeDelayMs: 20,
      outDir: lockLeakDir,
    });
    const lockLeak = lockLeakReport.scenarios['lock-privacy'];
    assert.equal(lockLeak.classification, 'stale_frame_privacy_leak');
    assert.equal(lockLeak.staleFrameLeak, true);
    assert.equal(lockLeak.surfaceChanged, false);
    await assertValidPng(path.join(lockLeakDir, lockLeak.artifacts.beforePng));
    await assertValidPng(path.join(lockLeakDir, lockLeak.artifacts.afterPng));
    console.log('[PASS] lock-privacy detects stale-frame privacy leak');

    console.log('\nALL WINDOWS-COMPARE OFFLINE SELF-TESTS PASSED');
  } finally {
    await mock.close();
    await fs.rm(tmpRoot, { recursive: true, force: true });
  }
}

runSelfTests().catch((err) => {
  console.error('[FAIL] windows-compare self-test failed:', err);
  process.exit(1);
});
