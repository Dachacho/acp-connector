import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

function setupEditThread() {
  const app = loadApp();
  const { dom, document, state } = app;
  for (const key of Object.keys(dom)) delete dom[key];
  const tags = {
    app: 'div',
    messages: 'div',
    messagesInner: 'div',
    prompt: 'textarea',
    sendBtn: 'button',
    cancelBtn: 'button',
    threadList: 'div',
    threadEmpty: 'div',
    threadTitle: 'div',
    subagentBar: 'div',
    toasts: 'div',
  };
  for (const [key, tag] of Object.entries(tags)) dom[key] = document.createElement(tag);
  dom.messages.scrollHeight = 500;
  dom.messages.scrollTop = 0;
  dom.messages.clientHeight = 500;
  dom.prompt.value = '';
  state.currentThreadId = 'thr_edit';
  state.currentThread = {
    id: 'thr_edit',
    title: 'Edit thread',
    cwd: '',
    provider: 'opencode',
    model: 'opencode-go/deepseek-v4.1-flash',
    status: 'idle',
  };
  state.currentChildren = [];
  state.threads = [];
  state.messages = [];
  state.selection = { provider: 'opencode', model: 'opencode-go/deepseek-v4.1-flash' };
  state.runningThreads.clear();
  state.liveTurns.clear();
  state.lastSeq.clear();
  state.resyncAt.clear();
  state.offsetGaps.clear();
  state.pendingAttachments = [];
  state.pendingUserEchoes = [];
  state.queues.clear();
  state.drafting = false;
  state.creating = false;
  state.turn = null;
  state.loadingId = null;
  state.detailLoaded = true;
  app.refreshAttention();
  return app;
}

test('user bubbles show an Edit button only for persisted, idle messages', () => {
  const app = setupEditThread();
  const { dom } = app;
  const message = app.normalizeMessage({ id: 'msg_1', role: 'user', content: 'hello *world*' });
  const article = app.renderMessage(message);
  dom.messagesInner.appendChild(article);
  const edit = article.querySelector('.msg-edit-btn');
  assert.ok(edit, 'edit button missing');
  assert.equal(edit.textContent, 'Edit');
  assert.equal(edit.hidden, false);
  assert.equal(edit.disabled, false);

  // Optimistic / unpersisted messages (no id) offer no edit affordance.
  const optimistic = app.renderMessage({ role: 'user', content: 'pending' });
  assert.equal(optimistic.querySelector('.msg-edit-btn'), null);

  // While the thread runs, existing buttons hide and block editing.
  app.state.runningThreads.add('thr_edit');
  app.syncMessageEditState();
  assert.equal(edit.hidden, true);
  assert.equal(edit.disabled, true);
  const runningArticle = app.renderMessage({ ...message, id: 'msg_2' });
  const runningEdit = runningArticle.querySelector('.msg-edit-btn');
  assert.equal(runningEdit.hidden, true);
  assert.equal(runningEdit.disabled, true);

  app.state.runningThreads.delete('thr_edit');
  app.syncMessageEditState();
  assert.equal(edit.hidden, false);
  assert.equal(edit.disabled, false);
});

