import { appendFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { test, expect } from './fixtures.mjs';

test('Git drawer lists modified and untracked files and shows the README patch', async ({ app, daemon, page }) => {
  await app.open();
  await app.newThread('git check');
  await expect(page.locator('.msg-assistant')).toContainText('Echo: git check');
  await app.expectSettled();

  appendFileSync(join(daemon.workspace, 'README.md'), 'Added in the workspace\n');
  writeFileSync(join(daemon.workspace, 'notes.txt'), 'Local notes\n');

  await page.locator('#diffBtn').click();
  const drawer = page.locator('#diffDrawer');
  const readme = drawer.getByText('README.md', { exact: true });
  await expect(readme).toBeVisible();
  await expect(drawer.locator('.diff-file').filter({ hasText: 'notes.txt' })).toContainText('Untracked');
  await readme.click();
  await expect(drawer.locator('.diff-patch .diff-add')).toHaveText('+Added in the workspace');
  await drawer.locator('#closeDiffBtn').click();
  await expect(page.locator('#diffBadge .diff-add')).toHaveText('+2');
});

test('editing the latest user message replaces its reply while keeping earlier turns intact', async ({ app, page }) => {
  await app.open();
  await app.newThread('first message');
  const replies = page.locator('.msg-assistant');
  await expect(replies.last()).toContainText('Echo: first message');
  await app.expectSettled();

  await app.send('second message');
  await expect(replies.last()).toContainText('Echo: second message');
  await app.expectSettled();

  const users = page.locator('.msg-user');
  const first = users.first();
  const latest = users.last();

  // Only the latest user message exposes Edit.
  await expect(first.getByRole('button', { name: 'Edit message' })).toHaveCount(0);

  await latest.hover();
  const edit = latest.getByRole('button', { name: 'Edit message' });
  await expect(edit).toBeVisible();
  await edit.click();
  await latest.getByLabel('Edit prompt').fill('edited second message');
  await latest.getByRole('button', { name: 'Resend' }).click();

  await expect(replies.last()).toContainText('Echo: edited second message');
  await app.expectSettled();
  await expect(users).toHaveCount(2);
  await expect(users.first()).toContainText('first message');
  await expect(users.last()).toContainText('edited second message');
  await expect(replies).toHaveCount(2);
  await expect(replies.first()).toContainText('Echo: first message');
  await expect(replies.filter({ hasText: 'Echo: second message' })).toHaveCount(0);
});

test('editing a message does not get stuck when a thread reload finishes after SSE done', async ({ app, daemon, page, errors }) => {
  await app.open();
  await app.newThread('first message');
  const replies = page.locator('.msg-assistant');
  await expect(replies.last()).toContainText('Echo: first message');
  await app.expectSettled();

  await app.send('second message');
  await expect(replies.last()).toContainText('Echo: second message');
  await app.expectSettled();

  const id = app.currentThreadId();
  let holdSnapshots = true;
  const captured = Promise.withResolvers();
  const deliver = Promise.withResolvers();
  await page.route(`**/api/threads/${id}`, async (route) => {
    if (!holdSnapshots || route.request().method() !== 'GET') {
      await route.continue();
      return;
    }
    const response = await route.fetch();
    captured.resolve(await response.json());
    await deliver.promise;
    await route.fulfill({ response });
  });

  const users = page.locator('.msg-user');
  const latest = users.last();
  await latest.hover();
  await latest.getByRole('button', { name: 'Edit message' }).click();
  await latest.getByLabel('Edit prompt').fill('HOLD:edit-snap');
  await latest.getByRole('button', { name: 'Resend' }).click();

  try {
    const snap = await captured.promise;
    expect(snap.activeTurn).toBeTruthy();
    await expect(replies.last()).toContainText('Holding edit-snap');
    holdSnapshots = false;
    await daemon.api('/e2e/release?key=edit-snap', { method: 'POST' });
    await expect(replies.last()).toContainText('released');
    await app.expectSettled();
  } finally {
    holdSnapshots = false;
    deliver.resolve();
  }

  await expect(users).toHaveCount(2);
  await expect(users.last()).toContainText('HOLD:edit-snap');
  await expect(replies).toHaveCount(2);
  await expect(replies.first()).toContainText('Echo: first message');
  await expect(replies.last()).toContainText('Holding edit-snap released');
  await app.expectSettled();
  errors.expectNone();
});
