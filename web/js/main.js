/* acp-connector web UI — main module. Native ES module, zero build step. */
import { FALLBACK_MODELS, HEALTH_MS, MODELS_RETRY_MAX, MODELS_RETRY_MS, NEW_THREAD_HINT, RESOLVED_OPEN_KEY, STREAM_TYPES, dom, el, firstSelection, loadingNote, modelLabel, modelPick, persistedSubCards, providerLabel, providerOk, scrollToBottom, slashPick, state, svgIcon, threadIdFromHash, toast, writeStored, runtime } from './state.js';
import { api, closeAllStreams, closeEvents, closeThreadStream, connectEvents, isStaleTurnEvent, liveTurnFromSnapshot, mergeLiveTurn, normalizeModels, normalizeThreadDetail, persistToken, resolveModels } from './api.js';
import { copyText, openExternalTarget } from './markdown.js';
import { appendTurnText, appendTurnThought, closeLightbox, closeSubagentStreams, ensureTurn, finishTurn, handleSubagentUpdate, handleToolEnd, handleToolStart, registerChildren, renderMessages, renderSubagentBar, seedLiveTurn, updateJumpButton } from './timeline.js';
import { applySidebarState, applyThreadTitle, closeNewThread, closeSidebar, closeThreadMenu, createThread, fillModalModels, fillProviderSelect, loadHealth, loadProjects, loadThreads, openNewThread, openThreadMenu, pickFolder, projectCard, quickCreate, renameThread, renderThreads, setConn, startSidebarRename, syncProjectSelection, toggleBranchField, toggleResolveThread, toggleSidebar } from './sidebar.js';
import { addFilesToComposer, applyUserMessageEvent, autosize, cancelQuestion, cancelTurn, clearPendingAttachments, clearPendingUserEchoes, closeModelPicker, closeSlashPop, currentCommandCwd, handleModelSearchKey, handleQuestionEvent, handleQuestionKey, handleSlashKey, loadCommands, removeQuickReplies, renderContextMeter, renderModelList, renderModelPill, renderQuestionModal, renderQueueBar, renderQuickReplies, sendMessage, submitQuestion, syncCommandsForThread, toggleModelPicker, updateSlashPop } from './composer.js';
import { activeCodeTab, closeCodeViewer, closeUsageDrawer, loadUsage, openCodeTarget, openUsageDrawer, resetCodeViewer, scheduleUsageRefresh, toggleCodeWrap } from './drawers.js';
import { installAudioUnlock, refreshAttention, renderNotifyButton, toggleNotifications } from './notify.js';

export async function loadModels() {
  let fallback = false;
  try {
    const raw = await api('/api/models');
    fallback = Boolean(raw && typeof raw === 'object' && !Array.isArray(raw) && raw.fallback === true);
    const incoming = normalizeModels(raw);
    const models = incoming.length ? incoming : FALLBACK_MODELS.slice();
    state.models = resolveModels(state.models, models, fallback);
  } catch {
    /* A failed fetch is itself provisional: retry on the timer and let the
       health poll recover as soon as the daemon answers again. */
    state.models = state.models.length ? state.models : FALLBACK_MODELS.slice();
    fallback = true;
  }
  state.modelsFallback = fallback;
  renderModelPill();
  if (dom.newThreadDialog.open) fillModalModels();
  if (fallback) scheduleModelsRetry();
  else resetModelsRetry();
}

export function resetModelsRetry() {
  clearTimeout(runtime.modelsRetryTimer);
  runtime.modelsRetryTimer = 0;
  runtime.modelsRetryCount = 0;
}

/* OpenCode lists its models a beat after boot; poll until the cache is warm. */
export function scheduleModelsRetry() {
  if (runtime.modelsRetryTimer || runtime.modelsRetryCount >= MODELS_RETRY_MAX) return;
  runtime.modelsRetryTimer = setTimeout(() => {
    runtime.modelsRetryTimer = 0;
    runtime.modelsRetryCount += 1;
    loadModels();
  }, MODELS_RETRY_MS);
}

/* Health transition: opencode came up after a fallback boot — pull the real list. */
export function modelsWantedByHealth(health) {
  if (!state.modelsFallback) return false;
  return providerOk(health?.providers, 'opencode');
}

/* --------------------------------------------------------------- threads */

export function syncResolveButton(thread) {
  if (!dom.resolveBtn) return;
  const hasThread = Boolean(thread || state.currentThreadId);
  const canToggle = Boolean(thread && !thread.parentId);
  dom.resolveBtn.hidden = !hasThread;
  dom.resolveBtn.disabled = !canToggle;
  const isResolved = Boolean(canToggle && thread.resolved);
  dom.resolveBtn.classList.toggle('is-resolved', isResolved);
  dom.resolveBtn.title = isResolved ? 'Reopen thread' : 'Mark thread resolved';
  if (dom.resolveBtnLabel) dom.resolveBtnLabel.textContent = isResolved ? 'Reopen' : 'Resolve';
  if (dom.resolveBtnIcon) {
    const nextIcon = svgIcon(isResolved ? 'reopen' : 'check', 'ic');
    nextIcon.id = 'resolveBtnIcon';
    dom.resolveBtnIcon.replaceWith(nextIcon);
    dom.resolveBtnIcon = nextIcon;
  }
}

