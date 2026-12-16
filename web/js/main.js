/* ramen web UI — main module. Native ES module, zero build step. */
import { FALLBACK_MODELS, migrateLegacyStorage, reloadStoredState, HEALTH_MS, IS_MAC, LAST_MODEL_KEY, MODELS_RETRY_MAX, MODELS_RETRY_MS, NEW_THREAD_HINT, RESOLVED_OPEN_KEY, STREAM_TYPES, basename, dismissToasts, dom, el, firstSelection, flushDrafts, getDraft, loadingNote, modelLabel, modelPick, providerLabel, providerOk, scrollToBottom, setDraft, slashPick, state, threadIdFromHash, toast, friendlyError, writeStored, runtime, svgIcon } from './state.js';
import { api } from './api.js';
import { closeAllStreams, closeEvents, closeThreadStream, connectEvents, reconnectActiveStreams } from './streams.js';
import { isStaleTurnEvent, liveTurnFromSnapshot, mergeLiveTurn } from './live.js';
import { displayThreadTitle, normalizeModels, normalizeThreadDetail, resolveModels } from './normalize.js';
import { copyText, openExternalTarget } from './markdown.js';
import { appendTurnText, appendTurnThought, attachmentSrc, openLightbox, closeLightbox, disposeTurn, ensureTurn, finishTurn, handleToolEnd, handleToolStart, renderMessages, seedLiveTurn, syncMessageEditState, updateJumpButton } from './timeline.js';
import { toggleAgentDrawer, closeAgentPane, closeSubagentStreams, handleSubagentUpdate, registerChildren, renderSubagentBar } from './subagents.js';
import { applySidebarState, applyThreadTitle, closeSidebar, closeThreadMenu, loadHealth, loadProjects, loadThreads, openThreadMenu, projectCard, renameThread, renderThreads, setConn, setThreadQuery, startSidebarRename, toggleResolveThread, toggleSidebar, toggleSidebarCollapsed } from './sidebar.js';
import { addFilesToComposer, autosize, cancelTurn, clearPendingAttachments, clearPendingUserEchoes, hideHandoffPreview, refreshHandoffPreview, renderContextMeter, sendMessage, toggleHandoffText } from './composer.js';
import { applyUserMessageEvent, renderQueueBar } from './queue.js';
import { browseDraftFolder, closeDraft, closeDraftFolderPop, discardNewThreadDraft, draftFolderOpen, openDraftThread, setDraftBranch, setDraftCwd, setDraftWorktree, toggleDraftFolderPop } from './draft.js';
import { cancelQuestion, handleQuestionEvent, handleQuestionKey, removeQuickReplies, renderQuestionModal, renderQuickReplies, submitQuestion } from './questions.js';
import { updateMentions, handleMentionKey, closeMentions } from './mentions.js';
import { cycleEffort, loadPrefs, closeModelPicker, handleModelSearchKey, renderModelList, renderModelPill, toggleModelPicker } from './model-picker.js';
import { closeSlashPop, currentCommandCwd, handleSlashKey, loadCommands, syncCommandsForThread, updateSlashPop } from './commands.js';
import { loadDiff, refreshDiffBadge, activeCodeTab, closeCodeViewer, closeUsageDrawer, loadUsage, openCodeTarget, openUsageDrawer, resetCodeViewer, scheduleUsageRefresh, toggleCodeWrap } from './drawers.js';
import { applyReplyFont, closeSettingsPop, installAudioUnlock, isSubagentThread, notifyTurnFinished, refreshAttention, renderNotifyButton, toggleNotifications, toggleReplyFont, toggleSettingsPop } from './notify.js';
import { closeGitMenu, handleSettingsGitModelChange, syncGitMenu, syncSettingsGitModel, toggleGitMenu } from './git-menu.js';
import { logoMark } from './logo.js';
import { bindMobileModal, closeMobileModal, getMobileCopyUrl, handleInitialPairing, initMobileViewport, openMobileModal, refreshMobileStatus, registerServiceWorker } from './mobile.js';

