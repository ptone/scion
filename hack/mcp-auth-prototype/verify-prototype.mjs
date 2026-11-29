import assert from 'node:assert/strict';
import { createRequire } from 'node:module';

const require = createRequire('/workspace/web/package.json');
const { chromium } = require('playwright');

const BASE_URL = process.env.MCP_PROTO_URL || 'http://127.0.0.1:18480';

async function waitForPrototypeCard(page, expectedState = null) {
  await page.waitForFunction(
    (wantState) => {
      function findCard(root) {
        for (const el of root.querySelectorAll('*')) {
          if (el.getAttribute && el.getAttribute('data-testid') === 'mcp-auth-chat-card') {
            return el;
          }
          if (el.shadowRoot) {
            const found = findCard(el.shadowRoot);
            if (found) return found;
          }
        }
        return null;
      }
      const card = findCard(document);
      if (!card) return false;
      if (wantState && card.getAttribute('data-state') !== wantState) return false;
      return true;
    },
    expectedState,
    { timeout: 20000 },
  );
}

async function setDrawerOpen(page, wantOpen) {
  const drawer = page.locator('[data-testid="proto-controls-drawer"]');
  const isOpen = await drawer.evaluate((el) => Boolean(el.open));
  if (isOpen !== wantOpen) {
    if (wantOpen) {
      await page.locator('[data-testid="proto-sidebar-toggle"]').click();
    } else {
      await page.keyboard.press('Escape');
    }
    await page.waitForFunction(
      (expected) => {
        function findDrawer(root) {
          for (const el of root.querySelectorAll('*')) {
            if (el.getAttribute && el.getAttribute('data-testid') === 'proto-controls-drawer') {
              return el;
            }
            if (el.shadowRoot) {
              const f = findDrawer(el.shadowRoot);
              if (f) return f;
            }
          }
          return null;
        }
        const d = findDrawer(document);
        return Boolean(d) && Boolean(d.open) === expected;
      },
      wantOpen,
      { timeout: 5000 },
    );
  }
}

async function verifyFreshContext(browser, label, startPath, extraCookie = null) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  if (extraCookie) await ctx.addCookies([extraCookie]);
  const page = await ctx.newPage();
  const pageErrors = [];
  page.on('pageerror', (err) => pageErrors.push(String(err)));

  await page.goto(`${BASE_URL}${startPath}`, { waitUntil: 'domcontentloaded' });
  await waitForPrototypeCard(page, 'needs_authorization');

  // Verify prototype controls drawer is hidden by default for streamlined UX
  const drawerOpen = await page
    .locator('[data-testid="proto-controls-drawer"]')
    .evaluate((el) => Boolean(el.open));
  assert.equal(drawerOpen, false, `${label}: prototype controls drawer should be closed by default`);

  const finalUrl = page.url();
  const bodyText = await page.textContent('body');
  assert.ok(!bodyText.includes('This sign-in link is not valid'), `${label}: got invalid sign-in link`);
  assert.equal(pageErrors.length, 0, `${label}: page errors: ${pageErrors.join('; ')}`);
  console.log(`${label}: PASS -> ${finalUrl}`);
  return { ctx, page, pageErrors };
}

async function verifyHappyPath(page) {
  await page.locator('[data-testid="mcp-chat-review-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="reviewing"]').waitFor({ timeout: 10000 });

  await page.locator('[data-testid="mcp-review-continue-consent-btn"]').click();
  await page.locator('[data-testid="mcp-auth-provider-page"][data-state="awaiting_consent"]').waitFor({ timeout: 10000 });

  await page.locator('[data-testid="mcp-provider-approve-btn"]').click();
  await page
    .locator('[data-testid="mcp-auth-review-page"][data-state="connected_activation_needed"]')
    .waitFor({ timeout: 10000 });

  await page.locator('[data-testid="mcp-review-activate-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="ready"]').waitFor({ timeout: 10000 });

  // Duplicate return after completion via sidebar controls must not advance or corrupt state
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-simulate-stale-return"]').click();
  await setDrawerOpen(page, false);
  await page.locator('[data-testid="mcp-review-rejection-note"]').waitFor({ timeout: 5000 });
  assert.equal(
    await page.locator('[data-testid="mcp-auth-review-page"]').getAttribute('data-state'),
    'ready',
  );

  await page.locator('[data-testid="mcp-review-return-to-chat-btn"]').click();
  await waitForPrototypeCard(page, 'ready');
  assert.equal(await page.locator('[data-testid="mcp-chat-continued-bubble"]').count(), 0);

  await page.locator('[data-testid="mcp-chat-continue-btn"]').click();
  await page.locator('[data-testid="mcp-chat-continued-bubble"]').waitFor({ timeout: 5000 });
  console.log('Happy path + duplicate return rejection + explicit Continue: PASS');
}

