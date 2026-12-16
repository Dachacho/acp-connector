// Real-browser regression for the sidebar worktree branch pill: hovering or
// clicking a worktree thread must not fade the pill out or make it flicker.
import { test, expect } from './fixtures.mjs';

test('worktree branch pill stays visible while hovering and clicking its thread', async ({ page, app, daemon, errors }) => {
  const created = await daemon.api('/api/threads', {
    method: 'POST',
    body: JSON.stringify({
      title: 'Worktree row',
      cwd: daemon.workspace,
      createWorktree: true,
      branch: 'feature/hover-check',
    }),
  });
  const id = created.thread?.id || created.id;

  // Collapse the 120ms tail fade so the assertions read settled styles.
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await app.open();

  const row = page.locator('.thread-row').filter({ has: page.locator(`.thread-open[data-id="${id}"]`) });
  const badge = row.locator('.thread-worktree');
  await expect(badge).toHaveText('feature/hover-check');

  const expectPillStable = async () => {
    await expect(badge).toBeVisible();
    // Poll through any in-flight sidebar re-render after selecting the thread.
    await expect.poll(() => badge.evaluate((el) => {
      const badgeStyle = getComputedStyle(el);
      const tail = el.closest('.thread-tail');
      const tailStyle = tail ? getComputedStyle(tail) : null;
      const row = el.closest('.thread-row');
      const tailRect = tail.getBoundingClientRect();
      const actionsRect = row.querySelector('.thread-actions').getBoundingClientRect();
      return {
        pill: badgeStyle.display !== 'none',
        visibility: badgeStyle.visibility,
        tailOpacity: tailStyle?.opacity,
        tailVisibility: tailStyle?.visibility,
        clearOfActions: tailRect.right <= actionsRect.left + 0.5,
      };
    })).toEqual({
      pill: true,
      visibility: 'visible',
      tailOpacity: '1',
      tailVisibility: 'visible',
      clearOfActions: true,
    });
  };

  await row.hover();
  await expectPillStable();

  await row.locator('.thread-open').click();
  await expect(row).toHaveClass(/is-active/);
  await expectPillStable();
  errors.expectNone();
});

test('draft shows worktree state only in the folder control', async ({ page, app }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await app.open();
  await page.locator('#menuBtn').click();
  await page.locator('#newThreadBtn').click();
  await page.locator('#draftCwdBtn').click();
  await page.locator('#draftWorktree').check();
  await expect(page.locator('#draftCwdBtn #draftWorktreeBadge')).toBeVisible();
  await expect(page.locator('.draft-state')).not.toContainText('worktree');
});
