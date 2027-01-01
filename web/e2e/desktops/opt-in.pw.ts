// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * [COMPONENT] The project Desktops opt-in in a real browser: enable, reload,
 * list, disable, clean up, and disabling from another tab while a launch is
 * under way.
 */

import { test, expect, type Browser, type Page } from '@playwright/test';

import { readState, type DesktopsE2EState } from './state.js';

let state: DesktopsE2EState;

test.beforeAll(() => {
  state = readState();
});

async function signedInPage(browser: Browser, storageState: string): Promise<Page> {
  const ctx = await browser.newContext({ baseURL: state.hubUrl, storageState });
  return ctx.newPage();
}

const settingsPath = (): string => `/projects/${state.optInProjectId}/settings`;
const desktopsPath = (): string => `/projects/${state.optInProjectId}/desktops`;
const cleanupPath = (): string => `/projects/${state.optInProjectId}/desktop-cleanup`;

const optInSwitch = (page: Page) =>
  page.getByRole('switch', { name: 'Enable Desktops for this project' });

/** Saves the wanted opt-in from a freshly loaded settings page. */
async function saveOptIn(page: Page, enabled: boolean): Promise<void> {
  await page.goto(settingsPath());
  await expect(optInSwitch(page)).toBeEnabled();
  await page.getByTestId('desktops-enabled-switch').click();
  await expect(optInSwitch(page)).toBeChecked({ checked: enabled });
  await page.getByTestId('desktops-settings-save').click();
  await expect(page.getByTestId('desktops-settings-notice')).toContainText(
    `Desktops ${enabled ? 'enabled' : 'disabled'} for this project.`
  );
}

async function fillCreate(page: Page, name: string): Promise<void> {
  await page.getByTestId('new-linux-desktop-btn').click();
  await page.getByTestId('create-desktop-name').locator('input').fill(name);
}

const rowNamed = (page: Page, testId: string, name: string) =>
  page.getByTestId(testId).filter({ hasText: name });

async function holdLaunches(hold: boolean): Promise<void> {
  const res = await fetch(`${state.controlUrl}/_test/hold-launch`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ hold }),
  });
  expect(res.ok).toBe(true);
}

async function heldLaunches(): Promise<number> {
  const res = await fetch(`${state.controlUrl}/_test/hold-launch`);
  return ((await res.json()) as { held: number }).held;
}

async function allocationCount(): Promise<number> {
  const res = await fetch(`${state.controlUrl}/_test/state?desktop_id=none`);
  return ((await res.json()) as { allocation_count: number }).allocation_count;
}

test.describe.serial('[COMPONENT] Project Desktops opt-in', () => {
  test.afterAll(async () => {
    await holdLaunches(false);
  });

  test('owner enables, reloads, lists, disables and the leftover is cleaned up', async ({
    browser,
  }) => {
    const owner = await signedInPage(browser, state.aliceStorageState);
    const admin = await signedInPage(browser, state.bobStorageState);

    await saveOptIn(owner, true);
    await owner.reload();
    await expect(optInSwitch(owner)).toBeChecked();

    // A project admin, who cannot configure, creates and so owns a desktop.
    await admin.goto(desktopsPath());
    await fillCreate(admin, 'admin box');
    await admin.getByTestId('create-desktop-submit').click();
    await expect(rowNamed(admin, 'desktop-row', 'admin box')).toBeVisible();
    await owner.goto(desktopsPath());
    await expect(rowNamed(owner, 'desktop-row', 'admin box')).toBeVisible();

    await saveOptIn(owner, false);
    await expect(owner.getByTestId('desktops-disable-warning')).toContainText('incurring charges');

    await admin.goto(settingsPath());
    await expect(admin.getByTestId('desktops-cleanup-link')).toBeVisible();
    await expect(admin.getByTestId('desktops-enabled-switch')).toHaveCount(0);

    // The desktop owner without the configure capability, by direct URL.
    await admin.goto(cleanupPath());
    const leftover = rowNamed(admin, 'desktop-cleanup-row', 'admin box');
    await expect(leftover).toBeVisible();
    await leftover.getByTestId('desktop-cleanup-delete').click();
    await expect(admin.getByTestId('desktop-cleanup-empty')).toContainText(
      'does not confirm that all broker capacity'
    );
  });

  test('a stale tab cannot launch once the project is disabled', async ({ browser }) => {
    const owner = await signedInPage(browser, state.aliceStorageState);
    const stale = await signedInPage(browser, state.aliceStorageState);
    await saveOptIn(owner, true);
    await stale.goto(desktopsPath());
    await fillCreate(stale, 'too late');
    await saveOptIn(owner, false);

    const before = await allocationCount();
    await stale.getByTestId('create-desktop-submit').click();
    await expect(stale.getByTestId('create-desktop-error')).toContainText(
      'Project is not eligible for Desktops'
    );
    expect(await allocationCount()).toBe(before);
    await owner.goto(cleanupPath());
    await expect(owner.getByTestId('desktop-cleanup-empty')).toBeVisible();
  });

  test('a launch already sent to the broker survives a disable and can be cleaned up', async ({
    browser,
  }) => {
    const owner = await signedInPage(browser, state.aliceStorageState);
    const launching = await signedInPage(browser, state.aliceStorageState);
    await saveOptIn(owner, true);
    await launching.goto(desktopsPath());
    await fillCreate(launching, 'in flight');

    await holdLaunches(true);
    await launching.getByTestId('create-desktop-submit').click();
    await expect.poll(heldLaunches).toBe(1);
    // Saved while the broker call is still open: nothing is locked across it.
    await saveOptIn(owner, false);
    await holdLaunches(false);
    await expect(launching.getByTestId('create-desktop-submit')).toBeHidden();

    await owner.goto(cleanupPath());
    const leftover = rowNamed(owner, 'desktop-cleanup-row', 'in flight');
    await expect(leftover).toBeVisible();
    await leftover.getByTestId('desktop-cleanup-delete').click();
    await expect(leftover).toHaveCount(0);
  });
});
