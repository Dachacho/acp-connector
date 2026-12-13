import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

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

function reset(query = '') {
  app.state.threads = [];
  app.state.projects = [];
  app.state.projectsLoaded = false;
  app.state.showResolved = false;
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
  app.dom.resolvedFoot = app.document.createElement('div');
  app.dom.resolvedPop = app.document.createElement('div');
  app.dom.resolvedList = app.document.createElement('ul');
  app.dom.threadSearch = app.document.createElement('input');
  app.setThreadQuery(query);
}

test('an empty query returns the same list untouched', () => {
  assert.equal(app.filterThreads(null, ''), null);
  const list = [thread()];
  assert.equal(app.filterThreads(list, '   '), list);
});

test('matching is trimmed, case-insensitive and covers title, path and branch', () => {
  const list = [
    thread({ id: 'a', title: 'Improve perf' }),
    thread({ id: 'b', cwd: '/Users/me/Desktop/acp-connector' }),
    thread({ id: 'c', worktreeBranch: 'feature/sidebar-refresh' }),
    thread({ id: 'd', title: 'unrelated' }),
  ];
  const ids = (rows) => rows.map((row) => row.id).join(',');

  assert.equal(ids(app.filterThreads(list, '  PERF ')), 'a');
  assert.equal(ids(app.filterThreads(list, 'acp-connector')), 'b');
  assert.equal(ids(app.filterThreads(list, 'sidebar')), 'c');
  assert.deepEqual([...app.filterThreads(list, 'nothing-here')], []);
});

test('a zero-match query shows the one-line note in the flat Recents list', () => {
  reset();
  app.state.threads = [
    thread({ id: 'a', title: 'First' }),
    thread({ id: 'b', title: 'Second' }),
  ];

  app.setThreadQuery('second');
  assert.equal(app.dom.threadList.querySelectorAll('.thread-row').length, 1);
  assert.equal(app.dom.threadEmpty.hidden, true);

  app.setThreadQuery('zzz');
  assert.equal(app.dom.threadList.querySelectorAll('.thread-row').length, 0);
  assert.equal(app.dom.threadEmpty.hidden, false);
  assert.match(app.dom.threadEmpty.textContent, /No threads match "zzz"/);

  app.setThreadQuery('');
  assert.equal(app.dom.threadList.querySelectorAll('.thread-row').length, 2);
  assert.equal(app.dom.threadEmpty.hidden, true);
});
