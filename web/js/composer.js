/* acp-connector web UI — composer module. Native ES module, zero build step. */
import { ATTACHMENT_TYPES, EFFORT_LABELS, LAST_CWD_KEY, LAST_MODEL_KEY, MAX_ATTACHMENTS, MAX_ATTACHMENT_BYTES, PINNED_KEY, PROVIDER_SECTIONS, RECENT_KEY, RECENT_LIMIT, basename, discardDraft, dom, el, firstSelection, formatCompact, formatCost, isNearBottom, modelLabel, modelPick, providerLabel, readStored, scrollToBottom, setDraft, slashPick, state, toast, writeList, writeStored, runtime } from './state.js';
import { api, groupDefaultModel, groupForSelection, modelEffortBadge, modelGroups, normalizeAttachments, normalizeCommand, normalizePendingQuestion, normalizeQueueState, normalizeQueuedItems, pick } from './api.js';
import { appendUserMessage, attachmentSrc, beginTurn, finishTurn, renderUserAttachments } from './timeline.js';
import { applyThreadTitle, closeSidebar, loadThreads, pickFolder, renderThreads, titleFromResponse, threadIdFromResponse, toggleResolveThread } from './sidebar.js';
import { openUsageDrawer } from './drawers.js';
import { changeModel, endRunning, isThreadRunning, markThreadRunning, renderEmptyState, renderThreadMeta, renderTopbarMeta, selectThread, setRunningUI } from './main.js';
import { notifyQuestion, refreshAttention } from './notify.js';

export function renderModelPill() {
  if (!dom.modelPillBtn) return;
  const canPick = Boolean(state.currentThreadId) || state.drafting;
  const provider = state.selection.provider || '';
  const model = state.selection.model || '';
  dom.modelPillBtn.disabled = !canPick;
  dom.modelPillBtn.dataset.provider = provider;

  if (!canPick) {
    dom.modelPillLabel.textContent = 'No thread';
    dom.modelPillEffort.hidden = true;
    dom.modelPillBtn.title = 'Select a thread to pick a model';
    return;
  }
  if (!model) {
    dom.modelPillLabel.textContent = 'Choose model';
    dom.modelPillEffort.hidden = true;
    dom.modelPillBtn.title = 'Choose a model for this thread';
    return;
  }
  const group = groupForSelection({ provider, model }, modelGroups());
  dom.modelPillLabel.textContent = group ? group.name : modelLabel(provider, model);
  const badge = modelEffortBadge(provider, model);
  dom.modelPillEffort.textContent = badge;
  dom.modelPillEffort.hidden = !badge;
  dom.modelPillBtn.title = `${providerLabel(provider)} · ${model}`;
}

export function rememberRecent(group) {
  if (!group) return;
  const key = group.key;
  state.recentModels = [key, ...state.recentModels.filter((item) => item !== key)].slice(0, RECENT_LIMIT);
  writeList(RECENT_KEY, state.recentModels);
}

export function togglePin(group) {
  if (!group) return;
  const key = group.key;
  const pinned = state.pinnedModels.includes(key);
  state.pinnedModels = pinned
    ? state.pinnedModels.filter((item) => item !== key)
    : [key, ...state.pinnedModels].slice(0, 12);
  writeList(PINNED_KEY, state.pinnedModels);
  renderModelList();
  toast(pinned ? `Unpinned ${group.name}` : `Pinned ${group.name}`, 'info', 1600);
}

export function modelRow(group, index) {
  const selectedGroup = Boolean(groupForSelection(state.selection, [group]));
  const currentEffort = selectedGroup ? activeGroupEffort(group) : '';
  const row = el('div', `model-row${selectedGroup ? ' is-selected' : ''}`);
  row.dataset.index = String(index);
  row.setAttribute('role', 'option');
  row.setAttribute('tabindex', '-1');
  row.setAttribute('aria-selected', selectedGroup ? 'true' : 'false');

  const main = el('span', 'model-row-main');
  main.appendChild(el('span', 'model-row-name', group.name));
  main.appendChild(el('span', 'model-row-meta', `${providerLabel(group.provider)} · ${group.baseId}`));
  row.appendChild(main);

  if (group.efforts.filter((key) => key !== 'default').length > 1) {
    const strip = el('span', 'model-efforts');
    strip.setAttribute('role', 'group');
    strip.setAttribute('aria-label', 'Effort');
    for (const key of group.efforts) {
      if (key === 'default') continue;
      const model = group.variants.get(key);
      if (!model) continue;
      const pill = el('button', `effort-pill${currentEffort === key ? ' is-on' : ''}`, EFFORT_LABELS[key] || key);
      pill.type = 'button';
      pill.dataset.effort = key;
      pill.title = `${group.name} · ${EFFORT_LABELS[key] || key}`;
      pill.addEventListener('click', (event) => {
        event.stopPropagation();
        chooseModel(model, group);
      });
      strip.appendChild(pill);
    }
    row.appendChild(strip);
  } else {
    const only = group.efforts.find((key) => key !== 'default');
    row.appendChild(el('span', 'model-effort-static', only ? EFFORT_LABELS[only] : ''));
  }

  const pin = el('button', `model-pin${state.pinnedModels.includes(group.key) ? ' is-on' : ''}`);
  pin.type = 'button';
  pin.title = state.pinnedModels.includes(group.key) ? 'Unpin model' : 'Pin to top';
  pin.setAttribute('aria-label', pin.title);
  pin.textContent = state.pinnedModels.includes(group.key) ? '★' : '☆';
  pin.addEventListener('click', (event) => {
    event.stopPropagation();
    togglePin(group);
  });
  row.appendChild(pin);

  row.addEventListener('click', () => {
    const active = groupDefaultModel(group, currentEffort);
    if (active) chooseModel(active, group);
  });
  row.addEventListener('mouseenter', () => setModelPickActive(index, false));
  return row;
}

export function appendModelSection(list, title, groups, cursor) {
  if (!groups.length) return;
  const box = el('div', 'model-group');
  box.appendChild(el('div', 'model-group-head', title));
  for (const group of groups) box.appendChild(modelRow(group, cursor.index++));
  list.appendChild(box);
}

export function renderModelList() {
  if (!dom.modelList) return;
  const query = modelPick.query.trim().toLowerCase();
  const all = modelGroups();
  const matches = query ? all.filter((group) => group.haystack.includes(query)) : all.slice();

  const byKey = new Map(all.map((group) => [group.key, group]));
  const pinned = state.pinnedModels.map((key) => byKey.get(key)).filter(Boolean);
  const recent = state.recentModels
    .map((key) => byKey.get(key))
    .filter((group) => group && !pinned.includes(group));

  const ordered = [];
  if (!query) {
    for (const group of pinned) if (matches.includes(group)) ordered.push(group);
    for (const group of recent) if (matches.includes(group) && !ordered.includes(group)) ordered.push(group);
  }
  const rest = matches.filter((group) => !ordered.includes(group));
  for (const group of rest) ordered.push(group);

  dom.modelList.replaceChildren();
  modelPick.rows = [];
  modelPick.active = -1;
  if (dom.modelSearch) dom.modelSearch.removeAttribute('aria-activedescendant');

  if (!state.currentThreadId && !state.drafting) {
    dom.modelList.appendChild(el('div', 'model-empty', 'Select a thread to choose a model.'));
    if (dom.modelCount) dom.modelCount.textContent = '';
    return;
  }
  if (!all.length) {
    dom.modelList.appendChild(el('div', 'model-empty', 'No models available.'));
    if (dom.modelCount) dom.modelCount.textContent = '';
    return;
  }
  if (!ordered.length) {
    dom.modelList.appendChild(el('div', 'model-empty', `No models match “${modelPick.query.trim()}”.`));
    if (dom.modelCount) dom.modelCount.textContent = '0 models';
    return;
  }

  const cursor = { index: 0 };
  if (!query && pinned.length) appendModelSection(dom.modelList, 'Pinned', pinned, cursor);
  if (!query && recent.length) appendModelSection(dom.modelList, 'Recent', recent, cursor);

  const sections = new Map();
  for (const group of rest) {
    if (!sections.has(group.provider)) sections.set(group.provider, []);
    sections.get(group.provider).push(group);
  }
  for (const [provider, groups] of sections) {
    appendModelSection(dom.modelList, PROVIDER_SECTIONS[provider] || providerLabel(provider), groups, cursor);
  }

  modelPick.rows = ordered;
  const rowEls = [...dom.modelList.querySelectorAll('.model-row')];
  rowEls.forEach((rowEl, index) => {
    rowEl.dataset.index = String(index);
    rowEl.id = `model-row-${index}`;
  });
  const selectedRow = rowEls.find((rowEl) => rowEl.classList.contains('is-selected'));
  setModelPickActive(selectedRow ? Number(selectedRow.dataset.index) : 0, false);

  if (dom.modelCount) {
    const total = all.length;
    const hint = state.modelsFallback ? ' · loading more…' : '';
    dom.modelCount.textContent = query
      ? `${ordered.length} of ${total} models${hint}`
      : `${total} model${total === 1 ? '' : 's'} · ↑↓ move · ⏎ pick${hint}`;
  }
}