export async function loadModels() {
  let fallback = false;
  let fallbackProviders = [];
  try {
    const raw = await api('/api/models');
    const object = raw && typeof raw === 'object' && !Array.isArray(raw);
    fallback = Boolean(object && raw.fallback === true);
    if (object && Array.isArray(raw.fallbackProviders)) {
      fallbackProviders = raw.fallbackProviders
        .map((name) => String(name || '').toLowerCase())
        .filter(Boolean);
    }
    // A legacy daemon only knew the OpenCode boot fallback.
    if (fallback && !fallbackProviders.length) fallbackProviders = ['opencode'];
    const incoming = normalizeModels(raw);
    const models = incoming.length ? incoming : FALLBACK_MODELS.slice();
    state.models = resolveModels(state.models, models, fallback);
  } catch {
    /* A failed fetch is itself provisional: retry on the timer and let the
       health poll recover as soon as the daemon answers again. */
    state.models = state.models.length ? state.models : FALLBACK_MODELS.slice();
    fallback = true;
    fallbackProviders = ['opencode'];
  }
  state.modelsFallback = fallback;
  state.modelsFallbackProviders = fallback ? fallbackProviders : [];
  renderModelPill();
  syncSettingsGitModel();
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

/* Health transition: OpenCode came up after its own fallback boot. A Codex
   sign-in fallback must not keep firing this every health poll — that is an
   unbounded retry of a provider the health check cannot authenticate. */
export function modelsWantedByHealth(health) {
  if (!state.modelsFallback) return false;
  const reasons = Array.isArray(state.modelsFallbackProviders) ? state.modelsFallbackProviders : [];
  if (!reasons.includes('opencode')) return false;
  return providerOk(health?.providers, 'opencode');
}

/* --------------------------------------------------------------- threads */

const VISIBILITY_REFRESH_MIN_MS = 3000;

let lastVisibilityRefreshAt = 0;

export function renderThreadMeta() {
  const thread = state.currentThread;
  if (!thread) {
    dom.threadTitle.textContent = state.drafting ? 'New thread' : 'Select a thread';
    dom.threadTitle.classList.remove('is-renamable');
    renderTopbarMeta();
    refreshAttention();
    return;
  }

  if (!dom.threadTitle.querySelector('input')) {
    dom.threadTitle.textContent = displayThreadTitle(thread.title);
    dom.threadTitle.classList.add('is-renamable');
    dom.threadTitle.title = 'Double-click to rename';
  }
  renderTopbarMeta();
  refreshAttention();
}

/* Repo / branch trail on the left. Text only, so nothing here can execute
   model output. Live-turn state stays in the sidebar dot and the composer's
   Stop button — no pill in the topbar. */
export function renderTopbarMeta() {
  const thread = state.currentThread;
  if (state.drafting) {
    state.worktreeMissing = false;
  }
  const repoPath = thread ? String(thread.worktreeRepo || thread.cwd || '') : '';
  const repo = repoPath ? basename(repoPath.replace(/\/+$/, '')) : '';
  const branch = thread ? String(thread.worktreeBranch || thread.gitBranch || '') : '';

  if (dom.brandName) {
    const project = state.drafting ? state.draft?.cwd : repoPath;
    dom.brandName.textContent = project ? basename(project) : 'ramen';
    dom.brandName.title = project || 'ramen';
    dom.brandMark.replaceChildren(project ? svgIcon('folder') : logoMark(21));
  }
  syncGitMenu();
  if (dom.diffBtn) dom.diffBtn.hidden = !thread || state.drafting;
  if (dom.crumbRepo) {
    dom.crumbRepo.textContent = repo;
    dom.crumbRepo.hidden = !repo;
    dom.crumbRepo.title = repoPath;
  }
  if (dom.crumbRepoSep) dom.crumbRepoSep.hidden = !repo;
  if (dom.crumbBranchName) dom.crumbBranchName.textContent = branch;
  if (dom.crumbBranch) {
    dom.crumbBranch.hidden = !branch;
    dom.crumbBranch.title = branch ? `Git branch · ${branch}` : '';
  }
  if (dom.crumbBranchSep) dom.crumbBranchSep.hidden = !branch;
  renderWorktreeMissingBanner();
}

export function renderWorktreeMissingBanner() {
  const banner = dom.worktreeMissingBanner;
  if (!banner) return;
  const thread = state.currentThread;
  const missing = Boolean(state.worktreeMissing) && Boolean(thread) && !state.drafting;
  banner.hidden = !missing;
  banner.replaceChildren();
  if (!missing) return;
  const cwd = String(thread.cwd || thread.worktreeBase || '');
  banner.append(
    el('span', 'worktree-missing-icon', '!'),
    el('span', 'worktree-missing-text', cwd
      ? `Worktree folder is missing on disk: ${cwd}`
      : 'Worktree folder is missing on disk.'),
  );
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

/* Sort projects by their most recent thread activity (newest first);
   projects with no threads keep their original order at the end. */
export function sortProjectsByActivity(projects, threads) {
  const latestByPath = new Map();
  for (const thread of threads || []) {
    const rawPath = String(thread?.worktreeRepo || thread?.cwd || '').replace(/\/+$/, '');
    if (!rawPath) continue;
    const key = rawPath.toLowerCase();
    const stamp = Math.max(Number(thread.updatedAt) || 0, Number(thread.createdAt) || 0);
    if (stamp > (latestByPath.get(key) || 0)) latestByPath.set(key, stamp);
  }
  return (projects || [])
    .map((project, index) => {
      const key = String(project?.path || '').replace(/\/+$/, '').toLowerCase();
      return { project, index, stamp: latestByPath.get(key) || 0 };
    })
    .sort((a, b) => {
      if (a.stamp && b.stamp) return b.stamp - a.stamp || a.index - b.index;
      if (a.stamp) return -1;
      if (b.stamp) return 1;
      return a.index - b.index;
    })
    .map((entry) => entry.project);
}

export function renderEmptyState() {
  const wrap = el('div', 'empty-state');

  const head = el('div', 'empty-head');
  const mark = el('span', 'empty-mark');
  mark.appendChild(logoMark(36));
  head.appendChild(mark);
  head.appendChild(el('h2', '', 'What are we building?'));
  head.appendChild(el('p', 'empty-sub', state.projects.length
    ? 'Pick up a recent project or start fresh.'
    : 'Point a new thread at any folder to start.'));
  wrap.appendChild(head);

  const projects = sortProjectsByActivity(state.projects, state.threads).slice(0, 5);
  if (projects.length) {
    const list = el('div', 'empty-projects');
    list.appendChild(el('div', 'empty-projects-label', 'Recent projects'));
    for (const project of projects) list.appendChild(projectCard(project, (path) => openDraftThread(path)));
    wrap.appendChild(list);
  }

  const actions = el('div', 'quick-actions');
  const button = el('button', 'btn btn-primary');
  button.type = 'button';
  button.appendChild(el('span', '', 'New thread'));
  button.appendChild(el('kbd', 'empty-new-kbd', NEW_THREAD_HINT));
  button.addEventListener('click', () => openDraftThread());
  actions.appendChild(button);
  wrap.appendChild(actions);

  const hints = el('div', 'empty-hints');
  const hintItems = [
    [IS_MAC ? '⌘B' : 'Ctrl+B', 'sidebar'],
    ['/', 'commands'],
  ];
  for (const [key, label] of hintItems) {
    const item = el('span', 'empty-hint');
    item.appendChild(el('kbd', '', key));
    item.appendChild(el('span', '', label));
    hints.appendChild(item);
  }
  wrap.appendChild(hints);

  dom.messagesInner.replaceChildren(wrap);
}

/* Threads can stream concurrently. Only the *current* thread's state drives
   the composer; the sidebar reflects every running thread. */
export function isThreadRunning(threadId) {
  return Boolean(threadId) && state.runningThreads.has(threadId);
}

export function markThreadRunning(threadId) {
  if (!threadId) return;
  if (threadId === state.currentThreadId) {
    state.checkpoint = null;
    dom.messagesInner?.querySelector('.checkpoint')?.remove();
  }
  const changed = !state.runningThreads.has(threadId);
  state.runningThreads.add(threadId);
  if (changed) {
    threadEpoch.set(threadId, (threadEpoch.get(threadId) || 0) + 1);
    const stream = state.streams.get(threadId);
    if (stream) stream.pendingSnapshot = null;
  }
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

export function handlePromptKey(event) {
  if (event.isComposing || runtime.composing || handleMentionKey(event) || handleSlashKey(event)) return;
  if (event.key === 'Tab' && event.shiftKey && !modelPick.open && !slashPick.open && !draftFolderOpen() && cycleEffort()) {
    event.preventDefault();
    return;
  }
  if (event.key !== 'Enter' || event.shiftKey || event.isComposing || runtime.composing) return;
  event.preventDefault();
  if (dom.sendBtn.disabled || event.repeat) return;
  const id = state.currentThreadId;
  if ((event.metaKey || event.ctrlKey) && isThreadRunning(id)) {
    if (state.cancelling.has(id) || !state.liveTurns.get(id)?.turnId) {
      toast('Wait for the active turn before steering.', 'info');
      return;
    }
    return sendMessage({ redirect: true });
  }
  return sendMessage();
}

export function setRunningUI() {
  const threadId = state.currentThreadId;
  const hasThread = Boolean(threadId);
  const live = state.liveTurns.get(threadId);
  const running = isThreadRunning(threadId);
  const mirrored = running && live?.mirrored;
  const canCompose = (hasThread || state.drafting) && !mirrored;
  dom.app?.classList.toggle('is-no-thread', !hasThread && !state.drafting);
  const cancelling = hasThread && state.cancelling.has(threadId);
  dom.cancelBtn.hidden = !running || Boolean(mirrored && live.provider !== 'opencode');
  dom.cancelBtn.disabled = cancelling;
  /* The composer stays usable while a turn streams: Enter queues a follow-up. */
  const hasAttachments = state.pendingAttachments.length > 0;
  dom.sendBtn.disabled = !canCompose || state.creating || (!dom.prompt.value.trim() && !hasAttachments);
  dom.prompt.disabled = !canCompose;
  if (dom.attachBtn) dom.attachBtn.disabled = !canCompose;
  dom.cancelBtn.title = cancelling ? 'Stopping…' : 'Stop current turn';
  dom.cancelBtn.setAttribute('aria-label', dom.cancelBtn.title);
  dom.prompt.setAttribute('aria-keyshortcuts', running && !mirrored ? 'Enter Meta+Enter Control+Enter' : 'Enter');
  if (state.drafting) {
    dom.prompt.placeholder = 'What do you want to work on?';
    dom.sendBtn.title = 'Create thread and send';
    dom.sendBtn.setAttribute('aria-label', 'Create thread and send');
  } else if (hasThread) {
    dom.prompt.placeholder = mirrored ? 'Viewing a mirrored agent…'
      : running ? 'Queue a follow-up…' : 'Ask a question or request changes…';
    dom.sendBtn.title = running ? 'Enter to queue · ⌘/Ctrl + Enter to interrupt and steer' : 'Send message';
    dom.sendBtn.setAttribute('aria-label', running ? 'Queue follow-up' : 'Send message');
  } else {
    dom.prompt.placeholder = 'Select or create a thread to start…';
    dom.sendBtn.title = 'Send message';
    dom.sendBtn.setAttribute('aria-label', 'Send message');
  }
  syncMessageEditState();
}

export function clearThread() {
  if (state.drafting) discardNewThreadDraft();
  closeEvents();
  closeSubagentStreams();
  if (state.currentThreadId) {
    /* Clearing the view must not erase the draft: returning restores it.
       A deleted thread is already gone from the list, so never write its
       draft back after pruneThreadState removed it. */
    if (state.threads.some((thread) => thread.id === state.currentThreadId)) {
      setDraft(state.currentThreadId, dom.prompt.value);
    }
    clearPendingUserEchoes(state.currentThreadId);
  }
  flushDrafts();
  state.checkpoint = null;
  dismissToasts();
  state.currentThreadId = null;
  state.currentThread = null;
  state.worktreeMissing = false;
  state.currentChildren = [];
  state.loadingId = null;
  state.detailLoaded = false;
  disposeTurn(state.turn);
  state.turn = null;
  state.lastAssistantText = '';
  state.messages = [];
  state.selection = { provider: '', model: '' };
  clearPendingAttachments();
  renderQuestionModal();

  dom.threadTitle.textContent = 'Select a thread';
  dom.threadTitle.classList.remove('is-renamable');
  renderTopbarMeta();
  renderChildBanner();
  closeModelPicker();
  closeSlashPop();
  renderModelPill();
  hideHandoffPreview();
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
  /* Opening a real thread always abandons an unsaved draft. */
  if (state.drafting) discardNewThreadDraft();
  if (state.currentThreadId === id && (state.detailLoaded || state.loadingId === id)) {
    closeSidebar();
    return;
  }

  /* Switching threads (or projects, via a draft send) scopes the
     code viewer: stale tabs and their large DOM must not leak across contexts. */
  if (id !== state.currentThreadId) {
    dismissToasts();
    resetCodeViewer();
  }

  const listThread = state.threads.find((thread) => thread.id === id);
  /* Keep streaming threads connected in the background; drop idle ones. */
  if (state.activeStreamId && state.activeStreamId !== id && !isThreadRunning(state.activeStreamId)) {
    closeThreadStream(state.activeStreamId);
  }
  closeSubagentStreams();
  /* Drafts are per thread so switching never carries text across conversations. */
  const previousThreadId = state.currentThreadId;
  if (previousThreadId) {
    setDraft(previousThreadId, dom.prompt.value);
    if (previousThreadId !== id) clearPendingUserEchoes(previousThreadId);
  }
  flushDrafts();
  if (id !== previousThreadId) clearPendingAttachments();
  state.checkpoint = null;
  state.currentThreadId = id;
  state.worktreeMissing = false;
  refreshDiffBadge(true);
  state.loadingId = id;
  state.currentThread = listThread || null;
  state.currentChildren = [];
  state.detailLoaded = false;
  disposeTurn(state.turn);
  state.turn = null;
  state.lastAssistantText = '';
  state.messages = [];
  state.selection = { provider: listThread?.provider || '', model: listThread?.model || '' };
  /* Only the selected thread's prompt is ever on screen. */
  renderQuestionModal();
  removeQuickReplies();
  closeModelPicker();
  closeSlashPop();
  hideHandoffPreview();
  syncCommandsForThread(listThread);
  dom.prompt.value = getDraft(id);
  autosize();
  renderContextMeter();

  try { history.replaceState(null, '', `#t=${encodeURIComponent(id)}`); } catch { /* ignore */ }
  closeSidebar();

  dom.threadTitle.textContent = listThread ? displayThreadTitle(listThread.title) : 'Loading…';
  renderTopbarMeta();
  renderModelPill();
  dom.prompt.disabled = false;
  dom.prompt.placeholder = 'Ask a question or request changes…';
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

export async function fetchThreadDetail(id, before = 0) {
  const suffix = before ? `?before=${before}` : '';
  const raw = await api(`/api/threads/${encodeURIComponent(id)}${suffix}`);
  return normalizeThreadDetail(raw, id);
}

async function refreshCheckpoint(id) {
  try {
    const result = await api(`/api/threads/${encodeURIComponent(id)}/checkpoint`);
    renderCheckpoint(id, result.checkpoint);
  } catch { /* Refresh on the next thread load. */ }
}

export function renderCheckpoint(id, checkpoint) {
  if (!dom.messagesInner || state.currentThreadId !== id || isThreadRunning(id)) return;
  state.checkpoint = checkpoint ?? null;
  dom.messagesInner.querySelector('.checkpoint')?.remove();
  if (!checkpoint) return;
  const bar = el('div', 'checkpoint');
  if (checkpoint.notice) {
    bar.appendChild(el('span', '', checkpoint.notice));
  } else if (checkpoint.count) {
    const details = el('details');
    details.appendChild(el('summary', '', `${checkpoint.count} changed file${checkpoint.count === 1 ? '' : 's'}`));
    for (const path of checkpoint.paths) details.appendChild(el('div', 'checkpoint-path', path));
    if (checkpoint.count > checkpoint.paths.length) details.appendChild(el('div', '', 'Showing the first 100 paths.'));
    bar.appendChild(details);
    const label = checkpoint.pending ? 'Resume restore' : checkpoint.undo ? 'Undo revert' : 'Revert changes';
    const button = el('button', 'quick-reply-btn', label);
    button.type = 'button';
    button.addEventListener('click', async () => {
      if (button.disabled || state.currentThreadId !== id || isThreadRunning(id)) return;
      button.disabled = true;
      try {
        await api(`/api/threads/${encodeURIComponent(id)}/revert`, { method: 'POST', body: { id: checkpoint.id } });
        if (state.currentThreadId !== id) return;
        refreshDiffBadge(true);
        await loadThreadDetail(id);
      } catch (error) {
        toast(error.message, 'error');
        button.disabled = false;
        refreshCheckpoint(id);
      }
    });
    bar.appendChild(button);
    bar.appendChild(el('small', '', 'Includes edits you made during this turn. Available until the next turn in this worktree.'));
  }
  if (checkpoint.excluded) bar.appendChild(el('small', '', 'Some paths were excluded, including ignored, sensitive or unsupported files.'));
  dom.messagesInner.appendChild(bar);
}

let detailLoadSeq = 0;
const threadEpoch = new Map();

export async function loadThreadDetail(id, retry = 0) {
  const loadSeq = ++detailLoadSeq;
  const epochAtStart = threadEpoch.get(id) || 0;
  const { thread, messages, hasMore, children, activeTurn, usage, pendingQuestion, queue, queuePaused, checkpoint, worktreeMissing } = await fetchThreadDetail(id);
  if (state.currentThreadId !== id || loadSeq !== detailLoadSeq) return;
  if (!thread) throw new Error('Thread not found.');
  /* A turn started or finished over SSE while this GET was in flight; applying
     the pre-transition snapshot would either wipe the new turn or resurrect a
     stuck streaming bubble. Re-fetch the current state instead. */
  if ((threadEpoch.get(id) || 0) !== epochAtStart && retry < 3) {
    return loadThreadDetail(id, retry + 1);
  }

  state.currentThread = thread;
  state.worktreeMissing = Boolean(worktreeMissing);
  state.currentChildren = children || [];
  state.detailLoaded = true;
  renderWorktreeMissingBanner();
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
  refreshHandoffPreview();
  /* The snapshot replaces every bubble, so optimistic echoes are stale. */
  clearPendingUserEchoes(id);
  renderMessages(messages, hasMore);
  renderCheckpoint(id, checkpoint);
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
  threadEpoch.set(id, (threadEpoch.get(id) || 0) + 1);
  state.runningThreads.delete(id);
  state.cancelling.delete(id);
  state.liveTurns.delete(id);
  const stream = state.streams.get(id);
  if (stream) stream.pendingSnapshot = null;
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

  if (type !== 'subagent_update' && type !== 'done' && type !== 'error' && !isThreadRunning(state.currentThreadId)) {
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
      handleSubagentUpdate(event);
      break;
    case 'done': {
      if (isStaleTurnEvent(state.currentThreadId, event)) return;
      const turn = state.turn && !state.turn.finished ? state.turn : null;
      const threadId = state.currentThreadId;
      const hadThought = Boolean(turn?.thoughtBody?.textContent?.trim() || turn?.thoughtBuffer?.trim());
      const hadSubs = (state.liveTurns.get(threadId)?.subs?.length || 0) > 0;
      const empty = !turn || (!turn.fullText.trim() && turn.tools.size === 0 && !hadThought && !hadSubs);
      const isSubagent = isSubagentThread(threadId);
      const wasActive = isThreadRunning(threadId) || Boolean(state.liveTurns.get(threadId)) || Boolean(turn);
      if (turn) finishTurn(turn);
      endRunning(threadId);
      refreshDiffBadge();
      if (!isSubagent && wasActive) notifyTurnFinished(threadId, event.status || 'done');
      scheduleUsageRefresh();
      if (empty && threadId) {
        loadThreadDetail(threadId).catch(() => { /* keep streamed view */ });
      } else {
        renderQuickReplies();
        refreshCheckpoint(threadId);
        refreshHandoffPreview();
      }
      break;
    }
    case 'error': {
      if (isStaleTurnEvent(state.currentThreadId, event)) return;
      const message = event.error || event.text || 'The turn failed.';
      const threadId = state.currentThreadId;
      const turn = state.turn && !state.turn.finished ? state.turn : null;
      const isSubagent = isSubagentThread(threadId);
      const wasActive = isThreadRunning(threadId) || Boolean(state.liveTurns.get(threadId)) || Boolean(turn);
      if (turn) {
        if (/^starting(?:\.\.\.|…)?$/i.test(turn.textRaw?.trim())) turn.textRaw = '';
        const note = el('div', 'error-note', friendlyError(message));
        note.title = message;
        turn.flow.appendChild(note);
        finishTurn(turn);
      }
      endRunning(threadId, 'error');
      refreshCheckpoint(threadId);
      refreshDiffBadge();
      if (!isSubagent && wasActive) notifyTurnFinished(threadId, 'error', friendlyError(message));
      toast(message, 'error');
      break;
    }
    default:
      break;
  }
}

export function cacheDom() {
  const ids = [
    'app', 'sidebar', 'scrim', 'menuBtn', 'newThreadBtn', 'newThreadKbd', 'brandMark', 'brandName',
    'sidebarToggleBtn', 'sidebarCollapseBtn', 'jumpBtn',
    'threadList', 'threadEmpty', 'resolvedFoot', 'resolvedPop', 'resolvedList', 'rssBadge', 'rssText', 'providerChips',
    'recentsLabel', 'threadSearch', 'threadSearchKbd', 'usageBtn', 'usageWarning', 'usageUpdated',
    'threadTitle', 'crumbRepo', 'crumbRepoSep', 'crumbBranch', 'crumbBranchName', 'crumbBranchSep',
    'cancelBtn',
    'modelPicker', 'modelPillBtn', 'modelPillLabel', 'modelPillEffort',
    'modelPop', 'modelSearch', 'modelList', 'modelCount',
    'messages', 'messagesInner', 'subagentBar', 'childBanner', 'worktreeMissingBanner', 'composer', 'queueBar', 'promptInput', 'sendBtn',
    'composerShell', 'attachmentTray', 'attachBtn', 'attachInput',
    'lightbox', 'lightboxImg', 'lightboxClose',
    'settingsBtn', 'settingsPop', 'notifySwitch', 'replyFontSwitch', 'settingsGitModel', 'settingsConnText', 'drawerBackdrop',
    'mobileAccessBtn', 'mobileStatusPill', 'mobileModal', 'mobileModalClose',
    'mobileEnableSwitch', 'mobileModeTailscale', 'mobileModeLan', 'mobileHint',
    'mobileQrCard', 'mobileQrBox', 'mobileUrlText', 'mobileCopyBtn', 'mobileExpiry', 'mobileRefreshBtn',
    'draftBar', 'draftCwdBtn', 'draftCwdLabel', 'draftWorktreeBadge',
    'draftFolderPop', 'draftProjects', 'draftCwdInput', 'draftBrowseBtn',
    'draftWorktree', 'draftBranchField', 'draftBranch',
    'codeDrawer', 'codeTabs', 'codeFileName', 'codeFilePath', 'codeBody',
    'wrapCodeBtn', 'copyCodeBtn', 'openExternalBtn', 'closeCodeBtn', 'toasts',
    'questionOverlay', 'questionModal', 'questionTitle',
    'questionBody', 'submitQuestionBtn', 'cancelQuestionBtn', 'closeQuestionBtn',
    'mentionPop', 'mentionList', 'mentionFoot', 'slashPop', 'ctxMeter', 'ctxFill', 'ctxText', 'handoffBar', 'handoffPill', 'handoffText',
    'gitMenuBtn', 'gitMenuPop', 'diffBtn', 'diffBadge', 'diffDrawer', 'diffBody', 'diffTotals', 'closeDiffBtn', 'refreshDiffBtn',
    'usageDrawer', 'usageBody',
    'refreshUsageBtn', 'closeUsageBtn',
  ];
  for (const key of Object.keys(dom)) delete dom[key];
  for (const id of ids) dom[id] = document.getElementById(id);
  dom.prompt = dom.promptInput;
  if (dom.brandMark) dom.brandMark.replaceChildren(logoMark(21));
}

/* Global shortcuts must never fire while the user is typing in a rename field,
   the model search, a modal input, etc. The main prompt keeps the new-thread
   shortcut on purpose. */
export function isEditableTarget(target) {
  if (!target) return false;
  if (target === dom.prompt) return false;
  const tag = String(target.tagName || '').toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return true;
  return Boolean(target.isContentEditable);
}

function isStandaloneDisplay() {
  try {
    return Boolean(window.matchMedia?.('(display-mode: standalone)')?.matches);
  } catch {
    return false;
  }
}

/* Alt/Option+Shift+N works everywhere: browsers reserve Ctrl/Cmd+N and
   Ctrl/Cmd+Shift+N, while plain Option+N is a macOS dead key used to type ñ.
   Match event.code so the dead-key character ('Dead' / '˜') still triggers. */
export function isNewThreadShortcut(event) {
  if (!event) return false;
  const keyN = event.code === 'KeyN'
    || (!event.code && String(event.key || '').toLowerCase() === 'n');
  if (!keyN) return false;
  if (event.altKey && event.shiftKey && !event.metaKey && !event.ctrlKey) return true;
  /* Standalone PWA windows have no browser chrome, so the native chord is safe. */
  return isStandaloneDisplay()
    && (event.metaKey || event.ctrlKey)
    && !event.altKey && !event.shiftKey;
}

function scheduleMainFrame(fn) {
  if (typeof requestAnimationFrame === 'function') return requestAnimationFrame(fn);
  if (typeof setTimeout === 'function') return setTimeout(fn, 16);
  fn();
  return 0;
}

export function wireEvents() {
  dom.newThreadBtn.addEventListener('click', () => openDraftThread());
  dom.threadSearch?.addEventListener('input', () => {
    setThreadQuery(dom.threadSearch.value);
  });
  dom.threadSearch?.addEventListener('keydown', (event) => {
    if (event.key !== 'Escape') return;
    event.preventDefault?.();
    event.stopPropagation?.();
    setThreadQuery('');
    if (dom.threadSearch) dom.threadSearch.value = '';
    dom.threadSearch?.blur?.();
  });
  dom.notifySwitch?.addEventListener('click', toggleNotifications);
  dom.replyFontSwitch?.addEventListener('click', toggleReplyFont);
  dom.settingsGitModel?.addEventListener('change', handleSettingsGitModelChange);
  dom.settingsBtn?.addEventListener('click', (event) => { event.stopPropagation(); closeGitMenu(); syncSettingsGitModel(); toggleSettingsPop(); });
  dom.gitMenuBtn.addEventListener('click', (event) => {
    event.stopPropagation();
    closeSettingsPop();
    toggleGitMenu();
  });
  dom.settingsPop?.addEventListener('click', (event) => event.stopPropagation());

  dom.mobileAccessBtn?.addEventListener('click', (event) => {
    event.stopPropagation();
    closeSettingsPop();
    openMobileModal();
  });
  dom.mobileCopyBtn?.addEventListener('click', () => {
    const url = getMobileCopyUrl() || dom.mobileUrlText?.textContent?.trim() || '';
    if (url) copyText(url, dom.mobileCopyBtn);
  });

  dom.menuBtn.addEventListener('click', toggleSidebar);
  dom.sidebarToggleBtn?.addEventListener('click', toggleSidebar);
  dom.sidebarCollapseBtn?.addEventListener('click', () => toggleSidebar());
  dom.scrim.addEventListener('click', closeSidebar);

  /* The Resolved toggle is pinned below the scroll lists, not inside them,
     so it keeps its own listener. Popped up, its rows live in their own
     half-height scroll area above the toggle (see sidebar.js). */
  dom.resolvedFoot?.addEventListener('click', (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target?.closest('.resolved-toggle')) return;
    state.showResolved = !state.showResolved;
    writeStored(RESOLVED_OPEN_KEY, state.showResolved ? '1' : '');
    renderThreads();
  });

  const onThreadListClick = (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target) return;
    if (target.closest('.thread-rename')) return;
    const resolveBtn = target.closest('.thread-resolve-btn');
    if (resolveBtn) {
      event.preventDefault();
      event.stopPropagation();
      toggleResolveThread(resolveBtn.dataset.resolveId);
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
  };

  const onThreadListContextMenu = (event) => {
    const target = event.target instanceof Element ? event.target : null;
    const row = target?.closest('.thread-row');
    const id = row?.querySelector('.thread-open')?.dataset.id;
    if (!id) return;
    event.preventDefault();
    openThreadMenu(id, row);
  };

  const onThreadListDblClick = (event) => {
    const target = event.target instanceof Element ? event.target : null;
    const title = target?.closest('.thread-title');
    if (!title) return;
    const row = title.closest('.thread-row');
    const id = row?.querySelector('.thread-open')?.dataset.id;
    if (!id) return;
    event.preventDefault();
    startSidebarRename(id);
  };

  const onThreadListKeyDown = (event) => {
    if (event.key !== 'Enter' && event.key !== ' ') return;
    const target = event.target instanceof Element ? event.target : null;
    const open = target?.closest('.thread-open');
    if (!open || target.closest('.thread-rename')) return;
    event.preventDefault();
    selectThread(open.dataset.id);
  };

  /* Active and popped-up Resolved rows share one set of list interactions. */
  for (const list of [dom.threadList, dom.resolvedList]) {
    if (!list) continue;
    list.addEventListener('click', onThreadListClick);
    list.addEventListener('contextmenu', onThreadListContextMenu);
    list.addEventListener('dblclick', onThreadListDblClick);
    list.addEventListener('keydown', onThreadListKeyDown);
  }

  dom.threadTitle.addEventListener('dblclick', () => {
    if (state.currentThreadId) startHeaderRename();
  });

  dom.modelPillEffort.addEventListener('click', event => {
    if (cycleEffort()) event.stopPropagation();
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

  /* File links appear in the main transcript and the agent drawer. */
  dom.app?.addEventListener('click', (event) => {
    const target = event.target;
    const link = typeof target?.closest === 'function'
      ? target.closest('a.md-file-link[data-open-target], a[data-preview-image]')
      : null;
    if (!link) return;
    const local = link.dataset.openTarget;
    if (!local && (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey)) return;
    event.preventDefault();
    if (link.dataset.previewImage) {
      // Only attach credentials to the daemon URL we construct ourselves.
      let src = link.href;
      if (local) {
        let path = local;
        if (!/^file:/i.test(local)) {
          try { path = decodeURIComponent(local); } catch { /* literal percent */ }
        }
        const qs = new URLSearchParams({ target: path, cwd: state.currentThread?.cwd || '' });
        src = attachmentSrc(`/api/image?${qs}`);
      }
      openLightbox(src, link.textContent);
      return;
    }
    openCodeTarget(local);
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

  dom.lightboxImg?.addEventListener('error', async () => {
    const src = dom.lightboxImg.getAttribute('src');
    if (!src) return;
    closeLightbox();
    // An <img> error hides HTTP details. Only diagnose our own failed
    // previews, without transferring the image again or forwarding a token.
    if (src.startsWith('/api/image?')) {
      const qs = new URLSearchParams(src.slice('/api/image?'.length));
      qs.delete('token');
      qs.set('check', '1');
      try {
        await api(`/api/image?${qs}`);
      } catch (err) {
        toast(err.message, 'error');
        return;
      }
      toast('The browser could not decode this image.', 'error');
      return;
    }
    toast('Could not load image. Check the link or access permissions.', 'error');
  });
  dom.lightboxClose?.addEventListener('click', closeLightbox);
  dom.lightbox?.addEventListener('click', (event) => {
    if (event.target === dom.lightbox) closeLightbox();
  });

  dom.prompt.addEventListener('input', () => {
    autosize();
    if (state.currentThreadId) setDraft(state.currentThreadId, dom.prompt.value, true);
    setRunningUI();
    updateSlashPop();
    updateMentions();
  });
  dom.prompt.addEventListener('blur', closeMentions);
  dom.prompt.addEventListener('focus', closeModelPicker);
  dom.prompt.addEventListener('click', closeMentions);

  dom.prompt.setAttribute('aria-controls', 'slashPop');
  dom.prompt.setAttribute('aria-expanded', 'false');
  dom.prompt.setAttribute('aria-autocomplete', 'list');

  dom.prompt.addEventListener('compositionstart', () => { runtime.composing = true; });
  dom.prompt.addEventListener('compositionend', () => { runtime.composing = false; });

  dom.prompt.addEventListener('keydown', handlePromptKey);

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
  let messagesScrollFrame = 0;
  dom.messages?.addEventListener('scroll', () => {
    if (messagesScrollFrame) return;
    messagesScrollFrame = scheduleMainFrame(() => {
      messagesScrollFrame = 0;
      updateJumpButton();
      const first = dom.messagesInner?.firstElementChild;
      if (dom.messages.scrollTop <= 60 && first?.classList.contains('history-more')) first.click();
    });
  }, { passive: true });

  dom.subagentBar?.addEventListener('click', toggleAgentDrawer);

  dom.diffBtn.addEventListener('click', () => {
    dom.diffDrawer.showModal();
    loadDiff();
  });
  dom.refreshDiffBtn.addEventListener('click', loadDiff);
  dom.closeDiffBtn.addEventListener('click', () => dom.diffDrawer.close());
  dom.diffDrawer.addEventListener('click', (event) => {
    if (event.target === dom.diffDrawer && event.clientX < dom.diffDrawer.getBoundingClientRect().left) dom.diffDrawer.close();
  });
  dom.diffDrawer.addEventListener('close', () => dom.diffBody.replaceChildren());
  dom.ctxMeter?.addEventListener('click', openUsageDrawer);
  dom.handoffPill?.addEventListener('click', toggleHandoffText);
  dom.usageBtn?.addEventListener('click', openUsageDrawer);
  dom.refreshUsageBtn?.addEventListener('click', () => loadUsage({ refresh: true }));
  dom.closeUsageBtn?.addEventListener('click', () => closeUsageDrawer());
  dom.closeCodeBtn.addEventListener('click', () => closeCodeViewer());
  dom.wrapCodeBtn?.addEventListener('click', () => toggleCodeWrap());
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

  dom.draftCwdBtn.addEventListener('click', (event) => {
    event.stopPropagation();
    toggleDraftFolderPop();
  });
  dom.draftFolderPop.addEventListener('click', (event) => event.stopPropagation());
  dom.draftWorktree.addEventListener('change', () => setDraftWorktree(dom.draftWorktree.checked));
  dom.draftBranch.addEventListener('input', () => setDraftBranch(dom.draftBranch.value));
  dom.draftBrowseBtn?.addEventListener('click', browseDraftFolder);
  dom.draftCwdInput.addEventListener('keydown', (event) => {
    if (event.key === 'Enter') {
      event.preventDefault();
      setDraftCwd(dom.draftCwdInput.value);
      closeDraftFolderPop();
      dom.prompt?.focus();
    } else if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeDraftFolderPop();
      dom.prompt?.focus();
    }
  });
  /* One outside-click dispatcher for every dismissible popover. */
  document.addEventListener('click', (event) => {
    const target = event.target instanceof Node ? event.target : null;
    if (target && dom.messages?.contains(target)) closeAgentPane();
    if (modelPick.open && !(target && dom.modelPicker?.contains(target))) closeModelPicker();
    if (slashPick.open && !(target && (dom.slashPop?.contains(target) || dom.prompt?.contains(target)))) closeSlashPop();
    if (draftFolderOpen() && !(target && dom.draftBar?.contains(target))) closeDraftFolderPop();
    if (!dom.gitMenuPop.hidden && !dom.gitMenuPop.contains(target)) closeGitMenu();
    if (dom.settingsPop && !dom.settingsPop.hidden && !(target && dom.settingsPop.contains(target))) closeSettingsPop();
  });

  document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape' && dom.mobileModal && !dom.mobileModal.hidden) {
      closeMobileModal();
      return;
    }
    if (event.key === 'Escape' && !dom.gitMenuPop.hidden) {
      closeGitMenu();
      dom.gitMenuBtn.focus();
      return;
    }
    if (dom.diffDrawer.open) return;
    if (handleQuestionKey(event)) return;
    if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey && event.key.toLowerCase() === 'm') {
      event.preventDefault();
      closeSlashPop();
      toggleModelPicker();
      if (!modelPick.open) dom.prompt.focus();
      return;
    }
    if (dom.usageDrawer?.classList.contains('is-open')) {
      if (event.key === 'Escape') closeUsageDrawer();
      return;
    }
    if (isNewThreadShortcut(event)) {
      if (isEditableTarget(event.target)) return;
      event.preventDefault();
      openDraftThread();
      return;
    }
    if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey
      && String(event.key).toLowerCase() === 'b') {
      if (isEditableTarget(event.target)) return;
      event.preventDefault();
      toggleSidebar();
      return;
    }
    if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey
      && String(event.key).toLowerCase() === 'k') {
      if (isEditableTarget(event.target)) return;
      event.preventDefault();
      /* A collapsed sidebar is inert, so focusing the search input would be a
         no-op: expand it first. */
      toggleSidebarCollapsed(false);
      dom.threadSearch?.focus?.();
      dom.threadSearch?.select?.();
      return;
    }
    if (event.key !== 'Escape') return;
    if (document.querySelector('.thread-menu')) {
      closeThreadMenu();
      return;
    }
    if (dom.settingsPop && !dom.settingsPop.hidden) {
      closeSettingsPop();
      dom.settingsBtn?.focus?.();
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
    if (draftFolderOpen()) {
      closeDraftFolderPop();
      dom.prompt?.focus();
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
    if (state.drafting && !dom.prompt.value.trim()) {
      closeDraft();
      return;
    }
    if (dom.codeDrawer?.classList.contains('is-open')) {
      closeCodeViewer();
      return;
    }
    if (dom.sidebar.classList.contains('is-open')) closeSidebar();
    else closeAgentPane();
  });

  window.addEventListener('online', () => {
    loadHealth();
    loadThreads();
  });
  window.addEventListener('offline', () => {
    if (!state.esOpen) setConn('offline', 'offline');
  });
  window.addEventListener('beforeunload', () => {
    flushDrafts();
    closeAllStreams();
  });
  let windowResizeFrame = 0;
  window.addEventListener('resize', () => {
    if (windowResizeFrame) return;
    windowResizeFrame = scheduleMainFrame(() => {
      windowResizeFrame = 0;
      if (window.innerWidth > 768) closeSidebar();
    });
  });

  /* Coming back to the tab (or the network) can leave stale running state and
     a suspended mobile EventSource: reconnect streams and resync everything. */
  function refreshAfterResume(force = false) {
    const now = Date.now();
    if (!force && now - lastVisibilityRefreshAt < VISIBILITY_REFRESH_MIN_MS) return;
    lastVisibilityRefreshAt = now;
    const hasCurrentStream = Boolean(state.currentThreadId && state.streams.has(state.currentThreadId));
    reconnectActiveStreams(force);
    refreshDiffBadge();
    loadHealth();
    loadThreads();
    if (state.currentThreadId && !hasCurrentStream) {
      loadThreadDetail(state.currentThreadId).catch(() => { /* keep streamed view */ });
    }
  }

  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    refreshAfterResume();
  });
  window.addEventListener('pageshow', (event) => {
    if (!event?.persisted) return;
    refreshAfterResume(true);
  });
}