test('Edit opens an inline editor; Escape cancels and Cmd/Ctrl+Enter submits and reloads', async () => {
  const app = setupEditThread();
  const { dom, state } = app;
  const message = app.normalizeMessage({ id: 'msg_1', role: 'user', content: 'original *prompt*' });
  const article = app.renderMessage(message);
  dom.messagesInner.appendChild(article);
  const edit = article.querySelector('.msg-edit-btn');

  edit.dispatch('click', { preventDefault() {}, stopPropagation() {} });
  assert.equal(article.classList.contains('is-editing'), true);
  assert.equal(article.querySelector('.user-body').hidden, true);
  let input = article.querySelector('.msg-edit-input');
  assert.equal(input.value, 'original *prompt*');
  assert.ok(article.querySelector('.msg-edit-resend'));
  assert.ok(article.querySelector('.msg-edit-cancel'));

  input.dispatch('keydown', { key: 'Escape', preventDefault() {}, stopPropagation() {} });
  assert.equal(article.querySelector('.msg-edit-form'), null);
  assert.equal(article.querySelector('.user-body').hidden, false);
  assert.equal(article.classList.contains('is-editing'), false);

  edit.dispatch('click', { preventDefault() {}, stopPropagation() {} });
  input = article.querySelector('.msg-edit-input');
  input.value = '  edited prompt  ';

  const requests = [];
  app.setFetch(async (url, init = {}) => {
    requests.push([url, init.method || 'GET', init.body ? JSON.parse(init.body) : null]);
    if (url.endsWith('/messages/msg_1/edit')) {
      return {
        ok: true,
        status: 202,
        headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({
          message: { id: 'msg_2', role: 'user', content: 'edited prompt', seq: 2 },
          status: 'running',
        }),
      };
    }
    if (url === '/api/threads/thr_edit') {
      return {
        ok: true,
        status: 200,
        headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({
          thread: {
            id: 'thr_edit',
            title: 'Edit thread',
            activeProvider: 'opencode',
            activeModel: 'opencode-go/deepseek-v4.1-flash',
            status: 'running',
          },
          messages: [
            { id: 'msg_keep', seq: 1, role: 'user', content: 'earlier prompt' },
            { id: 'msg_old', seq: 2, role: 'assistant', content: 'stale answer' },
            { id: 'msg_2', seq: 3, role: 'user', content: 'edited prompt' },
          ],
          activeTurn: {
            turnId: 'turn_edit',
            provider: 'opencode',
            model: 'opencode-go/deepseek-v4.1-flash',
            seq: 1,
            text: '',
            tools: [],
            subagents: [],
            startedAt: 1700000000000,
          },
        }),
      };
    }
    if (url.startsWith('/api/commands')) {
      return {
        ok: true,
        status: 200,
        headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({ commands: [] }),
      };
    }
    throw new Error(`unexpected fetch ${url}`);
  });

  input.dispatch('keydown', { key: 'Enter', metaKey: true, preventDefault() {}, stopPropagation() {} });
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));

  assert.deepEqual(requests[0], [
    '/api/threads/thr_edit/messages/msg_1/edit',
    'POST',
    {
      content: 'edited prompt',
      revert: false,
      provider: 'opencode',
      model: 'opencode-go/deepseek-v4.1-flash',
    },
  ]);
  assert.ok(requests.some(([url]) => url === '/api/threads/thr_edit'), 'thread detail was not reloaded');
  assert.deepEqual(Array.from(state.messages, (m) => m.content), ['earlier prompt', 'stale answer', 'edited prompt']);
  assert.equal(dom.messagesInner.querySelectorAll('.msg-user').length, 2);
  assert.equal(dom.messagesInner.querySelector('.msg-edit-form'), null);
  assert.equal(state.runningThreads.has('thr_edit'), true);
  assert.ok(state.turn, 'running turn was not seeded from the reloaded snapshot');
});

test('non-forced resync reconciles the live turn without reloading the timeline', async () => {
  const app = setupEditThread();
  const { dom, state } = app;
  const localMessage = app.normalizeMessage({ id: 'msg_local', role: 'user', content: 'local prompt' });
  const localArticle = app.renderMessage(localMessage);
  dom.messagesInner.appendChild(localArticle);
  state.messages = [localMessage];

  let detailFetches = 0;
  app.setFetch(async (url) => {
    if (url === '/api/threads/thr_edit') {
      detailFetches += 1;
      return {
        ok: true,
        status: 200,
        headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({
          thread: {
            id: 'thr_edit', title: 'Edit thread', activeProvider: 'opencode',
            activeModel: 'opencode-go/deepseek-v4.1-flash', status: 'running',
          },
          messages: [
            { id: 'msg_server', seq: 1, role: 'user', content: 'replaced prompt' },
          ],
          activeTurn: {
            turnId: 'turn_edit', provider: 'opencode',
            model: 'opencode-go/deepseek-v4.1-flash', seq: 1,
            text: 'partial', tools: [], subagents: [], startedAt: 1700000000000,
          },
        }),
      };
    }
    if (url.startsWith('/api/commands')) {
      return {
        ok: true, status: 200, headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({ commands: [] }),
      };
    }
    throw new Error(`unexpected fetch ${url}`);
  });

  app.resyncThread('thr_edit');
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));

  assert.equal(detailFetches, 1);
  assert.deepEqual(Array.from(state.messages, (m) => m.content), ['local prompt']);
  assert.equal(dom.messagesInner.querySelectorAll('.msg-user').length, 1);
  assert.equal(dom.messagesInner.querySelectorAll('.msg-user')[0], localArticle);
  assert.equal(state.turn?.fullText, 'partial');
  assert.equal(state.runningThreads.has('thr_edit'), true);
});

