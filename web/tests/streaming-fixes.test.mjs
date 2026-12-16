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

const clickNode = (node) => node.dispatch('click', { preventDefault() {}, stopPropagation() {} });

test('terminal subagent refresh keeps existing transcript visible and avoids duplicate fetches', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  const longReply = `# Result\n\n${'A'.repeat(400)}`;
  let resolveRefresh;
  let fetches = 0;
  app.setFetch(() => {
    fetches += 1;
    if (fetches === 1) {
      return Promise.resolve(new Response(JSON.stringify({
        thread: { id: 'child', provider: 'opencode' },
        messages: [{ role: 'assistant', content: 'Initial transcript', seq: 1 }],
      })));
    }
    return new Promise((resolve) => { resolveRefresh = resolve; });
  });
  const card = app.createSubagentCard({
    taskId: 'task-flash',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
    summary: 'Initial summary',
  });
  clickNode(card.head);
  await new Promise(setImmediate);
  const pane = app.dom.app.querySelector('.agent-pane');
  assert.match(textOf(pane), /Initial transcript/);
  assert.equal(card.summary.hidden, true);
  const transcript = card.detail.firstChild;

  app.applySubagentCardState(card, { status: 'done', summary: longReply.slice(-280) });
  await new Promise(setImmediate);
  assert.equal(card.detail.firstChild, transcript);
  assert.match(textOf(pane), /Initial transcript/);
  assert.doesNotMatch(textOf(pane), /Loading delegated thread/);
  assert.equal(card.summary.hidden, true);

  app.applySubagentCardState(card, { status: 'done', summary: longReply.slice(-280) });
  await new Promise(setImmediate);
  assert.equal(fetches, 2, 'duplicate terminal update restarted the in-flight transcript fetch');

  resolveRefresh(new Response(JSON.stringify({
    thread: { id: 'child', provider: 'opencode' },
    messages: [
      { role: 'assistant', content: 'Initial transcript', seq: 1 },
      { role: 'assistant', content: 'Final transcript', seq: 2 },
    ],
  })));
  await new Promise(setImmediate);
  assert.match(textOf(pane), /Final transcript/);
  assert.equal(card.summary.hidden, true);
});

test('terminal subagent refresh keeps the summary hidden while live content is still mounted', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  const summary = `# Summary\n\n${'B'.repeat(400)}`;
  app.setFetch(() => new Promise(() => {}));
  const card = app.createSubagentCard({
    taskId: 'task-live-flash',
    childThreadId: 'child',
    title: 'Worker',
    status: 'running',
    summary,
  });
  app.state.liveTurns.set('child', { text: 'Streaming output', thought: '', tools: [], subs: [] });
  clickNode(card.head);
  app.refreshOpenSubagentLive('child');
  app.flushTimers();
  const pane = app.dom.app.querySelector('.agent-pane');
  assert.match(textOf(pane), /Streaming output/);
  assert.equal(card.summary.hidden, true);

  app.state.liveTurns.delete('child');
  app.applySubagentCardState(card, { status: 'done', summary });
  assert.equal(card.summary.hidden, true);
  assert.ok(card.liveWrap.childNodes.length > 0);
});

test('renderLiveInline appends thought deltas and defers collapsed thought writes until toggled open', () => {
  const app = loadApp();
  const container = app.el('div');
  const live = { text: '', thought: 'Think', tools: [], subs: [] };
  app.renderLiveInline(container, live);
  const thought = container.querySelector('.thought');
  const body = container.querySelector('.thought-body');
  assert.ok(thought && body);
  assert.equal(textOf(body), '');

  live.thought = 'Think more';
  app.renderLiveInline(container, live);
  assert.equal(textOf(body), '');

  thought.open = true;
  thought.dispatch('toggle');
  assert.equal(textOf(body), 'Think more');
  const first = body.childNodes[0];
  assert.equal(body.childNodes.length, 1);

  live.thought = 'Think more deeply';
  app.renderLiveInline(container, live);
  assert.equal(body.childNodes[0], first);
  assert.equal(body.childNodes.length, 2);
  assert.equal(body.childNodes[1].textContent, ' deeply');
  assert.match(textOf(body), /Think more deeply/);

  live.thought = 'Reset';
  app.renderLiveInline(container, live);
  assert.equal(body.textContent, 'Reset');
  assert.equal(body.childNodes.length, 0);
});

test('ensureSubagentDetail preserves a scrolled-up pane and follows when near the bottom', async () => {
  const app = loadApp();
  app.dom.app = app.el('div');
  app.state.currentThreadId = 'parent';
  let first = true;
  let resolveFetch;
  app.setFetch(() => {
    if (first) {
      first = false;
      return Promise.resolve(new Response(JSON.stringify({
        thread: { id: 'child', provider: 'opencode' },
        messages: [{ role: 'assistant', content: 'First pass', seq: 1 }],
      })));
    }
    return new Promise((resolve) => { resolveFetch = resolve; });
  });
  const card = app.createSubagentCard({
    taskId: 'task-scroll',
    childThreadId: 'child',
    title: 'Worker',
    status: 'done',
  });
  clickNode(card.head);
  await new Promise(setImmediate);
  assert.match(textOf(card.detail), /First pass/);

  card.body.scrollHeight = 1000;
  card.body.clientHeight = 300;
  card.body.scrollTop = 100;
  app.applySubagentCardState(card, { status: 'done' });
  await new Promise(setImmediate);
  resolveFetch(new Response(JSON.stringify({
    thread: { id: 'child', provider: 'opencode' },
    messages: [{ role: 'assistant', content: 'Second pass', seq: 2 }],
  })));
  await new Promise(setImmediate);
  assert.equal(card.body.scrollTop, 100);
  assert.match(textOf(card.detail), /Second pass/);

  card.body.scrollHeight = 1000;
  card.body.clientHeight = 300;
  card.body.scrollTop = 700;
  app.applySubagentCardState(card, { status: 'done' });
  await new Promise(setImmediate);
  resolveFetch(new Response(JSON.stringify({
    thread: { id: 'child', provider: 'opencode' },
    messages: [{ role: 'assistant', content: 'Third pass', seq: 3 }],
  })));
  await new Promise(setImmediate);
  assert.equal(card.body.scrollTop, 1000);
  assert.match(textOf(card.detail), /Third pass/);
});