export function setModelPickActive(index, scroll = true) {
  if (!dom.modelList) return;
  const rows = [...dom.modelList.querySelectorAll('.model-row')];
  if (!rows.length) {
    modelPick.active = -1;
    if (dom.modelSearch) dom.modelSearch.removeAttribute('aria-activedescendant');
    return;
  }
  const next = Math.max(0, Math.min(index, rows.length - 1));
  modelPick.active = next;
  rows.forEach((row, i) => {
    const on = i === next;
    row.classList.toggle('is-active', on);
    row.setAttribute('aria-selected', row.classList.contains('is-selected') ? 'true' : 'false');
  });
  if (dom.modelSearch) dom.modelSearch.setAttribute('aria-activedescendant', rows[next].id || '');
  if (scroll) {
    try { rows[next].scrollIntoView({ block: 'nearest' }); } catch { /* ignore */ }
  }
}

export function moveModelPick(delta) {
  const count = dom.modelList?.querySelectorAll('.model-row').length || 0;
  if (!count) return;
  if (modelPick.active < 0) {
    setModelPickActive(0);
    return;
  }
  setModelPickActive((modelPick.active + delta + count) % count);
}

export function activeModelRow() {
  if (!dom.modelList || modelPick.active < 0) return null;
  const row = dom.modelList.querySelector(`.model-row[data-index="${modelPick.active}"]`);
  if (!row) return null;
  return modelPick.rows[modelPick.active] || null;
}

export function openModelPicker() {
  if ((!state.currentThreadId && !state.drafting) || !dom.modelPop) return;
  modelPick.open = true;
  modelPick.query = '';
  if (dom.modelSearch) dom.modelSearch.value = '';
  dom.modelPop.hidden = false;
  dom.modelPillBtn.setAttribute('aria-expanded', 'true');
  dom.modelPillBtn.classList.add('is-open');
  renderModelList();
  try { dom.modelSearch.focus({ preventScroll: true }); dom.modelSearch.select?.(); } catch { /* ignore */ }
}

export function closeModelPicker() {
  if (!modelPick.open || !dom.modelPop) return;
  modelPick.open = false;
  dom.modelPop.hidden = true;
  dom.modelPillBtn.setAttribute('aria-expanded', 'false');
  dom.modelPillBtn.classList.remove('is-open');
  modelPick.query = '';
  if (dom.modelSearch) dom.modelSearch.value = '';
}

export function toggleModelPicker() {
  if (modelPick.open) closeModelPicker();
  else openModelPicker();
}

export function chooseModel(model, group, close = true) {
  if (!model) return;
  if (close) {
    if (group) rememberRecent(group);
    closeModelPicker();
  }
  if (state.selection.provider === model.provider && state.selection.model === model.id) {
    renderModelPill();
    return;
  }
  changeModel({ provider: model.provider, model: model.id });
  if (!close && modelPick.open) renderModelList();
}

export function activeGroupEffort(group) {
  if (!group) return '';
  for (const [key, model] of group.variants.entries()) {
    if (model.provider === state.selection.provider && model.id === state.selection.model) return key;
  }
  return '';
}

export function handleModelSearchKey(event) {
  if (event.key === 'ArrowDown') {
    event.preventDefault();
    moveModelPick(1);
    return;
  }
  if (event.key === 'ArrowUp') {
    event.preventDefault();
    moveModelPick(-1);
    return;
  }
  if (event.key === 'Enter') {
    event.preventDefault();
    const group = activeModelRow();
    if (!group) return;
    const model = groupDefaultModel(group, activeGroupEffort(group));
    if (model) chooseModel(model, group);
    return;
  }
  if (event.key === 'Escape') {
    event.preventDefault();
    event.stopPropagation();
    closeModelPicker();
    dom.prompt?.focus();
    return;
  }
  if ((event.key === 'ArrowLeft' || event.key === 'ArrowRight')
    && (!dom.modelSearch?.value || event.altKey)) {
    const group = activeModelRow();
    if (!group) return;
    const keys = group.efforts.filter((key) => key !== 'default');
    if (keys.length < 2) return;
    event.preventDefault();
    const current = activeGroupEffort(group);
    const from = keys.indexOf(current);
    const step = event.key === 'ArrowRight' ? 1 : -1;
    const nextKey = keys[(from < 0 ? 0 : (from + step + keys.length) % keys.length)];
    const model = group.variants.get(nextKey);
    if (model) chooseModel(model, group, false);
  }
}

export const NATIVE_COMMANDS = new Set(['resolve', 'reopen', 'new', 'usage']);

export function isSupportedCommand(cmd) {
  if (!cmd || !cmd.name) return false;
  if (cmd.kind === 'native') return NATIVE_COMMANDS.has(cmd.name.toLowerCase());
  return true;
}

export function currentCommandCwd() {
  return state.draft?.cwd || state.currentThread?.cwd || readStored(LAST_CWD_KEY) || '';
}

export function currentCommands() {
  return state.commands.get(currentCommandCwd()) || [];
}

/* Commands are workspace-scoped (project commands and skills live under cwd),
   so cache one list per working directory and never refetch a warm key. */