test('live user_message echoes attach an Edit button that unlocks when the turn finishes', () => {
  const app = setupEditThread();
  const { dom, state } = app;
  state.runningThreads.add('thr_edit');
  state.currentThread.status = 'running';
  const attachments = [{ url: '/api/attachments/shot.png', name: 'shot.png' }];
  const article = app.appendUserMessage('live prompt', true, attachments);
  assert.equal(article.querySelector('.msg-edit-btn'), null);

  app.applyUserMessageEvent('thr_edit', {
    text: 'live prompt',
    toolId: 'msg_live',
    attachments,
  });
  assert.equal(article.dataset.messageId, 'msg_live');
  const edit = article.querySelector('.msg-edit-btn');
  assert.ok(edit, 'live echo did not attach an Edit button');
  assert.equal(edit.hidden, true);
  assert.equal(edit.disabled, true);

  app.attachEditButton(article, { id: 'msg_live', content: 'live prompt', attachments });
  assert.equal(article.querySelectorAll('.msg-edit-btn').length, 1);

  app.applyUserMessageEvent('thr_edit', {
    text: 'fresh prompt',
    toolId: 'msg_fresh',
    attachments: [],
  });
  const fresh = dom.messagesInner.children.find((child) => child.dataset?.messageId === 'msg_fresh');
  assert.ok(fresh, 'fresh user message was not appended');
  assert.ok(fresh.querySelector('.msg-edit-btn'), 'fresh user message missing Edit button');

  state.runningThreads.delete('thr_edit');
  state.currentThread.status = 'idle';
  app.syncMessageEditState();
  assert.equal(article.querySelector('.msg-edit-btn'), null);
  const latest = fresh.querySelector('.msg-edit-btn');
  assert.equal(latest.hidden, false);
  assert.equal(latest.disabled, false);
  latest.dispatch('click', {});
  assert.equal(fresh.querySelector('.msg-edit-input').value, 'fresh prompt');
  assert.equal(article.querySelectorAll('.msg-attachments').length, 1);
});

test('snapshot_required from an edit reloads other tabs without the edit click', async () => {
  const app = setupEditThread();
  const { dom, state } = app;
  dom.messagesInner.appendChild(app.renderMessage(app.normalizeMessage({
    id: 'msg_old', role: 'user', content: 'stale prompt',
  })));
  let detailFetches = 0;
  app.setFetch(async (url) => {
    if (url === '/api/threads/thr_edit') {
      detailFetches += 1;
      return {
        ok: true,
        status: 200,
        headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({
          thread: {
            id: 'thr_edit', title: 'Edit thread', activeProvider: 'opencode',
            activeModel: 'opencode-go/deepseek-v4.1-flash', status: 'running',
          },
          messages: [
            { id: 'msg_keep', seq: 1, role: 'user', content: 'earlier prompt' },
            { id: 'msg_new', seq: 2, role: 'user', content: 'edited prompt' },
          ],
          activeTurn: {
            turnId: 'turn_edit', provider: 'opencode',
            model: 'opencode-go/deepseek-v4.1-flash', seq: 1,
            text: 'partial', tools: [], subagents: [], startedAt: 1700000000000,
          },
        }),
      };
    }
    if (url.startsWith('/api/commands')) {
      return {
        ok: true, status: 200, headers: { get: () => 'application/json' },
        text: async () => JSON.stringify({ commands: [] }),
      };
    }
    throw new Error(`unexpected fetch ${url}`);
  });

  app.routeStreamEvent('thr_edit', {
    type: 'snapshot_required',
    threadId: 'thr_edit',
    summary: 'edit',
    seq: 7,
  });
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(detailFetches, 1);
  assert.deepEqual(Array.from(state.messages, (m) => m.content), ['earlier prompt', 'edited prompt']);
  assert.equal(state.turn.fullText, 'partial');
});

test('only the latest prompt offers a matching checkpoint and failed edits can retry without reverting', async () => {
  const app = setupEditThread();
  const { dom, state } = app;
  const messages = [
    { role: 'user', id: 'first', seq: 1, content: 'first' },
    { role: 'user', id: 'last', seq: 2, content: 'last' },
    { role: 'assistant', id: 'reply', seq: 3, content: 'reply' },
  ];
  const checkpoint = { id: 'version', count: 2, seq: 2, paths: ['a', 'b'] };
  for (const override of [null, { count: 0 }, { undo: true }, { notice: 'expired' }, { seq: 1 }, {}]) {
    app.renderMessages(messages);
    app.renderCheckpoint(state.currentThreadId, override && { ...checkpoint, ...override });
    assert.equal(dom.messagesInner.querySelectorAll('.msg-edit-btn').length, 1);
    dom.messagesInner.querySelector('.msg-edit-btn').dispatch('click', {});
    assert.equal(dom.messagesInner.querySelector('.msg-edit-input').value, 'last');
    assert.equal(Boolean(dom.messagesInner.querySelector('.msg-edit-checkbox')), !!override && !Object.keys(override).length);
  }
  const box = dom.messagesInner.querySelector('.msg-edit-checkbox');
  assert.equal(box.checked, true);
  const input = dom.messagesInner.querySelector('.msg-edit-input');
  input.value = 'keep my draft';
  const resend = dom.messagesInner.querySelector('.msg-edit-resend');
  const bodies = [];
  app.setFetch(async (_, init) => {
    bodies.push(JSON.parse(init.body));
    throw new Error('Workspace changed');
  });
  for (const revert of [true, false]) {
    box.checked = revert;
    resend.dispatch('click', {});
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(bodies.at(-1).revert, revert);
    assert.equal(bodies.at(-1).checkpoint_id, revert ? 'version' : undefined);
    assert.equal(dom.messagesInner.querySelector('.msg-edit-input').value, 'keep my draft');
    assert.equal(box.disabled, false);
    assert.equal(resend.disabled, false);
  }
});
