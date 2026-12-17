/* ramen web UI — state module. Native ES module, zero build step. */
import { api } from './api.js';
import { closeThreadStream } from './streams.js';
import { clearPendingUserEchoes } from './composer.js';

/* Every localStorage key starts with this; LEGACY_STORAGE_PREFIX is the
   pre-rename one, copied over once by migrateLegacyStorage(). */
export const STORAGE_PREFIX = 'ramen.';
export const LEGACY_STORAGE_PREFIX = 'acp-connector.';

export const TOKEN_KEY = 'ramen.token';

export const LAST_CWD_KEY = 'ramen.cwd';

export const RECENT_KEY = 'ramen.recentModels';

export const LAST_MODEL_KEY = 'ramen.lastModel';

export const PINNED_KEY = 'ramen.pinnedModels';

export const RESOLVED_OPEN_KEY = 'ramen.showResolved';
export const SIDEBAR_KEY = 'ramen.sidebarCollapsed';
export const NOTIFY_KEY = 'ramen.notifications';
export const REPLY_FONT_KEY = 'ramen.replyFont';

export const DRAFT_PREFIX = 'ramen.draft.';

export const MAX_DRAFT_CHARS = 100000;

export const HEALTH_MS = 15000;

export const RECENT_LIMIT = 5;

/* Models are discovered while OpenCode warms up; retry until the full list lands. */
export const MODELS_RETRY_MS = 2000;

export const MODELS_RETRY_MAX = 6;

/* SSE reconnects are rebuilt by hand so the `after` cursor stays fresh. */
export const STREAM_RETRY_MS = 1200;

export const STREAM_RETRY_MAX_MS = 8000;

/* A silently dead SSE connection is detected when no ping/event arrives for
   >2x the server's 15s heartbeat; resume reconnects anything inactive longer. */
export const STREAM_STALE_MS = 40000;

export const STREAM_RESUME_STALE_MS = 25000;

/* A sequence gap triggers a snapshot; throttle so a bad cursor cannot loop. */
export const RESYNC_MIN_MS = 800;

/* Give up on offsets for a thread after this many consecutive snapshots. */
export const OFFSET_GAP_RESYNCS = 3;

export const STREAM_TYPES = ['text_delta', 'thought_delta', 'tool_start', 'tool_end', 'subagent_update', 'thread_updated', 'usage_update', 'snapshot_required', 'done', 'error', 'question', 'question_resolved', 'queue_updated', 'user_message'];

export const PROVIDER_ORDER = ['acp', 'claude', 'opencode', 'codex'];

export const PROVIDER_LABELS = { acp: 'Antigravity', claude: 'Claude', opencode: 'OpenCode', codex: 'Codex' };

export const PROVIDER_SECTIONS = { acp: 'Antigravity (ACP)', claude: 'Claude Code', opencode: 'OpenCode', codex: 'Codex' };

export const IS_MAC = /Mac|iPhone|iPad/i.test(navigator.platform || navigator.userAgent || '');

/* Ctrl/Cmd+N is reserved by every browser for a new window (only free in a
   standalone PWA), and Ctrl/Cmd+Shift+N opens a private window. Alt/Option+
   Shift+N is free across Chrome, Safari, Firefox, Edge, and Arc; on macOS
   Option+Shift+N is a dead-key chord, so handlers must match event.code. */
export const NEW_THREAD_HINT = IS_MAC ? '⌥⇧N' : 'Alt+Shift+N';

export const FALLBACK_MODELS = [
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4.1-flash', label: 'DeepSeek V4.1 Flash' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4-pro', label: 'DeepSeek V4 Pro' },
];

/* Image attachments: keep the client in lockstep with the server bounds in
   internal/httpapi/attachments.go so oversized uploads fail before the wire. */
export const ATTACHMENT_TYPES = ['image/png', 'image/jpeg', 'image/webp', 'image/gif'];

export const MAX_ATTACHMENTS = 4;

export const MAX_ATTACHMENT_BYTES = 5 * 1024 * 1024;

/* Effort variants collapse into one row: "gemini-4-neon-high" and
   "Gemini 4 Neon (High)" both mean effort=High on model gemini-4-neon. */
