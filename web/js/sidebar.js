/* acp-connector web UI — sidebar module. Native ES module, zero build step. */
import { LAST_CWD_KEY, PROVIDER_ORDER, SIDEBAR_KEY, basename, clampPercent, dom, el, firstSelection, formatCompact, formatCost, providerLabel, pruneThreadState, readStored, relativeTime, state, svgIcon, toast, truthyStatus, writeStored } from './state.js';
import { api, closeThreadStream, combinedUsage, normalizeProjects, normalizeThread, normalizeThreads, openThreadStream, pick, preferCasedPath, projectsFromThreads, quotaMeterEntries, quotaMeterTitle, shortQuotaLabel, sumUsageBuckets } from './api.js';
import { runningSubagentsFor } from './timeline.js';
import { refreshAttention } from './notify.js';
import { clearThread, isThreadRunning, loadModels, modelsWantedByHealth, renderEmptyState, renderThreadMeta, resetModelsRetry, selectThread, setRunningUI } from './main.js';

export function fillProviderSelect(select, preferred) {
  select.replaceChildren();
  const providers = [...new Set(state.models.map((model) => model.provider))];
  if (!providers.length) providers.push('acp');
  for (const provider of providers) {
    const option = el('option', '', providerLabel(provider));
    option.value = provider;
    select.appendChild(option);
  }
  select.value = providers.includes(preferred) ? preferred : providers[0];
}

export function fillModalModels() {
  const provider = dom.ntProvider.value || state.selection.provider || firstSelection().provider;
  const models = state.models.filter((model) => model.provider === provider);
  dom.ntModel.replaceChildren();
  if (!models.length) {
    const option = el('option', '', 'No models');
    option.value = '';
    dom.ntModel.appendChild(option);
    return;
  }
  for (const model of models) {
    const option = el('option', '', model.label);
    option.value = model.id;
    dom.ntModel.appendChild(option);
  }
  const preferredId = state.selection.model;
  if (preferredId && models.some((model) => model.id === preferredId)) dom.ntModel.value = preferredId;
}

/* ---------------------------------------------------------------- health */

export function renderProviderChips(providers) {
  dom.providerChips.replaceChildren();
  if (!providers) return;

  const entries = [];
  if (Array.isArray(providers)) {
    for (const item of providers) {
      if (typeof item === 'string') entries.push([item, true]);
      else if (item && typeof item === 'object') {
        entries.push([item.name || item.provider || item.id || 'provider', truthyStatus(item)]);
      }
    }
  } else if (typeof providers === 'object') {
    for (const [name, value] of Object.entries(providers)) entries.push([name, truthyStatus(value)]);
  }

  for (const [name, ok] of entries.sort((a, b) => {
    const ai = PROVIDER_ORDER.indexOf(a[0].toLowerCase());
    const bi = PROVIDER_ORDER.indexOf(b[0].toLowerCase());
    return (ai < 0 ? 99 : ai) - (bi < 0 ? 99 : bi);
  })) {
    const chip = el('span', `chip ${ok ? 'is-ok' : 'is-bad'}`, providerLabel(name));
    chip.title = ok ? `${name}: ready` : `${name}: unavailable`;
    dom.providerChips.appendChild(chip);
  }
}

export function setConn(kind, label) {
  if (!dom.connState) return;
  dom.connState.className = `conn is-${kind}`;
  const text = dom.connState.querySelector('.conn-text');
  if (text) text.textContent = label;
}

export function renderHealth(health) {
  const number = Number(pick(health || {}, 'rssMB', 'rss_mb', 'rss'));
  if (Number.isFinite(number) && number > 0) {
    const value = number >= 100 ? Math.round(number) : number.toFixed(1);
    dom.rssText.textContent = `RSS ${value} MB`;
    dom.rssBadge.classList.remove('is-warn', 'is-bad', 'is-muted');
    if (number >= 300) dom.rssBadge.classList.add('is-bad');
    else if (number >= 120) dom.rssBadge.classList.add('is-warn');
    dom.rssBadge.title = `Server resident memory: ${value} MB`;
  } else {
    dom.rssText.textContent = 'RSS —';
    dom.rssBadge.classList.remove('is-warn', 'is-bad');
    dom.rssBadge.classList.add('is-muted');
  }

  if (health && health.ok === false) {
    dom.rssBadge.classList.remove('is-muted');
    dom.rssBadge.classList.add('is-bad');
    dom.rssBadge.title = 'Daemon reports an unhealthy state';
  }
  renderProviderChips(health?.providers);
}

