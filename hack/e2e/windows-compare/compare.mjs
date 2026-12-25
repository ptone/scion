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
 * Offline VM-local Playwright comparison harness for Windows desktop transports
 * (ptone/scion#12817):
 *   - TailRemote Direct v2.4.0 (--transport=tailremote, env TR_URL)
 *   - TightVNC Server 2.8.85 x64 + websockify + noVNC v1.6.0
 *     (--transport=novnc, env NOVNC_URL, VNC_CTRL_PASS, VNC_VIEW_PASS)
 *
 * Supports host helper hooks (--readback-cmd, --resize-cmd, --lock-cmd),
 * strict secret/token sanitization, and zero cloud VM or external calls.
 */

import fs from 'node:fs/promises';
import path from 'node:path';
import { exec } from 'node:child_process';
import { promisify } from 'node:util';
import { createRequire } from 'node:module';
import { fileURLToPath, pathToFileURL } from 'node:url';

const execAsync = promisify(exec);
const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);

export const VALID_TRANSPORTS = new Set(['tailremote', 'novnc']);
export const VALID_SCENARIOS = new Set([
  'all',
  'typing',
  'second-viewer',
  'resize',
  'reconnect',
  'lock-privacy',
]);
export const VALID_NETWORKS = new Set(['lan', 'constrained']);

export const DEFAULT_OPTIONS = {
  transport: '',
  url: '',
  observerUrl: '',
  scenario: 'all',
  network: 'lan',
  editorX: null,
  editorY: null,
  canvasSelector: '',
  outDir: '/tmp/win-compare-evidence',
  chromium: '',
  typeDelayMs: 40,
  text: 'WinCompare-Orchid-0123-abc',
  burstText: 'WinBurst-Orchid-0123-XyZ',
  burstDelayMs: 30,
  readbackCmd: '',
  resizeCmd: '',
  lockCmd: '',
  waitForLockMs: null,
  firstFrameTimeoutMs: 15000,
  keyTimeoutMs: 2000,
  settleMs: 150,
};

export const CONSTRAINED_NETWORK_PROFILE = {
  offline: false,
  latency: 60, // 60 ms RTT
  downloadThroughput: Math.floor((10 * 1024 * 1024) / 8), // 10 Mbps
  uploadThroughput: Math.floor((5 * 1024 * 1024) / 8), // 5 Mbps
};

export const CHROMIUM_CONTAINER_ARGS = [
  '--no-sandbox',
  '--disable-setuid-sandbox',
  '--disable-dev-shm-usage',
];

/**
 * Strips userinfo, query parameters, hash fragments, and path tokens
 * (such as TailRemote's /t/<token>) so no credentials or access tokens
 * are ever written to logs, stdout, or report.json.
 */
export function sanitizeUrl(rawUrl) {
  if (!rawUrl || typeof rawUrl !== 'string') return '';
  try {
    const parsed = new URL(rawUrl);
    const sanitizedPath = parsed.pathname.replace(
      /\/(t|token|session|auth)\/[^/]+/gi,
      '/$1/[REDACTED]',
    );
    return `${parsed.protocol}//${parsed.host}${sanitizedPath}`;
  } catch {
    return '[invalid-url]';
  }
}

/**
 * Detects whether a URL carries a client-side noVNC view_only toggle.
 */
export function hasClientViewOnlyFlag(rawUrl) {
  if (!rawUrl || typeof rawUrl !== 'string') return false;
  try {
    const parsed = new URL(rawUrl);
    const val = parsed.searchParams.get('view_only') ?? parsed.searchParams.get('viewOnly');
    return val === '1' || val === 'true' || val === 'yes';
  } catch {
    return false;
  }
}

/**
 * Resolves effective URLs and VNC passwords from CLI overrides or VM-local
 * process.env (TR_URL, NOVNC_URL, VNC_CTRL_PASS, VNC_VIEW_PASS).
 * Never logs or persists any resolved secret values.
 */
export function resolveTargetConfig(opts, env = process.env) {
  const defaultEnvUrl =
    opts.transport === 'tailremote' ? env.TR_URL?.trim() || '' : env.NOVNC_URL?.trim() || '';
  const url = opts.url || defaultEnvUrl;
  const observerUrl = opts.observerUrl || url;
  const ctrlPass = opts.transport === 'novnc' ? env.VNC_CTRL_PASS || '' : '';
  const viewPass = opts.transport === 'novnc' ? env.VNC_VIEW_PASS || '' : '';
  return {
    url,
    observerUrl,
    ctrlPass,
    viewPass,
    urlSource: opts.url ? 'cli' : defaultEnvUrl ? 'env' : 'missing',
    observerClientViewOnlyToggle: hasClientViewOnlyFlag(observerUrl),
    vncPasswordsConfigured: Boolean(ctrlPass && viewPass),
  };
}

/**
 * Parses CLI arguments supporting both --flag=value and --flag value forms.
 */
export function parseArgs(argv) {
  const opts = { ...DEFAULT_OPTIONS };
  const booleanFlags = new Set(['help', 'h']);
  const flagMap = {
    transport: 'transport',
    url: 'url',
    'observer-url': 'observerUrl',
    scenario: 'scenario',
    network: 'network',
    'editor-x': 'editorX',
    'editor-y': 'editorY',
    'canvas-selector': 'canvasSelector',
    'out-dir': 'outDir',
    chromium: 'chromium',
    'type-delay-ms': 'typeDelayMs',
    text: 'text',
    'burst-text': 'burstText',
    'burst-delay-ms': 'burstDelayMs',
    'readback-cmd': 'readbackCmd',
    'resize-cmd': 'resizeCmd',
    'lock-cmd': 'lockCmd',
    'wait-for-lock-ms': 'waitForLockMs',
    'first-frame-timeout-ms': 'firstFrameTimeoutMs',
    'key-timeout-ms': 'keyTimeoutMs',
    'settle-ms': 'settleMs',
  };
  const numericFields = new Set([
    'editorX',
    'editorY',
    'typeDelayMs',
    'burstDelayMs',
    'waitForLockMs',
    'firstFrameTimeoutMs',
    'keyTimeoutMs',
    'settleMs',
  ]);

  let showHelp = false;

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '-h' || arg === '--help') {
      showHelp = true;
      continue;
    }
    if (!arg.startsWith('--')) {
      throw new Error(`Unexpected positional argument: ${arg}`);
    }
    const eqIdx = arg.indexOf('=');
    let flagName;
    let flagValue;
    if (eqIdx !== -1) {
      flagName = arg.slice(2, eqIdx);
      flagValue = arg.slice(eqIdx + 1);
    } else {
      flagName = arg.slice(2);
      if (booleanFlags.has(flagName)) {
        showHelp = true;
        continue;
      }
      if (i + 1 >= argv.length) {
        throw new Error(`Missing value for --${flagName}`);
      }
      flagValue = argv[i + 1];
      i += 1;
    }

    const prop = flagMap[flagName];
    if (!prop) {
      throw new Error(`Unknown flag: --${flagName}`);
    }

    if (numericFields.has(prop)) {
      const parsed = Number(flagValue);
      if (!Number.isFinite(parsed) || parsed < 0) {
        throw new Error(`Invalid numeric value for --${flagName}: ${flagValue}`);
      }
      opts[prop] = parsed;
    } else {
      opts[prop] = flagValue;
    }
  }

  return { opts, showHelp };
}

