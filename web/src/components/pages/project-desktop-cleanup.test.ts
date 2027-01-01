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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { PageData } from '../../shared/types.js';
import { DESKTOPS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import { showToast } from '../../utils/toast.js';
import {
  deferredFetch,
  settle,
  type PendingRequest,
} from '../desktop/deferred-fetch.test-helper.js';
import './project-desktop-cleanup.js';
import type { ScionPageProjectDesktopCleanup } from './project-desktop-cleanup.js';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));

type Page = ScionPageProjectDesktopCleanup;

const actor = (id: string): PageData => ({ user: { id } }) as PageData;
const item = (id: string, name = `name-${id}`) => ({ id, name, cleanup_state: 'active' });
const deleted = (id: string) => ({ id, status: 'deleted', already_deleted: false });

const rows = (el: Page): HTMLElement[] => [
  ...el.shadowRoot!.querySelectorAll<HTMLElement>('[data-testid="desktop-cleanup-row"]'),
];
const text = (el: Page): string => el.shadowRoot!.textContent ?? '';
const button = (el: Page, index = 0): HTMLElement => rows(el)[index].querySelector('sl-button')!;
const refresh = (el: Page): void => {
  el.shadowRoot!.querySelector<HTMLElement>('[data-testid="desktop-cleanup-refresh"]')!.click();
};
const last = (requests: PendingRequest[]): PendingRequest => requests.at(-1)!;

async function listed(items = [item('d1')]): Promise<{ el: Page; requests: PendingRequest[] }> {
  const { requests } = deferredFetch();
  const el = document.createElement('scion-page-project-desktop-cleanup');
  el.projectId = 'p1';
  el.pageData = actor('u1');
  document.body.appendChild(el);
  await settle();
  requests[0].reply(200, { items });
  await settle();
  return { el, requests };
}

