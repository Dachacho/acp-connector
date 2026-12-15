import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

const app = loadApp();
const { document } = app;

/* The harness strips boot(), which is where main.js binds the prompt 'input'
   event to setRunningUI(). syncRunningFromList() is exposed by the harness
   and ends in the same setRunningUI() call, so wiring 'input' to it here
   exercises the real send-button disabled logic without a browser. */
function setupComposer() {
  for (const key of Object.keys(app.dom)) delete app.dom[key];
  const nodes = {
    app: 'div',
    prompt: 'textarea',
    sendBtn: 'button',
    cancelBtn: 'button',
    attachBtn: 'button',
  };
  for (const [key, tag] of Object.entries(nodes)) app.dom[key] = document.createElement(tag);
  app.dom.prompt.value = '';
  app.dom.prompt.addEventListener('input', () => app.syncRunningFromList());

  app.state.currentThreadId = 'composer-thread';
  app.state.currentThread = null;
  app.state.drafting = false;
  app.state.creating = false;
  app.state.threads = [];
  app.state.pendingAttachments = [];
  app.state.runningThreads.delete('composer-thread');
  app.state.cancelling.delete('composer-thread');
  app.syncRunningFromList();
  return app.dom;
}

test('send button is disabled with an empty prompt and enabled after typing', () => {
  const dom = setupComposer();

  assert.equal(dom.sendBtn.disabled, true);
  assert.equal(dom.prompt.disabled, false);

  dom.prompt.value = 'hello';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, false);
  assert.equal(dom.sendBtn.getAttribute('aria-label'), 'Send message');

  dom.prompt.value = '   ';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);

  dom.prompt.value = '';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);
});

test('an attachment alone enables send, like typed text', () => {
  const dom = setupComposer();

  app.state.pendingAttachments.push({ id: 'att-1', name: 'shot.png' });
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, false);

  app.state.pendingAttachments = [];
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);
});

test('while a turn runs, Stop is shown and the send button becomes Queue', () => {
  const dom = setupComposer();

  app.state.threads = [{ id: 'composer-thread', title: 'Running', status: 'running' }];
  app.syncRunningFromList();
  assert.equal(dom.cancelBtn.hidden, false);

  dom.prompt.value = 'follow up later';
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, false);
  assert.match(dom.sendBtn.title, /Enter to queue/);
  assert.equal(dom.sendBtn.getAttribute('aria-label'), 'Queue follow-up');
});

test('redirect targets the visible turn, preserves a rejected draft and excludes mirrors', async () => {
  const dom = setupComposer();
  dom.toasts = document.createElement('div');
  const id = app.state.currentThreadId;
  app.state.selection = { provider: 'opencode', model: 'test' };
  app.state.threads = [{ id, status: 'running' }];
  app.syncRunningFromList();
  const live = app.liveTurnFromSnapshot(app.normalizeActiveTurn({ turnId: 'turn-1' }), {}, id);
  app.state.liveTurns.set(id, live);
  dom.prompt.dispatch('input');
  dom.prompt.value = 'change course';
  dom.prompt.dispatch('input');
  const requests = [];
  app.setFetch(async (url, init) => {
    requests.push([url, JSON.parse(init.body)]);
    return { ok: false, status: 409, headers: { get: () => '' }, text: async () => 'Turn changed' };
  });
  const enter = { key: 'Enter', preventDefault() {} };
  await app.handlePromptKey({ ...enter, shiftKey: true });
  await app.handlePromptKey({ ...enter, isComposing: true });
  assert.equal(requests.length, 0);
  await app.handlePromptKey(enter);
  assert.equal(requests.shift()[1].redirectTurnId, undefined);
  await app.handlePromptKey({ ...enter, ctrlKey: true });
  assert.equal(requests.shift()[1].redirectTurnId, 'turn-1');
  await app.handlePromptKey({ ...enter, metaKey: true });
  assert.deepEqual(requests, [[`/api/threads/${id}/messages`, {
    content: 'change course', provider: 'opencode', model: 'test', redirectTurnId: 'turn-1',
  }]]);
  assert.equal(dom.prompt.value, 'change course');
  live.mirrored = true;
  dom.prompt.dispatch('input');
  assert.equal(dom.sendBtn.disabled, true);
  assert.equal(dom.cancelBtn.hidden, true);
  app.state.liveTurns.delete(id);
});

