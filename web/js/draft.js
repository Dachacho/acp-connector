import { submittedMentions, storeMentions } from './mentions.js';
/* acp-connector web UI — draft module. Native ES module, zero build step. */
import { closeSubagentStreams } from './subagents.js';
import { logoMark } from './logo.js';
import { LAST_CWD_KEY, LAST_MODEL_KEY, basename, dismissToasts, dom, el, firstSelection, readStored, setDraft, state, toast, writeStored } from './state.js';
import { api } from './api.js';
import { closeSidebar, loadThreads, pickFolder, renderThreads, threadIdFromResponse } from './sidebar.js';
import { renderEmptyState, renderTopbarMeta, selectThread, setRunningUI } from './main.js';
import { renderModelPill, closeModelPicker } from './model-picker.js';
import { loadCommands, syncCommandsForThread, closeSlashPop } from './commands.js';
import { renderQuestionModal } from './questions.js';
import { autosize, revokeAttachmentUrls, clearPendingAttachments, hideHandoffPreview, renderAttachmentTray, sendMessage } from './composer.js';
import { disposeTurn } from './timeline.js';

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
  wrap.appendChild(logoMark(38));
  wrap.appendChild(el('h2', '', 'What are we building?'));
  if (!draftCwd()) wrap.appendChild(el('p', 'draft-hint', 'Choose a project folder to get started.'));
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
  closeSubagentStreams();
  dismissToasts();
  state.drafting = true;
  state.draft = { cwd, worktree: false, branch: '' };
  state.checkpoint = null;
  state.currentThreadId = null;
  state.currentThread = null;
  state.currentChildren = [];
  state.loadingId = null;
  state.detailLoaded = false;
  disposeTurn(state.turn);
  state.turn = null;
  state.lastAssistantText = '';
  state.messages = [];
  state.selection = draftSelection();
  clearPendingAttachments();
  closeModelPicker();
  closeSlashPop();
  hideHandoffPreview();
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
  renderTopbarMeta();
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

export async function sendDraftMessage() {
  if (state.creating) return;
  const cwd = draftCwd();
  const content = dom.prompt.value.trim();
  const modelMentions = submittedMentions(content);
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
    storeMentions(modelMentions);
    await sendMessage();
    if (worktree) toast(branch ? `Thread created on ${branch}` : 'Thread created on a new worktree', 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not create thread.', 'error');
  } finally {
    state.creating = false;
    setRunningUI();
  }
}
