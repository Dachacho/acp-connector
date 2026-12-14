import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

test('normalizeQueueState accepts items/paused, bare arrays, and GET-thread shape', () => {
  const app = loadApp();

  const fromEvent = app.normalizeQueueState({
    items: [
      { id: 'q1', content: 'first follow-up', provider: 'opencode', model: 'm', createdAt: 123 },
      { id: 'q2', content: 'second', createdAt: 0 },
    ],
    paused: true,
  });
  assert.equal(fromEvent.paused, true);
  assert.equal(fromEvent.items.length, 2);
  assert.equal(fromEvent.items[0].id, 'q1');
  assert.equal(fromEvent.items[0].content, 'first follow-up');
  assert.equal(fromEvent.items[0].provider, 'opencode');
  assert.equal(fromEvent.items[0].model, 'm');
  assert.equal(fromEvent.items[0].createdAt, 123000);

  const fromArray = app.normalizeQueueState([{ id: 'q3', content: 'only' }]);
  assert.equal(fromArray.paused, false);
  assert.equal(fromArray.items[0].id, 'q3');

  const fromThread = app.normalizeQueueState({ queue: [{ id: 'q4', content: 'hydrated' }], queuePaused: true });
  assert.equal(fromThread.paused, true);
  assert.equal(fromThread.items[0].content, 'hydrated');

  const empty = app.normalizeQueueState(null);
  assert.equal(empty.items.length, 0);
  assert.equal(empty.paused, false);
});

test('normalizeQueuedItems drops entries without an id or content', () => {
  const app = loadApp();
  const items = app.normalizeQueuedItems([
    { id: 'q1', content: 'keep' },
    { id: '', content: 'drop-no-id' },
    { id: 'q2', content: '   ' },
    null,
    'not-an-object',
  ]);
  assert.equal(items.length, 1);
  assert.equal(items[0].id, 'q1');
});

test('normalizeThreadDetail carries queue and queuePaused through hydration', () => {
  const app = loadApp();
  const detail = app.normalizeThreadDetail({
    thread: { id: 't1', title: 'Queued thread', activeProvider: 'opencode', activeModel: 'm' },
    messages: [],
    queue: [{ id: 'q1', content: 'parked prompt' }],
    queuePaused: true,
  }, 't1');

  assert.equal(detail.queue.length, 1);
  assert.equal(detail.queue[0].content, 'parked prompt');
  assert.equal(detail.queuePaused, true);
});

test('pruneThreadState drops cached queues and pending user echoes', () => {
  const app = loadApp();
  const state = app.state;
  const id = 'queue-thread';
  const other = { threadId: 'other', text: 'x', node: {} };
  const mine = { threadId: id, text: 'y', node: {} };
  state.queues.set(id, { items: [{ id: 'q1', content: 'a' }], paused: true });
  state.pendingUserEchoes.push(other, mine);

  app.pruneThreadState(id);

  assert.equal(state.queues.has(id), false);
  assert.equal(state.pendingUserEchoes.length, 1);
  assert.equal(state.pendingUserEchoes[0].threadId, 'other');
  assert.equal(state.pendingUserEchoes[0].text, 'x');
});

test('multiple prompts collapse and expand without losing queue actions', () => {
  const app = loadApp();
  const bar = app.dom.queueBar = app.document.createElement('div');
  app.state.currentThreadId = 'a';
  app.state.queues.set('a', { items: [{ id: '1', content: 'first' }, { id: '2', content: 'second' }] });
  app.renderQueueBar();
  const title = bar.querySelector('.queue-title');
  assert.equal(title.getAttribute('aria-expanded'), 'true');
  title.dispatch('click');
  app.renderQueueBar();
  assert.equal(bar.querySelector('.queue-list').hidden, true);
  bar.querySelector('.queue-title').dispatch('click');
  assert.equal(bar.querySelector('.queue-list').hidden, false);
  assert.equal(bar.querySelector('.queue-btn-send').textContent, 'Steer');
});