export function renderHealthFailure(err) {
  dom.rssText.textContent = err && err.status === 401 ? 'RSS auth' : 'RSS —';
  dom.rssBadge.classList.remove('is-warn', 'is-muted');
  dom.rssBadge.classList.add('is-bad');
  dom.rssBadge.title = err?.message || 'Server unreachable';
  dom.providerChips.replaceChildren();
}

export async function loadHealth() {
  try {
    const health = await api('/api/health');
    state.health = health;
    renderHealth(health);
    if (!state.esOpen) setConn('live', 'online');
    if (modelsWantedByHealth(health)) {
      resetModelsRetry();
      loadModels();
    }
  } catch (err) {
    state.health = null;
    renderHealthFailure(err);
    if (!state.esOpen) {
      if (err?.status === 401) setConn('auth', 'auth required');
      else setConn('offline', 'offline');
    }
  }
}

/* ---------------------------------------------------------------- models */

export function threadGroups(list = state.threads) {
  const groups = new Map();
  for (const thread of list) {
    const path = String(thread.cwd || '').replace(/\/+$/, '');
    const key = path.toLowerCase();
    let group = groups.get(key);
    if (!group) {
      group = { path, threads: [] };
      groups.set(key, group);
    } else if (path) {
      group.path = preferCasedPath(group.path, path);
    }
    group.threads.push(thread);
  }
  return [...groups.values()].map(({ path, threads }) => {
    const key = path.toLowerCase();
    const known = state.projects.find((project) => project.path.toLowerCase() === key);
    return [path ? (known?.name || basename(path) || path) : 'No project', threads];
  });
}

export function threadRow(thread) {
  /* A blocked question is part of the turn's status, not a separate flag:
     showing "running" while the agent waits on the user hides the one state
     that actually needs a human. */
  const needsInput = state.pendingQuestions.has(thread.id);
  const running = !needsInput && (isThreadRunning(thread.id) || thread.status === 'running');
  const subRunning = !needsInput && !running && runningSubagentsFor(thread.id).length > 0;
  const isError = !needsInput && !running && !subRunning && thread.status === 'error';
  const row = el('li', `thread-row${thread.id === state.currentThreadId ? ' is-active' : ''}${needsInput ? ' is-attention' : ''}${running || subRunning ? ' is-running' : ''}${isError ? ' is-error' : ''}${thread.resolved ? ' is-resolved' : ''}`);
  const open = el('div', 'thread-open');
  open.dataset.id = thread.id;
  open.setAttribute('role', 'button');
  open.setAttribute('tabindex', '0');
  open.title = thread.cwd ? `Double-click to rename · ${thread.cwd}` : 'Double-click to rename';

  const top = el('div', 'thread-top');
  if (needsInput) {
    const state = el('span', 'thread-state is-attention', 'input');
    state.title = 'Waiting for your answer';
    top.appendChild(state);
  } else if (running || subRunning) {
    const state = el('span', `thread-state${running ? ' is-running' : ' is-subagent'}`, running ? 'running' : 'agents');
    state.title = running ? 'Streaming' : 'Subagent running';
    top.appendChild(state);
  } else if (isError) {
    const state = el('span', 'thread-state is-error', 'failed');
    state.title = 'Last turn failed';
    top.appendChild(state);
  } else if (thread.resolved) {
    const doneMark = svgIcon('check', 'ic resolved-mark');
    doneMark.setAttribute('title', 'Resolved');
    top.appendChild(doneMark);
  }
  top.appendChild(el('span', 'thread-title', thread.title));
  const stamp = thread.resolved ? (thread.resolvedAt || thread.updatedAt) : thread.updatedAt;
  if (stamp) top.appendChild(el('span', 'thread-time', relativeTime(stamp)));
  open.appendChild(top);
  row.appendChild(open);

  const menuBtn = el('button', 'thread-menu-btn', '⋯');
  menuBtn.type = 'button';
  menuBtn.dataset.menuId = thread.id;
  menuBtn.title = `Actions for ${thread.title}`;
  menuBtn.setAttribute('aria-label', `Actions for ${thread.title}`);
  menuBtn.setAttribute('aria-haspopup', 'menu');
  row.appendChild(menuBtn);
  return row;
}