export function loadCommands(cwd) {
  const key = String(cwd || '');
  if (state.commands.has(key)) return Promise.resolve(state.commands.get(key));
  const pending = state.commandsPending.get(key);
  if (pending) return pending;

  const request = api(`/api/commands?cwd=${encodeURIComponent(key)}`)
    .then((raw) => {
      const list = Array.isArray(raw?.commands) ? raw.commands : [];
      const commands = list.map(normalizeCommand).filter(isSupportedCommand);
      state.commands.set(key, commands);
      if (slashPick.open || /^\//.test(dom.prompt?.value || '')) updateSlashPop();
      return commands;
    })
    .catch(() => {
      /* A cold OpenCode provider can fail discovery; retry on next selection. */
      state.commands.delete(key);
      return [];
    })
    .finally(() => {
      if (state.commandsPending.get(key) === request) state.commandsPending.delete(key);
    });

  state.commandsPending.set(key, request);
  return request;
}

export function syncCommandsForThread(thread) {
  const cwd = thread?.cwd || currentCommandCwd();
  if (cwd) loadCommands(cwd);
}

export function filterCommands(query) {
  const needle = String(query || '').trim().toLowerCase();
  const commands = currentCommands().filter(isSupportedCommand);
  if (!needle) return commands;
  return commands.filter((cmd) => cmd.name.toLowerCase().includes(needle)
    || cmd.description.toLowerCase().includes(needle));
}

export function setSlashActive(index) {
  const rows = [...(dom.slashPop?.querySelectorAll('.slash-row') || [])];
  if (!rows.length) return;
  const next = ((index % rows.length) + rows.length) % rows.length;
  slashPick.active = next;
  rows.forEach((row, i) => {
    const on = i === next;
    row.classList.toggle('is-active', on);
    row.setAttribute('aria-selected', String(on));
  });
  const active = rows[next];
  if (active) {
    try { active.scrollIntoView({ block: 'nearest' }); } catch { /* ignore */ }
    dom.prompt?.setAttribute('aria-activedescendant', active.id || '');
  }
}

export function renderSlashPop() {
  const pop = dom.slashPop;
  if (!pop) return;
  const frag = document.createDocumentFragment();
  slashPick.rows.forEach((cmd, index) => {
    const row = el('button', 'slash-row');
    row.type = 'button';
    row.id = `slashOpt-${index}`;
    row.setAttribute('role', 'option');
    row.setAttribute('aria-selected', 'false');
    row.dataset.index = String(index);
    row.appendChild(el('span', 'slash-name', `/${cmd.name}`));
    row.appendChild(el('span', `slash-kind kind-${cmd.kind || 'command'}`, cmd.kind || 'command'));
    if (cmd.description) row.appendChild(el('span', 'slash-desc', cmd.description));
    row.addEventListener('mouseenter', () => setSlashActive(index));
    row.addEventListener('click', (event) => {
      event.preventDefault();
      selectSlashCommand(cmd);
    });
    frag.appendChild(row);
  });
  pop.replaceChildren(frag);
  pop.hidden = false;
  dom.prompt?.setAttribute('aria-expanded', 'true');
  setSlashActive(Math.min(slashPick.active, slashPick.rows.length - 1));
}

export function closeSlashPop() {
  slashPick.open = false;
  slashPick.rows = [];
  slashPick.active = 0;
  slashPick.query = '';
  if (dom.slashPop) {
    dom.slashPop.hidden = true;
    dom.slashPop.replaceChildren();
  }
  dom.prompt?.setAttribute('aria-expanded', 'false');
  dom.prompt?.removeAttribute('aria-activedescendant');
}

export function updateSlashPop() {
  const value = dom.prompt?.value || '';
  const match = /^\/([a-zA-Z0-9_:-]*)$/.exec(value);
  if (!match) {
    closeSlashPop();
    return;
  }
  const query = match[1].toLowerCase();
  const rows = filterCommands(query);
  if (!rows.length) {
    closeSlashPop();
    return;
  }
  const queryChanged = slashPick.query !== query;
  slashPick.open = true;
  slashPick.query = query;
  slashPick.rows = rows;
  if (queryChanged || slashPick.active >= rows.length) slashPick.active = 0;
  renderSlashPop();
}

export function handleSlashKey(event) {
  if (!slashPick.open) return false;
  if (event.isComposing || runtime.composing) return false;

  switch (event.key) {
    case 'ArrowDown':
      event.preventDefault();
      setSlashActive(slashPick.active + 1);
      return true;
    case 'ArrowUp':
      event.preventDefault();
      setSlashActive(slashPick.active - 1);
      return true;
    case 'Enter':
    case 'Tab':
      event.preventDefault();
      selectSlashCommand(slashPick.rows[slashPick.active]);
      return true;
    case 'Escape':
      event.preventDefault();
      event.stopPropagation();
      closeSlashPop();
      return true;
    default:
      return false;
  }
}

export function activeThreadResolved() {
  const id = state.currentThreadId;
  if (!id) return false;
  const current = state.currentThread?.id === id ? state.currentThread : null;
  const listed = state.threads.find((thread) => thread.id === id);
  return Boolean(current?.resolved || listed?.resolved);
}

export function runNativeCommand(name) {
  if (!state.currentThreadId && ['resolve', 'reopen'].includes(name)) {
    toast('Select a thread first.', 'error', 2200);
    return;
  }
  switch (name) {
    case 'resolve':
      if (!activeThreadResolved()) toggleResolveThread(state.currentThreadId);
      break;
    case 'reopen':
      if (activeThreadResolved()) toggleResolveThread(state.currentThreadId);
      break;
    case 'new':
      openDraftThread();
      break;
    case 'usage':
      openUsageDrawer();
      break;
    default:
      break;
  }
}

export function selectSlashCommand(cmd) {
  closeSlashPop();
  if (!cmd) return;

  if (cmd.kind === 'native') {
    dom.prompt.value = '';
    autosize();
    if (state.currentThreadId) setDraft(state.currentThreadId, '');
    setRunningUI();
    runNativeCommand(cmd.name);
    dom.prompt.focus();
    return;
  }

  /* ACP commands, project commands, and skills take arguments: insert the
     command and let the user finish typing, then press Enter to send. */
  const next = `/${cmd.name} `;
  dom.prompt.value = next;
  autosize();
  if (state.currentThreadId) setDraft(state.currentThreadId, next);
  setRunningUI();
  dom.prompt.focus();
  try { dom.prompt.setSelectionRange(next.length, next.length); } catch { /* ignore */ }
}

export function currentPendingQuestion() {
  if (!state.currentThreadId) return null;
  return state.pendingQuestions.get(state.currentThreadId) || null;
}

export function renderQuestionModal() {
  if (!dom.questionOverlay || !dom.questionBody) return;
  const pending = currentPendingQuestion();
  if (!pending || !Array.isArray(pending.questions) || !pending.questions.length) {
    dom.questionOverlay.hidden = true;
    dom.questionBody.replaceChildren();
    return;
  }

  dom.questionBody.replaceChildren();

  for (const item of pending.questions) {
    const block = el('div', 'question-block');
    block.appendChild(el('div', 'question-prompt', item.question || 'Choose an option'));

    const optionsWrap = el('div', 'question-options');
    const options = Array.isArray(item.options) ? item.options : [];
    for (const [index, option] of options.entries()) {
      const value = String(option);
      const btn = el('button', 'question-opt');
      btn.type = 'button';
      btn.dataset.value = value;
      btn.appendChild(el('span', 'question-opt-num', String(index + 1)));
      btn.appendChild(el('span', 'question-opt-text', value));
      btn.addEventListener('click', () => {
        const selected = btn.classList.contains('is-selected');
        if (!item.isMultiSelect) {
          for (const child of optionsWrap.children) child.classList.remove('is-selected');
          if (!selected) btn.classList.add('is-selected');
        } else {
          btn.classList.toggle('is-selected', !selected);
        }
        const other = block.querySelector('.question-other');
        if (other && optionsWrap.querySelector('.is-selected')) other.value = '';
      });
      optionsWrap.appendChild(btn);
    }
    block.appendChild(optionsWrap);

    const other = el('input', 'question-other');
    other.type = 'text';
    other.placeholder = 'Or type a custom answer…';
    other.addEventListener('input', () => {
      if (!other.value.trim()) return;
      for (const child of optionsWrap.children) child.classList.remove('is-selected');
    });
    block.appendChild(other);
    dom.questionBody.appendChild(block);
  }

  dom.questionOverlay.hidden = false;
}

export async function submitQuestion() {
  const threadId = state.currentThreadId;
  const pending = currentPendingQuestion();
  if (!threadId || !pending || runtime.questionSubmitting) return;

  const blocks = [...dom.questionBody.querySelectorAll('.question-block')];
  const answers = [];
  for (const [index, block] of blocks.entries()) {
    const item = pending.questions[index] || {};
    const selected = [...block.querySelectorAll('.question-opt.is-selected')]
      .map((node) => node.dataset.value || '')
      .filter(Boolean);
    const otherInput = block.querySelector('.question-other');
    const other = otherInput ? otherInput.value.trim() : '';
    if (!selected.length && !other) {
      toast('Choose an option or type an answer first.', 'error');
      return;
    }
    answers.push({ question: item.question || '', selected, other });
  }
  if (!answers.length) return;
  await answerQuestion(threadId, pending.id, { answers, cancelled: false });
}

/* Keyboard control for ask_question: digits pick options unless the custom
   answer field has focus, Enter submits, Escape dismisses. */
export function handleQuestionKey(event) {
  const overlay = dom.questionOverlay;
  if (!overlay || overlay.hidden || event.isComposing) return false;
  if (event.key === 'Escape') {
    event.preventDefault();
    cancelQuestion();
    return true;
  }
  const target = event.target;
  const inOther = Boolean(target?.classList?.contains?.('question-other'));
  if (event.key === 'Enter' && !event.shiftKey) {
    event.preventDefault();
    submitQuestion();
    return true;
  }
  if (inOther || !/^[1-9]$/.test(event.key || '')) return false;
  const tag = String(target?.tagName || '').toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return false;
  const block = target?.closest?.('.question-block')
    || dom.questionBody?.querySelector('.question-block');
  if (!block) return false;
  const option = block.querySelectorAll('.question-opt')[Number(event.key) - 1];
  if (!option) return false;
  event.preventDefault();
  option.click();
  option.focus?.();
  return true;
}

export function cancelQuestion() {
  const threadId = state.currentThreadId;
  const pending = currentPendingQuestion();
  if (!threadId || !pending) {
    if (dom.questionOverlay) dom.questionOverlay.hidden = true;
    return;
  }
  answerQuestion(threadId, pending.id, { cancelled: true });
}

export async function answerQuestion(threadId, qid, payload) {
  if (runtime.questionSubmitting) return;
  runtime.questionSubmitting = true;
  if (dom.submitQuestionBtn) dom.submitQuestionBtn.disabled = true;
  if (dom.cancelQuestionBtn) dom.cancelQuestionBtn.disabled = true;
  if (dom.closeQuestionBtn) dom.closeQuestionBtn.disabled = true;
  try {
    await api(`/api/threads/${encodeURIComponent(threadId)}/questions/${encodeURIComponent(qid)}`, {
      method: 'POST',
      body: payload,
    });
    state.pendingQuestions.delete(threadId);
    refreshAttention();
    renderThreads();
    if (threadId === state.currentThreadId) renderTopbarMeta();
    renderQuestionModal();
    toast(payload.cancelled ? 'Question dismissed.' : 'Answer sent.', 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not submit the answer.', 'error');
  } finally {
    runtime.questionSubmitting = false;
    if (dom.submitQuestionBtn) dom.submitQuestionBtn.disabled = false;
    if (dom.cancelQuestionBtn) dom.cancelQuestionBtn.disabled = false;
    if (dom.closeQuestionBtn) dom.closeQuestionBtn.disabled = false;
  }
}

export function handleQuestionEvent(threadId, type, event) {
  const id = String(threadId || '');
  if (!id) return;

  if (type === 'question') {
    const pending = normalizePendingQuestion(event.question);
    if (!pending) return;
    state.pendingQuestions.set(id, pending);
    notifyQuestion(id, pending);
    refreshAttention();
    renderThreads();
    if (id === state.currentThreadId) {
      removeQuickReplies();
      renderQuestionModal();
      renderTopbarMeta();
    }
    return;
  }

  const pending = state.pendingQuestions.get(id);
  if (pending && event.toolId && pending.id && pending.id !== event.toolId) return;
  state.pendingQuestions.delete(id);
  refreshAttention();
  renderThreads();
  if (id === state.currentThreadId) {
    renderQuestionModal();
    renderQuickReplies();
    renderTopbarMeta();
  }
}

export const CHOICE_PHRASE_RE = /\b(choose|select|which|options?|prefer|would you like)\b/i;

export function cleanChoiceLabel(text) {
  let label = String(text || '')
    .replace(/!\[[^\]]*\]\([^)]*\)/g, '')
    .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/[*_~`]+/g, '')
    .replace(/\s+/g, ' ')
    .trim()
    .replace(/^[—–-]\s*/, '');
  if (label.length > 90) label = `${label.slice(0, 89).trimEnd()}…`;
  return label;
}

/* Pull a numbered choice list out of the final assistant message. Returns []
   unless the message also reads like a question or explicitly offers options. */
export function extractChoiceOptions(text) {
  const source = String(text || '');
  if (!source.trim()) return [];
  if (!source.includes('?') && !CHOICE_PHRASE_RE.test(source)) return [];

  const items = [];
  let fence = null;
  for (const line of source.split(/\r?\n/)) {
    const fenceMatch = /^\s{0,3}(```+|~~~+)/.exec(line);
    if (fenceMatch) {
      if (!fence) fence = fenceMatch[1][0];
      else if (fenceMatch[1][0] === fence) fence = null;
      continue;
    }
    if (fence) continue;

    const match = /^\s{0,3}(?:\*\*)?(\d{1,2})[.)](?:\*\*)?\s+(.+?)\s*$/.exec(line);
    if (!match) continue;
    const label = cleanChoiceLabel(match[2]);
    if (!label) continue;
    items.push({ num: Number(match[1]), label, value: label });
  }

  if (items.length < 2 || items.length > 6) return [];
  for (let i = 0; i < items.length; i += 1) {
    if (items[i].num !== i + 1) return [];
  }
  return items;
}