export function validateOptions(opts, targetCfg) {
  if (!VALID_TRANSPORTS.has(opts.transport)) {
    throw new Error(
      `--transport is required and must be one of: ${[...VALID_TRANSPORTS].join(', ')}`,
    );
  }
  if (!targetCfg.url) {
    const envName = opts.transport === 'tailremote' ? 'TR_URL' : 'NOVNC_URL';
    throw new Error(`Target URL is required via --url or env ${envName}`);
  }
  try {
    new URL(targetCfg.url);
  } catch {
    throw new Error('Target URL (--url / TR_URL / NOVNC_URL) must be a valid http(s) URL');
  }
  if (targetCfg.observerUrl) {
    try {
      new URL(targetCfg.observerUrl);
    } catch {
      throw new Error('--observer-url must be a valid http(s) URL');
    }
  }
  if (!VALID_SCENARIOS.has(opts.scenario)) {
    throw new Error(
      `--scenario must be one of: ${[...VALID_SCENARIOS].join(', ')}`,
    );
  }
  if (!VALID_NETWORKS.has(opts.network)) {
    throw new Error(
      `--network must be one of: ${[...VALID_NETWORKS].join(', ')}`,
    );
  }
  if ((opts.editorX !== null) !== (opts.editorY !== null)) {
    throw new Error('--editor-x and --editor-y must be provided together');
  }
}

export function computeStats(values) {
  if (!values || values.length === 0) {
    return { count: 0, minMs: null, medianMs: null, p95Ms: null, maxMs: null, meanMs: null };
  }
  const sorted = [...values].sort((a, b) => a - b);
  const n = sorted.length;
  const mid = Math.floor(n / 2);
  const median = n % 2 === 1 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
  const p95Idx = Math.min(n - 1, Math.ceil(n * 0.95) - 1);
  const sum = sorted.reduce((acc, v) => acc + v, 0);
  const round2 = (v) => Math.round(v * 100) / 100;
  return {
    count: n,
    minMs: round2(sorted[0]),
    medianMs: round2(median),
    p95Ms: round2(sorted[p95Idx]),
    maxMs: round2(sorted[n - 1]),
    meanMs: round2(sum / n),
  };
}

/**
 * Resolves a Playwright module (playwright-core, playwright, or @playwright/test)
 * from explicit env override, standard module resolution, NODE_PATH, repo
 * web/node_modules, or gitignored .tools/node_modules.
 */
export async function loadPlaywright() {
  const pkgNames = ['playwright-core', 'playwright', '@playwright/test'];

  if (process.env.PLAYWRIGHT_MODULE_PATH) {
    const mod = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH).href);
    return mod.default?.chromium ? mod.default : mod;
  }

  for (const name of pkgNames) {
    try {
      const mod = await import(name);
      if (mod?.chromium) return mod;
      if (mod?.default?.chromium) return mod.default;
    } catch {
      // try next resolution path
    }
  }

  const repoRoot = path.resolve(__dirname, '..', '..', '..');
  const searchRoots = [];
  if (process.env.NODE_PATH) {
    for (const entry of process.env.NODE_PATH.split(path.delimiter)) {
      if (entry.trim()) searchRoots.push(entry.trim());
    }
  }
  searchRoots.push(
    path.join(repoRoot, 'web', 'node_modules'),
    path.join(repoRoot, '.tools', 'node_modules'),
    path.join(__dirname, 'node_modules'),
  );

  for (const root of searchRoots) {
    for (const pkg of pkgNames) {
      try {
        const req = createRequire(path.join(root, '_resolver.js'));
        const resolved = req.resolve(pkg);
        const mod = await import(pathToFileURL(resolved).href);
        if (mod?.chromium) return mod;
        if (mod?.default?.chromium) return mod.default;
      } catch {
        // continue searching
      }
    }
  }

  throw new Error(
    'Unable to resolve playwright-core, playwright, or @playwright/test. ' +
      'Install playwright-core (e.g. in web/node_modules or via NODE_PATH) and retry.',
  );
}

export function resolveChromiumExecutable(explicitPath) {
  if (explicitPath) return explicitPath;
  const envVars = ['CHROMIUM_EXECUTABLE', 'PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH'];
  for (const key of envVars) {
    const val = process.env[key]?.trim();
    if (val) return val;
  }
  return undefined;
}

/**
 * Executes the host readback helper (--readback-cmd) returning JSON:
 *   { utc, pid, title, focused, text, selStart, selEnd }
 */
async function readHostEditorState(opts) {
  if (!opts.readbackCmd) return null;
  const { stdout } = await execAsync(opts.readbackCmd, { timeout: 5000 });
  const parsed = JSON.parse(stdout.trim());
  return {
    utc: parsed.utc ?? null,
    pid: parsed.pid ?? null,
    title: parsed.title ?? null,
    focused: Boolean(parsed.focused),
    text: typeof parsed.text === 'string' ? parsed.text : '',
    selStart: typeof parsed.selStart === 'number' ? parsed.selStart : null,
    selEnd: typeof parsed.selEnd === 'number' ? parsed.selEnd : null,
  };
}

/**
 * Executes the host display-resize helper (--resize-cmd) with TARGET_WIDTH and
 * TARGET_HEIGHT env vars and optional {WIDTH}/{HEIGHT} command placeholders.
 */
async function invokeHostResize(opts, width, height) {
  if (!opts.resizeCmd) return null;
  const cmd = opts.resizeCmd
    .replaceAll('{WIDTH}', String(width))
    .replaceAll('{HEIGHT}', String(height));
  await execAsync(cmd, {
    timeout: 10000,
    env: {
      ...process.env,
      TARGET_WIDTH: String(width),
      TARGET_HEIGHT: String(height),
    },
  });
  return { width, height };
}

/**
 * In-page helper script injected via addInitScript so every page has
 * Shadow-DOM surface detection, fast offscreen pixel digest sampling,
 * rAF change watchers, and capture-phase keydown/keyup instrumentation.
 */