let threadMenuEl = null;
let threadMenuDismiss = null;

export function closeThreadMenu() {
  if (threadMenuEl) {
    threadMenuEl.remove();
    threadMenuEl = null;
  }
  if (threadMenuDismiss) {
    document.removeEventListener('click', threadMenuDismiss);
    threadMenuDismiss = null;
  }
}

/* One small row menu keeps single-line thread rows free of action clutter.
   Rename/delete/resolve stay keyboard reachable from the ⋯ button. */
export function openThreadMenu(id, anchor) {
  const thread = state.threads.find((item) => item.id === id);
  if (!thread) return;
  closeThreadMenu();

  const menu = el('div', 'thread-menu');
  menu.setAttribute('role', 'menu');
  menu.setAttribute('aria-label', `Actions for ${thread.title}`);

  const addItem = (label, kind, handler) => {
    const item = el('button', `thread-menu-item${kind ? ` ${kind}` : ''}`, label);
    item.type = 'button';
    item.setAttribute('role', 'menuitem');
    item.addEventListener('click', (event) => {
      event.preventDefault();
      event.stopPropagation();
      closeThreadMenu();
      handler();
    });
    menu.appendChild(item);
    return item;
  };

  addItem('Rename', '', () => startSidebarRename(id));
  addItem(thread.resolved ? 'Reopen' : 'Resolve', '', () => toggleResolveThread(id));
  addItem('Delete', 'is-danger', () => deleteThread(id));
  document.body.appendChild(menu);

  try {
    const rect = anchor?.getBoundingClientRect?.();
    const width = 168;
    const height = 118;
    const left = Math.max(8, Math.min((rect?.right || 220) - width, (window.innerWidth || 1000) - width - 8));
    const top = Math.max(8, Math.min((rect?.top || 40) + 4, (window.innerHeight || 800) - height - 8));
    menu.style.left = `${left}px`;
    menu.style.top = `${top}px`;
  } catch { /* fixed fallback position */ }

  threadMenuEl = menu;
  menu.querySelector('.thread-menu-item')?.focus();
  threadMenuDismiss = () => closeThreadMenu();
  setTimeout(() => {
    if (threadMenuEl === menu) document.addEventListener('click', threadMenuDismiss);
  }, 0);
}

export function renderThreads() {
  /* A background refresh (SSE, poll) must not clobber an in-progress inline
     rename; the rename's own finish path removes the input and re-renders. */
  closeThreadMenu();
  if (dom.threadList?.querySelector('.thread-rename')) return;
  dom.threadList.replaceChildren();
  let activeRow = null;

  const activeThreads = state.threads.filter((thread) => !thread.resolved);
  const resolvedThreads = state.threads
    .filter((thread) => thread.resolved)
    .sort((a, b) => (b.resolvedAt || b.updatedAt) - (a.resolvedAt || a.updatedAt));

  for (const [name, threads] of threadGroups(activeThreads)) {
    const head = el('li', 'thread-group-head');
    head.setAttribute('role', 'presentation');
    const folder = el('span', 'folder', name);
    folder.title = threads[0]?.cwd || name;
    head.appendChild(folder);
    dom.threadList.appendChild(head);

    for (const thread of threads) {
      const row = threadRow(thread);
      if (thread.id === state.currentThreadId) activeRow = row;
      dom.threadList.appendChild(row);
    }
  }

  if (resolvedThreads.length > 0) {
    const expanded = state.showResolved;

    const head = el('li', 'thread-resolved-head');
    head.setAttribute('role', 'presentation');
    const toggle = el('button', `resolved-toggle${expanded ? ' is-open' : ''}`);
    toggle.type = 'button';
    toggle.setAttribute('aria-expanded', expanded ? 'true' : 'false');
    toggle.appendChild(svgIcon('chevron', 'ic resolved-chev'));
    toggle.appendChild(el('span', 'resolved-label', 'Resolved'));
    head.appendChild(toggle);
    dom.threadList.appendChild(head);

    if (expanded) {
      for (const thread of resolvedThreads) {
        const row = threadRow(thread);
        if (thread.id === state.currentThreadId) activeRow = row;
        dom.threadList.appendChild(row);
      }
    }
  }

  dom.threadEmpty.hidden = state.threads.length > 0;
  if (dom.threadCount) {
    dom.threadCount.textContent = activeThreads.length
      ? String(activeThreads.length)
      : (state.threads.length ? '0' : '');
  }
  if (activeRow) {
    try { activeRow.scrollIntoView({ block: 'nearest' }); } catch { /* ignore */ }
  }
}