test('moving a queue number by pointer or keyboard submits the previous and new order', async () => {
  const app = loadApp();
  const bar = app.dom.queueBar = app.document.createElement('div');
  app.state.currentThreadId = 'a';
  app.dom.cancelBtn = app.document.createElement('button');
  app.dom.sendBtn = app.document.createElement('button');
  app.dom.prompt = app.document.createElement('textarea');
  app.dom.prompt.value = '';
  const items = ['1', '2', '3'].map(id => ({ id, content: id }));
  app.state.queues.set('a', { items, paused: true });
  const requests = [];
  app.setFetch(async (url, init) => {
    const body = JSON.parse(init.body);
    requests.push([url, init.method, body]);
    return { ok: true, status: 200, headers: { get: () => 'application/json' },
      text: async () => JSON.stringify({ items: body.ids.map(id => items.find(item => item.id === id)), paused: true }) };
  });
  app.renderQueueBar();
  const list = bar.querySelector('.queue-list');
  list.getBoundingClientRect = () => ({ top: 0, bottom: 120 });
  Array.from(list.children).forEach((row, i) => {
    row.getBoundingClientRect = () => ({ top: i * 40, height: 40 });
  });
  const handle = bar.querySelector('.queue-handle');
  handle.setPointerCapture = () => {};
  handle.dispatch('pointerdown', { button: 0, pointerId: 1 });
  handle.dispatch('pointermove', { clientY: 105, pointerId: 1 });
  handle.dispatch('pointerup', { pointerId: 1 });
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(requests[0], ['/api/threads/a/queue/reorder', 'POST', { before: ['1','2','3'], ids: ['2','3','1'] }]);
  assert.equal(app.state.queues.get('a').paused, true);
  bar.querySelector('.queue-handle').dispatch('keydown', { key: 'ArrowDown', preventDefault() {}, stopPropagation() {} });
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(requests[1][2], { before: ['2','3','1'], ids: ['3','2','1'] });
});

test('keyboard reorder preserves focus while drag does not and rapid presses do not double-submit', async () => {
  const app = loadApp();
  const bar = app.dom.queueBar = app.document.createElement('div');
  app.state.currentThreadId = 'a';
  app.dom.cancelBtn = app.document.createElement('button');
  app.dom.sendBtn = app.document.createElement('button');
  app.dom.prompt = app.document.createElement('textarea');
  app.dom.prompt.value = '';
  const items = ['1', '2', '3'].map(id => ({ id, content: id }));
  app.state.queues.set('a', { items, paused: true });
  const requests = [];
  let hold = false;
  let releaseHold = () => {};
  app.setFetch(async (url, init) => {
    const body = JSON.parse(init.body);
    requests.push([url, init.method, body]);
    if (hold) await new Promise(resolve => { releaseHold = resolve; });
    return { ok: true, status: 200, headers: { get: () => 'application/json' },
      text: async () => JSON.stringify({ items: body.ids.map(id => items.find(item => item.id === id)), paused: true }) };
  });
  app.renderQueueBar();
  const firstList = bar.querySelector('.queue-list');
  firstList.getBoundingClientRect = () => ({ top: 0, bottom: 120 });
  Array.from(firstList.children).forEach((row, i) => {
    row.getBoundingClientRect = () => ({ top: i * 40, height: 40 });
  });
  const focused = [];
  const handleProto = Object.getPrototypeOf(bar.querySelector('.queue-handle'));
  handleProto.focus = function () { focused.push(this.textContent); };

  const dragHandle = bar.querySelector('.queue-handle');
  dragHandle.setPointerCapture = () => {};
  dragHandle.dispatch('pointerdown', { button: 0, pointerId: 1 });
  dragHandle.dispatch('pointermove', { clientY: 105, pointerId: 1 });
  dragHandle.dispatch('pointerup', { pointerId: 1 });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 1);
  assert.deepEqual(requests[0][2], { before: ['1','2','3'], ids: ['2','3','1'] });
  assert.deepEqual(focused, []);

  bar.querySelectorAll('.queue-handle')[1].dispatch('keydown', { key: 'ArrowUp', preventDefault() {}, stopPropagation() {} });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 2);
  assert.deepEqual(requests[1][2], { before: ['2','3','1'], ids: ['3','2','1'] });
  assert.deepEqual(focused, ['1']);

  hold = true;
  const rapid = bar.querySelector('.queue-handle');
  rapid.dispatch('keydown', { key: 'ArrowDown', preventDefault() {}, stopPropagation() {} });
  rapid.dispatch('keydown', { key: 'ArrowDown', preventDefault() {}, stopPropagation() {} });
  assert.equal(requests.length, 3);
  releaseHold();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 3);
  assert.deepEqual(requests[2][2], { before: ['3','2','1'], ids: ['2','3','1'] });
});

