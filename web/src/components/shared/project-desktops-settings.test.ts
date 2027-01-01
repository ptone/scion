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

// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  deferredFetch,
  settle,
  type PendingRequest,
} from '../desktop/deferred-fetch.test-helper.js';
import './project-desktops-settings.js';
import type { ScionProjectDesktopsSettings } from './project-desktops-settings.js';

const RAW = 'raw hub detail broker-123';

function mount(canConfigure = true): ScionProjectDesktopsSettings {
  const el = document.createElement('scion-project-desktops-settings');
  el.projectId = 'p1';
  el.actorId = 'u1';
  el.canConfigure = canConfigure;
  document.body.appendChild(el);
  return el;
}

const find = (el: ScionProjectDesktopsSettings, id: string): HTMLElement | null =>
  el.shadowRoot!.querySelector(`[data-testid="${id}"]`);

const noticeText = (el: ScionProjectDesktopsSettings): string =>
  find(el, 'desktops-settings-notice')?.textContent?.trim() ?? '';

const toggle = (el: ScionProjectDesktopsSettings): HTMLInputElement =>
  find(el, 'desktops-enabled-switch') as HTMLInputElement;

async function choose(el: ScionProjectDesktopsSettings, checked: boolean): Promise<void> {
  toggle(el).checked = checked;
  toggle(el).dispatchEvent(new Event('sl-change'));
  await el.updateComplete;
}

const pressSave = (el: ScionProjectDesktopsSettings): void => {
  find(el, 'desktops-settings-save')!.click();
};

const puts = (requests: PendingRequest[]): PendingRequest[] =>
  requests.filter((r) => r.method === 'PUT');

async function loaded(
  enabled = false
): Promise<{ el: ScionProjectDesktopsSettings; requests: PendingRequest[] }> {
  const { requests } = deferredFetch();
  const el = mount();
  await settle();
  requests[0].reply(200, { enabled });
  await settle();
  return { el, requests };
}

describe('scion-project-desktops-settings', () => {
  afterEach(() => {
    document.body.replaceChildren();
    vi.restoreAllMocks();
  });

  it('offers only cleanup navigation, and reads nothing, without the capability', async () => {
    const { requests } = deferredFetch();
    const el = mount(false);
    await settle();
    expect(requests).toHaveLength(0);
    expect(toggle(el)).toBeNull();
    expect(find(el, 'desktops-cleanup-link')?.getAttribute('href')).toBe(
      '/projects/p1/desktop-cleanup'
    );
    expect(find(el, 'desktops-disable-warning')?.textContent).toContain('incurring charges');
  });

  it('claims success only after reading the saved value back, and saves once at a time', async () => {
    const { el, requests } = await loaded(false);
    await choose(el, true);
    pressSave(el);
    pressSave(el);
    await settle();
    expect(puts(requests)).toHaveLength(1);
    expect(puts(requests)[0].body).toEqual({ enabled: true, expectedEnabled: false });
    puts(requests)[0].reply(200, { enabled: true });
    await settle();
    expect(noticeText(el)).toBe('');
    requests[2].reply(200, { enabled: true });
    await settle();
    expect(noticeText(el)).toBe('Desktops enabled for this project.');
    expect(find(el, 'desktops-broker-readiness')?.textContent).toContain('unknown');
  });

  it.each([
    ['a stale expected value', 409, 'desktop_settings_stale', 'changed somewhere else'],
    ['a refusal', 403, 'forbidden', 'do not have permission'],
    ['an unrecognised failure', 502, 'x', 'is not certain'],
  ])('shows fixed copy after %s without resending', async (_name, status, code, copy) => {
    const { el, requests } = await loaded(false);
    await choose(el, true);
    pressSave(el);
    await settle();
    requests[1].reply(status, { error: { code, message: RAW } });
    await settle();
    requests[2].reply(200, { enabled: false });
    await settle();
    expect(noticeText(el)).toContain(copy);
    expect(noticeText(el)).toContain('currently disabled');
    expect(noticeText(el)).not.toContain(RAW);
    expect(puts(requests)).toHaveLength(1);
    expect(toggle(el).checked).toBe(false);
  });

  it('re-reads after a lost reply and does not invert or resend', async () => {
    const { el, requests } = await loaded(true);
    await choose(el, false);
    pressSave(el);
    await settle();
    requests[1].fail();
    await settle();
    requests[2].reply(200, { enabled: false });
    await settle();
    expect(noticeText(el)).toContain('is not certain');
    expect(noticeText(el)).toContain('currently disabled');
    expect(requests).toHaveLength(3);
  });

  it('reports an unconfirmed save and blocks further saves when the readback fails', async () => {
    const { el, requests } = await loaded(false);
    await choose(el, true);
    pressSave(el);
    await settle();
    requests[1].reply(200, { enabled: true });
    await settle();
    requests[2].fail();
    await settle();
    expect(noticeText(el)).toContain('could not be confirmed');
    expect(find(el, 'desktops-settings-save')!.hasAttribute('disabled')).toBe(true);
  });

  it.each<[string, (el: ScionProjectDesktopsSettings) => Promise<void>]>([
    [
      'a project change and return',
      async (el) => {
        el.projectId = 'p2';
        await el.updateComplete;
        el.projectId = 'p1';
      },
    ],
    [
      'authority loss and restoration',
      async (el) => {
        el.canConfigure = false;
        await el.updateComplete;
        el.canConfigure = true;
      },
    ],
    [
      'leaving and re-entry',
      (el) => {
        el.remove();
        document.body.appendChild(el);
        return Promise.resolve();
      },
    ],
  ])('drops a save reply that arrives after %s', async (_name, transition) => {
    const { el, requests } = await loaded(false);
    await choose(el, true);
    pressSave(el);
    await settle();
    const oldPut = requests[1];
    await transition(el);
    await el.updateComplete;
    await settle();
    // Read the value for the new context, then start a newer save.
    requests.at(-1)!.reply(200, { enabled: false });
    await settle();
    await choose(el, true);
    pressSave(el);
    await settle();
    const before = requests.length;

    oldPut.reply(200, { enabled: true });
    await settle();
    expect(requests).toHaveLength(before);
    expect(noticeText(el)).toBe('');
    expect(find(el, 'desktops-settings-save')!.hasAttribute('loading')).toBe(true);
  });
});
