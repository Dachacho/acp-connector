import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

function setupThreadApp(threadId = 't1') {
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
  state.currentThreadId = threadId;
  state.currentThread = {
    id: threadId,
    title: 'Thread',
    cwd: '',
    provider: 'opencode',
    model: 'm',
    status: 'idle',
  };
  state.currentChildren = [];
  state.threads = [];
  state.messages = [];
  state.selection = { provider: 'opencode', model: 'm' };
  state.runningThreads.clear();
  state.cancelling.clear();
  state.liveTurns.clear();
  state.lastSeq.clear();
  state.streams.clear();
  state.pendingQuestions.clear();
  state.pendingUserEchoes = [];
  state.queues.clear();
  state.subagentStreams.clear();
  state.detailLoaded = true;
  state.loadingId = null;
  state.turn = null;
  state.drafting = false;
  return app;
}

function jsonResponse(payload, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: () => 'application/json' },
    text: async () => JSON.stringify(payload),
  };
}

test('reconcileLiveTurn patches an existing streaming turn in place and advances lastSeq', async () => {
  const app = setupThreadApp('t1');
  const { dom, state } = app;

  const existing = app.beginTurn({ provider: 'opencode', model: 'm', turnId: 'turn_1' });
  app.appendTurnThought(existing, 'thinking');
  existing.thought.open = true;
  app.flushTurnThought(existing);
  app.appendTurnText(existing, 'partial');
  app.flushTimers();
  const root = existing.root;
  const thoughtEl = existing.thought;
  state.lastSeq.set('t1', 1);

  app.setFetch(async (url) => {
    if (url === '/api/threads/t1') {
      return jsonResponse({
        thread: {
          id: 't1',
          title: 'Thread',
          activeProvider: 'opencode',
          activeModel: 'm',
          status: 'running',
        },
        messages: [],
        activeTurn: {
          turnId: 'turn_1',
          provider: 'opencode',
          model: 'm',
          seq: 7,
          text: 'partial plus more',
          thought: 'thinking more',
          tools: [],
          subagents: [],
          startedAt: Date.now() - 5000,
        },
      });
    }
    throw new Error(`unexpected fetch ${url}`);
  });

  await app.reconcileLiveTurn('t1');

  assert.equal(state.lastSeq.get('t1'), 7);
  assert.equal(state.turn, existing);
  assert.equal(dom.messagesInner.querySelectorAll('.msg-assistant').length, 1);
  assert.equal(existing.root, root);
  assert.equal(existing.root.parentNode, dom.messagesInner);
  assert.equal(existing.thought, thoughtEl);
  assert.equal(existing.thought.open, true);
  app.flushTimers();
  assert.equal(existing.fullText, 'partial plus more');
  assert.match(textOf(existing.textEl), /partial plus more/);
  assert.match(existing.thoughtBody.textContent, /thinking more/);
});

test('reconnectActiveStreams preserves healthy streams and reconnects stale/closed ones', () => {
  const app = setupThreadApp('t1');
  const { state } = app;
  let healthyClosed = 0;
  let staleClosed = 0;
  const healthyEs = { readyState: 1, close() { healthyClosed += 1; } };
  const staleEs = { readyState: 1, close() { staleClosed += 1; } };

  state.streams.set('healthy', {
    id: 'healthy',
    es: healthyEs,
    open: true,
    reconnected: false,
    synced: true,
    closed: false,
    dropped: 0,
    retry: 0,
    attempt: 0,
    lastActivity: Date.now(),
    watchdog: 0,
  });
  state.streams.set('stale', {
    id: 'stale',
    es: staleEs,
    open: true,
    reconnected: false,
    synced: true,
    closed: false,
    dropped: 0,
    retry: 0,
    attempt: 0,
    lastActivity: Date.now() - app.STREAM_STALE_MS - 1000,
    watchdog: 0,
  });
  state.streams.set('closed', {
    id: 'closed',
    es: null,
    open: false,
    reconnected: false,
    synced: false,
    closed: false,
    dropped: 0,
    retry: 0,
    attempt: 0,
    lastActivity: Date.now(),
    watchdog: 0,
  });

  app.reconnectActiveStreams(false);

  assert.equal(state.streams.get('healthy').es, healthyEs);
  assert.equal(healthyClosed, 0);
  assert.equal(staleClosed, 1);
  assert.notEqual(state.streams.get('stale').es, staleEs);
  assert.equal(state.streams.get('stale').reconnected, true);
  assert.ok(state.streams.get('closed').es);

  app.reconnectActiveStreams(true);

  assert.equal(healthyClosed, 1);
  assert.notEqual(state.streams.get('healthy').es, healthyEs);
});