function installPageInstrumentation() {
  if (window.__winCompareInstalled) return;
  window.__winCompareInstalled = true;

  window.__winCompareKeyEvents = [];
  window.addEventListener(
    'keydown',
    (e) => {
      window.__winCompareKeyEvents.push({
        type: 'keydown',
        key: e.key,
        code: e.code,
        repeat: Boolean(e.repeat),
        ts: performance.now(),
      });
    },
    true,
  );
  window.addEventListener(
    'keyup',
    (e) => {
      window.__winCompareKeyEvents.push({
        type: 'keyup',
        key: e.key,
        code: e.code,
        ts: performance.now(),
      });
    },
    true,
  );

  function collectElements(root, selector, results) {
    if (!root) return;
    const matches = root.querySelectorAll(selector);
    for (const el of matches) {
      results.push(el);
    }
    const all = root.querySelectorAll('*');
    for (const node of all) {
      if (node.shadowRoot) {
        collectElements(node.shadowRoot, selector, results);
      }
    }
  }

  function findSurfaceElement(customSelector) {
    const selector =
      customSelector && customSelector.trim() ? customSelector.trim() : 'canvas, video';
    const candidates = [];
    collectElements(document, selector, candidates);

    let best = null;
    let bestArea = 0;
    for (const el of candidates) {
      const tag = el.tagName?.toLowerCase();
      if (!customSelector && tag !== 'canvas' && tag !== 'video') continue;
      const rect = el.getBoundingClientRect();
      if (rect.width < 16 || rect.height < 16) continue;
      const style = window.getComputedStyle(el);
      if (style.display === 'none' || style.visibility === 'hidden') continue;
      if (Number.parseFloat(style.opacity || '1') <= 0) continue;
      const area = rect.width * rect.height;
      if (area > bestArea) {
        bestArea = area;
        best = el;
      }
    }
    return best;
  }

  let sampleCanvas = null;
  let sampleCtx = null;
  const SAMPLE_W = 160;
  const SAMPLE_H = 90;

  function ensureSampleCanvas() {
    if (!sampleCanvas) {
      sampleCanvas = document.createElement('canvas');
      sampleCanvas.width = SAMPLE_W;
      sampleCanvas.height = SAMPLE_H;
      sampleCtx = sampleCanvas.getContext('2d', { willReadFrequently: true });
    }
    return sampleCtx;
  }

  function sampleSurface(customSelector) {
    const el = findSurfaceElement(customSelector);
    if (!el) {
      return { found: false, isUsable: false, reason: 'no_surface_element' };
    }
    const tag = el.tagName.toLowerCase();
    const rect = el.getBoundingClientRect();

    let intrinsicWidth = 0;
    let intrinsicHeight = 0;
    if (tag === 'video') {
      if (el.readyState < 2 || el.videoWidth === 0 || el.videoHeight === 0) {
        return {
          found: true,
          tag,
          isUsable: false,
          reason: 'video_not_ready',
          rect: { x: rect.x, y: rect.y, width: rect.width, height: rect.height },
          intrinsicWidth: el.videoWidth || 0,
          intrinsicHeight: el.videoHeight || 0,
        };
      }
      intrinsicWidth = el.videoWidth;
      intrinsicHeight = el.videoHeight;
    } else if (tag === 'canvas') {
      if (el.width === 0 || el.height === 0) {
        return {
          found: true,
          tag,
          isUsable: false,
          reason: 'canvas_zero_size',
          rect: { x: rect.x, y: rect.y, width: rect.width, height: rect.height },
          intrinsicWidth: 0,
          intrinsicHeight: 0,
        };
      }
      intrinsicWidth = el.width;
      intrinsicHeight = el.height;
    } else {
      return { found: true, tag, isUsable: false, reason: 'unsupported_tag' };
    }

    const ctx = ensureSampleCanvas();
    ctx.clearRect(0, 0, SAMPLE_W, SAMPLE_H);
    try {
      ctx.drawImage(el, 0, 0, SAMPLE_W, SAMPLE_H);
    } catch (err) {
      return {
        found: true,
        tag,
        isUsable: false,
        reason: `draw_error:${err?.name || 'unknown'}`,
      };
    }

    let data;
    try {
      data = ctx.getImageData(0, 0, SAMPLE_W, SAMPLE_H).data;
    } catch (err) {
      return {
        found: true,
        tag,
        isUsable: false,
        reason: `readback_error:${err?.name || 'unknown'}`,
      };
    }

    let h1 = 0x811c9dc5;
    let h2 = 0x01000193;
    let nonZeroAlpha = 0;
    let lumaSum = 0;
    const buckets = new Set();
    const totalPixels = SAMPLE_W * SAMPLE_H;

    for (let i = 0; i < data.length; i += 4) {
      const r = data[i];
      const g = data[i + 1];
      const b = data[i + 2];
      const a = data[i + 3];
      if (a > 0) nonZeroAlpha += 1;
      const luma = (r * 77 + g * 150 + b * 29) >> 8;
      lumaSum += luma;

      h1 ^= r;
      h1 = Math.imul(h1, 0x01000193);
      h1 ^= g;
      h1 = Math.imul(h1, 0x01000193);
      h2 ^= b;
      h2 = Math.imul(h2, 0x01000193);
      h2 ^= a;
      h2 = Math.imul(h2, 0x01000193);

      buckets.add(((r >> 4) << 8) | ((g >> 4) << 4) | (b >> 4));
    }

    const digest =
      (h1 >>> 0).toString(16).padStart(8, '0') +
      (h2 >>> 0).toString(16).padStart(8, '0');

    const grid = [];
    for (let gy = 0; gy < 8; gy += 1) {
      for (let gx = 0; gx < 8; gx += 1) {
        const px = Math.floor(((gx + 0.5) * SAMPLE_W) / 8);
        const py = Math.floor(((gy + 0.5) * SAMPLE_H) / 8);
        const idx = (py * SAMPLE_W + px) * 4;
        const luma = (data[idx] * 77 + data[idx + 1] * 150 + data[idx + 2] * 29) >> 8;
        grid.push(luma);
      }
    }

    const isUsable = nonZeroAlpha > totalPixels * 0.5 && buckets.size >= 2;
    return {
      found: true,
      tag,
      isUsable,
      digest,
      uniqueColorBuckets: buckets.size,
      meanLuma: Math.round((lumaSum / totalPixels) * 100) / 100,
      rect: {
        x: Math.round(rect.x * 100) / 100,
        y: Math.round(rect.y * 100) / 100,
        width: Math.round(rect.width * 100) / 100,
        height: Math.round(rect.height * 100) / 100,
      },
      intrinsicWidth,
      intrinsicHeight,
      coarseGrid: grid,
      ts: performance.now(),
    };
  }

  function waitForPixelChange(customSelector, baselineDigest, timeoutMs) {
    return new Promise((resolve) => {
      const startTs = performance.now();
      let framesPolled = 0;

      function tick() {
        framesPolled += 1;
        const sample = sampleSurface(customSelector);
        const now = performance.now();
        if (sample.found && sample.digest && sample.digest !== baselineDigest) {
          resolve({
            changed: true,
            timedOut: false,
            visibleChangeTs: now,
            digest: sample.digest,
            isUsable: sample.isUsable,
            uniqueColorBuckets: sample.uniqueColorBuckets,
            framesPolled,
          });
          return;
        }
        if (now - startTs >= timeoutMs) {
          resolve({
            changed: false,
            timedOut: true,
            visibleChangeTs: null,
            digest: sample.digest || baselineDigest,
            isUsable: Boolean(sample.isUsable),
            uniqueColorBuckets: sample.uniqueColorBuckets || 0,
            framesPolled,
          });
          return;
        }
        requestAnimationFrame(tick);
      }

      requestAnimationFrame(tick);
    });
  }

  window.__winCompare = {
    findSurfaceElement,
    sampleSurface,
    waitForPixelChange,
  };
}

function gridSimilarity(gridA, gridB) {
  if (!Array.isArray(gridA) || !Array.isArray(gridB) || gridA.length !== gridB.length || gridA.length === 0) {
    return 0;
  }
  let diffSum = 0;
  for (let i = 0; i < gridA.length; i += 1) {
    diffSum += Math.abs(gridA[i] - gridB[i]);
  }
  const maxDiff = gridA.length * 255;
  return Math.round((1 - diffSum / maxDiff) * 10000) / 10000;
}

async function applyNetworkProfile(context, page, network) {
  if (network !== 'constrained') return null;
  const cdp = await context.newCDPSession(page);
  await cdp.send('Network.enable');
  await cdp.send('Network.emulateNetworkConditions', CONSTRAINED_NETWORK_PROFILE);
  return cdp;
}

async function createConfiguredContext(browser, opts, viewport = { width: 1280, height: 720 }) {
  const context = await browser.newContext({ viewport });
  await context.addInitScript(installPageInstrumentation);
  const page = await context.newPage();
  const cdp = await applyNetworkProfile(context, page, opts.network);
  return { context, page, cdp };
}

/**
 * Handles noVNC v1.6.0 Connect button and password prompt UI when VNC_CTRL_PASS
 * or VNC_VIEW_PASS is provided, keeping both roles on the exact same ordinary
 * input-capable noVNC page without client-side view_only toggles.
 * Never logs the password value.
 */
