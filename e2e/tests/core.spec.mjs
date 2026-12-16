// Real-browser journeys against the real httpapi server + SQLite, driven by
// the deterministic scripted provider in e2e/server.
import { test, expect } from './fixtures.mjs';

/* Read SSE frames from the daemon in Node until `predicate` matches one. */
async function firstSSEEvent(url, predicate, timeoutMs = 5_000) {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const res = await fetch(url, { headers: { Accept: 'text/event-stream' }, signal: ctrl.signal });
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buf = '';
    for (;;) {
      const { value, done } = await reader.read();
      if (done) throw new Error('SSE stream ended before a matching event');
      buf += decoder.decode(value, { stream: true });
      let idx;
      while ((idx = buf.indexOf('\n\n')) >= 0) {
        const frame = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        const data = frame.split('\n').filter((l) => l.startsWith('data:')).map((l) => l.slice(5).trim()).join('\n');
        if (!data) continue;
        const event = JSON.parse(data);
        if (predicate(event)) return event;
      }
    }
  } finally {
    clearTimeout(timer);
    ctrl.abort();
  }
}

test('journey 4: initial load shows sidebar + composer with zero errors', async ({ page, app, errors }) => {
  await app.open();
  await expect(page.locator('#threadList')).toBeAttached();
  await expect(page.locator('#threadEmpty')).toBeVisible();
  await expect(page.locator('#threadTitle')).toHaveText('Select a thread');
  // The daemon is healthy and the model catalog came from the scripted provider.
  await expect(page.locator('#settingsBtn')).toHaveClass(/is-live/);

  // Opening a draft reveals the composer with the scripted model preselected.
  await page.locator('#newThreadBtn').click();
  await expect(page.locator('#composer')).toBeVisible();
  await expect(page.locator('#promptInput')).toBeVisible();
  await expect(page.locator('#sendBtn')).toBeVisible();
  await expect(page.locator('#draftCwdLabel')).toHaveText('workspace');
  await expect(page.locator('#modelPillLabel')).toContainText(/Mock Model|mock-model/);
  await expect(page.locator('#promptInput')).toBeEnabled();
  errors.expectNone();
});

test('journey 1: stream a reply, then cancel a SLOW turn mid-stream', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('hello world');

  await expect(page.locator('.msg-user').last()).toContainText('hello world');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: hello world');
  await app.expectSettled();
  errors.expectNone();

  await app.send('SLOW: take your time');
  const streaming = page.locator('.msg-assistant.is-streaming');
  await expect(streaming).toHaveCount(1);
  await expect(streaming).toContainText('Working slowly on it');
  const cancel = page.locator('#cancelBtn');
  await expect(cancel).toBeVisible();
  await cancel.click();

  await app.expectSettled();
  const threadId = app.currentThreadId();
  await expect.poll(async () => (await daemon.api(`/api/threads/${threadId}`)).thread.status).not.toBe('running');

  // The thread remains usable after the cancel.
  await app.send('after cancel');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: after cancel');
  await app.expectSettled();
  errors.expectNone();
});

test('journey 2: delegation stays in the drawer without shifting chat', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('DELEGATE: count files');

  // Wait for the final reply line first: expectSettled alone can pass before
  // the turn starts streaming, and a late line would read as a layout shift.
  await expect(page.locator('.msg-assistant').last()).toContainText('Delegation finished: done');
  await app.expectSettled();
  const chat = page.locator('#messagesInner');
  await expect(chat.locator('.subagent-card, .turn-wait-banner')).toHaveCount(0);
  await expect(chat.locator('.run-duration').last()).toHaveText(/\d+s/);
  const before = await chat.boundingBox();
  await page.locator('#subagentBar').click();
  expect(await chat.boundingBox()).toEqual(before);
  const card = page.locator('.agent-pane .subagent-card').filter({ hasText: 'Mock subagent' });
  await expect(card).toHaveCount(1);
  await expect(card).toHaveClass(/is-done/);
  await expect(card.locator('.subagent-badge')).not.toHaveText(/running/i);
  await expect(page.locator('.msg-assistant').last()).toContainText('Delegation finished: done');
  await app.expectSettled();

  await expect(card.locator('.run-duration')).toHaveText(/\d+s/);
  await card.locator('.subagent-head').click();
  const pane = page.locator('.agent-pane');
  await expect(pane).toBeVisible();
  await expect(pane).toContainText('Child handled: count files');
  await pane.locator('.agent-back').click();
  await expect(card).toBeVisible();
  await pane.locator('.agent-close').click();
  await expect(pane).toHaveCount(0);

  const detail = await daemon.api(`/api/threads/${app.currentThreadId()}`);
  expect(detail.children).toHaveLength(1);
  expect(detail.children[0].status).toBe('idle');
  await page.setViewportSize({ width: 375, height: 800 });
  await page.reload();
  await page.locator('#subagentBar').click();
  await expect(card).toHaveCount(1);
  await expect(card).toBeInViewport();
  expect(await pane.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true);
  await expect(card.locator('.run-duration')).toHaveText(/\d+s/);
  await expect(chat.locator('.subagent-card, .tool-group')).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(pane).toHaveCount(0);
  errors.expectNone();
});

