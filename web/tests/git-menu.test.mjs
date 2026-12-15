import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from './harness.mjs';

const response = (value, status = 200) => new Response(JSON.stringify(value), { status });
const settled = () => new Promise(resolve => setImmediate(resolve));

async function menuFixture(overrides = {}, title = 'Fix layout', opts = {}) {
  const app = loadApp();
  const { state, dom, el } = app;
  Object.assign(dom, { gitMenuBtn: el('button'), gitMenuPop: el('div'), toasts: el('div') });
  state.currentThreadId = 'one';
  state.currentThread = { id: 'one', title };
  if (opts.models) state.models = opts.models;
  if (opts.gitProvider) state.gitProvider = opts.gitProvider;
  if (opts.gitModel) state.gitModel = opts.gitModel;
  const status = { isGit: true, branch: 'topic', baseBranch: 'main', hasRemote: true, hasGH: true, ...overrides };
  const requests = [];
  app.setFetch(async (path, init) => {
    requests.push([path, init?.body && JSON.parse(init.body)]);
    if (path.endsWith('/status')) return response(status);
    if (path.endsWith('/suggest')) return response(opts.suggest || { message: 'feat(web): model commit', source: 'model' });
    if (path === '/api/prefs') return response({ pinnedModels: [], gitProvider: state.gitProvider, gitModel: state.gitModel });
    return response({ commit: 'abc', pushed: true });
  });
  await app.syncGitMenu();
  if (!dom.gitMenuBtn.hidden) await app.toggleGitMenu();
  await settled();
  const pop = dom.gitMenuPop;
  const button = text => pop.querySelectorAll('button').find(node => node.textContent === text);
  return { ...app, pop, button, requests, status };
}

test('dirty menu commits and pushes once, refreshes status and diff', async () => {
  const { pop, button, dom, el, requests, status } = await menuFixture({ dirty: true, suggestedMessage: 'chore(web): update git-menu.js' });
  assert.match(pop.textContent, /Uncommitted/);
  assert.equal(pop.querySelector('textarea').value, 'chore(web): update git-menu.js');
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
    ['/api/threads/one/git/commit', { message: 'chore(web): update git-menu.js', push: true }],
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
  const message = pop.querySelector('textarea');
  const squash = pop.querySelector('input');
  assert.equal(message.value, '');
  assert.equal(squash.checked, true);
  squash.checked = false;
  message.value = 'Ready';
  button('Merge into main').dispatch('click');
  assert.deepEqual(requests[2], ['/api/threads/one/git/merge', { squash: false, commitFirst: true, message: 'Ready' }]);
});

test('git model picker persists prefs, auto-suggests, and respects user edits', async () => {
  const models = [
    { provider: 'opencode', id: 'deepseek/deepseek-chat', label: 'DeepSeek Chat' },
    { provider: 'acp', id: 'gemini-flash', label: 'Gemini Flash' },
  ];
  const { pop, requests, state } = await menuFixture(
    { dirty: true, suggestedMessage: 'chore: update files' },
    'Thread',
    { models },
  );
  const select = pop.querySelector('.git-model-select');
  assert.equal(select.value, '');
  select.value = 'opencode::deepseek/deepseek-chat';
  select.dispatch('change');
  await settled();
  assert.equal(state.gitProvider, 'opencode');
  assert.equal(state.gitModel, 'deepseek/deepseek-chat');
  assert.ok(requests.some(([path, body]) => path === '/api/prefs' && body.gitProvider === 'opencode' && body.gitModel === 'deepseek/deepseek-chat'));
  assert.ok(requests.some(([path, body]) => path === '/api/threads/one/git/suggest' && body.kind === 'commit'));
  const textarea = pop.querySelector('textarea');
  assert.equal(textarea.value, 'feat(web): model commit');

  // Typing a custom message marks draft dirty; clicking regenerate forces a fresh suggestion.
  textarea.value = 'custom manual message';
  textarea.dispatch('input');
  const regen = pop.querySelector('.git-regen');
  regen.dispatch('click');
  await settled();
  assert.equal(textarea.value, 'feat(web): model commit');
});

test('settings popover git model selector stays synced with git menu and persists prefs', async () => {
  const models = [
    { provider: 'opencode', id: 'deepseek/deepseek-chat', label: 'DeepSeek Chat' },
    { provider: 'acp', id: 'gemini-flash', label: 'Gemini Flash' },
  ];
  const app = await menuFixture({ dirty: true }, 'Thread', { models });
  const settingsSelect = app.el('select');
  app.dom.settingsGitModel = settingsSelect;
  app.syncSettingsGitModel();
  assert.equal(settingsSelect.value, '');
  settingsSelect.value = 'acp::gemini-flash';
  await app.handleSettingsGitModelChange();
  assert.equal(app.state.gitProvider, 'acp');
  assert.equal(app.state.gitModel, 'gemini-flash');
  assert.equal(app.pop.querySelector('.git-model-select').value, 'acp::gemini-flash');
  assert.ok(app.requests.some(([path, body]) => path === '/api/prefs' && body.gitProvider === 'acp' && body.gitModel === 'gemini-flash'));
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