test('applyUserMessageEvent inserts before an active streaming turn instead of below it', () => {
  const app = loadApp();
  const inner = app.dom.messagesInner = app.document.createElement('div');
  app.dom.messages = app.document.createElement('div');
  app.state.currentThreadId = 't1';
  app.state.pendingUserEchoes = [];

  const turn = app.beginTurn({ provider: 'acp', model: 'gemini' });
  app.applyUserMessageEvent('t1', {
    type: 'user_message',
    threadId: 't1',
    turnId: 'turn_1',
    toolId: 'msg_1',
    text: 'hello from user',
  });

  assert.equal(inner.children.length, 2);
  assert.ok(inner.children[0].classList.contains('msg-user'));
  assert.equal(inner.children[0].dataset.messageId, 'msg_1');
  assert.equal(inner.children[1], turn.root);
});

test('applyUserMessageEvent adopts an un-IDd optimistic bubble before an active turn without duplicating', () => {
  const app = loadApp();
  const inner = app.dom.messagesInner = app.document.createElement('div');
  app.dom.messages = app.document.createElement('div');
  app.state.currentThreadId = 't1';
  app.state.pendingUserEchoes = [];

  const opt = app.appendUserMessage('hello **world**', true, []);
  const turn = app.beginTurn({ provider: 'acp', model: 'gemini' });
  /* Simulate a mid-flight clearPendingUserEchoes before user_message arrives. */
  app.clearPendingUserEchoes('t1');

  app.applyUserMessageEvent('t1', {
    type: 'user_message',
    threadId: 't1',
    turnId: 'turn_1',
    toolId: 'msg_2',
    text: 'hello **world**',
  });

  assert.equal(inner.children.length, 2);
  assert.equal(inner.children[0], opt);
  assert.equal(opt.dataset.messageId, 'msg_2');
  assert.equal(inner.children[1], turn.root);
});

test('adoptServerAttachments keeps the pending echo so user_message does not duplicate below the turn', () => {
  const app = loadApp();
  const inner = app.dom.messagesInner = app.document.createElement('div');
  app.dom.messages = app.document.createElement('div');
  app.state.currentThreadId = 't1';
  app.state.pendingUserEchoes = [];

  const opt = app.appendUserMessage('check this screenshot', true, [
    { id: 'tmp1', name: 'shot.png', mimeType: 'image/png', url: 'blob:local-1' },
  ]);
  const turn = app.beginTurn({ provider: 'acp', model: 'gemini' });

  const adopted = app.adoptServerAttachments('t1', 'msg_att', [
    { id: 'att_1', name: 'shot.png', mimeType: 'image/png', url: '/api/threads/t1/attachments/att_1' },
  ]);
  assert.equal(adopted, true);

  app.applyUserMessageEvent('t1', {
    type: 'user_message',
    threadId: 't1',
    turnId: 'turn_1',
    toolId: 'msg_att',
    text: 'check this screenshot',
    attachments: [{ id: 'att_1', name: 'shot.png', mimeType: 'image/png', url: '/api/threads/t1/attachments/att_1' }],
  });

  assert.equal(inner.children.length, 2);
  assert.equal(inner.children[0], opt);
  assert.equal(opt.dataset.messageId, 'msg_att');
  assert.equal(inner.children[1], turn.root);
});

test('snapshot_required resets a stale pre-restart lastSeq so subsequent events are not dropped', () => {
  const app = loadApp();
  const inner = app.dom.messagesInner = app.document.createElement('div');
  app.dom.messages = app.document.createElement('div');
  app.dom.threadTitle = app.document.createElement('h1');
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
  app.dom.cancelBtn = app.document.createElement('button');
  app.dom.sendBtn = app.document.createElement('button');
  app.dom.prompt = app.document.createElement('textarea');
  app.dom.prompt.value = '';
  app.state.currentThreadId = 't1';
  app.state.lastSeq.set('t1', 450);

  /* Server restarted and hub seq reset to 0, emitting snapshot_required. */
  app.routeStreamEvent('t1', { type: 'snapshot_required', threadId: 't1', seq: 0 });
  assert.equal(app.state.lastSeq.has('t1'), false);

  /* Next live event starts at seq 1 and must not be dropped as <= 450. */
  app.routeStreamEvent('t1', {
    type: 'user_message',
    threadId: 't1',
    turnId: 'turn_new',
    toolId: 'msg_new',
    seq: 1,
    text: 'after restart',
  });
  assert.equal(app.state.lastSeq.get('t1'), 1);
  assert.equal(inner.children.length, 1);
  assert.equal(inner.children[0].dataset.messageId, 'msg_new');

  /* Also handle snapshot_required carrying a lower positive seq (e.g. 5 < 450). */
  app.state.lastSeq.set('t1', 450);
  app.routeStreamEvent('t1', { type: 'snapshot_required', threadId: 't1', seq: 5 });
  assert.equal(app.state.lastSeq.get('t1'), 5);
});
