import { PROVIDER_SECTIONS, dom, el, providerLabel, safeHttpUrl, state, svgIcon, toast } from './state.js';
import { api } from './api.js';
import { refreshDiffBadge } from './drawers.js';
import { savePrefs } from './model-picker.js';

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
    gitMenu = {
      id,
      path: '/api/threads/' + encodeURIComponent(id) + '/git/',
      request: 0,
      suggestRequest: 0,
      draft: '',
      draftDirty: false,
    };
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
  const select = dom.gitMenuPop.querySelector('.git-model-select');
  if (select) select.disabled = gitBusy;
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

async function requestGitSuggestion(menu, messageEl, regenBtn, force = false) {
  if (menu !== gitMenu || state.runningThreads.has(menu.id)) return;
  const req = ++menu.suggestRequest;
  if (force) menu.draftDirty = false;
  if (regenBtn) regenBtn.setAttribute('aria-busy', 'true');
  try {
    const res = await api(menu.path + 'suggest', { method: 'POST', body: { kind: 'commit' } });
    if (menu !== gitMenu || menu.suggestRequest !== req) return;
    const suggested = res?.message?.trim() || '';
    if (suggested && (!menu.draftDirty || force)) {
      messageEl.value = suggested;
      menu.draft = suggested;
    }
  } catch {
    // Keep existing deterministic suggestion or user draft on transient failure.
  } finally {
    if (menu === gitMenu && menu.suggestRequest === req && regenBtn) {
      regenBtn.removeAttribute('aria-busy');
    }
  }
}

async function runGitAction(menu, action, body) {
  if (menu !== gitMenu || gitBusy || state.runningThreads.has(menu.id)) return;
  gitBusy = true;
  syncGitButtons();
  try {
    const result = await api(menu.path + action, { method: 'POST', body });
    if (action === 'commit' || action === 'merge') {
      menu.draft = '';
      menu.draftDirty = false;
    }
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

function currentGitModelKey() {
  return state.gitProvider && state.gitModel ? `${state.gitProvider}::${state.gitModel}` : '';
}

function populateGitModelSelect(select) {
  if (!select) return;
  const nodes = [];
  const none = el('option', '', 'Deterministic (no model)');
  none.value = '';
  nodes.push(none);

  const selectedKey = currentGitModelKey();
  let matched = selectedKey === '';
  const allModels = Array.isArray(state.models) ? state.models : [];

  for (const [provider, label] of Object.entries(PROVIDER_SECTIONS)) {
    const items = allModels.filter(m => m.provider === provider);
    if (!items.length) continue;
    const group = el('optgroup');
    group.label = label || providerLabel(provider);
    for (const model of items) {
      const key = `${model.provider}::${model.id}`;
      const opt = el('option', '', model.label || model.id);
      opt.value = key;
      if (key === selectedKey) matched = true;
      group.append(opt);
    }
    nodes.push(group);
  }

  if (!matched && selectedKey) {
    const opt = el('option', '', `${providerLabel(state.gitProvider)} · ${state.gitModel}`);
    opt.value = selectedKey;
    nodes.push(opt);
  }
  select.replaceChildren(...nodes);
  select.value = selectedKey;
}

async function applyGitModelSelection(val) {
  const sep = String(val || '').indexOf('::');
  const gitProvider = sep > 0 ? val.slice(0, sep) : '';
  const gitModel = sep > 0 ? val.slice(sep + 2) : '';
  state.gitProvider = gitProvider;
  state.gitModel = gitModel;
  syncSettingsGitModel();
  const menuSelect = dom.gitMenuPop?.querySelector('.git-model-select');
  if (menuSelect && menuSelect.value !== currentGitModelKey()) {
    menuSelect.value = currentGitModelKey();
  }
  await savePrefs({ gitProvider, gitModel });
}

export function syncSettingsGitModel() {
  populateGitModelSelect(dom.settingsGitModel);
}

export async function handleSettingsGitModelChange() {
  if (!dom.settingsGitModel) return;
  await applyGitModelSelection(dom.settingsGitModel.value);
}

function buildGitModelSelect(menu, onChange) {
  const row = el('label', 'git-model-row');
  row.append(svgIcon('acp'), el('span', 'git-model-label', 'Auto-name'));
  const select = el('select', 'git-model-select');
  select.setAttribute('aria-label', 'Auto-naming model');
  populateGitModelSelect(select);

  select.addEventListener('change', async () => {
    await applyGitModelSelection(select.value);
    if (onChange) onChange();
  });

  row.append(select);
  return row;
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

  let message = null;
  let regen = null;
  if (dirty) {
    message = el('textarea', 'git-message');
    message.rows = 2;
    message.placeholder = currentGitModelKey() ? 'Generating commit message…' : 'Commit message (auto-generated if blank)';
    message.setAttribute('aria-label', 'Commit message');
    if (menu.draftDirty) {
      message.value = menu.draft;
    } else {
      const suggested = status.suggestedMessage?.trim() || '';
      message.value = suggested;
      menu.draft = suggested;
    }
    message.addEventListener('input', () => {
      menu.draft = message.value;
      menu.draftDirty = true;
    });

    regen = el('button', 'git-regen');
    regen.type = 'button';
    regen.title = 'Regenerate commit message';
    regen.setAttribute('aria-label', 'Regenerate commit message');
    regen.append(svgIcon('reopen'));
    regen.addEventListener('click', () => {
      if (regen.disabled) return;
      requestGitSuggestion(menu, message, regen, true);
    });

    const msgWrap = el('div', 'git-msg-wrap');
    msgWrap.append(message, regen);

    const actions = el('div', 'git-row');
    const commit = button('Commit', 'commit', () => ({ message: message.value, push: false }));
    message.addEventListener('keydown', event => {
      if (event.key !== 'Enter' || event.isComposing || event.repeat || event.shiftKey) return;
      event.preventDefault();
      commit.click();
    });
    actions.append(commit);
    if (hasRemote) actions.append(button('Commit & Push', 'commit', () => ({ message: message.value, push: true }), 'push'));
    const composer = el('div', 'git-composer');
    composer.append(msgWrap);
    if (status.scope) {
      const { files, added, deleted } = status.scope;
      composer.append(el('div', 'git-scope', `${files} ${files === 1 ? 'file' : 'files'} · +${added} -${deleted}`));
    }
    composer.append(actions);
    pop.append(composer);

    if (currentGitModelKey() && !menu.draftDirty && !state.runningThreads.has(menu.id)) {
      requestGitSuggestion(menu, message, regen, false);
    }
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
    const merge = button('Merge into ' + baseBranch, 'merge', () => ({ squash: squash.checked, commitFirst: dirty, message: message?.value || '' }));
    merge.title = 'Merge into ' + baseBranch;
    mergeRow.append(merge, option);
    pop.append(mergeRow);
    if (dirty) pop.append(el('span', 'git-hint', 'Merging commits all worktree changes first.'));
  }

  pop.append(buildGitModelSelect(menu, () => {
    if (dirty && message) {
      message.placeholder = currentGitModelKey() ? 'Generating commit message…' : 'Commit message (auto-generated if blank)';
      if (!menu.draftDirty) {
        requestGitSuggestion(menu, message, regen, true);
      }
    }
  }));

  syncGitButtons();
}
