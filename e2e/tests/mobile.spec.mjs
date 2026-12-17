// Real-browser journeys for the mobile QR-paired PWA: embedded PWA assets,
// LAN pairing modal + #pair=<code> exchange, and the 390px mobile layout.
import { test, expect } from './fixtures.mjs';

const TOKEN_KEY = 'ramen.token';

const PWA_ASSETS = [
  { path: '/manifest.webmanifest', type: 'application/manifest+json' },
  { path: '/sw.js', type: 'text/javascript' },
  { path: '/icon.svg', type: 'image/svg+xml' },
  { path: '/icon-192.png', type: 'image/png' },
  { path: '/icon-512.png', type: 'image/png' },
];

/* Hosts without a private LAN interface (some CI sandboxes) cannot really
   start the LAN listener. In that case stub the /api/mobile/* state machine
   so the pairing UI + hash/token flow can still be exercised end to end. */
function createMobileMock(daemon) {
  const token = 'a'.repeat(64);
  const lan = { available: true, ip: '192.168.1.20' };
  const tailscale = { installed: false, running: false, dnsName: '', error: 'tailscale is not installed' };
  let enabled = false;
  let mode = 'off';
  let pairing = null;
  let seq = 0;
  const validCodes = new Set();

  const rotate = () => {
    seq += 1;
    const code = `mock-code-${seq}`;
    validCodes.add(code);
    return {
      code,
      pairUrl: `${daemon.url}/#pair=${code}`,
      qrSvg: `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="${4 + seq}" height="10"/></svg>`,
      expiresAt: Date.now() + 5 * 60 * 1000,
    };
  };
  const status = () => ({
    enabled,
    mode: enabled ? mode : 'off',
    url: enabled ? 'http://192.168.1.20:7337' : '',
    error: '',
    tailscale,
    lan,
    pairing: enabled ? pairing : null,
  });

  const attach = (context, { enforceAuth = false } = {}) => {
    context.route(
      (url) => url.pathname.startsWith('/api/mobile/'),
      async (route) => {
        const req = route.request();
        const path = new URL(req.url()).pathname;
        const method = req.method();
        if (method === 'GET' && path === '/api/mobile/status') {
          await route.fulfill({ json: status() });
          return;
        }
        if (method === 'POST' && path === '/api/mobile/enable') {
          const body = req.postDataJSON() || {};
          enabled = true;
          mode = body.mode === 'lan' ? 'lan' : 'tailscale';
          pairing = rotate();
          await route.fulfill({ json: status() });
          return;
        }
        if (method === 'POST' && path === '/api/mobile/disable') {
          enabled = false;
          mode = 'off';
          pairing = null;
          validCodes.clear();
          await route.fulfill({ json: status() });
          return;
        }
        if (method === 'POST' && path === '/api/mobile/pair') {
          if (!enabled) {
            await route.fulfill({ status: 409, json: { error: 'mobile access is disabled' } });
            return;
          }
          pairing = rotate();
          await route.fulfill({ json: pairing });
          return;
        }
        if (method === 'POST' && path === '/api/mobile/pair/exchange') {
          const body = req.postDataJSON() || {};
          const code = String(body.code || '');
          if (enabled && validCodes.delete(code)) {
            await route.fulfill({ json: { token } });
            return;
          }
          await route.fulfill({ status: 401, json: { error: 'invalid or expired pairing code' } });
          return;
        }
        await route.continue();
      },
    );
    if (enforceAuth) {
      /* Registered last so it runs first (Playwright routes are LIFO):
         simulate a non-loopback LAN client that needs the bearer token. */
      context.route(
        (url) => url.pathname.startsWith('/api/'),
        async (route) => {
          const req = route.request();
          const path = new URL(req.url()).pathname;
          if (path !== '/api/mobile/pair/exchange') {
            const authorization = req.headers().authorization || '';
            if (authorization !== `Bearer ${token}`) {
              await route.fulfill({
                status: 401,
                headers: { 'WWW-Authenticate': 'Bearer realm="ramen"' },
                json: { error: 'unauthorized' },
              });
              return;
            }
          }
          await route.fallback();
        },
      );
    }
  };
  return { attach, status, token };
}

function installMobileMock(context, daemon, options) {
  const mock = createMobileMock(daemon);
  mock.attach(context, options);
  return mock;
}