export function lastAssistantText() {
  /* A just-finished live turn is fresher than the persisted snapshot. */
  if (state.turn && state.turn.finished && state.turn.fullText.trim()) return state.turn.fullText;
  const last = state.messages[state.messages.length - 1];
  if (!last || last.role !== 'assistant') return '';
  return last.content || '';
}

export function removeQuickReplies() {
  if (!dom.messagesInner) return;
  for (const node of [...dom.messagesInner.querySelectorAll('.quick-reply-bar')]) node.remove();
}

export function renderQuickReplies() {
  if (!dom.messagesInner) return;
  removeQuickReplies();

  const threadId = state.currentThreadId;
  if (!threadId || isThreadRunning(threadId)) return;
  if (state.pendingQuestions.has(threadId)) return;

  const options = extractChoiceOptions(lastAssistantText());
  if (options.length < 2) return;

  const bar = el('div', 'quick-reply-bar');
  bar.appendChild(el('div', 'quick-reply-head', 'Quick reply'));

  const list = el('div', 'quick-reply-list');
  for (const option of options) {
    const btn = el('button', 'quick-reply-btn');
    btn.type = 'button';
    btn.title = option.label;
    btn.appendChild(el('span', 'quick-reply-num', String(option.num)));
    btn.appendChild(el('span', 'quick-reply-text', option.label));
    btn.addEventListener('click', () => {
      if (!state.currentThreadId || isThreadRunning(state.currentThreadId)) return;
      removeQuickReplies();
      dom.prompt.value = option.value;
      dom.prompt.dispatchEvent(new Event('input', { bubbles: true }));
      sendMessage();
    });
    list.appendChild(btn);
  }

  const other = el('button', 'quick-reply-btn quick-reply-other', 'Other…');
  other.type = 'button';
  other.addEventListener('click', () => {
    removeQuickReplies();
    dom.prompt.focus();
  });
  list.appendChild(other);

  bar.appendChild(list);
  dom.messagesInner.appendChild(bar);
  if (isNearBottom()) scrollToBottom();
}

/* -------------------------------------------------------------- live turns */

