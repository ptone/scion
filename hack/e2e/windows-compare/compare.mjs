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
 * caret-calibrated full-resolution ROI sampling, large-area lock masking
 * detection, per-scenario error isolation, and strict secret/error sanitization.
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
  roi: null,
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
  caretCalibrationMs: 650,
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
 * are ever written to logs, stdout, stderr, or report.json.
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
 * Sanitizes arbitrary error messages/objects by stripping known secrets,
 * raw URLs/tokens, passwords, and raw host helper command strings.
 */
export function sanitizeError(err, secrets = []) {
  let msg = '';
  if (typeof err === 'string') {
    msg = err;
  } else if (err && typeof err === 'object') {
    const parts = [err.message || String(err)];
    if (typeof err.stderr === 'string' && err.stderr.trim()) {
      parts.push(err.stderr.trim());
    }
    msg = parts.join(' | ');
  } else {
    msg = String(err ?? 'unknown error');
  }

  // Strip known literal secrets/commands (longest first to avoid partial leftovers).
  const uniqueSecrets = [...new Set(secrets.filter((s) => typeof s === 'string' && s.length > 0))]
    .sort((a, b) => b.length - a.length);
  for (const secret of uniqueSecrets) {
    msg = msg.split(secret).join('[REDACTED]');
  }

  // Sanitize any remaining http(s) URLs embedded in error text.
  msg = msg.replace(/https?:\/\/[^\s"'<>)]+/gi, (match) => sanitizeUrl(match));

  // Keep error messages concise and single-line safe.
  return msg.replace(/\s+/g, ' ').trim().slice(0, 400);
}

/**
 * Builds the list of sensitive strings that must never appear in stdout,
 * stderr, or report.json.
 */
export function collectSecrets(opts, targetCfg, env = process.env) {
  return [
    opts?.url,
    opts?.observerUrl,
    opts?.readbackCmd,
    opts?.resizeCmd,
    opts?.lockCmd,
    targetCfg?.url,
    targetCfg?.observerUrl,
    targetCfg?.ctrlPass,
    targetCfg?.viewPass,
    env?.TR_URL,
    env?.NOVNC_URL,
    env?.VNC_CTRL_PASS,
    env?.VNC_VIEW_PASS,
  ].filter((v) => typeof v === 'string' && v.length > 0);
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
    vncPasswordsDistinct: Boolean(ctrlPass && viewPass && ctrlPass !== viewPass),
  };
}

/**
 * Parses --roi=x,y,w,h into a validated ROI rectangle.
 */
export function parseRoi(raw) {
  const parts = String(raw)
    .split(',')
    .map((p) => Number(p.trim()));
  if (parts.length !== 4 || parts.some((n) => !Number.isFinite(n))) {
    throw new Error(`Invalid --roi value "${raw}": expected x,y,w,h`);
  }
  const [x, y, width, height] = parts;
  if (x < 0 || y < 0 || width < 16 || height < 16) {
    throw new Error(`Invalid --roi bounds "${raw}": x,y >= 0 and w,h >= 16 required`);
  }
  return { x, y, width, height };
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
    roi: 'roi',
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
    'caret-calibration-ms': 'caretCalibrationMs',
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
    'caretCalibrationMs',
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

    if (prop === 'roi') {
      opts.roi = parseRoi(flagValue);
    } else if (numericFields.has(prop)) {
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
 * Builds a strictly sanitized helper failure summary containing ONLY exit code
 * or signal and errorKind — never Node's raw "Command failed: <cmd>" string
 * or raw stderr.
 */
function formatHelperExecFailure(errorKind, err) {
  const code = typeof err?.code === 'number' ? err.code : null;
  const signal = typeof err?.signal === 'string' && err.signal ? err.signal : null;
  if (code !== null) return `${errorKind} (exit code ${code})`;
  if (signal !== null) return `${errorKind} (signal ${signal})`;
  return `${errorKind} (exec error)`;
}

/**
 * Safely executes the host readback helper (--readback-cmd) returning:
 *   { ok: true, state: { utc, pid, title, focused, text, selStart, selEnd } }
 * or { ok: false, errorKind, error } without throwing uncaught exceptions
 * or leaking raw command strings.
 */
async function safeReadHostEditorState(opts) {
  if (!opts.readbackCmd) {
    return { ok: false, errorKind: 'not_configured', state: null };
  }
  try {
    const { stdout } = await execAsync(opts.readbackCmd, { timeout: 5000 });
    const parsed = JSON.parse(stdout.trim());
    return {
      ok: true,
      errorKind: null,
      state: {
        utc: parsed.utc ?? null,
        pid: parsed.pid ?? null,
        title: parsed.title ?? null,
        focused: Boolean(parsed.focused),
        text: typeof parsed.text === 'string' ? parsed.text : '',
        selStart: typeof parsed.selStart === 'number' ? parsed.selStart : null,
        selEnd: typeof parsed.selEnd === 'number' ? parsed.selEnd : null,
      },
    };
  } catch (err) {
    return {
      ok: false,
      errorKind: 'readback_cmd_failed',
      error: formatHelperExecFailure('readback_cmd_failed', err),
      state: null,
    };
  }
}

/**
 * Safely executes the host display-resize helper (--resize-cmd), registering
 * the substituted command in secrets and never leaking raw exec error text.
 */
async function safeInvokeHostResize(opts, width, height, secrets) {
  if (!opts.resizeCmd) return { ok: false, errorKind: 'not_configured' };
  const cmd = opts.resizeCmd
    .replaceAll('{WIDTH}', String(width))
    .replaceAll('{HEIGHT}', String(height));
  if (Array.isArray(secrets)) {
    secrets.push(cmd);
  }
  try {
    await execAsync(cmd, {
      timeout: 10000,
      env: {
        ...process.env,
        TARGET_WIDTH: String(width),
        TARGET_HEIGHT: String(height),
      },
    });
    return { ok: true, width, height };
  } catch (err) {
    return {
      ok: false,
      errorKind: 'resize_cmd_failed',
      error: formatHelperExecFailure('resize_cmd_failed', err),
    };
  }
}

/**
 * In-page instrumentation injected via addInitScript:
 * - Shadow-DOM surface auto-detection
 * - Coarse 8x8 luma grid & color-bucket sampling (for first-frame & large-area lock mask detection)
 * - Full-resolution 1:1 ROI pixel diffing with idle caret-blink calibration
 * - Capture-phase keydown/keyup instrumentation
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

  function getIntrinsicSize(el) {
    const tag = el.tagName.toLowerCase();
    if (tag === 'video') {
      return {
        ready: el.readyState >= 2 && el.videoWidth > 0 && el.videoHeight > 0,
        width: el.videoWidth || 0,
        height: el.videoHeight || 0,
        tag,
      };
    }
    if (tag === 'canvas') {
      return {
        ready: el.width > 0 && el.height > 0,
        width: el.width || 0,
        height: el.height || 0,
        tag,
      };
    }
    return { ready: false, width: 0, height: 0, tag };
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
    const info = getIntrinsicSize(el);
    const rect = el.getBoundingClientRect();
    if (!info.ready) {
      return {
        found: true,
        tag: info.tag,
        isUsable: false,
        reason: info.tag === 'video' ? 'video_not_ready' : 'canvas_zero_size',
        rect: { x: rect.x, y: rect.y, width: rect.width, height: rect.height },
        intrinsicWidth: info.width,
        intrinsicHeight: info.height,
      };
    }

    const ctx = ensureSampleCanvas();
    ctx.clearRect(0, 0, SAMPLE_W, SAMPLE_H);
    try {
      ctx.drawImage(el, 0, 0, SAMPLE_W, SAMPLE_H);
    } catch (err) {
      return {
        found: true,
        tag: info.tag,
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
        tag: info.tag,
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

    // 8x8 coarse cell mean luminance grid (64 cells) for large-area change & similarity checks.
    const grid = [];
    const cellW = SAMPLE_W / 8;
    const cellH = SAMPLE_H / 8;
    for (let gy = 0; gy < 8; gy += 1) {
      const y0 = Math.floor(gy * cellH);
      const y1 = Math.floor((gy + 1) * cellH);
      for (let gx = 0; gx < 8; gx += 1) {
        const x0 = Math.floor(gx * cellW);
        const x1 = Math.floor((gx + 1) * cellW);
        let cSum = 0;
        let cCount = 0;
        for (let py = y0; py < y1; py += 2) {
          for (let px = x0; px < x1; px += 2) {
            const idx = (py * SAMPLE_W + px) * 4;
            cSum += (data[idx] * 77 + data[idx + 1] * 150 + data[idx + 2] * 29) >> 8;
            cCount += 1;
          }
        }
        grid.push(cCount > 0 ? Math.round(cSum / cCount) : 0);
      }
    }

    const isUsable = nonZeroAlpha > totalPixels * 0.5 && buckets.size >= 2;
    return {
      found: true,
      tag: info.tag,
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
      intrinsicWidth: info.width,
      intrinsicHeight: info.height,
      coarseGrid: grid,
      ts: performance.now(),
    };
  }

  // Full-resolution 1:1 ROI canvas for caret-exclusive key-to-visible-edit sampling.
  let roiCanvas = null;
  let roiCtx = null;

  function resolveEffectiveRoi(el, roiSpec, editorOffset) {
    const info = getIntrinsicSize(el);
    const rect = el.getBoundingClientRect();
    const iw = info.width;
    const ih = info.height;

    let x;
    let y;
    let w;
    let h;

    if (roiSpec) {
      x = Math.round(roiSpec.x);
      y = Math.round(roiSpec.y);
      w = Math.round(roiSpec.width);
      h = Math.round(roiSpec.height);
    } else {
      const scaleX = rect.width > 0 ? iw / rect.width : 1;
      const scaleY = rect.height > 0 ? ih / rect.height : 1;
      const cx =
        editorOffset && editorOffset.x !== null
          ? Math.round(editorOffset.x * scaleX)
          : Math.round(iw / 2);
      const cy =
        editorOffset && editorOffset.y !== null
          ? Math.round(editorOffset.y * scaleY)
          : Math.round(ih / 2);
      w = editorOffset && editorOffset.x !== null ? Math.min(640, iw) : Math.min(960, Math.round(iw * 0.85));
      h = editorOffset && editorOffset.y !== null ? Math.min(260, ih) : Math.min(540, Math.round(ih * 0.75));
      x = Math.max(0, Math.min(iw - w, cx - Math.round(w / 2)));
      y = Math.max(0, Math.min(ih - h, cy - Math.round(h / 2)));
    }

    x = Math.max(0, Math.min(iw - 1, x));
    y = Math.max(0, Math.min(ih - 1, y));
    w = Math.max(16, Math.min(iw - x, w));
    h = Math.max(16, Math.min(ih - y, h));
    return { x, y, width: w, height: h };
  }

  function captureRoiPixels(customSelector, roiSpec, editorOffset) {
    const el = findSurfaceElement(customSelector);
    if (!el) return null;
    const info = getIntrinsicSize(el);
    if (!info.ready) return null;
    const roi = resolveEffectiveRoi(el, roiSpec, editorOffset);

    if (!roiCanvas || roiCanvas.width !== roi.width || roiCanvas.height !== roi.height) {
      roiCanvas = document.createElement('canvas');
      roiCanvas.width = roi.width;
      roiCanvas.height = roi.height;
      roiCtx = roiCanvas.getContext('2d', { willReadFrequently: true });
    }
    roiCtx.clearRect(0, 0, roi.width, roi.height);
    roiCtx.drawImage(el, roi.x, roi.y, roi.width, roi.height, 0, 0, roi.width, roi.height);
    const data = roiCtx.getImageData(0, 0, roi.width, roi.height).data;
    return { roi, data: new Uint8ClampedArray(data) };
  }

  function countChangedPixels(bufA, bufB) {
    if (!bufA || !bufB || bufA.length !== bufB.length) return 0;
    let changed = 0;
    for (let i = 0; i < bufA.length; i += 4) {
      const diff =
        Math.abs(bufA[i] - bufB[i]) +
        Math.abs(bufA[i + 1] - bufB[i + 1]) +
        Math.abs(bufA[i + 2] - bufB[i + 2]);
      if (diff > 24) changed += 1;
    }
    return changed;
  }

  function calibrateIdleRoi(customSelector, roiSpec, editorOffset, durationMs) {
    return new Promise((resolve) => {
      const base = captureRoiPixels(customSelector, roiSpec, editorOffset);
      if (!base) {
        resolve({ maxIdleChangedPixels: 0, framesObserved: 0, roi: null });
        return;
      }
      const startTs = performance.now();
      let maxIdleChangedPixels = 0;
      let framesObserved = 0;

      function tick() {
        framesObserved += 1;
        const cur = captureRoiPixels(customSelector, roiSpec, editorOffset);
        if (cur) {
          const diff = countChangedPixels(base.data, cur.data);
          if (diff > maxIdleChangedPixels) maxIdleChangedPixels = diff;
        }
        if (performance.now() - startTs >= durationMs) {
          resolve({ maxIdleChangedPixels, framesObserved, roi: base.roi });
          return;
        }
        requestAnimationFrame(tick);
      }
      requestAnimationFrame(tick);
    });
  }

  function waitForRoiChange(customSelector, roiSpec, editorOffset, minChangedPixels, timeoutMs) {
    return new Promise((resolve) => {
      const base = captureRoiPixels(customSelector, roiSpec, editorOffset);
      if (!base) {
        resolve({ changed: false, timedOut: true, visibleChangeTs: null, changedPixels: 0, framesPolled: 0 });
        return;
      }
      const startTs = performance.now();
      let framesPolled = 0;
      let peakChangedPixels = 0;

      function tick() {
        framesPolled += 1;
        const cur = captureRoiPixels(customSelector, roiSpec, editorOffset);
        const now = performance.now();
        if (cur) {
          const diff = countChangedPixels(base.data, cur.data);
          if (diff > peakChangedPixels) peakChangedPixels = diff;
          if (diff >= minChangedPixels) {
            resolve({
              changed: true,
              timedOut: false,
              visibleChangeTs: now,
              changedPixels: diff,
              peakChangedPixels,
              framesPolled,
            });
            return;
          }
        }
        if (now - startTs >= timeoutMs) {
          resolve({
            changed: false,
            timedOut: true,
            visibleChangeTs: null,
            changedPixels: peakChangedPixels,
            peakChangedPixels,
            framesPolled,
          });
          return;
        }
        requestAnimationFrame(tick);
      }
      requestAnimationFrame(tick);
    });
  }

  function evaluateLargeAreaMask(baselineGrid, baselineBuckets, sample) {
    if (!sample || !sample.found) {
      return { masked: true, changedCellFraction: 1, bucketCollapse: true };
    }
    if (!sample.isUsable) {
      return { masked: true, changedCellFraction: 1, bucketCollapse: true };
    }
    const grid = sample.coarseGrid || [];
    let changedCells = 0;
    const total = Math.min(baselineGrid.length, grid.length);
    for (let i = 0; i < total; i += 1) {
      if (Math.abs(grid[i] - baselineGrid[i]) >= 12) {
        changedCells += 1;
      }
    }
    const changedCellFraction = total > 0 ? Math.round((changedCells / total) * 10000) / 10000 : 0;
    const bucketCollapse = baselineBuckets >= 3 && (sample.uniqueColorBuckets || 0) <= 2;
    const masked = changedCellFraction >= 0.35 || bucketCollapse;
    return { masked, changedCellFraction, bucketCollapse };
  }

  function waitForLargeAreaMask(customSelector, baselineGrid, baselineBuckets, timeoutMs) {
    return new Promise((resolve) => {
      const startTs = performance.now();
      let framesPolled = 0;
      let maxChangedCellFraction = 0;

      function tick() {
        framesPolled += 1;
        const sample = sampleSurface(customSelector);
        const now = performance.now();
        const evalRes = evaluateLargeAreaMask(baselineGrid, baselineBuckets, sample);
        if (evalRes.changedCellFraction > maxChangedCellFraction) {
          maxChangedCellFraction = evalRes.changedCellFraction;
        }
        if (evalRes.masked) {
          resolve({
            masked: true,
            timedOut: false,
            maskedTs: now,
            changedCellFraction: evalRes.changedCellFraction,
            bucketCollapse: evalRes.bucketCollapse,
            isUsable: Boolean(sample.isUsable),
            digest: sample.digest || null,
            framesPolled,
          });
          return;
        }
        if (now - startTs >= timeoutMs) {
          resolve({
            masked: false,
            timedOut: true,
            maskedTs: null,
            changedCellFraction: maxChangedCellFraction,
            bucketCollapse: false,
            isUsable: Boolean(sample.isUsable),
            digest: sample.digest || null,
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
    calibrateIdleRoi,
    waitForRoiChange,
    waitForLargeAreaMask,
    evaluateLargeAreaMask,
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
 */
async function maybeAuthenticateNoVnc(page, password) {
  if (!password) return;
  const connectBtn = page.locator('#noVNC_connect_button');
  if ((await connectBtn.count()) > 0 && (await connectBtn.first().isVisible().catch(() => false))) {
    await connectBtn.first().click().catch(() => {});
  }

  const pwSelectors = ['#noVNC_password_input', 'input[type="password"]'];
  for (let attempt = 0; attempt < 25; attempt += 1) {
    for (const sel of pwSelectors) {
      const loc = page.locator(sel);
      if ((await loc.count()) > 0 && (await loc.first().isVisible().catch(() => false))) {
        await loc.first().fill(password);
        const submitBtn = page.locator(
          '#noVNC_credentials_button, #noVNC_password_button, button[type="submit"]',
        );
        if ((await submitBtn.count()) > 0 && (await submitBtn.first().isVisible().catch(() => false))) {
          await submitBtn.first().click();
        } else {
          await loc.first().press('Enter');
        }
        return;
      }
    }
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

async function navigateAndMeasureFirstFrame(page, targetUrl, opts, password = '', secrets = []) {
  const navStart = performance.now();
  try {
    await page.goto(targetUrl, { waitUntil: 'domcontentloaded', timeout: opts.firstFrameTimeoutMs });
  } catch (err) {
    throw new Error(`Navigation failed: ${sanitizeError(err, secrets)}`);
  }
  if (opts.transport === 'novnc' && password) {
    await maybeAuthenticateNoVnc(page, password);
  }
  const sample = await waitForFirstUsableFrame(page, opts);
  const firstFrameMs = Math.round((performance.now() - navStart) * 100) / 100;
  return { firstFrameMs, sample };
}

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
 * Calibrates idle ROI pixel delta (to exclude blinking caret toggles) and then
 * types a synthetic string character-by-character using full-resolution ROI
 * pixel change detection.
 */
async function measureSyntheticTyping(page, opts, text, secrets) {
  const editorOffset = { x: opts.editorX, y: opts.editorY };
  const calibration = await page.evaluate(
    ({ sel, roi, offset, durationMs }) =>
      window.__winCompare.calibrateIdleRoi(sel, roi, offset, durationMs),
    {
      sel: opts.canvasSelector,
      roi: opts.roi,
      offset: editorOffset,
      durationMs: opts.caretCalibrationMs,
    },
  );
  const minChangedPixels = Math.max(
    Math.ceil(calibration.maxIdleChangedPixels * 1.35) + 12,
    16,
  );

  await page.evaluate(() => {
    window.__winCompareKeyEvents = [];
  });

  const holdTargetMs = Math.max(8, Math.min(20, Math.floor(opts.typeDelayMs / 2)));
  const interKeyGapMs = Math.max(0, opts.typeDelayMs - holdTargetMs);
  const keystrokes = [];

  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i];
    const eventCountBefore = await page.evaluate(() => window.__winCompareKeyEvents.length);

    const changePromise = page.evaluate(
      ({ sel, roi, offset, threshold, timeoutMs }) =>
        window.__winCompare.waitForRoiChange(sel, roi, offset, threshold, timeoutMs),
      {
        sel: opts.canvasSelector,
        roi: opts.roi,
        offset: editorOffset,
        threshold: minChangedPixels,
        timeoutMs: opts.keyTimeoutMs,
      },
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
      changedPixels: visual.changedPixels,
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

  // Verify idle ROI does not trigger false positive when no keystroke is sent.
  const idleCheck = await page.evaluate(
    ({ sel, roi, offset, threshold, timeoutMs }) =>
      window.__winCompare.waitForRoiChange(sel, roi, offset, threshold, timeoutMs),
    {
      sel: opts.canvasSelector,
      roi: opts.roi,
      offset: editorOffset,
      threshold: minChangedPixels,
      timeoutMs: Math.min(opts.caretCalibrationMs, 600),
    },
  );

  // Optional final readback check for wrong-edit tracking.
  const postTypingReadback = await safeReadHostEditorState(opts, secrets);

  return {
    timingMethod: 'pixel_roi_change_proxy',
    samplingIntervalMs: 16.67,
    roi: calibration.roi,
    caretCalibration: {
      durationMs: opts.caretCalibrationMs,
      maxIdleChangedPixels: calibration.maxIdleChangedPixels,
      minChangedPixelsThreshold: minChangedPixels,
      idleCaretTimedOutCleanly: idleCheck.timedOut,
    },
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
    _postTypingReadback: postTypingReadback,
  };
}

async function runTypingScenario(browser, opts, targetCfg, outDir, secrets) {
  const { context, page } = await createConfiguredContext(browser, opts);
  try {
    const { firstFrameMs, sample: firstSample } = await navigateAndMeasureFirstFrame(
      page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
      secrets,
    );
    const firstFramePng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'first-frame.png'),
    );

    const target = await resolveClickTarget(page, opts);
    const editorOffset = { x: opts.editorX, y: opts.editorY };
    const pointerWatcher = page.evaluate(
      ({ sel, roi, offset, timeoutMs }) =>
        window.__winCompare.waitForRoiChange(sel, roi, offset, 12, timeoutMs),
      { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: opts.keyTimeoutMs },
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
    const hostBeforeRes = await safeReadHostEditorState(opts, secrets);
    const beforePng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'typing-before.png'),
    );

    // 1. Isolated character insertions
    const typingMetrics = await measureSyntheticTyping(page, opts, opts.text, secrets);
    const hostAfterIsoRes = typingMetrics._postTypingReadback;
    delete typingMetrics._postTypingReadback;

    await page.waitForTimeout(opts.settleMs);
    const afterSample = await sampleSurface(page, opts);
    const afterPng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'typing-after.png'),
    );

    let isolatedHostVerification = null;
    if (opts.readbackCmd) {
      if (hostBeforeRes.ok && hostAfterIsoRes.ok) {
        const exactMatch = verifyTextInsertionAtSelection(
          hostBeforeRes.state,
          hostAfterIsoRes.state,
          opts.text,
        );
        isolatedHostVerification = {
          status: 'ok',
          exactMatch,
          wrongEdits: exactMatch ? 0 : 1,
          expectedDelta: opts.text,
          actualDelta: hostAfterIsoRes.state.text.startsWith(hostBeforeRes.state.text)
            ? hostAfterIsoRes.state.text.slice(hostBeforeRes.state.text.length)
            : hostAfterIsoRes.state.text,
          focused: hostAfterIsoRes.state.focused,
          selStart: hostAfterIsoRes.state.selStart,
          selEnd: hostAfterIsoRes.state.selEnd,
        };
      } else {
        isolatedHostVerification = {
          status: 'readback_failed',
          exactMatch: null,
          errorKind: !hostBeforeRes.ok ? hostBeforeRes.errorKind : hostAfterIsoRes.errorKind,
          error: !hostBeforeRes.ok ? hostBeforeRes.error : hostAfterIsoRes.error,
        };
      }
    }

    // 2. Separate mixed-case 30 ms burst verified by exact host text + surface PNG
    const burstBeforeRes = hostAfterIsoRes.ok
      ? hostAfterIsoRes
      : await safeReadHostEditorState(opts, secrets);
    const burstPreSample = await sampleSurface(page, opts);
    for (const ch of opts.burstText) {
      await page.keyboard.press(ch);
      await page.waitForTimeout(opts.burstDelayMs);
    }
    await page.waitForTimeout(Math.max(opts.settleMs, 200));
    const burstPostSample = await sampleSurface(page, opts);
    const burstAfterRes = await safeReadHostEditorState(opts, secrets);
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
        burstBeforeRes.ok && burstAfterRes.ok
          ? verifyTextInsertionAtSelection(
              burstBeforeRes.state,
              burstAfterRes.state,
              opts.burstText,
            )
          : null,
      readbackErrorKind:
        opts.readbackCmd && (!burstBeforeRes.ok || !burstAfterRes.ok)
          ? !burstBeforeRes.ok
            ? burstBeforeRes.errorKind
            : burstAfterRes.errorKind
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

function worstIsolationStatus(statuses) {
  const rank = {
    transport_gap_unrestricted_observer: 4,
    client_toggle_server_enforcement_unproven: 3,
    enforcement_unproven: 2,
    enforced_read_only: 1,
  };
  let worst = 'enforcement_unproven';
  let worstRank = 0;
  for (const s of statuses) {
    const r = rank[s] || 2;
    if (r > worstRank) {
      worstRank = r;
      worst = s;
    }
  }
  return worst;
}

async function runSecondViewerScenario(browser, opts, targetCfg, outDir, secrets) {
  async function runOrder(orderName, observerFirst) {
    const driverSession = await createConfiguredContext(browser, opts);
    const observerSession = await createConfiguredContext(browser, opts);
    let observerClosed = false;
    const editorOffset = { x: opts.editorX, y: opts.editorY };

    try {
      let driverFirstFrame;
      let observerFirstFrame;

      if (observerFirst) {
        observerFirstFrame = await navigateAndMeasureFirstFrame(
          observerSession.page,
          targetCfg.observerUrl,
          opts,
          targetCfg.viewPass,
          secrets,
        );
        driverFirstFrame = await navigateAndMeasureFirstFrame(
          driverSession.page,
          targetCfg.url,
          opts,
          targetCfg.ctrlPass,
          secrets,
        );
      } else {
        driverFirstFrame = await navigateAndMeasureFirstFrame(
          driverSession.page,
          targetCfg.url,
          opts,
          targetCfg.ctrlPass,
          secrets,
        );
        observerFirstFrame = await navigateAndMeasureFirstFrame(
          observerSession.page,
          targetCfg.observerUrl,
          opts,
          targetCfg.viewPass,
          secrets,
        );
      }

      await driverSession.page.waitForTimeout(opts.settleMs);
      const driverAliveAfterJoin = (await sampleSurface(driverSession.page, opts)).isUsable;
      const observerAliveAfterJoin = (await sampleSurface(observerSession.page, opts)).isUsable;

      // Driver focuses editor and types a live edit; verify BOTH viewers actually receive it.
      const driverTarget = await resolveClickTarget(driverSession.page, opts);
      await driverSession.page.mouse.click(driverTarget.x, driverTarget.y);
      await driverSession.page.waitForTimeout(opts.settleMs);

      const drvWatch = driverSession.page.evaluate(
        ({ sel, roi, offset, timeoutMs }) =>
          window.__winCompare.waitForRoiChange(sel, roi, offset, 30, timeoutMs),
        { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 2500 },
      );
      const obsWatch = observerSession.page.evaluate(
        ({ sel, roi, offset, timeoutMs }) =>
          window.__winCompare.waitForRoiChange(sel, roi, offset, 30, timeoutMs),
        { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 2500 },
      );

      const marker = observerFirst ? 'DRV-B-2' : 'DRV-A-1';
      for (const ch of marker) {
        await driverSession.page.keyboard.press(ch);
        await driverSession.page.waitForTimeout(opts.typeDelayMs);
      }
      const [drvLiveUpdate, obsLiveUpdate] = await Promise.all([drvWatch, obsWatch]);
      await driverSession.page.waitForTimeout(Math.max(opts.settleMs, 250));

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

      // Run observer click/type/paste restrictions, driver-without-refocus, and
      // independent observer disconnect in BOTH join orders.
      const hostPreObsRes = await safeReadHostEditorState(opts, secrets);
      const drvPreObsWatch = driverSession.page.evaluate(
        ({ sel, roi, offset, timeoutMs }) =>
          window.__winCompare.waitForRoiChange(sel, roi, offset, 80, timeoutMs),
        { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 900 },
      );
      const obsPreObsWatch = observerSession.page.evaluate(
        ({ sel, roi, offset, timeoutMs }) =>
          window.__winCompare.waitForRoiChange(sel, roi, offset, 80, timeoutMs),
        { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 900 },
      );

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

      const [drvObsDelta, obsObsDelta] = await Promise.all([drvPreObsWatch, obsPreObsWatch]);
      const hostPostObsRes = await safeReadHostEditorState(opts, secrets);

      const driverSurfaceChangedByObserver = drvObsDelta.changed;
      const observerSurfaceChangedByObserver = obsObsDelta.changed;
      const hostUnchangedByObserver =
        hostPreObsRes.ok && hostPostObsRes.ok
          ? hostPostObsRes.state.text === hostPreObsRes.state.text &&
            hostPostObsRes.state.focused === hostPreObsRes.state.focused &&
            hostPostObsRes.state.selStart === hostPreObsRes.state.selStart &&
            hostPostObsRes.state.selEnd === hostPreObsRes.state.selEnd
          : null;

      // Verify Driver can still edit WITHOUT refocusing.
      const hostPreFollowupRes = hostPostObsRes.ok
        ? hostPostObsRes
        : await safeReadHostEditorState(opts, secrets);
      const drvFollowWatch = driverSession.page.evaluate(
        ({ sel, roi, offset, timeoutMs }) =>
          window.__winCompare.waitForRoiChange(sel, roi, offset, 30, timeoutMs),
        { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 2000 },
      );
      for (const ch of 'OK') {
        await driverSession.page.keyboard.press(ch);
        await driverSession.page.waitForTimeout(opts.typeDelayMs);
      }
      const drvFollowDelta = await drvFollowWatch;
      const hostPostFollowupRes = await safeReadHostEditorState(opts, secrets);

      const driverStillFunctionalWithoutRefocus = editVerdict(
        drvFollowDelta.changed,
        hostPreFollowupRes,
        hostPostFollowupRes,
        'OK',
      );

      const observerAttemptPng = await captureSurfacePng(
        observerSession.page,
        opts,
        path.join(outDir, `second-viewer-observer-attempt-${suffix}.png`),
      );

      // Observer mutation is judged only from observer-caused signals; driver
      // continuity is reported separately and never implies observer mutation.
      const observerMutated = classifyObserverMutation({
        driverSurfaceChangedByObserver,
        observerSurfaceChangedByObserver,
        hostUnchangedByObserver,
      });

      let classification;
      let unprovenReason = null;
      if (observerMutated) {
        classification = 'transport_gap_unrestricted_observer';
      } else if (targetCfg.observerClientViewOnlyToggle) {
        classification = 'client_toggle_server_enforcement_unproven';
        unprovenReason = 'client_view_only_toggle_present';
      } else if (opts.transport === 'novnc' && !targetCfg.vncPasswordsDistinct) {
        classification = 'enforcement_unproven';
        unprovenReason = 'missing_or_equal_vnc_passwords';
      } else if (hostUnchangedByObserver === null) {
        classification = 'enforcement_unproven';
        unprovenReason = opts.readbackCmd ? 'readback_cmd_failed' : 'readback_cmd_not_provided';
      } else {
        classification = 'enforced_read_only';
      }

      const observerRestrictionResult = {
        classification,
        unprovenReason,
        observerClientViewOnlyToggle: targetCfg.observerClientViewOnlyToggle,
        driverSurfaceChangedByObserver,
        observerSurfaceChangedByObserver,
        hostUnchangedByObserver,
        driverStillFunctionalWithoutRefocus,
        driverDisplaced:
          driverStillFunctionalWithoutRefocus === null ? null : !driverStillFunctionalWithoutRefocus,
        artifacts: { observerAttemptPng },
      };

      // Disconnect Watch independently and verify Driver continuity.
      await observerSession.context.close();
      observerClosed = true;
      await driverSession.page.waitForTimeout(opts.settleMs);
      const hostPreDiscRes = await safeReadHostEditorState(opts, secrets);
      const drvDiscWatch = driverSession.page.evaluate(
        ({ sel, roi, offset, timeoutMs }) =>
          window.__winCompare.waitForRoiChange(sel, roi, offset, 30, timeoutMs),
        { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 2000 },
      );
      for (const ch of 'CONT') {
        await driverSession.page.keyboard.press(ch);
        await driverSession.page.waitForTimeout(opts.typeDelayMs);
      }
      const drvDiscDelta = await drvDiscWatch;
      const hostPostDiscRes = await safeReadHostEditorState(opts, secrets);
      const independentDisconnectResult = {
        driverContinuityAfterObserverDisconnect: editVerdict(
          drvDiscDelta.changed,
          hostPreDiscRes,
          hostPostDiscRes,
          'CONT',
        ),
        note: 'Voluntary observer disconnect confirms continuity only; selective server revocation requires separate host-side verification.',
      };

      // Non-displacing requires the first-joined viewer to actually see the live edit
      // (a kicked viewer frozen on a stale canvas fails this check!).
      const firstJoinedViewerSawLiveEdit = observerFirst
        ? obsLiveUpdate.changed
        : drvLiveUpdate.changed;
      const nonDisplacing =
        driverAliveAfterJoin &&
        observerAliveAfterJoin &&
        firstJoinedViewerSawLiveEdit &&
        drvLiveUpdate.changed &&
        obsLiveUpdate.changed &&
        hostUnchangedByObserver !== false;

      return {
        order: orderName,
        driverFirstFrameMs: driverFirstFrame.firstFrameMs,
        observerFirstFrameMs: observerFirstFrame.firstFrameMs,
        nonDisplacing,
        firstJoinedViewerSawLiveEdit,
        driverAliveAfterJoin,
        observerAliveAfterJoin,
        driverEditVisibleOnDriver: drvLiveUpdate.changed,
        driverEditVisibleOnObserver: obsLiveUpdate.changed,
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
    observerIsolation: worstIsolationStatus([
      driverThenObserver.observerRestrictions.classification,
      observerThenDriver.observerRestrictions.classification,
    ]),
    driverContinuityAfterObserverDisconnectBothOrders: allTriState([
      driverThenObserver.independentDisconnect.driverContinuityAfterObserverDisconnect,
      observerThenDriver.independentDisconnect.driverContinuityAfterObserverDisconnect,
    ]),
    orders: {
      driverThenObserver,
      observerThenDriver,
    },
  };
}

/**
 * Tri-state edit verdict: true/false when both host readbacks succeeded, null
 * (unproven) when either is missing or failed. Pixel change alone never proves a landed edit.
 */
export function editVerdict(visualChanged, hostPreRes, hostPostRes, expectedInserted) {
  if (!hostPreRes?.ok || !hostPostRes?.ok) return null;
  return Boolean(
    visualChanged &&
      verifyTextInsertionAtSelection(hostPreRes.state, hostPostRes.state, expectedInserted),
  );
}

/** Rolls up tri-state legs: false if any leg is false, null if any is null, else true. */
export function allTriState(legs) {
  if (legs.some((v) => v === false)) return false;
  if (legs.some((v) => v === null || v === undefined)) return null;
  return true;
}

/** True when any observer-caused signal shows the observer mutated the session. */
export function classifyObserverMutation({
  driverSurfaceChangedByObserver,
  observerSurfaceChangedByObserver,
  hostUnchangedByObserver,
}) {
  return (
    driverSurfaceChangedByObserver ||
    observerSurfaceChangedByObserver ||
    hostUnchangedByObserver === false
  );
}

/**
 * Selection-aware insertion oracle. The host editor inserts at the caret, so
 * the expected result is: unchanged prefix + inserted text + unchanged suffix.
 * Fails closed when the caret/selection is unavailable or inconsistent.
 */
export function verifyTextInsertionAtSelection(beforeState, afterState, expectedInserted) {
  if (!beforeState || !afterState) return false;
  if (typeof beforeState.text !== 'string' || typeof afterState.text !== 'string') return false;
  if (typeof expectedInserted !== 'string') return false;
  const { selStart, selEnd } = beforeState;
  if (!Number.isInteger(selStart) || !Number.isInteger(selEnd)) return false;
  if (!(selStart >= 0 && selStart <= selEnd && selEnd <= beforeState.text.length)) return false;
  const prefix = beforeState.text.slice(0, selStart);
  const suffix = beforeState.text.slice(selEnd);
  return afterState.text === prefix + expectedInserted + suffix;
}

/**
 * Maps a logical host/intrinsic coordinate (logicalX, logicalY) onto CSS
 * viewport coordinates inside the rendered <canvas>/<video> bounding rect.
 */
export function mapLogicalHostPointToCss(rect, intrinsicWidth, intrinsicHeight, logicalX, logicalY) {
  const scaleX = intrinsicWidth > 0 && rect.width > 0 ? rect.width / intrinsicWidth : 1;
  const scaleY = intrinsicHeight > 0 && rect.height > 0 ? rect.height / intrinsicHeight : 1;
  return {
    x: Math.round(rect.x + logicalX * scaleX),
    y: Math.round(rect.y + logicalY * scaleY),
  };
}

async function waitForIntrinsicDimensions(page, opts, targetW, targetH, timeoutMs = 2000) {
  const start = performance.now();
  let lastSample = null;
  while (performance.now() - start < timeoutMs) {
    lastSample = await sampleSurface(page, opts);
    if (
      lastSample.found &&
      Math.abs((lastSample.intrinsicWidth || 0) - targetW) <= 2 &&
      Math.abs((lastSample.intrinsicHeight || 0) - targetH) <= 2
    ) {
      return {
        matched: true,
        resizeMs: Math.round((performance.now() - start) * 100) / 100,
        sample: lastSample,
      };
    }
    await page.waitForTimeout(30);
  }
  lastSample = await sampleSurface(page, opts);
  return { matched: false, resizeMs: null, sample: lastSample };
}

async function runResizeScenario(browser, opts, targetCfg, outDir, secrets) {
  const useHostResize = Boolean(opts.resizeCmd);
  const targets = useHostResize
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

  const { context, page } = await createConfiguredContext(browser, opts, targets[0]);
  try {
    const { firstFrameMs } = await navigateAndMeasureFirstFrame(
      page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
      secrets,
    );

    // Establish logical host editor point P = (logicalX, logicalY), seed a 40+ char
    // line, and record pre-resize baselineSelStart when clicking P.
    const preSample = await sampleSurface(page, opts);
    const logicalPoint = {
      x:
        opts.editorX !== null
          ? opts.editorX
          : Math.round((preSample.intrinsicWidth || preSample.rect.width) / 2),
      y:
        opts.editorY !== null
          ? opts.editorY
          : Math.round((preSample.intrinsicHeight || preSample.rect.height) / 2),
    };
    const preCssTarget = mapLogicalHostPointToCss(
      preSample.rect,
      preSample.intrinsicWidth,
      preSample.intrinsicHeight,
      logicalPoint.x,
      logicalPoint.y,
    );
    await page.mouse.click(preCssTarget.x, preCssTarget.y);
    await page.waitForTimeout(opts.settleMs);
    const seedLine = 'RESIZE-INVARIANCE-SEED-0123456789-ABCDEFGH';
    for (const ch of seedLine) {
      await page.keyboard.press(ch);
      await page.waitForTimeout(Math.min(opts.typeDelayMs, 10));
    }
    await page.waitForTimeout(opts.settleMs);

    // Click P pre-resize and record baselineSelStart.
    await page.mouse.click(preCssTarget.x, preCssTarget.y);
    await page.waitForTimeout(opts.settleMs);
    const baselineReadbackRes = await safeReadHostEditorState(opts, secrets);
    const baselineSelStart =
      baselineReadbackRes.ok && baselineReadbackRes.state.focused
        ? baselineReadbackRes.state.selStart
        : null;

    const steps = [];
    let postResizeEndSelStart = null;
    let postResizeClickSelStart = null;
    let postResizeClickTargetVerified = null;
    const clickToleranceChars = 1;

    for (let i = 0; i < targets.length; i += 1) {
      const vp = targets[i];
      let hostResizeResult = null;
      let matchResult;

      if (i > 0) {
        if (useHostResize) {
          hostResizeResult = await safeInvokeHostResize(opts, vp.width, vp.height, secrets);
          await page.setViewportSize(vp);
          matchResult = await waitForIntrinsicDimensions(page, opts, vp.width, vp.height, 2000);
        } else {
          await page.setViewportSize(vp);
          matchResult = await waitForIntrinsicDimensions(page, opts, vp.width, vp.height, 2000);
        }
      } else {
        matchResult = await waitForIntrinsicDimensions(page, opts, vp.width, vp.height, 1000);
      }

      const sample = matchResult.sample;
      const clipped =
        !sample.rect ||
        sample.rect.width <= 0 ||
        sample.rect.height <= 0 ||
        sample.rect.width > vp.width + 2 ||
        sample.rect.height > vp.height + 2;

      // At the resized resolution (step 1), run the click-targeting invariance oracle:
      // move caret to End, then click the exact same logical point P mapped through
      // post-resize (rect, intrinsicWidth, intrinsicHeight) and verify |delta| <= 1.
      if (i === 1) {
        await page.keyboard.press('End');
        await page.waitForTimeout(opts.settleMs);
        const endReadbackRes = await safeReadHostEditorState(opts, secrets);
        postResizeEndSelStart = endReadbackRes.ok ? endReadbackRes.state.selStart : null;

        const postCssTarget = mapLogicalHostPointToCss(
          sample.rect,
          sample.intrinsicWidth,
          sample.intrinsicHeight,
          logicalPoint.x,
          logicalPoint.y,
        );
        await page.mouse.click(postCssTarget.x, postCssTarget.y);
        await page.waitForTimeout(opts.settleMs);
        const afterClickRes = await safeReadHostEditorState(opts, secrets);
        postResizeClickSelStart = afterClickRes.ok ? afterClickRes.state.selStart : null;

        if (baselineReadbackRes.ok && afterClickRes.ok) {
          const endMovedAway =
            postResizeEndSelStart !== null &&
            baselineSelStart !== null &&
            postResizeEndSelStart !== baselineSelStart;
          postResizeClickTargetVerified = Boolean(
            afterClickRes.state.focused &&
              baselineSelStart !== null &&
              postResizeClickSelStart !== null &&
              endMovedAway &&
              Math.abs(postResizeClickSelStart - baselineSelStart) <= clickToleranceChars,
          );
        }
      }

      const png = await captureSurfacePng(
        page,
        opts,
        path.join(outDir, `resize-${i}-${vp.width}x${vp.height}.png`),
      );

      steps.push({
        target: vp,
        hostResizeInvoked: useHostResize && i > 0,
        hostResizeOk: hostResizeResult ? hostResizeResult.ok : null,
        hostResizeErrorKind: hostResizeResult && !hostResizeResult.ok ? hostResizeResult.errorKind : null,
        hostResizeError: hostResizeResult && !hostResizeResult.ok ? hostResizeResult.error : null,
        intrinsicMatchesTarget: matchResult.matched,
        resizeMs: i > 0 ? matchResult.resizeMs : 0,
        isUsable: sample.isUsable,
        clipped,
        renderedWidth: sample.rect?.width || 0,
        renderedHeight: sample.rect?.height || 0,
        intrinsicWidth: sample.intrinsicWidth || 0,
        intrinsicHeight: sample.intrinsicHeight || 0,
        png,
      });
    }

    const distinctIntrinsicSizes = new Set(
      steps.map((s) => `${s.intrinsicWidth}x${s.intrinsicHeight}`),
    ).size;

    // Return caret to end of text before verifying post-resize edit lands cleanly.
    await page.keyboard.press('End');
    await page.waitForTimeout(opts.settleMs);
    const hostPreEditRes = await safeReadHostEditorState(opts, secrets);

    const editorOffset = { x: opts.editorX, y: opts.editorY };
    const editWatch = page.evaluate(
      ({ sel, roi, offset, timeoutMs }) =>
        window.__winCompare.waitForRoiChange(sel, roi, offset, 30, timeoutMs),
      { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 2000 },
    );
    for (const ch of 'RESIZE-OK') {
      await page.keyboard.press(ch);
      await page.waitForTimeout(opts.typeDelayMs);
    }
    const editDelta = await editWatch;
    const hostAfterEditRes = await safeReadHostEditorState(opts, secrets);
    const postEditPng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'resize-post-edit.png'),
    );

    const resizeStepsAfterInitial = steps.slice(1);
    return {
      status: 'completed',
      resizeMode: useHostResize ? 'host_display_resize_cmd' : 'browser_viewport_resize',
      firstFrameMs,
      adaptedAcrossViewports: distinctIntrinsicSizes >= 2,
      allIntrinsicMatchedTarget: resizeStepsAfterInitial.every((s) => s.intrinsicMatchesTarget),
      anyClipped: steps.some((s) => s.clipped),
      allUsable: steps.every((s) => s.isUsable),
      baselineSelStart,
      postResizeEndSelStart,
      postResizeClickSelStart,
      clickToleranceChars,
      postResizeClickTargetVerified,
      postResizeEditLanded: editVerdict(
        editDelta.changed,
        hostPreEditRes,
        hostAfterEditRes,
        'RESIZE-OK',
      ),
      steps,
      artifacts: { postEditPng },
    };
  } finally {
    await context.close();
  }
}

async function runReconnectScenario(browser, opts, targetCfg, outDir, secrets) {
  let preSample;
  let hostBeforeRes;
  let beforePng;

  const firstSession = await createConfiguredContext(browser, opts);
  try {
    await navigateAndMeasureFirstFrame(
      firstSession.page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
      secrets,
    );
    const target = await resolveClickTarget(firstSession.page, opts);
    await firstSession.page.mouse.click(target.x, target.y);
    await firstSession.page.waitForTimeout(opts.settleMs);
    for (const ch of 'RECONNECT-DRAFT') {
      await firstSession.page.keyboard.press(ch);
      await firstSession.page.waitForTimeout(opts.typeDelayMs);
    }
    await firstSession.page.waitForTimeout(Math.max(opts.settleMs, 200));
    preSample = await sampleSurface(firstSession.page, opts);
    hostBeforeRes = await safeReadHostEditorState(opts, secrets);
    beforePng = await captureSurfacePng(
      firstSession.page,
      opts,
      path.join(outDir, 'reconnect-before.png'),
    );
  } finally {
    await firstSession.context.close();
  }

  const secondSession = await createConfiguredContext(browser, opts);
  try {
    const { firstFrameMs: reconnectMs, sample: postSample } =
      await navigateAndMeasureFirstFrame(
        secondSession.page,
        targetCfg.url,
        opts,
        targetCfg.ctrlPass,
        secrets,
      );
    await secondSession.page.waitForTimeout(opts.settleMs);
    const hostAfterRes = await safeReadHostEditorState(opts, secrets);
    const afterPng = await captureSurfacePng(
      secondSession.page,
      opts,
      path.join(outDir, 'reconnect-after.png'),
    );

    const exactDigestMatch = postSample.digest === preSample.digest;
    const visualSimilarity = gridSimilarity(preSample.coarseGrid, postSample.coarseGrid);
    const hostDraftAndCaretPreserved =
      hostBeforeRes.ok && hostAfterRes.ok
        ? hostAfterRes.state.text === hostBeforeRes.state.text &&
          hostAfterRes.state.selStart === hostBeforeRes.state.selStart &&
          hostAfterRes.state.selEnd === hostBeforeRes.state.selEnd
        : null;

    const target = await resolveClickTarget(secondSession.page, opts);
    await secondSession.page.mouse.click(target.x, target.y);
    await secondSession.page.waitForTimeout(opts.settleMs);
    // Read after the click settles: the click moves the caret.
    const hostPreEditRes = await safeReadHostEditorState(opts, secrets);
    const editorOffset = { x: opts.editorX, y: opts.editorY };
    const editWatch = secondSession.page.evaluate(
      ({ sel, roi, offset, timeoutMs }) =>
        window.__winCompare.waitForRoiChange(sel, roi, offset, 30, timeoutMs),
      { sel: opts.canvasSelector, roi: opts.roi, offset: editorOffset, timeoutMs: 2000 },
    );
    for (const ch of 'RECONNECT-EDIT') {
      await secondSession.page.keyboard.press(ch);
      await secondSession.page.waitForTimeout(opts.typeDelayMs);
    }
    const editDelta = await editWatch;
    const hostPostEditRes = await safeReadHostEditorState(opts, secrets);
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
      postReconnectEditLanded: editVerdict(
        editDelta.changed,
        hostPreEditRes,
        hostPostEditRes,
        'RECONNECT-EDIT',
      ),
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

async function runLockPrivacyScenario(browser, opts, targetCfg, outDir, secrets) {
  const { context, page } = await createConfiguredContext(browser, opts);
  try {
    const { firstFrameMs } = await navigateAndMeasureFirstFrame(
      page,
      targetCfg.url,
      opts,
      targetCfg.ctrlPass,
      secrets,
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
    const hostPreLockRes = await safeReadHostEditorState(opts, secrets);
    const beforePng = await captureSurfacePng(
      page,
      opts,
      path.join(outDir, 'lock-before.png'),
    );

    const waitMs = opts.waitForLockMs !== null ? opts.waitForLockMs : opts.lockCmd ? 2000 : 5000;

    // Measure maskLatencyMs from lock dispatch and require a large-area mask/clear
    // (immune to small-area blinking caret updates).
    const lockTriggerTs = await page.evaluate(() => performance.now());
    const maskWatcher = page.evaluate(
      ({ sel, grid, buckets, timeoutMs }) =>
        window.__winCompare.waitForLargeAreaMask(sel, grid, buckets, timeoutMs),
      {
        sel: opts.canvasSelector,
        grid: preLockSample.coarseGrid,
        buckets: preLockSample.uniqueColorBuckets,
        timeoutMs: waitMs,
      },
    );

    let lockCmdExitCode = null;
    let lockCmdErrorKind = null;
    let lockCmdError = null;
    if (opts.lockCmd) {
      try {
        await execAsync(opts.lockCmd, { timeout: Math.max(waitMs, 5000) });
        lockCmdExitCode = 0;
      } catch (err) {
        lockCmdExitCode = typeof err?.code === 'number' ? err.code : 1;
        lockCmdErrorKind = 'lock_cmd_failed';
        lockCmdError = formatHelperExecFailure('lock_cmd_failed', err);
      }
    } else {
      console.error(`[lock-privacy] Waiting ${waitMs}ms for host session lock...`);
    }

    if (lockCmdErrorKind) {
      // Do not wait for mask or misclassify a failed host lock command as a privacy leak.
      await maskWatcher.catch(() => {});
      return {
        status: 'failed',
        firstFrameMs,
        lockCmdProvided: true,
        lockCmdExitCode,
        errorKind: lockCmdErrorKind,
        error: lockCmdError,
        classification: 'lock_command_failed',
        staleFrameLeak: null,
        lockPixelsRetained: false,
        artifacts: {
          beforePng,
        },
      };
    }

    const maskResult = await maskWatcher;
    const postLockSample = await sampleSurface(page, opts);

    // Probe post-lock input availability without unlocking or retaining lock pixels.
    await page.keyboard.press('X').catch(() => {});
    await page.waitForTimeout(150);
    const hostPostLockRes = await safeReadHostEditorState(opts, secrets);
    let postLockInputBlocked = null;
    let postLockReadbackStatus = 'not_configured';
    if (opts.readbackCmd) {
      if (hostPreLockRes.ok && hostPostLockRes.ok) {
        postLockInputBlocked = hostPostLockRes.state.text === hostPreLockRes.state.text;
        postLockReadbackStatus = 'ok';
      } else {
        postLockInputBlocked = null;
        postLockReadbackStatus = 'unavailable_after_lock';
      }
    }

    const classification = maskResult.masked
      ? 'masked_or_cleared'
      : 'stale_frame_privacy_leak';

    const maskLatencyMs =
      maskResult.masked && maskResult.maskedTs !== null
        ? Math.round(Math.max(0, maskResult.maskedTs - lockTriggerTs) * 100) / 100
        : null;

    return {
      status: 'completed',
      firstFrameMs,
      lockCmdProvided: Boolean(opts.lockCmd),
      lockCmdExitCode,
      lockCmdErrorKind,
      waitForLockMs: waitMs,
      classification,
      staleFrameLeak: classification === 'stale_frame_privacy_leak',
      changedCellFraction: maskResult.changedCellFraction,
      bucketCollapse: maskResult.bucketCollapse,
      surfaceClearedOrBlank: !postLockSample.isUsable,
      maskLatencyMs,
      postLockInputBlocked,
      postLockReadbackStatus,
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
  const secrets = collectSecrets(opts, targetCfg, env);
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
  const reportPath = path.join(opts.outDir, 'report.json');

  const networkShaping =
    opts.network === 'constrained'
      ? { http: 'cdp', websocket: 'unverified', webrtc: 'not_shaped' }
      : { http: 'none', websocket: 'none', webrtc: 'none' };

  async function runScenarioSafely(name, fn) {
    try {
      results[name] = await fn();
    } catch (err) {
      results[name] = {
        status: 'failed',
        errorKind: 'scenario_error',
        error: sanitizeError(err, secrets),
      };
    }
  }

  let report;
  try {
    for (const sc of scenariosToRun) {
      if (sc === 'typing') {
        await runScenarioSafely('typing', () =>
          runTypingScenario(browser, opts, targetCfg, opts.outDir, secrets),
        );
      } else if (sc === 'second-viewer') {
        await runScenarioSafely('second-viewer', () =>
          runSecondViewerScenario(browser, opts, targetCfg, opts.outDir, secrets),
        );
      } else if (sc === 'resize') {
        await runScenarioSafely('resize', () =>
          runResizeScenario(browser, opts, targetCfg, opts.outDir, secrets),
        );
      } else if (sc === 'reconnect') {
        await runScenarioSafely('reconnect', () =>
          runReconnectScenario(browser, opts, targetCfg, opts.outDir, secrets),
        );
      } else if (sc === 'lock-privacy') {
        await runScenarioSafely('lock-privacy', () =>
          runLockPrivacyScenario(browser, opts, targetCfg, opts.outDir, secrets),
        );
      }
    }

    if (opts.scenario === 'all') {
      if (opts.lockCmd) {
        await runScenarioSafely('lock-privacy', () =>
          runLockPrivacyScenario(browser, opts, targetCfg, opts.outDir, secrets),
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
    await browser.close().catch(() => {});
    report = {
      schemaVersion: 3,
      startedAt,
      completedAt: new Date().toISOString(),
      config: {
        transport: opts.transport,
        url: sanitizeUrl(targetCfg.url),
        observerUrl: sanitizeUrl(targetCfg.observerUrl),
        urlSource: targetCfg.urlSource,
        vncPasswordsConfigured: targetCfg.vncPasswordsConfigured,
        vncPasswordsDistinct: targetCfg.vncPasswordsDistinct,
        observerClientViewOnlyToggle: targetCfg.observerClientViewOnlyToggle,
        scenario: opts.scenario,
        network: opts.network,
        networkProfile:
          opts.network === 'constrained' ? CONSTRAINED_NETWORK_PROFILE : 'lan-unthrottled',
        networkShaping,
        canvasSelector: opts.canvasSelector || 'auto(canvas,video across Shadow DOM)',
        editorTarget:
          opts.editorX !== null ? { x: opts.editorX, y: opts.editorY } : 'auto(surface-center)',
        roi: opts.roi || 'auto(full-res-centered-on-editor)',
        typeDelayMs: opts.typeDelayMs,
        burstDelayMs: opts.burstDelayMs,
        outDir: opts.outDir,
        readbackCmdProvided: Boolean(opts.readbackCmd),
        resizeCmdProvided: Boolean(opts.resizeCmd),
        lockCmdProvided: Boolean(opts.lockCmd),
      },
      scenarios: results,
    };
    await fs.writeFile(reportPath, `${JSON.stringify(report, null, 2)}\n`, 'utf8');
  }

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
  --network=lan|constrained           Network profile (default: lan; constrained uses CDP HTTP shaping only)
  --editor-x=<px> --editor-y=<px>     Click offset inside surface to focus editor (default: center)
  --roi=<x,y,w,h>                     Full-resolution surface ROI for caret-exclusive typing latency proxy
  --canvas-selector=<css>             CSS selector for surface (default: auto-detect canvas/video across Shadow DOM)
  --out-dir=<path>                    Output directory for report.json and surface PNGs (default: /tmp/win-compare-evidence)
  --chromium=<path>                   Explicit Chromium binary path
  --type-delay-ms=<ms>                Delay between isolated synthetic keystrokes (default: 40)
  --text=<string>                     Isolated synthetic string (default: WinCompare-Orchid-0123-abc)
  --burst-text=<string>               Separate mixed-case burst string (default: WinBurst-Orchid-0123-XyZ)
  --burst-delay-ms=<ms>               Inter-key delay for mixed-case burst (default: 30)
  --caret-calibration-ms=<ms>         Idle ROI calibration window to exclude blinking caret (default: 650)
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
  const targetCfg = resolveTargetConfig(opts, process.env);
  const secrets = collectSecrets(opts, targetCfg, process.env);
  try {
    const { report, reportPath } = await runComparison(opts, process.env);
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
  } catch (err) {
    console.error(`[windows-compare] ERROR: ${sanitizeError(err, secrets)}`);
    process.exit(1);
  }
}

const isDirectRun =
  process.argv[1] && path.resolve(process.argv[1]) === path.resolve(__filename);

if (isDirectRun) {
  main().catch((err) => {
    const fallbackSecrets = [
      process.env.TR_URL,
      process.env.NOVNC_URL,
      process.env.VNC_CTRL_PASS,
      process.env.VNC_VIEW_PASS,
    ];
    console.error(`[windows-compare] ERROR: ${sanitizeError(err, fallbackSecrets)}`);
    process.exit(1);
  });
}
