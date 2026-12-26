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
 * Tests for trusted-chrome in-app modification requests (`POST /app/modify`)
 * and the interactive-app reload banner (Auto-reload on idle / Manual toggle +
 * always-available Reload now button).
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { APP_ACTION_MODIFY } from '../../client/artifacts-app.js';
import { ArtifactAppController, type ArtifactAppStateSnapshot } from './app-controller.js';
import type { ScionAppPanel } from './app-panel.js';

function makeJsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeMockIframe() {
  let transferredPort: MessagePort | null = null;
  let bootMsg: Record<string, unknown> | null = null;
  const iframe = document.createElement('iframe');
  Object.defineProperty(iframe, 'contentWindow', {
    configurable: true,
    value: {
      postMessage(msg: unknown, _origin: string, transfer?: Transferable[]) {
        bootMsg = msg as Record<string, unknown>;
        if (transfer && transfer[0]) {
          transferredPort = transfer[0] as MessagePort;
          transferredPort.start();
        }
      },
    },
  });
  return {
    iframe,
    getPort: () => transferredPort!,
    getBoot: () => bootMsg as { mountId: string; generation: number },
  };
}

describe('ArtifactAppController in-app modification', () => {
  const origFetch = globalThis.fetch;

  beforeEach(() => {
    window.sessionStorage.clear();
  });

  afterEach(() => {
    globalThis.fetch = origFetch;
    window.sessionStorage.clear();
    document.body.innerHTML = '';
  });

  it('exposes canModify from /app/load, submits to /app/modify, and surfaces observedCurrentSeq from /wait', async () => {
    const modifyBodies: Array<Record<string, unknown>> = [];
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            currentSeq: 1,
            ownerDisplayName: 'Timechat Agent',
            ownerAvailability: 'available',
            digest: 'digest-v1',
            actions: [],
            enabled: true,
            canModify: true,
            binding: 'binding-v1',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      if (url.endsWith('/app/modify')) {
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        modifyBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
        return Promise.resolve(
          makeJsonResponse(
            {
              id: 'req-mod-1',
              seq: 1,
              state: 'queued',
              revision: 1,
              deadline: new Date(Date.now() + 300_000).toISOString(),
            },
            202
          )
        );
      }
      if (url.includes('/app/requests/req-mod-1/wait')) {
        return Promise.resolve(
          makeJsonResponse({
            id: 'req-mod-1',
            seq: 1,
            currentSeq: 2,
            action: APP_ACTION_MODIFY,
            state: 'completed',
            revision: 2,
            createdAt: new Date().toISOString(),
            deadline: new Date(Date.now() + 300_000).toISOString(),
            result: { summary: 'Added country flag emojis.' },
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    }) as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
      viewerId: 'user-ada',
    });

    expect(snap!.canModify).toBe(true);
    expect(snap!.observedCurrentSeq).toBe(1);

    ctrl.openModifyComposer();
    expect(snap!.modifyComposerOpen).toBe(true);

    const ok = await ctrl.submitModifyRequest('  Add country flag emojis  ');
    expect(ok).toBe(true);
    expect(modifyBodies).toHaveLength(1);
    expect(modifyBodies[0].instructions).toBe('Add country flag emojis');
    expect(modifyBodies[0].binding).toBe('binding-v1');
    expect(snap!.modifyComposerOpen).toBe(false);

    await vi.waitFor(() => {
      expect(snap!.activeRequest?.state).toBe('completed');
    });
    expect(snap!.activeRequest?.action).toBe(APP_ACTION_MODIFY);
    expect(snap!.observedCurrentSeq).toBe(2);

    ctrl.destroy();
  });

  it('refuses openModifyComposer and submitModifyRequest when canModify is false', async () => {
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.endsWith('/app/load')) {
        return Promise.resolve(
          makeJsonResponse({
            seq: 1,
            currentSeq: 1,
            ownerDisplayName: 'Timechat Agent',
            actions: [],
            enabled: true,
            canModify: false,
            binding: 'binding-v1',
            expiresAt: new Date(Date.now() + 300_000).toISOString(),
          })
        );
      }
      return Promise.resolve(makeJsonResponse({}, 404));
    });
    globalThis.fetch = fetchMock as unknown as typeof fetch;

    let snap: ArtifactAppStateSnapshot | null = null;
    const ctrl = new ArtifactAppController((s) => {
      snap = s;
    });
    const mock = makeMockIframe();
    await ctrl.mount(mock.iframe, {
      artifactId: 'art-1',
      seq: 1,
      isCurrentVersion: true,
      allowedFiles: ['index.html'],
    });

    expect(snap!.canModify).toBe(false);
    ctrl.openModifyComposer();
    expect(snap!.modifyComposerOpen).toBe(false);

    const ok = await ctrl.submitModifyRequest('Try unauthorized edit');
    expect(ok).toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(1); // Only /app/load, never /app/modify.
    ctrl.destroy();
  });
});