export function autosize() {
  const input = dom.prompt;
  if (!input) return;
  input.style.height = 'auto';
  const next = Math.min(input.scrollHeight || 48, 220);
  input.style.height = `${next}px`;
}

export function revokeAttachmentUrls(attachments) {
  for (const att of attachments || []) {
    if (att && att.url && att.url.startsWith('blob:')) {
      try { URL.revokeObjectURL(att.url); } catch { /* ignore */ }
    }
  }
}

export function clearPendingAttachments({ revoke = true } = {}) {
  const list = state.pendingAttachments;
  state.pendingAttachments = [];
  if (revoke) revokeAttachmentUrls(list);
  renderAttachmentTray();
}

export function fileToAttachment(file) {
  runtime.localAttachmentSeq += 1;
  return {
    id: `att-local-${runtime.localAttachmentSeq}`,
    name: String(file.name || 'image'),
    mimeType: String(file.type || ''),
    file,
    url: URL.createObjectURL(file),
  };
}

export function addFilesToComposer(files) {
  const list = [...(files || [])];
  if (!list.length) return false;
  let accepted = 0;
  for (const file of list) {
    if (!file || typeof file !== 'object') continue;
    const name = String(file.name || 'image');
    if (!ATTACHMENT_TYPES.includes(String(file.type || ''))) {
      toast(`${name}: only PNG, JPEG, WebP, and GIF images are supported.`, 'error');
      continue;
    }
    if (Number(file.size || 0) > MAX_ATTACHMENT_BYTES) {
      toast(`${name} is larger than 5 MB.`, 'error');
      continue;
    }
    if (state.pendingAttachments.length >= MAX_ATTACHMENTS) {
      toast(`You can attach up to ${MAX_ATTACHMENTS} images.`, 'error');
      break;
    }
    state.pendingAttachments.push(fileToAttachment(file));
    accepted += 1;
  }
  if (accepted) {
    renderAttachmentTray();
    setRunningUI();
  }
  return accepted > 0;
}

export function removePendingAttachment(id) {
  const kept = [];
  for (const att of state.pendingAttachments) {
    if (att.id === id) revokeAttachmentUrls([att]);
    else kept.push(att);
  }
  state.pendingAttachments = kept;
  renderAttachmentTray();
  setRunningUI();
}

export function renderAttachmentTray() {
  const tray = dom.attachmentTray;
  if (!tray) return;
  tray.replaceChildren();
  const list = state.pendingAttachments;
  if (!list.length) {
    tray.hidden = true;
    return;
  }
  for (const att of list) {
    const chip = el('div', 'attachment-chip');
    const img = el('img');
    img.src = att.url;
    img.alt = att.name || 'Attached image';
    img.loading = 'lazy';
    const name = el('span', 'attachment-name', att.name || 'image');
    name.title = att.name || 'image';
    const remove = el('button', 'attachment-remove', '×');
    remove.type = 'button';
    remove.setAttribute('aria-label', `Remove ${att.name || 'image'}`);
    remove.addEventListener('click', (event) => {
      event.preventDefault();
      removePendingAttachment(att.id);
    });
    chip.append(img, name, remove);
    tray.appendChild(chip);
  }
  tray.hidden = false;
}

export function fileToDataURL(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.onerror = () => reject(reader.error || new Error('Could not read image.'));
    reader.readAsDataURL(file);
  });
}

export async function attachmentUploads(attachments) {
  const uploads = [];
  for (const att of attachments) {
    if (!att.file) continue;
    uploads.push({
      name: att.name,
      mimeType: att.mimeType,
      data: await fileToDataURL(att.file),
    });
  }
  return uploads;
}

/* Swap the optimistic blob previews for the server's persisted URLs once the
   POST response names the message, then release the object URLs. The SSE echo
   may arrive before or after the HTTP response, so resolve the target node from
   either the DOM id or the still-pending optimistic bubble. */
export function adoptServerAttachments(threadId, messageId, attachments) {
  if (!messageId || !Array.isArray(attachments) || !attachments.length) return false;
  const swap = (node) => {
    if (!node) return false;
    if (node.dataset) node.dataset.messageId = messageId;
    const images = node.querySelectorAll?.('.msg-attachment img') || [];
    attachments.forEach((att, index) => {
      const img = images[index];
      if (img && att.url) img.src = attachmentSrc(att.url);
    });
    return true;
  };
  for (const child of dom.messagesInner.children) {
    if (child.classList?.contains('msg-user') && child.dataset?.messageId === messageId) {
      return swap(child);
    }
  }
  for (let i = state.pendingUserEchoes.length - 1; i >= 0; i--) {
    const entry = state.pendingUserEchoes[i];
    if (!entry.node || (threadId && entry.threadId !== threadId)) continue;
    state.pendingUserEchoes.splice(i, 1);
    return swap(entry.node);
  }
  return false;
}

export function clearPendingUserEchoes(threadId) {
  state.pendingUserEchoes = state.pendingUserEchoes.filter((entry) => entry.threadId !== threadId);
}

/* Drop the optimistic bubble a queued POST will not persist yet. Matches the
   most recent pending echo so two identical prompts stay in order. */
export function dropPendingUserEcho(threadId, content) {
  for (let i = state.pendingUserEchoes.length - 1; i >= 0; i--) {
    const entry = state.pendingUserEchoes[i];
    if (entry.threadId !== threadId) continue;
    if (entry.text.trim() !== String(content || '').trim()) continue;
    state.pendingUserEchoes.splice(i, 1);
    entry.node?.remove();
    return true;
  }
  return false;
}

/* ---------------------------------------------------------------- queue */

export function setQueueState(threadId, raw) {
  if (!threadId) return;
  const next = normalizeQueueState(raw);
  if (next.items.length || next.paused) state.queues.set(threadId, next);
  else state.queues.delete(threadId);
  if (threadId === state.currentThreadId) {
    renderQueueBar();
    setRunningUI();
  }
}

export function updateQueueFromResponse(threadId, raw) {
  if (!raw || typeof raw !== 'object') return;
  const items = normalizeQueuedItems(raw.queue ?? raw.items);
  const paused = Boolean(raw.queuePaused ?? raw.paused);
  setQueueState(threadId, { items, paused });
}

export function applyUserMessageEvent(threadId, event) {
  const text = String(event.text || '');
  const attachments = normalizeAttachments(event.attachments);
  if (!text && !attachments.length) return;
  const messageId = String(event.toolId || '');
  if (messageId) {
    for (const child of dom.messagesInner.children) {
      if (child.classList?.contains('msg-user') && child.dataset?.messageId === messageId) return;
    }
  }
  for (let i = state.pendingUserEchoes.length - 1; i >= 0; i--) {
    const entry = state.pendingUserEchoes[i];
    if (entry.threadId !== threadId || entry.text.trim() !== text.trim()) continue;
    state.pendingUserEchoes.splice(i, 1);
    /* A reload replaced the optimistic node; append from this echo instead. */
    if (!entry.node?.parentNode) continue;
    if (messageId && entry.node?.dataset) entry.node.dataset.messageId = messageId;
    if (attachments.length && entry.node) {
      const existing = entry.node.querySelector?.('.msg-attachments');
      if (!existing) renderUserAttachments(entry.node, attachments);
    }
    return;
  }
  if (threadId !== state.currentThreadId) return;
  const node = appendUserMessage(text, false, attachments);
  if (messageId && node?.dataset) node.dataset.messageId = messageId;
}

export function queueButton(label, kind, handler) {
  const button = el('button', `queue-btn queue-btn-${kind}`, label);
  button.type = 'button';
  button.addEventListener('click', (event) => {
    event.preventDefault();
    event.stopPropagation();
    handler();
  });
  return button;
}

