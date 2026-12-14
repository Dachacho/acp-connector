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