describe('scion-app-panel edit composer and reload banner', () => {
  beforeAll(async () => {
    await import('./app-panel.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('hides Edit app button when canModify is false and shows composer when canModify is true', async () => {
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    panel.isCurrentVersion = true;
    panel.appEnabled = true;
    panel.canModify = false;
    document.body.appendChild(panel);
    await panel.updateComplete;

    expect(panel.shadowRoot!.querySelector('[data-testid="app-edit-toggle"]')).toBeNull();

    panel.canModify = true;
    await panel.updateComplete;
    const editBtn = panel.shadowRoot!.querySelector(
      '[data-testid="app-edit-toggle"]'
    ) as HTMLButtonElement;
    expect(editBtn).not.toBeNull();

    let openFired = false;
    panel.addEventListener('app-modify-open', () => {
      openFired = true;
    });
    editBtn.click();
    expect(openFired).toBe(true);

    panel.modifyComposerOpen = true;
    await panel.updateComplete;
    const textarea = panel.shadowRoot!.querySelector(
      '[data-testid="app-modify-input"]'
    ) as HTMLTextAreaElement;
    expect(textarea).not.toBeNull();

    let submitted = '';
    panel.addEventListener('app-modify-submit', ((e: CustomEvent<{ instructions: string }>) => {
      submitted = e.detail.instructions;
    }) as EventListener);

    textarea.value = 'Add flag emojis';
    textarea.dispatchEvent(new Event('input', { bubbles: true }));
    await panel.updateComplete;

    const submitBtn = panel.shadowRoot!.querySelector(
      '[data-testid="app-modify-submit"]'
    ) as HTMLButtonElement;
    expect(submitBtn.disabled).toBe(false);
    submitBtn.click();
    expect(submitted).toBe('Add flag emojis');
  });

  it('renders reload banner with Auto-reload on idle / Manual toggle and always-available Reload now button', async () => {
    const panel = document.createElement('scion-app-panel') as ScionAppPanel;
    panel.artifactId = 'art-1';
    panel.viewedSeq = 1;
    panel.availableSeq = 1;
    panel.liveRefreshEnabled = true;
    panel.liveRefreshActive = false;
    document.body.appendChild(panel);
    await panel.updateComplete;

    expect(panel.shadowRoot!.querySelector('[data-testid="app-reload-banner"]')).toBeNull();

    // Newer version available in Manual mode.
    panel.availableSeq = 2;
    await panel.updateComplete;
    const banner = panel.shadowRoot!.querySelector('[data-testid="app-reload-banner"]');
    expect(banner?.textContent).toContain('v2 is ready.');
    const modeToggle = panel.shadowRoot!.querySelector(
      '[data-testid="app-reload-mode-toggle"]'
    ) as HTMLButtonElement;
    expect(modeToggle.getAttribute('aria-pressed')).toBe('false');
    expect(modeToggle.textContent?.trim()).toBe('Manual');

    let toggled = 0;
    let reloaded = 0;
    panel.addEventListener('app-live-toggle', () => toggled++);
    panel.addEventListener('app-live-reload', () => reloaded++);

    modeToggle.click();
    expect(toggled).toBe(1);

    // Switch to Auto-reload on idle while deferred: Reload now MUST remain visible & clickable!
    panel.liveRefreshActive = true;
    panel.deferredReload = true;
    await panel.updateComplete;
    expect(modeToggle.getAttribute('aria-pressed')).toBe('true');
    expect(modeToggle.textContent?.trim()).toBe('Auto-reload on idle');
    expect(banner?.textContent).toContain('will auto-reload when idle');

    const reloadNow = panel.shadowRoot!.querySelector(
      '[data-testid="app-reload-now"]'
    ) as HTMLButtonElement;
    expect(reloadNow).not.toBeNull();
    expect(reloadNow.disabled).toBe(false);
    reloadNow.click();
    expect(reloaded).toBe(1);
  });
});