export function queueRow(threadId, item) {
  const row = el('div', 'queue-item');
  if (runtime.queueEditId === item.id) {
    const input = el('input', 'queue-edit-input');
    input.type = 'text';
    input.value = item.content;
    input.setAttribute('aria-label', 'Edit queued prompt');
    const save = () => saveQueueEdit(threadId, item, input.value);
    input.addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        event.preventDefault();
        save();
      } else if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        runtime.queueEditId = '';
        renderQueueBar();
        dom.prompt?.focus();
      }
    });
    const actions = el('div', 'queue-actions');
    actions.append(
      queueButton('Save', 'save', save),
      queueButton('Cancel', 'cancel', () => { runtime.queueEditId = ''; renderQueueBar(); }),
    );
    row.append(input, actions);
    requestAnimationFrame(() => { input.focus(); input.select?.(); });
    return row;
  }

  const text = el('span', 'queue-text', item.content || 'Image attachment');
  text.title = item.content || 'Image attachment';
  const attachments = Array.isArray(item.attachments) ? item.attachments : [];
  if (attachments.length) {
    const thumbs = el('div', 'queue-thumbs');
    renderUserAttachments(thumbs, attachments);
    row.appendChild(thumbs);
  }
  const actions = el('div', 'queue-actions');
  actions.append(
    queueButton('Send now', 'send', () => queueRequest(threadId, 'send-now', item.id)),
    queueButton('Edit', 'edit', () => { runtime.queueEditId = item.id; renderQueueBar(); }),
    queueButton('Remove', 'remove', () => queueRequest(threadId, 'remove', item.id)),
  );
  row.append(text, actions);
  return row;
}

export function renderQueueBar() {
  const bar = dom.queueBar;
  if (!bar) return;
  const threadId = state.currentThreadId;
  const queue = threadId ? state.queues.get(threadId) : null;
  if (!threadId || !queue || (!queue.items.length && !queue.paused)) {
    bar.hidden = true;
    bar.replaceChildren();
    runtime.queueEditId = '';
    return;
  }

  const frag = document.createDocumentFragment();
  const head = el('div', 'queue-head');
  head.appendChild(el('span', 'queue-title', `Queued (${queue.items.length})`));
  if (queue.paused) head.appendChild(el('span', 'queue-badge', 'Paused'));
  head.appendChild(el('span', 'queue-spacer'));
  if (queue.paused) {
    head.appendChild(queueButton('Resume', 'resume', () => queueRequest(threadId, 'resume')));
  }
  const clear = queueButton('Clear', 'clear', () => queueRequest(threadId, 'clear'));
  clear.disabled = queue.items.length === 0;
  head.appendChild(clear);
  frag.appendChild(head);

  if (queue.items.length) {
    const list = el('div', 'queue-list');
    for (const item of queue.items) list.appendChild(queueRow(threadId, item));
    frag.appendChild(list);
  } else {
    frag.appendChild(el('p', 'queue-empty', 'Queue paused — no prompts waiting.'));
  }

  bar.replaceChildren(frag);
  bar.hidden = false;
}

export async function queueRequest(threadId, action, qid) {
  const base = `/api/threads/${encodeURIComponent(threadId)}/queue`;
  try {
    let raw = null;
    if (action === 'resume') raw = await api(`${base}/resume`, { method: 'POST' });
    else if (action === 'clear') raw = await api(base, { method: 'DELETE' });
    else if (action === 'remove') raw = await api(`${base}/${encodeURIComponent(qid)}`, { method: 'DELETE' });
    else if (action === 'send-now') raw = await api(`${base}/${encodeURIComponent(qid)}/send-now`, { method: 'POST' });
    if (raw && (raw.items !== undefined || raw.paused !== undefined)) {
      setQueueState(threadId, raw);
    }
    if (action === 'send-now') {
      markThreadRunning(threadId);
      refreshQueue(threadId);
    }
    if (action === 'clear') toast('Queue cleared', 'info', 1800);
  } catch (err) {
    toast(err.message || 'Queue update failed.', 'error');
  }
}

export async function refreshQueue(threadId) {
  try {
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/queue`);
    setQueueState(threadId, raw);
  } catch { /* the stream will reconcile */ }
}

export async function saveQueueEdit(threadId, item, value) {
  const content = String(value || '').trim();
  if (!content) {
    toast('Queued prompt cannot be empty.', 'error', 2000);
    return;
  }
  try {
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/queue/${encodeURIComponent(item.id)}`, {
      method: 'PATCH',
      body: { content, provider: item.provider || '', model: item.model || '' },
    });
    runtime.queueEditId = '';
    setQueueState(threadId, raw);
  } catch (err) {
    toast(err.message || 'Could not edit queued prompt.', 'error');
  }
}

