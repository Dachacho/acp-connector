// Real-browser journey for the composer handoff preview: switching provider
// mid-thread shows what the new provider will be handed before sending.
import { test, expect } from './fixtures.mjs';

test.use({ daemonArgs: ['-extra-provider', 'codex'] });

test('switching provider previews the handoff and clears after sending', async ({ page, app, errors }) => {
  await app.open();
  await app.newThread('ORIGINAL TASK: fix the login bug');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: ORIGINAL TASK');
  await app.expectSettled();

  // Same provider, fully synced: nothing to hand off.
  await expect(page.locator('#handoffBar')).toBeHidden();

  // Switch to the other provider.
  await page.locator('#modelPillBtn').click();
  await page.locator('#modelList .model-row:not(.is-selected)').first().click();

  const bar = page.locator('#handoffBar');
  const pill = page.locator('#handoffPill');
  await expect(bar).toBeVisible();
  await expect(pill).toContainText(/Handoff → .* · 2 msgs \(~\d+ tok\)/);
  await expect(pill).not.toContainText('dropped');

  await pill.click();
  await expect(pill).toHaveAttribute('aria-expanded', 'true');
  await expect(page.locator('#handoffText')).toContainText('[user] ORIGINAL TASK: fix the login bug');
  await expect(page.locator('#handoffText')).toContainText('<context_handoff>');

  // Opening a new draft thread must hide the previous thread's handoff preview;
  // returning to the thread brings the preview back cleanly.
  await page.locator('#newThreadBtn').click();
  await expect(bar).toBeHidden();
  await page.locator('#sidebar .thread-row').first().click();
  await expect(bar).toBeVisible();

  // Sending consumes the handoff; the new provider is in sync afterwards.
  await app.send('now write tests');
  await expect(bar).toBeHidden();
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: now write tests');
  await app.expectSettled();
  await expect(bar).toBeHidden();
  errors.expectNone();
});
