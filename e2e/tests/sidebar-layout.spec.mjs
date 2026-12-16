import { test, expect } from './fixtures.mjs';

test('welcome action is centered and empty search can be cleared', async ({ page, app }) => {
  await app.open();
  await expect(page.locator('#threadEmpty')).toBeVisible();
  const heading = await page.locator('.empty-head h2').boundingBox();
  const button = await page.locator('.quick-actions button').boundingBox();
  expect(Math.abs(heading.x + heading.width / 2 - button.x - button.width / 2)).toBeLessThan(1);
  await expect(page.locator('.empty-hints')).not.toContainText(/new thread/i);
  const label = await page.locator('#recentsLabel').boundingBox();
  expect((await page.locator('#threadEmpty').boundingBox()).y - label.y - label.height).toBeLessThan(24);
  await page.locator('#threadSearch').fill('missing');
  await expect(page.locator('#recentsLabel')).toBeHidden();
  await page.getByRole('button', { name: 'Clear search' }).click();
  await expect(page.locator('#threadSearch')).toHaveValue('');
  await expect(page.locator('#recentsLabel')).toBeVisible();
});

test.describe('touch sidebar', () => {
  test.use({ hasTouch: true });

  test('clean prompt titles and resolve from overflow below a section heading', async ({ page, app }) => {
    await app.open();
    await app.newThread('## **Findings** in `main`\nMore details');
    await expect(page.locator('.msg-assistant')).toContainText('More details');
    await app.expectSettled();
    await expect(page.locator('#threadTitle')).toHaveText('Findings in main');
    await expect(page.locator('.thread-title')).toHaveText('Findings in main');
    await expect(page.locator('.thread-resolve-btn')).toBeHidden();
    await page.locator('.thread-menu-btn').tap();
    await page.getByRole('menuitem', { name: 'Resolve' }).tap();
    const toggle = page.locator('.resolved-toggle');
    await toggle.tap();
    const row = page.locator('#resolvedList .thread-row');
    await expect(row).toBeVisible();
    // Measure both rects in one page call and retry: a list refresh after
    // the resolve PATCH rebuilds the rows, detaching a handle mid-measure.
    await expect.poll(() => page.evaluate(() => {
      const rowEl = document.querySelector('#resolvedList .thread-row');
      const toggleEl = document.querySelector('.resolved-toggle');
      return rowEl && toggleEl ? rowEl.getBoundingClientRect().top - toggleEl.getBoundingClientRect().top : null;
    })).toBeGreaterThan(0);
  });

  test('an open row menu survives a background sidebar refresh', async ({ page, app }) => {
    await app.open();
    await app.newThread('menu refresh');
    await app.expectSettled();
    const id = await page.locator('.thread-open').first().getAttribute('data-id');
    await page.locator('.thread-menu-btn').tap();
    const resolve = page.getByRole('menuitem', { name: 'Resolve' });
    await expect(resolve).toBeVisible();

    // Rename through the API, then make the app reload and redraw the list.
    await page.evaluate(async (threadId) => {
      await fetch(`/api/threads/${threadId}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ title: 'Renamed elsewhere' }),
      });
      window.dispatchEvent(new Event('online'));
    }, id);
    await expect(page.locator('.thread-title')).toHaveText('Renamed elsewhere');

    await expect(page.locator('.thread-menu')).toBeVisible();
    await resolve.tap();
    await expect(page.locator('.thread-menu')).toHaveCount(0);
    await page.locator('.resolved-toggle').tap();
    await expect(page.locator('#resolvedList .thread-row')).toContainText('Renamed elsewhere');
  });
});