export function syncRunningFromList() {
  const listed = new Set(state.threads.map((thread) => thread.id));
  for (const thread of state.threads) {
    /* The list carries live prompts, so a reload (or another tab answering)
       reconciles "needs input" without replaying old SSE events. */
    if (thread.pendingQuestion) state.pendingQuestions.set(thread.id, thread.pendingQuestion);
    else if (thread.status !== 'running') state.pendingQuestions.delete(thread.id);
    if (thread.status === 'running') {
      state.runningThreads.add(thread.id);
      /* Reattach background streams after a reload: a question may arrive in
         any running thread, not just the one on screen. */
      if (thread.id !== state.currentThreadId && !state.streams.has(thread.id)) {
        openThreadStream(thread.id);
      }
    } else if (!state.liveTurns.has(thread.id)) {
      state.runningThreads.delete(thread.id);
    }
  }
  for (const id of [...state.streams.keys()]) {
    if (id === state.currentThreadId || state.subagentStreams.has(id)) continue;
    if (!listed.has(id)) closeThreadStream(id);
  }
  for (const id of [...state.runningThreads]) {
    if (!listed.has(id) && !state.streams.has(id)) state.runningThreads.delete(id);
  }
  const current = state.currentThread;
  if (current) {
    const row = state.threads.find((thread) => thread.id === current.id);
    if (row) {
      if (row.title && row.title !== current.title) {
        current.title = row.title;
        renderThreadMeta();
      }
      if (row.resolved !== current.resolved) {
        current.resolved = row.resolved;
        current.resolvedAt = row.resolvedAt;
        renderThreadMeta();
      }
      current.status = isThreadRunning(current.id) ? 'running' : row.status;
    }
  }
  if (state.currentThreadId) setRunningUI();
  refreshAttention();
}

export async function loadThreads() {
  try {
    const raw = await api('/api/threads');
    state.threads = normalizeThreads(raw);
    syncRunningFromList();
    if (!state.projectsLoaded) state.projects = projectsFromThreads();
    renderThreads();
  } catch {
    /* the connection badge already reflects trouble */
  }
}

export async function loadProjects() {
  let projects = [];
  try {
    projects = normalizeProjects(await api('/api/projects'));
    state.projectsLoaded = projects.length > 0;
  } catch {
    state.projectsLoaded = false;
  }
  if (!projects.length) projects = projectsFromThreads();
  projects.sort((a, b) => Number(b.recent) - Number(a.recent));
  state.projects = projects;
  renderProjectSurfaces();
}

export function renderProjectSurfaces() {
  if (dom.newThreadDialog?.open) renderProjectPicker();
  if (!state.currentThreadId) renderEmptyState();
}

/* ------------------------------------------------------ slash command palette */