test('PWA assets are served with valid content types and manifest', async ({ request, daemon }) => {
  for (const { path, type } of PWA_ASSETS) {
    const res = await request.get(daemon.url + path);
    expect(res.status(), path).toBe(200);
    expect(res.headers()['content-type'], path).toContain(type);
    const body = await res.body();
    expect(body.length, path).toBeGreaterThan(0);
  }

  const manifestRes = await request.get(daemon.url + '/manifest.webmanifest');
  const manifest = await manifestRes.json();
  expect(manifest.display).toBe('standalone');
  expect(manifest.start_url).toBe('/');
  expect(Array.isArray(manifest.icons)).toBe(true);
  expect(manifest.icons.length).toBeGreaterThan(0);

  const sw = await (await request.get(daemon.url + '/sw.js')).text();
  expect(sw).toContain('addEventListener');
  const svg = await (await request.get(daemon.url + '/icon.svg')).text();
  expect(svg).toContain('<svg');

  for (const [path, size] of [['/icon-192.png', 192], ['/icon-512.png', 512]]) {
    const body = await (await request.get(daemon.url + path)).body();
    expect(body.subarray(0, 8).toString('hex'), path).toBe('89504e470d0a1a0a');
    expect(body.readUInt32BE(16), path).toBe(size);
    expect(body.readUInt32BE(20), path).toBe(size);
  }
});

test('mobile modal enables LAN, rotates QR pairing, pairs a fresh context, and disables', async ({ page, context, app, daemon, browser, errors }) => {
  const realStatus = await daemon.api('/api/mobile/status');
  const mock = realStatus.lan?.available ? null : installMobileMock(context, daemon);
  const currentStatus = async () => (mock ? mock.status() : daemon.api('/api/mobile/status'));

  await app.open();
  await page.locator('#settingsBtn').click();
  await expect(page.locator('#settingsPop')).toBeVisible();
  await page.locator('#mobileAccessBtn').click();
  await expect(page.locator('#mobileModal')).toBeVisible();
  await expect(page.locator('#mobileModal')).toHaveAttribute('aria-hidden', 'false');
  await expect(page.locator('#mobileHint')).toHaveText('Mobile access is off.');
  const lanWarning = page.locator('#mobileLanWarning');
  await expect(lanWarning).toBeHidden();

  // Mode buttons enable the selected transport directly (there is no separate
  // armed state); LAN selection turns the switch on and rotates a code.
  await page.locator('#mobileModeLan').click();
  await expect(page.locator('#mobileEnableSwitch')).toHaveAttribute('aria-checked', 'true');
  await expect(page.locator('#mobileStatusPill')).toHaveText('LAN');
  await expect(lanWarning).toBeVisible();
  await expect(lanWarning).toHaveAttribute('role', 'note');
  await expect(lanWarning).toHaveText('LAN mode is unencrypted: use it only on a network you trust. Tailscale mode is encrypted.');
  const qrCard = page.locator('#mobileQrCard');
  await expect(qrCard).toBeVisible();
  await expect(page.locator('#mobileQrBox svg')).toBeVisible();
  await expect(page.locator('#mobileUrlText')).toHaveText(/^http:\/\/\d+\.\d+\.\d+\.\d+:\d+$/);
  await expect(page.locator('#mobileExpiry')).toContainText(/Expires|Pairing code expired/);
  const refreshBtn = page.locator('#mobileRefreshBtn');
  await expect(refreshBtn).toBeVisible();

  const firstPairing = (await currentStatus()).pairing;
  expect(firstPairing?.code).toBeTruthy();
  expect(firstPairing.pairUrl).toContain(`/#pair=${firstPairing.code}`);
  const firstQr = await page.locator('#mobileQrBox').innerHTML();

  await refreshBtn.click();
  await expect.poll(async () => (await currentStatus()).pairing?.code).not.toBe(firstPairing.code);
  await expect.poll(() => page.locator('#mobileQrBox').innerHTML()).not.toBe(firstQr);

  const rotated = (await currentStatus()).pairing;
  const pairUrl = rotated.pairUrl;
  const match = /#pair=([^&]+)/.exec(pairUrl);
  expect(match, `pairUrl should carry #pair=<code>: ${pairUrl}`).not.toBeNull();
  const code = decodeURIComponent(match[1]);
  expect(code).toBe(rotated.code);

  // A fresh context with no stored token pairs via the hashed URL.
  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 } });
  if (mock) mock.attach(phoneContext);
  const phonePage = await phoneContext.newPage();
  const phoneErrors = [];
  const unauthorized = [];
  let prompted = false;
  phonePage.on('pageerror', (err) => phoneErrors.push(`pageerror: ${err.stack || err.message}`));
  phonePage.on('console', (msg) => {
    if (msg.type() === 'error') phoneErrors.push(`console.error: ${msg.text()}`);
  });
  phonePage.on('response', (res) => {
    if (res.status() === 401) unauthorized.push(`${res.request().method()} ${res.url()}`);
  });
  phonePage.on('dialog', async (dialog) => {
    prompted = true;
    await dialog.dismiss();
  });

  try {
    await phonePage.goto(pairUrl, { waitUntil: 'domcontentloaded' });
    await expect.poll(() => phonePage.evaluate(() => window.location.hash)).toBe('');
    await expect.poll(() => phonePage.evaluate((key) => localStorage.getItem(key), TOKEN_KEY)).toMatch(/^[0-9a-f]{64}$/);
    await expect(phonePage.locator('#sidebar')).toBeVisible();
    await expect(phonePage.locator('#newThreadBtn')).toBeVisible();
    await expect(phonePage.locator('#settingsBtn')).toHaveClass(/is-live/);
    expect(await phonePage.evaluate(() => window.location.hash)).toBe('');
    expect(prompted).toBe(false);
    expect(unauthorized).toEqual([]);
    expect(phoneErrors).toEqual([]);

    // Persisted bearer token survives a reload without replaying the code.
    await phonePage.reload();
    await expect(phonePage.locator('#settingsBtn')).toHaveClass(/is-live/);
    await expect(phonePage.locator('#newThreadBtn')).toBeVisible();
    expect(await phonePage.evaluate((key) => localStorage.getItem(key), TOKEN_KEY)).toMatch(/^[0-9a-f]{64}$/);
    expect(phonePage.url()).not.toContain('#pair=');
    expect(prompted).toBe(false);
    expect(unauthorized).toEqual([]);
    expect(phoneErrors).toEqual([]);
  } finally {
    await phoneContext.close();
  }

  // Disabling stops mobile access, hides the QR card, and resets the pill.
  await page.locator('#mobileEnableSwitch').click();
  await expect(page.locator('#mobileEnableSwitch')).toHaveAttribute('aria-checked', 'false');
  await expect(qrCard).toBeHidden();
  await expect(page.locator('#mobileStatusPill')).toHaveText('Off');
  await expect(page.locator('#mobileHint')).toHaveText('Mobile access is off.');
  await expect(page.locator('#mobileLanWarning')).toBeHidden();
  errors.expectNone();
});

