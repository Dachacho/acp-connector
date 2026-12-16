// Delegated subagent cards carry provider + model from the persisted card JSON
// and from live subagent_update events, so the drawer row and opened pane show
// the provider icon and model label.
import { test, expect } from './fixtures.mjs';

// svgIcon names icons only through their path data (web/js/state.js ICONS).
const OPENCODE_ICON_PATHS = [
  'M12 2 22 7 12 12 2 7Z',
  'm2 12 10 5 10-5M2 17l10 5 10-5',
];

async function expectProviderCard(card) {
  await expect(card).toHaveCount(1);
  const head = card.locator('.subagent-head');
  await expect(head).toHaveAttribute('title', 'opencode · mock-model');
  await expect(card.locator('.subagent-model')).toHaveText('Mock Model');
  const icon = head.locator('svg.agent-icon');
  await expect(icon).toHaveCount(1);
  const paths = await icon.locator('path').evaluateAll(
    (nodes) => nodes.map((node) => node.getAttribute('d')),
  );
  expect(paths).toEqual(OPENCODE_ICON_PATHS);
}

test('delegated subagent cards show the provider icon and model in the list and opened pane', async ({ page, app, errors }) => {
  await app.open();
  await app.newThread('DELEGATE: count files');
  await app.expectSettled();

  await page.locator('#subagentBar').click();
  const card = page.locator('.agent-pane .subagent-card').filter({ hasText: 'Mock subagent' });
  await expectProviderCard(card);

  await card.locator('.subagent-head').click();
  const pane = page.locator('.agent-pane');
  await expect(pane.locator('.agent-pane-head .subagent-model-chip')).toHaveText('Mock Model');
  await expect(pane).toContainText('Child handled: count files');
  await pane.locator('.agent-close').click();

  await page.reload();
  await page.locator('#subagentBar').click();
  const reloaded = page.locator('.agent-pane .subagent-card').filter({ hasText: 'Mock subagent' });
  await expectProviderCard(reloaded);
  await reloaded.locator('.subagent-head').click();
  await expect(page.locator('.agent-pane-head .subagent-model-chip')).toHaveText('Mock Model');
  errors.expectNone();
});