export function renderThreadMeta() {
  const thread = state.currentThread;
  syncResolveButton(thread);
  if (!thread) {
    dom.threadTitle.textContent = 'Select a thread';
    dom.threadTitle.classList.remove('is-renamable');
    dom.threadMeta?.replaceChildren();
    refreshAttention();
    return;
  }

  if (!dom.threadTitle.querySelector('input')) {
    dom.threadTitle.textContent = thread.title;
    dom.threadTitle.classList.add('is-renamable');
    dom.threadTitle.title = 'Double-click to rename';
  }
  refreshAttention();

  /* The OpenCode-style topbar is a single title row; skip meta work entirely
     when the old subtext element is absent. */
  if (!dom.threadMeta) return;

  const provider = state.selection.provider || thread.provider;
  const model = state.selection.model || thread.model;
  const parts = [];

  const providerPill = el('span', `pill prov-${provider}`, providerLabel(provider));
  parts.push(providerPill);

  if (model) {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'meta-item', modelLabel(provider, model)));
  }

  if (thread.status === 'running') {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'pill is-running', 'streaming'));
  } else if (thread.status === 'error') {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'pill is-error', 'error'));
  } else if (thread.resolved) {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'pill is-resolved', 'resolved'));
  }

  if (thread.worktreeBranch) {
    parts.push(el('span', 'sep', '·'));
    const branch = el('span', 'pill', `⎇ ${thread.worktreeBranch}`);
    branch.title = 'Git worktree branch';
    parts.push(branch);
  }

  dom.threadMeta.replaceChildren(...parts);
}

/* When a delegated child thread is open, offer an explicit way back to the
   parent conversation (and mark the pane as a child thread). */
export function renderChildBanner() {
  const banner = dom.childBanner;
  if (!banner) return;
  const thread = state.currentThread;
  const parentId = thread?.parentId || '';
  if (!parentId) {
    banner.hidden = true;
    banner.replaceChildren();
    delete banner.dataset.parentId;
    return;
  }

  const parent = state.threads.find((item) => item.id === parentId);
  const title = parent?.title || '';
  banner.hidden = false;
  banner.dataset.parentId = parentId;
  banner.replaceChildren();

  const back = el('button', 'child-back');
  back.type = 'button';
  back.title = 'Back to the parent conversation';
  back.appendChild(el('span', 'arrow', '←'));
  const label = el('span', '', title ? `Back to ${title}` : 'Back to parent thread');
  back.appendChild(label);
  back.addEventListener('click', () => selectThread(parentId));
  banner.appendChild(back);
  banner.appendChild(el('span', 'child-badge', 'child thread'));

  if (!title) {
    fetchThreadDetail(parentId).then(({ thread: parentThread }) => {
      if (banner.dataset.parentId !== parentId || state.currentThread?.parentId !== parentId) return;
      if (parentThread?.title) label.textContent = `Back to ${parentThread.title}`;
    }).catch(() => { /* keep the generic label */ });
  }
}

export function startHeaderRename() {
  const thread = state.currentThread;
  if (!thread || dom.threadTitle.querySelector('input')) return;
  const input = el('input', 'header-rename');
  input.value = thread.title;
  input.setAttribute('aria-label', 'Thread title');
  dom.threadTitle.textContent = '';
  dom.threadTitle.appendChild(input);
  input.focus();
  input.select();

  let done = false;
  const finish = async (commit) => {
    if (done) return;
    done = true;
    const value = input.value.trim();
    input.remove();
    renderThreadMeta();
    if (commit && value && value !== thread.title) await renameThread(thread.id, value);
  };
  input.addEventListener('keydown', (event) => {
    if (event.key === 'Enter') { event.preventDefault(); finish(true); }
    else if (event.key === 'Escape') { event.preventDefault(); finish(false); }
  });
  input.addEventListener('blur', () => finish(true));
}

export function renderEmptyState() {
  const wrap = el('div', 'empty-state');
  wrap.appendChild(el('span', 'empty-mark'));
  wrap.appendChild(el('h2', '', 'Start something.'));

  const copy = el('p');
  if (state.projects.length) {
    copy.appendChild(document.createTextNode('Pick a project below, or open a thread from the sidebar. '));
    copy.appendChild(el('code', '', NEW_THREAD_HINT));
    copy.appendChild(document.createTextNode(' creates a new one.'));
  } else {
    copy.appendChild(document.createTextNode('Open a new thread and point it at any folder. '));
    copy.appendChild(el('code', '', NEW_THREAD_HINT));
    copy.appendChild(document.createTextNode(' works from anywhere.'));
  }
  wrap.appendChild(copy);

  const projects = state.projects.slice(0, 4);
  if (projects.length) {
    const grid = el('div', 'quick-grid');
    for (const project of projects) grid.appendChild(projectCard(project, quickCreate));
    wrap.appendChild(grid);
  }

  const actions = el('div', 'quick-actions');
  const button = el('button', 'btn btn-primary');
  button.type = 'button';
  button.textContent = 'New thread';
  button.addEventListener('click', openNewThread);
  actions.appendChild(button);
  wrap.appendChild(actions);

  dom.messagesInner.replaceChildren(wrap);
}

