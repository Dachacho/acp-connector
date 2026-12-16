// A single failed tool call is routine agent work. It must leave the collapsed
// tool group calm/neutral instead of painting the header and activity icon red
// and keeping the whole turn in a lingering alarm state.
import { test, expect } from './fixtures.mjs';

const DANGER = 'rgb(223, 107, 107)';
const WARN = 'rgb(217, 169, 89)';

test('a failed tool call never paints the tool group header or activity icon red', async ({ page, app, errors }) => {
  await app.open();
  await app.newThread('TOOLFAIL:rg missing');

  await expect(page.locator('.msg-assistant').last()).toContainText('Recovered after the tool error.');
  await app.expectSettled();

  const group = page.locator('.tool-group').last();
  await expect(group).toHaveClass(/is-done/);
  await expect(group).not.toHaveClass(/is-failed/);
  await expect(group.locator('.tool-group-label')).toContainText('Ran rg missing · 1 failed');

  const headColor = await group.locator('.tool-group-head').evaluate((node) => getComputedStyle(node).color);
  expect(headColor).not.toBe(DANGER);
  const iconColor = await group.locator('.activity-icon').evaluate((node) => getComputedStyle(node).color);
  expect(iconColor).not.toBe(DANGER);
  await expect(group).not.toHaveAttribute('open', '');

  // Only the expanded individual tool call shows a quiet amber status.
  await group.locator('.tool-group-head').click();
  await expect(group).toHaveAttribute('open', '');
  const pill = group.locator('.tool-pill');
  await expect(pill).toHaveCount(1);
  await expect(pill).toHaveClass(/is-failed/);
  await expect(pill.locator('.tool-status')).toHaveText('failed');
  const statusColor = await pill.locator('.tool-status').evaluate((node) => getComputedStyle(node).color);
  expect(statusColor).toBe(WARN);
  const pillBorder = await pill.evaluate((node) => getComputedStyle(node).borderTopColor);
  expect(pillBorder).not.toContain('212, 106, 106');

  // Reloading the persisted transcript must not resurrect the red alarm state.
  await page.reload();
  const reloaded = page.locator('.tool-group').last();
  await expect(reloaded).toHaveClass(/is-done/);
  await expect(reloaded).not.toHaveClass(/is-failed/);
  const reloadedHead = await reloaded.locator('.tool-group-head').evaluate((node) => getComputedStyle(node).color);
  expect(reloadedHead).not.toBe(DANGER);
  const reloadedIcon = await reloaded.locator('.activity-icon').evaluate((node) => getComputedStyle(node).color);
  expect(reloadedIcon).not.toBe(DANGER);
  errors.expectNone();
});
