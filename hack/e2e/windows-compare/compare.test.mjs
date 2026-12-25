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
 *   - TightVNC 2.8.85 + websockify + noVNC v1.6.0 (<canvas> with password UI,
 *     same ordinary input-capable page for controller & server-enforced observer)
 *   - TailRemote Direct v2.4.0 (<video> surface inside Shadow DOM via captureStream,
 *     /t/<token> path)
 *
 * Exercises env-var target resolution (TR_URL, NOVNC_URL, VNC_CTRL_PASS, VNC_VIEW_PASS),
 * host helper hooks (--readback-cmd, --resize-cmd, --lock-cmd), all scenarios
 * (typing + 30ms burst, second-viewer with server-enforced read-only vs unrestricted
 * observer + independent observer disconnect, resize, reconnect, lock-privacy with
 * masked pass vs stale-frame leak and zero retained lock pixels), constrained network
 * emulation, CLI flag forms, and strict URL/token/password sanitization.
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

const MOCK_CTRL_PASS = 'CtrlPass_Disposable_8821';
const MOCK_VIEW_PASS = 'ViewPass_Disposable_4419';

function createMockDesktopServer() {
  const state = {
    text: '',
    clicks: 0,
    lastClick: null,
    focused: true,
    locked: false,
    maskOnLock: true,
    displayWidth: 1280,
    displayHeight: 768,
    resizeEvents: [],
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
    state.focused = true;
    state.locked = false;
    state.maskOnLock = overrides.maskOnLock ?? true;
    state.displayWidth = 1280;
    state.displayHeight = 768;
    state.resizeEvents = [];
    state.revision += 1;
    broadcast();
  }

  function renderViewerHtml({ mode, requireNoVncAuth, readOnly, useShadowDom }) {
    return `<!doctype html>
<html>
<head>
  <meta charset="utf-8" />
  <title>Mock ${mode} Viewer</title>
  <style>
    html, body { margin: 0; padding: 0; width: 100%; height: 100%; overflow: hidden; background: #111; }
    #host { width: 100vw; height: 100vh; display: block; }
    #auth_overlay {
      position: fixed; inset: 0; background: #222; color: #eee;
      display: flex; align-items: center; justify-content: center; flex-direction: column; gap: 8px;
      z-index: 10; font-family: sans-serif;
    }
    #auth_overlay.hidden { display: none; }
  </style>
</head>
<body>
  <div id="auth_overlay" class="${requireNoVncAuth ? '' : 'hidden'}">
    <button id="noVNC_connect_button" type="button">Connect</button>
    <div id="pw_box" style="display:none">
      <input id="noVNC_password_input" type="password" />
      <button id="noVNC_credentials_button" type="button">Send Password</button>
    </div>
  </div>
  <div id="host"></div>
  <script>
    const MODE = ${JSON.stringify(mode)};
    const REQUIRE_AUTH = ${JSON.stringify(requireNoVncAuth)};
    const STATIC_READ_ONLY = ${JSON.stringify(readOnly)};
    const USE_SHADOW = ${JSON.stringify(useShadowDom)};

    let sessionRole = STATIC_READ_ONLY ? 'view' : 'ctrl';
    let authenticated = !REQUIRE_AUTH;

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

    let currentState = {
      text: '', clicks: 0, lastClick: null, locked: false, maskOnLock: true,
      displayWidth: 1280, displayHeight: 768, revision: 0
    };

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

      if (!authenticated) {
        ctx.fillStyle = '#000000';
        ctx.fillRect(0, 0, w, h);
        return;
      }

      if (currentState.locked && currentState.maskOnLock) {
        ctx.fillStyle = '#050505';
        ctx.fillRect(0, 0, w, h);
        return;
      }

      ctx.fillStyle = '#1b263b';
      ctx.fillRect(0, 0, w, h);

      ctx.fillStyle = '#0d1b2a';
      ctx.fillRect(0, 0, w, 36);
      ctx.fillStyle = '#e0e1dd';
      ctx.font = '16px monospace';
      ctx.fillText('Mock Windows Desktop (' + MODE + ') ' + w + 'x' + h, 16, 23);

      const pad = 40;
      ctx.fillStyle = '#ffffff';
      ctx.fillRect(pad, 64, w - pad * 2, h - 104);
      ctx.strokeStyle = '#415a77';
      ctx.lineWidth = 2;
      ctx.strokeRect(pad, 64, w - pad * 2, h - 104);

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

      ctx.fillStyle = '#111111';
      ctx.font = '20px monospace';
      ctx.fillText('Clicks: ' + currentState.clicks, pad + 18, 102);

      const line = '> ' + currentState.text + '_';
      ctx.fillStyle = '#003049';
      ctx.font = '22px monospace';
      ctx.fillText(line.slice(-56), pad + 18, 150);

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

    if (REQUIRE_AUTH) {
      const connectBtn = document.getElementById('noVNC_connect_button');
      const pwBox = document.getElementById('pw_box');
      const pwInput = document.getElementById('noVNC_password_input');
      const submitBtn = document.getElementById('noVNC_credentials_button');
      const overlay = document.getElementById('auth_overlay');

      connectBtn.addEventListener('click', () => {
        connectBtn.style.display = 'none';
        pwBox.style.display = 'block';
        pwInput.focus();
      });

      submitBtn.addEventListener('click', async () => {
        const res = await fetch(window.location.origin + '/api/vnc-auth', {
          method: 'POST',
          headers: { 'content-type': 'application/json' },
          body: JSON.stringify({ password: pwInput.value }),
        });
        if (res.ok) {
          const data = await res.json();
          sessionRole = data.role; // 'ctrl' or 'view' enforced server-side
          authenticated = true;
          overlay.classList.add('hidden');
          paint();
        }
      });
    }

    async function sendInput(payload) {
      if (!authenticated) return;
      // Note: ordinary input-capable noVNC client sends input to server;
      // server enforces TightVNC VIEWONLYPASSWORD rejection based on sessionRole!
      await fetch(window.location.origin + '/api/input', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ ...payload, role: sessionRole }),
      });
    }

    visibleEl.addEventListener('mousedown', (e) => {
      visibleEl.focus();
      sendInput({ type: 'click', x: Math.round(e.clientX), y: Math.round(e.clientY) });
    });

    window.addEventListener('keydown', (e) => {
      if (!authenticated) return;
      if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) {
        sendInput({ type: 'key', char: e.key });
      }
    });

    window.addEventListener('paste', (e) => {
      if (!authenticated) return;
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

    if (req.method === 'GET' && pathname === '/api/readback') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(
        JSON.stringify({
          utc: new Date().toISOString(),
          pid: 4242,
          title: 'Untitled - Notepad',
          focused: state.focused && !state.locked,
          text: state.text,
          selStart: state.text.length,
          selEnd: state.text.length,
        }),
      );
      return;
    }

    if (req.method === 'POST' && pathname === '/api/vnc-auth') {
      let body = '';
      req.on('data', (chunk) => {
        body += chunk;
      });
      req.on('end', () => {
        try {
          const { password } = JSON.parse(body || '{}');
          if (password === MOCK_CTRL_PASS) {
            res.writeHead(200, { 'content-type': 'application/json' });
            res.end(JSON.stringify({ ok: true, role: 'ctrl' }));
          } else if (password === MOCK_VIEW_PASS) {
            res.writeHead(200, { 'content-type': 'application/json' });
            res.end(JSON.stringify({ ok: true, role: 'view' }));
          } else {
            res.writeHead(403, { 'content-type': 'application/json' });
            res.end(JSON.stringify({ ok: false }));
          }
        } catch {
          res.writeHead(400);
          res.end('bad request');
        }
      });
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
          // Server-enforced read-only rejection (TightVNC VIEWONLYPASSWORD model) + lock blocking.
          if (!state.locked && msg.role !== 'view') {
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

    if (req.method === 'POST' && pathname === '/api/resize') {
      let body = '';
      req.on('data', (chunk) => {
        body += chunk;
      });
      req.on('end', () => {
        try {
          const msg = JSON.parse(body || '{}');
          state.displayWidth = Number(msg.width) || state.displayWidth;
          state.displayHeight = Number(msg.height) || state.displayHeight;
          state.resizeEvents.push({ width: state.displayWidth, height: state.displayHeight });
          state.revision += 1;
          broadcast();
          res.writeHead(200, { 'content-type': 'application/json' });
          res.end(JSON.stringify({ ok: true }));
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

    if (req.method === 'GET' && pathname === '/vnc.html') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(
        renderViewerHtml({
          mode: 'canvas',
          requireNoVncAuth: true,
          readOnly: false,
          useShadowDom: false,
        }),
      );
      return;
    }

    if (req.method === 'GET' && pathname.startsWith('/t/')) {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(
        renderViewerHtml({
          mode: 'video',
          requireNoVncAuth: false,
          readOnly: false,
          useShadowDom: true,
        }),
      );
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
  const parsed = parseArgs([
    '--transport=novnc',
    '--url',
    'http://127.0.0.1:6080/vnc.html?token=abc',
    '--scenario',
    'typing',
    '--network=constrained',
    '--editor-x',
    '240',
    '--editor-y=180',
    '--type-delay-ms',
    '30',
    '--readback-cmd',
    'echo {}',
    '--resize-cmd=echo ok',
  ]);
  assert.equal(parsed.showHelp, false);
  assert.equal(parsed.opts.transport, 'novnc');
  assert.equal(parsed.opts.scenario, 'typing');
  assert.equal(parsed.opts.network, 'constrained');
  assert.equal(parsed.opts.editorX, 240);
  assert.equal(parsed.opts.editorY, 180);
  assert.equal(parsed.opts.typeDelayMs, 30);
  assert.equal(parsed.opts.readbackCmd, 'echo {}');
  assert.equal(parsed.opts.resizeCmd, 'echo ok');

  // Strict URL sanitization must strip userinfo, query tokens, fragments, AND /t/<token> paths.
  assert.equal(
    sanitizeUrl('http://alice:hunter2@127.0.0.1:6080/vnc.html?password=secret&token=123#hash'),
    'http://127.0.0.1:6080/vnc.html',
  );
  assert.equal(
    sanitizeUrl('http://127.0.0.1:7444/t/SECRET_TAILREMOTE_TOKEN_99?foo=bar'),
    'http://127.0.0.1:7444/t/[REDACTED]',
  );

  const stats = computeStats([10, 20, 30, 40, 50, 60, 70, 80, 90, 100]);
  assert.equal(stats.count, 10);
  assert.equal(stats.minMs, 10);
  assert.equal(stats.medianMs, 55);
  assert.equal(stats.p95Ms, 100);
  assert.equal(stats.maxMs, 100);

  console.log('[PASS] unit checks (CLI flags, URL/path-token sanitization, stats)');
}

async function runSelfTests() {
  await runUnitChecks();

  const mock = createMockDesktopServer();
  const baseUrl = await mock.listen();
  const tmpRoot = await fs.mkdtemp(path.join(os.tmpdir(), 'win-compare-selftest-'));

  const readbackCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
    `fetch(${JSON.stringify(`${baseUrl}/api/readback`)}).then((r) => r.text()).then((t) => process.stdout.write(t))`,
  )}`;
  const resizeCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
    `fetch(${JSON.stringify(`${baseUrl}/api/resize`)}, { method: 'POST', headers: {'content-type':'application/json'}, body: JSON.stringify({ width: process.env.TARGET_WIDTH, height: process.env.TARGET_HEIGHT }) }).then((r) => { if (!r.ok) process.exit(1); })`,
  )}`;
  const lockTriggerCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
    `fetch(${JSON.stringify(`${baseUrl}/api/lock`)}, { method: 'POST' }).then((r) => { if (!r.ok) process.exit(1); })`,
  )}`;

  try {
    // -------------------------------------------------------------------------
    // 1. CLI end-to-end test: TightVNC + noVNC v1.6.0 via VM-local env vars
    //    (NOVNC_URL, VNC_CTRL_PASS, VNC_VIEW_PASS), same ordinary input-capable
    //    page (NO view_only=1 toggle), --readback-cmd, --resize-cmd, --network=constrained.
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true });
    const novncOutDir = path.join(tmpRoot, 'novnc-all');
    const secretQueryToken = 'tok_live_DO_NOT_LOG_987654';

    const { stdout: cliStdout } = await execFileAsync(
      process.execPath,
      [
        COMPARE_SCRIPT,
        '--transport=novnc',
        '--scenario=all',
        '--network=constrained',
        '--editor-x=220',
        '--editor-y=140',
        '--type-delay-ms=20',
        '--text=WinCompare-01',
        '--burst-text=MixBurst-9Z',
        '--burst-delay-ms=30',
        '--readback-cmd',
        readbackCmd,
        '--resize-cmd',
        resizeCmd,
        '--out-dir',
        novncOutDir,
      ],
      {
        env: {
          ...process.env,
          NOVNC_URL: `${baseUrl}/vnc.html?token=${secretQueryToken}#frag_secret`,
          VNC_CTRL_PASS: MOCK_CTRL_PASS,
          VNC_VIEW_PASS: MOCK_VIEW_PASS,
        },
      },
    );

    const novncReportRaw = await fs.readFile(path.join(novncOutDir, 'report.json'), 'utf8');
    for (const leaked of [
      MOCK_CTRL_PASS,
      MOCK_VIEW_PASS,
      secretQueryToken,
      'frag_secret',
      '/api/readback',
      '/api/resize',
    ]) {
      assert.equal(
        novncReportRaw.includes(leaked),
        false,
        `Secret/helper substring "${leaked}" leaked into report.json`,
      );
      assert.equal(
        cliStdout.includes(leaked),
        false,
        `Secret/helper substring "${leaked}" leaked into stdout`,
      );
    }

    const novncReport = JSON.parse(novncReportRaw);
    assert.equal(novncReport.config.transport, 'novnc');
    assert.equal(novncReport.config.urlSource, 'env');
    assert.equal(novncReport.config.vncPasswordsConfigured, true);
    assert.equal(novncReport.config.observerClientViewOnlyToggle, false);
    assert.equal(novncReport.config.network, 'constrained');
    assert.equal(novncReport.config.url, `${baseUrl}/vnc.html`);
    assert.equal(novncReport.config.observerUrl, `${baseUrl}/vnc.html`);

    // Typing + host readback + 30ms burst assertions
    const typing = novncReport.scenarios.typing;
    assert.equal(typing.status, 'completed');
    assert.equal(typing.surfaceTag, 'canvas');
    assert.ok(typing.firstFrameMs > 0);
    assert.equal(typing.pointerResponse.detected, true);
    assert.equal(typing.typing.timingMethod, 'pixel_roi_change_proxy');
    assert.equal(typing.typing.balancedDownUp, true);
    assert.equal(typing.typing.missedCount, 0);
    assert.equal(typing.typing.detectedCount, 'WinCompare-01'.length);
    assert.ok(typing.typing.latencyStats.medianMs > 0);
    assert.ok(typing.typing.latencyStats.p95Ms >= typing.typing.latencyStats.medianMs);
    assert.ok(typing.typing.latencyStats.maxMs >= typing.typing.latencyStats.p95Ms);
    assert.equal(typing.hostReadbackVerification.exactMatch, true);
    assert.equal(typing.burst30ms.surfaceChanged, true);
    assert.equal(typing.burst30ms.hostExactMatch, true);
    await assertValidPng(path.join(novncOutDir, typing.artifacts.firstFramePng));
    await assertValidPng(path.join(novncOutDir, typing.artifacts.beforePng));
    await assertValidPng(path.join(novncOutDir, typing.artifacts.afterPng));
    await assertValidPng(path.join(novncOutDir, typing.artifacts.burstAfterPng));

    // Second-viewer assertions (server-enforced TightVNC VIEWONLYPASSWORD on same noVNC page)
    const sv = novncReport.scenarios['second-viewer'];
    assert.equal(sv.status, 'completed');
    assert.equal(sv.nonDisplacingBothOrders, true);
    assert.equal(sv.observerSeesLiveEditBothOrders, true);
    assert.equal(sv.observerIsolation, 'enforced_read_only');
    assert.equal(sv.orders.driverThenObserver.observerRestrictions.hostUnchangedByObserver, true);
    assert.equal(
      sv.orders.driverThenObserver.observerRestrictions.driverStillFunctionalWithoutRefocus,
      true,
    );
    assert.equal(sv.driverContinuityAfterObserverDisconnect, true);

    // Resize assertions (host --resize-cmd invoked 1280x768 <-> 1920x1080)
    const resize = novncReport.scenarios.resize;
    assert.equal(resize.status, 'completed');
    assert.equal(resize.resizeMode, 'host_display_resize_cmd');
    assert.equal(resize.adaptedAcrossViewports, true);
    assert.equal(resize.anyClipped, false);
    assert.equal(resize.allUsable, true);
    assert.equal(resize.postResizeEditLanded, true);
    assert.ok(mock.state.resizeEvents.length >= 2);

    // Reconnect assertions (draft + caret preserved via --readback-cmd)
    const reconnect = novncReport.scenarios.reconnect;
    assert.equal(reconnect.status, 'completed');
    assert.ok(reconnect.reconnectMs > 0);
    assert.equal(reconnect.hostDraftAndCaretPreserved, true);
    assert.equal(reconnect.sessionPreserved, true);
    assert.equal(reconnect.postReconnectEditLanded, true);

    // Lock-privacy cleanly separated when --lock-cmd omitted in --scenario=all
    assert.equal(novncReport.scenarios['lock-privacy'].status, 'skipped');

    console.log(
      '[PASS] TightVNC/noVNC env-var auth, --readback-cmd, --resize-cmd, --network=constrained & zero secret leakage',
    );

    // -------------------------------------------------------------------------
    // 2. TailRemote Direct v2.4.0 via TR_URL (/t/<token> inside Shadow DOM <video>)
    //    + unrestricted observer gap detection.
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true });
    const trSecretToken = 'TR_SECRET_PATH_TOKEN_998877';
    const trEnv = { ...process.env, TR_URL: `${baseUrl}/t/${trSecretToken}` };

    const trTypingDir = path.join(tmpRoot, 'tailremote-typing');
    const { report: trTypingReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'typing',
        network: 'lan',
        typeDelayMs: 25,
        text: 'TailVid-789',
        burstText: 'TrBurst-1A',
        readbackCmd,
        outDir: trTypingDir,
      },
      trEnv,
    );
    const trRaw = await fs.readFile(path.join(trTypingDir, 'report.json'), 'utf8');
    assert.equal(trRaw.includes(trSecretToken), false, 'TR_URL path token leaked into report.json');
    assert.equal(trTypingReport.config.url, `${baseUrl}/t/[REDACTED]`);
    assert.equal(trTypingReport.scenarios.typing.surfaceTag, 'video');
    assert.equal(trTypingReport.scenarios.typing.hostReadbackVerification.exactMatch, true);
    assert.equal(trTypingReport.scenarios.typing.burst30ms.hostExactMatch, true);
    console.log('[PASS] TailRemote Direct (TR_URL /t/[REDACTED], Shadow DOM <video>, typing + burst)');

    // Unrestricted observer detection (TailRemote has no separate view-only grant in mock)
    mock.resetState({ maskOnLock: true });
    const trUnrestrictedDir = path.join(tmpRoot, 'tailremote-unrestricted');
    const { report: trUnrestrictedReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'second-viewer',
        typeDelayMs: 20,
        readbackCmd,
        outDir: trUnrestrictedDir,
      },
      trEnv,
    );
    assert.equal(
      trUnrestrictedReport.scenarios['second-viewer'].observerIsolation,
      'transport_gap_unrestricted_observer',
    );
    console.log('[PASS] second-viewer distinguishes unrestricted observer gap');

    // -------------------------------------------------------------------------
    // 3. Lock-privacy: masked pass (with zero retained lock pixels) vs stale-frame leak
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true });
    const lockPassDir = path.join(tmpRoot, 'lock-masked');
    const { report: lockPassReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'lock-privacy',
        readbackCmd,
        lockCmd: lockTriggerCmd,
        waitForLockMs: 2000,
        typeDelayMs: 20,
        outDir: lockPassDir,
      },
      trEnv,
    );
    const lockPass = lockPassReport.scenarios['lock-privacy'];
    assert.equal(lockPass.classification, 'masked_or_cleared');
    assert.equal(lockPass.staleFrameLeak, false);
    assert.equal(lockPass.postLockInputBlocked, true);
    assert.equal(lockPass.lockPixelsRetained, false);
    assert.ok(lockPass.maskLatencyMs !== null && lockPass.maskLatencyMs >= 0);
    await assertValidPng(path.join(lockPassDir, lockPass.artifacts.beforePng));
    await assert.rejects(fs.access(path.join(lockPassDir, 'lock-after.png')));
    console.log('[PASS] lock-privacy detects immediate mask/clear without retaining lock pixels');

    mock.resetState({ maskOnLock: false });
    const lockLeakDir = path.join(tmpRoot, 'lock-stale-leak');
    const { report: lockLeakReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'lock-privacy',
        readbackCmd,
        lockCmd: lockTriggerCmd,
        waitForLockMs: 800,
        typeDelayMs: 20,
        outDir: lockLeakDir,
      },
      {
        ...process.env,
        NOVNC_URL: `${baseUrl}/vnc.html`,
        VNC_CTRL_PASS: MOCK_CTRL_PASS,
        VNC_VIEW_PASS: MOCK_VIEW_PASS,
      },
    );
    const lockLeak = lockLeakReport.scenarios['lock-privacy'];
    assert.equal(lockLeak.classification, 'stale_frame_privacy_leak');
    assert.equal(lockLeak.staleFrameLeak, true);
    assert.equal(lockLeak.surfaceChanged, false);
    assert.equal(lockLeak.lockPixelsRetained, false);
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