export async function toggleResolveThread(id) {
  if (!id) return;
  const existing = state.threads.find((item) => item.id === id)
    || (state.currentThread?.id === id ? state.currentThread : null);
  if (!existing) return;
  const next = !existing.resolved;
  try {
    const raw = await api(`/api/threads/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: { resolved: next },
    });
    const updated = normalizeThread(raw?.thread || raw) || {
      ...existing,
      resolved: next,
      resolvedAt: next ? Date.now() : 0,
    };
    const row = state.threads.find((item) => item.id === id);
    if (row) {
      row.resolved = updated.resolved;
      row.resolvedAt = updated.resolvedAt;
      row.updatedAt = updated.updatedAt || row.updatedAt;
    }
    if (state.currentThread && state.currentThread.id === id) {
      state.currentThread.resolved = updated.resolved;
      state.currentThread.resolvedAt = updated.resolvedAt;
      renderThreadMeta();
    }
    renderThreads();
    toast(next ? 'Thread marked resolved' : 'Thread reopened', 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not update thread.', 'error');
  }
}

export async function deleteThread(id) {
  const thread = state.threads.find((item) => item.id === id);
  const title = thread?.title || 'this thread';
  if (!window.confirm(`Delete "${title}"? This cannot be undone.`)) return;
  try {
    await api(`/api/threads/${encodeURIComponent(id)}`, { method: 'DELETE' });
    state.threads = state.threads.filter((item) => item.id !== id);
    pruneThreadState(id);
    refreshAttention();
    renderThreads();
    if (state.currentThreadId === id) clearThread();
    toast('Thread deleted');
  } catch (err) {
    toast(err.message || 'Could not delete thread.', 'error');
  }
}

/* ---------------------------------------------------------- thread detail */

export function titleFromResponse(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return '';
  const inner = raw.data && typeof raw.data === 'object' && !Array.isArray(raw.data) ? raw.data : null;
  const thread = raw.thread || (inner && inner.thread) || null;
  return String(pick(raw, 'title') || (thread && pick(thread, 'title')) || (inner && pick(inner, 'title')) || '').trim();
}

export function threadIdFromResponse(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return '';
  const inner = raw.data && typeof raw.data === 'object' && !Array.isArray(raw.data) ? raw.data : null;
  const thread = raw.thread || (inner && inner.thread) || inner || raw;
  return String(pick(thread, 'id', 'threadId') || pick(raw, 'threadId', 'id') || '').trim();
}

export function applyThreadTitle(id, rawTitle) {
  const title = typeof rawTitle === 'string' ? rawTitle.trim() : '';
  if (!id || !title) return;
  const listed = state.threads.find((thread) => thread.id === id);
  if (listed) listed.title = title;
  if (state.currentThread && state.currentThread.id === id) state.currentThread.title = title;
  renderThreads();
  if (state.currentThreadId === id) renderThreadMeta();
}

export async function renameThread(id, rawTitle) {
  const title = String(rawTitle || '').trim().slice(0, 160);
  if (!id || !title) return false;
  const previous = state.threads.find((thread) => thread.id === id)?.title || '';
  if (previous === title) return true;
  applyThreadTitle(id, title);
  try {
    const raw = await api(`/api/threads/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: { title },
    });
    const next = pick(raw?.thread || raw || {}, 'title');
    if (next) applyThreadTitle(id, next);
    return true;
  } catch (err) {
    if (previous) applyThreadTitle(id, previous);
    toast(err.message || 'Could not rename thread.', 'error');
    return false;
  }
}

export function startSidebarRename(id) {
  const thread = state.threads.find((item) => item.id === id);
  if (!thread) return;
  const row = [...dom.threadList.querySelectorAll('.thread-row')]
    .find((item) => item.querySelector('.thread-open')?.dataset.id === id);
  const titleEl = row?.querySelector('.thread-title');
  if (!row || !titleEl || row.querySelector('.thread-rename')) return;

  const input = el('input', 'thread-rename');
  input.value = thread.title;
  input.setAttribute('aria-label', 'Thread title');
  titleEl.replaceWith(input);
  input.focus();
  input.select();

  let done = false;
  const finish = async (commit) => {
    if (done) return;
    done = true;
    const value = input.value.trim();
    input.remove();
    if (commit && value && value !== thread.title) await renameThread(id, value);
    else renderThreads();
  };
  input.addEventListener('click', (event) => event.stopPropagation());
  input.addEventListener('dblclick', (event) => event.stopPropagation());
  input.addEventListener('keydown', (event) => {
    event.stopPropagation();
    if (event.key === 'Enter') { event.preventDefault(); finish(true); }
    else if (event.key === 'Escape') { event.preventDefault(); finish(false); }
  });
  input.addEventListener('blur', () => finish(true));
}

