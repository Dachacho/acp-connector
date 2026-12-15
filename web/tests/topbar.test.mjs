import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();

function reset() {
  const make = (tag = 'span') => app.document.createElement(tag);
  app.dom.crumbRepo = make();
  app.dom.crumbRepoSep = make();
  app.dom.crumbBranch = make();
  app.dom.crumbBranchName = make();
  app.dom.crumbBranchSep = make();
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.state.threads = [];
  app.state.models = [];
  app.state.pendingQuestions.clear();
  app.state.runningThreads.clear();
  app.state.selection = { provider: '', model: '' };
}

test('breadcrumb shows repo and git branch for a normal checkout', () => {
  reset();
  app.state.currentThread = {
    id: 't1',
    title: 'Topbar',
    cwd: '/Users/me/acp-connector',
    gitBranch: 'main',
    worktreeBranch: '',
    provider: 'opencode',
    model: 'deepseek-v4.1-flash',
    status: 'idle',
  };

  app.renderTopbarMeta();

  assert.equal(app.dom.crumbRepo.hidden, false);
  assert.equal(app.dom.crumbRepo.textContent, 'acp-connector');
  assert.equal(app.dom.crumbRepoSep.hidden, false);
  assert.equal(app.dom.crumbBranch.hidden, false);
  assert.equal(app.dom.crumbBranchName.textContent, 'main');
  assert.equal(app.dom.crumbBranchSep.hidden, false);
});

test('no thread hides the trail', () => {
  reset();
  app.state.currentThread = {
    id: 't1',
    title: 'Topbar',
    cwd: '/Users/me/repo',
    gitBranch: '',
    worktreeBranch: '',
    provider: 'opencode',
    model: '',
    status: 'running',
  };
  app.renderTopbarMeta();
  assert.equal(app.dom.crumbBranch.hidden, true);
  assert.equal(app.dom.crumbBranchSep.hidden, true);
  assert.equal(app.dom.crumbBranchName.textContent, '');

  app.state.currentThread = null;
  app.renderTopbarMeta();
  assert.equal(app.dom.crumbRepo.hidden, true);
  assert.equal(app.dom.crumbRepoSep.hidden, true);
  assert.equal(app.dom.crumbBranch.hidden, true);
});

test('Git controls share a group without the notification trigger', async () => {
  const { readFileSync } = await import('node:fs');
  const html = readFileSync(new URL('../index.html', import.meta.url), 'utf8');
  assert.match(html, /class="git-wrap">\s*<button [^>]*id="diffBtn"[\s\S]*?<button class="icon-btn" id="gitMenuBtn"[^>]*aria-expanded="false"/);
});
