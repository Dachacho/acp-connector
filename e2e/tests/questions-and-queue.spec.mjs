// Real-browser journeys for interactive ask_question prompts and queued
// follow-ups, driven by the scripted provider's ASK: and HOLD: triggers.
import { test, expect } from './fixtures.mjs';

test('interactive question: pick an option, submit, and the turn resumes with the answer', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('ASK:Choose a deployment target');
  const threadId = app.currentThreadId();

  // The question modal appears with the scripted options.
  const overlay = page.locator('#questionOverlay');
  await expect(overlay).toBeVisible();
  const body = page.locator('#questionBody');
  await expect(body.locator('.question-prompt')).toHaveText('Choose a deployment target');
  const options = body.locator('.question-opt');
  await expect(options).toHaveCount(2);
  await expect(options.nth(0).locator('.question-opt-text')).toHaveText('Alpha');
  await expect(options.nth(1).locator('.question-opt-text')).toHaveText('Beta');

  // The sidebar row flags the thread as waiting for the user's answer.
  const row = page.locator('.thread-row.is-active');
  await expect(row).toHaveClass(/is-attention/);
  await expect(row.locator('.thread-state.is-attention')).toHaveCount(1);

  // Select Beta (single-select) and submit through the UI.
  const beta = options.filter({ hasText: 'Beta' });
  const submit = page.locator('#submitQuestionBtn');
  const custom = body.locator('.question-other');
  await expect(submit).toBeDisabled();
  await custom.fill('custom');
  await expect(submit).toBeEnabled();
  await custom.fill('  ');
  await expect(submit).toBeDisabled();
  await beta.click();
  await expect(submit).toBeEnabled();
  await beta.click();
  await expect(submit).toBeDisabled();
  await beta.click();
  await expect(beta).toHaveClass(/is-selected/);
  await expect(options.filter({ hasText: 'Alpha' })).not.toHaveClass(/is-selected/);
  await submit.click();

  // The prompt closes and the turn resumes with the chosen answer.
  await expect(overlay).toBeHidden();
  await expect(page.locator('.toast')).toHaveCount(0);
  await expect(body.locator('.question-block')).toHaveCount(0);
  await expect(page.locator('.msg-assistant').last()).toContainText('Answered: Beta');
  await app.expectSettled();
  await expect(row).not.toHaveClass(/is-attention/);
  await expect(page.locator('.thread-state.is-attention')).toHaveCount(0);

  await expect.poll(async () => (await daemon.api(`/api/threads/${threadId}`)).thread.status).not.toBe('running');
  errors.expectNone();
});

test('queued prompt auto-drains after the running turn finishes', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('HOLD:q1');
  const threadId = app.currentThreadId();

  // The first turn streams and then blocks on the hold.
  const streaming = page.locator('.msg-assistant.is-streaming');
  await expect(streaming).toHaveCount(1);
  await expect(streaming).toContainText('Holding q1');
  await expect(page.locator('#cancelBtn')).toBeVisible();

  // The composer is in queue mode while the turn runs.
  const input = page.locator('#promptInput');
  await expect(input).toBeEnabled();
  await expect(input).toHaveAttribute('placeholder', 'Queue a follow-up…');
  await expect(page.locator('#sendBtn')).toHaveAttribute('aria-label', 'Queue follow-up');

  // Queue a follow-up without interrupting the running turn.
  await input.fill('after hold');
  await page.locator('#sendBtn').click();

  const queueBar = page.locator('#queueBar');
  await expect(queueBar).toBeVisible();
  await expect(queueBar.locator('.queue-item')).toHaveCount(1);
  await expect(queueBar.locator('.queue-text')).toHaveText('after hold');
  await expect(queueBar.locator('.queue-count')).toHaveText('1');
  await expect(page.locator('.toast')).toHaveCount(0);
  // Still holding: the queued prompt must not have started or cancelled the turn.
  await expect(streaming).toHaveCount(1);
  await expect(streaming).not.toContainText('released');

  await daemon.api('/e2e/release?key=q1', { method: 'POST' });

  // The first turn completes, then the queue drains into a second turn.
  const assistants = page.locator('.msg-assistant');
  await expect(assistants.first()).toContainText('Holding q1 released');
  await expect(assistants).toHaveCount(2);
  await expect(assistants.last()).toContainText('Echo: after hold');
  await expect(queueBar).toBeHidden();
  await expect(queueBar.locator('.queue-item')).toHaveCount(0);
  await app.expectSettled();

  // Server agrees: idle, empty queue, and history in order.
  await expect.poll(async () => (await daemon.api(`/api/threads/${threadId}`)).thread.status).not.toBe('running');
  const queue = await daemon.api(`/api/threads/${threadId}/queue`);
  expect(queue.items ?? []).toHaveLength(0);
  const detail = await daemon.api(`/api/threads/${threadId}`);
  const turns = detail.messages.filter((m) => m.role === 'user' || m.role === 'assistant').map((m) => `${m.role}:${m.content}`);
  expect(turns).toEqual(['user:HOLD:q1', 'assistant:Holding q1 released', 'user:after hold', 'assistant:Echo: after hold']);
  await expect(page.locator('.msg-user')).toHaveCount(2);
  errors.expectNone();
});
