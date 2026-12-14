import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, textOf } from './harness.mjs';

function setupDiffDom(app) {
  const { document, dom } = app;
  for (const key of ['diffBody', 'diffTotals', 'diffBadge', 'diffBtn']) {
    dom[key] = document.createElement('div');
  }
  dom.diffDrawer = document.createElement('dialog');
  dom.diffDrawer.open = true;
}

function jsonResponse(body) {
  return {
    ok: true,
    headers: { get: () => 'application/json' },
    text: async () => JSON.stringify(body),
  };
}

test('normalizeThread and thread detail carry worktreeBase and worktreeMissing', () => {
  const app = loadApp();
  const plain = app.normalizeThread({ id: 't1' });
  assert.equal(plain.worktreeBase, '');
  const worktree = app.normalizeThread({
    id: 't2', worktreeBranch: 'feature/x', worktreeBase: 'abc1234',
  });
  assert.equal(worktree.worktreeBase, 'abc1234');

  const detail = app.normalizeThreadDetail({
    thread: { id: 't2', worktreeBranch: 'feature/x' },
    worktreeMissing: true,
  }, 't2');
  assert.equal(detail.worktreeMissing, true);
  const normal = app.normalizeThreadDetail({ thread: { id: 't3' } }, 't3');
  assert.equal(normal.worktreeMissing, false);
});

test('worktree and normal diffs use the same endpoint and sync the badge', async () => {
  const app = loadApp();
  const { state, dom } = app;
  setupDiffDom(app);
  const urls = [];
  let files = [{ path: 'feature.js', added: 3, deleted: 1 }];
  app.setFetch(async (url) => {
    urls.push(url);
    return jsonResponse({ files, truncated: false });
  });

  state.currentThreadId = 't1';
  state.currentThread = { id: 't1', worktreeBranch: 'feature/x' };
  await app.loadDiff();
  assert.equal(urls.at(-1), '/api/threads/t1/diff?view=files');
  assert.match(textOf(dom.diffBody), /feature\.js/);
  assert.equal(textOf(dom.diffBadge), '+3−1');

  files = [];
  await app.loadDiff();
  assert.equal(textOf(dom.diffBody), 'No changes on this branch yet.');
  assert.equal(dom.diffBadge.hidden, true);

  state.currentThreadId = 't2';
  state.currentThread = { id: 't2', worktreeBranch: '' };
  await app.loadDiff();
  assert.equal(urls.at(-1), '/api/threads/t2/diff?view=files');
  assert.equal(textOf(dom.diffBody), 'Working tree clean.');
});

test('missing worktree banner shows the cwd and hides for drafts', () => {
  const app = loadApp();
  const { document, dom, state, renderWorktreeMissingBanner, renderTopbarMeta } = app;
  dom.worktreeMissingBanner = document.createElement('div');
  dom.crumbRepo = document.createElement('span');
  dom.crumbRepoSep = document.createElement('span');
  dom.crumbBranch = document.createElement('span');
  dom.crumbBranchName = document.createElement('span');
  dom.crumbBranchSep = document.createElement('span');
  state.currentThread = { id: 't1', cwd: '/tmp/gone-worktree' };
  state.worktreeMissing = true;
  renderWorktreeMissingBanner();
  assert.equal(dom.worktreeMissingBanner.hidden, false);
  assert.match(textOf(dom.worktreeMissingBanner), /Worktree folder is missing on disk: \/tmp\/gone-worktree/);

  state.worktreeMissing = false;
  renderWorktreeMissingBanner();
  assert.equal(dom.worktreeMissingBanner.hidden, true);
  assert.equal(textOf(dom.worktreeMissingBanner), '');

  state.worktreeMissing = true;
  state.currentThread = { id: 't1', cwd: '/tmp/gone-worktree', worktreeBranch: 'feature/x' };
  state.drafting = true;
  renderTopbarMeta();
  assert.equal(state.worktreeMissing, false);
  assert.equal(dom.worktreeMissingBanner.hidden, true);
});

test('openDraftThread hides a missing worktree banner', () => {
  const app = loadApp();
  const { document, dom, state } = app;
  for (const key of Object.keys(dom)) delete dom[key];
  const tags = { prompt: 'textarea', draftCwdInput: 'input', draftBranch: 'input', draftWorktree: 'input', threadTitle: 'h1' };
  const ids = [
    'app', 'sidebar', 'scrim', 'menuBtn', 'prompt', 'messagesInner', 'threadTitle',
    'threadList', 'threadEmpty', 'modelPillBtn', 'modelPillLabel', 'modelPillEffort',
    'sendBtn', 'attachBtn', 'cancelBtn', 'draftBar', 'draftCwdBtn', 'draftCwdLabel',
    'draftWorktreeBadge', 'draftFolderPop', 'draftProjects', 'draftCwdInput',
    'draftWorktree', 'draftBranchField', 'draftBranch', 'worktreeMissingBanner',
    'crumbRepo', 'crumbRepoSep', 'crumbBranch', 'crumbBranchName', 'crumbBranchSep',
  ];
  for (const id of ids) dom[id] = document.createElement(tags[id] || 'div');
  state.drafting = false;
  state.currentThreadId = null;
  state.currentThread = { id: 'old', cwd: '/tmp/gone', worktreeBranch: 'feature/x' };
  state.worktreeMissing = true;
  state.threads = [];
  state.projects = [];

  app.openDraftThread('/tmp/project');
  assert.equal(state.worktreeMissing, false);
  assert.equal(dom.worktreeMissingBanner.hidden, true);
});
