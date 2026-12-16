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

test.describe('touch picker', () => {
  test.use({ hasTouch: true, viewport: { width: 390, height: 844 } });
  test('draft shows four full models with evenly spaced efforts', async ({ page, app }) => {
    const models = Array.from({ length: 10 }, (_, i) => ({
      provider: 'opencode', id: 'mock-' + i, label: 'Mock ' + i,
      defaultEffort: 'low', reasoningEfforts: ['low', 'medium', 'high'],
    }));
    await page.route('**/api/models', route => route.fulfill({ json: { models } }));
    await app.open();
    await page.locator('#menuBtn').click();
    await page.locator('#newThreadBtn').click();
    await page.locator('#modelPillLabel').click();
    const rows = page.locator('#modelList .model-row');
    await expect(rows.nth(3)).toBeInViewport({ ratio: 1 });
    await expect(page.locator('.model-keys')).toBeHidden();
    const pills = rows.first().locator('.effort-pill');
    await expect(pills).toHaveCount(3);
    const widths = await pills.evaluateAll(nodes => nodes.map(n => n.clientWidth));
    expect(Math.min(...widths)).toBeGreaterThan(80);
    expect(Math.max(...widths) - Math.min(...widths)).toBeLessThan(2);
  });
});

test('draft flags a remembered model missing from the catalog', async ({ page, app }) => {
  await page.addInitScript(() => localStorage.setItem('acp-connector.lastModel',
    JSON.stringify({ provider: 'opencode', model: 'retired-model' })));
  await page.route('**/api/models', route => route.fulfill({ json: {
    models: [{ provider: 'opencode', id: 'available', label: 'Available' }],
  } }));
  await app.open();
  await page.locator('#newThreadBtn').click();
  await expect(page.locator('#modelPillBtn')).toHaveAttribute('title', /retired-model.*Unavailable/);
  await page.locator('#modelPillBtn').click();
  await page.locator('#modelList .model-row-name').first().click();
  await expect(page.locator('#modelPillBtn')).not.toHaveClass(/is-unavailable/);
});
