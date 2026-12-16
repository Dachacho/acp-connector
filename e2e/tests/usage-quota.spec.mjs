import { test, expect } from './fixtures.mjs';

// Quota meters come from a saved snapshot after a daemon restart (Claude
// reports usage only during a session). Saved numbers must say how old they
// are, and a window whose reset time has passed must not still read as spent.
test('saved quota shows its age and treats passed windows as reset', async ({ page, app }) => {
  const now = Date.now();
  await page.route('**/api/usage*', route => route.fulfill({ json: { providers: {
    claude: {
      today: {}, week: {}, allTime: {},
      quota: {
        provider: 'claude',
        plan: 'Claude Pro',
        source: 'live',
        fetchedAt: now - 3 * 3_600_000,
        windows: [
          { label: '5-hour limit', usedPercent: 100, remainingPercent: 0, limited: true, resetsAt: now - 60_000 },
          { label: 'Weekly limit', usedPercent: 40, remainingPercent: 60, resetsAt: now + 2 * 86_400_000 },
        ],
      },
    },
  } } }));
  await app.open();
  await page.locator('#usageBtn').click();

  const block = page.locator('.usage-quota').filter({ hasText: 'Claude Pro' });
  await expect(block.locator('.usage-quota-age')).toHaveText('as of 3h ago');

  const fiveHour = block.locator('.usage-quota-window').filter({ hasText: '5-hour limit' });
  await expect(fiveHour).toHaveClass(/is-rolled-over/);
  await expect(fiveHour).toContainText('reset since last check');
  await expect(fiveHour).toContainText('100% remaining');
  await expect(fiveHour).not.toContainText('limit reached');

  const weekly = block.locator('.usage-quota-window').filter({ hasText: 'Weekly limit' });
  await expect(weekly).toContainText('60% remaining');
  await expect(weekly).toContainText(/resets in 1d|resets in 2d/);

  // The sidebar badge must not warn about a window that has already reset.
  await expect(page.locator('#usageWarning')).toBeHidden();
});