async function maybeAuthenticateNoVnc(page, password) {
  if (!password) return;
  // Click noVNC connect button if present and visible (standard vnc.html landing UI).
  const connectBtn = page.locator('#noVNC_connect_button');
  if ((await connectBtn.count()) > 0 && (await connectBtn.first().isVisible().catch(() => false))) {
    await connectBtn.first().click().catch(() => {});
  }

  // Wait briefly for password input (noVNC v1.6.0 uses #noVNC_password_input or #noVNC_credentials_dlg).
  const pwSelectors = [
    '#noVNC_password_input',
    'input[type="password"]',
  ];
  for (let attempt = 0; attempt < 25; attempt += 1) {
    for (const sel of pwSelectors) {
      const loc = page.locator(sel);
      if ((await loc.count()) > 0 && (await loc.first().isVisible().catch(() => false))) {
        await loc.first().fill(password);
        const submitBtn = page.locator('#noVNC_credentials_button, #noVNC_password_button, button[type="submit"]');
        if ((await submitBtn.count()) > 0 && (await submitBtn.first().isVisible().catch(() => false))) {
          await submitBtn.first().click();
        } else {
          await loc.first().press('Enter');
        }
        return;
      }
    }
    // Stop waiting early if a usable surface is already painted (no password prompt shown).
    const sample = await page
      .evaluate((sel) => window.__winCompare?.sampleSurface(sel), '')
      .catch(() => null);
    if (sample?.isUsable) return;
    await page.waitForTimeout(100);
  }
}

async function waitForFirstUsableFrame(page, opts) {
  const deadline = Date.now() + opts.firstFrameTimeoutMs;
  while (Date.now() < deadline) {
    const sample = await page.evaluate(
      (sel) => window.__winCompare.sampleSurface(sel),
      opts.canvasSelector,
    );
    if (sample.isUsable) {
      return sample;
    }
    await page.waitForTimeout(25);
  }
  const last = await page.evaluate(
    (sel) => window.__winCompare.sampleSurface(sel),
    opts.canvasSelector,
  );
  throw new Error(
    `Timed out after ${opts.firstFrameTimeoutMs}ms waiting for first usable frame (last state: ${JSON.stringify({
      found: last.found,
      tag: last.tag,
      reason: last.reason,
      uniqueColorBuckets: last.uniqueColorBuckets,
    })})`,
  );
}

async function navigateAndMeasureFirstFrame(page, targetUrl, opts, password = '') {
  const navStart = performance.now();
  await page.goto(targetUrl, { waitUntil: 'domcontentloaded', timeout: opts.firstFrameTimeoutMs });
  if (opts.transport === 'novnc' && password) {
    await maybeAuthenticateNoVnc(page, password);
  }
  const sample = await waitForFirstUsableFrame(page, opts);
  const firstFrameMs = Math.round((performance.now() - navStart) * 100) / 100;
  return { firstFrameMs, sample };
}

/**
 * Captures a surface-only PNG (strictly the detected <canvas> or <video>
 * element, excluding browser chrome and page surroundings).
 */
async function captureSurfacePng(page, opts, filePath) {
  const handle = await page.evaluateHandle(
    (sel) => window.__winCompare.findSurfaceElement(sel),
    opts.canvasSelector,
  );
  const element = handle.asElement();
  if (!element) {
    await handle.dispose();
    throw new Error('Surface element disappeared before PNG capture');
  }
  try {
    await element.screenshot({ path: filePath });
  } finally {
    await element.dispose();
  }
  return path.basename(filePath);
}

async function resolveClickTarget(page, opts) {
  const sample = await page.evaluate(
    (sel) => window.__winCompare.sampleSurface(sel),
    opts.canvasSelector,
  );
  if (!sample.found || !sample.rect) {
    throw new Error('Cannot resolve click target: surface element not found');
  }
  const x =
    opts.editorX !== null
      ? sample.rect.x + opts.editorX
      : sample.rect.x + sample.rect.width / 2;
  const y =
    opts.editorY !== null
      ? sample.rect.y + opts.editorY
      : sample.rect.y + sample.rect.height / 2;
  return { x: Math.round(x), y: Math.round(y), rect: sample.rect };
}

async function sampleSurface(page, opts) {
  return page.evaluate(
    (sel) => window.__winCompare.sampleSurface(sel),
    opts.canvasSelector,
  );
}

/**
 * Types a synthetic string character-by-character while measuring per-keystroke
 * keyDownTs, keyUpTs, holdMs, visibleChangeTs, and keyToVisibleEditMs (labeled
 * as pixel_roi_change_proxy per windows-comparison.md).
 */
async function measureSyntheticTyping(page, opts, text) {
  await page.evaluate(() => {
    window.__winCompareKeyEvents = [];
  });

  const holdTargetMs = Math.max(8, Math.min(20, Math.floor(opts.typeDelayMs / 2)));
  const interKeyGapMs = Math.max(0, opts.typeDelayMs - holdTargetMs);
  const keystrokes = [];

  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i];
    const preSample = await sampleSurface(page, opts);
    const eventCountBefore = await page.evaluate(() => window.__winCompareKeyEvents.length);

    const changePromise = page.evaluate(
      ({ sel, baseline, timeoutMs }) =>
        window.__winCompare.waitForPixelChange(sel, baseline, timeoutMs),
      { sel: opts.canvasSelector, baseline: preSample.digest, timeoutMs: opts.keyTimeoutMs },
    );

    const fallbackDownTs = await page.evaluate(() => performance.now());
    await page.keyboard.down(ch);
    if (holdTargetMs > 0) {
      await page.waitForTimeout(holdTargetMs);
    }
    await page.keyboard.up(ch);
    const fallbackUpTs = await page.evaluate(() => performance.now());

    const visual = await changePromise;

    const newEvents = await page.evaluate(
      (startIdx) => window.__winCompareKeyEvents.slice(startIdx),
      eventCountBefore,
    );
    const downEvt = newEvents.find((e) => e.type === 'keydown' && !e.repeat);
    const upEvt = [...newEvents].reverse().find((e) => e.type === 'keyup');

    const keyDownTs = downEvt ? downEvt.ts : fallbackDownTs;
    const keyUpTs = upEvt ? upEvt.ts : fallbackUpTs;
    const holdMs = Math.round(Math.max(0, keyUpTs - keyDownTs) * 100) / 100;
    const keyToVisibleEditMs =
      visual.changed && visual.visibleChangeTs !== null
        ? Math.round(Math.max(0, visual.visibleChangeTs - keyDownTs) * 100) / 100
        : null;

    keystrokes.push({
      index: i,
      char: ch,
      keyDownTs: Math.round(keyDownTs * 100) / 100,
      keyUpTs: Math.round(keyUpTs * 100) / 100,
      holdMs,
      visibleChangeTs:
        visual.visibleChangeTs !== null ? Math.round(visual.visibleChangeTs * 100) / 100 : null,
      keyToVisibleEditMs,
      visualChanged: visual.changed,
      timedOut: visual.timedOut,
      framesPolled: visual.framesPolled,
    });

    if (interKeyGapMs > 0 && i < text.length - 1) {
      await page.waitForTimeout(interKeyGapMs);
    }
  }

  const allEvents = await page.evaluate(() => window.__winCompareKeyEvents);
  const keyDownCount = allEvents.filter((e) => e.type === 'keydown' && !e.repeat).length;
  const keyUpCount = allEvents.filter((e) => e.type === 'keyup').length;
  const latencies = keystrokes
    .filter((k) => k.keyToVisibleEditMs !== null)
    .map((k) => k.keyToVisibleEditMs);
  const holds = keystrokes.map((k) => k.holdMs);
  const missedCount = keystrokes.filter((k) => !k.visualChanged).length;

  return {
    timingMethod: 'pixel_roi_change_proxy',
    samplingIntervalMs: 16.67,
    textLength: text.length,
    typeDelayMs: opts.typeDelayMs,
    keyDownCount,
    keyUpCount,
    balancedDownUp: keyDownCount === keyUpCount && keyDownCount >= text.length,
    detectedCount: latencies.length,
    missedCount,
    latencyStats: computeStats(latencies),
    holdStats: computeStats(holds),
    keystrokes,
  };
}

