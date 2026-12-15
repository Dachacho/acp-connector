import { dom, el, safeHttpUrl, state, svgIcon, toast } from './state.js';
import { api } from './api.js';
import { refreshDiffBadge } from './drawers.js';

let gitMenu = null;
let gitBusy = false;

export function closeGitMenu() {
  dom.gitMenuPop.hidden = true;
  dom.gitMenuBtn.setAttribute('aria-expanded', 'false');
}

export function syncGitMenu() {
  if (!dom.gitMenuBtn || !dom.gitMenuPop) return;
  const id = !state.drafting && !state.worktreeMissing && state.currentThread?.id;
  if (!id || gitMenu?.id !== id) {
    closeGitMenu();
    dom.gitMenuBtn.hidden = true;
    gitMenu = null;
    if (!id) return;
    gitMenu = { id, path: '/api/threads/' + encodeURIComponent(id) + '/git/', request: 0 };
    return loadGitStatus(gitMenu);
  }
  const ended = gitMenu.running && !state.runningThreads.has(id);
  if (ended && !gitBusy && !dom.gitMenuPop.hidden) return loadGitStatus(gitMenu);
  syncGitButtons();
}

function syncGitButtons() {
  if (!gitMenu) return;
  gitMenu.running = state.runningThreads.has(gitMenu.id);
  const hint = dom.gitMenuPop.querySelector('.git-running');
  if (hint) hint.hidden = !gitMenu.running;
  dom.gitMenuPop.setAttribute('aria-busy', String(gitBusy));
  for (const button of dom.gitMenuPop.querySelectorAll('button')) {
    button.disabled = gitBusy || gitMenu.running || Boolean(button.dataset.blocked);
  }
}

export function toggleGitMenu() {
  if (!gitMenu || !dom.gitMenuPop.hidden) return closeGitMenu();
  dom.gitMenuPop.hidden = false;
  dom.gitMenuBtn.setAttribute('aria-expanded', 'true');
  return loadGitStatus(gitMenu);
}

async function loadGitStatus(menu) {
  const request = ++menu.request;
  const pop = dom.gitMenuPop;
  pop.textContent = 'Checking Git status…';
  try {
    const status = await api(menu.path + 'status');
    if (menu !== gitMenu || menu.request !== request) return;
    dom.gitMenuBtn.hidden = !status.isGit;
    if (!status.isGit) return closeGitMenu();
    if (!pop.hidden) renderGitMenu(menu, status);
  } catch (error) {
    if (menu !== gitMenu || menu.request !== request) return;
    dom.gitMenuBtn.hidden = false;
    pop.textContent = error.message;
    if (!pop.hidden) toast(error.message, 'error');
  }
}

async function runGitAction(menu, action, body) {
  if (menu !== gitMenu || gitBusy || state.runningThreads.has(menu.id)) return;
  gitBusy = true;
  syncGitButtons();
  try {
    const result = await api(menu.path + action, { method: 'POST', body });
    const messages = {
      commit: (result.pushed ? 'Committed and pushed ' : 'Committed ') + result.commit,
      push: 'Pushed ' + result.branch,
      pr: 'Created PR ' + result.url,
      merge: 'Merged ' + result.mergedBranch + ' into ' + result.targetBranch,
    };
    toast(messages[action]);
  } catch (error) {
    toast(error.message, 'error');
  } finally {
    gitBusy = false;
    // A failed push can still leave a successful local commit.
    if (gitMenu?.id === menu.id) {
      refreshDiffBadge();
      await loadGitStatus(gitMenu);
    } else syncGitButtons();
  }
}

function renderGitMenu(menu, status) {
  const { branch, baseBranch, dirty, ahead, hasRemote, isWorktree } = status;
  const pop = dom.gitMenuPop;
  const row = el('div', 'git-row git-head');
  const name = (branch || 'Detached HEAD') + (isWorktree && baseBranch ? ' → ' + baseBranch : '');
  const label = el('span', 'git-branch', name);
  label.title = name;
  const pill = el('span', 'git-pill');
  pill.append(svgIcon('branch'), label);
  row.append(pill, el('span', 'git-status ' + (dirty ? 'dirty' : ahead ? 'ahead' : 'clean'), dirty ? 'Uncommitted' : ahead ? ahead + ' ahead' : 'Clean'));
  const running = el('div', 'git-running', 'Git actions pause while a turn is running.');
  running.setAttribute('role', 'status');
  pop.replaceChildren(row, running);

  function button(text, action, payload, icon = action) {
    const node = el('button', 'git-action');
    node.append(svgIcon(icon), el('span', 'git-target', text));
    node.type = 'button';
    node.addEventListener('click', async () => {
      if (node.disabled) return;
      node.setAttribute('aria-busy', 'true');
      await runGitAction(menu, action, payload());
      node.removeAttribute('aria-busy');
    });
    return node;
  }

  const message = el('input', 'git-message');
  if (dirty) {
    message.placeholder = 'Commit message';
    message.setAttribute('aria-label', message.placeholder);
    const title = state.currentThread.title?.trim() || '';
    message.value = /^(new thread|untitled)$/i.test(title) ? '' : title;
    const actions = el('div', 'git-row');
    const commit = button('Commit', 'commit', () => ({ message: message.value, push: false }));
    message.addEventListener('keydown', event => {
      if (event.key !== 'Enter' || event.isComposing || event.repeat) return;
      event.preventDefault();
      commit.click();
    });
    actions.append(commit);
    if (hasRemote) actions.append(button('Commit & Push', 'commit', () => ({ message: message.value, push: true }), 'push'));
    const composer = el('div', 'git-composer');
    composer.append(message, actions);
    pop.append(composer);
  } else if (hasRemote && ahead > 0) {
    pop.append(button('Push', 'push', () => ({})));
  }

  const url = safeHttpUrl(status.prUrl);
  if (url) {
    const link = el('a', 'git-action');
    link.append(svgIcon('pr'), el('span', '', 'Open PR ↗'));
    link.href = url;
    link.target = '_blank';
    link.rel = 'noopener';
    pop.append(link);
  } else if (status.hasGH && hasRemote && branch && branch !== baseBranch) {
    const create = button('Create PR', 'pr', () => ({ base: baseBranch, title: '', body: '' }));
    pop.append(create);
    if (dirty) {
      create.dataset.blocked = 'true';
      pop.append(el('span', 'git-hint', 'Commit local changes before creating a PR.'));
    }
  }

  if (isWorktree && branch && baseBranch) {
    const mergeRow = el('div', 'git-row');
    const squash = el('input');
    squash.type = 'checkbox';
    squash.checked = true;
    squash.setAttribute('role', 'switch');
    const option = el('label', 'git-squash');
    option.append(el('span', '', 'Squash'), squash);
    const merge = button('Merge into ' + baseBranch, 'merge', () => ({ squash: squash.checked, commitFirst: dirty, message: message.value || '' }));
    merge.title = 'Merge into ' + baseBranch;
    mergeRow.append(merge, option);
    pop.append(mergeRow);
    if (dirty) pop.append(el('span', 'git-hint', 'Merging commits all worktree changes first.'));
  }
  syncGitButtons();
}