test('LAN mode shows a browser tip and pair code, and a stranded client pairs from the 401 prompt', async ({ page, context, app, browser, daemon }) => {
  const mock = installMobileMock(context, daemon);

  await app.open();
  await page.locator('#settingsBtn').click();
  await page.locator('#mobileAccessBtn').click();
  await expect(page.locator('#mobileModal')).toBeVisible();
  await expect(page.locator('#mobileInstallTip')).toHaveText('Enable mobile access to pair your phone.');
  await expect(page.locator('#mobileLanWarning')).toBeHidden();

  await page.locator('#mobileModeLan').click();
  await expect(page.locator('#mobileStatusPill')).toHaveText('LAN');
  await expect(page.locator('#mobileQrCard')).toBeVisible();
  await expect(page.locator('#mobileInstallTip')).toHaveText('Scan with your phone camera to open in the browser. For an installable app, use Tailscale mode.');
  await expect(page.locator('#mobileLanWarning')).toBeVisible();
  await expect(page.locator('#mobileLanWarning')).toHaveText('LAN mode is unencrypted: use it only on a network you trust. Tailscale mode is encrypted.');
  const firstCode = mock.status().pairing?.code;
  expect(firstCode).toBeTruthy();
  await expect(page.locator('#mobilePairCode')).toHaveText(firstCode);

  // Rotate through the mock's pair endpoint; the new code is shown under the QR.
  await page.locator('#mobileRefreshBtn').click();
  await expect.poll(() => mock.status().pairing?.code).not.toBe(firstCode);
  const code = mock.status().pairing.code;
  await expect(page.locator('#mobilePairCode')).toHaveText(code);

  const phoneContext = await browser.newContext({ viewport: { width: 390, height: 844 } });
  mock.attach(phoneContext, { enforceAuth: true });
  const phonePage = await phoneContext.newPage();
  const prompts = [];
  const unauthorized = [];
  phonePage.on('dialog', async (dialog) => {
    prompts.push(dialog.message());
    await dialog.accept(code);
  });
  phonePage.on('response', (res) => {
    if (res.status() === 401) unauthorized.push(`${res.request().method()} ${res.url()}`);
  });

  try {
    await phonePage.goto(daemon.url + '/', { waitUntil: 'domcontentloaded' });
    await expect.poll(() => phonePage.evaluate((key) => localStorage.getItem(key), TOKEN_KEY)).toBe(mock.token);
    await expect(phonePage.locator('#sidebar')).toBeVisible();
    await expect(phonePage.locator('#newThreadBtn')).toBeVisible();
    await expect(phonePage.locator('#settingsBtn')).toHaveClass(/is-live/);
    expect(prompts.length).toBe(1);
    expect(prompts[0]).toContain('Paste a pairing code');
    expect(unauthorized.length).toBeGreaterThan(0);
    expect(await phonePage.evaluate(() => window.location.hash)).toBe('');
  } finally {
    await phoneContext.close();
  }
});

