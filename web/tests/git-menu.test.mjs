import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

const response = (value, status = 200) => new Response(JSON.stringify(value), { status });
const settled = () => new Promise(resolve => setImmediate(resolve));

async function menuFixture(overrides = {}, title = 'Fix layout') {
  const app = loadApp();
  const { state, dom, el } = app;
  Object.assign(dom, { gitMenuBtn: el('button'), gitMenuPop: el('div'), toasts: el('div') });
  state.currentThreadId = 'one';
  state.currentThread = { id: 'one', title };
  const status = { isGit: true, branch: 'topic', baseBranch: 'main', hasRemote: true, hasGH: true, ...overrides };
  const requests = [];
  app.setFetch(async (path, init) => {
    requests.push([path, init.body && JSON.parse(init.body)]);
    return response(path.endsWith('/status') ? status : { commit: 'abc', pushed: true });
  });
  await app.syncGitMenu();
  if (!dom.gitMenuBtn.hidden) await app.toggleGitMenu();
  const pop = dom.gitMenuPop;
  const button = text => pop.querySelectorAll('button').find(node => node.textContent === text);
  return { ...app, pop, button, requests, status };
}

test('dirty menu commits and pushes once, refreshes status and diff', async () => {
  const { pop, button, dom, el, requests, status } = await menuFixture({ dirty: true });
  assert.match(pop.textContent, /Uncommitted/);
  assert.equal(pop.querySelector('input').value, 'Fix layout');
  assert.equal(button('Create PR').disabled, true);
  assert.equal(button('Push'), undefined);
  dom.diffBtn = el('button');
  dom.diffBadge = el('span');
  status.dirty = false;
  button('Commit & Push').dispatch('click');
  assert.equal(button('Commit').disabled, true);
  button('Commit').dispatch('click');
  await settled();
  assert.deepEqual(requests.slice(2), [
    ['/api/threads/one/git/commit', { message: 'Fix layout', push: true }],
    ['/api/threads/one/diff?view=summary', undefined],
    ['/api/threads/one/git/status', undefined],
  ]);
  assert.match(dom.toasts.textContent, /Committed and pushed abc/);
  assert.match(pop.textContent, /Clean/);
});

test('worktree merge uses live target and opt-out squash', async () => {
  const { pop, button, requests } = await menuFixture({ dirty: true, isWorktree: true, hasRemote: false }, 'New thread');
  assert.match(pop.textContent, /topic → main/);
  assert.equal(button('Commit & Push'), undefined);
  const [message, squash] = pop.querySelectorAll('input');
  assert.equal(message.value, '');
  assert.equal(squash.checked, true);
  squash.checked = false;
  message.value = 'Ready';
  button('Merge into main').dispatch('click');
  assert.deepEqual(requests[2], ['/api/threads/one/git/merge', { squash: false, commitFirst: true, message: 'Ready' }]);
});

test('running turn blocks actions, existing PR opens safely', async () => {
  const app = await menuFixture({ ahead: 2 });
  const { pop, button, state, status } = app;
  assert.match(pop.textContent, /2 ahead/);
  assert.equal(button('Create PR').disabled, false);
  state.runningThreads.add('one');
  app.syncGitMenu();
  assert.equal(button('Push').disabled, true);
  assert.equal(pop.querySelector(".git-running").hidden, false);
  assert.equal(button('Create PR').disabled, true);
  state.runningThreads.clear();
  status.prUrl = 'https://example.org/pull/1';
  await app.syncGitMenu();
  const link = pop.querySelector('a');
  assert.equal(link.href, status.prUrl);
  assert.equal(link.target, '_blank');
  assert.equal(link.rel, 'noopener');
  assert.equal(button('Create PR'), undefined);
  assert.equal(button('Push').disabled, false);
});

test('switching threads ignores stale status and hides unavailable menus', async () => {
  const app = await menuFixture();
  const { dom, pop, state } = app;
  app.toggleGitMenu();
  assert.equal(pop.hidden, true);
  let finish;
  app.setFetch(() => new Promise(resolve => { finish = resolve; }));
  const pending = app.toggleGitMenu();
  state.currentThread = { id: 'two' };
  state.currentThreadId = 'two';
  app.setFetch(async () => response({ isGit: false }));
  await app.syncGitMenu();
  finish(response({ isGit: true }));
  await pending;
  assert.equal(pop.hidden, true);
  assert.equal(dom.gitMenuBtn.hidden, true);
  for (const flag of ['drafting', 'worktreeMissing']) {
    state[flag] = true;
    app.syncGitMenu();
    assert.equal(dom.gitMenuBtn.hidden, true);
    state[flag] = false;
  }
});

test('push failure shows the server error and releases controls', async () => {
  const app = await menuFixture({ ahead: 1 });
  app.setFetch(async path => path.endsWith('/push') ? response({ error: 'Push rejected' }, 409) : response(app.status));
  app.button('Push').dispatch('click');
  await settled();
  assert.match(app.dom.toasts.textContent, /Push rejected/);
  assert.equal(app.button('Push').disabled, false);
});
