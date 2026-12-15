import { test, expect } from './fixtures.mjs';

test('model shortcuts, worker preferences and exact composer mentions', async ({ page, app, daemon, errors }) => {
  await page.route('**/api/models', route => route.fulfill({ json: { models: [{
    provider: 'opencode', id: 'mock-model', label: 'Mock Model',
    defaultEffort: 'low', reasoningEfforts: ['low', 'medium', 'high'],
  }] } }));
  await app.open();
  await page.locator('#newThreadBtn').click();
  const prompt = page.locator('#promptInput');
  const badge = page.locator('#modelPillEffort');
  await expect(badge).toHaveText('Low');
  await badge.click();
  await expect(badge).toHaveText('Med');
  await expect(page.locator('#modelPop')).toBeHidden();
  await prompt.press('Shift+Tab');
  await expect(badge).toHaveText('High');
  await prompt.press('Control+m');
  await expect(page.locator('#modelSearch')).toBeFocused();
  await page.keyboard.press('Meta+m');
  await expect(page.locator('#modelPop')).toBeHidden();
  await prompt.press('Meta+m');
  await page.locator('#modelList .model-pin').click();
  await page.locator('#modelList .worker-btn').click();
  await expect.poll(() => daemon.api('/api/prefs')).toMatchObject({
    pinnedModels: ['opencode::mock-model'], defaultDelegateProvider: 'opencode', defaultDelegateModel: 'mock-model#effort=high',
  });
  await page.reload();
  await page.locator('#newThreadBtn').click();
  await page.locator('#modelPillBtn').click();
  await expect(page.locator('#modelList .model-pin.is-on')).toBeVisible();
  await expect(page.locator('#modelList .worker-btn')).toHaveText('Worker');
  await prompt.fill('ask @mock');
  await page.locator('#mentionPop [data-effort=medium]').click();
  await expect(prompt).toHaveValue('ask @mock-model-medium ');
  const sent = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/messages'));
  await prompt.press('Enter');
  expect((await sent).postDataJSON()).toMatchObject({
    content: 'ask @mock-model-medium',
    modelMentions: [{ token: '@mock-model-medium', provider: 'opencode', model: 'mock-model#effort=medium', label: 'Mock Model' }],
  });
  await app.expectSettled();
  await expect(page.locator('.msg-user').last()).not.toContainText('Model references');
  errors.expectNone();
});

test('mention selection follows hover, survives filtering and cycles effort', async ({ page, app }) => {
  await page.route('**/api/models', route => route.fulfill({ json: { models: ['alpha', 'alpine'].map(id => ({
    provider: 'opencode', id, label: id, defaultEffort: 'low', reasoningEfforts: ['low', 'medium', 'high'],
  })) } }));
  await app.open();
  await page.locator('#newThreadBtn').click();
  const prompt = page.locator('#promptInput');
  const pop = page.locator('#mentionPop');
  await prompt.fill('@a');
  await pop.locator('.model-row').nth(1).hover();
  await expect(pop.locator('.is-active')).toHaveAttribute('data-index', '1');
  await prompt.press('l');
  await expect(pop.locator('.is-active')).toHaveAttribute('data-index', '1');
  await prompt.press('ArrowRight');
  await prompt.press('Enter');
  await expect(prompt).toHaveValue('@alpine-medium ');
  await prompt.fill('@alpha');
  await prompt.press('ArrowRight');
  await pop.locator('.model-row-name').click();
  await expect(prompt).toHaveValue('@alpha-medium ');
  await prompt.fill('@zzzzz');
  await prompt.press('ArrowLeft');
  await expect(pop).toBeHidden();
  await prompt.fill('@zzzz');

  await expect(pop).toHaveText('No matching models');
  await prompt.press('Escape');
  await expect(pop).toBeHidden();
});
