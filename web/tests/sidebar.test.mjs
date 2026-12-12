import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

function reset() {
  app.state.threads = [];
  app.state.pendingQuestions.clear();
  app.state.runningThreads.clear();
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
}

function thread(overrides = {}) {
  return {
    id: 't1',
    title: 'Thread',
    cwd: '/tmp',
    status: 'idle',
    resolved: false,
    updatedAt: 1,
    ...overrides,
  };
}

test('thread rows carry a resolve action beside the thread', () => {
  reset();
  const row = app.threadRow(thread());
  const resolve = row.querySelector('.thread-resolve-btn');
  assert.ok(resolve);
  assert.equal(resolve.dataset.resolveId, 't1');
  assert.match(resolve.title, /resolved/);
});

test('resolved threads offer reopen instead of resolve', () => {
  reset();
  const row = app.threadRow(thread({ resolved: true }));
  const resolve = row.querySelector('.thread-resolve-btn');
  assert.ok(resolve.classList.contains('is-resolved'));
  assert.match(resolve.title, /Reopen/);
});

test('child threads hide the resolve action but keep the row menu', () => {
  reset();
  const row = app.threadRow(thread({ parentId: 't0' }));
  assert.equal(row.querySelector('.thread-resolve-btn'), null);
  assert.ok(row.querySelector('.thread-menu-btn'));
});