/* Threads can stream concurrently. Only the *current* thread's state drives
   the composer; the sidebar reflects every running thread. */
export function isThreadRunning(threadId) {
  return Boolean(threadId) && state.runningThreads.has(threadId);
}

export function markThreadRunning(threadId) {
  if (!threadId) return;
  const changed = !state.runningThreads.has(threadId);
  state.runningThreads.add(threadId);
  const listed = state.threads.find((thread) => thread.id === threadId);
  if (listed && listed.status !== 'running') listed.status = 'running';
  if (state.currentThread?.id === threadId) state.currentThread.status = 'running';
  if (changed) renderThreads();
  if (threadId === state.currentThreadId) {
    setRunningUI();
    renderThreadMeta();
  }
}

export function scheduleThreadsRefresh() {
  clearTimeout(runtime.threadsRefreshTimer);
  runtime.threadsRefreshTimer = setTimeout(() => { loadThreads(); }, 450);
}

export function setRunningUI() {
  const threadId = state.currentThreadId;
  const hasThread = Boolean(threadId);
  dom.app?.classList.toggle('is-no-thread', !hasThread);
  if (dom.resolveBtn) dom.resolveBtn.hidden = !hasThread;
  const running = isThreadRunning(threadId);
  const cancelling = hasThread && state.cancelling.has(threadId);
  dom.cancelBtn.hidden = !running;
  dom.cancelBtn.disabled = cancelling;
  /* The composer stays usable while a turn streams: Enter queues a follow-up. */
  const hasAttachments = state.pendingAttachments.length > 0;
  dom.sendBtn.disabled = !hasThread || (!dom.prompt.value.trim() && !hasAttachments);
  dom.prompt.disabled = !hasThread;
  if (dom.attachBtn) dom.attachBtn.disabled = !hasThread;
  if (dom.cancelBtnText) dom.cancelBtnText.textContent = cancelling ? 'Stopping…' : 'Stop';
  if (hasThread) {
    dom.prompt.placeholder = running ? 'Queue a follow-up…' : 'Message…';
    dom.sendBtn.title = running ? 'Queue follow-up' : 'Send message';
    dom.sendBtn.setAttribute('aria-label', running ? 'Queue follow-up' : 'Send message');
  } else {
    dom.prompt.placeholder = 'Select or create a thread to start…';
    dom.sendBtn.title = 'Send message';
    dom.sendBtn.setAttribute('aria-label', 'Send message');
  }
}

export function clearThread() {
  closeEvents();
  closeSubagentStreams();
  if (state.currentThreadId) {
    state.drafts.delete(state.currentThreadId);
    clearPendingUserEchoes(state.currentThreadId);
  }
  state.currentThreadId = null;
  state.currentThread = null;
  state.currentChildren = [];
  state.loadingId = null;
  state.detailLoaded = false;
  state.turn = null;
  state.messages = [];
  state.selection = { provider: '', model: '' };
  clearPendingAttachments();
  persistedSubCards.clear();
  renderQuestionModal();

  dom.threadTitle.textContent = 'Select a thread';
  dom.threadTitle.classList.remove('is-renamable');
  dom.threadMeta?.replaceChildren();
  syncResolveButton(null);
  renderChildBanner();
  closeModelPicker();
  closeSlashPop();
  renderModelPill();
  dom.prompt.value = '';
  dom.prompt.placeholder = 'Select or create a thread to start…';
  autosize();
  runtime.queueEditId = '';
  renderQueueBar();
  setRunningUI();
  renderContextMeter();
  dom.subagentBar.hidden = true;
  dom.subagentBar.replaceChildren();
  resetCodeViewer();
  renderEmptyState();
  setConn(state.health ? 'live' : 'idle', state.health ? 'online' : 'connecting');
  refreshAttention();
  renderThreads();
  if (location.hash) {
    try { history.replaceState(null, '', location.pathname + location.search); } catch { /* ignore */ }
  }
}

