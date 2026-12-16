import { test, expect } from './fixtures.mjs';

test('narrow draft keeps command descriptions and separates image controls', async ({ page, app }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.route('**/api/commands?*', route => route.fulfill({ json: { commands: [
    { name: 'resolve', kind: 'native', description: 'Resolve thread' },
    { name: 'reopen', kind: 'native', description: 'Reopen thread' },
    { name: 'usage', kind: 'native', description: 'View usage' },
  ] } }));
  await app.open();
  await page.locator('#menuBtn').click();
  await page.locator('#newThreadBtn').click();
  const prompt = page.locator('#promptInput');
  await prompt.fill('/');
  await expect(page.locator('.slash-name')).toHaveText(['/usage']);
  await expect(page.locator('.slash-desc')).toBeVisible();
  await expect(page.locator('.slash-kind')).toBeHidden();
  await prompt.fill('');
  const name = 'long-image-attachment-name.png';
  await page.locator('#attachInput').setInputFiles({
    name, mimeType: 'image/png', buffer: await page.screenshot(),
  });
  const chip = page.locator('.attachment-chip');
  await expect(chip).toBeVisible();
  const image = await chip.locator('img').boundingBox();
  const caption = await chip.locator('.attachment-name').boundingBox();
  expect(caption.x).toBeGreaterThanOrEqual(image.x + image.width);
  await chip.getByRole('button', { name: 'Remove ' + name }).click();
  await expect(chip).toHaveCount(0);
});
