import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp, textOf } from './harness.mjs';

const app = loadApp();
const { document } = app;

function reset() {
  app.dom.messagesInner = document.createElement('div');
  app.state.projects = [];
  app.state.threads = [];
  app.state.drafting = false;
  app.state.currentThreadId = null;
  app.state.currentThread = null;
}

test('tildePath shortens home directories to ~', () => {
  assert.equal(app.tildePath('/Users/bob/code/x'), '~/code/x');
  assert.equal(app.tildePath('/home/al/y'), '~/y');
  assert.equal(app.tildePath('/opt/z'), '/opt/z');
});

test('sortProjectsByActivity puts the newest thread first and threadless projects last', () => {
  const projects = [
    { path: '/Users/bob/old', name: 'old' },
    { path: '/Users/bob/fresh', name: 'fresh' },
    { path: '/Users/bob/idle', name: 'idle' },
    { path: '/Users/bob/also-idle', name: 'also-idle' },
  ];
  const threads = [
    { id: 'a', cwd: '/Users/bob/old', updatedAt: 100, createdAt: 10 },
    { id: 'b', cwd: '/Users/bob/fresh', updatedAt: 300, createdAt: 20 },
    { id: 'c', cwd: '/Users/bob/fresh/', updatedAt: 50, createdAt: 400 },
  ];
  const sorted = app.sortProjectsByActivity(projects, threads);
  assert.deepEqual(sorted.map((project) => project.name), ['fresh', 'old', 'idle', 'also-idle']);
  /* Pure helper: the input order is untouched. */
  assert.deepEqual(projects.map((project) => project.name), ['old', 'fresh', 'idle', 'also-idle']);
});

test('renderEmptyState shows the logo mark, heading, and project rows without a git badge', () => {
  reset();
  app.state.projects = [
    { path: '/Users/bob/code/x', name: 'x', isGit: true, recent: true },
  ];
  app.state.threads = [
    { id: 't1', cwd: '/Users/bob/code/x', updatedAt: Date.now(), createdAt: Date.now() },
  ];

  app.renderEmptyState();

  const wrap = app.dom.messagesInner.querySelector('.empty-state');
  assert.ok(wrap);
  assert.equal(wrap.querySelector('.pc-badge'), null);
  assert.equal(textOf(wrap).includes('git'), false);

  const mark = wrap.querySelector('svg.logo-mark');
  assert.ok(mark);
  assert.equal(mark.getAttribute('aria-hidden'), 'true');
  assert.equal(mark.getAttribute('width'), '36');

  assert.equal(wrap.querySelector('h2').textContent, 'What are we building?');
  assert.match(textOf(wrap), /Pick up a recent project or start fresh\./);

  const card = wrap.querySelector('.project-card');
  assert.ok(card);
  assert.match(textOf(card), /x/);
  assert.match(textOf(card), /~\/code\/x/);
  assert.ok(card.querySelector('.pc-time'));
});

test('renderEmptyState without projects invites pointing a thread at any folder', () => {
  reset();
  app.renderEmptyState();
  const wrap = app.dom.messagesInner.querySelector('.empty-state');
  assert.ok(wrap);
  assert.match(textOf(wrap), /Point a new thread at any folder to start\./);
  assert.equal(wrap.querySelector('.project-card'), null);
  assert.ok(wrap.querySelector('.btn-primary'));
  assert.ok(wrap.querySelector('.empty-hints'));
});
