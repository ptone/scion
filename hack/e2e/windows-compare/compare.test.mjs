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
 *     blinking 530ms caret, host-driven display size, optional viewer kick)
 *   - TailRemote Direct v2.4.0 (<video> surface inside Shadow DOM via captureStream,
 *     /t/<token> path)
 */

import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';

import {
  parseArgs,
  sanitizeUrl,
  sanitizeError,
  computeStats,
  mapLogicalHostPointToCss,
  runComparison,
  verifyTextInsertionAtSelection,
  classifyObserverMutation,
  editVerdict,
  allTriState,
} from './compare.mjs';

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
    selStart: 0,
    clicks: 0,
    lastClick: null,
    focused: true,
    locked: false,
    maskOnLock: true,
    hostDrivenSize: true,
    displayWidth: 1280,
    displayHeight: 768,
    resizeEvents: [],
    misScaledClick: false,
    editorOriginX: 58,
    postResizeClickScaleX: 1.0,
    kickPreviousOnJoin: false,
    failReadbackWhenLocked: false,
    failReadbackAfterCalls: 0,
    readbackCalls: 0,
    insertAtCaret: true,
    ignoreKeyChars: '',
    ctrlAuthCount: 0,
    mutateOnCtrlAuth: 0,
    revision: 1,
  };
  const sseClients = new Set();

  function broadcast() {
    const payload = `data: ${JSON.stringify({
      text: state.text,
      selStart: state.selStart,
      clicks: state.clicks,
      lastClick: state.lastClick,
      locked: state.locked,
      maskOnLock: state.maskOnLock,
      hostDrivenSize: state.hostDrivenSize,
      displayWidth: state.displayWidth,
      displayHeight: state.displayHeight,
      revision: state.revision,
    })}\n\n`;
    for (const res of sseClients) {
      try {
        res.write(payload);
      } catch {
        sseClients.delete(res);
      }
    }
  }

  // Host editors insert at the caret; insertAtCaret=false keeps the legacy append-only behavior.
  function insertText(chunk) {
    if (state.insertAtCaret) {
      state.text = state.text.slice(0, state.selStart) + chunk + state.text.slice(state.selStart);
      state.selStart += chunk.length;
    } else {
      state.text += chunk;
      state.selStart = state.text.length;
    }
  }

  function resetState(overrides = {}) {
    state.text = overrides.text ?? '';
    state.selStart = overrides.selStart ?? 0;
    state.insertAtCaret = overrides.insertAtCaret ?? true;
    state.ignoreKeyChars = overrides.ignoreKeyChars ?? '';
    state.ctrlAuthCount = 0;
    state.mutateOnCtrlAuth = overrides.mutateOnCtrlAuth ?? 0;
    state.clicks = 0;
    state.lastClick = null;
    state.focused = true;
    state.locked = false;
    state.maskOnLock = overrides.maskOnLock ?? true;
    state.hostDrivenSize = overrides.hostDrivenSize ?? true;
    state.displayWidth = overrides.displayWidth ?? 1280;
    state.displayHeight = overrides.displayHeight ?? 768;
    state.resizeEvents = [];
    state.misScaledClick = overrides.misScaledClick ?? false;
    state.editorOriginX = overrides.editorOriginX ?? 58;
    state.postResizeClickScaleX = overrides.postResizeClickScaleX ?? 1.0;
    state.kickPreviousOnJoin = overrides.kickPreviousOnJoin ?? false;
    state.failReadbackWhenLocked = overrides.failReadbackWhenLocked ?? false;
    state.failReadbackAfterCalls = overrides.failReadbackAfterCalls ?? 0;
    state.readbackCalls = 0;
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
    let caretVisible = true;
    let kicked = false;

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
      hostDrivenSize: true, displayWidth: 1280, displayHeight: 768, revision: 0
    };

    function syncSize() {
      const w = currentState.hostDrivenSize
        ? currentState.displayWidth
        : Math.max(320, window.innerWidth || 1280);
      const h = currentState.hostDrivenSize
        ? currentState.displayHeight
        : Math.max(240, window.innerHeight || 720);
      if (backingCanvas.width !== w || backingCanvas.height !== h) {
        backingCanvas.width = w;
        backingCanvas.height = h;
      }
      paint();
    }

    function paint() {
      if (kicked) return; // Frozen stale canvas when displaced by a second viewer.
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
          10,
          0,
          Math.PI * 2,
        );
        ctx.fill();
      }

      ctx.fillStyle = '#111111';
      ctx.font = '20px monospace';
      ctx.fillText('Clicks: ' + currentState.clicks, pad + 18, 102);

      // Show a window around the caret so mid-line insertions are visible.
      const caret = typeof currentState.selStart === 'number' ? currentState.selStart : currentState.text.length;
      const shownText = '> ' + currentState.text.slice(Math.max(0, caret - 40), caret + 8);
      ctx.fillStyle = '#003049';
      ctx.font = '24px monospace';
      ctx.fillText(shownText, pad + 18, 152);

      // Realistic 530ms blinking Notepad caret (2px x 22px = 44px)
      if (caretVisible) {
        const textWidth = ctx.measureText(shownText).width;
        ctx.fillStyle = '#111111';
        ctx.fillRect(pad + 20 + textWidth, 132, 2, 22);
      }

      // Revision bar inside editor ROI so every real edit produces a clear multi-pixel glyph+bar delta
      const barW = Math.min(w - pad * 2 - 36, (currentState.text.length * 16) % (w - pad * 2 - 36) + 12);
      ctx.fillStyle = '#2a9d8f';
      ctx.fillRect(pad + 18, 180, barW, 18);
    }

    syncSize();
    window.addEventListener('resize', syncSize);

    // 530ms blinking Notepad caret timer (keeps blinking even on stale-lock frame when maskOnLock=false)
    setInterval(() => {
      caretVisible = !caretVisible;
      paint();
    }, 530);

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
          sessionRole = data.role;
          authenticated = true;
          overlay.classList.add('hidden');
          paint();
        }
      });
    }

    async function sendInput(payload) {
      if (!authenticated || kicked) return;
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
      if (!authenticated || kicked) return;
      if (e.key === 'End') {
        sendInput({ type: 'end' });
      } else if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) {
        sendInput({ type: 'key', char: e.key });
      }
    });

    window.addEventListener('paste', (e) => {
      if (!authenticated || kicked) return;
      const clip = e.clipboardData?.getData('text/plain') || '';
      if (clip) {
        sendInput({ type: 'paste', text: clip });
      }
    });

    const es = new EventSource(window.location.origin + '/api/events');
    es.onmessage = (evt) => {
      const msg = JSON.parse(evt.data);
      if (msg.kicked) {
        kicked = true;
        es.close();
        return;
      }
      currentState = msg;
      syncSize();
    };
  </script>