test('async delegation wakes the idle parent with the result', async ({ page, app, errors }) => {
  await app.open();
  await app.newThread('ASYNC: summarize');

  const wake = page.locator('#messagesInner .msg-wake');
  await expect(wake).toHaveCount(1);
  await expect(wake.locator('.wake-summary')).toHaveText('Subagent results · 1 task');
  await expect(wake.locator('.msg-edit-btn')).toHaveCount(0);
  await expect(page.locator('.msg-assistant').last()).toContainText('Got subagent results.');
  await app.expectSettled();

  await wake.locator('.wake-summary').click();
  await expect(wake.locator('.wake-body')).toContainText('Child handled: summarize');
  await page.reload();
  await expect(page.locator('#messagesInner .msg-wake .wake-summary')).toHaveText('Subagent results · 1 task');
  errors.expectNone();
});

test('agent progress leaves streamed text intact and both timers advance', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('DELEGATE: HOLD:worker');
  const chat = page.locator('#messagesInner');
  const text = chat.locator('.msg-assistant .flow > .md');
  await expect(text).toHaveText('Before delegation.');
  await page.locator('#subagentBar').click();
  const row = page.locator('.agent-rows .subagent-head');
  await expect(row).toContainText('running');
  await expect(row.locator('.run-duration')).toHaveText(/[1-9]\d*s/);
  await expect(chat.locator('.run-duration')).toHaveText(/[1-9]\d*s/);
  await daemon.api('/e2e/release?key=worker', { method: 'POST' });
  await expect(row).toContainText('done');
  await expect(text).toHaveText('Before delegation. Delegation finished: done');
  await expect(chat.locator('.tool-group, .subagent-card')).toHaveCount(0);
  await app.expectSettled();
  errors.expectNone();
});

test('journey 3: daemon kill + restart on the same DB resyncs the open tab', async ({ page, app, daemon, errors }) => {
  await app.open();
  await app.newThread('before restart');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: before restart');
  await app.expectSettled();
  // A second turn pushes the tab's SSE cursor well past seq 0.
  await app.send('second message');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: second message');
  await app.expectSettled();
  errors.expectNone();

  const threadId = app.currentThreadId();
  const port = daemon.port;

  errors.allowTransientNetwork(true);
  await daemon.kill();
  await expect(page.locator('#settingsBtn')).toHaveClass(/is-warn|is-danger/);

  await daemon.start();
  expect(daemon.port).toBe(port);

  // A stale pre-restart cursor must be answered with snapshot_required.
  const snap = await firstSSEEvent(`${daemon.url}/api/threads/${threadId}/events?after=9999`, () => true);
  expect(snap.type).toBe('snapshot_required');

  await expect(page.locator('#settingsBtn')).toHaveClass(/is-live/, { timeout: 15_000 });
  errors.allowTransientNetwork(false);

  // History survived and nothing duplicated.
  await expect(page.locator('.msg-user')).toHaveCount(2);
  await expect(page.locator('.msg-assistant')).toHaveCount(2);
  await expect(page.locator('.msg-assistant').first()).toContainText('Echo: before restart');

  // Post-restart live events (seq restarted at 1) must render, not be dropped as stale.
  await app.send('after restart');
  await expect(page.locator('.msg-assistant').last()).toContainText('Echo: after restart');
  await app.expectSettled();
  await expect(page.locator('.msg-user')).toHaveCount(3);
  await expect(page.locator('.msg-assistant')).toHaveCount(3);

  const detail = await daemon.api(`/api/threads/${threadId}`);
  const roles = detail.messages.map((m) => m.role).filter((r) => r === 'user' || r === 'assistant');
  expect(roles).toEqual(['user', 'assistant', 'user', 'assistant', 'user', 'assistant']);
  errors.expectNone();
});