test('changeModel rolls back selection on PATCH failure and defers PATCH on running provider switch', async () => {
  const dom = setupComposer();
  dom.toasts = document.createElement('div');
  dom.threadTitle = document.createElement('div');
  dom.topbarTrail = document.createElement('div');
  const id = app.state.currentThreadId;
  app.state.currentThread = { id, provider: 'acp', model: 'gemini-4-neon-high', status: 'idle' };
  app.state.selection = { provider: 'acp', model: 'gemini-4-neon-high' };

  let calls = 0;
  app.setFetch(async (_url, init) => {
    /* Only PATCHes matter here; the handoff preview GET is harmless. */
    if (init?.method === 'PATCH') calls += 1;
    return { ok: false, status: 409, headers: { get: () => '' }, text: async () => 'cannot switch provider' };
  });
  await app.changeModel({ provider: 'opencode', model: 'opencode-go/deepseek-v4.1-flash' });
  assert.equal(calls, 1);
  assert.deepEqual({ ...app.state.selection }, { provider: 'acp', model: 'gemini-4-neon-high' });

  // While running, switching provider targets the next/queued prompt without firing a 409 PATCH.
  app.state.threads = [{ id, provider: 'acp', model: 'gemini-4-neon-high', status: 'running' }];
  app.syncRunningFromList();
  calls = 0;
  await app.changeModel({ provider: 'codex', model: 'default' });
  assert.equal(calls, 0);
  assert.deepEqual({ ...app.state.selection }, { provider: 'codex', model: 'default' });
});

function setupHandoff() {
  const dom = setupComposer();
  dom.handoffBar = document.createElement('div');
  dom.handoffPill = document.createElement('button');
  dom.handoffText = document.createElement('pre');
  dom.handoffBar.hidden = true;
  dom.handoffText.hidden = true;
  return dom;
}

function jsonResponse(body) {
  return { ok: true, status: 200, headers: { get: () => 'application/json' }, text: async () => JSON.stringify(body), json: async () => body };
}

test('handoff pill shows what the selected provider will receive and expands to the exact text', async () => {
  const dom = setupHandoff();
  app.state.selection = { provider: 'codex', model: 'default' };
  const urls = [];
  app.setFetch(async (url) => {
    urls.push(String(url));
    return jsonResponse({ provider: 'codex', handoff: { text: '<context_handoff>\n[user] fix it\n</context_handoff>\n', mode: 'fresh', total: 12, included: 9, dropped: 3, anchorPinned: true, chars: 11000, approxTokens: 2750 } });
  });

  await app.refreshHandoffPreview();
  assert.match(urls[0], /\/api\/threads\/composer-thread\/handoff\?provider=codex$/);
  assert.equal(dom.handoffBar.hidden, false);
  assert.ok(dom.handoffBar.classList.contains('is-lossy'));
  const label = dom.handoffPill.textContent;
  assert.match(label, /9 msgs \(~2\.8k tok\)/);
  assert.match(label, /3 msgs dropped/);
  assert.match(label, /first prompt kept/);

  app.toggleHandoffText();
  assert.equal(dom.handoffText.hidden, false);
  assert.match(dom.handoffText.textContent, /\[user\] fix it/);
  assert.equal(dom.handoffPill.getAttribute('aria-expanded'), 'true');
  app.toggleHandoffText();
  assert.equal(dom.handoffText.hidden, true);
});

test('handoff pill stays hidden when nothing is unseen and ignores stale answers', async () => {
  const dom = setupHandoff();
  app.state.selection = { provider: 'acp', model: 'gemini-4-neon-high' };
  app.setFetch(async () => jsonResponse({ provider: 'acp', handoff: { text: '', mode: 'delta', total: 0, included: 0, dropped: 0 } }));
  await app.refreshHandoffPreview();
  assert.equal(dom.handoffBar.hidden, true);

  // The user switches provider while the request is in flight: drop the answer.
  let release;
  app.setFetch(() => new Promise((resolve) => { release = () => resolve(jsonResponse({ handoff: { text: 'x', total: 5, included: 5, dropped: 0, approxTokens: 1 } })); }));
  const pending = app.refreshHandoffPreview();
  app.state.selection = { provider: 'codex', model: 'default' };
  release();
  await pending;
  assert.equal(dom.handoffBar.hidden, true);
});