describe('scion-page-project-desktop-cleanup', () => {
  beforeEach(() => setFeatureFlag(DESKTOPS_FLAG, true));
  afterEach(() => {
    document.body.replaceChildren();
    localStorage.clear();
    vi.restoreAllMocks();
    vi.mocked(showToast).mockClear();
  });

  it('lists the leftovers and removes one only on a confirmed Delete', async () => {
    const { el, requests } = await listed();
    expect(rows(el)[0].textContent).toContain('name-d1');
    button(el).click();
    await settle();
    expect(last(requests).method).toBe('DELETE');
    last(requests).reply(200, deleted('d1'));
    await settle();
    expect(rows(el)).toHaveLength(0);
    expect(text(el)).toContain('does not confirm that all broker');
  });

  it('keeps the rows and the pending retry when the same context is throttled', async () => {
    const { el, requests } = await listed();
    button(el).click();
    await settle();
    last(requests).reply(429, { error: { code: 'rate_limited' } });
    await settle();
    expect(button(el).textContent).toContain('Retry Delete');
    refresh(el);
    await settle();
    last(requests).reply(429, { error: { code: 'rate_limited' } });
    await settle();
    expect(text(el)).toContain('The Hub is busy');
    expect(button(el).textContent).toContain('Retry Delete');
  });

  it.each([
    [409, 'desktops_enabled', 'Desktops are enabled'],
    [403, 'forbidden', 'not available to you'],
    [404, 'not_found', 'not available to you'],
  ])('shows fixed copy and no names for %i %s', async (status, code, copy) => {
    const { el, requests } = await listed();
    refresh(el);
    await settle();
    last(requests).reply(status, { error: { code, message: 'raw hub detail' } });
    await settle();
    expect(text(el)).toContain(copy);
    expect(text(el)).not.toContain('name-d1');
    expect(text(el)).not.toContain('raw hub detail');
  });

  /** Each transition ends with the same values the page started with. */
  async function transition(kind: string, el: Page, requests: PendingRequest[]): Promise<void> {
    if (kind === 'project change') {
      el.projectId = 'p2';
      await el.updateComplete;
      el.projectId = 'p1';
    } else if (kind === 'actor change') {
      el.pageData = actor('u2');
      await el.updateComplete;
      el.pageData = actor('u1');
    } else if (kind === 'leaving and re-entry') {
      el.remove();
      document.body.appendChild(el);
    } else if (kind === 'flag off and on') {
      setFeatureFlag(DESKTOPS_FLAG, false);
      await el.updateComplete;
      setFeatureFlag(DESKTOPS_FLAG, true);
    } else {
      refresh(el);
      await settle();
      if (kind === 'opt-in and opt-out') {
        last(requests).reply(409, { error: { code: 'desktops_enabled' } });
      } else {
        last(requests).reply(403, { error: { code: 'forbidden' } });
      }
      await settle();
      refresh(el);
    }
    await el.updateComplete;
    await settle();
  }

  const TRANSITIONS = [
    'project change',
    'actor change',
    'leaving and re-entry',
    'flag off and on',
    'opt-in and opt-out',
    'authority loss and restoration',
  ];

  it.each(TRANSITIONS)('ignores a Delete reply from before %s', async (kind) => {
    const { el, requests } = await listed();
    button(el).click();
    await settle();
    const oldDelete = last(requests);
    await transition(kind, el, requests);
    last(requests).reply(200, { items: [item('d1'), item('d2')] });
    await settle();
    button(el, 1).click();
    await settle();
    const before = requests.length;

    oldDelete.reply(200, deleted('d1'));
    await settle();
    expect(showToast).not.toHaveBeenCalled();
    expect(rows(el)).toHaveLength(2);
    expect(button(el, 1).hasAttribute('loading')).toBe(true);
    expect(requests).toHaveLength(before);
  });

  it.each(TRANSITIONS)('ignores a list reply from before %s', async (kind) => {
    const { el, requests } = await listed();
    refresh(el);
    await settle();
    const oldList = last(requests);
    await transition(kind, el, requests);
    last(requests).reply(200, { items: [item('d2', 'current name')] });
    await settle();

    oldList.reply(200, { items: [item('d1', 'stale name')] });
    await settle();
    expect(text(el)).toContain('current name');
    expect(text(el)).not.toContain('stale name');
  });

  // Losing update access or ownership does not refuse the list: it filters it.
  it.each([
    [200, deleted('d1')],
    [403, { error: { code: 'forbidden' } }],
    [502, { error: { code: 'broker_teardown_failed' } }],
  ])('ignores a %i Delete reply for a row a later list no longer offers', async (status, body) => {
    const { el, requests } = await listed();
    button(el).click();
    await settle();
    const oldDelete = last(requests);
    refresh(el);
    await settle();
    last(requests).reply(200, { items: [] });
    await settle();
    expect(text(el)).not.toContain('name-d1');
    expect(text(el)).toContain('does not confirm that all broker');

    refresh(el);
    await settle();
    last(requests).reply(200, { items: [item('d2')] });
    await settle();
    button(el).click();
    await settle();
    const before = requests.length;

    oldDelete.reply(status, body);
    await settle();
    expect(showToast).not.toHaveBeenCalled();
    expect(text(el)).not.toContain('name-d1');
    expect(button(el).hasAttribute('loading')).toBe(true);
    expect(requests).toHaveLength(before);
  });

  it('does not bring a deleted row back when an earlier refresh answers late', async () => {
    const { el, requests } = await listed([item('d1'), item('d2')]);
    refresh(el);
    await settle();
    const earlier = last(requests);
    button(el).click();
    await settle();
    last(requests).reply(200, deleted('d1'));
    await settle();
    expect(text(el)).not.toContain('name-d1');
    // The superseded refresh is replaced, so the page still gets a current list.
    const replacement = last(requests);
    expect(replacement).not.toBe(earlier);
    expect(replacement.method).toBe('GET');

    earlier.reply(200, { items: [item('d1'), item('d2')] });
    await settle();
    expect(text(el)).not.toContain('name-d1');
    const refreshButton = el.shadowRoot!.querySelector('[data-testid="desktop-cleanup-refresh"]')!;
    expect(refreshButton.hasAttribute('loading')).toBe(true);

    replacement.reply(200, { items: [item('d2')] });
    await settle();
    expect(rows(el)).toHaveLength(1);
    expect(refreshButton.hasAttribute('loading')).toBe(false);
  });
});
