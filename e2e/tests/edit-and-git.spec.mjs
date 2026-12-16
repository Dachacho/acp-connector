import { appendFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { test, expect } from './fixtures.mjs';

test('a small single change opens inline and reports commit scope', async ({ app, daemon, page }) => {
  await app.open();
  await app.newThread('single change');
  await app.expectSettled();
  appendFileSync(join(daemon.workspace, 'README.md'), 'One line\n');
  await page.locator('#diffBtn').click();
  await expect(page.locator('.diff-patch .diff-add')).toHaveText('+One line');
  await page.locator('#closeDiffBtn').click();
  await page.locator('#gitMenuBtn').click();
  await expect(page.locator('.git-scope')).toHaveText('1 file · +1 -0');
});

test('viewer keeps the full path and frees phone header space', async ({ app, page }) => {
  await app.open();
  await app.newThread('inspect file');
  await app.expectSettled();
  await page.evaluate(async () => {
    const { openCodeTarget } = await import('/js/drawers.js');
    await openCodeTarget('README.md');
  });
  await expect(page.locator('#codeFilePath')).toHaveText('README.md');
  await expect(page.locator('#codeFilePath')).toHaveAttribute('title', /\/workspace\/README\.md$/);
  await expect(page.locator('#openExternalBtn')).toBeVisible();
  await page.setViewportSize({ width: 375, height: 812 });
  await expect(page.locator('#openExternalBtn')).toBeHidden();
  await expect(page.locator('#copyCodeBtn')).toBeVisible();
});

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
  await expect(drawer.locator('.diff-patch')).toHaveCount(0);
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

test('Git actions support keyboard commit, model auto-naming, worktree options and narrow screens', async ({ app, page, daemon }) => {
  const status = {
    isGit: true, branch: 'feature/layout', baseBranch: 'main', isWorktree: true,
    dirty: true, hasRemote: true, hasGH: true, suggestedMessage: 'docs: update README.md and notes.txt',
  };
  await page.route('**/git/status', route => route.fulfill({ json: status }));
  await page.route('**/git/suggest', route => route.fulfill({ json: { message: 'feat(layout): improve workspace layout', source: 'model' } }));
  let body;
  await page.route('**/git/commit', route => {
    body = route.request().postDataJSON();
    Object.assign(status, { dirty: false, ahead: 2, prUrl: 'https://example.org/pull/7' });
    return route.fulfill({ json: { commit: 'abc', message: body.message } });
  });
  await app.open();
  await app.newThread('Improve workspace layout');
  await app.expectSettled();
  appendFileSync(join(daemon.workspace, 'README.md'), 'Workspace layout\n');
  writeFileSync(join(daemon.workspace, 'notes.txt'), 'Local notes\n');
  await page.locator('#diffBtn').click();
  await page.getByText('README.md', { exact: true }).click();
  await expect(page.locator('.diff-patch')).toBeVisible();
  await page.locator('#closeDiffBtn').click();
  const trigger = page.locator('#gitMenuBtn');
  const pop = page.locator('#gitMenuPop');
  await trigger.click();
  const msgInput = pop.getByLabel('Commit message', { exact: true });
  await expect(msgInput).toHaveValue('docs: update README.md and notes.txt');
  await expect(pop.getByRole('button', { name: 'Create PR' })).toBeDisabled();
  // Pick a model for git auto-naming; it persists and auto-fills the commit box.
  const modelSelect = pop.getByLabel('Auto-naming model');
  const firstModelValue = await modelSelect.locator('option:not([value=""])').first().getAttribute('value');
  expect(firstModelValue).toBeTruthy();
  await modelSelect.selectOption(firstModelValue);
  await expect(msgInput).toHaveValue('feat(layout): improve workspace layout');
  const squash = pop.getByRole('switch', { name: 'Squash' });
  await expect(squash).toBeChecked();
  await squash.click();
  await expect(squash).not.toBeChecked();
  await msgInput.press('Meta+Enter');
  await expect(pop.getByText('2 ahead')).toBeVisible();
  expect(body).toEqual({ message: 'feat(layout): improve workspace layout', push: false });
  await expect(pop.getByRole('button', { name: 'Push' })).toBeEnabled();
  await expect(pop.getByRole('link')).toHaveAttribute('href', status.prUrl);
  await page.keyboard.press('Escape');
  await expect(trigger).toBeFocused();
  // Settings dropdown also exposes the same Git auto-naming model selector.
  await page.locator('#settingsBtn').click();
  const settingsSelect = page.locator('#settingsGitModel');
  await expect(settingsSelect).toBeVisible();
  await expect(settingsSelect).toHaveValue(firstModelValue);
  await page.keyboard.press('Escape');

  await page.setViewportSize({ width: 360, height: 640 });
  Object.assign(status, { dirty: true, prUrl: '' });
  await trigger.click();
  await expect(pop.getByText('Commit & Push')).toBeVisible();
  expect(await pop.evaluate(node => node.getBoundingClientRect().left >= 0 &&
    node.getBoundingClientRect().right <= innerWidth && node.scrollWidth <= node.clientWidth)).toBe(true);
});