export async function selectThread(id) {
  if (!id) return;
  if (state.currentThreadId === id && (state.detailLoaded || state.loadingId === id)) {
    closeSidebar();
    return;
  }

  /* Switching threads (or projects, via quickCreate/createThread) scopes the
     code viewer: stale tabs and their large DOM must not leak across contexts. */
  if (id !== state.currentThreadId) resetCodeViewer();

  const listThread = state.threads.find((thread) => thread.id === id);
  /* Keep streaming threads connected in the background; drop idle ones. */
  if (state.activeStreamId && state.activeStreamId !== id && !isThreadRunning(state.activeStreamId)) {
    closeThreadStream(state.activeStreamId);
  }
  /* Leaving this thread drops its expanded subagent cards; tear down idle ones. */
  closeSubagentStreams();
  /* Drafts are per thread so switching never carries text across conversations. */
  if (state.currentThreadId) state.drafts.set(state.currentThreadId, dom.prompt.value);
  if (id !== state.currentThreadId) clearPendingAttachments();
  state.currentThreadId = id;
  state.loadingId = id;
  state.currentThread = listThread || null;
  state.currentChildren = [];
  state.detailLoaded = false;
  state.turn = null;
  state.messages = [];
  state.selection = { provider: listThread?.provider || '', model: listThread?.model || '' };
  /* Only the selected thread's prompt is ever on screen. */
  renderQuestionModal();
  removeQuickReplies();
  closeModelPicker();
  closeSlashPop();
  syncCommandsForThread(listThread);
  dom.prompt.value = state.drafts.get(id) || '';
  autosize();
  renderContextMeter();

  try { history.replaceState(null, '', `#t=${encodeURIComponent(id)}`); } catch { /* ignore */ }
  closeSidebar();

  dom.threadTitle.textContent = listThread?.title || 'Loading…';
  dom.threadMeta?.replaceChildren();
  renderModelPill();
  dom.prompt.disabled = false;
  dom.prompt.placeholder = 'Message…';
  dom.subagentBar.hidden = true;
  runtime.queueEditId = '';
  renderQueueBar();
  /* The composer unlocks immediately even if another thread is still streaming. */
  setRunningUI();
  renderThreads();

  setConn('connecting', 'connecting');
  dom.messagesInner.replaceChildren(loadingNote('Loading thread…'));

  /* Subscribe before fetching when we already know the turn is live, so no
     delta can slip through the gap between the snapshot GET and the stream. */
  const knownRunning = isThreadRunning(id)
    || listThread?.status === 'running'
    || state.liveTurns.has(id);
  if (knownRunning) connectEvents(id);

  let loaded = false;
  const pending = loadThreadDetail(id);
  state.loadPromise = pending;
  try {
    await pending;
    loaded = true;
  } catch (err) {
    if (state.currentThreadId !== id) return;
    const note = el('div', 'error-note', err.message || 'Could not load this thread.');
    dom.messagesInner.replaceChildren(note);
  } finally {
    if (state.loadPromise === pending) state.loadPromise = null;
  }

  if (state.currentThreadId !== id) return;
  state.loadingId = null;
  if (loaded) connectEvents(id);
  else setConn(state.esOpen ? 'live' : 'offline', state.esOpen ? 'stream live' : 'offline');
}

export async function fetchThreadDetail(id) {
  const raw = await api(`/api/threads/${encodeURIComponent(id)}`);
  return normalizeThreadDetail(raw, id);
}

export async function loadThreadDetail(id) {
  const { thread, messages, children, activeTurn, usage, pendingQuestion, queue, queuePaused } = await fetchThreadDetail(id);
  if (state.currentThreadId !== id) return;
  if (!thread) throw new Error('Thread not found.');

  state.currentThread = thread;
  state.currentChildren = children || [];
  state.detailLoaded = true;
  if (pendingQuestion) state.pendingQuestions.set(id, pendingQuestion);
  else state.pendingQuestions.delete(id);
  refreshAttention();
  renderThreads();
  if (queue?.length || queuePaused) state.queues.set(id, { items: queue || [], paused: Boolean(queuePaused) });
  else state.queues.delete(id);
  if (state.currentThreadId === id) renderQuestionModal();
  if (usage) state.threadUsage.set(id, usage);
  syncCommandsForThread(thread);
  renderContextMeter();

  const selection = {
    provider: thread.provider || state.selection.provider || '',
    model: thread.model || state.selection.model || '',
  };
  if (!selection.provider || !selection.model) {
    const fallback = firstSelection();
    selection.provider = selection.provider || fallback.provider;
    selection.model = selection.model || fallback.model;
  }
  state.selection = selection;

  /* The REST snapshot is the source of truth for a running turn: it survives
     thread switches, EventSource reconnects, and full page reloads. Merge with
     any cache already warm from a background stream so a slow fetch never
     truncates newer deltas. */
  if (activeTurn) {
    const remote = liveTurnFromSnapshot(activeTurn, thread, id);
    state.liveTurns.set(id, mergeLiveTurn(remote, state.liveTurns.get(id)));
    /* Seed the resume cursor from the snapshot so a stream opened right after
       this GET replays exactly the events the snapshot does not have yet. */
    if (remote.seq > (state.lastSeq.get(id) || 0)) state.lastSeq.set(id, remote.seq);
  } else if (thread.status !== 'running') {
    state.liveTurns.delete(id);
  }
  if (thread.status === 'running' || activeTurn) markThreadRunning(id);
  else state.runningThreads.delete(id);
  state.cancelling.delete(id);

  registerChildren(children, id);
  renderModelPill();
  /* The snapshot replaces every bubble, so optimistic echoes are stale. */
  clearPendingUserEchoes(id);
  renderMessages(messages);
  const live = state.liveTurns.get(id);
  if (live && (activeTurn || isThreadRunning(id))) seedLiveTurn(live);
  renderThreadMeta();
  renderChildBanner();
  renderSubagentBar(children);
  renderQueueBar();
  setRunningUI();
  autosize();

  const listed = state.threads.find((item) => item.id === thread.id);
  if (listed && (listed.title !== thread.title || listed.status !== thread.status || listed.updatedAt !== thread.updatedAt)) {
    Object.assign(listed, thread);
    renderThreads();
  }
}

