/* acp-connector web UI — commands module. Native ES module, zero build step. */
import { LAST_CWD_KEY, dom, el, readStored, setDraft, slashPick, state, toast, runtime } from './state.js';
import { api } from './api.js';
import { normalizeCommand } from './normalize.js';
import { toggleResolveThread } from './sidebar.js';
import { openUsageDrawer } from './drawers.js';
import { setRunningUI } from './main.js';
import { autosize } from './composer.js';
import { openDraftThread } from './draft.js';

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
  const resolved = activeThreadResolved();
  const commands = currentCommands().filter(cmd => {
    if (!isSupportedCommand(cmd)) return false;
    if (cmd.name === 'resolve' || cmd.name === 'reopen') {
      return Boolean(state.currentThreadId) && !state.drafting && (cmd.name === 'reopen') === resolved;
    }
    return true;
  });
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