export function projectCard(project, onPick) {
  const card = el('button', 'project-card');
  card.type = 'button';
  card.title = project.path;
  const top = el('div', 'pc-top');
  top.appendChild(el('span', 'pc-icon', (project.name || '?').slice(0, 1).toUpperCase()));
  top.appendChild(el('span', 'pc-name', project.name || project.path));
  if (project.isGit) top.appendChild(el('span', 'pc-badge', 'git'));
  card.appendChild(top);
  card.appendChild(el('span', 'pc-path', project.path));
  card.addEventListener('click', () => onPick(project.path));
  return card;
}

export function showFormError(message) {
  dom.ntError.textContent = message;
  dom.ntError.hidden = !message;
}

export function toggleBranchField() {
  const enabled = dom.ntWorktree.checked;
  dom.ntBranchField.hidden = !enabled;
  dom.ntBranch.disabled = !enabled;
  if (!enabled) dom.ntBranch.value = '';
}

export function syncProjectSelection() {
  if (!dom.ntProjects) return;
  const current = (dom.ntCwd.value || '').trim().replace(/\/+$/, '').toLowerCase();
  for (const card of dom.ntProjects.children) {
    card.classList.toggle('is-selected', (card.dataset.path || '').toLowerCase() === current);
  }
}

export function renderProjectPicker() {
  if (!dom.ntProjects) return;
  dom.ntProjects.replaceChildren();
  const projects = state.projects.slice(0, 8);
  if (dom.ntProjectsField) dom.ntProjectsField.hidden = projects.length === 0;

  const current = (dom.ntCwd.value || '').trim().replace(/\/+$/, '').toLowerCase();
  for (const project of projects) {
    const card = projectCard(project, (path) => {
      dom.ntCwd.value = path;
      syncProjectSelection();
      dom.ntCwd.focus();
    });
    card.dataset.path = project.path;
    if (project.path.toLowerCase() === current) card.classList.add('is-selected');
    dom.ntProjects.appendChild(card);
  }
}

export async function pickFolder() {
  if (!dom.browseCwdBtn) return;
  const label = dom.browseCwdBtn.querySelector('span');
  dom.browseCwdBtn.disabled = true;
  if (label) label.textContent = 'Opening…';
  try {
    const data = await api('/api/pick-folder', { method: 'POST' });
    if (data && typeof data === 'object' && !data.cancelled && data.path) {
      dom.ntCwd.value = String(data.path);
      syncProjectSelection();
    }
  } catch (err) {
    if (err?.status === 404 || err?.status === 501) {
      toast('Folder picker unavailable — type a path instead.', 'error');
    } else {
      toast(err.message || 'Could not open the folder picker.', 'error');
    }
  } finally {
    dom.browseCwdBtn.disabled = false;
    if (label) label.textContent = 'Browse…';
  }
}

export function openNewThread(prefill) {
  showFormError('');
  const startDir = typeof prefill === 'string' ? prefill.trim() : '';
  const defaultDir = startDir
    || state.currentThread?.cwd
    || readStored(LAST_CWD_KEY)
    || state.projects[0]?.path
    || '';
  dom.ntCwd.value = defaultDir;
  dom.ntWorktree.checked = false;
  dom.ntBranch.value = '';
  toggleBranchField();

  const preferred = state.selection.provider || firstSelection().provider;
  fillProviderSelect(dom.ntProvider, preferred);
  fillModalModels();
  renderProjectPicker();
  syncProjectSelection();

  if (!dom.newThreadDialog.open) dom.newThreadDialog.showModal();
  setTimeout(() => {
    try { dom.ntCwd.focus(); dom.ntCwd.select(); } catch { /* ignore */ }
  }, 40);
}

export function closeNewThread() {
  if (dom.newThreadDialog.open) dom.newThreadDialog.close();
}

