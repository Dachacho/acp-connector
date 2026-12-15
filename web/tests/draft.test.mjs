import test from 'node:test';
import assert from 'node:assert/strict';

import { loadApp } from './harness.mjs';

const app = loadApp();
const { document } = app;

function node(tag = 'div') {
  return document.createElement(tag);
}

/* The draft UI touches the composer, the sidebar, and the model pill, so give
   every element it reaches a real shim node. */
function setupDom() {
  for (const key of Object.keys(app.dom)) delete app.dom[key];
  const tags = {
    prompt: 'textarea',
    draftCwdInput: 'input',
    draftBranch: 'input',
    draftWorktree: 'input',
    threadTitle: 'h1',
  };
  const ids = [
    'app', 'sidebar', 'scrim', 'menuBtn', 'prompt', 'messagesInner', 'threadTitle',
    'threadList', 'threadEmpty', 'modelPillBtn', 'modelPillLabel', 'modelPillEffort',
    'sendBtn', 'attachBtn', 'cancelBtn', 'draftBar', 'draftCwdBtn', 'draftCwdLabel',
    'draftWorktreeBadge', 'draftFolderPop', 'draftProjects',
    'draftCwdInput', 'draftWorktree', 'draftBranchField', 'draftBranch',
  ];
  for (const id of ids) app.dom[id] = node(tags[id] || 'div');
}

const DRAFT_TEST_IDS = ['alpha', 'beta', 'persisted', 'pruned', 'long-thread'];

function reset() {
  setupDom();
  for (const id of DRAFT_TEST_IDS) app.discardDraft(id);
  app.state.drafts.clear();
  app.state.drafting = false;
  app.state.draft = null;
  app.state.draftReturnId = null;
  app.state.currentThreadId = null;
  app.state.currentThread = null;
  app.state.currentChildren = [];
  app.state.threads = [];
  app.state.projects = [];
  app.state.selection = { provider: '', model: '' };
  app.state.pendingAttachments = [];
}

test('opening a draft makes the composer live without creating a thread', () => {
  reset();
  app.openDraftThread('/tmp/my-project/');
  assert.equal(app.state.drafting, true);
  assert.equal(app.state.draft.cwd, '/tmp/my-project');
  assert.equal(app.dom.prompt.disabled, false);
  assert.equal(app.dom.draftBar.hidden, false);
  assert.equal(app.dom.draftCwdLabel.textContent, 'my-project');
  assert.match(app.dom.prompt.placeholder, /work on/i);
});

test('folder changes are normalized and reflected in the draft bar', () => {
  reset();
  app.openDraftThread();
  app.setDraftCwd('/Users/me/code/app///');
  assert.equal(app.state.draft.cwd, '/Users/me/code/app');
  assert.equal(app.dom.draftCwdLabel.textContent, 'app');
  assert.equal(app.dom.draftCwdInput.value, '/Users/me/code/app');
});

test('worktree toggle drives the branch field and the folder badge', () => {
  reset();
  app.openDraftThread('/tmp/p');
  app.setDraftWorktree(true);
  assert.equal(app.state.draft.worktree, true);
  assert.equal(app.dom.draftBranchField.hidden, false);
  assert.equal(app.dom.draftBranch.disabled, false);
  assert.equal(app.dom.draftWorktreeBadge.hidden, false);
  assert.equal(app.dom.draftWorktreeBadge.textContent, 'worktree');
  app.setDraftBranch('feat/x');
  assert.equal(app.dom.draftWorktreeBadge.textContent, 'feat/x');
  app.setDraftWorktree(false);
  assert.equal(app.state.draft.branch, '');
  assert.equal(app.dom.draftBranchField.hidden, true);
  assert.equal(app.dom.draftWorktreeBadge.hidden, true);
});

test('folder picker lists recent folders once, most recent first', () => {
  reset();
  app.state.threads = [
    { id: 'a', cwd: '/Users/me/beta', updatedAt: 30 },
    { id: 'b', cwd: '/Users/me/alpha', updatedAt: 20 },
    { id: 'c', cwd: '/Users/me/beta/', updatedAt: 10 },
  ];
  app.state.projects = [{ path: '/Users/me/gamma', name: 'gamma', isGit: true }];
  const folders = app.recentFolders();
  assert.equal(folders.length, 3);
  assert.equal(folders[0].path, '/Users/me/beta');
  assert.equal(folders[1].path, '/Users/me/alpha');
  assert.equal(folders[2].path, '/Users/me/gamma');
  assert.equal(folders[2].isGit, true);
});

test('folder picker lists a worktree thread under its source repo', () => {
  reset();
  app.state.threads = [
    { id: 'wt', cwd: '/cache/worktrees/repo-feature-ab12', worktreeRepo: '/Users/me/repo', updatedAt: 30 },
  ];
  const folders = app.recentFolders();
  assert.equal(folders.length, 1);
  assert.equal(folders[0].path, '/Users/me/repo');
});