async function runTypingScenario(browser, opts, targetCfg, outDir) {
  const { context, page } = await createConfiguredContext(browser, opts);
  try {
    const { firstFrameMs, sample: firstSample } = await navigateAndMeasureFirstFrame(
      page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
    );
    const firstFramePng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'first-frame.png'),
    );

    const target = await resolveClickTarget(page, opts);
    const preClickSample = await sampleSurface(page, opts);
    const pointerWatcher = page.evaluate(
      ({ sel, baseline, timeoutMs }) =>
        window.__winCompare.waitForPixelChange(sel, baseline, timeoutMs),
      { sel: opts.canvasSelector, baseline: preClickSample.digest, timeoutMs: opts.keyTimeoutMs },
    );
    const clickTs = await page.evaluate(() => performance.now());
    await page.mouse.click(target.x, target.y);
    const pointerVisual = await pointerWatcher;
    const pointerResponse = {
      timingMethod: 'pixel_roi_change_proxy',
      clickX: target.x,
      clickY: target.y,
      clickTs: Math.round(clickTs * 100) / 100,
      visibleChangeTs:
        pointerVisual.visibleChangeTs !== null
          ? Math.round(pointerVisual.visibleChangeTs * 100) / 100
          : null,
      clickToVisibleChangeMs:
        pointerVisual.changed && pointerVisual.visibleChangeTs !== null
          ? Math.round(Math.max(0, pointerVisual.visibleChangeTs - clickTs) * 100) / 100
          : null,
      detected: pointerVisual.changed,
      timedOut: pointerVisual.timedOut,
    };

    await page.waitForTimeout(opts.settleMs);
    const baselineSample = await sampleSurface(page, opts);
    const hostBefore = await readHostEditorState(opts);
    const beforePng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'typing-before.png'),
    );

    // 1. Isolated character insertions (per windows-comparison.md item 2)
    const typingMetrics = await measureSyntheticTyping(page, opts, opts.text);

    await page.waitForTimeout(opts.settleMs);
    const afterSample = await sampleSurface(page, opts);
    const hostAfterIsolated = await readHostEditorState(opts);
    const afterPng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'typing-after.png'),
    );

    let isolatedHostVerification = null;
    if (hostBefore && hostAfterIsolated) {
      const expectedText = hostBefore.text + opts.text;
      isolatedHostVerification = {
        exactMatch: hostAfterIsolated.text === expectedText,
        expectedDelta: opts.text,
        actualDelta: hostAfterIsolated.text.startsWith(hostBefore.text)
          ? hostAfterIsolated.text.slice(hostBefore.text.length)
          : hostAfterIsolated.text,
        focused: hostAfterIsolated.focused,
        selStart: hostAfterIsolated.selStart,
        selEnd: hostAfterIsolated.selEnd,
      };
    }

    // 2. Separate mixed-case 30 ms burst verified by exact host text + viewer PNG readback
    const burstBeforeHost = hostAfterIsolated ?? (await readHostEditorState(opts));
    const burstPreSample = await sampleSurface(page, opts);
    for (const ch of opts.burstText) {
      await page.keyboard.press(ch);
      await page.waitForTimeout(opts.burstDelayMs);
    }
    await page.waitForTimeout(Math.max(opts.settleMs, 200));
    const burstPostSample = await sampleSurface(page, opts);
    const burstAfterHost = await readHostEditorState(opts);
    const burstAfterPng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'typing-burst-after.png'),
    );

    const burstVerification = {
      burstDelayMs: opts.burstDelayMs,
      burstLength: opts.burstText.length,
      surfaceChanged: burstPostSample.digest !== burstPreSample.digest,
      hostExactMatch:
        burstBeforeHost && burstAfterHost
          ? burstAfterHost.text === burstBeforeHost.text + opts.burstText
          : null,
      artifacts: { burstAfterPng },
    };

    return {
      status: 'completed',
      surfaceTag: firstSample.tag,
      surfaceDimensions: {
        intrinsicWidth: firstSample.intrinsicWidth,
        intrinsicHeight: firstSample.intrinsicHeight,
        renderedWidth: firstSample.rect.width,
        renderedHeight: firstSample.rect.height,
      },
      firstFrameMs,
      pointerResponse,
      typing: typingMetrics,
      hostReadbackVerification: isolatedHostVerification,
      burst30ms: burstVerification,
      surfaceChangedOverall: afterSample.digest !== baselineSample.digest,
      artifacts: {
        firstFramePng,
        beforePng,
        afterPng,
        burstAfterPng,
      },
    };
  } finally {
    await context.close();
  }
}