export const EFFORTS = [
  { key: 'xhigh', re: /(?:[-_.\s]|\(|\b)(?:xhigh|x-high|extra-high)\)?$/i },
  { key: 'high', re: /(?:[-_.\s]|\(|\b)high\)?$/i },
  { key: 'medium', re: /(?:[-_.\s]|\(|\b)(?:medium|med)\)?$/i },
  { key: 'low', re: /(?:[-_.\s]|\(|\b)low\)?$/i },
];

export const EFFORT_ORDER = ['default', 'low', 'medium', 'high', 'xhigh', 'max', 'ultra', 'persistent'];

export const EFFORT_LABELS = { low: 'Low', medium: 'Med', high: 'High', xhigh: 'XHigh', max: 'Max', ultra: 'Ultra', persistent: 'Persistent' };

/* ------------------------------------------------------------------ state */

export const state = {
  models: [],
  threads: [],
  projects: [],
  projectsLoaded: false,
  selection: { provider: '', model: '' },
  /* Unsaved new thread composed in the main pane: nothing hits the server
     until the first message is sent. */
  drafting: false,
  draft: null, // { cwd, worktree, branch }
  draftReturnId: null,
  currentThreadId: null,
  checkpoint: null,
  currentThread: null,
  worktreeMissing: false,
  currentChildren: [],
  loadingId: null,
  loadPromise: null,
  detailLoaded: false,
  creating: false,
  /* Running turns are tracked per thread: switching threads while another one
     streams must never lock the composer. */
  runningThreads: new Set(),
  cancelling: new Set(),
  streams: new Map(), // threadId -> { es, open, reconnected, retry, closed }
  /* Child threads streamed solely because an expanded subagent card needs live
     inline updates. Kept apart from main/background streams so lifecycle
     operations can tear them down without touching running threads. */
  subagentStreams: new Set(), // childThreadId
  activeStreamId: null,
  /* Resume cursors: `after` on EventSource + idempotent drop of replays. */
  lastSeq: new Map(), // threadId -> highest seq applied
  resyncAt: new Map(), // threadId -> timestamp of last snapshot resync
  offsetGaps: new Map(), // threadId -> consecutive offset mismatches
  /* child thread lookup for subagent cards: parentId -> Map(title -> childId) */
  subagentChildren: new Map(),
  /* In-flight turn state per thread. Updated on every SSE event, even while the
     thread is in the background, so switching back (or reconnecting) resumes
     the exact stream instead of restarting it. */
  liveTurns: new Map(), // threadId -> live turn record
  messages: [], // normalized messages for the current thread
  pendingQuestions: new Map(), // threadId -> pending ask_question prompt
  /* Per-thread prompt queues, hydrated from GET thread and kept live by SSE. */
  queues: new Map(), // threadId -> { items, paused }
  /* Optimistically rendered user bubbles awaiting their user_message echo. */
  pendingUserEchoes: [], // { threadId, text, node }
  /* Images staged in the composer for the current thread. */
  pendingAttachments: [], // { id, name, mimeType, size, file, url }
  turn: null,
  lastAssistantText: '',
  drafts: new Map(),
  esOpen: false,
  health: null,
  healthTimer: 0,
  token: readStored(TOKEN_KEY),
  tokenPrompted: false,
  recentModels: readList(RECENT_KEY),
  defaultDelegateProvider: '',
  defaultDelegateModel: '',
  gitProvider: '',
  gitModel: '',
  pinnedModels: readList(PINNED_KEY),
  showResolved: readStored(RESOLVED_OPEN_KEY) === '1',
  sidebarCollapsed: readStored(SIDEBAR_KEY) === '1',
  /* /api/models reported fallback:true — at least one provider served a
     placeholder list. The provider names decide which health transition may
     trigger a refresh (Codex signed out is not an OpenCode boot retry). */
  modelsFallback: false,
  modelsFallbackProviders: [],
  /* Slash palette and usage telemetry caches, keyed for cheap re-renders. */
  commands: new Map(), // cwd -> normalized CommandInfo[]
  commandsPending: new Map(), // cwd -> Promise
  threadUsage: new Map(), // threadId -> normalized usage
  handoffPreview: null, // HandoffReport + {provider, threadId} for the composer pill
  usageSummary: null,
};

