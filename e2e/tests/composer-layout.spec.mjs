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

for (const viewport of [{ width: 1280, height: 800 }, { width: 390, height: 844 }]) {
  test(`jump-to-latest button clears a tall composer at ${viewport.width}px`, async ({ page, app }) => {
    await page.setViewportSize(viewport);
    await app.open();
    if (viewport.width < 700) await page.locator('#menuBtn').click();
    await app.newThread('hello');
    await app.expectSettled();
    await page.locator('#promptInput').fill('long prompt line\n'.repeat(12));
    const jump = page.locator('#jumpBtn');
    // Make the transcript scrollable, then scroll away from the bottom. A late
    // transcript render can drop the spacer or snap back to the bottom, so
    // redo it until the button shows.
    await expect(async () => {
      await page.evaluate(() => {
        if (!document.getElementById('testSpacer')) {
          const spacer = document.createElement('div');
          spacer.id = 'testSpacer';
          spacer.style.height = '3000px';
          document.getElementById('messagesInner').prepend(spacer);
        }
        const box = document.getElementById('messages');
        box.scrollTop = 0;
        box.dispatchEvent(new Event('scroll'));
      });
      await expect(jump).toBeVisible({ timeout: 1000 });
    }).toPass();
    const btn = await jump.boundingBox();
    const shell = await page.locator('#composerShell').boundingBox();
    expect(btn.y + btn.height).toBeLessThanOrEqual(shell.y);
  });
}
