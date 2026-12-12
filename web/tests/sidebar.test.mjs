import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

function reset() {
  app.state.threads = [];
  app.state.projects = [];
  app.state.projectsLoaded = false;
  app.state.pendingQuestions.clear();
  app.state.runningThreads.clear();
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
  app.dom.resolvedCount = app.document.createElement('span');
  app.dom.resolvedCount.hidden = true;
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

test('resolved count shows beside Recents and on the Resolved toggle', () => {
  reset();
  app.state.threads = [
    thread({ id: 'a' }),
    thread({ id: 'b', resolved: true, resolvedAt: 2 }),
    thread({ id: 'c', resolved: true, resolvedAt: 3 }),
  ];
  app.renderThreads();
  assert.equal(app.dom.resolvedCount.hidden, false);
  assert.match(app.dom.resolvedCount.textContent, /\b2 resolved\b/);
  const badge = app.dom.threadList.querySelector('.resolved-count-badge');
  assert.ok(badge);
  assert.equal(badge.textContent, '2');
});

test('no resolved tally when nothing is resolved', () => {
  reset();
  app.state.threads = [thread()];
  app.renderThreads();
  assert.equal(app.dom.resolvedCount.hidden, true);
  assert.equal(app.dom.threadList.querySelector('.resolved-toggle'), null);
});

test('child threads hide the resolve action but keep the row menu', () => {
  reset();
  const row = app.threadRow(thread({ parentId: 't0' }));
  assert.equal(row.querySelector('.thread-resolve-btn'), null);
  assert.ok(row.querySelector('.thread-menu-btn'));
});

test('worktree threads group under their source repo', () => {
  reset();
  app.state.projects = [{ path: '/work/repo', name: 'repo', recent: true, isGit: true }];
  const groups = app.threadGroups([
    thread({ id: 'main', cwd: '/work/repo' }),
    thread({ id: 'wt', cwd: '/cache/worktrees/repo-feature-ab12', worktreeRepo: '/work/repo', worktreeBranch: 'feature/x' }),
  ]);
  assert.equal(groups.length, 1);
  assert.equal(groups[0][0], 'repo');
  assert.equal(groups[0][1].map((item) => item.id).join(','), 'main,wt');
});

test('worktree rows show their branch', () => {
  reset();
  const row = app.threadRow(thread({ worktreeBranch: 'feature/x', worktreeRepo: '/work/repo' }));
  const badge = row.querySelector('.thread-worktree');
  assert.ok(badge);
  assert.equal(badge.textContent, 'feature/x');
  assert.match(badge.title, /feature\/x/);
});

test('project group tooltip names the source repo for worktree threads', () => {
  reset();
  app.state.threads = [
    thread({ id: 'wt', cwd: '/cache/worktrees/repo-feature-ab12', worktreeRepo: '/work/repo', updatedAt: 5 }),
  ];
  app.renderThreads();
  const head = app.dom.threadList.querySelector('.thread-group-head');
  assert.equal(head.querySelector('.folder').title, '/work/repo');
});

test('project fallback marks a worktree repo as git', () => {
  reset();
  app.state.threads = [
    thread({ id: 'main', cwd: '/work/repo' }),
    thread({ id: 'wt', cwd: '/cache/worktrees/repo-feature-ab12', worktreeRepo: '/work/repo' }),
  ];
  const projects = app.projectsFromThreads();
  assert.equal(projects.length, 1);
  assert.equal(projects[0].path, '/work/repo');
  assert.equal(projects[0].isGit, true);
});