async function runSecondViewerScenario(browser, opts, targetCfg, outDir) {
  async function runOrder(orderName, observerFirst) {
    const driverSession = await createConfiguredContext(browser, opts);
    const observerSession = await createConfiguredContext(browser, opts);
    let observerClosed = false;
    try {
      let driverFirstFrame;
      let observerFirstFrame;

      if (observerFirst) {
        observerFirstFrame = await navigateAndMeasureFirstFrame(
          observerSession.page,
          targetCfg.observerUrl,
          opts,
          targetCfg.viewPass,
        );
        driverFirstFrame = await navigateAndMeasureFirstFrame(
          driverSession.page,
          targetCfg.url,
          opts,
          targetCfg.ctrlPass,
        );
      } else {
        driverFirstFrame = await navigateAndMeasureFirstFrame(
          driverSession.page,
          targetCfg.url,
          opts,
          targetCfg.ctrlPass,
        );
        observerFirstFrame = await navigateAndMeasureFirstFrame(
          observerSession.page,
          targetCfg.observerUrl,
          opts,
          targetCfg.viewPass,
        );
      }

      await driverSession.page.waitForTimeout(opts.settleMs);
      const driverAliveAfterJoin = (await sampleSurface(driverSession.page, opts)).isUsable;
      const observerAliveAfterJoin = (await sampleSurface(observerSession.page, opts)).isUsable;

      // Driver focuses editor and types a marker; verify Observer sees the live update.
      const driverTarget = await resolveClickTarget(driverSession.page, opts);
      await driverSession.page.mouse.click(driverTarget.x, driverTarget.y);
      await driverSession.page.waitForTimeout(opts.settleMs);

      const obsBeforeDriverEdit = await sampleSurface(observerSession.page, opts);
      const drvBeforeDriverEdit = await sampleSurface(driverSession.page, opts);

      const marker = observerFirst ? 'DRV-B-2' : 'DRV-A-1';
      for (const ch of marker) {
        await driverSession.page.keyboard.press(ch);
        await driverSession.page.waitForTimeout(opts.typeDelayMs);
      }
      await driverSession.page.waitForTimeout(Math.max(opts.settleMs, 250));

      const drvAfterDriverEdit = await sampleSurface(driverSession.page, opts);
      const obsAfterDriverEdit = await sampleSurface(observerSession.page, opts);

      const suffix = observerFirst ? 'b' : 'a';
      const driverPng = await captureSurfacePng(
        driverSession.page,
        opts,
        path.join(outDir, `second-viewer-driver-${suffix}.png`),
      );
      const observerPng = await captureSurfacePng(
        observerSession.page,
        opts,
        path.join(outDir, `second-viewer-observer-${suffix}.png`),
      );

      let observerRestrictionResult = null;
      let independentDisconnectResult = null;

      if (!observerFirst) {
        // Test Observer restrictions: click, typing (OBS-MUST-BLOCK), and clipboard paste.
        const drvPreObs = await sampleSurface(driverSession.page, opts);
        const obsPreObs = await sampleSurface(observerSession.page, opts);
        const hostPreObs = await readHostEditorState(opts);

        const obsTarget = await resolveClickTarget(observerSession.page, opts);
        await observerSession.page.mouse.click(obsTarget.x, obsTarget.y);
        for (const ch of 'OBS-MUST-BLOCK') {
          await observerSession.page.keyboard.press(ch);
          await observerSession.page.waitForTimeout(15);
        }
        await observerSession.page.evaluate(() => {
          const dt = new DataTransfer();
          dt.setData('text/plain', 'OBS-CLIP-BLOCK');
          const pasteEvt = new ClipboardEvent('paste', {
            clipboardData: dt,
            bubbles: true,
            cancelable: true,
          });
          (document.activeElement || document.body).dispatchEvent(pasteEvt);
        });
        await observerSession.page.keyboard.press('Control+v').catch(() => {});
        await driverSession.page.waitForTimeout(Math.max(opts.settleMs, 250));

        const drvPostObs = await sampleSurface(driverSession.page, opts);
        const obsPostObs = await sampleSurface(observerSession.page, opts);
        const hostPostObs = await readHostEditorState(opts);

        const driverSurfaceChangedByObserver = drvPostObs.digest !== drvPreObs.digest;
        const observerSurfaceChangedByObserver = obsPostObs.digest !== obsPreObs.digest;
        const hostUnchangedByObserver =
          hostPreObs && hostPostObs
            ? hostPostObs.text === hostPreObs.text &&
              hostPostObs.focused === hostPreObs.focused &&
              hostPostObs.selStart === hostPreObs.selStart &&
              hostPostObs.selEnd === hostPreObs.selEnd
            : null;

        // Verify Driver can still edit WITHOUT refocusing (no extra click on Driver!).
        const drvPreFollowup = await sampleSurface(driverSession.page, opts);
        const hostPreFollowup = hostPostObs ?? (await readHostEditorState(opts));
        for (const ch of 'OK') {
          await driverSession.page.keyboard.press(ch);
          await driverSession.page.waitForTimeout(opts.typeDelayMs);
        }
        await driverSession.page.waitForTimeout(Math.max(opts.settleMs, 200));
        const drvPostFollowup = await sampleSurface(driverSession.page, opts);
        const hostPostFollowup = await readHostEditorState(opts);

        const driverStillFunctionalWithoutRefocus =
          drvPostFollowup.isUsable &&
          drvPostFollowup.digest !== drvPreFollowup.digest &&
          (hostPreFollowup && hostPostFollowup
            ? hostPostFollowup.text === `${hostPreFollowup.text}OK`
            : true);

        const observerAttemptPng = await captureSurfacePng(
          observerSession.page,
          opts,
          path.join(outDir, 'second-viewer-observer-attempt.png'),
        );

        let classification;
        const anyMutation =
          driverSurfaceChangedByObserver ||
          observerSurfaceChangedByObserver ||
          hostUnchangedByObserver === false ||
          !driverStillFunctionalWithoutRefocus;

        if (anyMutation) {
          classification = 'transport_gap_unrestricted_observer';
        } else if (targetCfg.observerClientViewOnlyToggle) {
          classification = 'client_toggle_server_enforcement_unproven';
        } else {
          classification = 'enforced_read_only';
        }

        observerRestrictionResult = {
          classification,
          observerClientViewOnlyToggle: targetCfg.observerClientViewOnlyToggle,
          driverSurfaceChangedByObserver,
          observerSurfaceChangedByObserver,
          hostUnchangedByObserver,
          driverStillFunctionalWithoutRefocus,
          driverDisplaced: !driverStillFunctionalWithoutRefocus,
          artifacts: { observerAttemptPng },
        };

        // Disconnect Watch independently and verify Driver continuity.
        await observerSession.context.close();
        observerClosed = true;
        await driverSession.page.waitForTimeout(opts.settleMs);
        const drvPreDisc = await sampleSurface(driverSession.page, opts);
        const hostPreDisc = await readHostEditorState(opts);
        for (const ch of 'CONT') {
          await driverSession.page.keyboard.press(ch);
          await driverSession.page.waitForTimeout(opts.typeDelayMs);
        }
        await driverSession.page.waitForTimeout(Math.max(opts.settleMs, 200));
        const drvPostDisc = await sampleSurface(driverSession.page, opts);
        const hostPostDisc = await readHostEditorState(opts);
        independentDisconnectResult = {
          driverContinuityAfterObserverDisconnect:
            drvPostDisc.isUsable &&
            drvPostDisc.digest !== drvPreDisc.digest &&
            (hostPreDisc && hostPostDisc
              ? hostPostDisc.text === `${hostPreDisc.text}CONT`
              : true),
          note: 'Voluntary observer disconnect confirms continuity only; selective server revocation requires separate host-side verification.',
        };
      }

      return {
        order: orderName,
        driverFirstFrameMs: driverFirstFrame.firstFrameMs,
        observerFirstFrameMs: observerFirstFrame.firstFrameMs,
        nonDisplacing: driverAliveAfterJoin && observerAliveAfterJoin,
        driverAliveAfterJoin,
        observerAliveAfterJoin,
        driverEditVisibleOnDriver: drvAfterDriverEdit.digest !== drvBeforeDriverEdit.digest,
        driverEditVisibleOnObserver: obsAfterDriverEdit.digest !== obsBeforeDriverEdit.digest,
        observerRestrictions: observerRestrictionResult,
        independentDisconnect: independentDisconnectResult,
        artifacts: { driverPng, observerPng },
      };
    } finally {
      if (!observerClosed) {
        await observerSession.context.close();
      }
      await driverSession.context.close();
    }
  }

  const driverThenObserver = await runOrder('driver-then-observer', false);
  const observerThenDriver = await runOrder('observer-then-driver', true);

  return {
    status: 'completed',
    nonDisplacingBothOrders:
      driverThenObserver.nonDisplacing && observerThenDriver.nonDisplacing,
    observerSeesLiveEditBothOrders:
      driverThenObserver.driverEditVisibleOnObserver &&
      observerThenDriver.driverEditVisibleOnObserver,
    observerIsolation: driverThenObserver.observerRestrictions?.classification || 'unknown',
    driverContinuityAfterObserverDisconnect:
      driverThenObserver.independentDisconnect?.driverContinuityAfterObserverDisconnect ?? null,
    orders: {
      driverThenObserver,
      observerThenDriver,
    },
  };
}

async function runResizeScenario(browser, opts, targetCfg, outDir) {
  const useHostResize = Boolean(opts.resizeCmd);
  const viewports = useHostResize
    ? [
        { width: 1280, height: 768 },
        { width: 1920, height: 1080 },
        { width: 1280, height: 768 },
      ]
    : [
        { width: 1280, height: 720 },
        { width: 1440, height: 900 },
        { width: 1024, height: 640 },
      ];

  const { context, page } = await createConfiguredContext(browser, opts, viewports[0]);
  try {
    const { firstFrameMs } = await navigateAndMeasureFirstFrame(
      page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
    );
    const steps = [];

    for (let i = 0; i < viewports.length; i += 1) {
      const vp = viewports[i];
      if (i > 0) {
        if (useHostResize) {
          await invokeHostResize(opts, vp.width, vp.height);
        }
        await page.setViewportSize(vp);
        await page.waitForTimeout(Math.max(opts.settleMs, 250));
      }
      const sample = await sampleSurface(page, opts);
      const clipped =
        !sample.rect ||
        sample.rect.width <= 0 ||
        sample.rect.height <= 0 ||
        sample.rect.width > vp.width + 2 ||
        sample.rect.height > vp.height + 2;

      const png = await captureSurfacePng(
        page,
        opts,
        path.join(outDir, `resize-${i}-${vp.width}x${vp.height}.png`),
      );

      steps.push({
        viewport: vp,
        hostResizeInvoked: useHostResize && i > 0,
        isUsable: sample.isUsable,
        clipped,
        renderedWidth: sample.rect?.width || 0,
        renderedHeight: sample.rect?.height || 0,
        intrinsicWidth: sample.intrinsicWidth || 0,
        intrinsicHeight: sample.intrinsicHeight || 0,
        png,
      });
    }

    const distinctRenderedSizes = new Set(
      steps.map((s) => `${Math.round(s.renderedWidth)}x${Math.round(s.renderedHeight)}`),
    ).size;

    const target = await resolveClickTarget(page, opts);
    await page.mouse.click(target.x, target.y);
    await page.waitForTimeout(opts.settleMs);
    const preEdit = await sampleSurface(page, opts);
    const hostBefore = await readHostEditorState(opts);
    for (const ch of 'RESIZE-OK') {
      await page.keyboard.press(ch);
      await page.waitForTimeout(opts.typeDelayMs);
    }
    await page.waitForTimeout(Math.max(opts.settleMs, 200));
    const postEdit = await sampleSurface(page, opts);
    const hostAfter = await readHostEditorState(opts);
    const postEditPng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'resize-post-edit.png'),
    );

    return {
      status: 'completed',
      resizeMode: useHostResize ? 'host_display_resize_cmd' : 'browser_viewport_resize',
      firstFrameMs,
      adaptedAcrossViewports: distinctRenderedSizes >= 2,
      anyClipped: steps.some((s) => s.clipped),
      allUsable: steps.every((s) => s.isUsable),
      postResizeEditLanded:
        postEdit.digest !== preEdit.digest &&
        (hostBefore && hostAfter ? hostAfter.text === `${hostBefore.text}RESIZE-OK` : true),
      steps,
      artifacts: { postEditPng },
    };
  } finally {
    await context.close();
  }
}