</body>
</html>`;
  }

  const server = http.createServer((req, res) => {
    const parsed = new URL(req.url, 'http://127.0.0.1');
    const pathname = parsed.pathname;

    if (req.method === 'GET' && pathname === '/api/events') {
      if (state.kickPreviousOnJoin && sseClients.size > 0) {
        for (const existing of sseClients) {
          try {
            existing.write(`data: ${JSON.stringify({ kicked: true })}\n\n`);
            existing.end();
          } catch {
            // ignore
          }
        }
        sseClients.clear();
      }
      res.writeHead(200, {
        'content-type': 'text/event-stream',
        'cache-control': 'no-cache',
        connection: 'keep-alive',
      });
      res.write(
        `data: ${JSON.stringify({
          text: state.text,
          clicks: state.clicks,
          lastClick: state.lastClick,
          locked: state.locked,
          maskOnLock: state.maskOnLock,
          hostDrivenSize: state.hostDrivenSize,
          displayWidth: state.displayWidth,
          displayHeight: state.displayHeight,
          revision: state.revision,
        })}\n\n`,
      );
      sseClients.add(res);
      req.on('close', () => sseClients.delete(res));
      return;
    }

    if (req.method === 'GET' && pathname === '/api/readback') {
      state.readbackCalls += 1;
      if (
        (state.failReadbackWhenLocked && state.locked) ||
        (state.failReadbackAfterCalls > 0 && state.readbackCalls > state.failReadbackAfterCalls)
      ) {
        res.writeHead(500, { 'content-type': 'text/plain' });
        res.end('readback unavailable');
        return;
      }
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(
        JSON.stringify({
          utc: new Date().toISOString(),
          pid: 4242,
          title: 'Untitled - Notepad',
          focused: state.focused && !state.locked,
          text: state.text,
          selStart: state.selStart,
          selEnd: state.selStart,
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
            state.ctrlAuthCount += 1;
            if (state.mutateOnCtrlAuth && state.ctrlAuthCount === state.mutateOnCtrlAuth) {
              // Simulates the draft changing while the viewer was disconnected.
              state.text += '!';
              state.selStart = state.text.length;
              state.revision += 1;
              broadcast();
            }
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
          if (!state.locked && msg.role !== 'view') {
            if (msg.type === 'click') {
              state.clicks += 1;
              state.lastClick = { x: msg.x, y: msg.y };
              const effectiveX =
                state.resizeEvents.length > 0
                  ? Math.round(msg.x * state.postResizeClickScaleX)
                  : msg.x;
              if (
                !state.misScaledClick &&
                state.text.length > 0 &&
                effectiveX >= state.editorOriginX &&
                effectiveX <= state.displayWidth - 40
              ) {
                state.selStart = Math.min(
                  state.text.length - 1,
                  Math.max(0, Math.floor((effectiveX - state.editorOriginX) / 14)),
                );
              }
            } else if (msg.type === 'end') {
              state.selStart = state.text.length;
            } else if (
              msg.type === 'key' &&
              typeof msg.char === 'string' &&
              !state.ignoreKeyChars.includes(msg.char)
            ) {
              insertText(msg.char);
            } else if (msg.type === 'paste' && typeof msg.text === 'string') {
              insertText(msg.text);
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
    getText: () => state.text,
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

function runInsertionOracleChecks() {
  const before = { text: 'abcdefghijklmnopqrstuvwxyz0123', selStart: 10, selEnd: 10 };
  for (const inserted of ['OK', 'CONT', 'RECONNECT-EDIT']) {
    const after = { text: `${before.text.slice(0, 10)}${inserted}${before.text.slice(10)}` };
    assert.equal(
      verifyTextInsertionAtSelection(before, after, inserted),
      true,
      `mid-line insertion of ${inserted} should pass`,
    );
    // End-append is no longer a valid result when the caret is mid-line.
    assert.equal(
      verifyTextInsertionAtSelection(before, { text: `${before.text}${inserted}` }, inserted),
      false,
    );
    // Corrupted prefix, suffix, or inserted text must fail.
    assert.equal(
      verifyTextInsertionAtSelection(before, { text: `X${after.text.slice(1)}` }, inserted),
      false,
    );
    assert.equal(
      verifyTextInsertionAtSelection(before, { text: `${after.text.slice(0, -1)}X` }, inserted),
      false,
    );
    assert.equal(
      verifyTextInsertionAtSelection(before, { text: after.text.replace(inserted, 'zz') }, inserted),
      false,
    );
  }
  // Non-empty selection is replaced by the insertion.
  assert.equal(
    verifyTextInsertionAtSelection({ text: 'hello world', selStart: 5, selEnd: 11 }, { text: 'helloOK' }, 'OK'),
    true,
  );
  // Fail closed on missing or inconsistent selection / non-string text.
  for (const bad of [
    { text: 'abc', selStart: null, selEnd: null },
    { text: 'abc', selStart: 1, selEnd: null },
    { text: 'abc', selStart: 1.5, selEnd: 2 },
    { text: 'abc', selStart: 2, selEnd: 1 },
    { text: 'abc', selStart: -1, selEnd: 1 },
    { text: 'abc', selStart: 1, selEnd: 4 },
    { text: 5, selStart: 0, selEnd: 0 },
  ]) {
    assert.equal(verifyTextInsertionAtSelection(bad, { text: 'abcOK' }, 'OK'), false);
  }
  assert.equal(
    verifyTextInsertionAtSelection({ text: 'abc', selStart: 3, selEnd: 3 }, { text: null }, 'OK'),
    false,
  );

  // Observer mutation is derived only from observer-caused signals.
  const clean = {
    driverSurfaceChangedByObserver: false,
    observerSurfaceChangedByObserver: false,
    hostUnchangedByObserver: true,
  };
  assert.equal(classifyObserverMutation(clean), false);
  assert.equal(classifyObserverMutation({ ...clean, hostUnchangedByObserver: null }), false);
  assert.equal(classifyObserverMutation({ ...clean, hostUnchangedByObserver: false }), true);
  assert.equal(classifyObserverMutation({ ...clean, driverSurfaceChangedByObserver: true }), true);
  assert.equal(classifyObserverMutation({ ...clean, observerSurfaceChangedByObserver: true }), true);
  const okRes = (text, sel) => ({ ok: true, state: { text, selStart: sel, selEnd: sel } });
  const badRes = { ok: false, state: null };
  assert.equal(editVerdict(true, okRes('ab', 1), okRes('aXb', 2), 'X'), true);
  assert.equal(editVerdict(false, okRes('ab', 1), okRes('aXb', 2), 'X'), false);
  assert.equal(editVerdict(true, okRes('ab', 1), okRes('ab', 1), 'X'), false);
  assert.equal(editVerdict(true, badRes, okRes('aXb', 2), 'X'), null);
  assert.equal(editVerdict(true, okRes('ab', 1), badRes, 'X'), null);
  assert.equal(editVerdict(true, undefined, undefined, 'X'), null);
  assert.equal(allTriState([true, true]), true);
  assert.equal(allTriState([true, null]), null);
  assert.equal(allTriState([null, false]), false);
  assert.equal(allTriState([false, true]), false);
  console.log('[PASS] selection-aware insertion oracle and observer-mutation classifier');
}

async function runUnitChecks() {
  runInsertionOracleChecks();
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
    '--roi=40,80,500,200',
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
  assert.deepEqual(parsed.opts.roi, { x: 40, y: 80, width: 500, height: 200 });

  assert.equal(
    sanitizeUrl('http://alice:hunter2@127.0.0.1:6080/vnc.html?password=secret&token=123#hash'),
    'http://127.0.0.1:6080/vnc.html',
  );
  assert.equal(
    sanitizeUrl('http://127.0.0.1:7444/t/SECRET_TAILREMOTE_TOKEN_99?foo=bar'),
    'http://127.0.0.1:7444/t/[REDACTED]',
  );

  const sanitized = sanitizeError(
    new Error('Command failed: ps1 --key=MY_SECRET http://127.0.0.1:7444/t/TOK_999'),
    ['ps1 --key=MY_SECRET'],
  );
  assert.equal(sanitized.includes('MY_SECRET'), false);
  assert.equal(sanitized.includes('TOK_999'), false);

  const stats = computeStats([10, 20, 30, 40, 50, 60, 70, 80, 90, 100]);
  assert.equal(stats.count, 10);
  assert.equal(stats.medianMs, 55);
  assert.equal(stats.p95Ms, 100);

  const mapped = mapLogicalHostPointToCss(
    { x: 10, y: 20, width: 960, height: 540 },
    1920,
    1080,
    320,
    140,
  );
  assert.deepEqual(mapped, { x: 170, y: 90 });

  console.log('[PASS] unit checks (CLI flags, --roi, coordinate mapping, URL/error sanitization, stats)');
}

async function runSelfTests() {
  await runUnitChecks();

  const mock = createMockDesktopServer();
  const baseUrl = await mock.listen();
  const tmpRoot = await fs.mkdtemp(path.join(os.tmpdir(), 'win-compare-selftest-'));

  const readbackCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
    `fetch(${JSON.stringify(`${baseUrl}/api/readback`)}).then(async (r) => { if (!r.ok) process.exit(1); process.stdout.write(await r.text()); })`,
  )}`;
  const resizeCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
    `fetch(${JSON.stringify(`${baseUrl}/api/resize`)}, { method: 'POST', headers: {'content-type':'application/json'}, body: JSON.stringify({ width: process.env.TARGET_WIDTH, height: process.env.TARGET_HEIGHT }) }).then((r) => { if (!r.ok) process.exit(1); })`,
  )}`;
  const noopResizeCmd = `${JSON.stringify(process.execPath)} -e "process.exit(0)"`;
  const lockTriggerCmd = `${JSON.stringify(process.execPath)} -e ${JSON.stringify(
    `fetch(${JSON.stringify(`${baseUrl}/api/lock`)}, { method: 'POST' }).then((r) => { if (!r.ok) process.exit(1); })`,
  )}`;

  try {
    // -------------------------------------------------------------------------
    // 1. TightVNC/noVNC full run (--scenario=all, --network=constrained)
    //    with blinking 530ms caret, full-res ROI calibration, both join orders,
    //    host display resize, and zero secret leakage.
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true, hostDrivenSize: true });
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
        '--roi=40,70,700,180',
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
      assert.equal(novncReportRaw.includes(leaked), false, `Leaked "${leaked}" in report.json`);
      assert.equal(cliStdout.includes(leaked), false, `Leaked "${leaked}" in stdout`);
    }

    const novncReport = JSON.parse(novncReportRaw);
    assert.deepEqual(novncReport.config.networkShaping, {
      http: 'cdp',
      websocket: 'unverified',
      webrtc: 'not_shaped',
    });

    // Typing + caret-exclusive ROI calibration check
    const typing = novncReport.scenarios.typing;
    assert.equal(typing.status, 'completed');
    assert.equal(typing.typing.timingMethod, 'pixel_roi_change_proxy');
    assert.equal(typing.typing.caretCalibration.idleCaretTimedOutCleanly, true);
    assert.equal(typing.typing.balancedDownUp, true);
    assert.equal(typing.typing.missedCount, 0);
    assert.equal(typing.hostReadbackVerification.exactMatch, true);
    assert.equal(typing.burst30ms.hostExactMatch, true);
    await assertValidPng(path.join(novncOutDir, typing.artifacts.afterPng));

    // Second-viewer assertions in BOTH join orders
    const sv = novncReport.scenarios['second-viewer'];
    assert.equal(sv.status, 'completed');
    assert.equal(sv.nonDisplacingBothOrders, true);
    assert.equal(sv.observerSeesLiveEditBothOrders, true);
    assert.equal(sv.observerIsolation, 'enforced_read_only');
    assert.equal(sv.driverContinuityAfterObserverDisconnectBothOrders, true);
    assert.equal(
      sv.orders.observerThenDriver.observerRestrictions.classification,
      'enforced_read_only',
    );
    assert.equal(
      sv.orders.observerThenDriver.independentDisconnect.driverContinuityAfterObserverDisconnect,
      true,
    );

    // Resize assertions (host display 1280x768 -> 1920x1080 -> 1280x768)
    const resize = novncReport.scenarios.resize;
    assert.equal(resize.status, 'completed');
    assert.equal(resize.allIntrinsicMatchedTarget, true);
    assert.equal(resize.postResizeClickTargetVerified, true);
    assert.equal(resize.postResizeEditLanded, true);

    // Reconnect assertions
    const reconnect = novncReport.scenarios.reconnect;
    assert.equal(reconnect.status, 'completed');
    assert.equal(reconnect.hostDraftAndCaretPreserved, true);
    assert.equal(reconnect.postReconnectEditLanded, true);

    console.log(
      '[PASS] TightVNC/noVNC full run (caret-exclusive ROI, both join orders, host resize, CDP shaping labels)',
    );

    // 1b. Caret mid-line: second-viewer follow-ups and reconnect edit land at the caret
    const midText = 'abcdefghijklmnopqrstuvwxyz0123';
    const novncEnv = {
      ...process.env,
      NOVNC_URL: `${baseUrl}/vnc.html`,
      VNC_CTRL_PASS: MOCK_CTRL_PASS,
      VNC_VIEW_PASS: MOCK_VIEW_PASS,
    };
    mock.resetState({ text: midText, selStart: 10, insertAtCaret: true });
    const { report: midSvReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'second-viewer',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        readbackCmd,
        outDir: path.join(tmpRoot, 'novnc-mid-second-viewer'),
      },
      novncEnv,
    );
    const midSv = midSvReport.scenarios['second-viewer'];
    assert.equal(midSv.observerIsolation, 'enforced_read_only');
    assert.equal(midSv.driverContinuityAfterObserverDisconnectBothOrders, true);
    for (const order of [midSv.orders.driverThenObserver, midSv.orders.observerThenDriver]) {
      assert.equal(order.observerRestrictions.driverStillFunctionalWithoutRefocus, true);
      assert.equal(order.independentDisconnect.driverContinuityAfterObserverDisconnect, true);
    }
    assert.equal(mock.getText().endsWith('CONT'), false, 'caret must still be mid-line');
    console.log('[PASS] second-viewer scores mid-line OK/CONT insertions');

    // Observer-mutation vs driver-continuity split: failed driver follow-up must not
    // be reported as observer mutation.
    mock.resetState({ text: midText, selStart: 10, insertAtCaret: true, ignoreKeyChars: 'OK' });
    const { report: splitReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'second-viewer',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        readbackCmd,
        outDir: path.join(tmpRoot, 'novnc-split'),
      },
      novncEnv,
    );
    const splitSv = splitReport.scenarios['second-viewer'];
    for (const order of [splitSv.orders.driverThenObserver, splitSv.orders.observerThenDriver]) {
      assert.equal(order.observerRestrictions.hostUnchangedByObserver, true);
      assert.equal(order.observerRestrictions.driverStillFunctionalWithoutRefocus, false);
      assert.equal(order.observerRestrictions.driverDisplaced, true);
      assert.equal(order.observerRestrictions.classification, 'enforced_read_only');
    }
    assert.equal(splitSv.observerIsolation, 'enforced_read_only');
    console.log('[PASS] failed driver follow-up does not reclassify observer as unrestricted');

    mock.resetState({ text: midText, selStart: 10, insertAtCaret: true });
    const { report: midRcReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'reconnect',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        readbackCmd,
        outDir: path.join(tmpRoot, 'novnc-mid-reconnect'),
      },
      novncEnv,
    );
    const midRc = midRcReport.scenarios.reconnect;
    assert.equal(midRc.postReconnectEditLanded, true);
    assert.equal(mock.getText().includes('RECONNECT-EDIT'), true);
    assert.equal(mock.getText().endsWith('RECONNECT-EDIT'), false, 'post-click caret must be mid-line');
    console.log('[PASS] reconnect edit scored from post-click caret (mid-line)');

    // 1b2. sessionPreserved follows host readback: true when preserved, false when draft differs
    mock.resetState({ text: midText, selStart: 10 });
    const { report: keptReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'reconnect',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        readbackCmd,
        outDir: path.join(tmpRoot, 'novnc-session-kept'),
      },
      novncEnv,
    );
    assert.equal(keptReport.scenarios.reconnect.sessionPreserved, true);
    mock.resetState({ text: midText, selStart: 10, mutateOnCtrlAuth: 2 });
    const { report: lostReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'reconnect',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        readbackCmd,
        outDir: path.join(tmpRoot, 'novnc-session-lost'),
      },
      novncEnv,
    );
    assert.equal(lostReport.scenarios.reconnect.hostDraftAndCaretPreserved, false);
    assert.equal(lostReport.scenarios.reconnect.sessionPreserved, false);
    console.log('[PASS] reconnect sessionPreserved is true/false from host readback');

    // 1c. Missing or failing readback leaves edit/continuity verdicts unproven (null)
    const failingReadbackCmd = `node -e "process.exit(1)"`;
    for (const [label, rb] of [
      ['no-readback', undefined],
      ['failing-readback', failingReadbackCmd],
    ]) {
      mock.resetState({ text: midText, selStart: 10 });
      const { report: nullReport } = await runComparison(
        {
          transport: 'novnc',
          scenario: 'all',
          editorX: 220,
          editorY: 140,
          typeDelayMs: 20,
          resizeCmd,
          ...(rb ? { readbackCmd: rb } : {}),
          outDir: path.join(tmpRoot, `novnc-unproven-edits-${label}`),
        },
        novncEnv,
      );
      const nsv = nullReport.scenarios['second-viewer'];
      assert.equal(nsv.driverContinuityAfterObserverDisconnectBothOrders, null, label);
      for (const order of [nsv.orders.driverThenObserver, nsv.orders.observerThenDriver]) {
        assert.equal(order.observerRestrictions.driverStillFunctionalWithoutRefocus, null, label);
        assert.equal(order.observerRestrictions.driverDisplaced, null, label);
        assert.equal(order.independentDisconnect.driverContinuityAfterObserverDisconnect, null, label);
      }
      assert.equal(nullReport.scenarios.resize.postResizeEditLanded, null, label);
      assert.equal(nullReport.scenarios.reconnect.postReconnectEditLanded, null, label);
      assert.equal(nullReport.scenarios.reconnect.hostDraftAndCaretPreserved, null, label);
      assert.equal(nullReport.scenarios.reconnect.sessionPreserved, null, label);
    }
    console.log('[PASS] edit/continuity verdicts are null (unproven) without usable readback');

    // -------------------------------------------------------------------------
    // 2. Fail-closed observer enforcement when readback is absent or passwords equal
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: true });
    const unprovenDir = path.join(tmpRoot, 'novnc-unproven');
    const { report: unprovenReport } = await runComparison(
      {
        transport: 'novnc',
        scenario: 'second-viewer',
        typeDelayMs: 20,
        outDir: unprovenDir,
      },
      {
        ...process.env,
        NOVNC_URL: `${baseUrl}/vnc.html`,
        VNC_CTRL_PASS: MOCK_CTRL_PASS,
        VNC_VIEW_PASS: MOCK_VIEW_PASS,
      },
    );
    assert.equal(
      unprovenReport.scenarios['second-viewer'].observerIsolation,
      'enforcement_unproven',
      'Expected fail-closed enforcement_unproven when --readback-cmd is omitted',
    );
    console.log('[PASS] second-viewer fails closed to enforcement_unproven without readback');

    // -------------------------------------------------------------------------
    // 3. Viewer displacement detection: second joiner kicks first (stale canvas)
    // -------------------------------------------------------------------------
    mock.resetState({ kickPreviousOnJoin: true });
    const kickDir = path.join(tmpRoot, 'viewer-kick');
    const trEnv = { ...process.env, TR_URL: `${baseUrl}/t/TR_SECRET_TOKEN_1122` };
    const { report: kickReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'second-viewer',
        typeDelayMs: 20,
        readbackCmd,
        outDir: kickDir,
      },
      trEnv,
    );
    assert.equal(
      kickReport.scenarios['second-viewer'].nonDisplacingBothOrders,
      false,
      'Expected kicked first viewer (stale canvas) to fail nonDisplacing',
    );
    assert.equal(kickReport.scenarios['second-viewer'].orders.observerThenDriver.nonDisplacing, false);
    console.log('[PASS] second-viewer detects viewer kick leaving stale canvas (nonDisplacing=false)');

    // -------------------------------------------------------------------------
    // 4. Silent host-resize failure: viewport resizes but surface intrinsic stays fixed
    // -------------------------------------------------------------------------
    mock.resetState({ hostDrivenSize: true, displayWidth: 1280, displayHeight: 768 });
    const resizeFailDir = path.join(tmpRoot, 'resize-silent-fail');
    const { report: resizeFailReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'resize',
        typeDelayMs: 20,
        resizeCmd: noopResizeCmd,
        readbackCmd,
        outDir: resizeFailDir,
      },
      trEnv,
    );
    assert.equal(resizeFailReport.scenarios.resize.allIntrinsicMatchedTarget, false);
    assert.equal(resizeFailReport.scenarios.resize.steps[1].intrinsicMatchesTarget, false);
    console.log('[PASS] resize detects silent host-resize failure (intrinsicMatchesTarget=false)');

    // 4b. Mis-scaled post-resize click misses text area (caret does not move)
    mock.resetState({ hostDrivenSize: true, displayWidth: 1280, displayHeight: 768, misScaledClick: true });
    const misScaledDir = path.join(tmpRoot, 'resize-misscaled-click');
    const { report: misScaledReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'resize',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        resizeCmd,
        readbackCmd,
        outDir: misScaledDir,
      },
      trEnv,
    );
    assert.equal(
      misScaledReport.scenarios.resize.postResizeClickTargetVerified,
      false,
      'Expected postResizeClickTargetVerified=false when click does not move caret',
    );
    console.log('[PASS] resize detects mis-scaled click that fails to move caret');

    // 4b2. 1.2x post-resize mis-scaling inside editor text (moves off End, but shifts caret beyond tolerance)
    mock.resetState({
      hostDrivenSize: true,
      displayWidth: 1280,
      displayHeight: 768,
      editorOriginX: 58,
      postResizeClickScaleX: 1.2,
    });
    const scale12Dir = path.join(tmpRoot, 'resize-scale-12x');
    const { report: scale12Report } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'resize',
        editorX: 220,
        editorY: 140,
        typeDelayMs: 20,
        resizeCmd,
        readbackCmd,
        outDir: scale12Dir,
      },
      trEnv,
    );
    const scale12Resize = scale12Report.scenarios.resize;
    assert.notEqual(
      scale12Resize.postResizeClickSelStart,
      scale12Resize.postResizeEndSelStart,
      '1.2x mis-scaled click should still land inside text (moving caret off End)',
    );
    assert.equal(
      scale12Resize.postResizeClickTargetVerified,
      false,
      '1.2x mis-scaled click inside text must fail invariance oracle',
    );
    assert.equal(scale12Resize.clickToleranceChars, 1);
    console.log('[PASS] resize invariance oracle rejects 1.2x mis-scaled click inside editor text');

    // 4b3. Non-edge --editor-x=320 layout (editor starts at x=260; x=48..80 would miss completely)
    mock.resetState({
      hostDrivenSize: true,
      displayWidth: 1280,
      displayHeight: 768,
      editorOriginX: 260,
      postResizeClickScaleX: 1.0,
    });
    const nonEdgeDir = path.join(tmpRoot, 'resize-editor-x-320');
    const { report: nonEdgeReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'resize',
        editorX: 320,
        editorY: 140,
        typeDelayMs: 20,
        resizeCmd,
        readbackCmd,
        outDir: nonEdgeDir,
      },
      trEnv,
    );
    const nonEdgeResize = nonEdgeReport.scenarios.resize;
    assert.equal(nonEdgeResize.postResizeClickTargetVerified, true);
    assert.ok(nonEdgeResize.baselineSelStart !== null && nonEdgeResize.baselineSelStart > 0);
    assert.ok(
      Math.abs(nonEdgeResize.postResizeClickSelStart - nonEdgeResize.baselineSelStart) <= 1,
    );
    console.log('[PASS] resize invariance oracle passes non-edge --editor-x=320 layout');

    // 4c. Failing --resize-cmd with {WIDTH}/{HEIGHT} and secret marker leaks nothing
    mock.resetState({ hostDrivenSize: true, displayWidth: 1280, displayHeight: 768 });
    const resizeSecretDir = path.join(tmpRoot, 'resize-secret-fail');
    const resizeSecretMarker = 'RESIZE_SECRET_MARKER_888';
    const failingResizeTemplate = `node -e "console.error('${resizeSecretMarker}_{WIDTH}x{HEIGHT}'); process.exit(1)"`;
    const { stdout: resizeSecretStdout, stderr: resizeSecretStderr } = await execFileAsync(
      process.execPath,
      [
        COMPARE_SCRIPT,
        '--transport=tailremote',
        '--scenario=resize',
        '--type-delay-ms=20',
        `--resize-cmd=${failingResizeTemplate}`,
        '--readback-cmd',
        readbackCmd,
        '--out-dir',
        resizeSecretDir,
      ],
      { env: trEnv },
    );
    const resizeSecretRaw = await fs.readFile(path.join(resizeSecretDir, 'report.json'), 'utf8');
    for (const leaked of [resizeSecretMarker, '1920x1080', 'console.error']) {
      if (leaked === '1920x1080') {
        // 1920x1080 appears in PNG filename; check specifically that marker+substituted token never leaks
        assert.equal(
          resizeSecretRaw.includes(`${resizeSecretMarker}_1920x1080`),
          false,
          'Substituted resize command leaked into report.json',
        );
      } else {
        assert.equal(resizeSecretStdout.includes(leaked), false, `Leaked "${leaked}" in stdout`);
        assert.equal(resizeSecretStderr.includes(leaked), false, `Leaked "${leaked}" in stderr`);
        assert.equal(resizeSecretRaw.includes(leaked), false, `Leaked "${leaked}" in report.json`);
      }
    }
    const resizeSecretReport = JSON.parse(resizeSecretRaw);
    assert.equal(resizeSecretReport.scenarios.resize.steps[1].hostResizeOk, false);
    assert.equal(
      resizeSecretReport.scenarios.resize.steps[1].hostResizeErrorKind,
      'resize_cmd_failed',
    );
    console.log('[PASS] failing substituted --resize-cmd leaks zero command text or markers');

    // -------------------------------------------------------------------------
    // 5. Lock-privacy with blinking 530ms caret:
    //    - maskOnLock=false (blinking caret on stale frame) => stale_frame_privacy_leak
    //    - maskOnLock=true + post-lock readback failure => masked_or_cleared (no abort)
    // -------------------------------------------------------------------------
    mock.resetState({ maskOnLock: false });
    const lockLeakDir = path.join(tmpRoot, 'lock-stale-caret');
    const { report: lockLeakReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'lock-privacy',
        lockCmd: lockTriggerCmd,
        waitForLockMs: 1300, // > 2x 530ms caret blink interval
        typeDelayMs: 20,
        readbackCmd,
        outDir: lockLeakDir,
      },
      trEnv,
    );
    assert.equal(
      lockLeakReport.scenarios['lock-privacy'].classification,
      'stale_frame_privacy_leak',
      'Blinking caret must NOT fool lock-privacy into masked_or_cleared',
    );
    assert.equal(lockLeakReport.scenarios['lock-privacy'].staleFrameLeak, true);
    console.log('[PASS] lock-privacy stays immune to 530ms blinking caret (flags stale_frame_privacy_leak)');

    mock.resetState({ maskOnLock: true, failReadbackWhenLocked: true });
    const lockMaskDir = path.join(tmpRoot, 'lock-masked-readback-fail');
    const { report: lockMaskReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'lock-privacy',
        lockCmd: lockTriggerCmd,
        waitForLockMs: 1500,
        typeDelayMs: 20,
        readbackCmd,
        outDir: lockMaskDir,
      },
      trEnv,
    );
    const lockMask = lockMaskReport.scenarios['lock-privacy'];
    assert.equal(lockMask.classification, 'masked_or_cleared');
    assert.equal(lockMask.staleFrameLeak, false);
    assert.equal(lockMask.postLockInputBlocked, null);
    assert.equal(lockMask.postLockReadbackStatus, 'unavailable_after_lock');
    assert.equal(lockMask.lockPixelsRetained, false);
    await assert.rejects(fs.access(path.join(lockMaskDir, 'lock-after.png')));
    console.log('[PASS] lock-privacy detects real mask/clear and tolerates post-lock readback failure');

    // 5c. Failing --lock-cmd (exit 1) classifies as lock_command_failed, NOT stale_frame_privacy_leak
    mock.resetState({ maskOnLock: true });
    const lockCmdFailDir = path.join(tmpRoot, 'lock-cmd-fail');
    const lockFailMarker = 'LOCK_CMD_SECRET_MARKER_555';
    const { report: lockCmdFailReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'lock-privacy',
        lockCmd: `node -e "console.error('${lockFailMarker}'); process.exit(1)"`,
        waitForLockMs: 500,
        typeDelayMs: 20,
        readbackCmd,
        outDir: lockCmdFailDir,
      },
      trEnv,
    );
    const lockCmdFail = lockCmdFailReport.scenarios['lock-privacy'];
    assert.equal(lockCmdFail.status, 'failed');
    assert.equal(lockCmdFail.classification, 'lock_command_failed');
    assert.equal(lockCmdFail.errorKind, 'lock_cmd_failed');
    assert.notEqual(lockCmdFail.staleFrameLeak, true);
    const lockCmdFailRaw = await fs.readFile(path.join(lockCmdFailDir, 'report.json'), 'utf8');
    assert.equal(lockCmdFailRaw.includes(lockFailMarker), false);
    console.log('[PASS] lock-privacy classifies failing --lock-cmd as lock_command_failed (not privacy leak)');

    // -------------------------------------------------------------------------
    // 6. Mid-run --readback-cmd failure resilience (earlier results preserved)
    // -------------------------------------------------------------------------
    mock.resetState({ failReadbackAfterCalls: 3 });
    const midFailDir = path.join(tmpRoot, 'mid-run-readback-fail');
    const { report: midFailReport } = await runComparison(
      {
        transport: 'tailremote',
        scenario: 'all',
        typeDelayMs: 20,
        text: 'MidFail-01',
        burstText: 'Burst-1',
        readbackCmd,
        outDir: midFailDir,
      },
      trEnv,
    );
    assert.equal(midFailReport.scenarios.typing.status, 'completed');
    assert.equal(midFailReport.scenarios.typing.hostReadbackVerification.exactMatch, true);
    assert.equal(
      midFailReport.scenarios['second-viewer'].observerIsolation,
      'transport_gap_unrestricted_observer',
    );
    const midFailRaw = await fs.readFile(path.join(midFailDir, 'report.json'), 'utf8');
    assert.ok(midFailRaw.includes('"typing"'));
    console.log('[PASS] mid-run readback failure preserves earlier scenario results in report.json');

    // -------------------------------------------------------------------------
    // 7. Error & stderr sanitization on unreachable TR_URL + failing helper
    // -------------------------------------------------------------------------
    const errOutDir = path.join(tmpRoot, 'unreachable-tr');
    const helperMarker = 'HELPER_SECRET_MARKER_777';
    const trSecret = 'SECRET_TOKEN_XYZ';
    let runStdout = '';
    let runStderr = '';
    try {
      const res = await execFileAsync(
        process.execPath,
        [
          COMPARE_SCRIPT,
          '--transport=tailremote',
          '--scenario=typing',
          '--first-frame-timeout-ms=1500',
          `--readback-cmd=node -e "console.error('${helperMarker}'); process.exit(1)"`,
          '--out-dir',
          errOutDir,
        ],
        {
          env: {
            ...process.env,
            TR_URL: `http://127.0.0.1:1/t/${trSecret}`,
          },
        },
      );
      runStdout = res.stdout;
      runStderr = res.stderr;
    } catch (err) {
      runStdout = err.stdout || '';
      runStderr = err.stderr || '';
    }
    const errReportRaw = await fs.readFile(path.join(errOutDir, 'report.json'), 'utf8');
    for (const secret of [trSecret, helperMarker]) {
      assert.equal(runStdout.includes(secret), false, `Secret "${secret}" leaked in stdout`);
      assert.equal(runStderr.includes(secret), false, `Secret "${secret}" leaked in stderr`);
      assert.equal(errReportRaw.includes(secret), false, `Secret "${secret}" leaked in report.json`);
    }
    const errReport = JSON.parse(errReportRaw);
    assert.equal(errReport.scenarios.typing.status, 'failed');
    console.log('[PASS] unreachable TR_URL and failing helper leak zero secrets to stdout/stderr/JSON');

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
