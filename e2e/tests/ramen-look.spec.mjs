import { test, expect } from './fixtures.mjs';

const fontOf = (locator) => locator.evaluate((el) => getComputedStyle(el).fontFamily);

// The ramen look: mono app chrome, sans replies by default, a chili send
// button, and a persisted "Mono replies" preference.
test('ramen look: mono chrome, sans replies, and the mono replies switch persists', async ({ page, app, errors }) => {
  await app.open();
  await expect(page).toHaveTitle('ramen');
  await expect(page.locator('#brandName')).toHaveText('ramen');
  await expect(page.locator('#brandMark .logo-bowl')).toHaveCount(1);
  expect(await fontOf(page.locator('body'))).toContain('JetBrains Mono');
  expect(await page.evaluate(async () => {
    await document.fonts.ready;
    await document.fonts.load('13px "JetBrains Mono"');
    return document.fonts.check('13px "JetBrains Mono"');
  })).toBe(true);

  await page.locator('#newThreadBtn').click();
  await page.locator('#promptInput').fill('hello `there`');
  await expect(page.locator('#sendBtn')).toHaveCSS('background-color', 'rgb(212, 69, 42)');
  await page.locator('#sendBtn').click();
  const reply = page.locator('.md').filter({ hasText: 'Echo:' }).first();
  await expect(reply).toBeVisible();
  expect(await fontOf(reply)).toMatch(/^Geist/);
  expect(await fontOf(reply.locator('code').first())).toContain('JetBrains Mono');

  await page.locator('#settingsBtn').click();
  const sw = page.locator('#replyFontSwitch');
  await expect(sw).toHaveAttribute('aria-checked', 'false');
  await sw.click();
  await expect(sw).toHaveAttribute('aria-checked', 'true');
  await expect(page.locator('html')).toHaveAttribute('data-reply-font', 'mono');
  expect(await fontOf(reply)).toContain('JetBrains Mono');

  await page.reload();
  await expect(page.locator('html')).toHaveAttribute('data-reply-font', 'mono');
  await page.locator('#settingsBtn').click();
  await expect(page.locator('#replyFontSwitch')).toHaveAttribute('aria-checked', 'true');
  await page.locator('#replyFontSwitch').click();
  await expect(page.locator('html')).not.toHaveAttribute('data-reply-font', 'mono');
  errors.expectNone();
});

// Upgrading from acp-connector: saved browser settings move to ramen.* keys
// on first load, so the user keeps them.
test('pre-rename acp-connector.* storage carries over on first load', async ({ page, app, errors }) => {
  await page.addInitScript(() => {
    if (sessionStorage.getItem('seeded')) return;
    sessionStorage.setItem('seeded', '1');
    localStorage.setItem('acp-connector.replyFont', 'mono');
    localStorage.setItem('acp-connector.notifications', '0');
  });
  await app.open();
  await expect(page.locator('html')).toHaveAttribute('data-reply-font', 'mono');
  const stored = await page.evaluate(() => {
    const keys = [];
    for (let i = 0; i < localStorage.length; i += 1) keys.push(localStorage.key(i));
    return {
      font: localStorage.getItem('ramen.replyFont'),
      notify: localStorage.getItem('ramen.notifications'),
      legacy: keys.filter((key) => key.startsWith('acp-connector.')),
    };
  });
  expect(stored).toEqual({ font: 'mono', notify: '0', legacy: [] });
  await page.locator('#settingsBtn').click();
  await expect(page.locator('#notifySwitch')).toHaveAttribute('aria-checked', 'false');
  errors.expectNone();
});