async function verifyFailuresAndWrongUser(page) {
  // Reset cleanly via sidebar drawer
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-reset-btn"]').click();
  await setDrawerOpen(page, false);
  await waitForPrototypeCard(page, 'needs_authorization');

  // Wrong-user presentation in chat (neutral status, no actionable controls)
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-viewer-other"]').click();
  await setDrawerOpen(page, false);
  await page.locator('[data-testid="mcp-auth-chat-card-other"]').waitFor({ timeout: 5000 });
  assert.equal(await page.locator('[data-testid="mcp-chat-review-btn"]').count(), 0);

  // Switch back to owner
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-viewer-owner"]').click();
  await setDrawerOpen(page, false);
  await waitForPrototypeCard(page, 'needs_authorization');

  // Cancel path + stale callback rejection + retry fresh attempt
  await page.locator('[data-testid="mcp-chat-review-btn"]').click();
  await page.locator('[data-testid="mcp-review-continue-consent-btn"]').click();
  await page.locator('[data-testid="mcp-provider-cancel-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="cancelled"]').waitFor({ timeout: 10000 });
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-simulate-stale-return"]').click();
  await setDrawerOpen(page, false);
  await page.locator('[data-testid="mcp-review-rejection-note"]').waitFor({ timeout: 5000 });
  await page.locator('[data-testid="mcp-review-retry-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="reviewing"]').waitFor({ timeout: 10000 });
  const pillAfterRetry = await page.locator('[data-testid="proto-state-pill"]').textContent();
  assert.ok(pillAfterRetry.includes('att-2'), `expected fresh attempt att-2, got ${pillAfterRetry}`);

  // Expiry path + retry fresh attempt
  await page.locator('[data-testid="mcp-review-continue-consent-btn"]').click();
  await page.locator('[data-testid="mcp-provider-expire-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="expired"]').waitFor({ timeout: 10000 });
  await page.locator('[data-testid="mcp-review-retry-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="reviewing"]').waitFor({ timeout: 10000 });

  // Restart mode confirmation + activation_failed + access_failed recovery
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-activation-restart"]').click();
  await page.locator('[data-testid="proto-fault-activation"]').click();
  await page.locator('[data-testid="proto-fault-access"]').click();
  await setDrawerOpen(page, false);

  await page.locator('[data-testid="mcp-review-continue-consent-btn"]').click();
  await page.locator('[data-testid="mcp-provider-approve-btn"]').click();
  await page
    .locator('[data-testid="mcp-auth-review-page"][data-state="connected_activation_needed"]')
    .waitFor({ timeout: 10000 });
  await page.locator('[data-testid="mcp-restart-impact-box"]').waitFor({ timeout: 5000 });
  assert.equal(
    await page.locator('[data-testid="mcp-review-activate-btn"]').evaluate((el) => el.disabled),
    true,
    'restart activation must require explicit confirmation',
  );
  await page.locator('[data-testid="mcp-restart-confirm-checkbox"]').click();
  await page.locator('[data-testid="mcp-review-activate-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="activation_failed"]').waitFor({ timeout: 10000 });

  // Clear activation fault -> should hit access_failed
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-fault-activation"]').click();
  await setDrawerOpen(page, false);
  await page.locator('[data-testid="mcp-review-retry-activation-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="access_failed"]').waitFor({ timeout: 10000 });

  // Clear access fault -> retry access check -> ready
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-fault-access"]').click();
  await setDrawerOpen(page, false);
  await page.locator('[data-testid="mcp-review-retry-access-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="ready"]').waitFor({ timeout: 10000 });
  console.log('Wrong-user + cancel/expire/retry + restart confirm + activation/access failures: PASS');
}