/* -------------------------------------------------------------- streaming */

export function endRunning(threadId, status = 'idle') {
  const id = threadId || state.currentThreadId;
  if (!id) return;
  state.runningThreads.delete(id);
  state.cancelling.delete(id);
  state.liveTurns.delete(id);
  /* Keep the current thread's stream open for the next turn. */
  if (id !== state.currentThreadId) closeThreadStream(id);

  const listed = state.threads.find((thread) => thread.id === id);
  if (listed) listed.status = status;
  if (state.currentThread?.id === id) state.currentThread.status = status;

  if (id === state.currentThreadId) {
    setRunningUI();
    renderThreadMeta();
    renderSubagentBar();
  }
  renderThreads();
  scheduleThreadsRefresh();
}

export function handleStreamEvent(event) {
  if (!event || typeof event !== 'object') return;
  const type = String(event.type || '');
  if (!STREAM_TYPES.includes(type)) return;

  if (type !== 'subagent_update' && type !== 'thread_updated'
    && event.threadId && state.currentThreadId && event.threadId !== state.currentThreadId) {
    return;
  }

  if (type === 'question' || type === 'question_resolved') {
    handleQuestionEvent(event.threadId || state.currentThreadId, type, event);
    return;
  }

  if (type === 'thread_updated') {
    applyThreadTitle(event.threadId || state.currentThreadId, event.summary || event.title);
    return;
  }

  if (type === 'user_message') {
    const threadId = event.threadId || state.currentThreadId;
    applyUserMessageEvent(threadId, event);
    markThreadRunning(threadId);
    return;
  }

  if (type !== 'done' && type !== 'error' && !isThreadRunning(state.currentThreadId)) {
    markThreadRunning(state.currentThreadId);
  }

  switch (type) {
    case 'text_delta':
      appendTurnText(ensureTurn(), event.text || '');
      break;
    case 'thought_delta':
      appendTurnThought(ensureTurn(), event.text || '');
      break;
    case 'tool_start':
      handleToolStart(ensureTurn(), event);
      break;
    case 'tool_end':
      handleToolEnd(ensureTurn(), event);
      break;
    case 'subagent_update':
      handleSubagentUpdate(ensureTurn(), event);
      break;
    case 'done': {
      if (isStaleTurnEvent(state.currentThreadId, event)) return;
      const turn = state.turn && !state.turn.finished ? state.turn : null;
      const empty = !turn || (!turn.fullText.trim() && turn.tools.size === 0 && turn.subs.size === 0);
      const threadId = state.currentThreadId;
      if (turn) finishTurn(turn);
      endRunning(threadId);
      scheduleUsageRefresh();
      if (empty && threadId) {
        loadThreadDetail(threadId).catch(() => { /* keep streamed view */ });
      } else {
        renderQuickReplies();
      }
      break;
    }
    case 'error': {
      if (isStaleTurnEvent(state.currentThreadId, event)) return;
      const message = event.error || event.text || 'The turn failed.';
      const turn = state.turn && !state.turn.finished ? state.turn : null;
      if (turn) {
        turn.flow.appendChild(el('div', 'error-note', message));
        finishTurn(turn);
      }
      endRunning(state.currentThreadId, 'error');
      toast(message, 'error');
      break;
    }
    default:
      break;
  }
}

export function cacheDom() {
  const ids = [
    'app', 'sidebar', 'scrim', 'menuBtn', 'newThreadBtn', 'refreshThreadsBtn',
    'sidebarToggleBtn', 'sidebarCollapseBtn', 'topUsageBtn', 'jumpBtn',
    'threadList', 'threadEmpty', 'rssBadge', 'rssText', 'providerChips',
    'connState', 'threadTitle', 'resolveBtn', 'resolveBtnIcon', 'resolveBtnLabel', 'cancelBtn',
    'modelPicker', 'modelPillBtn', 'modelPillLabel', 'modelPillEffort',
    'modelPop', 'modelSearch', 'modelList', 'modelCount',
    'messages', 'messagesInner', 'subagentBar', 'childBanner', 'composer', 'queueBar', 'promptInput', 'sendBtn',
    'composerShell', 'attachmentTray', 'attachBtn', 'attachInput',
    'lightbox', 'lightboxImg', 'lightboxClose',
    'tokenBtn', 'notifyBtn', 'newThreadDialog', 'newThreadForm', 'ntProjects',
    'ntProjectsField', 'ntCwd', 'browseCwdBtn', 'ntProvider', 'ntModel', 'ntWorktree',
    'ntBranch', 'ntBranchField', 'ntError', 'createThreadBtn', 'closeNewThreadBtn',
    'cancelNewThreadBtn', 'drawerBackdrop',
    'codeDrawer', 'codeTabs', 'codeFileName', 'codeFilePath', 'codeBody',
    'copyCodeBtn', 'openExternalBtn', 'closeCodeBtn', 'toasts',
    'questionOverlay', 'questionModal', 'questionTitle',
    'questionBody', 'submitQuestionBtn', 'cancelQuestionBtn', 'closeQuestionBtn',
    'slashPop', 'ctxMeter', 'ctxFill', 'ctxText',
    'usageBtn', 'usageBadgeText', 'usageDrawer', 'usageBody',
    'refreshUsageBtn', 'closeUsageBtn', 'quotaMeters', 'quotaMeterList',
  ];
  for (const key of Object.keys(dom)) delete dom[key];
  for (const id of ids) dom[id] = document.getElementById(id);
  dom.prompt = dom.promptInput;
  dom.cancelBtnText = dom.cancelBtn?.querySelector('span') || null;
}