test('a new draft from a worktree thread starts in the source repo', () => {
  reset();
  app.state.currentThread = {
    id: 'wt',
    cwd: '/cache/worktrees/repo-feature-ab12',
    worktreeRepo: '/Users/me/repo',
  };
  app.openDraftThread();
  assert.equal(app.state.draft.cwd, '/Users/me/repo');
});

test('clicking a recent folder retargets the draft', () => {
  reset();
  app.openDraftThread('/tmp/one');
  app.state.threads = [{ id: 'a', cwd: '/tmp/two', updatedAt: 1 }];
  app.renderDraftProjects();
  const rows = app.dom.draftProjects.children;
  assert.equal(rows.length, 1);
  rows[0].dispatch('click');
  assert.equal(app.state.draft.cwd, '/tmp/two');
  assert.equal(app.dom.draftCwdLabel.textContent, 'two');
});

test('folder popover seeds from the draft and closes cleanly', () => {
  reset();
  app.openDraftThread('/tmp/p');
  app.openDraftFolderPop();
  assert.equal(app.draftFolderOpen(), true);
  assert.equal(app.dom.draftCwdInput.value, '/tmp/p');
  app.closeDraftFolderPop();
  assert.equal(app.draftFolderOpen(), false);
});

test('closing an empty draft returns to the empty state and creates nothing', () => {
  reset();
  app.openDraftThread('/tmp/p');
  app.closeDraft();
  assert.equal(app.state.drafting, false);
  assert.equal(app.state.draft, null);
  assert.equal(app.dom.draftBar.hidden, true);
  assert.equal(app.dom.prompt.disabled, true);
});

test('draft selection reuses the current selection when no model was remembered', () => {
  reset();
  app.state.selection = { provider: 'acp', model: 'gemini-4-neon-high' };
  const picked = app.draftSelection();
  assert.equal(picked.provider, 'acp');
  assert.equal(picked.model, 'gemini-4-neon-high');
});

test('persisted draft round-trips after the in-memory map is cleared (reload)', () => {
  reset();
  app.setDraft('persisted', 'hello draft');
  assert.equal(app.state.drafts.get('persisted'), 'hello draft');
  assert.equal(app.localStorage.getItem(app.draftKey('persisted')), 'hello draft');
  app.state.drafts.clear();
  assert.equal(app.getDraft('persisted'), 'hello draft');
});

test('empty draft text removes the stored key', () => {
  reset();
  app.setDraft('persisted', 'to be cleared');
  assert.equal(app.localStorage.getItem(app.draftKey('persisted')), 'to be cleared');
  app.setDraft('persisted', '');
  assert.equal(app.localStorage.getItem(app.draftKey('persisted')), null);
  assert.equal(app.state.drafts.has('persisted'), false);
  assert.equal(app.getDraft('persisted'), '');
});

test('over-long draft text is capped at MAX_DRAFT_CHARS', () => {
  reset();
  app.setDraft('long-thread', 'x'.repeat(app.MAX_DRAFT_CHARS + 5000));
  assert.equal(app.localStorage.getItem(app.draftKey('long-thread')).length, app.MAX_DRAFT_CHARS);
  assert.equal(app.state.drafts.get('long-thread').length, app.MAX_DRAFT_CHARS);
  app.state.drafts.clear();
  assert.equal(app.getDraft('long-thread').length, app.MAX_DRAFT_CHARS);
});

test('pruneThreadState removes the stored draft key', () => {
  reset();
  app.setDraft('pruned', 'delete me');
  assert.equal(app.localStorage.getItem(app.draftKey('pruned')), 'delete me');
  app.pruneThreadState('pruned');
  assert.equal(app.localStorage.getItem(app.draftKey('pruned')), null);
  assert.equal(app.state.drafts.has('pruned'), false);
  assert.equal(app.getDraft('pruned'), '');
});

test('a draft of one thread never leaks into another', () => {
  reset();
  app.setDraft('alpha', 'for alpha');
  app.setDraft('beta', 'for beta');
  app.state.drafts.clear();
  assert.equal(app.getDraft('alpha'), 'for alpha');
  assert.equal(app.getDraft('beta'), 'for beta');
  assert.equal(app.getDraft('persisted'), '');
});

test('openDraftThread hides any visible handoff preview from the previous thread', () => {
  reset();
  app.dom.handoffBar = node('div');
  app.dom.handoffPill = node('button');
  app.dom.handoffText = node('pre');
  app.dom.handoffBar.hidden = true;
  app.dom.handoffText.hidden = true;
  app.state.currentThreadId = 'thr_1';
  app.state.handoffPreview = {
    threadId: 'thr_1',
    provider: 'codex',
    text: '<context_handoff>\n[user] hi\n</context_handoff>\n',
    total: 1,
    included: 1,
    dropped: 0,
    approxTokens: 10,
  };
  app.renderHandoffPreview();
  app.toggleHandoffText();
  assert.equal(app.dom.handoffBar.hidden, false);
  assert.equal(app.dom.handoffText.hidden, false);

  app.openDraftThread('/tmp/p');
  assert.equal(app.state.handoffPreview, null);
  assert.equal(app.dom.handoffBar.hidden, true);
  assert.equal(app.dom.handoffText.hidden, true);
});
