import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

import { loadApp } from './harness.mjs';

const app = loadApp();

function reset() {
  app.state.threads = [];
  app.state.projects = [];
  app.state.projectsLoaded = false;
  app.state.showResolved = false;
  app.state.pendingQuestions.clear();
  app.state.runningThreads.clear();
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.state.drafting = false;
  app.dom.threadList = app.document.createElement('ul');
  app.dom.threadEmpty = app.document.createElement('p');
  app.dom.resolvedFoot = app.document.createElement('div');
  app.dom.resolvedFoot.hidden = true;
  app.dom.resolvedPop = app.document.createElement('div');
  app.dom.resolvedPop.hidden = true;
  app.dom.resolvedList = app.document.createElement('ul');
  app.dom.toasts = app.document.createElement('div');
  app.dom.threadTitle = app.document.createElement('h1');
}

function jsonResponse(body) {
  return {
    ok: true,
    status: 200,
    headers: { get: () => 'application/json' },
    text: async () => JSON.stringify(body),
  };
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

test('resolved count shows once, as plain text on the Resolved toggle pinned at the bottom', () => {
  reset();
  app.state.threads = [
    thread({ id: 'a' }),
    thread({ id: 'b', resolved: true, resolvedAt: 2 }),
    thread({ id: 'c', resolved: true, resolvedAt: 3 }),
  ];
  app.renderThreads();
  /* Pinned below the scroll list, not inside it: the active list stretches
     (see .thread-list flex in style.css), so the toggle stays at the bottom
     of the sidebar no matter how long the active list is. */
  assert.equal(app.dom.resolvedFoot.hidden, false);
  assert.equal(app.dom.threadList.querySelector('.resolved-toggle'), null);
  const toggle = app.dom.resolvedFoot.querySelector('.resolved-toggle');
  assert.ok(toggle);
  assert.equal(toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(toggle.querySelector('.resolved-label')?.textContent, 'Resolved threads (2)');
  /* No pill/badge copy of the count anywhere. */
  assert.equal(app.dom.resolvedFoot.querySelector('.resolved-count-badge'), null);
  assert.equal(app.dom.threadList.querySelectorAll('.thread-row').length, 1);
  assert.equal(app.dom.resolvedPop.hidden, true);
  assert.equal(app.dom.resolvedList.querySelectorAll('.thread-row').length, 0);
});

test('popped-up resolved rows sit in their own list above the Resolved toggle', () => {
  reset();
  app.state.threads = [
    thread({ id: 'a' }),
    thread({ id: 'b', resolved: true, resolvedAt: 2 }),
    thread({ id: 'c', resolved: true, resolvedAt: 3 }),
  ];
  app.state.showResolved = true;
  app.renderThreads();
  const toggle = app.dom.resolvedFoot.querySelector('.resolved-toggle');
  assert.ok(toggle);
  assert.equal(toggle.getAttribute('aria-expanded'), 'true');
  assert.equal(toggle.querySelector('.resolved-label')?.textContent, 'Resolved threads (2)');
  assert.equal(app.dom.resolvedFoot.querySelector('.resolved-count-badge'), null);
  /* Resolved rows live in their own half-height-capped list, not in the
     active thread list: the active list keeps its single row on top. */
  assert.equal(app.dom.resolvedPop.hidden, false);
  assert.equal(app.dom.threadList.querySelectorAll('.thread-row').length, 1);
  assert.equal(app.dom.resolvedList.querySelectorAll('.thread-row').length, 2);
});

test('no resolved toggle when nothing is resolved', () => {
  reset();
  app.state.threads = [thread()];
  app.renderThreads();
  assert.equal(app.dom.resolvedFoot.hidden, true);
  assert.equal(app.dom.resolvedPop.hidden, true);
  assert.equal(app.dom.resolvedFoot.querySelector('.resolved-toggle'), null);
  assert.equal(app.dom.threadList.querySelector('.resolved-toggle'), null);
});

test('child threads hide the resolve action but keep the row menu', () => {
  reset();
  const row = app.threadRow(thread({ parentId: 't0' }));
  assert.equal(row.querySelector('.thread-resolve-btn'), null);
  assert.ok(row.querySelector('.thread-menu-btn'));
});

test('worktree rows show their branch', () => {
  reset();
  const row = app.threadRow(thread({ worktreeBranch: 'feature/x', worktreeRepo: '/work/repo' }));
  const badge = row.querySelector('.thread-worktree');
  assert.ok(badge);
  assert.equal(badge.textContent, 'feature/x');
  assert.match(badge.title, /feature\/x/);
});

test('time and worktree badge share an overlay tail clear of the title', () => {
  reset();
  const row = app.threadRow(thread({ worktreeBranch: 'feature/x', worktreeRepo: '/work/repo' }));
  const top = row.querySelector('.thread-top');
  const title = top.querySelector('.thread-title');
  const tail = top.querySelector('.thread-tail');
  assert.ok(tail);
  /* Both live in the tail — not as flow siblings competing with the title
     for row width — and the title stays a direct child of .thread-top. */
  assert.equal(tail.querySelector('.thread-worktree')?.textContent, 'feature/x');
  assert.ok(tail.querySelector('.thread-time'));
  assert.equal(title.parentNode, top);
  assert.equal(tail.parentNode, top);
});

test('rows with no stamp and no worktree have no tail', () => {
  reset();
  const row = app.threadRow(thread({ updatedAt: 0 }));
  assert.equal(row.querySelector('.thread-tail'), null);
});

test('the active list is flat: no repo headings between rows', () => {
  reset();
  app.state.threads = [
    thread({ id: 'a', cwd: '/work/repo', updatedAt: 9 }),
    thread({ id: 'b', cwd: '/work/other', updatedAt: 8 }),
  ];
  app.renderThreads();
  assert.equal(app.dom.threadList.querySelector('.thread-group-head'), null);
  assert.equal(app.dom.threadList.querySelectorAll('.thread-row').length, 2);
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

test('failed thread row shows a dot, not the word failed', () => {
  reset();
  const row = app.threadRow(thread({ status: 'error' }));
  const dot = row.querySelector('.thread-state.is-error');
  assert.ok(dot);
  assert.equal(dot.getAttribute('aria-label'), 'Last turn failed');
  assert.equal(dot.getAttribute('role'), 'img');
  assert.equal(dot.title, 'Last turn failed');
  assert.equal(dot.textContent, '');
  assert.equal(row.textContent.includes('failed'), false);
});

test('idle thread rows carry no status dot at all', () => {
  reset();
  const row = app.threadRow(thread({ status: 'idle' }));
  assert.equal(row.querySelector('.thread-state'), null);
  assert.equal(row.querySelector('.thread-state-spacer'), null);
  assert.equal(row.querySelector('.thread-top').children[0], row.querySelector('.thread-title'));
});

test('.thread-list stretches with flex: 1 so the Resolved toggle stays pinned', () => {
  const css = readFileSync(new URL('../style.css', import.meta.url), 'utf8');
  /* The rule may group selectors (`.thread-list, .thread-resolved-list { … }`),
     so match from `.thread-list` up to the first block. The negative lookahead
     keeps `.thread-list-wrap` (a different rule) from matching first. */
  const match = css.match(/\.thread-list(?![\w-])[^{]*\{([^}]*)\}/);
  assert.ok(match, '.thread-list rule not found in web/style.css');
  assert.ok(match[1].includes('flex: 1'), '.thread-list must contain flex: 1 so the Recents list stretches and the Resolved toggle stays pinned to the bottom of the sidebar');
});

test('sidebar init fills the new-thread shortcut hint', () => {
  reset();
  const kbd = app.document.createElement('kbd');
  kbd.setAttribute('id', 'newThreadKbd');
  app.dom.newThreadKbd = kbd;
  /* renderThreads drives the same sidebar sync used at init (applySidebarState
     in boot). In the harness navigator is empty, so NEW_THREAD_HINT from
     state.js evaluates to the non-mac binding. */
  app.renderThreads();
  assert.equal(kbd.textContent, 'Alt+Shift+N');
  delete app.dom.newThreadKbd;
});

test('resolve toasts distinguish worktree cleanup from kept worktrees', async () => {
  const cases = [
    [{ worktreeRemoved: true, worktreeKept: false }, 'Thread resolved · worktree cleaned up'],
    [{ worktreeRemoved: false, worktreeKept: true }, 'Thread resolved — worktree kept (uncommitted changes)'],
    [{ worktreeRemoved: false, worktreeKept: false }, 'Thread marked resolved'],
  ];
  for (const [flags, expected] of cases) {
    reset();
    const row = thread({ id: 't1', worktreeBranch: 'feature/x' });
    app.state.threads = [row];
    app.setFetch(async () => jsonResponse({
      thread: { ...row, resolved: true, resolvedAt: 10 },
      ...flags,
    }));
    await app.toggleResolveThread('t1');
    assert.equal(app.state.threads[0].resolved, true);
    assert.equal(app.dom.toasts.querySelector('.toast-msg')?.textContent, expected);
  }
});

test('reopening a current resolved thread clears worktreeMissing and toasts reopened', async () => {
  reset();
  const row = thread({ id: 't1', worktreeBranch: 'feature/x', resolved: true, resolvedAt: 10 });
  app.state.threads = [row];
  app.state.currentThreadId = 't1';
  app.state.currentThread = { ...row };
  app.state.worktreeMissing = true;
  app.setFetch(async () => jsonResponse({
    thread: { ...row, resolved: false, resolvedAt: 0 },
  }));
  await app.toggleResolveThread('t1');
  assert.equal(app.state.worktreeMissing, false);
  assert.equal(app.state.threads[0].resolved, false);
  assert.equal(app.dom.toasts.querySelector('.toast-msg')?.textContent, 'Thread reopened');
});
