import { test, expect } from './fixtures.mjs';

test('new-thread shortcut opens a draft from the page and prompt, but not from search', async ({ page, app, errors }) => {
  await app.open();

  // The advertised hint is the cross-browser chord, not browser-reserved Cmd/Ctrl+N.
  await expect(page.locator('#newThreadKbd')).toHaveText(/^(Alt\+Shift\+N|⌥⇧N)$/);

  // Works from the page with no focused input.
  await page.keyboard.press('Alt+Shift+N');
  await expect(page.locator('#threadTitle')).toHaveText('New thread');
  await expect(page.locator('#composer')).toBeVisible();
  await expect(page.locator('#promptInput')).toBeFocused();

  // Leave the draft for a real thread so opening another draft changes state.
  await app.newThread('existing thread');
  await app.expectSettled();

  // Must not fire while typing in the sidebar search input.
  await page.locator('#threadSearch').focus();
  await page.keyboard.press('Alt+Shift+N');
  await expect(page).toHaveURL(/thr_/);
  await expect(page.locator('#threadTitle')).not.toHaveText('New thread');

  // Still works while the main prompt textarea has focus.
  await page.locator('#promptInput').focus();
  await page.keyboard.press('Alt+Shift+N');
  await expect(page.locator('#threadTitle')).toHaveText('New thread');
  await expect(page.locator('#composer')).toBeVisible();
  await expect(page.locator('#promptInput')).toBeFocused();
  await expect(page).not.toHaveURL(/thr_/);
  errors.expectNone();
});