export const dom = {};

/* Mutable scalars shared across modules. ES module imports are read-only
   bindings, so cross-module timers/counters live on one exported object
   instead of being reassigned from several files. */
export const runtime = {
  composing: false,
  usageTimer: 0,
  usageRefreshTimer: 0,
  threadsRefreshTimer: 0,
  turnSeq: 0,
  questionSubmitting: false,
  modelsRetryTimer: 0,
  modelsRetryCount: 0,
  localAttachmentSeq: 0,
  collectingPersistedSubs: false,
  queueEditId: '',
  collapsedQueueId: '',
};

export const slashPick = { open: false, active: 0, rows: [], query: '' };

export const modelPick = { open: false, query: '', active: -1, rows: [] };

/* Persisted subagent cards (role "system" + JSON) currently on screen, keyed
   by task id and child thread id so live updates never duplicate them. */
export const persistedSubCards = new Map();

/* -------------------------------------------------------------- dom utils */

export function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

export const ICONS = {
  commit: ['M2 12h5m10 0h5M7 12a5 5 0 1 0 10 0 5 5 0 1 0-10 0'],
  push: ['M12 17V3m-6 6 6-6 6 6M4 16v5h16v-5'],
  pr: ['M6 8v8m12 0V9q0-4-4-4h-2m3-3-3 3 3 3', 'M3 5a3 3 0 1 0 6 0 3 3 0 1 0-6 0M3 19a3 3 0 1 0 6 0 3 3 0 1 0-6 0M15 19a3 3 0 1 0 6 0 3 3 0 1 0-6 0'],
  merge: ['M6 8v8M6 8q1 10 10 10', 'M3 5a3 3 0 1 0 6 0 3 3 0 1 0-6 0M3 19a3 3 0 1 0 6 0 3 3 0 1 0-6 0M16 18a3 3 0 1 0 6 0 3 3 0 1 0-6 0'],
  queue: ['M3 6h2m4 0h12M3 12h2m4 0h12M3 18h2m4 0h8'],
  pencil: ['m15 5 4 4M4 20l4-1L21 6l-4-4L4 15z'],
  cross: ['M6 6l12 12M18 6 6 18'],
  folder: ['M3 6a2 2 0 0 1 2-2h5l2 3h7a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2Z'],
  copy: ['M9 9h12v12H9zM5 15H3V3h12v2'],
  wrap: ['M3 5h18M3 11h14a4 4 0 0 1 0 8h-6m3-3-3 3 3 3M3 18h3'],
  thread: ['M7 4h10a4 4 0 0 1 4 4v7a4 4 0 0 1-4 4h-6l-6 3v-4a4 4 0 0 1-2-3V8a4 4 0 0 1 4-4Z'],
  branch: ['M6 3v12a4 4 0 0 0 4 4h5M6 8h9', 'M15 5h6v6h-6zM15 16h6v6h-6z'],
  pulse: ['M2 12h5l3-8 4 16 3-8h5'],
  star: ['M12 3l2.9 5.8 6.4 1-4.7 4.5 1.1 6.4-5.7-3-5.7 3 1.1-6.4-4.7-4.5 6.4-1Z'],
  acp: ['M12 2c1 6 4 9 10 10-6 1-9 4-10 10-1-6-4-9-10-10 6-1 9-4 10-10Z'],
  codex: ['m5 6 6 6-6 6M13 18h7'],
  claude: ['M12 3v18M3 12h18M5.6 5.6l12.8 12.8M18.4 5.6 5.6 18.4'],
  opencode: ['M12 2 22 7 12 12 2 7Z','m2 12 10 5 10-5M2 17l10 5 10-5'],
  trash: ['M4 7h16', 'M10 11v6', 'M14 11v6', 'M6 7l1 13h10l1-13', 'M9 7V4h6v3'],
  check: ['M20 6L9 17l-5-5'],
  reopen: ['M3 12a9 9 0 1 0 3-6.7L3 8', 'M3 3v5h5'],
  chevron: ['M9 6l6 6-6 6'],
};

