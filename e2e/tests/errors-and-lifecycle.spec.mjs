// Real-browser journeys for provider failures and thread lifecycle under load:
// a failed turn must settle and recover, and switching/deleting a busy thread
// must not disturb another thread or log console/page errors.
import { test, expect } from './fixtures.mjs';

test('provider error surfaces, settles, and recovers on the next prompt', async ({ page, app, errors }) => {
  await app.open();
  await app.newThread('ERROR:simulated boom');

  // The scripted ERROR trigger streams "Starting " then fails with the message.
  await expect(page.locator('.error-note')).toContainText(/simulated boom/i);
  await app.expectSettled();
  await expect(page.locator('.msg-assistant')).not.toContainText('Starting');
  await expect(page.locator('.msg-assistant.is-streaming')).toHaveCount(0);
  errors.expectNone();

  // A follow-up turn on the same thread must run cleanly after the error.
  await app.send('recovered');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: recovered');
  await app.expectSettled();
  errors.expectNone();
});

test('raw provider errors read as sentences in the note and toast', async ({ page, app, errors }) => {
  await app.open();
  await app.newThread('ERROR:acp: Internal error (code -32603)');

  // The provider prefix and JSON-RPC code are dropped; the raw text stays on hover.
  const note = page.locator('.error-note');
  await expect(note).toHaveText('Internal error');
  await expect(note).toHaveAttribute('title', 'acp: Internal error (code -32603)');
  const toast = page.locator('.toast.is-error');
  await expect(toast.locator('.toast-msg')).toHaveText('Internal error');
  for (const width of [820, 390]) {
    await page.setViewportSize({ width, height: 700 });
    const box = await toast.boundingBox();
    expect(box.width).toBeLessThanOrEqual(Math.min(380, width - 24));
    expect(box.y + box.height).toBeLessThan((await page.locator('#composer').boundingBox()).y);
  }
  await page.locator('#menuBtn').click();
  await expect(toast).toHaveCount(0);
  await app.expectSettled();
  errors.expectNone();
});

test('switching to a new thread and deleting a busy background thread leaves the new thread healthy', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('SLOW:busy');

  // Thread A is actively streaming; its turn stays blocked until cancelled.
  const streaming = page.locator('.msg-assistant.is-streaming');
  await expect(streaming).toContainText('Working slowly');
  const threadAId = app.currentThreadId();
  expect(threadAId).not.toBe('');

  // Leave Thread A running in the background and start Thread B.
  await app.newThread('thread b prompt');
  await expect.poll(() => app.currentThreadId()).not.toBe(threadAId);
  const threadBId = app.currentThreadId();
  expect(threadBId).not.toBe('');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: thread b prompt');
  await app.expectSettled();
  await expect(page.locator('#messagesInner')).not.toContainText('Working slowly');
  errors.expectNone();

  // Delete the busy Thread A through its sidebar row menu.
  const rowA = page.locator('#sidebar .thread-row').filter({
    has: page.locator(`.thread-open[data-id="${threadAId}"]`),
  });
  await expect(rowA).toBeVisible();
  await rowA.hover();
  // Deleting a thread asks for native confirmation.
  page.on('dialog', (dialog) => dialog.accept());
  const deleteItem = page.locator('.thread-menu-item.is-danger');
  for (let attempt = 0; ; attempt++) {
    await rowA.locator('.thread-menu-btn').click();
    try {
      await deleteItem.click({ timeout: 1_500 });
      break;
    } catch (err) {
      // A scheduled sidebar refresh can close the menu mid-click; retry.
      if (attempt >= 4) throw err;
    }
  }
  await expect(rowA).toHaveCount(0);
  const listed = await daemon.api('/api/threads');
  const listedIds = listed.threads.map((thread) => thread.id);
  expect(listedIds).not.toContain(threadAId);
  expect(listedIds).toContain(threadBId);

  // Thread B stays selected and healthy after Thread A is removed.
  await expect(page).toHaveURL(new RegExp(threadBId));
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: thread b prompt');
  await app.send('still healthy');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: still healthy');
  await app.expectSettled();
  errors.expectNone();
});

for (const [mode, outcome] of [['HOLD', 'released'], ['HOLD_ERROR', /simulated boom/i]]) {
  test(`a delayed snapshot cannot restart a turn after ${mode === 'HOLD' ? 'success' : 'failure'}`, async ({ page, app, daemon, errors }) => {
    await app.open();
    await app.newThread(`${mode}:snapshot`);
    const replies = page.locator('.msg-assistant');
    await expect(replies).toContainText('Holding snapshot');

    // Capture a real live snapshot, but deliver it only after the terminal SSE.
    const id = app.currentThreadId();
    const captured = Promise.withResolvers();
    const deliver = Promise.withResolvers();
    await page.route(`**/api/threads/${id}`, async (route) => {
      const response = await route.fetch();
      captured.resolve(await response.json());
      await deliver.promise;
      await route.fulfill({ response });
    }, { times: 1 });
    const reconciled = page.evaluate(async (threadId) => {
      const { reconcileLiveTurn } = await import('/js/streams.js');
      await reconcileLiveTurn(threadId);
    }, id);
    try {
      expect((await captured.promise).activeTurn.text).toContain('Holding snapshot');
      await daemon.api('/e2e/release?key=snapshot', { method: 'POST' });
      await expect(replies).toContainText(outcome);
      await app.expectSettled();
    } finally {
      deliver.resolve();
      await reconciled;
    }
    expect(await replies.count()).toBe(1);
    await expect(replies).toContainText(outcome);
    await app.expectSettled();
    errors.expectNone();
  });
}
