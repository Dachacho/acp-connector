/* acp-connector web UI — sidebar module. Native ES module, zero build step. */
import { NEW_THREAD_HINT, PROVIDER_ORDER, SIDEBAR_KEY, basename, dom, el, providerLabel, pruneThreadState, readStored, relativeTime, state, svgIcon, toast, truthyStatus, writeStored } from './state.js';
import { api } from './api.js';
import { closeThreadStream, openThreadStream } from './streams.js';
import { normalizeProjects, normalizeThread, normalizeThreads, pick, preferCasedPath, projectsFromThreads } from './normalize.js';
import { quotaMeterEntries, quotaMeterTitle, quotaMeterValue, shortQuotaLabel } from './usage.js';
import { runningSubagentsFor } from './subagents.js';
import { refreshAttention } from './notify.js';
import { clearThread, isThreadRunning, loadModels, modelsWantedByHealth, renderEmptyState, renderThreadMeta, resetModelsRetry, setRunningUI } from './main.js';

/* The shortcut hint lives next to the New button; fill it from the shared
   hint constant so Mac and other platforms never drift apart. Cached by
   cacheDom when available, otherwise looked up directly. */
export function syncNewThreadHint() {
  const kbd = dom.newThreadKbd || document.getElementById?.('newThreadKbd') || null;
  if (!kbd) return null;
  kbd.textContent = NEW_THREAD_HINT;
  dom.newThreadKbd = kbd;
  return kbd;
}

let threadQuery = '';

export function syncSearchHint() {
  const kbd = dom.threadSearchKbd || document.getElementById?.('threadSearchKbd') || null;
  if (!kbd) return null;
  kbd.textContent = NEW_THREAD_HINT.startsWith('⌘') ? '⌘K' : 'Ctrl+K';
  dom.threadSearchKbd = kbd;
  return kbd;
}

export function filterThreads(list, query) {
  const needle = String(query ?? '').trim().toLowerCase();
  if (!needle) return list;
  if (!Array.isArray(list)) return [];
  return list.filter((thread) => {
    if (!thread) return false;
    return [thread.title, thread.cwd, thread.worktreeRepo, thread.worktreeBranch, thread.repo]
      .some((value) => String(value ?? '').toLowerCase().includes(needle));
  });
}