const SVG_NS = 'http://www.w3.org/2000/svg';

export function svgIcon(name, cls = 'ic') {
  const svg = document.createElementNS(SVG_NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.8');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  if (cls) svg.setAttribute('class', cls);
  const paths = ICONS[name];
  if (paths) {
    for (let i = 0; i < paths.length; i += 1) {
      const path = document.createElementNS(SVG_NS, 'path');
      path.setAttribute('d', paths[i]);
      svg.appendChild(path);
    }
  }
  return svg;
}

/* Copy pre-rename "acp-connector.*" keys (API token, drafts, pinned models,
   settings) to "ramen.*" once, then drop the old ones. A key already set
   under the new name wins. boot() runs it first, then reloadStoredState(). */
export function migrateLegacyStorage(store = globalThis.localStorage) {
  try {
    if (!store || typeof store.key !== 'function') return 0;
    const legacy = [];
    for (let i = 0; i < store.length; i += 1) {
      const key = store.key(i);
      if (key && key.startsWith(LEGACY_STORAGE_PREFIX)) legacy.push(key);
    }
    for (const key of legacy) {
      const next = STORAGE_PREFIX + key.slice(LEGACY_STORAGE_PREFIX.length);
      const value = store.getItem(key);
      if (store.getItem(next) === null && value !== null) store.setItem(next, value);
      store.removeItem(key);
    }
    return legacy.length;
  } catch { return 0; }
}

/* Re-read the state fields seeded from localStorage at import time, after
   boot's migrateLegacyStorage() may have moved them. */
export function reloadStoredState() {
  state.token = readStored(TOKEN_KEY);
  state.recentModels = readList(RECENT_KEY);
  state.pinnedModels = readList(PINNED_KEY);
  state.showResolved = readStored(RESOLVED_OPEN_KEY) === '1';
  state.sidebarCollapsed = readStored(SIDEBAR_KEY) === '1';
}

export function readStored(key) {
  try { return localStorage.getItem(key) || ''; } catch { return ''; }
}

export function writeStored(key, value) {
  try { if (value) localStorage.setItem(key, value); else localStorage.removeItem(key); } catch { /* ignore */ }
}

export function readList(key) {
  try {
    const raw = JSON.parse(localStorage.getItem(key) || '[]');
    return Array.isArray(raw) ? raw.filter((item) => typeof item === 'string' && item) : [];
  } catch { return []; }
}

export function writeList(key, list) {
  try { localStorage.setItem(key, JSON.stringify(list || [])); } catch { /* ignore */ }
}

/* Per-thread composer drafts persist as text only in localStorage so a reload
   restores them; attachment bytes/blob URLs are never stored. The unsaved
   new-thread draft has no id and stays memory-only. */
export function draftKey(threadId) {
  return `${DRAFT_PREFIX}${threadId || ''}`;
}

export const DRAFT_DEBOUNCE_MS = 250;

const pendingDraftWrites = new Map(); /* threadId -> { value, timer } */

function cancelPendingDraftWrite(threadId) {
  const pending = pendingDraftWrites.get(threadId);
  if (!pending) return;
  if (pending.timer) {
    try { clearTimeout(pending.timer); } catch { /* ignore */ }
  }
  pendingDraftWrites.delete(threadId);
}

/* In-memory drafts update synchronously; localStorage writes can be deferred
   for typing bursts and flushed by the caller on send/switch/unload. */
export function setDraft(threadId, text, defer = false) {
  if (!threadId) return;
  const value = String(text || '').slice(0, MAX_DRAFT_CHARS);
  if (value) state.drafts.set(threadId, value);
  else state.drafts.delete(threadId);
  if (!defer) {
    cancelPendingDraftWrite(threadId);
    writeStored(draftKey(threadId), value);
    return;
  }
  let pending = pendingDraftWrites.get(threadId);
  if (!pending) {
    pending = { value, timer: 0 };
    pendingDraftWrites.set(threadId, pending);
    pending.timer = setTimeout(() => {
      const current = pendingDraftWrites.get(threadId);
      if (!current || current !== pending) return;
      pendingDraftWrites.delete(threadId);
      writeStored(draftKey(threadId), current.value);
    }, DRAFT_DEBOUNCE_MS);
  }
  pending.value = value;
}

export function flushDraft(threadId) {
  if (!threadId) return;
  const pending = pendingDraftWrites.get(threadId);
  if (!pending) return;
  cancelPendingDraftWrite(threadId);
  writeStored(draftKey(threadId), pending.value);
}

export function flushDrafts() {
  for (const threadId of [...pendingDraftWrites.keys()]) flushDraft(threadId);
}

export function getDraft(threadId) {
  if (!threadId) return '';
  if (state.drafts.has(threadId)) return state.drafts.get(threadId) || '';
  return readStored(draftKey(threadId));
}

export function discardDraft(threadId) {
  if (!threadId) return;
  cancelPendingDraftWrite(threadId);
  state.drafts.delete(threadId);
  writeStored(draftKey(threadId), '');
  writeStored('ramen.mentions.' + threadId, '');
}

/* ------------------------------------------------------------------ api */

export function providerLabel(provider) {
  const key = String(provider || '').toLowerCase();
  if (PROVIDER_LABELS[key]) return PROVIDER_LABELS[key];
  if (!key) return 'unknown';
  return key.charAt(0).toUpperCase() + key.slice(1);
}

/* Search aliases so `@claude`, `@codex`, `@opencode`, `@acp` and `@gemini`
   all find the right provider groups from the mention picker. */
export const PROVIDER_ALIASES = {
  acp: 'antigravity acp agy gemini',
  claude: 'claude anthropic',
  opencode: 'opencode go',
  codex: 'codex openai',
};

export function providerAliases(provider) {
  return PROVIDER_ALIASES[String(provider || '').toLowerCase()] || '';
}

export function modelLabel(provider, id) {
  if (!id) return '';
  const idText = String(id);
  const effortAt = idText.indexOf('#effort=');
  const hasEffort = effortAt >= 0;
  const baseId = hasEffort ? idText.slice(0, effortAt) : '';
  const models = state.models;
  let found = null;
  let base = null;
  if (Array.isArray(models)) {
    for (let i = 0; i < models.length; i += 1) {
      const model = models[i];
      if (!model || model.provider !== provider) continue;
      if (!found && model.id === id) {
        found = model;
        if (model.label) return model.label;
      }
      if (hasEffort && !base && model.id === baseId) base = model;
      if (found && (!hasEffort || base)) break;
    }
  }
  if (found?.label) return found.label;
  if (hasEffort) {
    if (base?.label) return base.label;
    return baseId;
  }
  return found?.label || id;
}

export function firstSelection() {
  const first = state.models[0] || FALLBACK_MODELS[0];
  return { provider: first.provider, model: first.id };
}

let clockFormatter = null;

export function formatClock(ms) {
  if (!ms) return '';
  try {
    if (!clockFormatter) {
      clockFormatter = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit' });
    }
    return clockFormatter.format(new Date(ms));
  } catch { return ''; }
}

export function relativeTime(ms) {
  if (!ms) return '';
  const delta = Date.now() - ms;
  if (delta < 60e3) return 'now';
  if (delta < 3.6e6) return `${Math.floor(delta / 60e3)}m`;
  if (delta < 86.4e6) return `${Math.floor(delta / 3.6e6)}h`;
  return `${Math.floor(delta / 86.4e6)}d`;
}

const STATE_TRAILING_SLASH_RE = /\/+$/;
const SAFE_HTTP_URL_RE = /^https?:\/\//i;
const TRUTHY_STATUS_RE = /^(ok|ready|up|true|connected|available|running)$/i;
const HASH_THREAD_RE = /^#t=(.+)$/;

export function basename(path) {
  const clean = String(path || '').replace(STATE_TRAILING_SLASH_RE, '');
  const idx = clean.lastIndexOf('/');
  return idx >= 0 ? clean.slice(idx + 1) : clean;
}

/* Compact token counters: 14700 -> 14.7k, 1000000 -> 1M. */
export function formatCompact(value) {
  const n = Number(value) || 0;
  const abs = Math.abs(n);
  const trim = (v) => String(Number(v.toFixed(1)));
  if (abs >= 1e9) return `${trim(n / 1e9)}B`;
  if (abs >= 1e6) return `${trim(n / 1e6)}M`;
  if (abs >= 1e3) return `${trim(n / 1e3)}k`;
  return String(Math.round(n));
}

export function formatCost(value) {
  const n = Number(value) || 0;
  if (n <= 0) return '$0';
  if (n < 0.01) return '<$0.01';
  return `$${n.toFixed(2)}`;
}

export function bucketTotal(bucket) {
  const total = Number(bucket?.totalTokens) || 0;
  if (total > 0) return total;
  return (Number(bucket?.inputTokens) || 0) + (Number(bucket?.outputTokens) || 0);
}

export function clampPercent(value) {
  const n = Number(value);
  if (!Number.isFinite(n)) return 0;
  return Math.max(0, Math.min(100, n));
}

export function safeHttpUrl(value) {
  const raw = String(value || '').trim();
  return SAFE_HTTP_URL_RE.test(raw) ? raw : '';
}

export function scrollToBottom() {
  const box = dom.messages;
  if (!box) return;
  try {
    box.scrollTo({ top: box.scrollHeight, behavior: 'instant' });
  } catch {
    box.scrollTop = box.scrollHeight;
  }
}

export function isNearBottom() {
  const box = dom.messages;
  if (!box) return true;
  return box.scrollHeight - box.scrollTop - box.clientHeight < 140;
}

export function loadingNote(text = 'Loading…') {
  const wrap = el('div', 'loading-note');
  wrap.append(el('span', 'spinner'), el('span', '', text));
  return wrap;
}

/* ------------------------------------------------------ markdown renderer */

export function truthyStatus(value) {
  if (typeof value === 'boolean') return value;
  if (typeof value === 'string') return TRUTHY_STATUS_RE.test(value);
  if (value && typeof value === 'object') {
    if (typeof value.ok === 'boolean') return value.ok;
    if (typeof value.ready === 'boolean') return value.ready;
    return TRUTHY_STATUS_RE.test(String(value.status || ''));
  }
  return false;
}

/* /api/health reports providers as [{name, ok}] (or an object map). */
export function providerOk(providers, name) {
  if (!providers) return false;
  const want = String(name || '').toLowerCase();
  if (Array.isArray(providers)) {
    for (const item of providers) {
      if (typeof item === 'string') {
        if (item.toLowerCase() === want) return true;
        continue;
      }
      if (!item || typeof item !== 'object') continue;
      const label = String(item.name || item.provider || item.id || '').toLowerCase();
      if (label === want) return truthyStatus(item);
    }
    return false;
  }
  if (typeof providers === 'object') {
    for (const [key, value] of Object.entries(providers)) {
      if (key.toLowerCase() === want) return truthyStatus(value);
    }
  }
  return false;
}

/* Drop every piece of per-thread client state so a deleted (or replaced)
   thread never leaks streams, caches, or sidebar "running" state. */
export function pruneThreadState(id) {
  if (!id) return;
  state.runningThreads.delete(id);
  state.cancelling.delete(id);
  state.liveTurns.delete(id);
  state.lastSeq.delete(id);
  discardDraft(id);
  state.pendingQuestions.delete(id);
  state.resyncAt.delete(id);
  state.offsetGaps.delete(id);
  state.threadUsage.delete(id);
  state.queues.delete(id);
  clearPendingUserEchoes(id);
  /* Remove id both as a parent key and as a child value of any other parent. */
  state.subagentChildren.delete(id);
  for (const children of state.subagentChildren.values()) {
    for (const [key, childId] of children) {
      if (childId === id) children.delete(key);
    }
  }
  for (const [key, card] of persistedSubCards) {
    if (card?.childId === id) persistedSubCards.delete(key);
  }
  state.subagentStreams.delete(id);
  closeThreadStream(id);
}

export function dismissToast(node) {
  node.classList.remove('is-show');
  setTimeout(() => node.remove(), 200);
}

const ERROR_PREFIXES = ['acp: ', 'opencode: ', 'codex: ', 'claude: ', 'provider: ', 'store: ', 'httpapi: ', 'mcp: ', 'start process: '];
const FRIENDLY_ERRORS = [
  ['process exited', 'The agent stopped unexpectedly. Send your message again to restart it.'],
  ['stopped reading its input', 'The agent stopped responding and was restarted. Send your message again.'],
  ['context deadline exceeded', 'The request timed out.'],
  // Nothing on OpenCode's default port: almost always opencode isn't installed.
  ['127.0.0.1:4096: connect: connection refused', "opencode isn't running. install opencode and ramen starts it for you, or run `opencode serve`."],
  ['connection refused', 'Could not connect to the agent. Check that it is running.'],
  ['failed to fetch', 'Could not reach ramen. Check that the daemon is running.'],
  ['networkerror', 'Could not reach ramen. Check that the daemon is running.'],
  ['load failed', 'Could not reach ramen. Check that the daemon is running.'],
  ['provider: closed', 'ramen is shutting down.'],
];
const MAX_ERROR_CHARS = 300;

/** @param {any} value @returns {string} */
function jsonErrorText(value) {
  if (!value || typeof value !== 'object') return typeof value === 'string' ? value : '';
  const nested = value.error;
  if (nested && typeof nested === 'object') return jsonErrorText(nested);
  if (typeof nested === 'string' && nested) return nested;
  if (typeof value.message === 'string' && value.message) return value.message;
  if (value.data && typeof value.data === 'object') return jsonErrorText(value.data);
  return '';
}

/**
 * Turns raw Go, JSON-RPC and HTTP error text into a short sentence for
 * toasts and error notes. Text that is already friendly passes through.
 * @param {unknown} raw
 * @returns {string}
 */
export function friendlyError(raw) {
  let text = String(raw ?? '').trim();
  if (!text) return 'Something went wrong.';
  const lower = text.toLowerCase();
  for (const [needle, friendly] of FRIENDLY_ERRORS) {
    if (lower.includes(needle)) return friendly;
  }
  // A JSON body (whole or trailing an HTTP status) collapses to its message.
  const brace = text.indexOf('{');
  if (brace !== -1 && text.endsWith('}')) {
    try {
      const inner = jsonErrorText(JSON.parse(text.slice(brace)));
      if (inner) text = (text.slice(0, brace).trim() + ' ' + inner).trim();
    } catch { /* not JSON: keep the text */ }
  }
  let stripped = true;
  while (stripped) {
    stripped = false;
    for (const prefix of ERROR_PREFIXES) {
      if (text.toLowerCase().startsWith(prefix)) {
        text = text.slice(prefix.length).trim();
        stripped = true;
      }
    }
  }
  // JSON-RPC codes mean nothing to a reader.
  const code = text.lastIndexOf(' (code ');
  if (code !== -1 && text.endsWith(')')) text = text.slice(0, code).trim();
  if (!text) return 'Something went wrong.';
  if (text.length > MAX_ERROR_CHARS) text = text.slice(0, MAX_ERROR_CHARS - 1).trimEnd() + '…';
  return text.charAt(0).toUpperCase() + text.slice(1);
}

export function dismissToasts() {
  dom.toasts?.replaceChildren();
}

export function toast(message, kind = 'info', duration = 4200) {
  const node = el('div', `toast${kind === 'error' ? ' is-error' : ''}`);
  const shown = kind === 'error' ? friendlyError(message) : message;
  node.appendChild(el('span', 'toast-msg', shown));
  if (kind === 'error' && shown !== String(message ?? '')) node.title = String(message ?? '');
  const close = el('button', 'toast-close', '×');
  close.type = 'button';
  close.setAttribute('aria-label', 'Dismiss');
  close.addEventListener('click', () => dismissToast(node));
  node.appendChild(close);

  while (dom.toasts.children.length >= 4) {
    dom.toasts.firstElementChild?.remove();
  }
  dom.toasts.appendChild(node);
  requestAnimationFrame(() => node.classList.add('is-show'));
  setTimeout(() => dismissToast(node), duration);
}

/* ---------------------------------------------------------------- wiring */

export function threadIdFromHash() {
  const match = HASH_THREAD_RE.exec(location.hash);
  if (!match) return '';
  try { return decodeURIComponent(match[1]); } catch { return ''; }
}