// Keep rapid effort switches in click order while updating the pill immediately.
let modelWrites = Promise.resolve();

export async function changeModel(selection) {
  if (!selection?.provider || !selection?.model) return;
  const previous = { ...state.selection };
  const requested = { provider: selection.provider, model: selection.model };
  state.selection = requested;
  writeStored(LAST_MODEL_KEY, JSON.stringify(state.selection));
  renderModelPill();
  renderThreadMeta();

  const threadId = state.currentThreadId;
  if (!threadId) return;

  /* Switching providers while a turn is running cannot PATCH the active turn
     (the server returns 409), but the composer can still target the new
     provider for the next queued or steered prompt. */
  if (isThreadRunning(threadId) && state.currentThread?.provider && selection.provider !== state.currentThread.provider) {
    toast(`Next prompt: ${providerLabel(selection.provider)} · ${modelLabel(selection.provider, selection.model)}`, 'info', 2200);
    refreshHandoffPreview();
    return;
  }

  try {
    const write = modelWrites.then(() => patchThread(threadId, { active_provider: selection.provider, active_model: selection.model }));
    modelWrites = write.catch(() => {});
    await write;
    if (state.currentThread?.id === threadId) {
      state.currentThread.provider = selection.provider;
      state.currentThread.model = selection.model;
    }
    if (state.selection !== requested) return;
    renderThreads();
    refreshHandoffPreview();
    toast(`${providerLabel(selection.provider)} · ${modelLabel(selection.provider, selection.model)}`, 'info', 2200);
  } catch (err) {
    if (state.currentThreadId === threadId && state.selection === requested) {
      state.selection = previous;
      writeStored(LAST_MODEL_KEY, JSON.stringify(previous));
      renderModelPill();
      renderThreadMeta();
    }
    toast(err.message || 'Could not switch model.', 'error');
  }
}