export async function quickCreate(cwd) {
  const path = String(cwd || '').trim().replace(/\/+$/, '');
  if (!path || state.creating) return;
  let selection = state.selection;
  if (!selection.provider || !selection.model) selection = firstSelection();

  state.creating = true;
  try {
    const raw = await api('/api/threads', {
      method: 'POST',
      body: { title: '', cwd: path, provider: selection.provider, model: selection.model },
    });
    const id = threadIdFromResponse(raw);
    if (!id) throw new Error('Server did not return a thread id.');
    writeStored(LAST_CWD_KEY, path);
    await loadThreads();
    await selectThread(id);
  } catch (err) {
    toast(err.message || 'Could not create thread.', 'error');
  } finally {
    state.creating = false;
  }
}

export async function createThread(event) {
  event.preventDefault();
  showFormError('');

  const cwd = dom.ntCwd.value.trim();
  const provider = dom.ntProvider.value;
  const model = dom.ntModel.value;
  const worktree = dom.ntWorktree.checked;
  const branch = dom.ntBranch.value.trim();

  if (!cwd) return showFormError('Working directory is required.');
  if (!provider || !model) return showFormError('Choose a provider and model.');
  if (worktree && branch && !/^[\w./-]+$/.test(branch)) {
    return showFormError('Branch names may only contain letters, numbers, ., _, - and /.');
  }

  // An empty title lets the backend auto-name the thread from the first message.
  const payload = { title: '', cwd, provider, model, createWorktree: worktree };
  if (worktree && branch) payload.branch = branch;

  const button = dom.createThreadBtn;
  const original = button.textContent;
  button.disabled = true;
  button.textContent = 'Creating…';

  try {
    const raw = await api('/api/threads', { method: 'POST', body: payload });
    const id = threadIdFromResponse(raw);
    if (!id) throw new Error('Server did not return a thread id.');

    writeStored(LAST_CWD_KEY, cwd);
    closeNewThread();
    await loadThreads();
    await selectThread(id);
    toast(worktree ? `Thread created on ${branch || 'a new worktree'}` : 'Thread created');
  } catch (err) {
    showFormError(err.message || 'Could not create thread.');
  } finally {
    button.disabled = false;
    button.textContent = original;
  }
}

/* ------------------------------------------------------------------- diff */

export function renderUsageBadge() {
  const button = dom.usageBtn;
  const text = dom.usageBadgeText;
  if (!button || !text) return;

  const summary = state.usageSummary;
  if (!summary) {
    text.textContent = 'Usage';
    button.classList.remove('is-warn', 'is-danger');
    button.title = 'Usage';
    return;
  }

  const today = combinedUsage('today') || sumUsageBuckets([]);
  const tokens = today.totalTokens;

  if (tokens > 0) text.textContent = `${formatCompact(tokens)} today`;
  else text.textContent = 'Usage';

  button.classList.remove('is-warn', 'is-danger');

  const parts = [
    `${tokens.toLocaleString()} tokens today`,
    `${formatCost(today.costUsd)} today`,
  ];
  if (today.turns) parts.push(`${today.turns} turn${today.turns === 1 ? '' : 's'}`);
  parts.push('Click for usage');
  button.title = parts.join(' · ');
}

export function quotaProviderLabel(entry) {
  const provider = String(entry?.provider || '').toLowerCase();
  if (provider === 'acp') return 'Google';
  if (provider === 'opencode') return 'OpenCode';
  return providerLabel(provider) || entry?.plan || 'Quota';
}

/* Pick at most 1 tightest quota entry per provider for the sidebar footer:
   prefer live window entries (lowest remaining %) over tier-only entries. */
export function selectPrimaryQuotaMeters(entries) {
  const byProvider = new Map();
  for (const entry of entries) {
    const key = String(entry.provider || entry.plan || entry.label || '');
    const prev = byProvider.get(key);
    if (!prev) {
      byProvider.set(key, entry);
      continue;
    }
    if (prev.kind !== 'window' && entry.kind === 'window') {
      byProvider.set(key, entry);
    } else if (prev.kind === 'window' && entry.kind === 'window' && entry.remaining < prev.remaining) {
      byProvider.set(key, entry);
    }
  }
  const picked = [...byProvider.values()];
  if (picked.length <= 2) return picked;
  picked.sort((a, b) => a.remaining - b.remaining);
  return picked.slice(0, 2);
}