/* Global shortcuts must never fire while the user is typing in a rename field,
   the model search, a modal input, etc. The main prompt keeps ⌘N on purpose. */
export function isEditableTarget(target) {
  if (!target) return false;
  if (target === dom.prompt) return false;
  const tag = String(target.tagName || '').toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return true;
  return Boolean(target.isContentEditable);
}

export function wireEvents() {
  dom.newThreadBtn.addEventListener('click', openNewThread);
  dom.refreshThreadsBtn.addEventListener('click', loadThreads);
  dom.tokenBtn.addEventListener('click', changeToken);
  dom.notifyBtn?.addEventListener('click', toggleNotifications);

  dom.menuBtn.addEventListener('click', toggleSidebar);
  dom.sidebarToggleBtn?.addEventListener('click', toggleSidebar);
  dom.sidebarCollapseBtn?.addEventListener('click', () => toggleSidebar());
  dom.scrim.addEventListener('click', closeSidebar);

  dom.threadList.addEventListener('click', (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target) return;
    if (target.closest('.thread-rename')) return;
    const toggleResolved = target.closest('.resolved-toggle');
    if (toggleResolved) {
      event.stopPropagation();
      state.showResolved = !state.showResolved;
      writeStored(RESOLVED_OPEN_KEY, state.showResolved ? '1' : '');
      renderThreads();
      return;
    }
    const menuBtn = target.closest('.thread-menu-btn');
    if (menuBtn) {
      event.preventDefault();
      event.stopPropagation();
      openThreadMenu(menuBtn.dataset.menuId, menuBtn);
      return;
    }
    const open = target.closest('.thread-open');
    if (open) selectThread(open.dataset.id);
  });

  dom.threadList.addEventListener('contextmenu', (event) => {
    const target = event.target instanceof Element ? event.target : null;
    const row = target?.closest('.thread-row');
    const id = row?.querySelector('.thread-open')?.dataset.id;
    if (!id) return;
    event.preventDefault();
    openThreadMenu(id, row);
  });

  if (dom.resolveBtn) {
    dom.resolveBtn.addEventListener('click', () => {
      if (state.currentThreadId) toggleResolveThread(state.currentThreadId);
    });
  }

  dom.threadList.addEventListener('dblclick', (event) => {
    const target = event.target instanceof Element ? event.target : null;
    const title = target?.closest('.thread-title');
    if (!title) return;
    const row = title.closest('.thread-row');
    const id = row?.querySelector('.thread-open')?.dataset.id;
    if (!id) return;
    event.preventDefault();
    startSidebarRename(id);
  });

  dom.threadList.addEventListener('keydown', (event) => {
    if (event.key !== 'Enter' && event.key !== ' ') return;
    const target = event.target instanceof Element ? event.target : null;
    const open = target?.closest('.thread-open');
    if (!open || target.closest('.thread-rename')) return;
    event.preventDefault();
    selectThread(open.dataset.id);
  });

  dom.threadTitle.addEventListener('dblclick', () => {
    if (state.currentThreadId) startHeaderRename();
  });

  dom.modelPillBtn.addEventListener('click', (event) => {
    event.stopPropagation();
    toggleModelPicker();
  });
  dom.modelPop.addEventListener('click', (event) => event.stopPropagation());
  dom.modelSearch.addEventListener('input', () => {
    modelPick.query = dom.modelSearch.value;
    renderModelList();
  });
  dom.modelSearch.addEventListener('keydown', handleModelSearchKey);
  document.addEventListener('click', (event) => {
    if (!modelPick.open) return;
    const target = event.target instanceof Node ? event.target : null;
    if (target && dom.modelPicker?.contains(target)) return;
    closeModelPicker();
  });

  document.addEventListener('click', (event) => {
    if (!slashPick.open) return;
    const target = event.target instanceof Node ? event.target : null;
    if (target && (dom.slashPop?.contains(target) || dom.prompt?.contains(target))) return;
    closeSlashPop();
  });

  dom.messages.addEventListener('click', (event) => {
    const target = event.target instanceof Element ? event.target : null;
    const link = target?.closest('a.md-file-link[data-open-target]');
    if (!link) return;
    event.preventDefault();
    openCodeTarget(link.dataset.openTarget);
  });

  dom.composer.addEventListener('submit', (event) => {
    event.preventDefault();
    sendMessage();
  });

  dom.attachBtn?.addEventListener('click', () => dom.attachInput?.click());
  dom.attachInput?.addEventListener('change', () => {
    if (dom.attachInput.files) addFilesToComposer(dom.attachInput.files);
    dom.attachInput.value = '';
  });

  /* macOS screenshots land on the clipboard as image files, not text. */
  dom.prompt.addEventListener('paste', (event) => {
    const items = event.clipboardData?.items;
    if (!items) return;
    const files = [];
    for (let i = 0; i < items.length; i += 1) {
      const item = items[i];
      if (!item || item.kind !== 'file' || !String(item.type || '').startsWith('image/')) continue;
      const file = item.getAsFile();
      if (file) files.push(file);
    }
    if (!files.length) return;
    event.preventDefault();
    addFilesToComposer(files);
  });

  if (dom.composerShell) {
    const hasFiles = (event) => Array.from(event.dataTransfer?.types || []).includes('Files');
    dom.composerShell.addEventListener('dragover', (event) => {
      if (!hasFiles(event)) return;
      event.preventDefault();
      dom.composerShell.classList.add('is-dragover');
    });
    dom.composerShell.addEventListener('dragleave', (event) => {
      if (event.target !== dom.composerShell) return;
      dom.composerShell.classList.remove('is-dragover');
    });
    dom.composerShell.addEventListener('drop', (event) => {
      if (!hasFiles(event)) return;
      event.preventDefault();
      dom.composerShell.classList.remove('is-dragover');
      addFilesToComposer(event.dataTransfer?.files);
    });
  }

  dom.lightboxClose?.addEventListener('click', closeLightbox);
  dom.lightbox?.addEventListener('click', (event) => {
    if (event.target === dom.lightbox) closeLightbox();
  });

  dom.prompt.addEventListener('input', () => {
    autosize();
    if (state.currentThreadId) state.drafts.set(state.currentThreadId, dom.prompt.value);
    setRunningUI();
    updateSlashPop();
  });

  dom.prompt.setAttribute('aria-controls', 'slashPop');
  dom.prompt.setAttribute('aria-expanded', 'false');
  dom.prompt.setAttribute('aria-autocomplete', 'list');

  dom.prompt.addEventListener('compositionstart', () => { runtime.composing = true; });
  dom.prompt.addEventListener('compositionend', () => { runtime.composing = false; });

  dom.prompt.addEventListener('keydown', (event) => {
    if (handleSlashKey(event)) return;
    if (event.key !== 'Enter' || event.shiftKey || event.isComposing || runtime.composing) return;
    event.preventDefault();
    if (!dom.sendBtn.disabled) sendMessage();
  });

  dom.cancelBtn.addEventListener('click', cancelTurn);

  dom.submitQuestionBtn?.addEventListener('click', submitQuestion);
  dom.cancelQuestionBtn?.addEventListener('click', cancelQuestion);
  dom.closeQuestionBtn?.addEventListener('click', cancelQuestion);
  dom.questionOverlay?.addEventListener('click', (event) => {
    if (event.target === dom.questionOverlay) cancelQuestion();
  });

  dom.jumpBtn?.addEventListener('click', () => {
    scrollToBottom();
    updateJumpButton();
  });
  dom.messages?.addEventListener('scroll', updateJumpButton, { passive: true });

  dom.ctxMeter?.addEventListener('click', openUsageDrawer);
  dom.usageBtn?.addEventListener('click', openUsageDrawer);
  dom.topUsageBtn?.addEventListener('click', openUsageDrawer);
  dom.quotaMeters?.addEventListener('click', openUsageDrawer);
  dom.refreshUsageBtn?.addEventListener('click', loadUsage);
  dom.closeUsageBtn?.addEventListener('click', () => closeUsageDrawer());
  dom.closeCodeBtn.addEventListener('click', () => closeCodeViewer());
  document.getElementById('wrapCodeBtn')?.addEventListener('click', () => toggleCodeWrap());
  dom.copyCodeBtn.addEventListener('click', () => {
    const tab = activeCodeTab();
    if (tab?.content) copyText(tab.content, dom.copyCodeBtn);
  });
  dom.openExternalBtn.addEventListener('click', () => {
    const tab = activeCodeTab();
    if (!tab) return;
    const target = tab.line > 0 ? `${tab.path}:${tab.line}` : tab.path;
    openExternalTarget(target);
  });
  dom.drawerBackdrop.addEventListener('click', () => {
    closeCodeViewer();
    closeUsageDrawer();
  });

  dom.closeNewThreadBtn.addEventListener('click', closeNewThread);
  dom.cancelNewThreadBtn.addEventListener('click', closeNewThread);
  dom.newThreadForm.addEventListener('submit', createThread);
  dom.ntWorktree.addEventListener('change', toggleBranchField);
  dom.ntProvider.addEventListener('change', fillModalModels);
  dom.ntCwd.addEventListener('input', syncProjectSelection);
  dom.browseCwdBtn?.addEventListener('click', pickFolder);
  dom.newThreadDialog.addEventListener('click', (event) => {
    if (event.target === dom.newThreadDialog) closeNewThread();
  });

  document.addEventListener('keydown', (event) => {
    if (handleQuestionKey(event)) return;
    if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey
      && String(event.key).toLowerCase() === 'n') {
      if (isEditableTarget(event.target)) return;
      event.preventDefault();
      openNewThread();
      return;
    }
    if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey
      && String(event.key).toLowerCase() === 'b') {
      if (isEditableTarget(event.target)) return;
      event.preventDefault();
      toggleSidebar();
      return;
    }
    if (event.key !== 'Escape') return;
    if (document.querySelector('.thread-menu')) {
      closeThreadMenu();
      return;
    }
    if (dom.lightbox && !dom.lightbox.hidden) {
      closeLightbox();
      return;
    }
    if (dom.questionOverlay && !dom.questionOverlay.hidden) {
      cancelQuestion();
      return;
    }
    if (slashPick.open) {
      closeSlashPop();
      dom.prompt?.focus();
      return;
    }
    if (modelPick.open) {
      closeModelPicker();
      dom.prompt?.focus();
      return;
    }
    if (dom.codeDrawer?.classList.contains('is-open')) {
      closeCodeViewer();
      return;
    }
    if (dom.usageDrawer?.classList.contains('is-open')) {
      closeUsageDrawer();
      return;
    }
    if (dom.sidebar.classList.contains('is-open')) closeSidebar();
  });

  window.addEventListener('online', () => {
    loadHealth();
    loadThreads();
  });
  window.addEventListener('offline', () => {
    if (!state.esOpen) setConn('offline', 'offline');
  });
  window.addEventListener('beforeunload', closeAllStreams);
  window.addEventListener('resize', () => {
    if (window.innerWidth > 768) closeSidebar();
  });

  /* Coming back to the tab (or the network) can leave stale running state:
     pull the thread list so the sidebar matches the daemon again. */
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    loadHealth();
    loadThreads();
  });
}