export async function patchThread(threadId, body) {
  return api(`/api/threads/${encodeURIComponent(threadId)}`, { method: 'PATCH', body });
}

export function startHealthTimer() {
  clearInterval(state.healthTimer);
  state.healthTimer = setInterval(() => {
    if (!document.hidden) loadHealth();
  }, HEALTH_MS);
}

/* ------------------------------------------------------------------- boot */

export async function boot() {
  if (migrateLegacyStorage()) reloadStoredState();
  cacheDom();
  /* Consume #pair=<code> before any authenticated API call runs. */
  const pairing = await handleInitialPairing();
  if (pairing?.paired) toast('Phone paired with this computer.', 'info');
  else if (pairing?.error) toast(pairing.error, 'error');
  applySidebarState();
  wireEvents();
  registerServiceWorker();
  initMobileViewport();
  bindMobileModal();
  refreshMobileStatus().catch(() => {});
  installAudioUnlock();
  renderNotifyButton();
  applyReplyFont();
  autosize();
  setRunningUI();

  await Promise.allSettled([loadHealth(), loadModels(), loadPrefs()]);
  syncSettingsGitModel();
  loadUsage();

  await loadThreads();
  await loadProjects({ render: false });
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
  console.error('ramen UI failed to start', err);
  const box = el('div', 'error-note');
  box.textContent = `UI failed to start: ${err?.message || err}`;
  const target = document.getElementById('messagesInner');
  if (target) target.replaceChildren(box);
});
