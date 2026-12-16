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