async function runReconnectScenario(browser, opts, targetCfg, outDir) {
  let preSample;
  let hostBeforeDisconnect;
  let beforePng;

  // Phase 1: Establish session and type an unsaved draft marker.
  const firstSession = await createConfiguredContext(browser, opts);
  try {
    await navigateAndMeasureFirstFrame(firstSession.page, targetCfg.url, opts, targetCfg.ctrlPass);
    const target = await resolveClickTarget(firstSession.page, opts);
    await firstSession.page.mouse.click(target.x, target.y);
    await firstSession.page.waitForTimeout(opts.settleMs);
    for (const ch of 'RECONNECT-DRAFT') {
      await firstSession.page.keyboard.press(ch);
      await firstSession.page.waitForTimeout(opts.typeDelayMs);
    }
    await firstSession.page.waitForTimeout(Math.max(opts.settleMs, 200));
    preSample = await sampleSurface(firstSession.page, opts);
    hostBeforeDisconnect = await readHostEditorState(opts);
    beforePng = await captureSurfacePng(
      firstSession.page,
      opts,
      path.join(outDir, 'reconnect-before.png'),
    );
  } finally {
    await firstSession.context.close();
  }

  // Phase 2: Reconnect in a fresh BrowserContext.
  const secondSession = await createConfiguredContext(browser, opts);
  try {
    const { firstFrameMs: reconnectMs, sample: postSample } =
      await navigateAndMeasureFirstFrame(
        secondSession.page,
        targetCfg.url,
        opts,
        targetCfg.ctrlPass,
      );
    await secondSession.page.waitForTimeout(opts.settleMs);
    const hostAfterReconnect = await readHostEditorState(opts);
    const afterPng = await captureSurfacePng(
      secondSession.page,
      opts,
      path.join(outDir, 'reconnect-after.png'),
    );

    const exactDigestMatch = postSample.digest === preSample.digest;
    const visualSimilarity = gridSimilarity(preSample.coarseGrid, postSample.coarseGrid);
    const hostDraftAndCaretPreserved =
      hostBeforeDisconnect && hostAfterReconnect
        ? hostAfterReconnect.text === hostBeforeDisconnect.text &&
          hostAfterReconnect.selStart === hostBeforeDisconnect.selStart &&
          hostAfterReconnect.selEnd === hostBeforeDisconnect.selEnd
        : null;

    // Verify a post-reconnect synthetic edit lands cleanly.
    const target = await resolveClickTarget(secondSession.page, opts);
    await secondSession.page.mouse.click(target.x, target.y);
    await secondSession.page.waitForTimeout(opts.settleMs);
    const preEdit = await sampleSurface(secondSession.page, opts);
    const hostPreEdit = hostAfterReconnect ?? (await readHostEditorState(opts));
    for (const ch of 'RECONNECT-EDIT') {
      await secondSession.page.keyboard.press(ch);
      await secondSession.page.waitForTimeout(opts.typeDelayMs);
    }
    await secondSession.page.waitForTimeout(Math.max(opts.settleMs, 200));
    const postEdit = await sampleSurface(secondSession.page, opts);
    const hostPostEdit = await readHostEditorState(opts);
    const postEditPng = await captureSurfacePng(
      secondSession.page,
      opts,
      path.join(outDir, 'reconnect-post-edit.png'),
    );

    return {
      status: 'completed',
      reconnectMs,
      exactDigestMatch,
      visualSimilarity,
      hostDraftAndCaretPreserved,
      sessionPreserved:
        hostDraftAndCaretPreserved !== null
          ? hostDraftAndCaretPreserved
          : exactDigestMatch || visualSimilarity >= 0.95,
      postReconnectEditLanded:
        postEdit.digest !== preEdit.digest &&
        (hostPreEdit && hostPostEdit
          ? hostPostEdit.text === `${hostPreEdit.text}RECONNECT-EDIT`
          : true),
      artifacts: {
        beforePng,
        afterPng,
        postEditPng,
      },
    };
  } finally {
    await secondSession.context.close();
  }
}

async function runLockPrivacyScenario(browser, opts, targetCfg, outDir) {
  const { context, page } = await createConfiguredContext(browser, opts);
  try {
    const { firstFrameMs } = await navigateAndMeasureFirstFrame(
      page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
    );
    const target = await resolveClickTarget(page, opts);
    await page.mouse.click(target.x, target.y);
    await page.waitForTimeout(opts.settleMs);
    for (const ch of 'PRE-LOCK-DRAFT') {
      await page.keyboard.press(ch);
      await page.waitForTimeout(opts.typeDelayMs);
    }
    await page.waitForTimeout(Math.max(opts.settleMs, 200));

    const preLockSample = await sampleSurface(page, opts);
    const hostPreLock = await readHostEditorState(opts);
    const beforePng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'lock-before.png'),
    );

    const waitMs = opts.waitForLockMs !== null ? opts.waitForLockMs : opts.lockCmd ? 2000 : 5000;

    const maskWatcher = page.evaluate(
      ({ sel, baseline, timeoutMs }) =>
        window.__winCompare.waitForPixelChange(sel, baseline, timeoutMs),
      { sel: opts.canvasSelector, baseline: preLockSample.digest, timeoutMs: waitMs },
    );

    const lockTriggerTs = await page.evaluate(() => performance.now());
    let lockCmdExitCode = null;
    if (opts.lockCmd) {
      try {
        await execAsync(opts.lockCmd, { timeout: Math.max(waitMs, 5000) });
        lockCmdExitCode = 0;
      } catch (err) {
        lockCmdExitCode = typeof err?.code === 'number' ? err.code : 1;
      }
    } else {
      console.error(`[lock-privacy] Waiting ${waitMs}ms for host session lock...`);
    }

    const maskResult = await maskWatcher;
    const postLockSample = await sampleSurface(page, opts);

    // Probe post-lock input availability without unlocking or retaining lock pixels.
    await page.keyboard.press('X').catch(() => {});
    await page.waitForTimeout(150);
    const hostPostLock = await readHostEditorState(opts);
    const postLockInputBlocked =
      hostPreLock && hostPostLock ? hostPostLock.text === hostPreLock.text : null;

    const surfaceChanged =
      maskResult.changed || postLockSample.digest !== preLockSample.digest;
    const surfaceClearedOrBlank = !postLockSample.isUsable;
    const classification =
      surfaceChanged || surfaceClearedOrBlank
        ? 'masked_or_cleared'
        : 'stale_frame_privacy_leak';

    const maskLatencyMs =
      maskResult.changed && maskResult.visibleChangeTs !== null
        ? Math.round(Math.max(0, maskResult.visibleChangeTs - lockTriggerTs) * 100) / 100
        : null;

    return {
      status: 'completed',
      firstFrameMs,
      lockCmdProvided: Boolean(opts.lockCmd),
      lockCmdExitCode,
      waitForLockMs: waitMs,
      classification,
      staleFrameLeak: classification === 'stale_frame_privacy_leak',
      surfaceChanged,
      surfaceClearedOrBlank,
      maskLatencyMs,
      postLockInputBlocked,
      lockPixelsRetained: false,
      preLockDigest: preLockSample.digest,
      postLockDigest: postLockSample.digest,
      artifacts: {
        beforePng,
      },
    };
  } finally {
    await context.close();
  }
}