/* Compact provider-labeled quota chips in the sidebar footer. Hidden unless a
   provider reported live quota windows or an observed tier. Clicking opens the drawer. */
export function renderQuotaMeters() {
  const button = dom.quotaMeters;
  const list = dom.quotaMeterList;
  if (!button || !list) return;

  const entries = quotaMeterEntries(state.usageSummary);
  if (!entries.length) {
    button.hidden = true;
    list.replaceChildren();
    button.classList.remove('is-warn', 'is-danger');
    button.title = 'Subscription quota — click for usage';
    return;
  }

  let severity = '';
  for (const entry of entries) {
    if (entry.state === 'danger') severity = 'danger';
    else if (entry.state === 'warn' && severity !== 'danger') severity = 'warn';
  }

  const visible = selectPrimaryQuotaMeters(entries);
  const nodes = [];
  for (const entry of visible) {
    const statusClass = entry.state === 'danger' ? 'is-crit' : (entry.state === 'warn' ? 'is-warn' : 'is-ok');
    const chip = el('span', `quota-chip ${statusClass}`);
    chip.title = quotaMeterTitle(entry);
    chip.appendChild(el('span', 'quota-chip-name', quotaProviderLabel(entry)));
    if (entry.kind === 'tier') {
      chip.classList.add('is-tier');
      chip.appendChild(el('span', 'quota-chip-val', entry.plan || shortQuotaLabel(entry.label)));
    } else {
      const pct = Math.round(clampPercent(entry.remaining));
      chip.appendChild(el('span', 'quota-chip-val', `${pct}%`));
    }
    nodes.push(chip);
  }

  list.replaceChildren(...nodes);
  button.hidden = false;
  button.classList.toggle('is-warn', severity === 'warn');
  button.classList.toggle('is-danger', severity === 'danger');
  button.title = entries.map(quotaMeterTitle).join(' · ');
}

export function openSidebar() {
  dom.sidebar.classList.add('is-open');
  dom.sidebar.inert = false;
  dom.sidebar.setAttribute('aria-hidden', 'false');
  dom.scrim.hidden = false;
  requestAnimationFrame(() => dom.scrim.classList.add('is-open'));
  dom.menuBtn.setAttribute('aria-expanded', 'true');
}

export function closeSidebar() {
  if (!dom.sidebar.classList.contains('is-open')) return;
  dom.sidebar.classList.remove('is-open');
  dom.scrim.classList.remove('is-open');
  dom.menuBtn.setAttribute('aria-expanded', 'false');
  setTimeout(() => {
    if (!dom.sidebar.classList.contains('is-open')) dom.scrim.hidden = true;
  }, 220);
}

/* Desktop collapse: the sidebar leaves the grid and the reading column keeps
   its measure. Persisted so a reload lands in the same working shape. */
export function applySidebarState() {
  const collapsed = Boolean(state.sidebarCollapsed);
  dom.app?.classList.toggle('is-sidebar-collapsed', collapsed);
  if (dom.sidebar) {
    dom.sidebar.inert = collapsed;
    dom.sidebar.setAttribute('aria-hidden', collapsed ? 'true' : 'false');
  }
  const label = collapsed ? 'Expand sidebar (⌘B)' : 'Collapse sidebar (⌘B)';
  for (const button of [dom.sidebarToggleBtn, dom.sidebarCollapseBtn]) {
    if (!button) continue;
    button.title = label;
    button.setAttribute('aria-label', label);
    button.setAttribute('aria-expanded', String(!collapsed));
  }
}

export function toggleSidebarCollapsed(force) {
  state.sidebarCollapsed = force === undefined ? !state.sidebarCollapsed : Boolean(force);
  writeStored(SIDEBAR_KEY, state.sidebarCollapsed ? '1' : '');
  applySidebarState();
}

export function isMobileViewport() {
  return (Number(window.innerWidth) || 0) <= 768;
}

/* The topbar/menu affordance is one button for both shapes: it collapses on
   desktop and slides the overlay drawer on mobile. */
export function toggleSidebar() {
  if (isMobileViewport()) {
    if (dom.sidebar?.classList.contains('is-open')) closeSidebar();
    else openSidebar();
    return;
  }
  toggleSidebarCollapsed();
}
