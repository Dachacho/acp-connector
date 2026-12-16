import { test, expect } from './fixtures.mjs';

const CATALOG = [
  { provider: 'claude', id: 'opus', label: 'Opus', defaultEffort: 'medium', reasoningEfforts: ['low', 'medium', 'high'] },
  { provider: 'codex', id: 'gpt-5.3-astra', label: 'GPT-5.3-Astra', defaultEffort: 'high', reasoningEfforts: ['low', 'high', 'xhigh'] },
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
  { provider: 'opencode', id: 'deepseek', label: 'DeepSeek' },
];

async function routeCatalog(page, models = CATALOG) {
  await page.route('**/api/models', route => route.fulfill({ json: { models } }));
}

test('mention picker supports effort queries, highlights, footer hints, and pill clicks', async ({ page, app, errors }) => {
  await routeCatalog(page);
  await app.open();
  await page.locator('#newThreadBtn').click();
  const prompt = page.locator('#promptInput');
  const pop = page.locator('#mentionPop');

  await prompt.fill('@opus-med');
  await expect(pop).toBeVisible();
  await expect(pop.locator('.model-row')).toHaveCount(1);
  await expect(pop.locator('.model-row-name')).toHaveText('Opus');
  await expect(pop.locator('.model-row-name .mention-hit')).toHaveText('Opus');
  await expect(pop.locator('.effort-pill[data-effort=medium]')).toHaveClass(/is-on/);
  await expect(pop.locator('.mention-foot')).toBeVisible();
  await expect(pop.locator('.mention-foot')).toContainText('effort');
  await expect(pop.locator('.mention-foot')).toContainText('insert');

  await prompt.press('ArrowRight');
  await expect(pop.locator('.effort-pill.is-on')).toHaveAttribute('data-effort', 'high');
  await prompt.press('Enter');
  await expect(prompt).toHaveValue('@opus-high ');

  await prompt.fill('@acp');
  await expect(pop.locator('.model-row-name')).toHaveText('Gemini 4 Neon');
  await expect(pop.locator('.mention-provider .mention-hit')).toHaveText('ACP');
  await expect(pop.locator('.mention-foot')).not.toContainText('effort');

  await prompt.fill('@opus');
  await page.locator('#mentionPop [data-effort=low]').click();
  await expect(prompt).toHaveValue('@opus-low ');
  await expect(prompt).toBeFocused();
  await expect(pop).toBeHidden();

  await prompt.fill('@opus');
  await expect(pop.locator('.mention-cue')).toHaveText('Recent');
  errors.expectNone();
});

test('mention picker works mid-sentence and around punctuation but ignores emails', async ({ page, app, errors }) => {
  await routeCatalog(page, [
    { provider: 'opencode', id: 'opus', label: 'Opus', defaultEffort: 'medium', reasoningEfforts: ['low', 'medium', 'high'] },
  ]);
  await app.open();
  await page.locator('#newThreadBtn').click();
  const prompt = page.locator('#promptInput');
  const pop = page.locator('#mentionPop');

  await prompt.fill('mail user@example.com');
  await expect(pop).toBeHidden();

  await prompt.fill('ask (check @opus-high');
  await expect(pop).toBeVisible();
  await expect(pop.locator('.model-row')).toHaveCount(1);
  await prompt.press('Tab');
  await expect(prompt).toHaveValue('ask (check @opus-high ');
  await prompt.type('and send');
  await expect(prompt).toHaveValue('ask (check @opus-high and send');

  await prompt.fill('fix (@opus-high)');
  await prompt.evaluate((el) => {
    const caret = el.value.length - 1;
    el.setSelectionRange(caret, caret);
    el.dispatchEvent(new Event('input', { bubbles: true }));
  });
  await expect(pop).toBeVisible();
  await prompt.press('Enter');
  await expect(prompt).toHaveValue('fix (@opus-high)');

  await prompt.fill('fix @opus-high');
  await expect(pop).toBeVisible();
  await prompt.press('Enter');
  await expect(prompt).toHaveValue('fix @opus-high ');
  await prompt.press('Backspace');
  await expect(prompt).toHaveValue('fix @opus-high');
  await expect(pop).toBeHidden();
  await prompt.type(')');

  const sent = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/messages'));
  await prompt.press('Enter');
  expect((await sent).postDataJSON()).toMatchObject({
    content: 'fix @opus-high)',
    modelMentions: [{ token: '@opus-high', provider: 'opencode', model: 'opus#effort=high', label: 'Opus' }],
  });
  await app.expectSettled();
  errors.expectNone();
});

test('mention popover stays inside a narrow viewport and scrolls the active row into view', async ({ page, app, errors }) => {
  await page.setViewportSize({ width: 390, height: 700 });
  const models = Array.from({ length: 12 }, (_, i) => ({
    provider: 'opencode',
    id: `model-${i + 1}`,
    label: `Model ${String(i + 1).padStart(2, '0')}`,
  }));
  await routeCatalog(page, models);
  await app.open();
  await page.locator('#menuBtn').click();
  await page.locator('#newThreadBtn').click();
  const prompt = page.locator('#promptInput');
  const pop = page.locator('#mentionPop');

  await prompt.fill('@model');
  await expect(pop).toBeVisible();
  await expect(pop.locator('.model-row')).toHaveCount(12);
  const box = await pop.boundingBox();
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.y).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(390);
  expect(box.y + box.height).toBeLessThanOrEqual(700);
  await expect(pop.locator('.mention-foot')).toBeVisible();

  await prompt.press('ArrowUp');
  const active = pop.locator('.model-row.is-active');
  await expect(active).toHaveCount(1);
  await expect(active.locator('.model-row-name')).toHaveText('Model 12');
  const visible = await active.evaluate((row) => {
    const list = row.closest('.mention-list');
    const rowRect = row.getBoundingClientRect();
    const listRect = list.getBoundingClientRect();
    return rowRect.top >= listRect.top - 0.5 && rowRect.bottom <= listRect.bottom + 0.5;
  });
  expect(visible).toBe(true);
  errors.expectNone();
});
