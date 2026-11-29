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

async function verifyFreshContext(browser, label, startPath, extraCookie = null) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  if (extraCookie) await ctx.addCookies([extraCookie]);
  const page = await ctx.newPage();
  const pageErrors = [];
  page.on('pageerror', (err) => pageErrors.push(String(err)));

  await page.goto(`${BASE_URL}${startPath}`, { waitUntil: 'domcontentloaded' });
  await waitForPrototypeCard(page, 'needs_authorization');

  const finalUrl = page.url();
  const bodyText = await page.textContent('body');
  assert.ok(!bodyText.includes('This sign-in link is not valid'), `${label}: got invalid sign-in link`);
  assert.equal(pageErrors.length, 0, `${label}: page errors: ${pageErrors.join('; ')}`);
  console.log(`${label}: PASS -> ${finalUrl}`);
  return { ctx, page };
}

async function verifyPhase1Slice(page) {
  // 1. Click "Review connection" from chat card
  await page.locator('[data-testid="mcp-chat-review-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="reviewing"]').waitFor({ timeout: 10000 });
  assert.ok(page.url().includes('/prototype/mcp-auth/review'), `expected review route, got ${page.url()}`);

  // 2. Click "Continue to simulated sign-in" -> simulated provider page
  await page.locator('[data-testid="mcp-review-continue-consent-btn"]').click();
  await page.locator('[data-testid="mcp-auth-provider-page"][data-state="awaiting_consent"]').waitFor({ timeout: 10000 });
  assert.ok(page.url().includes('/prototype/mcp-auth/provider'), `expected provider route, got ${page.url()}`);

  // 3. Approve simulated consent -> must land in connected_activation_needed (NOT ready)
  await page.locator('[data-testid="mcp-provider-approve-btn"]').click();
  await page
    .locator('[data-testid="mcp-auth-review-page"][data-state="connected_activation_needed"]')
    .waitFor({ timeout: 10000 });
  const stateAfterConsent = await page
    .locator('[data-testid="mcp-auth-review-page"]')
    .getAttribute('data-state');
  assert.equal(stateAfterConsent, 'connected_activation_needed', 'consent alone must not reach ready');

  // 4. Reconnect MCP (simulated) -> activating -> checking_access -> ready
  await page.locator('[data-testid="mcp-review-activate-btn"]').click();
  await page.locator('[data-testid="mcp-auth-review-page"][data-state="ready"]').waitFor({ timeout: 10000 });

  // 5. Return to chat -> verify Ready card and explicit Continue request
  await page.locator('[data-testid="mcp-review-return-to-chat-btn"]').click();
  await waitForPrototypeCard(page, 'ready');
  assert.equal(
    await page.locator('[data-testid="mcp-chat-continued-bubble"]').count(),
    0,
    'Continue must be explicit, not auto-triggered',
  );

  // 6. Click Continue request -> simulated continuation bubble appears
  await page.locator('[data-testid="mcp-chat-continue-btn"]').click();
  await page.locator('[data-testid="mcp-chat-continued-bubble"]').waitFor({ timeout: 5000 });
  console.log('Phase 1 vertical slice (chat -> review -> consent -> connected -> activation -> access-check -> ready -> explicit continue): PASS');
}

async function main() {
  const browser = await chromium.launch({
    executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || '/usr/bin/chromium',
    headless: true,
    args: ['--no-sandbox', '--disable-setuid-sandbox'],
  });
  try {
    const { ctx: ctx1, page: page1 } = await verifyFreshContext(browser, 'Fresh context #1 (/)', '/');
    await verifyPhase1Slice(page1);
    await ctx1.close();

    const { ctx: ctx2 } = await verifyFreshContext(browser, 'Fresh context #2 (/)', '/');
    await ctx2.close();

    const { ctx: ctx3 } = await verifyFreshContext(browser, 'Fresh context #3 (stale scion_sess)', '/', {
      name: 'scion_sess',
      value: 'bogus-stale-cookie-from-another-hub',
      domain: '127.0.0.1',
      path: '/',
    });
    await ctx3.close();

    const { ctx: ctx4 } = await verifyFreshContext(
      browser,
      'Fresh context #4 (/auth/dev-signin?code=expired)',
      '/auth/dev-signin?code=already-used',
    );
    await ctx4.close();

    console.log('ALL PHASE 1 CHECKS PASSED!');
  } finally {
    await browser.close();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