test.describe('mobile viewport (390x844)', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test('layout has no horizontal overflow, drawer opens/closes, and mobile modal fits', async ({ page, app, errors }) => {
    await app.open();
    const noOverflow = await page.evaluate(() => ({
      scrollWidth: document.documentElement.scrollWidth,
      bodyScrollWidth: document.body.scrollWidth,
      innerWidth: window.innerWidth,
    }));
    expect(noOverflow.innerWidth).toBe(390);
    expect(noOverflow.scrollWidth).toBeLessThanOrEqual(390);
    expect(noOverflow.bodyScrollWidth).toBeLessThanOrEqual(390);

    const sidebar = page.locator('#sidebar');
    const menuBtn = page.locator('#menuBtn');
    await expect(menuBtn).toBeVisible();
    await menuBtn.click();
    await expect(sidebar).toHaveClass(/is-open/);
    await expect(menuBtn).toHaveAttribute('aria-expanded', 'true');
    await expect.poll(async () => (await sidebar.boundingBox())?.x ?? -1).toBeGreaterThanOrEqual(0);
    const sidebarBox = await sidebar.boundingBox();
    expect(sidebarBox).not.toBeNull();
    expect(sidebarBox.x + sidebarBox.width).toBeLessThanOrEqual(390);

    // Close via the scrim (click the strip to the right of the 300px drawer).
    const scrim = page.locator('#scrim');
    await expect(scrim).toBeVisible();
    await scrim.click({ position: { x: 370, y: 400 } });
    await expect(sidebar).not.toHaveClass(/is-open/);
    await expect(menuBtn).toHaveAttribute('aria-expanded', 'false');

    // Escape also closes the drawer.
    await menuBtn.click();
    await expect(sidebar).toHaveClass(/is-open/);
    await page.keyboard.press('Escape');
    await expect(sidebar).not.toHaveClass(/is-open/);

    await page.locator('#settingsBtn').click();
    await expect(page.locator('#settingsPop')).toBeVisible();
    await page.locator('#mobileAccessBtn').click();
    const modal = page.locator('#mobileModal');
    const panel = modal.locator('.mobile-panel');
    await expect(modal).toBeVisible();
    await expect(panel).toBeVisible();
    const panelBox = await panel.boundingBox();
    expect(panelBox).not.toBeNull();
    expect(panelBox.x).toBeGreaterThanOrEqual(0);
    expect(panelBox.y).toBeGreaterThanOrEqual(0);
    expect(panelBox.x + panelBox.width).toBeLessThanOrEqual(390);
    expect(panelBox.y + panelBox.height).toBeLessThanOrEqual(844);

    await page.locator('#mobileModalClose').click();
    await expect(modal).toBeHidden();

    const afterOverflow = await page.evaluate(() => document.documentElement.scrollWidth);
    expect(afterOverflow).toBeLessThanOrEqual(390);
    errors.expectNone();
  });
});

test('sign out all paired devices rotates the mobile token from the desktop', async ({ page, context, app, daemon, errors }) => {
  const realStatus = await daemon.api('/api/mobile/status');
  if (!realStatus.lan?.available) installMobileMock(context, daemon);

  await app.open();
  await page.locator('#settingsBtn').click();
  await page.locator('#mobileAccessBtn').click();
  await expect(page.locator('#mobileModal')).toBeVisible();
  const signOutRow = page.locator('#mobileSignOutRow');
  await expect(signOutRow).toBeHidden();

  await page.locator('#mobileModeLan').click();
  await expect(page.locator('#mobileEnableSwitch')).toHaveAttribute('aria-checked', 'true');
  await expect(signOutRow).toBeVisible();

  page.once('dialog', (dialog) => dialog.accept());
  const rotated = page.waitForResponse((res) => res.url().endsWith('/api/mobile/token/rotate'));
  await page.locator('#mobileSignOutBtn').click();
  expect((await rotated).status()).toBe(204);
  await expect(page.locator('.toast .toast-msg').last()).toHaveText('Signed out all paired devices.');

  await page.locator('#mobileEnableSwitch').click();
  await expect(signOutRow).toBeHidden();
  errors.expectNone();
});

test('the startup #token= link signs the browser in and leaves no token in the address bar', async ({ page, daemon }) => {
  const dialogs = [];
  page.on('dialog', (dialog) => { dialogs.push(dialog.message()); void dialog.dismiss(); });
  const token = 'b'.repeat(64);
  await page.goto(`${daemon.url}/#token=${token}`);
  await expect.poll(() => page.evaluate((key) => localStorage.getItem(key), TOKEN_KEY)).toBe(token);
  await expect.poll(() => new URL(page.url()).hash).toBe('');
  await page.reload();
  await expect(page.locator('#newThreadBtn')).toBeVisible();
  expect(dialogs).toEqual([]);
});
