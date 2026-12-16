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