async function verifyTemplateEntry(page) {
  await setDrawerOpen(page, true);
  await page.locator('[data-testid="proto-reset-btn"]').click();
  await page.locator('[data-testid="proto-nav-template"]').click();
  await page.locator('[data-testid="mcp-auth-template-page"]').waitFor({ timeout: 10000 });

  // Add optional server requirement
  await page.locator('[data-testid="mcp-template-add-server-btn"]').click();
  await page.locator('[data-testid="mcp-template-server-acme-cloud-mcp"]').waitFor({ timeout: 5000 });

  // Verify hypothetical reuse section + teammate isolation (Sam)
  await page.locator('[data-testid="mcp-template-hypothetical-reuse"]').waitFor({ timeout: 5000 });
  await page.locator('[data-testid="mcp-template-viewer-sam"]').click();
  await page.locator('[data-testid="mcp-template-reuse-sam"]').waitFor({ timeout: 5000 });
  await page.locator('[data-testid="mcp-template-sam-connect-btn"]').click();
  await page.locator('[data-testid="mcp-template-sam-notice"]').waitFor({ timeout: 5000 });
  await page.locator('[data-testid="mcp-template-viewer-pat"]').click();

  // Connect for this agent from template -> full flow -> return to template
  await page.locator('[data-testid="mcp-template-connect-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="reviewing"]').waitFor({ timeout: 10000 });
  await page.locator('[data-testid="mcp-review-continue-consent-btn"]').click();
  await page.locator('[data-testid="mcp-provider-approve-btn"]').click();
  await page
    .locator('[data-testid="mcp-auth-review-page"][data-state="connected_activation_needed"]')
    .waitFor({ timeout: 10000 });
  await page.locator('[data-testid="mcp-review-activate-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="ready"]').waitFor({ timeout: 10000 });
  await page.locator('[data-testid="mcp-review-return-to-chat-btn"]').click();
  await page.locator('[data-testid="mcp-auth-template-page"]').waitFor({ timeout: 10000 });
  const statusText = await page.locator('[data-testid="mcp-template-connection-status"]').textContent();
  assert.ok(statusText.includes('Ready'), `expected Ready on template page, got ${statusText}`);
  console.log('Template authoring entry + hypothetical reuse + teammate isolation: PASS');
}

async function main() {
  const browser = await chromium.launch({
    executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || '/usr/bin/chromium',
    headless: true,
    args: ['--no-sandbox', '--disable-setuid-sandbox'],
  });
  try {
    const { ctx: ctx1, page: page1, pageErrors } = await verifyFreshContext(
      browser,
      'Fresh context #1 (/)',
      '/',
    );
    await verifyHappyPath(page1);
    await verifyFailuresAndWrongUser(page1);
    await verifyTemplateEntry(page1);
    assert.equal(pageErrors.length, 0, `unexpected page errors: ${pageErrors.join('; ')}`);
    await ctx1.close();

    const { ctx: ctx2 } = await verifyFreshContext(browser, 'Fresh context #2 (/)', '/');
    await ctx2.close();

    const { ctx: ctx3 } = await verifyFreshContext(
      browser,
      'Fresh context #3 (stale scion_sess)',
      '/',
      {
        name: 'scion_sess',
        value: 'bogus-stale-cookie-from-another-hub',
        domain: '127.0.0.1',
        path: '/',
      },
    );
    await ctx3.close();

    const { ctx: ctx4 } = await verifyFreshContext(
      browser,
      'Fresh context #4 (/auth/dev-signin?code=expired)',
      '/auth/dev-signin?code=already-used',
    );
    await ctx4.close();

    console.log('ALL MCP AUTH UX PROTOTYPE CHECKS PASSED!');
  } finally {
    await browser.close();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