export async function changeModel(selection) {
  if (!selection?.provider || !selection?.model) return;
  state.selection = { provider: selection.provider, model: selection.model };
  renderModelPill();
  renderThreadMeta();

  const threadId = state.currentThreadId;
  if (!threadId) return;

  try {
    await patchThread(threadId, { active_provider: selection.provider, active_model: selection.model });
    if (state.currentThread?.id === threadId) {
      state.currentThread.provider = selection.provider;
      state.currentThread.model = selection.model;
    }
    renderThreads();
    toast(`${providerLabel(selection.provider)} · ${modelLabel(selection.provider, selection.model)}`, 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not switch model.', 'error');
    renderModelPill();
  }
}

/* SPEC uses snake_case for PATCH fields; tolerate a camelCase-only handler. */
export async function patchThread(threadId, body) {
  const path = `/api/threads/${encodeURIComponent(threadId)}`;
  try {
    return await api(path, { method: 'PATCH', body });
  } catch (err) {
    if (err.status !== 400 && err.status !== 422) throw err;
    const alternate = {};
    if (body.active_provider !== undefined) alternate.activeProvider = body.active_provider;
    if (body.active_model !== undefined) alternate.activeModel = body.active_model;
    if (body.title !== undefined) alternate.title = body.title;
    if (!Object.keys(alternate).length) throw err;
    return api(path, { method: 'PATCH', body: alternate });
  }
}

export async function changeToken() {
  const entered = window.prompt('Bearer token (leave empty to clear):', '');
  if (entered === null) return;
  persistToken(entered.trim());
  state.tokenPrompted = false;
  toast(state.token ? 'Token saved.' : 'Token cleared.');
  await loadHealth();
  await loadModels();
  await loadThreads();
  if (state.currentThreadId) connectEvents(state.currentThreadId);
}

export function startHealthTimer() {
  clearInterval(state.healthTimer);
  state.healthTimer = setInterval(() => {
    if (!document.hidden) loadHealth();
  }, HEALTH_MS);
}

/* ------------------------------------------------------------------- boot */

export async function boot() {
  cacheDom();
  applySidebarState();
  wireEvents();
  installAudioUnlock();
  renderNotifyButton();
  autosize();
  setRunningUI();
  renderEmptyState();

  await Promise.allSettled([loadHealth(), loadModels()]);
  loadUsage();
  {
    const providers = [...new Set(state.models.map((model) => model.provider))];
    if (providers.length) {
      const preferred = state.selection.provider || providers[0];
      fillProviderSelect(dom.ntProvider, preferred);
      fillModalModels();
    }
  }

  await loadThreads();
  await loadProjects();
  loadCommands(currentCommandCwd());
  startHealthTimer();

  const requested = threadIdFromHash();
  if (requested) {
    await selectThread(requested);
    if (!state.currentThreadId) clearThread();
  } else {
    clearThread();
  }

  setRunningUI();
}

boot().catch((err) => {
  console.error('acp-connector UI failed to start', err);
  const box = el('div', 'error-note');
  box.textContent = `UI failed to start: ${err?.message || err}`;
  const target = document.getElementById('messagesInner');
  if (target) target.replaceChildren(box);
});