export async function sendMessage() {
  if (state.drafting) return sendDraftMessage();
  const threadId = state.currentThreadId;
  /* Guard per thread, not globally: another thread streaming must not block us. */
  if (!threadId) return;

  /* If the thread is still hydrating, wait for it so the first message is not wiped. */
  if (state.loadingId === threadId && state.loadPromise) {
    try { await state.loadPromise; } catch { /* handled by selectThread */ }
    if (state.currentThreadId !== threadId) return;
  }

  const content = dom.prompt.value.trim();
  const pendingAttachments = state.pendingAttachments.slice();
  if (!content && !pendingAttachments.length) return;

  /* Read image bytes before mutating the composer so a decoder failure leaves
     the draft intact. */
  let uploads = [];
  if (pendingAttachments.length) {
    try {
      uploads = await attachmentUploads(pendingAttachments);
    } catch (err) {
      toast(err.message || 'Could not read image.', 'error');
      return;
    }
  }

  removeQuickReplies();

  let selection = state.selection;
  if (!selection.provider || !selection.model) {
    selection = firstSelection();
    state.selection = selection;
    renderModelPill();
  }
  const usedGroup = groupForSelection(selection, modelGroups());
  if (usedGroup) rememberRecent(usedGroup);

  /* A running turn turns this send into a queued follow-up: do not start a
     second local turn or append a bubble the server has not persisted yet. */
  const wasRunning = isThreadRunning(threadId);
  const optimisticAttachments = pendingAttachments.map(({ id, name, mimeType, url }) => ({ id, name, mimeType, url }));

  dom.prompt.value = '';
  autosize();
  discardDraft(threadId);
  /* Keep the blob URLs alive for the optimistic bubble; they are revoked once
     the server returns the persisted URL (or the send fails and is restored). */
  state.pendingAttachments = [];
  renderAttachmentTray();
  let turn = null;
  if (!wasRunning) {
    appendUserMessage(content, true, optimisticAttachments);
    /* A new turn starts from a clean cache; the server snapshot takes over once
       the first delta/reload happens. */
    state.liveTurns.delete(threadId);
    state.offsetGaps.delete(threadId);
    turn = beginTurn(selection);
    markThreadRunning(threadId);
    if (state.currentThread?.id === threadId && state.currentThread.resolved) {
      state.currentThread.resolved = false;
      state.currentThread.resolvedAt = 0;
      const row = state.threads.find((item) => item.id === threadId);
      if (row) {
        row.resolved = false;
        row.resolvedAt = 0;
      }
      renderThreadMeta();
      renderThreads();
    }
    state.cancelling.delete(threadId);
  }
  setRunningUI();

  try {
    const body = { content, provider: selection.provider, model: selection.model };
    if (uploads.length) body.attachments = uploads;
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/messages`, {
      method: 'POST',
      body,
    });
    if (raw && typeof raw === 'object' && raw.queued) {
      /* The turn ended in the race window and the server queued it instead. */
      if (!wasRunning) {
        dropPendingUserEcho(threadId, content);
        /* Discard the empty assistant bubble this optimistic send created; the
           running turn's done event reloads the snapshot if it streamed here. */
        if (turn) {
          finishTurn(turn);
          turn.root.remove();
          if (state.turn === turn) state.turn = null;
        }
      }
      revokeAttachmentUrls(pendingAttachments);
      updateQueueFromResponse(threadId, raw);
      toast('Added to queue', 'info', 1800);
      return;
    }
    const persisted = normalizeAttachments(raw?.message?.attachments);
    if (persisted.length && raw?.message?.id) {
      adoptServerAttachments(threadId, String(raw.message.id), persisted);
    }
    revokeAttachmentUrls(pendingAttachments);
    const updatedTitle = titleFromResponse(raw);
    if (updatedTitle) applyThreadTitle(threadId, updatedTitle);
  } catch (err) {
    const stillHere = state.currentThreadId === threadId;
    if (turn) {
      turn.flow.appendChild(el('div', 'error-note', err.message || 'Could not send message.'));
      finishTurn(turn);
      endRunning(threadId, 'error');
    }
    if (stillHere && !dom.prompt.value) {
      dom.prompt.value = content;
      setDraft(threadId, content);
      autosize();
      state.pendingAttachments = pendingAttachments;
      renderAttachmentTray();
      setRunningUI();
    } else {
      /* The user moved on (or typed a new draft): release the blob previews. */
      revokeAttachmentUrls(pendingAttachments);
    }
    toast(err.message || 'Send failed.', 'error');
  }
}

export async function cancelTurn() {
  const threadId = state.currentThreadId;
  if (!threadId || !isThreadRunning(threadId) || state.cancelling.has(threadId)) return;

  state.cancelling.add(threadId);
  setRunningUI();
  try {
    await api(`/api/threads/${encodeURIComponent(threadId)}/cancel`, { method: 'POST' });
  } catch (err) {
    state.cancelling.delete(threadId);
    setRunningUI();
    toast(err.message || 'Cancel failed.', 'error');
  }
}

/* -------------------------------------------------------------- new thread */

/* A draft reuses the normal composer: the thread is only created on the first
   send, so folder, model, and worktree choices stay one click away while
   typing, and an abandoned draft leaves nothing behind on the server. */

export function draftSelection() {
  const stored = readStored(LAST_MODEL_KEY);
  if (stored) {
    try {
      const parsed = JSON.parse(stored);
      if (parsed && parsed.provider && parsed.model) {
        return { provider: String(parsed.provider), model: String(parsed.model) };
      }
    } catch { /* ignore malformed prefs */ }
  }
  if (state.selection.provider && state.selection.model) return { ...state.selection };
  return firstSelection();
}

function draftCwd() {
  return String(state.draft?.cwd || '').replace(/\/+$/, '');
}

export function renderDraftState() {
  if (!state.drafting || !dom.messagesInner) return;
  const wrap = el('div', 'draft-state');
  wrap.appendChild(el('p', 'draft-hint', draftCwd()
    ? 'Type your first message. The thread is created when you send.'
    : 'Pick a folder, then type your first message.'));
  if (state.draft?.worktree) {
    const branch = String(state.draft.branch || '').trim();
    wrap.appendChild(el('span', 'draft-badge', branch ? `worktree · ${branch}` : 'worktree · new branch'));
  }
  dom.messagesInner.replaceChildren(wrap);
}

export function renderDraftBar() {
  if (!dom.draftBar) return;
  dom.draftBar.hidden = !state.drafting;
  if (!state.drafting) {
    closeDraftFolderPop();
    return;
  }
  const cwd = draftCwd();
  dom.draftCwdLabel.textContent = cwd ? basename(cwd) : 'Choose folder';
  dom.draftCwdBtn.title = cwd ? `${cwd} — click to change` : 'Choose a working directory';
  dom.draftCwdBtn.classList.toggle('is-empty', !cwd);
  const worktree = Boolean(state.draft?.worktree);
  if (dom.draftWorktreeBadge) {
    const branch = String(state.draft?.branch || '').trim();
    dom.draftWorktreeBadge.hidden = !worktree;
    dom.draftWorktreeBadge.textContent = worktree && branch ? branch : 'worktree';
  }
}

export function openDraftThread(prefill) {
  if (state.drafting) {
    dom.prompt?.focus();
    return;
  }
  const startDir = typeof prefill === 'string' ? prefill.trim() : '';
  const cwd = String(startDir || state.currentThread?.worktreeRepo || state.currentThread?.cwd || readStored(LAST_CWD_KEY) || state.projects[0]?.path || '')
    .replace(/\/+$/, '');
  /* Park the outgoing thread's unsent text so cancel restores it. */
  if (state.currentThreadId) {
    setDraft(state.currentThreadId, dom.prompt.value);
    state.draftReturnId = state.currentThreadId;
  } else {
    state.draftReturnId = null;
  }
  state.drafting = true;
  state.draft = { cwd, worktree: false, branch: '' };
  state.currentThreadId = null;
  state.currentThread = null;
  state.currentChildren = [];
  state.loadingId = null;
  state.detailLoaded = false;
  state.turn = null;
  state.messages = [];
  state.selection = draftSelection();
  clearPendingAttachments();
  closeModelPicker();
  closeSlashPop();
  renderQuestionModal();
  dom.prompt.value = '';
  autosize();
  dom.threadTitle.textContent = 'New thread';
  dom.threadTitle.classList.remove('is-renamable');
  renderTopbarMeta();
  renderDraftState();
  renderDraftBar();
  renderModelPill();
  syncCommandsForThread(null);
  setRunningUI();
  renderThreads();
  try { history.replaceState(null, '', location.pathname + location.search); } catch { /* ignore */ }
  closeSidebar();
  setTimeout(() => { try { dom.prompt?.focus(); } catch { /* ignore */ } }, 0);
}

export function setDraftCwd(path) {
  if (!state.draft) return;
  const cwd = String(path || '').trim().replace(/\/+$/, '');
  state.draft.cwd = cwd;
  if (dom.draftCwdInput) dom.draftCwdInput.value = cwd;
  renderDraftBar();
  renderDraftState();
  renderDraftProjects();
  if (cwd) loadCommands(cwd);
}

export function setDraftWorktree(on) {
  if (!state.draft) return;
  const enabled = Boolean(on);
  state.draft.worktree = enabled;
  if (!enabled) state.draft.branch = '';
  if (dom.draftWorktree) dom.draftWorktree.checked = enabled;
  if (dom.draftBranchField) dom.draftBranchField.hidden = !enabled;
  if (dom.draftBranch) {
    dom.draftBranch.disabled = !enabled;
    if (!enabled) dom.draftBranch.value = '';
  }
  renderDraftBar();
  renderDraftState();
}

export function setDraftBranch(value) {
  if (!state.draft) return;
  state.draft.branch = String(value || '').trim();
  renderDraftBar();
  renderDraftState();
}

export function draftFolderOpen() {
  return Boolean(dom.draftFolderPop && !dom.draftFolderPop.hidden);
}

/* One flat "where you've been" list: last folder, folders from recent threads,
   then known projects. Deduped case-insensitively, most recent first. */
export function recentFolders() {
  const seen = new Map();
  const add = (path, extra = {}) => {
    const clean = String(path || '').trim().replace(/\/+$/, '');
    if (!clean) return;
    const key = clean.toLowerCase();
    const prev = seen.get(key);
    if (prev) {
      if (extra.isGit) prev.isGit = true;
      if (extra.name && !prev.name) prev.name = extra.name;
      return;
    }
    seen.set(key, { path: clean, name: extra.name || basename(clean), isGit: Boolean(extra.isGit) });
  };
  add(readStored(LAST_CWD_KEY));
  for (const thread of [...state.threads].sort((a, b) => (b.updatedAt || 0) - (a.updatedAt || 0))) {
    add(thread.worktreeRepo || thread.cwd);
  }
  for (const project of state.projects) add(project.path, { name: project.name, isGit: project.isGit });
  return [...seen.values()].slice(0, 6);
}

function folderRow(folder, selected) {
  const row = el('button', `folder-row${selected ? ' is-selected' : ''}`);
  row.type = 'button';
  row.title = folder.path;
  row.appendChild(el('span', 'folder-row-icon', (folder.name || '?').slice(0, 1).toUpperCase()));
  const main = el('span', 'folder-row-main');
  main.appendChild(el('span', 'folder-row-name', folder.name || folder.path));
  main.appendChild(el('span', 'folder-row-path', folder.path));
  row.appendChild(main);
  if (folder.isGit) row.appendChild(el('span', 'folder-row-badge', 'git'));
  return row;
}

export function renderDraftProjects() {
  if (!dom.draftProjects) return;
  dom.draftProjects.replaceChildren();
  const folders = recentFolders();
  dom.draftProjects.hidden = folders.length === 0;
  const current = draftCwd().toLowerCase();
  for (const folder of folders) {
    const row = folderRow(folder, folder.path.toLowerCase() === current);
    row.addEventListener('click', () => {
      setDraftCwd(folder.path);
      closeDraftFolderPop();
      dom.prompt?.focus();
    });
    dom.draftProjects.appendChild(row);
  }
}

export function openDraftFolderPop() {
  if (!state.drafting || !dom.draftFolderPop) return;
  if (dom.draftCwdInput) dom.draftCwdInput.value = draftCwd();
  if (dom.draftWorktree) dom.draftWorktree.checked = Boolean(state.draft?.worktree);
  if (dom.draftBranchField) dom.draftBranchField.hidden = !state.draft?.worktree;
  if (dom.draftBranch) {
    dom.draftBranch.disabled = !state.draft?.worktree;
    dom.draftBranch.value = state.draft?.branch || '';
  }
  renderDraftProjects();
  dom.draftFolderPop.hidden = false;
  dom.draftCwdBtn.setAttribute('aria-expanded', 'true');
  dom.draftCwdBtn.classList.add('is-open');
  setTimeout(() => { try { dom.draftCwdInput?.focus(); dom.draftCwdInput?.select(); } catch { /* ignore */ } }, 0);
}

export function closeDraftFolderPop() {
  if (!dom.draftFolderPop || dom.draftFolderPop.hidden) return;
  dom.draftFolderPop.hidden = true;
  dom.draftCwdBtn?.setAttribute('aria-expanded', 'false');
  dom.draftCwdBtn?.classList.remove('is-open');
}

export function toggleDraftFolderPop() {
  if (draftFolderOpen()) closeDraftFolderPop();
  else openDraftFolderPop();
}

export async function browseDraftFolder() {
  const path = await pickFolder(dom.draftCwdInput, dom.draftBrowseBtn);
  if (path) {
    setDraftCwd(path);
    closeDraftFolderPop();
    dom.prompt?.focus();
  }
}

/* Drop the unsaved new-thread draft without touching the rest of the view
   (used when navigating to a real thread or clearing everything). Distinct
   from state.js discardDraft(threadId), which removes a saved thread draft. */
export function discardNewThreadDraft() {
  if (!state.drafting) return;
  state.drafting = false;
  state.draft = null;
  state.draftReturnId = null;
  closeDraftFolderPop();
  renderDraftBar();
}

export function closeDraft() {
  if (!state.drafting) return;
  const returnId = state.draftReturnId;
  discardNewThreadDraft();
  dom.prompt.value = '';
  autosize();
  clearPendingAttachments();
  renderModelPill();
  if (returnId && state.threads.some((thread) => thread.id === returnId)) {
    selectThread(returnId);
    return;
  }
  state.selection = { provider: '', model: '' };
  dom.threadTitle.textContent = 'Select a thread';
  dom.threadTitle.classList.remove('is-renamable');
  renderTopbarMeta();
  setRunningUI();
  renderEmptyState();
}

async function sendDraftMessage() {
  if (state.creating) return;
  const cwd = draftCwd();
  const content = dom.prompt.value.trim();
  if (!content && !state.pendingAttachments.length) return;
  if (!cwd) {
    toast('Choose a working directory first.', 'error');
    openDraftFolderPop();
    return;
  }
  let selection = state.selection;
  if (!selection.provider || !selection.model) {
    selection = firstSelection();
    state.selection = selection;
    renderModelPill();
  }
  const worktree = Boolean(state.draft?.worktree);
  const branch = String(state.draft?.branch || '').trim();
  if (worktree && branch && !/^[\w./-]+$/.test(branch)) {
    toast('Branch names may only contain letters, numbers, ., _, - and /.', 'error');
    return;
  }

  /* An empty title lets the backend auto-name the thread from the first message. */
  const payload = { title: '', cwd, provider: selection.provider, model: selection.model, createWorktree: worktree };
  if (worktree && branch) payload.branch = branch;

  state.creating = true;
  setRunningUI();
  try {
    const raw = await api('/api/threads', { method: 'POST', body: payload });
    const id = threadIdFromResponse(raw);
    if (!id) throw new Error('Server did not return a thread id.');
    writeStored(LAST_CWD_KEY, cwd);
    writeStored(LAST_MODEL_KEY, JSON.stringify(selection));
    /* selectThread clears composer attachments; park them across the handoff
       so the first message keeps its images. */
    const attachments = state.pendingAttachments;
    state.pendingAttachments = [];
    discardNewThreadDraft();
    await loadThreads();
    await selectThread(id);
    if (state.currentThreadId !== id) {
      revokeAttachmentUrls(attachments);
      return;
    }
    state.pendingAttachments = attachments;
    renderAttachmentTray();
    dom.prompt.value = content;
    autosize();
    await sendMessage();
    if (worktree) toast(branch ? `Thread created on ${branch}` : 'Thread created on a new worktree', 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not create thread.', 'error');
  } finally {
    state.creating = false;
    setRunningUI();
  }
}

export function renderContextMeter() {
  const meter = dom.ctxMeter;
  if (!meter) return;
  const threadId = state.currentThreadId;
  const usage = threadId ? state.threadUsage.get(threadId) : null;
  const used = Number(usage?.contextUsed) || 0;
  const total = Number(usage?.totalTokens) || 0;
  if (!usage || (used <= 0 && total <= 0)) {
    meter.hidden = true;
    meter.classList.remove('is-warn', 'is-danger', 'is-tokens');
    return;
  }

  const size = Number(usage.contextSize) || 0;
  let pct = 0;
  let label;
  if (size > 0) {
    pct = Math.max(0, Math.min(100, (used / size) * 100));
    label = `${formatCompact(used)} / ${formatCompact(size)}`;
    meter.classList.remove('is-tokens');
  } else {
    label = `${formatCompact(total || used)} tok`;
    meter.classList.add('is-tokens');
  }

  meter.hidden = false;
  if (dom.ctxText) dom.ctxText.textContent = label;
  if (dom.ctxFill) dom.ctxFill.style.width = `${pct.toFixed(1)}%`;
  meter.classList.toggle('is-warn', pct >= 70 && pct < 90);
  meter.classList.toggle('is-danger', pct >= 90);

  const parts = [];
  if (size > 0) parts.push(`Context ${formatCompact(used)} / ${formatCompact(size)} (${Math.round(pct)}%)`);
  else parts.push(`Context ${formatCompact(used)} of unknown size`);
  if (total > 0) parts.push(`${formatCompact(total)} tokens total`);
  if (usage.costUsd > 0) parts.push(formatCost(usage.costUsd));
  parts.push('Click for usage');
  meter.title = parts.join(' · ');
}