test('seedLiveTurn renders initial text synchronously without waiting for a frame', () => {
  const app = setupThreadApp('t1');
  const { dom, state } = app;
  state.currentThread = { provider: 'opencode', model: 'm' };
  const live = app.newLiveTurn('t1', 'opencode', 'm');
  live.turnId = 'turn_9';
  live.text = 'Hello **world**';

  const turn = app.seedLiveTurn(live, false);

  assert.equal(turn.turnId, 'turn_9');
  assert.ok(turn.textEl);
  assert.ok(turn.textEl.children.length > 0, 'seedLiveTurn left the text bubble blank until a timer');
  assert.match(textOf(turn.textEl), /Hello world/);
  assert.equal(turn.renderTimer, 0);
  assert.equal(dom.messagesInner.children[0], turn.root);
});

test('finishTurn renders the final tail incrementally and preserves completed markdown nodes', () => {
  const app = setupThreadApp('t1');
  const turn = app.beginTurn({ provider: 'opencode', model: 'm', turnId: 'turn_1' });
  app.appendTurnText(turn, 'first paragraph\n\nsecond paragraph');
  app.flushTimers();

  const completed = turn.textEl.children[0];
  assert.ok(completed);
  app.finishTurn(turn);

  assert.equal(turn.textEl.children[0], completed);
  assert.equal(completed.parentNode, turn.textEl);
  assert.match(textOf(turn.textEl), /first paragraph/);
  assert.match(textOf(turn.textEl), /second paragraph/);
});

test('applyUserMessageEvent does not attach or strip edit buttons for wake messages', () => {
  const app = setupThreadApp('t1');
  const { dom } = app;

  app.applyUserMessageEvent('t1', {
    type: 'user_message',
    threadId: 't1',
    toolId: 'msg_prev',
    text: 'normal prompt',
  });
  const previous = dom.messagesInner.children.find((child) => child.dataset?.messageId === 'msg_prev');
  assert.ok(previous);
  assert.ok(previous.querySelector('.msg-edit-btn'));

  app.applyUserMessageEvent('t1', {
    type: 'user_message',
    threadId: 't1',
    toolId: 'msg_wake',
    text: '[subagent results]\n\n1 delegated tasks finished',
  });
  const wake = dom.messagesInner.children.find((child) => child.dataset?.messageId === 'msg_wake');

  assert.ok(wake);
  assert.equal(wake.classList.contains('msg-wake'), true);
  assert.equal(wake.querySelector('.msg-edit-btn'), null);
  assert.ok(previous.querySelector('.msg-edit-btn'), 'wake message stripped the previous edit button');
  assert.equal(dom.messagesInner.querySelectorAll('.msg-edit-btn').length, 1);
});

test('done event for a delegation-only turn does not wipe the DOM via loadThreadDetail', () => {
  const app = setupThreadApp('t1');
  const { dom, state } = app;
  state.runningThreads.add('t1');
  state.currentThread.status = 'running';
  const live = app.newLiveTurn('t1', 'opencode', 'm');
  live.turnId = 'turn_1';
  app.upsertLiveSub(live, {
    taskId: 'task_1',
    childThreadId: 'child_1',
    title: 'Delegated task',
    status: 'running',
  });
  state.liveTurns.set('t1', live);

  const turn = app.beginTurn({ provider: 'opencode', model: 'm', turnId: 'turn_1' });
  const detailUrls = [];
  app.setFetch(async (url) => {
    if (url === '/api/threads/t1') detailUrls.push(url);
    if (url === '/api/threads/t1/checkpoint') return jsonResponse({ checkpoint: null });
    return jsonResponse({});
  });

  app.handleStreamEvent({
    type: 'done',
    threadId: 't1',
    turnId: 'turn_1',
    status: 'done',
  });

  assert.deepEqual(detailUrls, []);
  assert.equal(dom.messagesInner.children.includes(turn.root), true);
  assert.equal(state.turn, null);
});