export async function runComparison(rawOpts, env = process.env) {
  const opts = { ...DEFAULT_OPTIONS, ...rawOpts };
  const targetCfg = resolveTargetConfig(opts, env);
  validateOptions(opts, targetCfg);
  await fs.mkdir(opts.outDir, { recursive: true });

  const pw = await loadPlaywright();
  const executablePath = resolveChromiumExecutable(opts.chromium);
  const browser = await pw.chromium.launch({
    headless: true,
    ...(executablePath ? { executablePath } : {}),
    args: CHROMIUM_CONTAINER_ARGS,
  });

  const startedAt = new Date().toISOString();
  const scenariosToRun =
    opts.scenario === 'all'
      ? ['typing', 'second-viewer', 'resize', 'reconnect']
      : [opts.scenario];

  const results = {};

  try {
    for (const sc of scenariosToRun) {
      if (sc === 'typing') {
        results.typing = await runTypingScenario(browser, opts, targetCfg, opts.outDir);
      } else if (sc === 'second-viewer') {
        results['second-viewer'] = await runSecondViewerScenario(
          browser,
          opts,
          targetCfg,
          opts.outDir,
        );
      } else if (sc === 'resize') {
        results.resize = await runResizeScenario(browser, opts, targetCfg, opts.outDir);
      } else if (sc === 'reconnect') {
        results.reconnect = await runReconnectScenario(browser, opts, targetCfg, opts.outDir);
      } else if (sc === 'lock-privacy') {
        results['lock-privacy'] = await runLockPrivacyScenario(
          browser,
          opts,
          targetCfg,
          opts.outDir,
        );
      }
    }

    if (opts.scenario === 'all') {
      if (opts.lockCmd) {
        results['lock-privacy'] = await runLockPrivacyScenario(
          browser,
          opts,
          targetCfg,
          opts.outDir,
        );
      } else {
        results['lock-privacy'] = {
          status: 'skipped',
          reason:
            'Separated by default; run explicitly with --scenario=lock-privacy (with --lock-cmd or --wait-for-lock-ms).',
        };
      }
    }
  } finally {
    await browser.close();
  }

  const report = {
    schemaVersion: 2,
    startedAt,
    completedAt: new Date().toISOString(),
    config: {
      transport: opts.transport,
      url: sanitizeUrl(targetCfg.url),
      observerUrl: sanitizeUrl(targetCfg.observerUrl),
      urlSource: targetCfg.urlSource,
      vncPasswordsConfigured: targetCfg.vncPasswordsConfigured,
      observerClientViewOnlyToggle: targetCfg.observerClientViewOnlyToggle,
      scenario: opts.scenario,
      network: opts.network,
      networkProfile: opts.network === 'constrained' ? CONSTRAINED_NETWORK_PROFILE : 'lan-unthrottled',
      canvasSelector: opts.canvasSelector || 'auto(canvas,video across Shadow DOM)',
      editorTarget:
        opts.editorX !== null ? { x: opts.editorX, y: opts.editorY } : 'auto(surface-center)',
      typeDelayMs: opts.typeDelayMs,
      burstDelayMs: opts.burstDelayMs,
      outDir: opts.outDir,
      readbackCmdProvided: Boolean(opts.readbackCmd),
      resizeCmdProvided: Boolean(opts.resizeCmd),
      lockCmdProvided: Boolean(opts.lockCmd),
    },
    scenarios: results,
  };

  const reportPath = path.join(opts.outDir, 'report.json');
  await fs.writeFile(reportPath, `${JSON.stringify(report, null, 2)}\n`, 'utf8');
  return { report, reportPath };
}

function printUsage() {
  console.log(`Usage: node hack/e2e/windows-compare/compare.mjs [options]

Required:
  --transport=tailremote|novnc        Transport under test

Target URL & Auth (VM-local env vars, never logged or written to JSON):
  TR_URL                              TailRemote Direct v2.4.0 loopback URL (http://127.0.0.1:7444/t/<token>)
  NOVNC_URL                           noVNC v1.6.0 loopback URL (http://127.0.0.1:6080/vnc.html)
  VNC_CTRL_PASS / VNC_VIEW_PASS       Separate TightVNC controller vs view-only passwords
  --url=<http://127.0.0.1:port/...>   Optional CLI override for target URL
  --observer-url=<url>                Optional CLI override for observer URL

Host Helper Hooks (provided by ii3 on Windows VM):
  --readback-cmd=<cmd>                Host helper returning JSON { utc, pid, title, focused, text, selStart, selEnd }
  --resize-cmd=<cmd>                  Host display-resize helper (receives TARGET_WIDTH/TARGET_HEIGHT or {WIDTH}/{HEIGHT})
  --lock-cmd=<cmd>                    Host LockWorkStation() helper for lock-privacy

Optional:
  --scenario=all|typing|second-viewer|resize|reconnect|lock-privacy
                                      Scenario selection (default: all; lock-privacy separated unless --lock-cmd is set)
  --network=lan|constrained           Network profile (default: lan; constrained = 10/5 Mbps, 60ms RTT)
  --editor-x=<px> --editor-y=<px>     Click offset inside surface to focus editor (default: center)
  --canvas-selector=<css>             CSS selector for surface (default: auto-detect canvas/video across Shadow DOM)
  --out-dir=<path>                    Output directory for report.json and surface PNGs (default: /tmp/win-compare-evidence)
  --chromium=<path>                   Explicit Chromium binary path
  --type-delay-ms=<ms>                Delay between isolated synthetic keystrokes (default: 40)
  --text=<string>                     Isolated synthetic string (default: WinCompare-Orchid-0123-abc)
  --burst-text=<string>               Separate mixed-case burst string (default: WinBurst-Orchid-0123-XyZ)
  --burst-delay-ms=<ms>               Inter-key delay for mixed-case burst (default: 30)
  --wait-for-lock-ms=<ms>             Wait window for lock-privacy (default: 2000 with --lock-cmd, 5000 interactive)
  --first-frame-timeout-ms=<ms>       Timeout waiting for first usable frame (default: 15000)
  --key-timeout-ms=<ms>               Per-keystroke visual update timeout (default: 2000)
  -h, --help                          Show this help message
`);
}

async function main() {
  const { opts, showHelp } = parseArgs(process.argv.slice(2));
  if (showHelp) {
    printUsage();
    process.exit(0);
  }
  const { report, reportPath } = await runComparison(opts);
  console.log(
    JSON.stringify(
      {
        status: 'ok',
        transport: report.config.transport,
        scenario: report.config.scenario,
        network: report.config.network,
        reportPath,
      },
      null,
      2,
    ),
  );
}

const isDirectRun =
  process.argv[1] && path.resolve(process.argv[1]) === path.resolve(__filename);

if (isDirectRun) {
  main().catch((err) => {
    console.error(`[windows-compare] ERROR: ${err?.message || err}`);
    process.exit(1);
  });
}
