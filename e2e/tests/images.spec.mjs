import { writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { test, expect } from './fixtures.mjs';

test('assistant image links load only on click and release the shared preview', async ({ page, daemon, app }) => {
  const svg = '<svg xmlns="http://www.w3.org/2000/svg" width="42" height="20"><rect width="42" height="20"/></svg>';
  writeFileSync(join(daemon.workspace, 'my plot.svg'), svg);
  const remote = 'https://example.invalid/photo.png?v=2';
  const requests = [];
  page.on('request', req => {
    if (req.resourceType() === 'image') requests.push(req.url());
  });
  await page.route('https://example.invalid/**', route => route.fulfill({ contentType: 'image/svg+xml', body: svg }));
  await app.open();
  await app.newThread(`![](my%20plot.svg) [Photo](${remote}) [Source](README.md)`);
  await app.expectSettled();
  const reply = page.locator('.msg-assistant').last();
  const preview = page.locator('#lightboxImg');
  expect(requests.filter(url => url.includes('/api/image') || url.startsWith(remote))).toEqual([]);
  for (const name of ['View image', 'Photo']) {
    await reply.getByRole('link', { name }).click();
    await expect(preview).toBeVisible();
    await expect(preview).toHaveJSProperty('naturalWidth', 42);
    await page.keyboard.press('Escape');
    await expect(preview).not.toHaveAttribute('src');
  }
  expect(requests).toContain(remote);
  await reply.getByRole('link', { name: 'Source' }).click();
  await expect(page.locator('#codeBody')).toContainText('e2e workspace');
});

test('a temporary screenshot outside the project opens and invalid files explain the failure', async ({ page, daemon, app, errors }) => {
  const screenshot = join(daemon.dir, 'outside.png');
  const invalid = join(daemon.dir, 'invalid.png');
  await app.open();
  await page.screenshot({ path: screenshot, clip: { x: 0, y: 0, width: 64, height: 32 } });
  writeFileSync(invalid, 'not an image');
  await app.newThread(`[Screenshot](<${screenshot}>) [Invalid](<${invalid}>)`);
  await app.expectSettled();
  const reply = page.locator('.msg-assistant').last();
  await reply.getByRole('link', { name: 'Screenshot' }).click();
  await expect(page.locator('#lightboxImg')).toHaveJSProperty('naturalWidth', 64);
  await page.keyboard.press('Escape');
  errors.expectNone();
  await reply.getByRole('link', { name: 'Invalid' }).click();
  await expect(page.locator('.toast-msg')).toContainText('Expected a valid PNG');
  await expect(page.locator('#lightbox')).toBeHidden();
  // Both the image load and the diagnostic request intentionally return 415.
  expect(errors.list.filter(line => line.startsWith('http 415:'))).toHaveLength(2);
  for (const line of errors.list) {
    expect(line).toMatch(/^(http 415: GET .*\/api\/image\?|console.error: Failed to load resource: .*415)/);
  }
  errors.list.length = 0;
});