export function setThreadQuery(value) {
  threadQuery = String(value ?? '');
  const input = dom.threadSearch || document.getElementById?.('threadSearch') || null;
  if (input && input.value !== threadQuery) input.value = threadQuery;
  renderThreads();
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

const CONN_LABELS = {
  'stream live': 'Live',
  online: 'Live',
  connecting: 'Connecting…',
  reconnecting: 'Reconnecting…',
  offline: 'Offline',
  'no SSE': 'Offline',
  'auth required': 'Auth required',
};

let lastConnKind = '';

/* Connection state never adds chrome to the topbar: the overflow trigger
   tints amber/red when degraded, the popover spells it out, and a toast
   interrupts only a user who was already connected. */
export function setConn(kind, label) {
  const friendly = CONN_LABELS[label] || label;
  if (dom.settingsConnText) {
    dom.settingsConnText.textContent = friendly;
    dom.settingsConnText.className = `settings-conn-text is-${kind}`;
  }
  if (dom.settingsBtn) {
    dom.settingsBtn.classList.toggle('is-warn', kind === 'reconnecting');
    dom.settingsBtn.classList.toggle('is-danger', kind === 'offline' || kind === 'auth');
    const title = kind === 'live' ? 'Settings & status' : `Settings & status — ${friendly}`;
    dom.settingsBtn.title = title;
    dom.settingsBtn.setAttribute('aria-label', title);
  }
  if (lastConnKind === 'live' && (kind === 'reconnecting' || kind === 'offline' || kind === 'auth')) {
    toast(kind === 'reconnecting' ? 'Connection lost — reconnecting…' : `Connection lost — ${friendly.toLowerCase()}`, 'error');
  }
  lastConnKind = kind;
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
    /* Worktree threads belong to the repo they branched from, not to the
       throwaway worktree directory, so group by the recorded source repo. */
    const path = String(thread.worktreeRepo || thread.cwd || '').replace(/\/+$/, '');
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
  if (thread.resolved && !needsInput && !running && !subRunning && !isError) {
    const doneMark = svgIcon('check', 'ic resolved-mark');
    doneMark.setAttribute('title', 'Resolved');
    top.appendChild(doneMark);
  } else {
    /* One dot carries live state only. Idle rows stay dotless so the list reads
       as text; the word lives in the tooltip/aria label when a dot is shown. */
    const stateKind = needsInput ? 'attention'
      : (running || subRunning) ? 'running'
        : isError ? 'error'
          : '';
    if (stateKind) {
      const stateLabel = {
        attention: 'Waiting for your answer',
        running: subRunning ? 'Subagent running' : 'Streaming',
        error: 'Last turn failed',
      }[stateKind];
      const state = el('span', `thread-state is-${stateKind}`);
      state.title = stateLabel;
      if (stateKind === 'error') {
        state.setAttribute('aria-label', stateLabel);
        state.setAttribute('role', 'img');
      }
      top.appendChild(state);
    } else {
      /* Reserve the dot slot so idle titles keep the same left edge as rows
         that do show a live state marker. */
      const spacer = el('span', 'thread-state-spacer');
      spacer.setAttribute('aria-hidden', 'true');
      top.appendChild(spacer);
    }
  }
  top.appendChild(el('span', 'thread-title', thread.title));
  /* Time + worktree badge share one tail overlaying the title's right edge
     (see .thread-tail in style.css): hidden at rest on hover-capable screens
     so the title gets the full row width, shown on hover/focus/active, and
     always in flow on touch. */
  const tail = el('span', 'thread-tail');
  if (thread.worktreeBranch) {
    const badge = el('span', 'thread-worktree', thread.worktreeBranch);
    badge.title = `Git worktree · ${thread.worktreeBranch}${thread.worktreeRepo ? ` · ${thread.worktreeRepo}` : ''}`;
    tail.appendChild(badge);
  }
  const stamp = thread.resolved ? (thread.resolvedAt || thread.updatedAt) : thread.updatedAt;
  if (stamp) tail.appendChild(el('span', 'thread-time', relativeTime(stamp)));
  if (tail.childNodes.length) top.appendChild(tail);
  open.appendChild(top);
  row.appendChild(open);

  /* Row actions sit beside the thread and surface on hover/focus: resolve
     (or reopen) first, then the ⋯ menu for rename/delete. */
  const actions = el('div', 'thread-actions');
  if (!thread.parentId) {
    const resolved = Boolean(thread.resolved);
    const resolveBtn = el('button', `thread-action-btn thread-resolve-btn${resolved ? ' is-resolved' : ''}`);
    resolveBtn.type = 'button';
    resolveBtn.dataset.resolveId = thread.id;
    resolveBtn.title = resolved ? `Reopen ${thread.title}` : `Mark ${thread.title} resolved`;
    resolveBtn.setAttribute('aria-label', resolveBtn.title);
    resolveBtn.appendChild(svgIcon(resolved ? 'reopen' : 'check', 'ic'));
    actions.appendChild(resolveBtn);
  }

  const menuBtn = el('button', 'thread-action-btn thread-menu-btn', '⋯');
  menuBtn.type = 'button';
  menuBtn.dataset.menuId = thread.id;
  menuBtn.title = `Actions for ${thread.title}`;
  menuBtn.setAttribute('aria-label', `Actions for ${thread.title}`);
  menuBtn.setAttribute('aria-haspopup', 'menu');
  actions.appendChild(menuBtn);
  row.appendChild(actions);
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
   Rename/delete stay keyboard reachable from the ⋯ button; resolve has its
   own row action next to the thread. */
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
  addItem('Delete', 'is-danger', () => deleteThread(id));
  document.body.appendChild(menu);

  try {
    const rect = anchor?.getBoundingClientRect?.();
    const width = 168;
    const height = 82;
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
  syncNewThreadHint();
  syncSearchHint();
  /* A background refresh (SSE, poll) must not clobber an in-progress inline
     rename; the rename's own finish path removes the input and re-renders. */
  closeThreadMenu();
  if (dom.threadList?.querySelector('.thread-rename') || dom.resolvedList?.querySelector('.thread-rename')) return;
  dom.threadList.replaceChildren();
  dom.resolvedList?.replaceChildren();
  let activeRow = null;

  /* One flat Recents list, as in the reference: the active threads in server
     order (most recently updated first) with no repo headings between them. */
  const activeThreads = filterThreads(state.threads.filter((thread) => !thread.resolved), threadQuery);
  const resolvedThreads = filterThreads(state.threads
    .filter((thread) => thread.resolved)
    .sort((a, b) => (b.resolvedAt || b.updatedAt) - (a.resolvedAt || a.updatedAt)), threadQuery);

  for (const thread of activeThreads) {
    const row = threadRow(thread);
    if (thread.id === state.currentThreadId) activeRow = row;
    dom.threadList.appendChild(row);
  }

  /* Expanded resolved rows pop up in their own scroll area directly above
     the Resolved toggle, capped at half the sidebar height (see
     .thread-resolved-list): the toggle stays pinned at the bottom of the
     sidebar whether it is collapsed or popped up, and the active list stays
     visible above. */
  const expanded = state.showResolved;
  if (expanded) {
    const resolvedTarget = dom.resolvedList || dom.threadList;
    for (const thread of resolvedThreads) {
      const row = threadRow(thread);
      if (thread.id === state.currentThreadId) activeRow = row;
      resolvedTarget.appendChild(row);
    }
  }

  const trimmedQuery = threadQuery.trim();
  if (trimmedQuery) {
    const matchCount = activeThreads.length + resolvedThreads.length;
    dom.threadEmpty.hidden = matchCount > 0;
    if (matchCount === 0) dom.threadEmpty.textContent = `No threads match "${trimmedQuery}".`;
  } else {
    dom.threadEmpty.hidden = state.threads.length > 0;
    dom.threadEmpty.textContent = 'No threads yet. Create one to start.';
  }
  /* The one resolved counter: plain text inside the Resolved toggle pinned
     to the bottom of the sidebar, outside the active scroll area. No
     pill/badge, and no second tally in the Recents label. */
  if (dom.resolvedFoot || dom.resolvedPop) {
    const count = resolvedThreads.length;
    if (dom.resolvedPop) dom.resolvedPop.hidden = !(expanded && count > 0);
    if (dom.resolvedFoot) {
      dom.resolvedFoot.hidden = count === 0;
      dom.resolvedFoot.replaceChildren();
      if (count > 0) {
        const toggle = el('button', `resolved-toggle${expanded ? ' is-open' : ''}`);
        toggle.type = 'button';
        toggle.setAttribute('aria-expanded', expanded ? 'true' : 'false');
        toggle.title = `${count} resolved ${count === 1 ? 'thread' : 'threads'}`;
        toggle.appendChild(svgIcon('chevron', 'ic resolved-chev'));
        toggle.appendChild(el('span', 'resolved-label', `Resolved threads (${count})`));
        dom.resolvedFoot.appendChild(toggle);
      }
    }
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
  if (!state.currentThreadId && !state.drafting) renderEmptyState();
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
  const warning = thread?.worktreeBranch ? ' A clean worktree will also be removed. Worktrees with local files or changes will be kept.' : '';
  if (!window.confirm(`Delete "${title}"?${warning} This cannot be undone.`)) return;
  try {
    const result = await api(`/api/threads/${encodeURIComponent(id)}`, { method: 'DELETE' });
    state.threads = state.threads.filter((item) => item.id !== id);
    pruneThreadState(id);
    refreshAttention();
    renderThreads();
    if (state.currentThreadId === id) clearThread();
    if (result?.keptWorktrees?.length) window.alert('Thread deleted. Worktrees kept at\n' + result.keptWorktrees.join('\n'));
    else toast('Thread deleted');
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
  const row = [...(dom.threadList?.querySelectorAll('.thread-row') || []), ...(dom.resolvedList?.querySelectorAll('.thread-row') || [])]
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

export function tildePath(p) {
  return String(p || '').replace(/^\/(?:Users|home)\/[^/]+/, '~');
}

export function projectCard(project, onPick) {
  const card = el('button', 'project-card');
  card.type = 'button';
  card.title = project.path;
  const main = el('span', 'pc-main');
  main.appendChild(el('span', 'pc-name', project.name || basename(project.path) || project.path));
  main.appendChild(el('span', 'pc-path', tildePath(project.path)));
  card.appendChild(main);
  /* Most recent activity across this project's threads, when known. */
  const key = String(project.path || '').replace(/\/+$/, '').toLowerCase();
  let latest = 0;
  for (const thread of state.threads || []) {
    const threadPath = String(thread.worktreeRepo || thread.cwd || '').replace(/\/+$/, '').toLowerCase();
    if (!key || threadPath !== key) continue;
    latest = Math.max(latest, Number(thread.updatedAt) || 0, Number(thread.createdAt) || 0);
  }
  if (latest) card.appendChild(el('span', 'pc-time', relativeTime(latest)));
  card.addEventListener('click', () => onPick(project.path));
  return card;
}

/* Native folder picker: fills `input` (when given) and returns the chosen path. */
export async function pickFolder(input, button) {
  const label = button?.querySelector('span');
  if (button) button.disabled = true;
  if (label) label.textContent = 'Opening…';
  try {
    const data = await api('/api/pick-folder', { method: 'POST' });
    if (data && typeof data === 'object' && !data.cancelled && data.path) {
      const path = String(data.path);
      if (input) input.value = path;
      return path;
    }
  } catch (err) {
    if (err?.status === 404 || err?.status === 501) {
      toast('Folder picker unavailable — type a path instead.', 'error');
    } else {
      toast(err.message || 'Could not open the folder picker.', 'error');
    }
  } finally {
    if (button) button.disabled = false;
    if (label) label.textContent = 'Browse…';
  }
  return '';
}

/* ------------------------------------------------------------------- diff */

export function quotaProviderLabel(entry) {
  const provider = String(entry?.provider || '').toLowerCase();
  if (provider === 'acp') return 'ACP';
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

/* One quiet line pinned under the resolved toggle: provider name and
   remaining quota per provider. Hidden unless a provider reported live
   quota windows or an observed tier. Clicking any item opens the Usage drawer. */
export function renderQuotaMeters() {
  const host = dom.sidebarFoot;
  if (!host) return;

  const entries = quotaMeterEntries(state.usageSummary);
  if (!entries.length) {
    host.hidden = true;
    host.replaceChildren();
    return;
  }

  /* OpenCode reads first, Antigravity second: the reference order, and it
     keeps the line stable when only one provider reports a window. */
  const footerOrder = { opencode: 0, acp: 1 };
  const visible = selectPrimaryQuotaMeters(entries)
    .sort((a, b) => (footerOrder[a.provider] ?? 9) - (footerOrder[b.provider] ?? 9));

  const nodes = [];
  for (const entry of visible) {
    const item = el('button', 'usage-item');
    item.type = 'button';
    item.title = quotaMeterTitle(entry);
    item.appendChild(el('span', 'usage-name', quotaProviderLabel(entry)));
    const value = entry.kind === 'tier' ? (entry.plan || shortQuotaLabel(entry.label)) : quotaMeterValue(entry);
    item.appendChild(el('span', 'usage-val', value));
    nodes.push(item);
  }

  host.replaceChildren(...nodes);
  host.hidden = false;
  host.title = entries.map(quotaMeterTitle).join(' · ');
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
  syncNewThreadHint();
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
