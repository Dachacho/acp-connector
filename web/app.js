/* acp-connector web UI — vanilla ES module, zero dependencies, zero build step. */

const TOKEN_KEY = 'acp-connector.token';
const LAST_CWD_KEY = 'acp-connector.cwd';
const RECENT_KEY = 'acp-connector.recentModels';
const PINNED_KEY = 'acp-connector.pinnedModels';
const RESOLVED_OPEN_KEY = 'acp-connector.showResolved';
const HEALTH_MS = 15000;
const RECENT_LIMIT = 5;
/* Models are discovered while OpenCode warms up; retry until the full list lands. */
const MODELS_RETRY_MS = 2000;
const MODELS_RETRY_MAX = 6;
/* SSE reconnects are rebuilt by hand so the `after` cursor stays fresh. */
const STREAM_RETRY_MS = 1200;
const STREAM_RETRY_MAX_MS = 8000;
/* A sequence gap triggers a snapshot; throttle so a bad cursor cannot loop. */
const RESYNC_MIN_MS = 800;
/* Give up on offsets for a thread after this many consecutive snapshots. */
const OFFSET_GAP_RESYNCS = 3;
const STREAM_TYPES = ['text_delta', 'thought_delta', 'tool_start', 'tool_end', 'subagent_update', 'thread_updated', 'usage_update', 'snapshot_required', 'done', 'error', 'question', 'question_resolved', 'queue_updated', 'user_message'];
const PROVIDER_ORDER = ['acp', 'opencode'];
const PROVIDER_LABELS = { acp: 'Gemini', opencode: 'DeepSeek' };
const PROVIDER_SECTIONS = { acp: 'Antigravity (ACP)', opencode: 'OpenCode' };
const IS_MAC = /Mac|iPhone|iPad/i.test(navigator.platform || navigator.userAgent || '');
const NEW_THREAD_HINT = IS_MAC ? '⌘N' : 'Ctrl+N';
const FALLBACK_MODELS = [
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4.1-flash', label: 'DeepSeek V4.1 Flash' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4-pro', label: 'DeepSeek V4 Pro' },
];

/* Image attachments: keep the client in lockstep with the server bounds in
   internal/httpapi/attachments.go so oversized uploads fail before the wire. */
const ATTACHMENT_TYPES = ['image/png', 'image/jpeg', 'image/webp', 'image/gif'];
const MAX_ATTACHMENTS = 4;
const MAX_ATTACHMENT_BYTES = 5 * 1024 * 1024;
let localAttachmentSeq = 0;

/* Effort variants collapse into one row: "gemini-4-neon-high" and
   "Gemini 4 Neon (High)" both mean effort=High on model gemini-4-neon. */
const EFFORTS = [
  { key: 'xhigh', re: /(?:[-_.\s]|\(|\b)(?:xhigh|x-high|extra-high)\)?$/i },
  { key: 'high', re: /(?:[-_.\s]|\(|\b)high\)?$/i },
  { key: 'medium', re: /(?:[-_.\s]|\(|\b)(?:medium|med)\)?$/i },
  { key: 'low', re: /(?:[-_.\s]|\(|\b)low\)?$/i },
];
const EFFORT_ORDER = ['default', 'low', 'medium', 'high', 'xhigh'];
const EFFORT_LABELS = { low: 'Low', medium: 'Med', high: 'High', xhigh: 'XHigh' };

/* ------------------------------------------------------------------ state */

const state = {
  models: [],
  threads: [],
  projects: [],
  projectsLoaded: false,
  selection: { provider: '', model: '' },
  currentThreadId: null,
  currentThread: null,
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
  drafts: new Map(),
  esOpen: false,
  health: null,
  healthTimer: 0,
  token: readStored(TOKEN_KEY),
  tokenPrompted: false,
  recentModels: readList(RECENT_KEY),
  pinnedModels: readList(PINNED_KEY),
  showResolved: readStored(RESOLVED_OPEN_KEY) === '1',
  /* /api/models reported fallback:true — OpenCode was still warming up. */
  modelsFallback: false,
  /* Slash palette and usage telemetry caches, keyed for cheap re-renders. */
  commands: new Map(), // cwd -> normalized CommandInfo[]
  commandsPending: new Map(), // cwd -> Promise
  threadUsage: new Map(), // threadId -> normalized usage
  usageSummary: null,
};

let dom = {};
let composing = false;
let drawerTimer = 0;
let usageTimer = 0;
let usageRefreshTimer = 0;
let threadsRefreshTimer = 0;
let turnSeq = 0;
let questionSubmitting = false;
let slashPick = { open: false, active: 0, rows: [], query: '' };
let modelPick = { open: false, query: '', active: -1, rows: [] };
let modelsRetryTimer = 0;
let modelsRetryCount = 0;
/* Persisted subagent cards (role "system" + JSON) currently on screen, keyed
   by task id and child thread id so live updates never duplicate them. */
let persistedSubCards = new Map();
let collectingPersistedSubs = false;
let queueEditId = '';

/* -------------------------------------------------------------- dom utils */

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

const ICONS = {
  trash: ['M4 7h16', 'M10 11v6', 'M14 11v6', 'M6 7l1 13h10l1-13', 'M9 7V4h6v3'],
  check: ['M20 6L9 17l-5-5'],
  reopen: ['M3 12a9 9 0 1 0 3-6.7L3 8', 'M3 3v5h5'],
  chevron: ['M9 6l6 6-6 6'],
};

function svgIcon(name, cls = 'ic') {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.8');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  if (cls) svg.setAttribute('class', cls);
  for (const d of ICONS[name] || []) {
    const path = document.createElementNS(NS, 'path');
    path.setAttribute('d', d);
    svg.appendChild(path);
  }
  return svg;
}

function readStored(key) {
  try { return localStorage.getItem(key) || ''; } catch { return ''; }
}
function writeStored(key, value) {
  try { if (value) localStorage.setItem(key, value); else localStorage.removeItem(key); } catch { /* ignore */ }
}
function readList(key) {
  try {
    const raw = JSON.parse(localStorage.getItem(key) || '[]');
    return Array.isArray(raw) ? raw.filter((item) => typeof item === 'string' && item) : [];
  } catch { return []; }
}
function writeList(key, list) {
  try { localStorage.setItem(key, JSON.stringify(list || [])); } catch { /* ignore */ }
}

/* ------------------------------------------------------------------ api */

class ApiError extends Error {
  constructor(status, message, payload) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.payload = payload;
  }
}

function apiHeaders(extra = {}) {
  const headers = { Accept: 'application/json', ...extra };
  if (state.token) headers.Authorization = `Bearer ${state.token}`;
  return headers;
}

function persistToken(value) {
  state.token = value || '';
  writeStored(TOKEN_KEY, state.token);
}

async function readBody(res) {
  if (res.status === 204) return null;
  const type = res.headers.get('content-type') || '';
  const text = await res.text();
  if (!text) return null;
  if (type.includes('json') || /^[[{"]/.test(text.trim())) {
    try { return JSON.parse(text); } catch { return text; }
  }
  return text;
}

async function api(path, options = {}, retried = false) {
  const { method = 'GET', body, headers = {} } = options;
  const init = { method, headers: apiHeaders(headers), cache: 'no-store' };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }

  let res;
  try {
    res = await fetch(path, init);
  } catch {
    throw new ApiError(0, 'Network error — is the daemon running?');
  }

  if (res.status === 401) {
    const payload = await readBody(res);
    if (!retried && !state.tokenPrompted) {
      state.tokenPrompted = true;
      const entered = window.prompt('This server requires a bearer token.\nPaste ACP_CONNECTOR_TOKEN:');
      if (entered !== null) {
        persistToken(entered.trim());
        if (state.token) return api(path, options, true);
      }
    }
    throw new ApiError(401, 'Unauthorized — set a valid API token.', payload);
  }

  if (!res.ok) {
    const payload = await readBody(res);
    const message = typeof payload === 'string'
      ? payload
      : payload?.error || payload?.message || `${res.status} ${res.statusText}`;
    throw new ApiError(res.status, message || 'Request failed', payload);
  }
  return readBody(res);
}

/* ----------------------------------------------------------- normalizers */

function pick(obj, ...keys) {
  if (!obj || typeof obj !== 'object') return undefined;
  for (const key of keys) {
    if (obj[key] !== undefined && obj[key] !== null) return obj[key];
  }
  return undefined;
}

function toMs(value) {
  const n = typeof value === 'number' ? value : Number(value);
  if (!Number.isFinite(n) || n <= 0) return 0;
  return n < 1e12 ? n * 1000 : n;
}

function contentText(value) {
  if (typeof value === 'string') return value;
  if (Array.isArray(value)) {
    return value.map((part) => {
      if (typeof part === 'string') return part;
      if (part && typeof part === 'object') return part.text || part.content?.text || '';
      return '';
    }).join('');
  }
  if (value === undefined || value === null) return '';
  try { return JSON.stringify(value); } catch { return String(value); }
}

function normalizeAttachment(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const url = String(pick(raw, 'url', 'src') || '');
  const id = String(pick(raw, 'id', 'attachmentId', 'attachment_id') || url || `att-${turnSeq++}`);
  const name = String(pick(raw, 'name', 'filename', 'fileName') || 'image');
  const mimeType = String(pick(raw, 'mimeType', 'mime_type', 'type') || '');
  return {
    id,
    name,
    mimeType,
    url,
    sizeBytes: Number(pick(raw, 'sizeBytes', 'size_bytes', 'size') || 0),
  };
}

function normalizeAttachments(raw) {
  if (!Array.isArray(raw)) return [];
  return raw.map(normalizeAttachment).filter(Boolean);
}

function normalizeMessage(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const id = pick(raw, 'id', 'messageId', 'message_id') || `m-${turnSeq++}`;
  const role = String(pick(raw, 'role', 'type') || 'assistant');
  return {
    id: String(id),
    seq: Number(pick(raw, 'seq', 'sequence') || 0),
    role,
    provider: String(pick(raw, 'provider', 'activeProvider') || ''),
    model: String(pick(raw, 'model', 'activeModel') || ''),
    content: contentText(pick(raw, 'content', 'text', 'payload')),
    attachments: normalizeAttachments(pick(raw, 'attachments')),
    createdAt: toMs(pick(raw, 'createdAt', 'created_at')),
  };
}

function normalizeThread(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const id = pick(raw, 'id', 'threadId', 'thread_id');
  if (!id) return null;
  const parent = pick(raw, 'parent_thread_id', 'parentThreadId', 'parentId', 'parent_thread');
  const children = pick(raw, 'children', 'subagents', 'tasks', 'childThreads', 'child_threads');
  let childCount = pick(raw, 'childCount', 'child_count', 'taskCount', 'task_count');
  if (childCount === undefined && Array.isArray(children)) childCount = children.length;
  return {
    id: String(id),
    title: String(pick(raw, 'title', 'name') || 'Untitled thread'),
    cwd: String(pick(raw, 'cwd', 'directory', 'workdir') || ''),
    worktreeBranch: pick(raw, 'worktree_branch', 'worktreeBranch', 'branch') || '',
    parentId: parent ? String(parent) : null,
    provider: String(pick(raw, 'active_provider', 'activeProvider', 'provider') || ''),
    model: String(pick(raw, 'active_model', 'activeModel', 'model') || ''),
    status: String(pick(raw, 'status', 'state') || 'idle'),
    resolved: Boolean(pick(raw, 'resolved') || pick(raw, 'resolvedAt', 'resolved_at')),
    resolvedAt: toMs(pick(raw, 'resolvedAt', 'resolved_at')),
    createdAt: toMs(pick(raw, 'created_at', 'createdAt')),
    updatedAt: toMs(pick(raw, 'updated_at', 'updatedAt', 'created_at', 'createdAt')),
    childCount: Number(childCount) || 0,
  };
}

function toCount(value) {
  const n = Number(value);
  return Number.isFinite(n) && n > 0 ? Math.round(n) : 0;
}

/* Usage arrives from REST snapshots and SSE with the same camelCase shape;
   normalize defensively so a partial provider payload cannot poison a meter. */
function normalizeUsage(raw) {
  if (!raw || typeof raw !== 'object') return null;
  return {
    provider: String(pick(raw, 'provider') || ''),
    model: String(pick(raw, 'model') || ''),
    contextUsed: toCount(pick(raw, 'contextUsed', 'context_used')),
    contextSize: toCount(pick(raw, 'contextSize', 'context_size')),
    inputTokens: toCount(pick(raw, 'inputTokens', 'input_tokens')),
    outputTokens: toCount(pick(raw, 'outputTokens', 'output_tokens')),
    cachedReadTokens: toCount(pick(raw, 'cachedReadTokens', 'cached_read_tokens')),
    cachedWriteTokens: toCount(pick(raw, 'cachedWriteTokens', 'cached_write_tokens')),
    thoughtTokens: toCount(pick(raw, 'thoughtTokens', 'thought_tokens')),
    totalTokens: toCount(pick(raw, 'totalTokens', 'total_tokens')),
    costUsd: Number(pick(raw, 'costUsd', 'cost_usd')) || 0,
  };
}

function mergeUsage(previous, next) {
  if (!next) return previous || null;
  if (!previous) return next;
  const merged = { ...previous };
  for (const key of ['contextUsed', 'contextSize', 'inputTokens', 'outputTokens',
    'cachedReadTokens', 'cachedWriteTokens', 'thoughtTokens', 'totalTokens', 'costUsd']) {
    if (next[key] !== undefined && next[key] !== null && next[key] !== 0) merged[key] = next[key];
  }
  merged.provider = next.provider || previous.provider;
  merged.model = next.model || previous.model;
  return merged;
}

function normalizeCommand(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const name = String(pick(raw, 'name') || '').trim();
  if (!name) return null;
  return {
    name,
    description: String(pick(raw, 'description') || ''),
    kind: String(pick(raw, 'kind') || 'command'),
    source: String(pick(raw, 'source') || ''),
    path: String(pick(raw, 'path') || ''),
  };
}

function normalizeThreads(raw) {
  const arr = Array.isArray(raw)
    ? raw
    : (raw && (Array.isArray(raw.threads) ? raw.threads : (Array.isArray(raw.data) ? raw.data : (Array.isArray(raw.items) ? raw.items : [])))) || [];
  return arr
    .map(normalizeThread)
    .filter(Boolean)
    .filter((thread) => !thread.parentId)
    .sort((a, b) => b.updatedAt - a.updatedAt);
}

function normalizeActiveTool(raw) {
  if (!raw || typeof raw !== 'object') return null;
  return {
    id: String(pick(raw, 'id', 'toolId', 'tool_id') || ''),
    name: String(pick(raw, 'name', 'toolName', 'tool_name') || 'tool'),
    status: String(pick(raw, 'status', 'state') || 'running'),
    summary: String(pick(raw, 'summary', 'output') || ''),
  };
}

function normalizeActiveSubagent(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const taskId = pick(raw, 'taskId', 'task_id', 'toolId', 'tool_id', 'id');
  const childThreadId = pick(raw, 'childThreadId', 'child_thread_id', 'threadId', 'thread_id');
  if (!taskId && !childThreadId) return null;
  const toolsRaw = pick(raw, 'tools');
  return {
    taskId: String(taskId || childThreadId),
    childThreadId: String(childThreadId || ''),
    title: String(pick(raw, 'title', 'toolName', 'tool_name', 'name') || ''),
    status: String(pick(raw, 'status', 'state') || 'running'),
    summary: String(pick(raw, 'summary', 'text') || ''),
    native: Boolean(pick(raw, 'native')),
    tools: (Array.isArray(toolsRaw) ? toolsRaw : []).map(normalizeActiveTool).filter(Boolean),
  };
}

/* Upsert native subagent tool rows by call id (falling back to name) and keep
   only the newest 50, matching the server's low-RAM snapshot cap. */
function mergeActiveTools(previous, ...sources) {
  const list = (Array.isArray(previous) ? previous : []).map(normalizeActiveTool).filter(Boolean);
  const indexOf = (tool) => list.findIndex((item) => (
    tool.id && item.id ? item.id === tool.id : (!tool.id && !item.id && item.name === tool.name)
  ));
  for (const source of sources) {
    const items = Array.isArray(source) ? source : (source ? [source] : []);
    for (const raw of items) {
      const next = normalizeActiveTool(raw);
      if (!next) continue;
      const at = indexOf(next);
      if (at === -1) {
        list.push(next);
        continue;
      }
      const prev = list[at];
      list[at] = {
        id: next.id || prev.id,
        name: next.name || prev.name,
        status: next.status || prev.status,
        summary: next.summary || prev.summary,
      };
    }
  }
  return list.slice(-50);
}

function normalizeActiveTurn(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const tools = (Array.isArray(raw.tools) ? raw.tools : []).map(normalizeActiveTool).filter(Boolean);
  const subs = (Array.isArray(raw.subagents) ? raw.subagents
    : (Array.isArray(raw.subs) ? raw.subs : [])).map(normalizeActiveSubagent).filter(Boolean);
  return {
    turnId: String(pick(raw, 'turnId', 'turn_id') || ''),
    seq: Number(pick(raw, 'seq', 'sequence') || 0),
    text: contentText(pick(raw, 'text', 'content') || ''),
    thought: contentText(pick(raw, 'thought', 'thinking') || ''),
    tools,
    subs,
    provider: String(pick(raw, 'provider') || ''),
    model: String(pick(raw, 'model') || ''),
    startedAt: toMs(pick(raw, 'startedAt', 'started_at')),
  };
}

function normalizePendingQuestion(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const id = String(pick(raw, 'id') || '');
  if (!id) return null;
  const threadId = String(pick(raw, 'threadId', 'thread_id') || '');
  const questionsRaw = pick(raw, 'questions');
  const questions = (Array.isArray(questionsRaw) ? questionsRaw : []).map((item) => {
    if (!item || typeof item !== 'object') return null;
    const question = String(pick(item, 'question', 'prompt', 'title') || '').trim();
    const optionsRaw = pick(item, 'options', 'choices');
    const options = (Array.isArray(optionsRaw) ? optionsRaw : []).map((option) => {
      if (option && typeof option === 'object') {
        return String(pick(option, 'label', 'text', 'value', 'option') || '').trim();
      }
      return String(option ?? '').trim();
    }).filter(Boolean);
    if (!question && !options.length) return null;
    return {
      question: question || 'Choose an option',
      options,
      isMultiSelect: Boolean(pick(item, 'isMultiSelect', 'is_multi_select', 'multiSelect', 'multi')),
    };
  }).filter(Boolean);
  if (!questions.length) return null;
  return { id, threadId, questions };
}

function normalizeQueuedPrompt(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const id = String(pick(raw, 'id', 'queueId', 'queue_id') || '');
  const content = contentText(pick(raw, 'content', 'text', 'prompt') || '').trim();
  const attachments = normalizeAttachments(pick(raw, 'attachments'));
  if (!id || (!content && !attachments.length)) return null;
  return {
    id,
    content,
    provider: String(pick(raw, 'provider') || ''),
    model: String(pick(raw, 'model') || ''),
    attachments,
    createdAt: toMs(pick(raw, 'createdAt', 'created_at')),
  };
}

function normalizeQueuedItems(raw) {
  if (!raw) return [];
  const arr = Array.isArray(raw)
    ? raw
    : (Array.isArray(raw.items) ? raw.items : (Array.isArray(raw.queue) ? raw.queue : []));
  return arr.map(normalizeQueuedPrompt).filter(Boolean);
}

/* Accept the three shapes the API can emit: {items,paused}, a bare array, or
   GET-thread's {queue:[...], queuePaused}. */
function normalizeQueueState(raw) {
  if (Array.isArray(raw)) return { items: normalizeQueuedItems(raw), paused: false };
  if (raw && typeof raw === 'object') {
    if (raw.items !== undefined || raw.paused !== undefined) {
      return { items: normalizeQueuedItems(raw.items), paused: Boolean(raw.paused) };
    }
    if (raw.queue !== undefined || raw.queuePaused !== undefined || raw.queue_paused !== undefined) {
      return {
        items: normalizeQueuedItems(pick(raw, 'queue', 'queueItems', 'queued')),
        paused: Boolean(pick(raw, 'queuePaused', 'queue_paused', 'paused')),
      };
    }
  }
  return { items: [], paused: false };
}

function normalizeThreadDetail(raw, fallbackId) {
  const obj = raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {};
  const data = obj.data && typeof obj.data === 'object' && !Array.isArray(obj.data) ? obj.data : null;
  const threadRaw = obj.thread
    || (data && (data.id || data.threadId) ? data : null)
    || (obj.id || obj.threadId ? obj : null)
    || { id: fallbackId };

  const messagesRaw = pick(obj, 'messages', 'history')
    ?? pick(threadRaw, 'messages', 'history')
    ?? pick(data, 'messages', 'history')
    ?? [];
  const childrenRaw = pick(obj, 'children', 'subagents', 'tasks', 'childThreads', 'child_threads')
    ?? pick(threadRaw, 'children', 'subagents', 'tasks')
    ?? pick(data, 'children', 'subagents', 'tasks')
    ?? [];
  const activeTurnRaw = pick(obj, 'activeTurn', 'active_turn')
    ?? pick(threadRaw, 'activeTurn', 'active_turn')
    ?? pick(data, 'activeTurn', 'active_turn')
    ?? null;
  const usageRaw = pick(obj, 'usage')
    ?? pick(threadRaw, 'usage')
    ?? pick(data, 'usage')
    ?? null;
  const pendingQuestionRaw = pick(obj, 'pendingQuestion', 'pending_question')
    ?? pick(threadRaw, 'pendingQuestion', 'pending_question')
    ?? pick(data, 'pendingQuestion', 'pending_question')
    ?? null;
  const queueRaw = pick(obj, 'queue', 'queueItems', 'queued')
    ?? pick(threadRaw, 'queue', 'queueItems')
    ?? pick(data, 'queue', 'queueItems')
    ?? [];
  const queuePaused = Boolean(
    pick(obj, 'queuePaused', 'queue_paused')
    ?? pick(threadRaw, 'queuePaused', 'queue_paused')
    ?? pick(data, 'queuePaused', 'queue_paused')
    ?? false,
  );

  const messages = (Array.isArray(messagesRaw) ? messagesRaw : [])
    .map(normalizeMessage)
    .filter(Boolean)
    .sort((a, b) => (a.seq || a.createdAt) - (b.seq || b.createdAt));

  return {
    thread: normalizeThread(threadRaw),
    messages,
    children: (Array.isArray(childrenRaw) ? childrenRaw : []).map(normalizeThread).filter(Boolean),
    activeTurn: normalizeActiveTurn(activeTurnRaw),
    usage: normalizeUsage(usageRaw),
    pendingQuestion: normalizePendingQuestion(pendingQuestionRaw),
    queue: normalizeQueuedItems(queueRaw),
    queuePaused,
  };
}

function normalizeProjects(raw) {
  const arr = Array.isArray(raw)
    ? raw
    : (raw && (Array.isArray(raw.projects) ? raw.projects : (Array.isArray(raw.data) ? raw.data : []))) || [];
  const seen = new Set();
  const out = [];
  for (const item of arr) {
    if (!item || typeof item !== 'object') continue;
    const path = String(pick(item, 'path', 'dir', 'cwd') || '').trim().replace(/\/+$/, '');
    if (!path || seen.has(path)) continue;
    seen.add(path);
    out.push({
      path,
      name: String(pick(item, 'name', 'label') || basename(path) || path),
      recent: Boolean(pick(item, 'recent', 'isRecent', 'is_recent')),
      isGit: Boolean(pick(item, 'isGit', 'is_git', 'git')),
    });
  }
  return out;
}

/* Fallback when /api/projects is unavailable: derive folders from threads. */
function projectsFromThreads() {
  const seen = new Set();
  const out = [];
  for (const thread of state.threads) {
    const path = String(thread.cwd || '').replace(/\/+$/, '');
    if (!path || seen.has(path)) continue;
    seen.add(path);
    out.push({ path, name: basename(path) || path, recent: true, isGit: false });
    if (out.length >= 8) break;
  }
  const stored = readStored(LAST_CWD_KEY).replace(/\/+$/, '');
  if (stored && !seen.has(stored)) {
    out.unshift({ path: stored, name: basename(stored) || stored, recent: true, isGit: false });
  }
  return out;
}

function normalizeModels(raw) {
  let list = [];
  if (Array.isArray(raw)) {
    list = raw;
  } else if (raw && typeof raw === 'object') {
    if (Array.isArray(raw.models)) list = raw.models;
    else if (Array.isArray(raw.data)) list = raw.data;
    else if (Array.isArray(raw.items)) list = raw.items;
    else {
      const src = raw.providers && typeof raw.providers === 'object' && !Array.isArray(raw.providers)
        ? raw.providers
        : raw;
      for (const [provider, value] of Object.entries(src)) {
        const arr = Array.isArray(value) ? value : (Array.isArray(value?.models) ? value.models : null);
        if (!arr) continue;
        for (const model of arr) {
          list.push(typeof model === 'object' && model ? { ...model, provider: model.provider || provider } : null);
        }
      }
    }
  }

  const seen = new Set();
  const out = [];
  for (const rawModel of list) {
    if (!rawModel || typeof rawModel !== 'object') continue;
    const provider = String(pick(rawModel, 'provider', 'providerID', 'provider_id') || '').toLowerCase();
    const id = String(pick(rawModel, 'id', 'modelId', 'modelID', 'model_id', 'value') || '');
    if (!provider || !id) continue;
    const key = `${provider}::${id}`;
    if (seen.has(key)) continue;
    seen.add(key);
    out.push({ provider, id, label: String(pick(rawModel, 'label', 'name', 'title') || id) });
  }

  out.sort((a, b) => {
    const ai = PROVIDER_ORDER.indexOf(a.provider);
    const bi = PROVIDER_ORDER.indexOf(b.provider);
    if (ai !== bi) return (ai < 0 ? 99 : ai) - (bi < 0 ? 99 : bi);
    return a.label.localeCompare(b.label);
  });
  return out;
}

/* --------------------------------------------------------------- helpers */

function providerLabel(provider) {
  const key = String(provider || '').toLowerCase();
  if (PROVIDER_LABELS[key]) return PROVIDER_LABELS[key];
  if (!key) return 'unknown';
  return key.charAt(0).toUpperCase() + key.slice(1);
}

function modelLabel(provider, id) {
  if (!id) return '';
  const found = state.models.find((model) => model.provider === provider && model.id === id);
  return found?.label || id;
}

function firstSelection() {
  const first = state.models[0] || FALLBACK_MODELS[0];
  return { provider: first.provider, model: first.id };
}

function formatClock(ms) {
  if (!ms) return '';
  try {
    return new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  } catch { return ''; }
}

function relativeTime(ms) {
  if (!ms) return '';
  const delta = Date.now() - ms;
  if (delta < 60e3) return 'now';
  if (delta < 3.6e6) return `${Math.floor(delta / 60e3)}m`;
  if (delta < 86.4e6) return `${Math.floor(delta / 3.6e6)}h`;
  return `${Math.floor(delta / 86.4e6)}d`;
}

function basename(path) {
  const clean = String(path || '').replace(/\/+$/, '');
  const idx = clean.lastIndexOf('/');
  return idx >= 0 ? clean.slice(idx + 1) : clean;
}

/* Compact token counters: 14700 -> 14.7k, 1000000 -> 1M. */
function formatCompact(value) {
  const n = Number(value) || 0;
  const abs = Math.abs(n);
  const trim = (v) => String(Number(v.toFixed(1)));
  if (abs >= 1e9) return `${trim(n / 1e9)}B`;
  if (abs >= 1e6) return `${trim(n / 1e6)}M`;
  if (abs >= 1e3) return `${trim(n / 1e3)}k`;
  return String(Math.round(n));
}

function formatCost(value) {
  const n = Number(value) || 0;
  if (n <= 0) return '$0';
  if (n < 0.01) return '<$0.01';
  return `$${n.toFixed(2)}`;
}

function bucketTotal(bucket) {
  const total = Number(bucket?.totalTokens) || 0;
  if (total > 0) return total;
  return (Number(bucket?.inputTokens) || 0) + (Number(bucket?.outputTokens) || 0);
}

function normalizeUsageBucket(raw) {
  const obj = raw && typeof raw === 'object' ? raw : {};
  return {
    turns: toCount(pick(obj, 'turns', 'turnCount', 'turn_count')),
    inputTokens: toCount(pick(obj, 'inputTokens', 'input_tokens')),
    outputTokens: toCount(pick(obj, 'outputTokens', 'output_tokens')),
    cachedReadTokens: toCount(pick(obj, 'cachedReadTokens', 'cached_read_tokens')),
    cachedWriteTokens: toCount(pick(obj, 'cachedWriteTokens', 'cached_write_tokens')),
    thoughtTokens: toCount(pick(obj, 'thoughtTokens', 'thought_tokens')),
    totalTokens: toCount(pick(obj, 'totalTokens', 'total_tokens')),
    costUsd: Number(pick(obj, 'costUsd', 'cost_usd')) || 0,
  };
}

function normalizeUsageSummary(raw) {
  const obj = raw && typeof raw === 'object' ? raw : {};
  const src = obj.providers && typeof obj.providers === 'object' ? obj.providers : {};
  const providers = {};
  for (const name of PROVIDER_ORDER) {
    const entry = src[name] && typeof src[name] === 'object' ? src[name] : {};
    const tierRaw = entry.tier && typeof entry.tier === 'object' ? entry.tier : null;
    providers[name] = {
      tier: tierRaw && (tierRaw.name || tierRaw.id)
        ? {
          name: String(tierRaw.name || ''),
          id: String(tierRaw.id || ''),
          upgradeUri: String(tierRaw.upgradeUri || tierRaw.upgrade_uri || ''),
        }
        : null,
      quota: normalizeQuotaInfo(entry.quota),
      today: normalizeUsageBucket(entry.today),
      week: normalizeUsageBucket(entry.week),
      allTime: normalizeUsageBucket(entry.allTime ?? entry.all_time),
    };
  }
  const limitsRaw = obj.limits && typeof obj.limits === 'object' ? obj.limits : {};
  return {
    providers,
    limits: {
      dailyTokens: toCount(pick(limitsRaw, 'dailyTokens', 'daily_tokens')),
      dailyCostUsd: Number(pick(limitsRaw, 'dailyCostUsd', 'daily_cost_usd')) || 0,
    },
  };
}

function normalizeQuotaWindow(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  const usedRaw = Number(pick(obj, 'usedPercent', 'used_percent'));
  const remainingRaw = Number(pick(obj, 'remainingPercent', 'remaining_percent'));
  let used = Number.isFinite(usedRaw) ? usedRaw : (Number.isFinite(remainingRaw) ? 100 - remainingRaw : 0);
  used = clampPercent(used);
  let remaining = Number.isFinite(remainingRaw) ? remainingRaw : 100 - used;
  remaining = clampPercent(remaining);
  return {
    label: String(pick(obj, 'label', 'name') || 'Quota'),
    usedPercent: used,
    remainingPercent: remaining,
    limited: Boolean(obj.limited),
    resetsAt: Math.max(0, Number(pick(obj, 'resetsAt', 'resets_at')) || 0),
  };
}

function normalizeQuotaBudget(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  return {
    id: String(obj.id || ''),
    limitUsd: Math.max(0, Number(pick(obj, 'limitUsd', 'limit_usd', 'limit')) || 0),
    spentUsd: Math.max(0, Number(pick(obj, 'spentUsd', 'spent_usd', 'spent')) || 0),
    resetsAt: Math.max(0, Number(pick(obj, 'resetsAt', 'resets_at')) || 0),
  };
}

function normalizeQuotaInfo(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  const windows = Array.isArray(obj.windows) ? obj.windows.map(normalizeQuotaWindow).filter(Boolean) : [];
  const budgets = Array.isArray(obj.budgets) ? obj.budgets.map(normalizeQuotaBudget).filter(Boolean) : [];
  const plan = String(obj.plan || '').trim();
  const usageUrl = String(pick(obj, 'usageUrl', 'usageURL', 'usage_url') || '').trim();
  if (!plan && windows.length === 0 && budgets.length === 0 && !usageUrl) return null;
  return {
    provider: String(obj.provider || ''),
    plan,
    source: String(obj.source || ''),
    usageUrl,
    windows,
    budgets,
    fetchedAt: Number(pick(obj, 'fetchedAt', 'fetched_at')) || 0,
  };
}

function quotaMeterState(window) {
  if (!window) return '';
  const remaining = Number(window.remainingPercent);
  const left = Number.isFinite(remaining) ? remaining : 0;
  if (window.limited || left <= 5) return 'danger';
  if (left <= 20) return 'warn';
  return '';
}

function clampPercent(value) {
  const n = Number(value);
  if (!Number.isFinite(n)) return 0;
  return Math.max(0, Math.min(100, n));
}

function quotaMeterEntries(summary) {
  const out = [];
  for (const name of PROVIDER_ORDER) {
    const quota = summary?.providers?.[name]?.quota;
    if (!quota) continue;
    if (quota.windows?.length) {
      for (const window of quota.windows) {
        out.push({
          provider: name,
          plan: quota.plan || '',
          kind: 'window',
          label: window.label,
          remaining: window.remainingPercent,
          resetsAt: window.resetsAt,
          state: quotaMeterState(window),
        });
      }
    } else if (quota.plan) {
      out.push({
        provider: name,
        plan: quota.plan,
        kind: 'tier',
        label: quota.plan,
        remaining: 100,
        resetsAt: 0,
        state: '',
      });
    }
  }
  return out;
}

function shortQuotaLabel(label) {
  const key = String(label || '').trim();
  const lower = key.toLowerCase();
  if (lower === 'rolling') return 'R';
  if (lower === 'weekly') return 'W';
  if (lower === 'monthly') return 'M';
  if (lower.startsWith('window ')) return 'Q';
  return (key || 'Q').slice(0, 2).toUpperCase();
}

function formatResetCountdown(resetsAt, nowMs = Date.now()) {
  const target = Number(resetsAt) || 0;
  if (target <= 0) return '';
  const diff = target - Number(nowMs);
  if (!Number.isFinite(diff) || diff <= 0) return 'resets now';
  const minutes = Math.floor(diff / 60000);
  if (minutes < 1) return 'resets in <1m';
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor((minutes % 1440) / 60);
  const mins = minutes % 60;
  if (days > 0) return hours > 0 ? `resets in ${days}d ${hours}h` : `resets in ${days}d`;
  if (hours > 0) return mins > 0 ? `resets in ${hours}h ${mins}m` : `resets in ${hours}h`;
  return `resets in ${mins}m`;
}

function quotaMeterTitle(entry) {
  const plan = entry.plan || providerLabel(entry.provider) || 'Subscription';
  if (entry.kind === 'tier') return `${plan} · click for usage & limits`;
  const parts = [`${plan} ${entry.label || 'quota'}`, `${Math.round(entry.remaining)}% remaining`];
  const reset = formatResetCountdown(entry.resetsAt);
  if (reset) parts.push(reset);
  parts.push('click for usage & limits');
  return parts.join(' · ');
}

function safeHttpUrl(value) {
  const raw = String(value || '').trim();
  return /^https?:\/\//i.test(raw) ? raw : '';
}

function sumUsageBuckets(buckets) {
  const total = {
    turns: 0,
    inputTokens: 0,
    outputTokens: 0,
    cachedReadTokens: 0,
    cachedWriteTokens: 0,
    thoughtTokens: 0,
    totalTokens: 0,
    costUsd: 0,
  };
  for (const bucket of buckets) {
    if (!bucket) continue;
    total.turns += Number(bucket.turns) || 0;
    total.inputTokens += Number(bucket.inputTokens) || 0;
    total.outputTokens += Number(bucket.outputTokens) || 0;
    total.cachedReadTokens += Number(bucket.cachedReadTokens) || 0;
    total.cachedWriteTokens += Number(bucket.cachedWriteTokens) || 0;
    total.thoughtTokens += Number(bucket.thoughtTokens) || 0;
    total.totalTokens += bucketTotal(bucket);
    total.costUsd += Number(bucket.costUsd) || 0;
  }
  return total;
}

function combinedUsage(windowKey = 'today') {
  const summary = state.usageSummary;
  if (!summary) return null;
  return sumUsageBuckets(PROVIDER_ORDER.map((name) => summary.providers?.[name]?.[windowKey]));
}

function scrollToBottom() {
  const box = dom.messages;
  if (!box) return;
  try {
    box.scrollTo({ top: box.scrollHeight, behavior: 'instant' });
  } catch {
    box.scrollTop = box.scrollHeight;
  }
}

function isNearBottom() {
  const box = dom.messages;
  if (!box) return true;
  return box.scrollHeight - box.scrollTop - box.clientHeight < 140;
}

function loadingNote(text = 'Loading…') {
  const wrap = el('div', 'loading-note');
  wrap.append(el('span', 'spinner'), el('span', '', text));
  return wrap;
}

/* ------------------------------------------------------ markdown renderer */

const FENCE_RE = /^\s{0,3}(```+|~~~+)\s*(.*)$/;
const HEADING_RE = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const HR_RE = /^\s{0,3}(?:-{3,}|\*{3,}|_{3,})\s*$/;
const LIST_ITEM_RE = /^(\s*)(?:([-*+])|(\d{1,9})[.)])\s+(.*)$/;
const TASK_RE = /^\[([ xX])\]\s+(.*)$/;
const QUOTE_RE = /^\s{0,3}>\s?(.*)$/;
const TABLE_SEP_RE = /^\s*\|?\s*:?-{3,}:?\s*(?:\|\s*:?-{3,}:?\s*)+\|?\s*$/;
const BARE_URL_RE = /^https?:\/\/[^\s<>()]+(?:\([^\s<>()]*\)[^\s<>()]*)*/i;
const ESCAPABLE = new Set(['\\', '`', '*', '_', '~', '[', ']', '(', ')', '#', '>', '-', '+', '.', '!', '|', '{', '}']);
const MAX_MD_DEPTH = 24;

function isTableStart(lines, index) {
  if (index + 1 >= lines.length) return false;
  const head = lines[index];
  const sep = lines[index + 1];
  if (!head || !head.includes('|') || !TABLE_SEP_RE.test(sep)) return false;
  return splitTableRow(head).length >= 2;
}

function splitTableRow(line) {
  let trimmed = String(line || '').trim();
  if (trimmed.startsWith('|')) trimmed = trimmed.slice(1);
  if (trimmed.endsWith('|') && !trimmed.endsWith('\\|')) trimmed = trimmed.slice(0, -1);
  const cells = [];
  let current = '';
  for (let i = 0; i < trimmed.length; i++) {
    if (trimmed[i] === '\\' && trimmed[i + 1] === '|') {
      current += '|';
      i++;
      continue;
    }
    if (trimmed[i] === '`') {
      let run = 1;
      while (trimmed[i + run] === '`') run++;
      const close = trimmed.indexOf('`'.repeat(run), i + run);
      if (close > i + run) {
        current += trimmed.slice(i, close + run);
        i = close + run - 1;
        continue;
      }
      /* Unclosed run: copy it verbatim and skip ahead in one step. */
      current += trimmed.slice(i, i + run);
      i += run - 1;
      continue;
    }
    if (trimmed[i] === '|') {
      cells.push(current.trim());
      current = '';
      continue;
    }
    current += trimmed[i];
  }
  cells.push(current.trim());
  return cells;
}

function tableAlignments(sepLine) {
  return splitTableRow(sepLine).map((cell) => {
    const left = cell.startsWith(':');
    const right = cell.endsWith(':');
    if (left && right) return 'center';
    if (right) return 'right';
    return 'left';
  });
}

function isBlockStart(lines, index) {
  const line = lines[index];
  return FENCE_RE.test(line) || HEADING_RE.test(line) || HR_RE.test(line)
    || LIST_ITEM_RE.test(line) || QUOTE_RE.test(line) || isTableStart(lines, index);
}

/* Classify a markdown link target as external (new tab), local (open via
   POST /api/open), hash anchor, or rejected (unsafe protocol). */
function classifyLink(raw) {
  const url = String(raw || '').trim();
  if (!url || url.startsWith('//')) return null;
  if (/^(https?:|mailto:)/i.test(url)) return { kind: 'external', href: url };
  if (/^file:\/\//i.test(url)) return { kind: 'local', target: url };
  if (url.startsWith('#')) return { kind: 'hash', href: url };
  /* Reject unknown/unsafe schemes like javascript:, data:, vbscript:. */
  if (/^[a-z][a-z0-9+.-]*:/i.test(url) && !/^[a-z]:[\\/]/i.test(url)) return null;
  if (url.startsWith('/') || url.startsWith('./') || url.startsWith('../') || url.startsWith('~/')
    || /^[A-Za-z0-9._-]+(?:\/[A-Za-z0-9._@+-]+)*(?:#L\d+(?:-L?\d+)?|:\d+(?::\d+)?)?$/.test(url)) {
    return { kind: 'local', target: url };
  }
  return null;
}

function anchorFor(rawHref, labelText, titleText = '') {
  const info = classifyLink(rawHref);
  if (!info) return null;
  const link = el('a');
  if (info.kind === 'local') {
    link.href = '#';
    link.className = 'md-file-link';
    link.dataset.openTarget = info.target;
    link.title = titleText || `Open ${info.target}`;
  } else if (info.kind === 'external') {
    link.href = info.href;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    if (titleText) link.title = titleText;
  } else {
    link.href = info.href;
    if (titleText) link.title = titleText;
  }
  link.textContent = labelText;
  return link;
}

async function openExternalTarget(target) {
  if (!target) return;
  try {
    await api('/api/open', {
      method: 'POST',
      body: { target, cwd: state.currentThread?.cwd || '' },
    });
  } catch (err) {
    toast(err.message || `Could not open ${target}`, 'error');
  }
}

const CODE_KEYWORDS = new Set([
  'async', 'await', 'break', 'case', 'catch', 'chan', 'class', 'const', 'continue',
  'def', 'default', 'defer', 'del', 'elif', 'else', 'enum', 'export', 'extends',
  'fallthrough', 'false', 'finally', 'for', 'from', 'func', 'function', 'go', 'if',
  'import', 'in', 'interface', 'let', 'map', 'match', 'new', 'nil', 'None', 'not',
  'null', 'or', 'package', 'pass', 'private', 'pub', 'public', 'raise', 'range',
  'return', 'select', 'self', 'static', 'struct', 'switch', 'this', 'throw', 'true',
  'True', 'False', 'try', 'type', 'typeof', 'undefined', 'var', 'void', 'while', 'with', 'yield',
]);

/* Zero-dependency syntax highlighter emitting plain text & span nodes only.
   A hand-written scanner keeps it linear on pathological input: an unclosed
   block comment or string no longer makes the engine rescan the rest of the
   file from every candidate position (the old /\/\*[\s\S]*?\*\// was O(N^2)). */
function highlightCode(code, lang) {
  const frag = document.createDocumentFragment();
  const text = String(code ?? '');
  if (!text) return frag;

  if (lang === 'diff' || lang === 'patch') {
    const lines = text.split('\n');
    lines.forEach((line, i) => {
      if (i) frag.appendChild(document.createTextNode('\n'));
      if (line.startsWith('@@')) frag.appendChild(el('span', 'tok-hunk', line));
      else if (line.startsWith('+') && !line.startsWith('+++')) frag.appendChild(el('span', 'tok-add', line));
      else if (line.startsWith('-') && !line.startsWith('---')) frag.appendChild(el('span', 'tok-del', line));
      else frag.appendChild(document.createTextNode(line));
    });
    return frag;
  }

  const hashComments = new Set(['py', 'python', 'sh', 'bash', 'zsh', 'shell', 'yaml', 'yml', 'toml', 'rb', 'ruby', 'r']);
  const hashLang = hashComments.has(lang);
  const n = text.length;
  const isWord = (c) => (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c === '_';
  const isDigit = (c) => c >= '0' && c <= '9';

  let last = 0;
  let i = 0;
  const flushText = (end) => {
    if (end > last) frag.appendChild(document.createTextNode(text.slice(last, end)));
  };

  while (i < n) {
    const ch = text[i];
    const next = text[i + 1];

    /* Line comments: // (JS family) and # (hash-comment languages). */
    if ((!hashLang && ch === '/' && next === '/') || (hashLang && ch === '#')) {
      flushText(i);
      let end = i + (ch === '#' ? 1 : 2);
      while (end < n && text[end] !== '\n') end++;
      frag.appendChild(el('span', 'tok-com', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Block comments, scanned once to the closing (or EOF if unclosed). */
    if (!hashLang && ch === '/' && next === '*') {
      flushText(i);
      let end = i + 2;
      while (end < n && !(text[end] === '*' && text[end + 1] === '/')) end++;
      if (end < n) end += 2;
      frag.appendChild(el('span', 'tok-com', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Strings: ' " ` (backtick only in the JS family). */
    if (ch === '"' || ch === "'" || (ch === '`' && !hashLang)) {
      flushText(i);
      let end = i + 1;
      while (end < n) {
        const c = text[end];
        if (c === '\\') { end += 2; continue; }
        if (c === ch) { end++; break; }
        /* Template literals are the only JS string that may span lines. */
        if (c === '\n' && ch !== '`') break;
        end++;
      }
      frag.appendChild(el('span', 'tok-str', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Numbers. */
    if (isDigit(ch)) {
      flushText(i);
      let end = i;
      while (end < n && isDigit(text[end])) end++;
      if (text[end] === '.' && isDigit(text[end + 1])) {
        end++;
        while (end < n && isDigit(text[end])) end++;
      }
      frag.appendChild(el('span', 'tok-num', text.slice(i, end)));
      i = end;
      last = i;
      continue;
    }

    /* Identifiers & keywords. */
    if ((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch === '_') {
      flushText(i);
      let end = i + 1;
      while (end < n && isWord(text[end])) end++;
      const word = text.slice(i, end);
      if (CODE_KEYWORDS.has(word)) frag.appendChild(el('span', 'tok-kw', word));
      else frag.appendChild(document.createTextNode(word));
      i = end;
      last = i;
      continue;
    }

    i++;
  }

  flushText(n);
  return frag;
}

function codeBlock(code, lang) {
  const wrap = el('div', 'code-block');
  const head = el('div', 'code-head');
  const safeLang = String(lang || 'text').toLowerCase().replace(/[^a-z0-9+#._-]/g, '') || 'text';
  const button = el('button', 'code-copy', 'Copy');
  button.type = 'button';
  button.setAttribute('aria-label', 'Copy code');
  button.addEventListener('click', () => copyText(code, button));
  head.append(el('span', 'code-lang', safeLang), button);

  const pre = el('pre');
  const codeEl = el('code', `language-${safeLang}`);
  if (safeLang !== 'text' && safeLang !== 'txt' && safeLang !== 'plain' && String(code).length <= 24000) {
    codeEl.appendChild(highlightCode(code, safeLang));
  } else {
    codeEl.textContent = code;
  }
  pre.appendChild(codeEl);
  wrap.append(head, pre);
  return wrap;
}

async function copyText(text, button) {
  let ok = false;
  try {
    await navigator.clipboard.writeText(text);
    ok = true;
  } catch {
    try {
      const area = el('textarea');
      area.value = text;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.appendChild(area);
      area.select();
      ok = document.execCommand('copy');
      area.remove();
    } catch { ok = false; }
  }
  if (!ok) return;
  const previous = button.textContent;
  button.textContent = 'Copied';
  button.classList.add('is-copied');
  setTimeout(() => {
    button.textContent = previous;
    button.classList.remove('is-copied');
  }, 1400);
}

/* Find the closing occurrence of `marker` starting at `from`, skipping
   escaped characters and backtick code spans so a delimiter inside
   `\`code\`` is never mistaken for the real closer. */
function findInlineClose(text, marker, from) {
  const ch = marker[0];
  let i = from;
  while (i < text.length) {
    const c = text[i];
    if (c === '\\' && i + 1 < text.length && ESCAPABLE.has(text[i + 1])) {
      i += 2;
      continue;
    }
    if (c === '`') {
      let run = 1;
      while (text[i + run] === '`') run++;
      const close = text.indexOf('`'.repeat(run), i + run);
      if (close > i + run) {
        i = close + run;
        continue;
      }
      i += run;
      continue;
    }
    if (text.startsWith(marker, i)) {
      /* Intraword underscores (snake_case) are neither openers nor closers. */
      if (ch === '_') {
        const prev = i > 0 ? text[i - 1] : '';
        const next = text[i + marker.length] || '';
        if (/\w/.test(prev) && /\w/.test(next)) {
          i += marker.length;
          continue;
        }
      }
      return i;
    }
    i++;
  }
  return -1;
}

/* Parse `[label](dest "title")` starting at `start`, balancing parentheses in
   the destination so Wikipedia-style `Foo_(bar)` URLs survive intact. Returns
   null when the text at `start` is not a well-formed link. */
const MAX_LINK_LABEL = 512;
const MAX_LINK_DEST = 1024;
const MAX_LINK_TITLE = 256;

function parseLink(text, start) {
  if (text[start] !== '[') return null;
  let i = start + 1;
  let label = '';
  while (i < text.length && text[i] !== ']' && text[i] !== '\n' && label.length < MAX_LINK_LABEL) {
    label += text[i];
    i++;
  }
  if (text[i] !== ']' || !label) return null;
  i++;
  if (text[i] !== '(') return null;
  i++;

  while (i < text.length && /\s/.test(text[i])) i++;
  let href = '';
  if (text[i] === '<') {
    let end = i + 1;
    const limit = Math.min(text.length, end + MAX_LINK_DEST);
    while (end < limit && text[end] !== '>') end++;
    if (text[end] !== '>') return null;
    href = text.slice(i + 1, end);
    i = end + 1;
  } else {
    let depth = 0;
    let length = 0;
    while (i < text.length && length < MAX_LINK_DEST) {
      const c = text[i];
      if (c === ')') {
        if (depth === 0) break;
        depth--;
      } else if (c === '(') {
        depth++;
      } else if (c === ' ' || c === '\t' || c === '\n') {
        break;
      }
      href += c;
      length++;
      i++;
    }
    if (length >= MAX_LINK_DEST) return null;
  }

  while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;
  let title = '';
  if (text[i] === '"' || text[i] === "'") {
    const q = text[i];
    let end = i + 1;
    const limit = Math.min(text.length, end + MAX_LINK_TITLE);
    while (end < limit && text[end] !== q) end++;
    if (text[end] === q) {
      title = text.slice(i + 1, end);
      i = end + 1;
    }
  }
  while (i < text.length && (text[i] === ' ' || text[i] === '\t')) i++;
  if (text[i] !== ')') return null;

  return { label, href, title, length: i - start + 1 };
}

function renderInline(parent, text) {
  let index = 0;
  let buffer = '';
  const flush = () => {
    if (buffer) {
      parent.appendChild(document.createTextNode(buffer));
      buffer = '';
    }
  };

  while (index < text.length) {
    const ch = text[index];

    if (ch === '\\' && index + 1 < text.length && ESCAPABLE.has(text[index + 1])) {
      buffer += text[index + 1];
      index += 2;
      continue;
    }

    if (ch === '`') {
      let run = 1;
      while (text[index + run] === '`') run++;
      const close = text.indexOf('`'.repeat(run), index + run);
      if (close > index + run) {
        flush();
        parent.appendChild(el('code', 'inline-code', text.slice(index + run, close).replace(/^ | $/g, '')));
        index = close + run;
        continue;
      }
      /* No matching run: the whole opener is literal. Advancing by the run
         (not one char) keeps runs of unmatched backticks linear. */
      buffer += text.slice(index, index + run);
      index += run;
      continue;
    }

    if (ch === '*' || ch === '_' || ch === '~') {
      const doubled = text[index + 1] === ch;
      const tripled = ch !== '~' && doubled && text[index + 2] === ch;
      if (ch === '~' && !doubled) {
        buffer += ch;
        index++;
        continue;
      }
      if (ch === '_' && index > 0 && /\w/.test(text[index - 1] || '') && /\w/.test(text[index + 1] || '')) {
        buffer += ch;
        index++;
        continue;
      }
      const markerLength = tripled ? 3 : (doubled ? 2 : 1);
      const innerStart = index + markerLength;
      const afterOpen = text[innerStart] || '';
      if (!afterOpen || /\s/.test(afterOpen)) {
        buffer += ch;
        index++;
        continue;
      }
      const marker = ch.repeat(markerLength);
      const close = findInlineClose(text, marker, innerStart);
      if (close < 0) {
        buffer += ch;
        index++;
        continue;
      }
      const inner = text.slice(innerStart, close);
      if (!inner.trim()) {
        buffer += ch;
        index++;
        continue;
      }
      flush();
      if (tripled) {
        const em = el('em');
        renderInline(em, inner);
        const strong = el('strong');
        strong.appendChild(em);
        parent.appendChild(strong);
      } else {
        const node = doubled ? el(ch === '~' ? 'del' : 'strong') : el('em');
        renderInline(node, inner);
        parent.appendChild(node);
      }
      index = close + markerLength;
      continue;
    }

    if (ch === '[') {
      const link = parseLink(text, index);
      if (link) {
        const anchor = anchorFor(link.href, link.label, link.title);
        if (anchor) {
          flush();
          parent.appendChild(anchor);
          index += link.length;
          continue;
        }
      }
      buffer += ch;
      index++;
      continue;
    }

    if (ch === '<') {
      const match = /^<((?:https?:\/\/|mailto:|file:\/\/)[^\s>]+)>/i.exec(text.slice(index));
      if (match) {
        const link = anchorFor(match[1], match[1].replace(/^mailto:/i, ''));
        if (link) {
          flush();
          parent.appendChild(link);
          index += match[0].length;
          continue;
        }
      }
    }

    if ((ch === 'h' || ch === 'H') && (index === 0 || !/[A-Za-z0-9_]/.test(text[index - 1]))) {
      const match = BARE_URL_RE.exec(text.slice(index));
      if (match) {
        let url = match[0];
        while (/[.,;:!?]$/.test(url)) url = url.slice(0, -1);
        const link = anchorFor(url, url);
        if (link) {
          flush();
          parent.appendChild(link);
          index += url.length;
          continue;
        }
      }
    }

    buffer += ch;
    index++;
  }
  flush();
}

function renderListBlock(lines, startIndex, depth = 0) {
  const first = LIST_ITEM_RE.exec(lines[startIndex]);
  const baseIndent = first[1].replace(/\t/g, '  ').length;
  const ordered = Boolean(first[3]);
  const list = el(ordered ? 'ol' : 'ul', 'md-list');
  if (ordered && Number(first[3]) > 1) list.start = Number(first[3]);

  let index = startIndex;
  while (index < lines.length) {
    const match = LIST_ITEM_RE.exec(lines[index]);
    if (!match) break;
    const indent = match[1].replace(/\t/g, '  ').length;
    const itemOrdered = Boolean(match[3]);
    if (indent < baseIndent) break;
    if (indent > baseIndent) {
      if (depth >= MAX_MD_DEPTH) {
        const li = el('li');
        renderInline(li, match[4]);
        list.appendChild(li);
        index++;
        continue;
      }
      const parentLi = list.lastElementChild;
      const nested = renderListBlock(lines, index, depth + 1);
      if (parentLi) parentLi.appendChild(nested.node);
      else list.appendChild(nested.node);
      index = nested.nextIndex;
      continue;
    }
    if (itemOrdered !== ordered) break;

    const li = el('li');
    const content = match[4];
    const task = !ordered ? TASK_RE.exec(content) : null;
    if (task) {
      li.className = 'md-task-item';
      const box = el('input', 'md-task-box');
      box.type = 'checkbox';
      box.disabled = true;
      box.checked = task[1].toLowerCase() === 'x';
      const label = el('span');
      renderInline(label, task[2]);
      li.append(box, label);
    } else {
      renderInline(li, content);
    }
    list.appendChild(li);
    index++;
  }
  return { node: list, nextIndex: index };
}

function renderTableBlock(lines, startIndex) {
  const headers = splitTableRow(lines[startIndex]);
  const aligns = tableAlignments(lines[startIndex + 1]);
  const wrap = el('div', 'md-table-wrap');
  const table = el('table', 'md-table');

  const thead = el('thead');
  const headRow = el('tr');
  headers.forEach((cell, col) => {
    const th = el('th');
    if (aligns[col] && aligns[col] !== 'left') th.style.textAlign = aligns[col];
    renderInline(th, cell);
    headRow.appendChild(th);
  });
  thead.appendChild(headRow);
  table.appendChild(thead);

  const tbody = el('tbody');
  let index = startIndex + 2;
  while (index < lines.length && lines[index].trim() && lines[index].includes('|')) {
    if (FENCE_RE.test(lines[index])) break;
    const cells = splitTableRow(lines[index]);
    const tr = el('tr');
    for (let col = 0; col < headers.length; col++) {
      const td = el('td');
      if (aligns[col] && aligns[col] !== 'left') td.style.textAlign = aligns[col];
      renderInline(td, cells[col] || '');
      tr.appendChild(td);
    }
    tbody.appendChild(tr);
    index++;
  }
  if (tbody.children.length) table.appendChild(tbody);
  wrap.appendChild(table);
  return { node: wrap, nextIndex: index };
}

/* Extract the language token from a fenced code block info string. Accepts an
   arbitrary info string (`ts title="app.ts"`, `{.python}`) and returns the
   first whitespace-delimited token with quotes/braces stripped. */
function fenceLang(info) {
  const token = String(info || '').trim().split(/\s+/)[0] || '';
  let lang = token.replace(/^["']+|["']+$/g, '');
  const cls = /^\{\.([\w+#._-]+)/.exec(lang);
  if (cls) lang = cls[1];
  return lang;
}

function renderMarkdown(text, depth = 0) {
  const fragment = document.createDocumentFragment();
  const lines = String(text ?? '').replace(/\r\n?/g, '\n').split('\n');
  let index = 0;

  while (index < lines.length) {
    const line = lines[index];

    if (!line.trim()) {
      index++;
      continue;
    }

    const fence = FENCE_RE.exec(line);
    if (fence) {
      const marker = fence[1][0];
      const minLength = fence[1].length;
      const body = [];
      index++;
      while (index < lines.length) {
        const close = /^\s{0,3}(```+|~~~+)\s*$/.exec(lines[index]);
        if (close && close[1][0] === marker && close[1].length >= minLength) {
          index++;
          break;
        }
        body.push(lines[index]);
        index++;
      }
      fragment.appendChild(codeBlock(body.join('\n'), fenceLang(fence[2])));
      continue;
    }

    const heading = HEADING_RE.exec(line);
    if (heading) {
      const level = Math.min(heading[1].length, 4);
      const node = el(`h${level}`);
      renderInline(node, heading[2]);
      fragment.appendChild(node);
      index++;
      continue;
    }

    if (HR_RE.test(line)) {
      fragment.appendChild(el('hr'));
      index++;
      continue;
    }

    if (isTableStart(lines, index)) {
      const tbl = renderTableBlock(lines, index);
      fragment.appendChild(tbl.node);
      index = tbl.nextIndex;
      continue;
    }

    if (LIST_ITEM_RE.test(line)) {
      const lst = renderListBlock(lines, index, depth);
      fragment.appendChild(lst.node);
      index = lst.nextIndex;
      continue;
    }

    if (QUOTE_RE.test(line)) {
      const quoted = [];
      while (index < lines.length) {
        const quote = QUOTE_RE.exec(lines[index]);
        if (!quote) break;
        quoted.push(quote[1]);
        index++;
      }
      const box = el('blockquote');
      if (depth >= MAX_MD_DEPTH) {
        const p = el('p', 'md-p');
        renderInline(p, quoted.join('\n'));
        box.appendChild(p);
      } else {
        box.appendChild(renderMarkdown(quoted.join('\n'), depth + 1));
      }
      fragment.appendChild(box);
      continue;
    }

    const paragraph = [];
    while (index < lines.length && lines[index].trim() && !isBlockStart(lines, index)) {
      paragraph.push(lines[index].trim());
      index++;
    }
    if (!paragraph.length) {
      index++;
      continue;
    }
    const p = el('p', 'md-p');
    paragraph.forEach((chunk, i) => {
      if (i) p.appendChild(document.createElement('br'));
      renderInline(p, chunk);
    });
    fragment.appendChild(p);
  }

  return fragment;
}

function renderMarkdownInto(container, text) {
  container.replaceChildren(renderMarkdown(text));
}

/* ---------------------------------------------------------- model pickers */

function prettifyModelId(id) {
  const tail = String(id || '').split('/').filter(Boolean).pop() || '';
  return tail
    .replace(/[-_.]+/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
    .replace(/\b([a-z])/g, (m) => m.toUpperCase());
}

function effortFor(text) {
  const value = String(text || '');
  for (const effort of EFFORTS) {
    if (effort.re.test(value)) return effort.key;
  }
  return 'default';
}

function stripEffort(text) {
  let out = String(text || '');
  for (let pass = 0; pass < 2; pass++) {
    let changed = false;
    for (const effort of EFFORTS) {
      if (!effort.re.test(out)) continue;
      const next = out.replace(effort.re, '').replace(/[\s\-_.:]+$/, '').replace(/\(\s*$/, '').trim();
      if (next && next !== out) {
        out = next;
        changed = true;
        break;
      }
    }
    if (!changed) break;
  }
  return out || String(text || '');
}

function effortRank(key) {
  const idx = EFFORT_ORDER.indexOf(key);
  return idx < 0 ? 99 : idx;
}

/* Collapse `-low|-medium|-high|-xhigh` / `(Low)|(High)` variants into one row. */
function modelGroups() {
  const groups = new Map();
  for (const model of state.models) {
    const idEffort = effortFor(model.id);
    const labelEffort = effortFor(model.label);
    const effort = idEffort !== 'default' ? idEffort : labelEffort;
    const baseId = idEffort !== 'default' ? stripEffort(model.id) : model.id;
    const key = `${model.provider}::${baseId}`;
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        provider: model.provider,
        baseId,
        name: '',
        variants: new Map(),
      };
      groups.set(key, group);
    }
    if (!group.variants.has(effort)) group.variants.set(effort, model);
    let label = model.label === model.id ? prettifyModelId(baseId) : model.label;
    if (labelEffort !== 'default') label = stripEffort(model.label);
    if (label) {
      const current = group.name;
      if (!current || label.length < current.length) group.name = label;
    }
  }

  const out = [];
  for (const group of groups.values()) {
    group.name = group.name || prettifyModelId(group.baseId) || group.baseId;
    group.efforts = [...group.variants.keys()].sort((a, b) => effortRank(a) - effortRank(b));
    group.haystack = [
      group.name,
      group.baseId,
      group.provider,
      PROVIDER_SECTIONS[group.provider] || '',
      providerLabel(group.provider),
      ...[...group.variants.values()].flatMap((model) => [model.id, model.label]),
    ].join(' ').toLowerCase();
    out.push(group);
  }

  const providerRank = (provider) => {
    const idx = PROVIDER_ORDER.indexOf(provider);
    return idx < 0 ? 99 : idx;
  };
  out.sort((a, b) => providerRank(a.provider) - providerRank(b.provider) || a.name.localeCompare(b.name));
  return out;
}

function groupForSelection(selection, groups) {
  if (!selection?.provider || !selection?.model) return null;
  for (const group of groups) {
    if (group.provider !== selection.provider) continue;
    for (const model of group.variants.values()) {
      if (model.id === selection.model) return group;
    }
  }
  return null;
}

function groupDefaultModel(group, current) {
  if (current && group.variants.has(current)) return group.variants.get(current);
  if (group.variants.has('default')) return group.variants.get('default');
  const ranked = [...group.efforts].reverse().filter((key) => key !== 'default');
  for (const key of ranked) {
    const model = group.variants.get(key);
    if (model) return model;
  }
  return group.variants.values().next().value || null;
}

function modelEffortBadge(provider, id) {
  const group = groupForSelection({ provider, model: id }, modelGroups());
  if (!group) return '';
  const entry = [...group.variants.entries()].find(([, model]) => model.id === id);
  if (!entry || entry[0] === 'default') return '';
  return EFFORT_LABELS[entry[0]] || '';
}

function renderModelPill() {
  if (!dom.modelPillBtn) return;
  const hasThread = Boolean(state.currentThreadId);
  const provider = state.selection.provider || '';
  const model = state.selection.model || '';
  dom.modelPillBtn.disabled = !hasThread;
  dom.modelPillBtn.dataset.provider = provider;
  dom.modelPillDot.className = `model-dot prov-${provider || 'unknown'}`;

  if (!hasThread) {
    dom.modelPillLabel.textContent = 'No thread';
    dom.modelPillEffort.hidden = true;
    dom.modelPillBtn.title = 'Select a thread to pick a model';
    return;
  }
  if (!model) {
    dom.modelPillLabel.textContent = 'No models';
    dom.modelPillEffort.hidden = true;
    return;
  }
  const group = groupForSelection({ provider, model }, modelGroups());
  dom.modelPillLabel.textContent = group ? group.name : modelLabel(provider, model);
  const badge = modelEffortBadge(provider, model);
  dom.modelPillEffort.textContent = badge;
  dom.modelPillEffort.hidden = !badge;
  dom.modelPillBtn.title = `${providerLabel(provider)} · ${model}`;
}

function rememberRecent(group) {
  if (!group) return;
  const key = group.key;
  state.recentModels = [key, ...state.recentModels.filter((item) => item !== key)].slice(0, RECENT_LIMIT);
  writeList(RECENT_KEY, state.recentModels);
}

function togglePin(group) {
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

function modelRow(group, index) {
  const selectedGroup = Boolean(groupForSelection(state.selection, [group]));
  const currentEffort = selectedGroup ? activeGroupEffort(group) : '';
  const row = el('div', `model-row${selectedGroup ? ' is-selected' : ''}`);
  row.dataset.index = String(index);
  row.setAttribute('role', 'option');
  row.setAttribute('tabindex', '-1');
  row.setAttribute('aria-selected', selectedGroup ? 'true' : 'false');

  const dot = el('span', `model-dot prov-${group.provider || 'unknown'}`);
  row.appendChild(dot);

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

function appendModelSection(list, title, groups, cursor) {
  if (!groups.length) return;
  const box = el('div', 'model-group');
  box.appendChild(el('div', 'model-group-head', title));
  for (const group of groups) box.appendChild(modelRow(group, cursor.index++));
  list.appendChild(box);
}

function renderModelList() {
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

  if (!state.currentThreadId) {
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

function setModelPickActive(index, scroll = true) {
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

function moveModelPick(delta) {
  const count = dom.modelList?.querySelectorAll('.model-row').length || 0;
  if (!count) return;
  if (modelPick.active < 0) {
    setModelPickActive(0);
    return;
  }
  setModelPickActive((modelPick.active + delta + count) % count);
}

function activeModelRow() {
  if (!dom.modelList || modelPick.active < 0) return null;
  const row = dom.modelList.querySelector(`.model-row[data-index="${modelPick.active}"]`);
  if (!row) return null;
  return modelPick.rows[modelPick.active] || null;
}

function openModelPicker() {
  if (!state.currentThreadId || !dom.modelPop) return;
  modelPick.open = true;
  modelPick.query = '';
  if (dom.modelSearch) dom.modelSearch.value = '';
  dom.modelPop.hidden = false;
  dom.modelPillBtn.setAttribute('aria-expanded', 'true');
  dom.modelPillBtn.classList.add('is-open');
  renderModelList();
  try { dom.modelSearch.focus({ preventScroll: true }); dom.modelSearch.select?.(); } catch { /* ignore */ }
}

function closeModelPicker() {
  if (!modelPick.open || !dom.modelPop) return;
  modelPick.open = false;
  dom.modelPop.hidden = true;
  dom.modelPillBtn.setAttribute('aria-expanded', 'false');
  dom.modelPillBtn.classList.remove('is-open');
  modelPick.query = '';
  if (dom.modelSearch) dom.modelSearch.value = '';
}

function toggleModelPicker() {
  if (modelPick.open) closeModelPicker();
  else openModelPicker();
}

function chooseModel(model, group, close = true) {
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

function activeGroupEffort(group) {
  if (!group) return '';
  for (const [key, model] of group.variants.entries()) {
    if (model.provider === state.selection.provider && model.id === state.selection.model) return key;
  }
  return '';
}

function handleModelSearchKey(event) {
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

function fillProviderSelect(select, preferred) {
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

function fillModalModels() {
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

function truthyStatus(value) {
  if (typeof value === 'boolean') return value;
  if (typeof value === 'string') return /^(ok|ready|up|true|connected|available|running)$/i.test(value);
  if (value && typeof value === 'object') {
    if (typeof value.ok === 'boolean') return value.ok;
    if (typeof value.ready === 'boolean') return value.ready;
    return /^(ok|ready|up|connected|available|running)$/i.test(String(value.status || ''));
  }
  return false;
}

/* /api/health reports providers as [{name, ok}] (or an object map). */
function providerOk(providers, name) {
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

function renderProviderChips(providers) {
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

function setConn(kind, label) {
  if (!dom.connState) return;
  dom.connState.className = `conn is-${kind}`;
  const text = dom.connState.querySelector('.conn-text');
  if (text) text.textContent = label;
}

function renderHealth(health) {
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

function renderHealthFailure(err) {
  dom.rssText.textContent = err && err.status === 401 ? 'RSS auth' : 'RSS —';
  dom.rssBadge.classList.remove('is-warn', 'is-muted');
  dom.rssBadge.classList.add('is-bad');
  dom.rssBadge.title = err?.message || 'Server unreachable';
  dom.providerChips.replaceChildren();
}

async function loadHealth() {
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

async function loadModels() {
  let fallback = false;
  try {
    const raw = await api('/api/models');
    fallback = Boolean(raw && typeof raw === 'object' && !Array.isArray(raw) && raw.fallback === true);
    const models = normalizeModels(raw);
    state.models = models.length ? models : FALLBACK_MODELS.slice();
  } catch {
    /* A failed fetch is not the fallback contract; health polling will retry. */
    state.models = state.models.length ? state.models : FALLBACK_MODELS.slice();
  }
  state.modelsFallback = fallback;
  renderModelPill();
  if (dom.newThreadDialog.open) fillModalModels();
  if (fallback) scheduleModelsRetry();
  else resetModelsRetry();
}

function resetModelsRetry() {
  clearTimeout(modelsRetryTimer);
  modelsRetryTimer = 0;
  modelsRetryCount = 0;
}

/* OpenCode lists its models a beat after boot; poll until the cache is warm. */
function scheduleModelsRetry() {
  if (modelsRetryTimer || modelsRetryCount >= MODELS_RETRY_MAX) return;
  modelsRetryTimer = setTimeout(() => {
    modelsRetryTimer = 0;
    modelsRetryCount += 1;
    loadModels();
  }, MODELS_RETRY_MS);
}

/* Health transition: opencode came up after a fallback boot — pull the real list. */
function modelsWantedByHealth(health) {
  if (!state.modelsFallback) return false;
  return providerOk(health?.providers, 'opencode');
}

/* --------------------------------------------------------------- threads */

function threadGroups(list = state.threads) {
  const groups = new Map();
  for (const thread of list) {
    const path = String(thread.cwd || '').replace(/\/+$/, '');
    if (!groups.has(path)) groups.set(path, []);
    groups.get(path).push(thread);
  }
  return [...groups.entries()].map(([path, threads]) => {
    const known = state.projects.find((project) => project.path === path);
    return [path ? (known?.name || basename(path) || path) : 'No project', threads];
  });
}

function threadRow(thread) {
  const running = isThreadRunning(thread.id) || thread.status === 'running';
  const row = el('li', `thread-row${thread.id === state.currentThreadId ? ' is-active' : ''}${running ? ' is-running' : ''}${thread.resolved ? ' is-resolved' : ''}`);
  const open = el('div', 'thread-open');
  open.dataset.id = thread.id;
  open.setAttribute('role', 'button');
  open.setAttribute('tabindex', '0');
  open.title = thread.cwd ? `Double-click to rename · ${thread.cwd}` : 'Double-click to rename';

  const top = el('div', 'thread-top');
  top.appendChild(el('span', `prov-dot prov-${thread.provider || 'unknown'}`));
  top.appendChild(el('span', 'thread-title', thread.title));
  if (running) {
    const dot = el('span', 'status-dot is-running');
    dot.title = 'Streaming';
    top.appendChild(dot);
  } else if (thread.status === 'error') {
    top.appendChild(el('span', 'status-dot is-error'));
  } else if (thread.resolved) {
    const doneMark = svgIcon('check', 'ic resolved-mark');
    doneMark.setAttribute('title', 'Resolved');
    top.appendChild(doneMark);
  }
  open.appendChild(top);

  const sub = el('div', 'thread-sub');
  sub.appendChild(el('span', '', providerLabel(thread.provider)));
  const stamp = thread.resolved ? (thread.resolvedAt || thread.updatedAt) : thread.updatedAt;
  if (stamp) {
    sub.appendChild(el('span', '', '·'));
    sub.appendChild(el('span', '', relativeTime(stamp)));
  }
  const runningSubs = runningSubagentsFor(thread.id);
  if (runningSubs.length > 0) {
    sub.appendChild(el('span', 'tasks-live', `· ${runningSubs.length} subagent${runningSubs.length === 1 ? '' : 's'} running`));
  } else if (thread.childCount > 0) {
    sub.appendChild(el('span', 'tasks', `· ${thread.childCount} task${thread.childCount === 1 ? '' : 's'}`));
  }
  open.appendChild(sub);
  row.appendChild(open);

  const actions = el('div', 'thread-actions');
  const resolveBtn = el('button', `thread-act thread-resolve${thread.resolved ? ' is-reopen' : ''}`);
  resolveBtn.type = 'button';
  resolveBtn.dataset.action = 'resolve';
  resolveBtn.dataset.id = thread.id;
  resolveBtn.title = thread.resolved ? `Reopen ${thread.title}` : `Mark ${thread.title} resolved`;
  resolveBtn.setAttribute('aria-label', resolveBtn.title);
  resolveBtn.appendChild(svgIcon(thread.resolved ? 'reopen' : 'check'));
  actions.appendChild(resolveBtn);

  const del = el('button', 'thread-act thread-del');
  del.type = 'button';
  del.dataset.action = 'delete';
  del.dataset.id = thread.id;
  del.title = `Delete ${thread.title}`;
  del.setAttribute('aria-label', `Delete thread ${thread.title}`);
  del.appendChild(svgIcon('trash'));
  actions.appendChild(del);

  row.appendChild(actions);
  return row;
}

function renderThreads() {
  /* A background refresh (SSE, poll) must not clobber an in-progress inline
     rename; the rename's own finish path removes the input and re-renders. */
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
    head.appendChild(el('span', 'g-count', String(threads.length)));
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
    toggle.appendChild(el('span', 'g-count', String(resolvedThreads.length)));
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
  dom.threadCount.textContent = activeThreads.length
    ? String(activeThreads.length)
    : (state.threads.length ? '0' : '');
  if (activeRow) {
    try { activeRow.scrollIntoView({ block: 'nearest' }); } catch { /* ignore */ }
  }
}

function syncRunningFromList() {
  const listed = new Set(state.threads.map((thread) => thread.id));
  for (const thread of state.threads) {
    if (thread.status === 'running') state.runningThreads.add(thread.id);
    else if (!state.liveTurns.has(thread.id)) state.runningThreads.delete(thread.id);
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
}

async function loadThreads() {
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

async function loadProjects() {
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

function renderProjectSurfaces() {
  if (dom.newThreadDialog?.open) renderProjectPicker();
  if (!state.currentThreadId) renderEmptyState();
}

/* ------------------------------------------------------ slash command palette */

function currentCommandCwd() {
  return state.currentThread?.cwd || readStored(LAST_CWD_KEY) || '';
}

function currentCommands() {
  return state.commands.get(currentCommandCwd()) || [];
}

/* Commands are workspace-scoped (project commands and skills live under cwd),
   so cache one list per working directory and never refetch a warm key. */
function loadCommands(cwd) {
  const key = String(cwd || '');
  if (state.commands.has(key)) return Promise.resolve(state.commands.get(key));
  const pending = state.commandsPending.get(key);
  if (pending) return pending;

  const request = api(`/api/commands?cwd=${encodeURIComponent(key)}`)
    .then((raw) => {
      const list = Array.isArray(raw?.commands) ? raw.commands : [];
      const commands = list.map(normalizeCommand).filter(Boolean);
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

function syncCommandsForThread(thread) {
  const cwd = thread?.cwd || currentCommandCwd();
  if (cwd) loadCommands(cwd);
}

function filterCommands(query) {
  const needle = String(query || '').trim().toLowerCase();
  const commands = currentCommands();
  if (!needle) return commands;
  return commands.filter((cmd) => cmd.name.toLowerCase().includes(needle)
    || cmd.description.toLowerCase().includes(needle));
}

function setSlashActive(index) {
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

function renderSlashPop() {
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

function closeSlashPop() {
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

function updateSlashPop() {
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

function handleSlashKey(event) {
  if (!slashPick.open) return false;
  if (event.isComposing || composing) return false;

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

function activeThreadResolved() {
  const id = state.currentThreadId;
  if (!id) return false;
  const current = state.currentThread?.id === id ? state.currentThread : null;
  const listed = state.threads.find((thread) => thread.id === id);
  return Boolean(current?.resolved || listed?.resolved);
}

function runNativeCommand(name) {
  if (!state.currentThreadId && ['resolve', 'reopen', 'diff'].includes(name)) {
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
    case 'diff':
      openDiff();
      break;
    case 'new':
      openNewThread();
      break;
    case 'usage':
      openUsageDrawer();
      break;
    default:
      break;
  }
}

function selectSlashCommand(cmd) {
  closeSlashPop();
  if (!cmd) return;

  if (cmd.kind === 'native') {
    dom.prompt.value = '';
    autosize();
    if (state.currentThreadId) state.drafts.set(state.currentThreadId, '');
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
  if (state.currentThreadId) state.drafts.set(state.currentThreadId, next);
  setRunningUI();
  dom.prompt.focus();
  try { dom.prompt.setSelectionRange(next.length, next.length); } catch { /* ignore */ }
}

async function toggleResolveThread(id) {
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

/* Drop every piece of per-thread client state so a deleted (or replaced)
   thread never leaks streams, caches, or sidebar "running" dots. */
function pruneThreadState(id) {
  if (!id) return;
  state.runningThreads.delete(id);
  state.cancelling.delete(id);
  state.liveTurns.delete(id);
  state.lastSeq.delete(id);
  state.drafts.delete(id);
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

async function deleteThread(id) {
  const thread = state.threads.find((item) => item.id === id);
  const title = thread?.title || 'this thread';
  if (!window.confirm(`Delete "${title}"? This cannot be undone.`)) return;
  try {
    await api(`/api/threads/${encodeURIComponent(id)}`, { method: 'DELETE' });
    state.threads = state.threads.filter((item) => item.id !== id);
    pruneThreadState(id);
    renderThreads();
    if (state.currentThreadId === id) clearThread();
    toast('Thread deleted');
  } catch (err) {
    toast(err.message || 'Could not delete thread.', 'error');
  }
}

/* ---------------------------------------------------------- thread detail */

function syncResolveButton(thread) {
  if (!dom.resolveBtn) return;
  const canToggle = Boolean(thread && !thread.parentId);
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

function renderThreadMeta() {
  const thread = state.currentThread;
  syncResolveButton(thread);
  if (!thread) {
    dom.threadTitle.textContent = 'Select a thread';
    dom.threadTitle.classList.remove('is-renamable');
    dom.threadMeta.replaceChildren();
    document.title = 'acp-connector';
    return;
  }

  if (!dom.threadTitle.querySelector('input')) {
    dom.threadTitle.textContent = thread.title;
    dom.threadTitle.classList.add('is-renamable');
    dom.threadTitle.title = 'Double-click to rename';
  }
  document.title = `${thread.title} · acp-connector`;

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

  if (thread.cwd) {
    parts.push(el('span', 'sep cwd-sep', '·'));
    const cwd = el('span', 'meta-item meta-cwd', thread.cwd);
    cwd.title = thread.cwd;
    parts.push(cwd);
  }

  dom.threadMeta.replaceChildren(...parts);
}

/* When a delegated child thread is open, offer an explicit way back to the
   parent conversation (and mark the pane as a child thread). */
function renderChildBanner() {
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

function titleFromResponse(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return '';
  const inner = raw.data && typeof raw.data === 'object' && !Array.isArray(raw.data) ? raw.data : null;
  const thread = raw.thread || (inner && inner.thread) || null;
  return String(pick(raw, 'title') || (thread && pick(thread, 'title')) || (inner && pick(inner, 'title')) || '').trim();
}

function threadIdFromResponse(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return '';
  const inner = raw.data && typeof raw.data === 'object' && !Array.isArray(raw.data) ? raw.data : null;
  const thread = raw.thread || (inner && inner.thread) || inner || raw;
  return String(pick(thread, 'id', 'threadId') || pick(raw, 'threadId', 'id') || '').trim();
}

function applyThreadTitle(id, rawTitle) {
  const title = typeof rawTitle === 'string' ? rawTitle.trim() : '';
  if (!id || !title) return;
  const listed = state.threads.find((thread) => thread.id === id);
  if (listed) listed.title = title;
  if (state.currentThread && state.currentThread.id === id) state.currentThread.title = title;
  renderThreads();
  if (state.currentThreadId === id) renderThreadMeta();
}

async function renameThread(id, rawTitle) {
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

function startHeaderRename() {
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

function startSidebarRename(id) {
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

function projectCard(project, onPick) {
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

function renderEmptyState() {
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

function renderEmptyConversation() {
  const wrap = el('div', 'muted-note');
  wrap.style.textAlign = 'center';
  wrap.style.padding = '18px 8px';
  wrap.textContent = 'No messages yet. Send the first prompt below.';
  return wrap;
}

/* Blob previews are already local; server URLs need the bearer token as a query
   parameter because <img> cannot send an Authorization header. */
function attachmentSrc(url) {
  const value = String(url || '');
  if (!value || !state.token || value.startsWith('blob:') || value.startsWith('data:')) return value;
  const sep = value.includes('?') ? '&' : '?';
  return `${value}${sep}token=${encodeURIComponent(state.token)}`;
}

/* Renders user-message thumbnails. Images are plain <img> nodes (no
   innerHTML) and click opens the shared lightbox. */
function renderUserAttachments(container, attachments) {
  const list = Array.isArray(attachments) ? attachments.filter((att) => att && att.url) : [];
  if (!list.length) return null;
  const wrap = el('div', 'msg-attachments');
  for (const att of list) {
    const button = el('button', 'msg-attachment');
    button.type = 'button';
    button.title = att.name || 'Attached image';
    button.setAttribute('aria-label', `Preview ${att.name || 'attached image'}`);
    const img = el('img');
    img.src = attachmentSrc(att.url);
    img.alt = att.name || 'Attached image';
    img.loading = 'lazy';
    button.appendChild(img);
    /* Read img.src at click time so an optimistic blob preview that was later
       swapped for the persisted URL still opens the right image. */
    button.addEventListener('click', () => openLightbox(img.src, att.name));
    wrap.appendChild(button);
  }
  container.appendChild(wrap);
  return wrap;
}

function renderMessage(message, fallbackProvider = '') {
  if (message.role === 'system') {
    const sub = parseSubagentPayload(message.content);
    if (sub) {
      const card = createSubagentCard(sub);
      if (collectingPersistedSubs) registerPersistedSubagent(sub, card);
      const wrap = el('div', 'subs-list is-persisted');
      wrap.appendChild(card.root);
      return wrap;
    }
    const note = el('div', 'msg msg-system', message.content);
    return note;
  }

  if (message.role === 'user') {
    const article = el('article', 'msg msg-user');
    if (message.id) article.dataset.messageId = message.id;
    if (message.content) renderMarkdownInto(article, message.content);
    renderUserAttachments(article, message.attachments);
    return article;
  }

  if (message.role === 'tool_summary' || message.role === 'tool') {
    return renderPersistedToolGroup([message]);
  }

  const article = el('article', 'msg msg-assistant');
  const meta = el('div', 'msg-meta');
  const provider = message.provider || fallbackProvider || state.currentThread?.provider || '';
  meta.appendChild(el('span', `who prov-${provider}`, providerLabel(provider)));
  if (message.model) {
    meta.appendChild(el('span', 'sep', '·'));
    meta.appendChild(el('span', 'model', modelLabel(provider, message.model)));
  }
  if (message.createdAt) meta.appendChild(el('span', 'time', formatClock(message.createdAt)));
  if (message.content) {
    const copyBtn = el('button', 'msg-copy-btn', 'Copy');
    copyBtn.type = 'button';
    copyBtn.title = 'Copy message';
    copyBtn.addEventListener('click', () => copyText(message.content, copyBtn));
    meta.appendChild(copyBtn);
  }
  article.appendChild(meta);

  const body = el('div', 'md');
  renderMarkdownInto(body, message.content);
  article.appendChild(body);
  return article;
}

const TOOL_VERBS = {
  read_file: 'Read',
  read: 'Read',
  view_file: 'Read',
  edit_file: 'Edited',
  write_file: 'Wrote',
  write: 'Wrote',
  replace_file_content: 'Edited',
  multi_replace_file_content: 'Edited',
  run_command: 'Ran',
  bash: 'Ran',
  shell: 'Ran',
  execute: 'Ran',
  grep: 'Searched',
  grep_search: 'Searched',
  ripgrep: 'Searched',
  search: 'Searched',
  glob: 'Listed',
  find_by_name: 'Listed',
  list_dir: 'Listed',
  ls: 'Listed',
  search_web: 'Searched web',
  web_search: 'Searched web',
  delegate_task: 'Delegated',
  cancel_task: 'Cancelled',
};

function shortenToolDetail(raw) {
  let text = String(raw || '').trim();
  if (!text || text === 'no output') return '';
  const cwd = state.currentThread?.cwd || '';
  if (cwd && text.startsWith(cwd)) {
    let rel = text.slice(cwd.length).replace(/^\/+/, '');
    if (rel) text = rel;
  }
  return text.length > 90 ? `${text.slice(0, 89)}…` : text;
}

function formatToolLabel(name) {
  const key = String(name || 'tool').trim().toLowerCase();
  if (TOOL_VERBS[key]) return TOOL_VERBS[key];
  return String(name || 'tool').replace(/_/g, ' ');
}

function describeTool(name, detail) {
  const verb = formatToolLabel(name);
  const short = shortenToolDetail(detail);
  return short ? `${verb} ${short}` : verb;
}

function parseToolSummaryLine(content) {
  const raw = String(content || '').trim();
  const idx = raw.indexOf(':');
  if (idx > 0 && idx < 40 && !/\s/.test(raw.slice(0, idx))) {
    return { name: raw.slice(0, idx).trim(), detail: raw.slice(idx + 1).trim() };
  }
  return { name: 'tool', detail: raw };
}

function renderPersistedToolGroup(items) {
  const group = el('details', 'tool-group is-done');
  const head = el('summary', 'tool-group-head');
  const parsed = items.map((m) => parseToolSummaryLine(m.content));
  const labelText = parsed.length === 1
    ? describeTool(parsed[0].name, parsed[0].detail)
    : `Used ${parsed.length} tools`;
  head.append(
    el('span', 'status-dot'),
    el('span', 'tool-group-label', labelText),
    el('span', 'tool-group-chev', '▸'),
  );
  const body = el('div', 'tool-group-body');
  for (const item of parsed) {
    const row = el('div', 'tool-row-static');
    row.append(el('span', 'status-dot'), el('span', 'tool-name', formatToolLabel(item.name)));
    const short = shortenToolDetail(item.detail);
    if (short) {
      const det = el('span', 'tool-detail', short);
      det.title = item.detail;
      row.appendChild(det);
    }
    body.appendChild(row);
  }
  group.append(head, body);
  return group;
}

function renderMessages(messages) {
  state.messages = Array.isArray(messages) ? messages.slice() : [];
  const fragment = document.createDocumentFragment();
  persistedSubCards = new Map();
  collectingPersistedSubs = true;
  try {
    if (!messages.length) fragment.appendChild(renderEmptyConversation());
    let toolBatch = [];
    const flushToolBatch = () => {
      if (!toolBatch.length) return;
      fragment.appendChild(renderPersistedToolGroup(toolBatch));
      toolBatch = [];
    };
    for (const message of messages) {
      if (message.role === 'tool_summary' || message.role === 'tool') {
        toolBatch.push(message);
        continue;
      }
      flushToolBatch();
      fragment.appendChild(renderMessage(message));
    }
    flushToolBatch();
  } finally {
    collectingPersistedSubs = false;
  }
  dom.messagesInner.replaceChildren(fragment);
  /* Any in-flight streamed turn was just replaced; start fresh on the next delta. */
  state.turn = null;
  renderQuickReplies();
  scrollToBottom();
}

/* -------------------------------------------------- questions & quick reply */

function currentPendingQuestion() {
  if (!state.currentThreadId) return null;
  return state.pendingQuestions.get(state.currentThreadId) || null;
}

function renderQuestionModal() {
  if (!dom.questionOverlay || !dom.questionBody) return;
  const pending = currentPendingQuestion();
  if (!pending || !Array.isArray(pending.questions) || !pending.questions.length) {
    dom.questionOverlay.hidden = true;
    dom.questionBody.replaceChildren();
    return;
  }

  dom.questionBody.replaceChildren();
  if (dom.questionSub) {
    dom.questionSub.textContent = pending.questions.length > 1
      ? `${pending.questions.length} questions — choose an option to continue`
      : 'Choose an option to continue';
  }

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

async function submitQuestion() {
  const threadId = state.currentThreadId;
  const pending = currentPendingQuestion();
  if (!threadId || !pending || questionSubmitting) return;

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

function cancelQuestion() {
  const threadId = state.currentThreadId;
  const pending = currentPendingQuestion();
  if (!threadId || !pending) {
    if (dom.questionOverlay) dom.questionOverlay.hidden = true;
    return;
  }
  answerQuestion(threadId, pending.id, { cancelled: true });
}

async function answerQuestion(threadId, qid, payload) {
  if (questionSubmitting) return;
  questionSubmitting = true;
  if (dom.submitQuestionBtn) dom.submitQuestionBtn.disabled = true;
  if (dom.cancelQuestionBtn) dom.cancelQuestionBtn.disabled = true;
  if (dom.closeQuestionBtn) dom.closeQuestionBtn.disabled = true;
  try {
    await api(`/api/threads/${encodeURIComponent(threadId)}/questions/${encodeURIComponent(qid)}`, {
      method: 'POST',
      body: payload,
    });
    state.pendingQuestions.delete(threadId);
    renderQuestionModal();
    toast(payload.cancelled ? 'Question dismissed.' : 'Answer sent.', 'info', 2200);
  } catch (err) {
    toast(err.message || 'Could not submit the answer.', 'error');
  } finally {
    questionSubmitting = false;
    if (dom.submitQuestionBtn) dom.submitQuestionBtn.disabled = false;
    if (dom.cancelQuestionBtn) dom.cancelQuestionBtn.disabled = false;
    if (dom.closeQuestionBtn) dom.closeQuestionBtn.disabled = false;
  }
}

function handleQuestionEvent(threadId, type, event) {
  const id = String(threadId || '');
  if (!id) return;

  if (type === 'question') {
    const pending = normalizePendingQuestion(event.question);
    if (!pending) return;
    state.pendingQuestions.set(id, pending);
    if (id === state.currentThreadId) {
      removeQuickReplies();
      renderQuestionModal();
    }
    return;
  }

  const pending = state.pendingQuestions.get(id);
  if (pending && event.toolId && pending.id && pending.id !== event.toolId) return;
  state.pendingQuestions.delete(id);
  if (id === state.currentThreadId) {
    renderQuestionModal();
    renderQuickReplies();
  }
}

const CHOICE_PHRASE_RE = /\b(choose|select|which|options?|prefer|would you like)\b/i;

function cleanChoiceLabel(text) {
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
function extractChoiceOptions(text) {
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

function lastAssistantText() {
  /* A just-finished live turn is fresher than the persisted snapshot. */
  if (state.turn && state.turn.finished && state.turn.fullText.trim()) return state.turn.fullText;
  const last = state.messages[state.messages.length - 1];
  if (!last || last.role !== 'assistant') return '';
  return last.content || '';
}

function removeQuickReplies() {
  if (!dom.messagesInner) return;
  for (const node of [...dom.messagesInner.querySelectorAll('.quick-reply-bar')]) node.remove();
}

function renderQuickReplies() {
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

function newLiveTurn(threadId, provider = '', model = '') {
  return {
    threadId,
    turnId: '',
    seq: 0,
    provider,
    model,
    startedAt: Date.now(),
    text: '',
    thought: '',
    tools: [],
    subs: [],
    toolIndex: new Map(),
    subIndex: new Map(),
  };
}

function liveTurnFor(threadId) {
  let live = state.liveTurns.get(threadId);
  if (!live) {
    live = newLiveTurn(threadId);
    state.liveTurns.set(threadId, live);
  }
  return live;
}

function isFinalToolStatus(status) {
  return Boolean(status) && !/running|start|pending|queued/i.test(String(status));
}

function upsertLiveTool(live, raw) {
  const id = String(raw.id || raw.toolId || raw.name || `tool-${live.tools.length + 1}`);
  const at = live.toolIndex.get(id);
  const previous = at === undefined ? null : live.tools[at];
  const next = {
    id,
    name: String(raw.name || raw.toolName || previous?.name || 'tool'),
    status: String(raw.status || previous?.status || 'running'),
    summary: raw.summary !== undefined && raw.summary !== null && raw.summary !== ''
      ? String(raw.summary)
      : (previous?.summary || ''),
  };
  if (at === undefined) {
    live.toolIndex.set(id, live.tools.length);
    live.tools.push(next);
  } else {
    live.tools[at] = next;
  }
  return id;
}

function upsertLiveSub(live, raw) {
  const taskId = String(raw.taskId || raw.id || raw.toolId || raw.childThreadId || '');
  const childThreadId = String(raw.childThreadId || '');
  const key = taskId || childThreadId;
  if (!key) return '';
  const at = live.subIndex.get(key);
  const previous = at === undefined ? null : live.subs[at];
  const next = {
    taskId: taskId || previous?.taskId || key,
    childThreadId: childThreadId || previous?.childThreadId || '',
    title: String(raw.title || raw.toolName || previous?.title || 'subagent'),
    status: String(raw.status || previous?.status || 'running'),
    summary: raw.summary !== undefined && raw.summary !== null && raw.summary !== ''
      ? String(raw.summary)
      : (previous?.summary || ''),
    native: Boolean(raw.native) || Boolean(previous?.native),
    tools: mergeActiveTools(previous?.tools, raw.tools, raw.subagentTool),
  };
  if (at === undefined) {
    live.subIndex.set(key, live.subs.length);
    live.subs.push(next);
  } else {
    live.subs[at] = next;
  }
  return key;
}

/* Fold one SSE event into the per-thread cache. This runs for background
   threads too, which is what makes switching back lossless. */
function applyLiveEvent(live, event) {
  switch (String(event.type || '')) {
    case 'text_delta':
      live.text += String(event.text || '');
      break;
    case 'thought_delta':
      live.thought += String(event.text || '');
      break;
    case 'tool_start':
      upsertLiveTool(live, {
        id: event.toolId,
        name: event.toolName,
        status: 'running',
        summary: event.summary || '',
      });
      break;
    case 'tool_end':
      upsertLiveTool(live, {
        id: event.toolId,
        name: event.toolName,
        status: event.status || 'done',
        summary: event.summary || event.error || event.text || '',
      });
      break;
    case 'subagent_update':
      upsertLiveSub(live, {
        taskId: event.toolId,
        childThreadId: event.childThreadId,
        title: event.toolName,
        status: event.status || 'running',
        summary: event.summary || event.text || '',
        native: event.native,
        subagentTool: event.subagentTool,
      });
      break;
    default:
      break;
  }
}

/* Offset-aware text append. Returns the part worth appending, '' when the
   delta is already applied, or null when the stream skipped ahead (gap). */
function alignTextDelta(live, text, offset) {
  const chunk = String(text || '');
  if (!chunk) return '';
  if (typeof offset !== 'number' || !Number.isFinite(offset) || offset < 0) return chunk;
  const current = String(live?.text || '').length;
  if (offset === current) return chunk;
  if (offset > current) return null;
  /* Overlap: the tail may still be new even when the head was replayed. */
  return chunk.slice(current - offset);
}

function liveHasContent(live) {
  return Boolean(live) && (Boolean(live.text) || Boolean(live.thought)
    || live.tools.length > 0 || live.subs.length > 0);
}

function liveTurnFromSnapshot(snapshot, thread, threadId) {
  const live = newLiveTurn(threadId, snapshot?.provider || thread?.provider || '', snapshot?.model || thread?.model || '');
  if (snapshot?.startedAt) live.startedAt = snapshot.startedAt;
  live.turnId = snapshot?.turnId || '';
  live.seq = Number(snapshot?.seq) || 0;
  live.text = snapshot?.text || '';
  live.thought = snapshot?.thought || '';
  for (const tool of snapshot?.tools || []) upsertLiveTool(live, tool);
  for (const sub of snapshot?.subs || []) upsertLiveSub(live, sub);
  return live;
}

/* Snapshot fetches and SSE deltas can race. turnId tells us whether both copies
   describe the same turn; inside one turn the higher seq (then the longer
   prefix) wins, so hydrating never truncates text that already streamed in. */
function mergeLiveTurn(remote, local) {
  if (!local) return remote;
  const remoteTurn = String(remote.turnId || '');
  const localTurn = String(local.turnId || '');
  if (remoteTurn && localTurn && remoteTurn !== localTurn) return remote; // stale cache
  if (!remoteTurn && localTurn) remote.turnId = localTurn;

  const remoteSeq = Number(remote.seq) || 0;
  const localSeq = Number(local.seq) || 0;
  if (localSeq > remoteSeq) remote.seq = localSeq;

  /* Text only ever grows inside a turn, so the longer prefix is the newer one. */
  if (String(local.text || '').length >= String(remote.text || '').length) remote.text = local.text;
  if (String(local.thought || '').length > String(remote.thought || '').length) remote.thought = local.thought;
  /* Only add entries the snapshot lacks: the snapshot may already hold a newer
     terminal status than the cache, and statuses must never move backwards.
     When the snapshot *does* already know the tool/sub, a local terminal status
     or a non-empty local summary still wins over a remote running/empty one. */
  for (const tool of local.tools) {
    const at = remote.toolIndex.get(tool.id);
    if (at === undefined) {
      upsertLiveTool(remote, tool);
      continue;
    }
    const remoteTool = remote.tools[at];
    if (isFinalToolStatus(tool.status) && !isFinalToolStatus(remoteTool.status)) {
      remoteTool.status = tool.status;
    }
    if (!remoteTool.summary && tool.summary) remoteTool.summary = tool.summary;
  }
  for (const sub of local.subs) {
    const key = sub.taskId || sub.childThreadId;
    if (!key) continue;
    const at = remote.subIndex.get(key);
    if (at === undefined) {
      upsertLiveSub(remote, sub);
      continue;
    }
    const remoteSub = remote.subs[at];
    if (isFinalToolStatus(sub.status) && !isFinalToolStatus(remoteSub.status)) {
      remoteSub.status = sub.status;
    }
    if (!remoteSub.summary && sub.summary) remoteSub.summary = sub.summary;
    if (sub.native) remoteSub.native = true;
    remoteSub.tools = mergeActiveTools(remoteSub.tools, sub.tools);
  }
  return remote;
}

/* Build the streaming assistant turn in the DOM from a live cache entry.
   Used both when switching to a running thread and after an SSE reconnect. */
function seedLiveTurn(live, stickThread = true) {
  if (!live) return null;
  removeEmptyNote();
  const turn = createAssistantTurn({
    provider: live.provider || state.currentThread?.provider || '',
    model: live.model || state.currentThread?.model || '',
  });
  dom.messagesInner.appendChild(turn.root);
  state.turn = turn;

  if (live.thought) appendTurnThought(turn, live.thought);
  if (live.text) appendTurnText(turn, live.text);

  for (const tool of live.tools) {
    handleToolStart(turn, { toolId: tool.id, toolName: tool.name, summary: tool.summary });
    if (isFinalToolStatus(tool.status)) {
      handleToolEnd(turn, { toolId: tool.id, toolName: tool.name, status: tool.status, summary: tool.summary });
    }
  }

  for (const sub of live.subs) {
    if (isPersistedSubagent(sub.taskId, sub.childThreadId)) continue;
    handleSubagentUpdate(turn, {
      toolId: sub.taskId,
      toolName: sub.title,
      status: sub.status,
      summary: sub.summary,
      childThreadId: sub.childThreadId,
      native: sub.native,
      tools: sub.tools,
    });
  }

  if (!turn.root.querySelector('.stream-dot')) {
    turn.meta.appendChild(el('span', 'stream-dot'));
  }
  syncTurnWaitingBanner(turn);
  if (stickThread) scrollToBottom();
  return turn;
}


function subStatusClass(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error/.test(value)) return 'error';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  if (/complete|done|success|finish|idle/.test(value)) return 'done';
  return 'running';
}

function registerChildren(children, parentId = state.currentThreadId) {
  if (!parentId) return;
  let map = state.subagentChildren.get(parentId);
  if (!map) {
    map = new Map();
    state.subagentChildren.set(parentId, map);
  }
  for (const child of children || []) {
    if (!child?.id) continue;
    map.set(String(child.title || '').trim().toLowerCase(), child.id);
    map.set(String(child.id).toLowerCase(), child.id);
  }
}

function mergedSubagentsFor(threadId, explicitChildren) {
  const byKey = new Map();
  const add = (item) => {
    if (!item) return;
    const childId = String(item.childThreadId || item.id || '');
    const taskId = String(item.taskId || '');
    const key = childId || taskId || String(item.title || '').toLowerCase();
    if (!key) return;
    const prev = byKey.get(key);
    byKey.set(key, {
      id: childId || prev?.id || '',
      taskId: taskId || prev?.taskId || '',
      title: item.title || prev?.title || childId || taskId || 'Subagent',
      status: item.status || prev?.status || 'running',
    });
  };

  const baseChildren = explicitChildren !== undefined
    ? explicitChildren
    : (threadId === state.currentThreadId ? state.currentChildren : []);
  for (const child of baseChildren || []) add(child);

  const live = threadId ? state.liveTurns.get(threadId) : null;
  if (live?.subs) {
    for (const sub of live.subs.values()) add(sub);
  }
  return [...byKey.values()];
}

function runningSubagentsFor(threadId) {
  return mergedSubagentsFor(threadId).filter((sub) => subStatusClass(sub.status) === 'running');
}

function syncTurnWaitingBanner(turn = state.turn) {
  if (!turn?.waitBanner) return;
  if (turn.finished) {
    turn.waitBanner.hidden = true;
    return;
  }
  const running = runningSubagentsFor(state.currentThreadId);
  if (!running.length) {
    turn.waitBanner.hidden = true;
    return;
  }
  turn.waitBanner.hidden = false;
  const count = running.length;
  turn.waitLabel.textContent = `Waiting on ${count} subagent${count === 1 ? '' : 's'}…`;
  turn.waitNames.textContent = running.map((sub) => sub.title).filter(Boolean).join(' · ');
}

function syncCurrentChildStatus(event) {
  if (!event || !state.currentThreadId) return;
  const childId = String(event.childThreadId || event.childThreadID || '');
  const title = String(event.toolName || event.title || '').trim();
  const status = String(event.status || 'running');
  if (!childId && !title) return;

  const existing = state.currentChildren.find((c) => (childId && c.id === childId)
    || (!childId && title && c.title === title));
  if (existing) {
    existing.status = status;
    if (title) existing.title = title;
  } else if (childId) {
    state.currentChildren.push({ id: childId, title: title || childId, status });
  }
}

function renderSubagentBar(children) {
  if (children !== undefined) state.currentChildren = (children || []).filter(Boolean);
  dom.subagentBar.replaceChildren();
  const list = mergedSubagentsFor(state.currentThreadId);
  registerChildren(list.filter((item) => item.id));

  const running = list.filter((item) => subStatusClass(item.status) === 'running');
  if (!running.length) {
    dom.subagentBar.classList.remove('is-waiting');
    dom.subagentBar.hidden = true;
    return;
  }

  const parentRunning = isThreadRunning(state.currentThreadId);
  dom.subagentBar.classList.add('is-waiting');
  dom.subagentBar.hidden = false;

  const pill = el('span', 'bar-wait-pill');
  pill.appendChild(el('span', 'status-dot is-running'));
  const label = parentRunning
    ? `Waiting on ${running.length} subagent${running.length === 1 ? '' : 's'}…`
    : `${running.length} subagent${running.length === 1 ? '' : 's'} running`;
  pill.appendChild(el('span', '', label));
  dom.subagentBar.appendChild(pill);

  for (const child of running) {
    const card = el(child.id ? 'button' : 'span', 'bar-card is-running');
    if (child.id) {
      card.type = 'button';
      card.addEventListener('click', () => selectThread(child.id));
    }
    card.appendChild(el('span', 'status-dot is-running'));
    card.appendChild(el('span', 't', child.title || child.id));
    card.title = `${child.title || child.id} (running)`;
    dom.subagentBar.appendChild(card);
  }
}

/* Fetch a parent's children once and cache title -> childThreadId lookups. */
async function resolveChildThreadId(title) {
  const parentId = state.currentThreadId;
  if (!parentId) return '';
  const key = String(title || '').trim().toLowerCase();
  let map = state.subagentChildren.get(parentId);
  if (!map) {
    map = new Map();
    state.subagentChildren.set(parentId, map);
  }
  if (key && map.has(key)) return map.get(key);

  const { children } = await fetchThreadDetail(parentId);
  registerChildren(children, parentId);
  map = state.subagentChildren.get(parentId);
  if (key && map.has(key)) return map.get(key);
  /* Delegation titles can drift from the card label; newest child is the best guess. */
  return children.length ? children[children.length - 1].id : '';
}

function openThreadRow(childId, title) {
  const button = el('button', 'subagent-open');
  button.type = 'button';
  button.appendChild(el('span', '', `Open chat${title ? ` — ${title}` : ''}`));
  button.appendChild(el('span', 'arrow', '→'));
  button.addEventListener('click', (event) => {
    event.preventDefault();
    event.stopPropagation();
    selectThread(childId);
  });
  return button;
}

async function ensureSubagentDetail(card) {
  if (!card || card.loading) return;

  /* Native ACP subagents live entirely on the parent session: there is no
     child thread to resolve, fetch, or stream. */
  if (card.native) {
    renderSubagentToolList(card);
    return;
  }

  if (!card.childId) {
    card.loading = true;
    card.detail.replaceChildren(loadingNote('Loading delegated thread…'));
    try { card.childId = await resolveChildThreadId(card.title); } catch { card.childId = ''; }
    card.loading = false;
  }
  if (!card.childId) {
    card.detail.replaceChildren(el('div', 'subagent-hint',
      'This child thread has not been created yet. Reopen the card in a moment.'));
    return;
  }

  const childId = card.childId;
  openThreadStream(childId);
  if (card.loaded && card.loadedFor === childId) {
    refreshSubagentLive(card);
    return;
  }

  card.loading = true;
  card.detail.replaceChildren(loadingNote('Loading delegated thread…'));

  try {
    const { messages, thread, activeTurn } = await fetchThreadDetail(childId);
    card.loaded = true;
    card.loadedFor = childId;
    card.loading = false;

    if (activeTurn) {
      const remote = liveTurnFromSnapshot(activeTurn, thread, childId);
      state.liveTurns.set(childId, mergeLiveTurn(remote, state.liveTurns.get(childId)));
      markThreadRunning(childId);
    }
    refreshSubagentLive(card);

    const live = state.liveTurns.get(childId);
    if (!messages.length && !liveHasContent(live)) {
      card.detail.replaceChildren(el('div', 'subagent-hint', 'The delegated thread has no messages yet.'));
      return;
    }

    const parts = [];
    if (messages.length) {
      const wrap = el('div', 'subagent-messages');
      for (const message of messages) wrap.appendChild(renderMessage(message, thread?.provider || 'opencode'));
      parts.push(wrap);
    }
    parts.push(openThreadRow(childId, thread?.title || card.title));
    card.detail.replaceChildren(...parts);
  } catch (err) {
    card.loading = false;
    card.detail.replaceChildren(el('div', 'error-note', err.message || 'Could not load the delegated thread.'));
  }
}

/* Threads can stream concurrently. Only the *current* thread's state drives
   the composer; the sidebar reflects every running thread. */
function isThreadRunning(threadId) {
  return Boolean(threadId) && state.runningThreads.has(threadId);
}

function markThreadRunning(threadId) {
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

function scheduleThreadsRefresh() {
  clearTimeout(threadsRefreshTimer);
  threadsRefreshTimer = setTimeout(() => { loadThreads(); }, 450);
}

function setRunningUI() {
  const threadId = state.currentThreadId;
  const hasThread = Boolean(threadId);
  const running = isThreadRunning(threadId);
  const cancelling = hasThread && state.cancelling.has(threadId);
  dom.cancelBtn.hidden = !running;
  dom.cancelBtn.disabled = cancelling;
  /* The composer stays usable while a turn streams: Enter queues a follow-up. */
  const hasAttachments = state.pendingAttachments.length > 0;
  dom.sendBtn.disabled = !hasThread || (!dom.prompt.value.trim() && !hasAttachments);
  dom.prompt.disabled = !hasThread;
  if (dom.attachBtn) dom.attachBtn.disabled = !hasThread;
  if (dom.composerDiffBtn) dom.composerDiffBtn.disabled = !hasThread;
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

function clearThread() {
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
  persistedSubCards = new Map();
  renderQuestionModal();

  dom.threadTitle.textContent = 'Select a thread';
  dom.threadTitle.classList.remove('is-renamable');
  dom.threadMeta.replaceChildren();
  renderChildBanner();
  dom.diffBtn.disabled = true;
  closeModelPicker();
  closeSlashPop();
  renderModelPill();
  dom.prompt.value = '';
  dom.prompt.placeholder = 'Select or create a thread to start…';
  autosize();
  queueEditId = '';
  renderQueueBar();
  setRunningUI();
  renderContextMeter();
  dom.subagentBar.hidden = true;
  dom.subagentBar.replaceChildren();
  dom.diffCwd.textContent = '';
  resetCodeViewer();
  closeDiff();
  renderEmptyState();
  setConn(state.health ? 'live' : 'idle', state.health ? 'online' : 'connecting');
  document.title = 'acp-connector';
  renderThreads();
  if (location.hash) {
    try { history.replaceState(null, '', location.pathname + location.search); } catch { /* ignore */ }
  }
}

async function selectThread(id) {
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
  closeDiff();

  dom.threadTitle.textContent = listThread?.title || 'Loading…';
  dom.threadMeta.replaceChildren();
  renderModelPill();
  dom.diffBtn.disabled = false;
  dom.prompt.disabled = false;
  dom.prompt.placeholder = 'Message…';
  dom.subagentBar.hidden = true;
  queueEditId = '';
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

async function fetchThreadDetail(id) {
  const raw = await api(`/api/threads/${encodeURIComponent(id)}`);
  return normalizeThreadDetail(raw, id);
}

async function loadThreadDetail(id) {
  const { thread, messages, children, activeTurn, usage, pendingQuestion, queue, queuePaused } = await fetchThreadDetail(id);
  if (state.currentThreadId !== id) return;
  if (!thread) throw new Error('Thread not found.');

  state.currentThread = thread;
  state.currentChildren = children || [];
  state.detailLoaded = true;
  if (pendingQuestion) state.pendingQuestions.set(id, pendingQuestion);
  else state.pendingQuestions.delete(id);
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

function createAssistantTurn(selection) {
  const root = el('article', 'msg msg-assistant is-streaming');
  const meta = el('div', 'msg-meta');
  const provider = selection?.provider || '';
  meta.appendChild(el('span', `who prov-${provider}`, providerLabel(provider)));
  if (selection?.model) {
    meta.appendChild(el('span', 'sep', '·'));
    meta.appendChild(el('span', 'model', modelLabel(provider, selection.model)));
  }
  meta.appendChild(el('span', 'stream-dot'));
  meta.appendChild(el('span', 'time', formatClock(Date.now())));
  root.appendChild(meta);

  const waitBanner = el('div', 'turn-wait-banner');
  waitBanner.hidden = true;
  const waitLabel = el('span', 'wait-label');
  const waitNames = el('span', 'wait-names');
  waitBanner.append(el('span', 'status-dot is-running'), waitLabel, waitNames);
  root.appendChild(waitBanner);

  const thought = el('details', 'thought');
  thought.hidden = true;
  const summary = el('summary');
  summary.appendChild(el('span', 'chev'));
  summary.appendChild(el('span', 'thought-label', 'Thinking…'));
  const thoughtBody = el('div', 'thought-body');
  thought.append(summary, thoughtBody);
  root.appendChild(thought);

  const flow = el('div', 'flow');
  root.appendChild(flow);

  return {
    root,
    meta,
    waitBanner,
    waitLabel,
    waitNames,
    flow,
    thought,
    thoughtBody,
    subsWrap: null,
    toolsWrap: null,
    textEl: null,
    textRaw: '',
    fullText: '',
    tools: new Map(),
    subs: new Map(),
    renderTimer: 0,
    finished: false,
    autoOpenedThought: false,
    collapsedThought: false,
  };
}

function beginTurn(selection) {
  const turn = createAssistantTurn(selection);
  removeEmptyNote();
  state.turn = turn;
  dom.messagesInner.appendChild(turn.root);
  scrollToBottom();
  return turn;
}

function removeEmptyNote() {
  for (const child of [...dom.messagesInner.children]) {
    if (child.classList.contains('muted-note')) {
      child.remove();
      return;
    }
  }
}

function ensureTurn() {
  if (state.turn && !state.turn.finished) return state.turn;
  return beginTurn(state.selection);
}

const RENDER_THROTTLE_MS = 75;

function scheduleTurnRender(turn) {
  if (turn.renderTimer) return;
  turn.renderTimer = setTimeout(() => {
    turn.renderTimer = 0;
    if (!turn.textEl) return;
    const stick = isNearBottom();
    renderMarkdownInto(turn.textEl, turn.textRaw);
    if (stick) scrollToBottom();
  }, RENDER_THROTTLE_MS);
}

function appendTurnText(turn, text) {
  if (!text) return;
  if (!turn.textEl) {
    turn.textEl = el('div', 'md');
    turn.flow.appendChild(turn.textEl);
    turn.textRaw = '';
    turn.toolsWrap = null;
  }
  if (!turn.collapsedThought && turn.thought && !turn.thought.hidden && turn.thought.open) {
    turn.thought.open = false;
    turn.collapsedThought = true;
  }
  turn.textRaw += text;
  turn.fullText += text;
  scheduleTurnRender(turn);
}

/* Finalize the current text block so later tool cards / text keep true order. */
function flushTextBoundary(turn) {
  if (!turn.textEl) return;
  if (turn.renderTimer) {
    clearTimeout(turn.renderTimer);
    turn.renderTimer = 0;
  }
  renderMarkdownInto(turn.textEl, turn.textRaw);
  if (!turn.textRaw.trim()) turn.textEl.remove();
  turn.textEl = null;
  turn.textRaw = '';
}

function appendTurnThought(turn, text) {
  if (!text) return;
  const stick = isNearBottom();
  turn.thought.hidden = false;
  turn.thoughtBody.textContent += text;
  if (!turn.autoOpenedThought) {
    turn.thought.open = true;
    turn.autoOpenedThought = true;
  }
  if (stick) scrollToBottom();
}

function toolsContainer(turn) {
  if (!turn.toolsWrap) {
    const group = el('details', 'tool-group is-running');
    const head = el('summary', 'tool-group-head');
    const label = el('span', 'tool-group-label', 'Working…');
    head.append(el('span', 'status-dot'), label, el('span', 'tool-group-chev', '▸'));
    const body = el('div', 'tool-group-body');
    group.append(head, body);
    turn.flow.appendChild(group);
    turn.toolsWrap = { group, label, body, items: [] };
  }
  return turn.toolsWrap;
}

function syncToolGroupHeader(wrap) {
  if (!wrap) return;
  const items = wrap.items;
  const total = items.length;
  const running = items.filter((t) => t.state === 'running');
  const failed = items.filter((t) => t.state === 'failed');

  wrap.group.classList.remove('is-running', 'is-done', 'is-failed');
  if (running.length) {
    wrap.group.classList.add('is-running');
    const current = running[running.length - 1];
    const desc = describeTool(current.name, current.detail);
    wrap.label.textContent = total > 1 ? `${desc}… (${total} steps)` : `${desc}…`;
  } else if (failed.length) {
    wrap.group.classList.add('is-failed');
    wrap.label.textContent = total === 1
      ? `${describeTool(items[0].name, items[0].detail)} (failed)`
      : `Used ${total} tools (${failed.length} failed)`;
  } else {
    wrap.group.classList.add('is-done');
    wrap.label.textContent = total === 1
      ? describeTool(items[0].name, items[0].detail)
      : `Used ${total} tools`;
  }
}

function createToolPill(name, detail = '') {
  const details = el('details', 'tool-pill is-running');
  const head = el('summary', 'tool-head');
  const nameEl = el('span', 'tool-name', formatToolLabel(name));
  const detailEl = el('span', 'tool-detail', shortenToolDetail(detail));
  if (detail) detailEl.title = detail;
  const status = el('span', 'tool-status', 'running');
  head.append(el('span', 'status-dot'), nameEl, detailEl, status);
  const output = el('pre', 'tool-output');
  details.append(head, output);
  return { details, nameEl, detailEl, status, output };
}

function toolStateFromStatus(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error|denied|reject/.test(value)) return 'failed';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  return 'done';
}

function handleToolStart(turn, event) {
  const id = event.toolId || `tool-${++turnSeq}`;
  let tool = turn.tools.get(id);
  if (!tool) {
    flushTextBoundary(turn);
    const stick = isNearBottom();
    const wrap = toolsContainer(turn);
    const name = event.toolName || 'tool';
    const detail = event.summary || '';
    const pill = createToolPill(name, detail);
    wrap.body.appendChild(pill.details);
    tool = { ...pill, name, detail, state: 'running', wrap };
    wrap.items.push(tool);
    turn.tools.set(id, tool);
    syncToolGroupHeader(wrap);
    if (stick) scrollToBottom();
  } else if (event.summary) {
    tool.detail = event.summary;
    tool.detailEl.textContent = shortenToolDetail(event.summary);
    tool.detailEl.title = event.summary;
    syncToolGroupHeader(tool.wrap);
  }
  return tool;
}

function lastTool(turn) {
  let found = null;
  for (const tool of turn.tools.values()) found = tool;
  return found;
}

function handleToolEnd(turn, event) {
  let tool = event.toolId ? turn.tools.get(event.toolId) : lastTool(turn);
  if (!tool) {
    const wrap = toolsContainer(turn);
    const name = event.toolName || 'tool';
    const pill = createToolPill(name, '');
    wrap.body.appendChild(pill.details);
    tool = { ...pill, name, detail: '', state: 'running', wrap };
    wrap.items.push(tool);
    turn.tools.set(event.toolId || `tool-${++turnSeq}`, tool);
  }

  const stateClass = toolStateFromStatus(event.status);
  tool.state = stateClass;
  tool.details.classList.remove('is-running', 'is-done', 'is-failed', 'is-cancelled');
  tool.details.classList.add(`is-${stateClass}`);
  tool.status.textContent = event.status || (stateClass === 'done' ? 'done' : stateClass);

  const out = event.summary || event.error || event.text || '';
  if (out) {
    tool.output.textContent = out;
    if (!tool.detail) {
      tool.detail = out;
      tool.detailEl.textContent = shortenToolDetail(out);
      tool.detailEl.title = out;
    }
  }
  syncToolGroupHeader(tool.wrap);
}

function subStatusFromEvent(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error/.test(value)) return 'error';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  if (/complete|done|success|finish/.test(value)) return 'done';
  return 'running';
}

const SUB_BADGES = { running: 'running', done: 'done', error: 'failed', cancelled: 'cancelled' };

/* Persisted subagent cards and live subagent_update cards share this builder,
   so a delegated task looks identical whether it arrived over SSE or from the
   transcript. `seed.childThreadId` wires Open → without an extra lookup. */
function createSubagentCard(seed = {}) {
  const taskId = String(seed.taskId || seed.childThreadId || seed.title || 'subagent');
  const native = Boolean(seed.native);
  const root = el('details', `subagent-card is-running${native ? ' is-native' : ''}`);
  root.dataset.task = taskId;

  const head = el('summary', 'subagent-head');
  head.appendChild(el('span', 'chev'));
  head.appendChild(el('span', 'status-dot'));
  head.appendChild(el('span', 'subagent-name', seed.title || 'subagent'));
  if (taskId) head.appendChild(el('span', 'subagent-id', taskId.length > 22 ? `${taskId.slice(0, 22)}…` : taskId));
  const inlineOpen = el('span', 'subagent-open-inline', 'Open →');
  inlineOpen.setAttribute('role', 'button');
  inlineOpen.tabIndex = 0;
  inlineOpen.title = 'Open this child chat';
  inlineOpen.hidden = native;
  head.appendChild(inlineOpen);
  const badge = el('span', 'subagent-badge', 'running');
  head.appendChild(badge);

  const body = el('div', 'subagent-body');
  const actions = el('div', 'subagent-actions');
  actions.hidden = native;
  const openBtn = el('button', 'subagent-open-btn', 'Open chat →');
  openBtn.type = 'button';
  openBtn.hidden = native;
  actions.appendChild(openBtn);
  const summary = el('div', 'subagent-summary');
  const toolsWrap = el('div', 'subagent-tools');
  const liveWrap = el('div', 'subagent-live');
  const detail = el('div', 'subagent-detail');
  body.append(actions, summary, toolsWrap, liveWrap, detail);
  root.append(head, body);

  const card = {
    taskId,
    root,
    badge,
    body,
    actions,
    summary,
    toolsWrap,
    detail,
    liveWrap,
    openBtn,
    inlineOpen,
    childId: String(seed.childThreadId || ''),
    lastText: '',
    title: String(seed.title || ''),
    native,
    tools: mergeActiveTools([], seed.tools, seed.subagentTool),
    loading: false,
    loaded: false,
    loadedFor: '',
  };

  const open = (clickEvent) => {
    clickEvent.preventDefault();
    clickEvent.stopPropagation();
    openSubagentChat(card);
  };
  openBtn.addEventListener('click', open);
  inlineOpen.addEventListener('click', open);
  inlineOpen.addEventListener('keydown', (keyEvent) => {
    if (keyEvent.key === 'Enter' || keyEvent.key === ' ') open(keyEvent);
  });
  root.addEventListener('toggle', () => {
    if (root.open) {
      ensureSubagentStream(card);
      ensureSubagentDetail(card);
    } else {
      closeSubagentStream(card.childId);
    }
  });

  applySubagentCardState(card, {
    title: seed.title,
    status: seed.status,
    summary: seed.summary,
    childThreadId: seed.childThreadId,
    native,
    tools: seed.tools,
    subagentTool: seed.subagentTool,
  });
  return card;
}

/* Native subagents have no child thread, so the delegated-chat affordances are
   meaningless for them. Toggling the class hides them without touching the DOM
   shape (see .subagent-card.is-native in style.css). */
function setCardNative(card, native) {
  if (!card) return;
  if (native) card.native = true;
  card.root.classList.toggle('is-native', Boolean(card.native));
  if (card.openBtn) card.openBtn.hidden = Boolean(card.native);
  if (card.inlineOpen) card.inlineOpen.hidden = Boolean(card.native);
  if (card.actions) card.actions.hidden = Boolean(card.native);
}

function applySubagentCardState(card, event = {}) {
  if (!card?.root) return;
  if (event.native) setCardNative(card, true);

  const childId = String(event.childThreadId || '');
  if (childId && card.childId !== childId) {
    card.childId = childId;
    card.loaded = false;
    card.loadedFor = '';
  }

  if (Array.isArray(event.tools) || event.subagentTool) {
    card.tools = mergeActiveTools(card.tools, event.tools, event.subagentTool);
  }
  renderSubagentToolList(card);

  const statusClass = subStatusFromEvent(event.status);
  card.root.classList.remove('is-running', 'is-done', 'is-error', 'is-cancelled');
  card.root.classList.add(`is-${statusClass}`);
  card.badge.textContent = SUB_BADGES[statusClass] || statusClass;
  if (event.title) {
    card.title = String(event.title);
    const nameEl = card.root.querySelector('.subagent-name');
    if (nameEl) nameEl.textContent = card.title;
  }
  card.root.title = card.native
    ? 'Click to inspect this subagent and its tool activity'
    : 'Click to inspect the delegated thread';

  const text = String(event.summary || event.text || event.error || '');
  if (text && text !== card.lastText) {
    card.summary.textContent = text;
    card.lastText = text;
  }
  if (card.root.open) {
    if (!card.native) ensureSubagentStream(card);
    refreshSubagentLive(card);
  }
  if (statusClass !== 'running') {
    /* Terminal update: refetch the transcript so the final message lands
       inline instead of relying on the (now-cleared) live cache. */
    card.loaded = false;
    card.loadedFor = '';
    if (card.root.open && !card.native) ensureSubagentDetail(card);
  }
}

/* Compact read-only activity list for a native ACP subagent. Bounded by the
   server snapshot and merged by call id, so repeated updates replace rows. */
function renderSubagentToolList(card) {
  if (!card?.toolsWrap) return;
  card.toolsWrap.replaceChildren();
  if (!card.native) return;

  const tools = Array.isArray(card.tools) ? card.tools : [];
  if (!tools.length) {
    card.toolsWrap.appendChild(el('div', 'subagent-tools-hint', 'Waiting for subagent activity…'));
    return;
  }
  const list = el('div', 'subagent-tools-list');
  for (const tool of tools) {
    const row = el('div', 'subagent-tool');
    const cls = subStatusFromEvent(tool.status);
    row.appendChild(el('span', `status-dot is-${cls}`));
    row.appendChild(el('span', 'subagent-tool-name', tool.name || 'tool'));
    if (tool.summary) row.appendChild(el('span', 'subagent-tool-summary', tool.summary));
    list.appendChild(row);
  }
  card.toolsWrap.appendChild(list);
}

/* Persisted card payloads: role "system" messages whose content is JSON. */
function parseSubagentPayload(content) {
  const text = String(content || '').trim();
  if (!text.startsWith('{')) return null;
  let parsed;
  try { parsed = JSON.parse(text); } catch { return null; }
  if (!parsed || typeof parsed !== 'object' || parsed.kind !== 'subagent') return null;
  const taskId = String(pick(parsed, 'taskId', 'task_id') || '');
  const childThreadId = String(pick(parsed, 'childThreadId', 'child_thread_id') || '');
  if (!taskId && !childThreadId) return null;
  return {
    taskId: taskId || childThreadId,
    childThreadId,
    title: String(pick(parsed, 'title', 'toolName') || 'subagent'),
    status: String(pick(parsed, 'status', 'state') || 'done'),
    summary: String(pick(parsed, 'summary', 'text') || ''),
  };
}

function registerPersistedSubagent(seed, card) {
  for (const key of [seed.taskId, seed.childThreadId]) {
    if (key) persistedSubCards.set(String(key), card);
  }
}

function isPersistedSubagent(taskId, childThreadId) {
  if (!persistedSubCards.size) return false;
  if (taskId && persistedSubCards.has(String(taskId))) return true;
  if (childThreadId && persistedSubCards.has(String(childThreadId))) return true;
  return false;
}

/* A live subagent_update for a task the transcript already rendered updates
   that persisted card instead of creating a duplicate one. */
function syncPersistedSubagent(event) {
  if (!persistedSubCards.size) return false;
  const childId = String(event.childThreadId || '');
  let touched = false;
  const seenCards = new Set();
  for (const key of [String(event.toolId || ''), childId]) {
    if (!key) continue;
    const card = persistedSubCards.get(key);
    if (!card || seenCards.has(card)) continue;
    seenCards.add(card);
    applySubagentCardState(card, {
      title: event.toolName,
      status: event.status || 'running',
      summary: event.summary || event.text || event.error || '',
      childThreadId: childId,
      native: event.native,
      tools: event.tools,
      subagentTool: event.subagentTool,
    });
    touched = true;
  }
  return touched;
}

function handleSubagentUpdate(turn, event) {
  const id = String(event.toolId || event.childThreadId || event.threadId || event.toolName || 'subagent');
  const childId = String(event.childThreadId || event.childThreadID || '');
  const native = Boolean(event.native);
  const stick = isNearBottom();
  if (!native) syncCurrentChildStatus(event);

  /* Dedupe against persisted cards: the transcript already owns this task. */
  if (syncPersistedSubagent(event)) {
    syncTurnWaitingBanner(turn);
    renderSubagentBar();
    renderThreads();
    if (stick) scrollToBottom();
    return;
  }

  let card = turn.subs.get(id);
  if (!card) {
    flushTextBoundary(turn);
    if (!turn.subsWrap) {
      turn.subsWrap = el('div', 'subs-list');
      turn.flow.appendChild(turn.subsWrap);
    }
    card = createSubagentCard({
      taskId: id,
      childThreadId: childId,
      title: event.toolName,
      native,
      tools: event.tools,
      subagentTool: event.subagentTool,
    });
    turn.subsWrap.appendChild(card.root);
    turn.subs.set(id, card);
  }

  applySubagentCardState(card, {
    title: event.toolName,
    status: event.status || 'running',
    summary: event.summary || event.text || event.error || '',
    childThreadId: childId,
    native,
    tools: event.tools,
    subagentTool: event.subagentTool,
  });
  syncTurnWaitingBanner(turn);
  renderSubagentBar();
  renderThreads();
  if (stick) scrollToBottom();
}

/* Open a delegated thread in the main chat pane, subscribing to its live
   stream so thoughts/tools/output continue to render in real time. */
function openSubagentChat(card) {
  if (!card || card.native) return;
  const run = async () => {
    let childId = card.childId;
    if (!childId) childId = await resolveChildThreadId(card.title);
    if (!childId) {
      toast('This delegated thread has not been created yet.', 'error');
      return;
    }
    card.childId = childId;
    await selectThread(childId);
  };
  run().catch(() => { /* navigation is best-effort */ });
}

/* Expanding a card subscribes to the child's hub (deduped by state.streams)
   so its live thoughts and tools show inline too. */
function ensureSubagentStream(card) {
  if (!card?.childId) return;
  openThreadStream(card.childId);
  state.subagentStreams.add(card.childId);
  refreshSubagentLive(card);
}

/* Close one expanded subagent's stream. A still-running child is a background
   thread whose stream the sidebar still needs, so only idle ones tear down. */
function closeSubagentStream(childId) {
  if (!childId) return;
  state.subagentStreams.delete(childId);
  if (childId === state.currentThreadId || isThreadRunning(childId)) return;
  closeThreadStream(childId);
}

function closeSubagentStreams() {
  for (const childId of [...state.subagentStreams]) closeSubagentStream(childId);
}

function refreshSubagentLive(card) {
  if (!card?.liveWrap) return;
  const live = card.childId ? state.liveTurns.get(card.childId) : null;
  renderLiveInline(card.liveWrap, live);
}

/* Re-render open subagent cards when their child thread streams. */
function refreshOpenSubagentLive(threadId) {
  const seen = new Set();
  const turn = state.turn;
  if (turn?.subs?.size) {
    for (const card of turn.subs.values()) {
      if (card.childId === threadId && card.root.open) {
        seen.add(card);
        refreshSubagentLive(card);
      }
    }
  }
  for (const card of persistedSubCards.values()) {
    if (seen.has(card)) continue;
    if (card.childId === threadId && card.root.open) refreshSubagentLive(card);
  }
}

function renderLiveInline(container, live) {
  container.replaceChildren();
  if (!live || !liveHasContent(live)) return;
  const wrap = el('div', 'subagent-live-body');

  if (live.thought) {
    const thought = el('details', 'thought');
    thought.open = false;
    const summary = el('summary');
    summary.append(el('span', 'chev'), el('span', 'thought-label', 'Live thought'));
    const body = el('div', 'thought-body', live.thought);
    thought.append(summary, body);
    wrap.appendChild(thought);
  }

  if (live.tools.length) {
    const tools = el('div', 'tools-list');
    for (const tool of live.tools) {
      const pill = createToolPill(tool.name);
      const cls = isFinalToolStatus(tool.status) ? toolStateFromStatus(tool.status) : 'running';
      pill.details.classList.remove('is-running');
      pill.details.classList.add(`is-${cls}`);
      pill.status.textContent = tool.status || cls;
      if (tool.summary) pill.output.textContent = tool.summary;
      tools.appendChild(pill.details);
    }
    wrap.appendChild(tools);
  }

  if (live.text) {
    const md = el('div', 'md');
    renderMarkdownInto(md, live.text);
    wrap.appendChild(md);
  }

  container.appendChild(wrap);
}

function finishTurn(turn) {
  if (!turn || turn.finished) return;
  turn.finished = true;

  if (turn.renderTimer) {
    clearTimeout(turn.renderTimer);
    turn.renderTimer = 0;
  }
  if (turn.textEl) {
    renderMarkdownInto(turn.textEl, turn.textRaw);
    if (!turn.textRaw.trim()) {
      turn.textEl.remove();
      turn.textEl = null;
    }
  }

  if (turn.thought) {
    if (!turn.thoughtBody.textContent.trim()) {
      turn.thought.remove();
    } else {
      const label = turn.thought.querySelector('.thought-label');
      if (label) label.textContent = 'Thought';
      turn.thought.open = false;
    }
  }

  const live = turn.root.querySelector('.stream-dot');
  if (live) live.remove();
  if (turn.waitBanner) turn.waitBanner.hidden = true;
  turn.root.classList.remove('is-streaming');

  if (turn.fullText.trim() && !turn.meta.querySelector('.msg-copy-btn')) {
    const copyBtn = el('button', 'msg-copy-btn', 'Copy');
    copyBtn.type = 'button';
    copyBtn.title = 'Copy message';
    const textToCopy = turn.fullText;
    copyBtn.addEventListener('click', () => copyText(textToCopy, copyBtn));
    turn.meta.appendChild(copyBtn);
  }

  const hasContent = turn.flow.children.length > 0;
  if (!hasContent) {
    turn.flow.appendChild(el('div', 'muted-note', '(no output)'));
  }
  if (isNearBottom()) scrollToBottom();
}

function endRunning(threadId, status = 'idle') {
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

/* A done/error for a *previous* turn (a late or replayed event that lands after
   a follow-up turn started) must not finish the active turn or stop the thread.
   Only ignore when both sides carry an id; a missing id on either side means we
   cannot disambiguate and must let the turn finish normally. */
function isStaleTurnEvent(threadId, event) {
  const eventTurn = String(event?.turnId || '');
  if (!eventTurn) return false;
  const live = state.liveTurns.get(threadId);
  const current = live ? String(live.turnId || '') : '';
  if (!current) return false;
  return current !== eventTurn;
}

function handleStreamEvent(event) {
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

/* One EventSource per streaming thread. Background streams keep the sidebar
   status (and the persisted transcript) honest while you look elsewhere. */
function closeThreadStream(threadId) {
  const rec = state.streams.get(threadId);
  state.subagentStreams.delete(threadId);
  if (!rec) return;
  state.streams.delete(threadId);
  rec.closed = true;
  clearTimeout(rec.retry);
  rec.retry = 0;
  const es = rec.es;
  rec.es = null;
  if (es) {
    es.onmessage = null;
    es.onopen = null;
    es.onerror = null;
    try { es.close(); } catch { /* ignore */ }
  }
  if (state.activeStreamId === threadId) {
    state.activeStreamId = null;
    state.esOpen = false;
  }
}

function closeEvents() {
  if (state.activeStreamId) closeThreadStream(state.activeStreamId);
}

function closeAllStreams() {
  for (const id of [...state.streams.keys()]) closeThreadStream(id);
}

/* Resume cursor: the server replays events after `after`, so a reconnect or a
   thread switch never loses a delta (and never re-applies one either). */
function threadStreamUrl(threadId) {
  const params = new URLSearchParams();
  if (state.token) params.set('token', state.token);
  const last = state.lastSeq.get(threadId) || 0;
  if (last > 0) params.set('after', String(last));
  const query = params.toString();
  return `/api/threads/${encodeURIComponent(threadId)}/events${query ? `?${query}` : ''}`;
}

function openThreadStream(threadId) {
  const existing = state.streams.get(threadId);
  if (existing) return existing;
  if (!('EventSource' in window)) {
    setConn('offline', 'no SSE');
    return null;
  }

  const rec = {
    id: threadId,
    es: null,
    open: false,
    reconnected: false,
    synced: false,
    closed: false,
    dropped: 0,
    retry: 0,
    attempt: 0,
  };
  state.streams.set(threadId, rec);
  attachThreadStream(rec);
  return rec;
}

/* Reconnect by hand instead of letting EventSource retry its original URL, so
   every attempt carries a fresh ?after=<lastSeq> cursor. */
function attachThreadStream(rec) {
  if (!rec || rec.closed || !state.streams.has(rec.id)) return;
  const threadId = rec.id;

  let source;
  try {
    source = new EventSource(threadStreamUrl(threadId));
  } catch {
    rec.open = false;
    scheduleThreadReconnect(rec);
    return;
  }
  rec.es = source;

  const onEvent = (message) => {
    if (!message || !message.data) return;
    let parsed;
    try { parsed = JSON.parse(message.data); } catch { return; }
    if (!parsed || typeof parsed !== 'object') return;
    if (!parsed.type && message.type) parsed.type = message.type;
    routeStreamEvent(threadId, parsed);
  };

  source.onopen = () => {
    rec.open = true;
    rec.attempt = 0;
    rec.dropped = 0;
    const reconnected = rec.reconnected;
    rec.reconnected = false;
    if (threadId !== state.currentThreadId) {
      /* Replay already refilled the gap; a snapshot is cheap insurance. */
      if (reconnected && isThreadRunning(threadId)) refreshLiveFromDetail(threadId);
      return;
    }
    state.esOpen = true;
    setConn('live', 'stream live');
    if (reconnected) {
      if (isThreadRunning(threadId)) reconcileLiveTurn(threadId);
      else loadThreadDetail(threadId).catch(() => { /* non-fatal */ });
    } else if (!rec.synced && isThreadRunning(threadId)) {
      /* First subscription to a running thread: close the snapshot/GET gap. */
      rec.synced = true;
      reconcileLiveTurn(threadId);
    } else {
      rec.synced = true;
    }
  };

  source.onerror = () => {
    rec.open = false;
    if (threadId === state.currentThreadId) {
      state.esOpen = false;
      setConn('reconnecting', 'reconnecting');
    }
    if (rec.es === source) rec.es = null;
    source.onmessage = null;
    source.onopen = null;
    source.onerror = null;
    try { source.close(); } catch { /* ignore */ }
    scheduleThreadReconnect(rec);
  };

  source.onmessage = onEvent;
}

function scheduleThreadReconnect(rec) {
  if (!rec || rec.closed || rec.retry || !state.streams.has(rec.id)) return;
  rec.reconnected = true;
  const delay = Math.min(STREAM_RETRY_MS * Math.max(1, rec.attempt), STREAM_RETRY_MAX_MS);
  rec.attempt = Math.min(rec.attempt + 1, 10);
  rec.retry = setTimeout(() => {
    rec.retry = 0;
    attachThreadStream(rec);
  }, delay);
}

function connectEvents(threadId) {
  state.activeStreamId = threadId;
  const rec = openThreadStream(threadId);
  if (!rec) return;
  state.esOpen = rec.open;
  if (rec.open) setConn('live', 'stream live');
}

/* Snapshot resync: the authoritative fix for gaps, stale seqs, and
   snapshot_required. Throttled so a bad cursor can never loop. */
function resyncThread(threadId) {
  if (!threadId) return;
  const now = Date.now();
  if (now - (state.resyncAt.get(threadId) || 0) < RESYNC_MIN_MS) return;
  state.resyncAt.set(threadId, now);
  if (threadId === state.currentThreadId) reconcileLiveTurn(threadId);
  else refreshLiveFromDetail(threadId);
}

function routeStreamEvent(streamId, event) {
  const type = String(event.type || '');
  if (!STREAM_TYPES.includes(type)) return;
  const threadId = String(event.threadId || streamId || '');
  if (!threadId) return;

  /* Idempotent resume: a replayed event must never be applied twice. */
  const seq = Number(event.seq) || 0;
  if (seq > 0) {
    const known = state.lastSeq.get(threadId) || 0;
    if (seq <= known) {
      const rec = state.streams.get(streamId);
      if (rec) {
        rec.dropped = (rec.dropped || 0) + 1;
        /* A long run of stale seqs usually means the daemon restarted and its
           counter reset; drop the cursor and resync instead of stalling. */
        if (rec.dropped > 8) {
          rec.dropped = 0;
          state.lastSeq.delete(threadId);
          resyncThread(threadId);
        }
      }
      return;
    }
    state.lastSeq.set(threadId, seq);
    const rec = state.streams.get(streamId);
    if (rec) rec.dropped = 0;
  }

  if (type === 'snapshot_required') {
    resyncThread(threadId);
    return;
  }

  /* Queue state is thread metadata: update the bar and never seed a turn. */
  if (type === 'queue_updated') {
    setQueueState(threadId, event.queue);
    return;
  }

  /* Usage is thread telemetry, not turn content: merge it (providers emit
     partial readings) and never let it seed a fake live turn. */
  if (type === 'usage_update') {
    const raw = event.usage && typeof event.usage === 'object' ? event.usage : event;
    const usage = normalizeUsage(raw);
    if (usage) {
      state.threadUsage.set(threadId, mergeUsage(state.threadUsage.get(threadId), usage));
      if (threadId === state.currentThreadId) renderContextMeter();
      if (raw.final) scheduleUsageRefresh();
    }
    return;
  }

  /* Keep the per-thread cache hot for every event, including threads that are
     not on screen. Terminal events clear it (the transcript is persisted). */
  if (type !== 'thread_updated' && type !== 'done' && type !== 'error'
    && type !== 'question' && type !== 'question_resolved'
    && type !== 'queue_updated' && type !== 'user_message') {
    let live = liveTurnFor(threadId);
    const eventTurn = String(event.turnId || '');
    if (eventTurn && live.turnId && live.turnId !== eventTurn) {
      /* A new turn began while this stream was away: cached text, tools and
         subagent cards belong to the previous turn and must not bleed in. */
      live = newLiveTurn(threadId, live.provider, live.model);
      state.liveTurns.set(threadId, live);
      if (threadId === state.currentThreadId && state.turn && !state.turn.finished) {
        finishTurn(state.turn);
        state.turn = null;
      }
    }
    if (eventTurn) live.turnId = eventTurn;
    if (seq > 0) live.seq = seq;
    if (!live.provider || !live.model) {
      const listed = state.threads.find((thread) => thread.id === threadId);
      const source = listed || (state.currentThread?.id === threadId ? state.currentThread : null);
      if (source) {
        live.provider = live.provider || source.provider || '';
        live.model = live.model || source.model || '';
      }
    }

    let payload = event;
    /* Offsets make text assembly exact: overlaps are trimmed, gaps resync. */
    if (type === 'text_delta' && typeof event.offset === 'number') {
      const tail = alignTextDelta(live, event.text, event.offset);
      if (tail === null) {
        const failures = (state.offsetGaps.get(threadId) || 0) + 1;
        state.offsetGaps.set(threadId, failures);
        if (failures <= OFFSET_GAP_RESYNCS) {
          resyncThread(threadId);
          return;
        }
        /* Snapshot and stream disagree about the cursor: trust the stream text
           rather than dropping deltas forever. */
        state.offsetGaps.delete(threadId);
      } else {
        state.offsetGaps.delete(threadId);
        if (!tail) return; // already applied
        payload = { ...event, text: tail };
      }
    }

    applyLiveEvent(live, payload);
    refreshOpenSubagentLive(threadId);
    event = payload;
  }

  if (state.currentThreadId === threadId) {
    handleStreamEvent(event);
    return;
  }
  handleBackgroundStreamEvent(threadId, event);
}

/* Rebuild the on-screen streaming turn from the authoritative REST snapshot.
   Called after an EventSource reconnect, where deltas may have been lost. */
function reconcileLiveTurn(threadId) {
  fetchThreadDetail(threadId).then(({ thread, activeTurn }) => {
    if (state.currentThreadId !== threadId) return;
    if (state.loadingId === threadId) return; // hydration merges the snapshot itself
    if (!activeTurn) {
      state.liveTurns.delete(threadId);
      if (!thread || thread.status !== 'running') {
        endRunning(threadId, thread?.status === 'error' ? 'error' : 'idle');
      }
      return;
    }
    const live = mergeLiveTurn(
      liveTurnFromSnapshot(activeTurn, thread, threadId),
      state.liveTurns.get(threadId),
    );
    state.liveTurns.set(threadId, live);
    if (!isThreadRunning(threadId)) markThreadRunning(threadId);

    const stick = isNearBottom();
    const existing = state.turn && !state.turn.finished ? state.turn : null;
    if (existing) {
      existing.root.remove();
      state.turn = null;
    }
    seedLiveTurn(live, stick);
  }).catch(() => { /* keep whatever already streamed */ });
}

/* Refill a background thread's cache after its stream reconnects. */
function refreshLiveFromDetail(threadId) {
  fetchThreadDetail(threadId).then(({ thread, activeTurn }) => {
    if (state.currentThreadId === threadId) return;
    if (activeTurn) {
      const remote = liveTurnFromSnapshot(activeTurn, thread, threadId);
      state.liveTurns.set(threadId, mergeLiveTurn(remote, state.liveTurns.get(threadId)));
      markThreadRunning(threadId);
      return;
    }
    state.liveTurns.delete(threadId);
    if (isThreadRunning(threadId)) endRunning(threadId, thread?.status === 'error' ? 'error' : 'idle');
  }).catch(() => { /* non-fatal */ });
}

function handleBackgroundStreamEvent(threadId, event) {
  const type = String(event.type || '');

  if (type === 'question' || type === 'question_resolved') {
    handleQuestionEvent(threadId, type, event);
    return;
  }

  if (type === 'thread_updated') {
    const title = String(event.summary || event.title || '').trim();
    if (!title) return;
    const listed = state.threads.find((thread) => thread.id === threadId);
    if (listed && listed.title !== title) {
      listed.title = title;
      renderThreads();
      if (state.currentThread?.parentId === threadId) renderChildBanner();
    }
    return;
  }

  if (type === 'done' || type === 'error') {
    if (isStaleTurnEvent(threadId, event)) return;
    endRunning(threadId, type === 'error' ? 'error' : 'idle');
    return;
  }

  if (type === 'user_message') {
    markThreadRunning(threadId);
    return;
  }

  markThreadRunning(threadId);
  if (type === 'subagent_update') renderThreads();
}

/* ------------------------------------------------------------ conversation */

function autosize() {
  const input = dom.prompt;
  if (!input) return;
  input.style.height = 'auto';
  const next = Math.min(input.scrollHeight || 48, 220);
  input.style.height = `${next}px`;
}

function appendUserMessage(content, optimistic = false, attachments = []) {
  const article = el('article', 'msg msg-user');
  if (content) renderMarkdownInto(article, content);
  renderUserAttachments(article, attachments);
  dom.messagesInner.appendChild(article);
  if (optimistic && state.currentThreadId) {
    state.pendingUserEchoes.push({ threadId: state.currentThreadId, text: content, node: article });
  }
  scrollToBottom();
  return article;
}

/* ------------------------------------------------------- image attachments */

function openLightbox(url, name = '') {
  if (!url || !dom.lightbox || !dom.lightboxImg) return;
  dom.lightboxImg.src = url;
  dom.lightboxImg.alt = name || 'Attached image';
  dom.lightbox.hidden = false;
}

function closeLightbox() {
  if (!dom.lightbox) return;
  dom.lightbox.hidden = true;
  if (dom.lightboxImg) dom.lightboxImg.removeAttribute('src');
}

function revokeAttachmentUrls(attachments) {
  for (const att of attachments || []) {
    if (att && att.url && att.url.startsWith('blob:')) {
      try { URL.revokeObjectURL(att.url); } catch { /* ignore */ }
    }
  }
}

function clearPendingAttachments({ revoke = true } = {}) {
  const list = state.pendingAttachments;
  state.pendingAttachments = [];
  if (revoke) revokeAttachmentUrls(list);
  renderAttachmentTray();
}

function fileToAttachment(file) {
  localAttachmentSeq += 1;
  return {
    id: `att-local-${localAttachmentSeq}`,
    name: String(file.name || 'image'),
    mimeType: String(file.type || ''),
    file,
    url: URL.createObjectURL(file),
  };
}

function addFilesToComposer(files) {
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

function removePendingAttachment(id) {
  const kept = [];
  for (const att of state.pendingAttachments) {
    if (att.id === id) revokeAttachmentUrls([att]);
    else kept.push(att);
  }
  state.pendingAttachments = kept;
  renderAttachmentTray();
  setRunningUI();
}

function renderAttachmentTray() {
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

function fileToDataURL(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.onerror = () => reject(reader.error || new Error('Could not read image.'));
    reader.readAsDataURL(file);
  });
}

async function attachmentUploads(attachments) {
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
function adoptServerAttachments(threadId, messageId, attachments) {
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

function clearPendingUserEchoes(threadId) {
  state.pendingUserEchoes = state.pendingUserEchoes.filter((entry) => entry.threadId !== threadId);
}

/* Drop the optimistic bubble a queued POST will not persist yet. Matches the
   most recent pending echo so two identical prompts stay in order. */
function dropPendingUserEcho(threadId, content) {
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

function setQueueState(threadId, raw) {
  if (!threadId) return;
  const next = normalizeQueueState(raw);
  if (next.items.length || next.paused) state.queues.set(threadId, next);
  else state.queues.delete(threadId);
  if (threadId === state.currentThreadId) {
    renderQueueBar();
    setRunningUI();
  }
}

function updateQueueFromResponse(threadId, raw) {
  if (!raw || typeof raw !== 'object') return;
  const items = normalizeQueuedItems(raw.queue ?? raw.items);
  const paused = Boolean(raw.queuePaused ?? raw.paused);
  setQueueState(threadId, { items, paused });
}

function applyUserMessageEvent(threadId, event) {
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

function queueButton(label, kind, handler) {
  const button = el('button', `queue-btn queue-btn-${kind}`, label);
  button.type = 'button';
  button.addEventListener('click', (event) => {
    event.preventDefault();
    event.stopPropagation();
    handler();
  });
  return button;
}

function queueRow(threadId, item) {
  const row = el('div', 'queue-item');
  if (queueEditId === item.id) {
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
        queueEditId = '';
        renderQueueBar();
        dom.prompt?.focus();
      }
    });
    const actions = el('div', 'queue-actions');
    actions.append(
      queueButton('Save', 'save', save),
      queueButton('Cancel', 'cancel', () => { queueEditId = ''; renderQueueBar(); }),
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
    queueButton('Edit', 'edit', () => { queueEditId = item.id; renderQueueBar(); }),
    queueButton('Remove', 'remove', () => queueRequest(threadId, 'remove', item.id)),
  );
  row.append(text, actions);
  return row;
}

function renderQueueBar() {
  const bar = dom.queueBar;
  if (!bar) return;
  const threadId = state.currentThreadId;
  const queue = threadId ? state.queues.get(threadId) : null;
  if (!threadId || !queue || (!queue.items.length && !queue.paused)) {
    bar.hidden = true;
    bar.replaceChildren();
    queueEditId = '';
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

async function queueRequest(threadId, action, qid) {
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

async function refreshQueue(threadId) {
  try {
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/queue`);
    setQueueState(threadId, raw);
  } catch { /* the stream will reconcile */ }
}

async function saveQueueEdit(threadId, item, value) {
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
    queueEditId = '';
    setQueueState(threadId, raw);
  } catch (err) {
    toast(err.message || 'Could not edit queued prompt.', 'error');
  }
}

async function sendMessage() {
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
  state.drafts.delete(threadId);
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
      state.drafts.set(threadId, content);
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

async function cancelTurn() {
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

function showFormError(message) {
  dom.ntError.textContent = message;
  dom.ntError.hidden = !message;
}

function toggleBranchField() {
  const enabled = dom.ntWorktree.checked;
  dom.ntBranchField.hidden = !enabled;
  dom.ntBranch.disabled = !enabled;
  if (!enabled) dom.ntBranch.value = '';
}

function syncProjectSelection() {
  if (!dom.ntProjects) return;
  const current = (dom.ntCwd.value || '').trim().replace(/\/+$/, '');
  for (const card of dom.ntProjects.children) {
    card.classList.toggle('is-selected', card.dataset.path === current);
  }
}

function renderProjectPicker() {
  if (!dom.ntProjects) return;
  dom.ntProjects.replaceChildren();
  const projects = state.projects.slice(0, 8);
  if (dom.ntProjectsField) dom.ntProjectsField.hidden = projects.length === 0;

  const current = (dom.ntCwd.value || '').trim().replace(/\/+$/, '');
  for (const project of projects) {
    const card = projectCard(project, (path) => {
      dom.ntCwd.value = path;
      syncProjectSelection();
      dom.ntCwd.focus();
    });
    card.dataset.path = project.path;
    if (project.path === current) card.classList.add('is-selected');
    dom.ntProjects.appendChild(card);
  }
}

async function pickFolder() {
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

function openNewThread(prefill) {
  showFormError('');
  const startDir = typeof prefill === 'string' ? prefill : '';
  dom.ntCwd.value = startDir || readStored(LAST_CWD_KEY) || '';
  dom.ntWorktree.checked = false;
  dom.ntBranch.value = '';
  toggleBranchField();

  const preferred = state.selection.provider || firstSelection().provider;
  fillProviderSelect(dom.ntProvider, preferred);
  fillModalModels();
  renderProjectPicker();

  if (!dom.newThreadDialog.open) dom.newThreadDialog.showModal();
  setTimeout(() => {
    try { dom.ntCwd.focus(); dom.ntCwd.select(); } catch { /* ignore */ }
  }, 40);
}

function closeNewThread() {
  if (dom.newThreadDialog.open) dom.newThreadDialog.close();
}

async function quickCreate(cwd) {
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

async function createThread(event) {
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

function diffStrings(raw) {
  if (typeof raw === 'string') return { status: '', diff: raw };
  if (Array.isArray(raw)) return { status: '', diff: raw.map(contentText).join('\n') };
  if (!raw || typeof raw !== 'object') return { status: '', diff: '' };

  const stringish = (value) => {
    if (value === undefined || value === null) return '';
    if (typeof value === 'string') return value;
    if (Array.isArray(value)) return value.map(contentText).join('\n');
    return contentText(value);
  };

  return {
    status: stringish(pick(raw, 'status', 'statusText', 'status_short', 'porcelain', 'shortStatus')),
    diff: stringish(pick(raw, 'diff', 'patch', 'output', 'text', 'unified')),
  };
}

function diffLineKind(line) {
  if (line.startsWith('diff --git') || line.startsWith('index ') || line.startsWith('new file')
    || line.startsWith('deleted file') || line.startsWith('similarity ') || line.startsWith('rename ')
    || line.startsWith('old mode') || line.startsWith('new mode') || line.startsWith('\\')) {
    return 'meta';
  }
  if (line.startsWith('+++') || line.startsWith('---')) return 'meta';
  if (line.startsWith('@@')) return 'hunk';
  if (line.startsWith('+')) return 'add';
  if (line.startsWith('-')) return 'del';
  return 'ctx';
}

function renderDiff(raw) {
  const { status, diff } = diffStrings(raw);
  const fragment = document.createDocumentFragment();
  const trimmed = diff.replace(/\r\n?/g, '\n').replace(/\n+$/, '');
  const diffLines = trimmed ? trimmed.split('\n') : [];
  const statusText = status.trim();

  if (!statusText && !trimmed) {
    const empty = el('div', 'diff-empty');
    empty.appendChild(el('span', 'big', 'clean'));
    empty.appendChild(document.createTextNode('No changes in this working directory.'));
    fragment.appendChild(empty);
    dom.diffBody.replaceChildren(fragment);
    return;
  }

  if (trimmed) {
    let added = 0;
    let removed = 0;
    for (const line of diffLines) {
      if (line.startsWith('+') && !line.startsWith('+++')) added++;
      else if (line.startsWith('-') && !line.startsWith('---')) removed++;
    }
    const stats = el('div', 'diff-stats');
    stats.appendChild(el('span', '', `${diffLines.length} lines`));
    stats.appendChild(el('span', 'add', `+${added}`));
    stats.appendChild(el('span', 'del', `-${removed}`));
    fragment.appendChild(stats);
  }

  if (statusText) {
    fragment.appendChild(el('div', 'diff-section-label', 'git status --short'));
    fragment.appendChild(el('pre', 'diff-status', statusText));
  }

  if (trimmed) {
    fragment.appendChild(el('div', 'diff-section-label', 'git diff'));
    const lines = el('div', 'diff-lines');
    const limit = 5000;
    for (let i = 0; i < diffLines.length; i++) {
      if (i >= limit) {
        lines.appendChild(el('span', 'diff-line is-meta', `… diff truncated at ${limit} lines`));
        break;
      }
      const line = diffLines[i];
      const kind = diffLineKind(line);
      const row = el('span', `diff-line is-${kind}`);
      row.textContent = line || ' ';
      lines.appendChild(row);
    }
    fragment.appendChild(lines);
  }

  dom.diffBody.replaceChildren(fragment);
  dom.diffBody.scrollTop = 0;
}

async function loadDiff() {
  const threadId = state.currentThreadId;
  if (!threadId) return;

  dom.diffCwd.textContent = state.currentThread?.cwd || '';
  dom.diffBody.replaceChildren(loadingNote('Reading git diff…'));

  try {
    const raw = await api(`/api/threads/${encodeURIComponent(threadId)}/diff`);
    if (state.currentThreadId !== threadId) return;
    renderDiff(raw);
  } catch (err) {
    if (state.currentThreadId !== threadId) return;
    const box = el('div', 'diff-empty');
    box.appendChild(el('span', 'big', '!'));
    box.appendChild(document.createTextNode(err.message || 'Could not read the git diff.'));
    dom.diffBody.replaceChildren(box);
  }
}

function openDiff() {
  if (!state.currentThreadId) return;
  closeCodeViewer(true);
  closeUsageDrawer(true);
  clearTimeout(drawerTimer);
  dom.diffDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.diffDrawer.setAttribute('aria-hidden', 'false');
  requestAnimationFrame(() => {
    dom.drawerBackdrop.classList.add('is-open');
    dom.diffDrawer.classList.add('is-open');
  });
  loadDiff();
}

function closeDiff(keepBackdrop = false) {
  if (!dom.diffDrawer || dom.diffDrawer.hidden) return;
  dom.diffDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.diffDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(drawerTimer);
  drawerTimer = setTimeout(() => {
    dom.diffDrawer.hidden = true;
    dom.diffBody.replaceChildren(); /* release large diff DOM once hidden */
    if (!keepBackdrop && dom.codeDrawer?.hidden && dom.usageDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* ----------------------------------------------------------- code viewer */

const MAX_CODE_TABS = 12;
const codeViewer = {
  tabs: [], /* [{ path, name, lang, line, endLine, content, truncated, binary, isDir, entries, size }] */
  activePath: '',
  timer: null,
  loadSeq: 0, /* monotonic token so stale openCodeTarget results are ignored */
};

function showCodeDrawer() {
  closeDiff(true);
  closeUsageDrawer(true);
  clearTimeout(codeViewer.timer);
  dom.codeDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.codeDrawer.setAttribute('aria-hidden', 'false');
  requestAnimationFrame(() => {
    dom.drawerBackdrop.classList.add('is-open');
    dom.codeDrawer.classList.add('is-open');
  });
}

function closeCodeViewer(keepBackdrop = false) {
  if (!dom.codeDrawer || dom.codeDrawer.hidden) return;
  dom.codeDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.codeDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(codeViewer.timer);
  codeViewer.timer = setTimeout(() => {
    dom.codeDrawer.hidden = true;
    dom.codeBody.replaceChildren(); /* release large highlighted DOM once hidden */
    if (!keepBackdrop && dom.diffDrawer?.hidden && dom.usageDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* Drop viewer tabs and release their DOM when the active thread/project changes. */
function resetCodeViewer() {
  codeViewer.tabs = [];
  codeViewer.activePath = '';
  codeViewer.loadSeq += 1; /* a response for the old context must not land here */
  closeCodeViewer();
}

function activeCodeTab() {
  return codeViewer.tabs.find((t) => t.path === codeViewer.activePath) || null;
}

function renderCodeTabs() {
  const frag = document.createDocumentFragment();
  for (const tab of codeViewer.tabs) {
    const btn = el('div', 'code-tab');
    btn.setAttribute('role', 'tab');
    btn.tabIndex = 0;
    const isActive = tab.path === codeViewer.activePath;
    if (isActive) btn.classList.add('is-active');
    btn.setAttribute('aria-selected', String(isActive));
    btn.title = tab.path;

    btn.appendChild(el('span', 'code-tab-name', tab.name || tab.path));
    if (tab.line > 0) {
      const range = tab.endLine > tab.line ? `L${tab.line}-${tab.endLine}` : `L${tab.line}`;
      btn.appendChild(el('span', 'code-tab-line', range));
    }
    const closeBtn = el('button', 'code-tab-close', '×');
    closeBtn.type = 'button';
    closeBtn.title = `Close ${tab.name}`;
    closeBtn.setAttribute('aria-label', `Close ${tab.name}`);
    closeBtn.addEventListener('click', (event) => {
      event.stopPropagation();
      closeCodeTab(tab.path);
    });
    btn.appendChild(closeBtn);

    btn.addEventListener('click', () => {
      codeViewer.activePath = tab.path;
      renderCodeViewer();
    });
    btn.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        codeViewer.activePath = tab.path;
        renderCodeViewer();
      }
    });
    frag.appendChild(btn);
  }
  dom.codeTabs.replaceChildren(frag);
}

function closeCodeTab(path) {
  const idx = codeViewer.tabs.findIndex((t) => t.path === path);
  if (idx < 0) return;
  codeViewer.tabs.splice(idx, 1);
  if (!codeViewer.tabs.length) {
    codeViewer.activePath = '';
    closeCodeViewer();
    return;
  }
  if (codeViewer.activePath === path) {
    const next = codeViewer.tabs[Math.min(idx, codeViewer.tabs.length - 1)];
    codeViewer.activePath = next.path;
  }
  renderCodeViewer();
}

/* Syntax highlighting is linear but still builds a span per token, so large
   inputs render as plain text to keep the tab responsive and under budget. */
function shouldHighlightLine(contentLength, lineLength) {
  return contentLength <= 50000 && lineLength <= 2000;
}

function renderCodeViewer() {
  renderCodeTabs();
  const tab = activeCodeTab();
  if (!tab) return;

  dom.codeFileName.textContent = tab.name || 'File';
  dom.codeFilePath.textContent = tab.line > 0
    ? `${tab.path}:${tab.line}${tab.endLine > tab.line ? `-${tab.endLine}` : ''}`
    : tab.path;
  dom.codeFilePath.title = tab.path;
  dom.copyCodeBtn.hidden = Boolean(tab.isDir || tab.binary || !tab.content);

  const frag = document.createDocumentFragment();
  if (tab.isDir) {
    if (tab.truncated) {
      frag.appendChild(el('div', 'code-banner', 'Showing first 200 directory entries.'));
    }
    const list = el('ul', 'code-dir-list');
    const sorted = [...(tab.entries || [])].sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
    for (const entry of sorted) {
      const li = el('li');
      const item = el('button', 'code-dir-item');
      item.type = 'button';
      item.appendChild(el('span', '', entry.isDir ? `${entry.name}/` : entry.name));
      item.appendChild(el('span', 'dir-tag', entry.isDir ? 'dir' : 'file'));
      item.addEventListener('click', () => openCodeTarget(entry.path));
      li.appendChild(item);
      list.appendChild(li);
    }
    if (!sorted.length) {
      list.appendChild(el('li', 'diff-empty', 'Directory is empty.'));
    }
    frag.appendChild(list);
    dom.codeBody.replaceChildren(frag);
    return;
  }

  if (tab.binary) {
    const box = el('div', 'diff-empty');
    box.appendChild(el('span', 'big', 'BIN'));
    box.appendChild(document.createTextNode(`Binary file (${tab.size || 0} bytes). Use "Open in Editor" to inspect it externally.`));
    frag.appendChild(box);
    dom.codeBody.replaceChildren(frag);
    return;
  }

  if (tab.truncated) {
    frag.appendChild(el('div', 'code-banner', 'Large file truncated at 512 KB for preview. Use "Open in Editor" for the full file.'));
  }

  const content = String(tab.content || '');
  const contentLength = content.length;
  const lines = content.split('\n');
  const startLine = tab.line > 0 ? tab.line : 0;
  const endLine = tab.endLine >= startLine && startLine > 0 ? tab.endLine : startLine;

  const table = el('table', 'code-table');
  const tbody = el('tbody');
  let targetRow = null;
  for (let i = 0; i < lines.length; i++) {
    const ln = i + 1;
    const tr = el('tr', 'code-row');
    if (startLine > 0 && ln >= startLine && ln <= endLine) {
      tr.classList.add('is-hl');
      if (ln === startLine) targetRow = tr;
    }
    const tdLn = el('td', 'code-ln', String(ln));
    const tdSrc = el('td', 'code-src');
    if (lines[i].length && shouldHighlightLine(contentLength, lines[i].length)) {
      tdSrc.appendChild(highlightCode(lines[i], tab.lang || ''));
    } else {
      tdSrc.textContent = lines[i] || ' ';
    }
    tr.append(tdLn, tdSrc);
    tbody.appendChild(tr);
  }
  table.appendChild(tbody);
  frag.appendChild(table);
  dom.codeBody.replaceChildren(frag);

  if (targetRow) {
    requestAnimationFrame(() => targetRow.scrollIntoView({ block: 'center' }));
  } else {
    dom.codeBody.scrollTop = 0;
  }
}

async function openCodeTarget(target) {
  if (!target) return;
  showCodeDrawer();
  const seq = ++codeViewer.loadSeq;
  dom.codeFileName.textContent = 'Loading…';
  dom.codeFilePath.textContent = target;
  dom.codeBody.replaceChildren(el('div', 'diff-empty', 'Loading file…'));

  try {
    const qs = new URLSearchParams({ target, cwd: state.currentThread?.cwd || '' });
    const data = await api(`/api/file?${qs.toString()}`);
    if (seq !== codeViewer.loadSeq) return; /* a newer open superseded this one */
    const entry = {
      path: data.path,
      name: data.name || data.path.split('/').pop(),
      lang: data.lang || '',
      line: data.line || 0,
      endLine: data.endLine || 0,
      content: data.content || '',
      truncated: Boolean(data.truncated),
      binary: Boolean(data.binary),
      isDir: Boolean(data.isDir),
      entries: data.entries || [],
      size: data.size || 0,
    };
    const existingIdx = codeViewer.tabs.findIndex((t) => t.path === entry.path);
    if (existingIdx >= 0) {
      codeViewer.tabs[existingIdx] = entry;
    } else {
      codeViewer.tabs.push(entry);
      if (codeViewer.tabs.length > MAX_CODE_TABS) codeViewer.tabs.shift();
    }
    codeViewer.activePath = entry.path;
    renderCodeViewer();
  } catch (err) {
    if (seq !== codeViewer.loadSeq) return; /* stale error: never clobber a newer open */
    if (codeViewer.tabs.length) {
      /* Restore the active tab so a failure never leaves "Loading…" behind. */
      renderCodeViewer();
    } else {
      dom.codeFileName.textContent = basename(target);
      dom.codeFilePath.textContent = target;
      const box = el('div', 'diff-empty');
      box.appendChild(el('span', 'big', '!'));
      box.appendChild(document.createTextNode(err.message || `Could not load ${target}`));
      dom.codeBody.replaceChildren(box);
    }
    toast(err.message || `Could not open ${target}`, 'error');
  }
}

/* ------------------------------------------------------ usage & context meter */

function renderContextMeter() {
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
  parts.push('Click for usage & limits');
  meter.title = parts.join(' · ');
}

function renderUsageBadge() {
  const button = dom.usageBtn;
  const text = dom.usageBadgeText;
  if (!button || !text) return;

  const summary = state.usageSummary;
  if (!summary) {
    text.textContent = 'Usage';
    button.classList.remove('is-warn', 'is-danger');
    button.title = 'Usage & daily limits';
    return;
  }

  const today = combinedUsage('today') || sumUsageBuckets([]);
  const limit = summary.limits.dailyTokens;
  const costLimit = summary.limits.dailyCostUsd;
  const tokens = today.totalTokens;
  const pct = limit > 0 ? (tokens / limit) * 100 : 0;

  if (limit > 0) text.textContent = `${formatCompact(tokens)} / ${formatCompact(limit)}`;
  else if (tokens > 0) text.textContent = `${formatCompact(tokens)} today`;
  else text.textContent = 'Usage';

  button.classList.toggle('is-warn', pct >= 70 && pct < 90);
  button.classList.toggle('is-danger', pct >= 90);

  const parts = [
    `${tokens.toLocaleString()} tokens today`,
    `${formatCost(today.costUsd)} today`,
  ];
  if (today.turns) parts.push(`${today.turns} turn${today.turns === 1 ? '' : 's'}`);
  if (limit > 0) parts.push(`daily limit ${limit.toLocaleString()} tokens`);
  if (costLimit > 0) parts.push(`daily cost limit ${formatCost(costLimit)}`);
  button.title = parts.join(' · ');
}

/* Compact subscription meters in the sidebar footer. Hidden unless a provider
   reported live quota windows or an observed tier. Clicking opens the drawer. */
function renderQuotaMeters() {
  const button = dom.quotaMeters;
  const list = dom.quotaMeterList;
  if (!button || !list) return;

  const entries = quotaMeterEntries(state.usageSummary);
  if (!entries.length) {
    button.hidden = true;
    list.replaceChildren();
    button.classList.remove('is-warn', 'is-danger');
    button.title = 'Subscription quota — click for usage & limits';
    return;
  }

  const nodes = [];
  let severity = '';
  for (const entry of entries.slice(0, 4)) {
    const node = el('span', 'quota-meter');
    if (entry.state) node.classList.add(`is-${entry.state}`);
    if (entry.kind === 'tier') {
      node.classList.add('is-tier');
      node.appendChild(el('span', 'quota-meter-label', shortQuotaLabel(entry.plan)));
    } else {
      node.appendChild(el('span', 'quota-meter-label', shortQuotaLabel(entry.label)));
      const track = el('span', 'quota-meter-track');
      const fill = el('span', 'quota-meter-fill');
      const width = clampPercent(entry.remaining);
      fill.style.width = `${width.toFixed(1)}%`;
      track.appendChild(fill);
      node.appendChild(track);
      node.appendChild(el('span', 'quota-meter-pct', `${Math.round(width)}%`));
    }
    node.title = quotaMeterTitle(entry);
    if (entry.state === 'danger') severity = 'danger';
    else if (entry.state === 'warn' && severity !== 'danger') severity = 'warn';
    nodes.push(node);
  }
  if (entries.length > 4) nodes.push(el('span', 'quota-meter-more', `+${entries.length - 4}`));

  list.replaceChildren(...nodes);
  button.hidden = false;
  button.classList.toggle('is-warn', severity === 'warn');
  button.classList.toggle('is-danger', severity === 'danger');
  button.title = entries.map(quotaMeterTitle).join(' · ');
}

function usageGoal(label, used, limit, formatter) {
  const pct = limit > 0 ? Math.max(0, (used / limit) * 100) : 0;
  const row = el('div', 'usage-goal');
  const head = el('div', 'usage-goal-head');
  head.appendChild(el('span', 'usage-goal-label', label));
  head.appendChild(el('span', 'usage-goal-value', `${formatter(used)} / ${formatter(limit)}`));
  const bar = el('div', 'usage-bar');
  bar.setAttribute('role', 'progressbar');
  bar.setAttribute('aria-label', `${label} daily goal`);
  bar.setAttribute('aria-valuemin', '0');
  bar.setAttribute('aria-valuemax', String(limit));
  bar.setAttribute('aria-valuenow', String(Math.min(used, limit)));
  const fill = el('span', 'usage-fill');
  const capped = Math.min(100, pct);
  fill.style.width = `${capped.toFixed(1)}%`;
  if (pct >= 90) fill.classList.add('is-danger');
  else if (pct >= 70) fill.classList.add('is-warn');
  bar.appendChild(fill);
  row.append(head, bar);
  return row;
}

function buildUsageLimitsSection(summary) {
  const today = combinedUsage('today') || sumUsageBuckets([]);
  const limits = summary.limits;
  const section = el('section', 'usage-section');
  const head = el('div', 'usage-section-head');
  head.appendChild(el('h3', '', 'Daily goal / limit'));
  head.appendChild(el('span', 'usage-section-sub', 'Resets at local midnight'));
  section.appendChild(head);

  if (limits.dailyTokens > 0 || limits.dailyCostUsd > 0) {
    const goals = el('div', 'usage-goals');
    if (limits.dailyTokens > 0) goals.appendChild(usageGoal('Tokens', today.totalTokens, limits.dailyTokens, formatCompact));
    if (limits.dailyCostUsd > 0) goals.appendChild(usageGoal('Cost', today.costUsd, limits.dailyCostUsd, formatCost));
    section.appendChild(goals);
  }

  const form = el('div', 'usage-limits-form');
  const tokenField = el('label', 'usage-field');
  tokenField.appendChild(el('span', 'usage-field-label', 'Daily tokens'));
  const tokenInput = el('input', 'usage-limit-input');
  tokenInput.type = 'number';
  tokenInput.min = '0';
  tokenInput.step = '1000';
  tokenInput.placeholder = 'No limit';
  tokenInput.value = limits.dailyTokens > 0 ? String(limits.dailyTokens) : '';
  tokenField.appendChild(tokenInput);

  const costField = el('label', 'usage-field');
  costField.appendChild(el('span', 'usage-field-label', 'Daily cost (USD)'));
  const costInput = el('input', 'usage-limit-input');
  costInput.type = 'number';
  costInput.min = '0';
  costInput.step = '0.01';
  costInput.placeholder = 'No limit';
  costInput.value = limits.dailyCostUsd > 0 ? String(limits.dailyCostUsd) : '';
  costField.appendChild(costInput);

  const save = el('button', 'btn btn-primary usage-save', 'Save limits');
  save.type = 'button';
  save.addEventListener('click', async () => {
    const dailyTokens = Math.max(0, Math.round(Number(tokenInput.value) || 0));
    const dailyCostUsd = Math.max(0, Number(costInput.value) || 0);
    const original = save.textContent;
    save.disabled = true;
    save.textContent = 'Saving…';
    try {
      const raw = await api('/api/usage/limits', {
        method: 'PUT',
        body: { dailyTokens, dailyCostUsd },
      });
      const saved = normalizeUsageSummary({ providers: summary.providers, limits: raw?.limits || { dailyTokens, dailyCostUsd } });
      state.usageSummary = { ...summary, limits: saved.limits };
      renderUsageDrawer();
      renderUsageBadge();
      toast('Daily limits saved', 'info', 2200);
    } catch (err) {
      toast(err.message || 'Could not save limits.', 'error');
    } finally {
      save.disabled = false;
      save.textContent = original;
    }
  });

  form.append(tokenField, costField, save);
  section.appendChild(form);
  return section;
}

function buildUsageWindowRow(label, bucket) {
  const data = bucket || normalizeUsageBucket({});
  const total = bucketTotal(data);
  const row = el('div', 'usage-row');
  row.appendChild(el('span', 'usage-row-window', label));
  row.appendChild(el('span', 'usage-row-total', `${formatCompact(total)} tok`));

  const parts = [`${data.turns} turn${data.turns === 1 ? '' : 's'}`,
    `in ${formatCompact(data.inputTokens)}`,
    `out ${formatCompact(data.outputTokens)}`];
  const cached = data.cachedReadTokens + data.cachedWriteTokens;
  if (cached > 0) parts.push(`cached ${formatCompact(cached)}`);
  if (data.thoughtTokens > 0) parts.push(`thought ${formatCompact(data.thoughtTokens)}`);
  row.appendChild(el('span', 'usage-row-detail', parts.join(' · ')));
  row.appendChild(el('span', 'usage-row-cost', formatCost(data.costUsd)));
  return row;
}

function buildUsageProviderCard(name, entry) {
  const card = el('section', 'usage-card');
  const head = el('header', 'usage-card-head');
  const title = el('div', 'usage-card-title');
  title.appendChild(el('h3', '', name === 'acp' ? 'Antigravity (ACP)' : 'OpenCode (DeepSeek)'));
  title.appendChild(el('span', 'usage-card-sub', `${providerLabel(name)} provider`));
  head.appendChild(title);
  if (entry?.tier?.name) {
    const tier = el('span', 'tier-pill', entry.tier.name);
    tier.title = entry.tier.id || entry.tier.name;
    head.appendChild(tier);
  }
  card.appendChild(head);

  const rows = el('div', 'usage-rows');
  rows.appendChild(buildUsageWindowRow('Today', entry?.today));
  rows.appendChild(buildUsageWindowRow('7-Day', entry?.week));
  rows.appendChild(buildUsageWindowRow('All-Time', entry?.allTime));
  card.appendChild(rows);
  if (entry?.quota) card.appendChild(buildUsageQuotaBlock(entry.quota));
  return card;
}

/* Subscription quota block inside a provider card: live windows when present,
   an observed tier otherwise, plus optional console/upgrade link. */
function buildUsageQuotaBlock(quota) {
  const wrap = el('div', 'usage-quota');
  const head = el('div', 'usage-quota-head');
  head.appendChild(el('span', 'usage-quota-title', 'Subscription quota'));
  if (quota.plan) head.appendChild(el('span', 'usage-quota-plan', quota.plan));
  const source = quota.source === 'tier' ? 'tier' : quota.source === 'live' ? 'live' : '';
  if (source) head.appendChild(el('span', 'usage-quota-source', source));
  wrap.appendChild(head);

  if (quota.windows?.length) {
    const list = el('div', 'usage-quota-windows');
    for (const window of quota.windows) {
      const row = el('div', 'usage-quota-window');
      const top = el('div', 'usage-goal-head');
      top.appendChild(el('span', 'usage-goal-label', window.label));
      const pct = Math.round(clampPercent(window.remainingPercent));
      top.appendChild(el('span', 'usage-goal-value', window.limited ? 'limit reached' : `${pct}% remaining`));
      row.appendChild(top);

      const bar = el('div', 'usage-bar');
      bar.setAttribute('role', 'progressbar');
      bar.setAttribute('aria-label', `${window.label} quota remaining`);
      bar.setAttribute('aria-valuemin', '0');
      bar.setAttribute('aria-valuemax', '100');
      bar.setAttribute('aria-valuenow', String(pct));
      const fill = el('span', 'usage-fill');
      fill.style.width = `${pct}%`;
      const state = quotaMeterState(window);
      if (state) fill.classList.add(`is-${state}`);
      bar.appendChild(fill);
      row.appendChild(bar);

      const reset = formatResetCountdown(window.resetsAt);
      if (reset) row.appendChild(el('span', 'usage-quota-reset', reset));
      list.appendChild(row);
    }
    wrap.appendChild(list);
  }

  if (quota.budgets?.length) {
    const list = el('div', 'usage-quota-budgets');
    for (const budget of quota.budgets) {
      const row = el('div', 'usage-quota-budget');
      row.appendChild(el('span', 'usage-goal-label', budget.id ? `Budget ${budget.id}` : 'Budget'));
      const value = el('span', 'usage-goal-value',
        `${formatCost(budget.spentUsd)} / ${formatCost(budget.limitUsd)}`);
      value.title = `$${budget.spentUsd.toFixed(2)} of $${budget.limitUsd.toFixed(2)}`;
      row.appendChild(value);
      const reset = formatResetCountdown(budget.resetsAt);
      if (reset) row.appendChild(el('span', 'usage-quota-reset', reset));
      list.appendChild(row);
    }
    wrap.appendChild(list);
  }

  const linkUrl = safeHttpUrl(quota.usageUrl);
  if (linkUrl) {
    const link = el('a', 'usage-quota-link',
      quota.source === 'tier' ? 'Upgrade plan' : 'Open usage console');
    link.href = linkUrl;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    wrap.appendChild(link);
  }
  return wrap;
}

function renderUsageDrawer() {
  const body = dom.usageBody;
  if (!body) return;
  const summary = state.usageSummary;
  if (!summary) {
    body.replaceChildren(loadingNote('Loading usage…'));
    return;
  }

  const fragment = document.createDocumentFragment();
  fragment.appendChild(buildUsageLimitsSection(summary));

  const providerHead = el('div', 'usage-section-head');
  providerHead.appendChild(el('h3', '', 'Providers'));
  providerHead.appendChild(el('span', 'usage-section-sub', 'Local telemetry'));
  fragment.appendChild(providerHead);

  for (const name of PROVIDER_ORDER) {
    fragment.appendChild(buildUsageProviderCard(name, summary.providers?.[name]));
  }

  body.replaceChildren(fragment);
}

async function loadUsage() {
  const open = Boolean(dom.usageDrawer && !dom.usageDrawer.hidden);
  if (open && !state.usageSummary) dom.usageBody.replaceChildren(loadingNote('Loading usage…'));
  try {
    const raw = await api('/api/usage');
    state.usageSummary = normalizeUsageSummary(raw);
    renderUsageDrawer();
    renderUsageBadge();
    renderQuotaMeters();
  } catch (err) {
    if (!open) return;
    const box = el('div', 'diff-empty');
    box.appendChild(el('span', 'big', '!'));
    box.appendChild(document.createTextNode(err.message || 'Could not load usage.'));
    dom.usageBody.replaceChildren(box);
    toast(err.message || 'Could not load usage.', 'error');
  }
}

function scheduleUsageRefresh() {
  clearTimeout(usageRefreshTimer);
  usageRefreshTimer = setTimeout(() => {
    usageRefreshTimer = 0;
    loadUsage();
  }, 1200);
}

function openUsageDrawer() {
  if (!dom.usageDrawer) return;
  closeSidebar();
  closeModelPicker();
  closeSlashPop();
  closeDiff(true);
  closeCodeViewer(true);
  clearTimeout(usageTimer);
  dom.usageDrawer.hidden = false;
  dom.drawerBackdrop.hidden = false;
  dom.usageDrawer.setAttribute('aria-hidden', 'false');
  requestAnimationFrame(() => {
    dom.drawerBackdrop.classList.add('is-open');
    dom.usageDrawer.classList.add('is-open');
  });
  loadUsage();
}

function closeUsageDrawer(keepBackdrop = false) {
  if (!dom.usageDrawer || dom.usageDrawer.hidden) return;
  dom.usageDrawer.classList.remove('is-open');
  if (!keepBackdrop) dom.drawerBackdrop.classList.remove('is-open');
  dom.usageDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(usageTimer);
  usageTimer = setTimeout(() => {
    dom.usageDrawer.hidden = true;
    if (!keepBackdrop && dom.diffDrawer?.hidden && dom.codeDrawer?.hidden) dom.drawerBackdrop.hidden = true;
  }, 260);
}

/* --------------------------------------------------------------- sidebar */

function openSidebar() {
  dom.sidebar.classList.add('is-open');
  dom.scrim.hidden = false;
  requestAnimationFrame(() => dom.scrim.classList.add('is-open'));
  dom.menuBtn.setAttribute('aria-expanded', 'true');
}

function closeSidebar() {
  if (!dom.sidebar.classList.contains('is-open')) return;
  dom.sidebar.classList.remove('is-open');
  dom.scrim.classList.remove('is-open');
  dom.menuBtn.setAttribute('aria-expanded', 'false');
  setTimeout(() => {
    if (!dom.sidebar.classList.contains('is-open')) dom.scrim.hidden = true;
  }, 220);
}

/* ---------------------------------------------------------------- toasts */

function dismissToast(node) {
  node.classList.remove('is-show');
  setTimeout(() => node.remove(), 200);
}

function toast(message, kind = 'info', duration = 4200) {
  const node = el('div', `toast${kind === 'error' ? ' is-error' : ''}`);
  node.appendChild(el('span', 'toast-msg', message));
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

function cacheDom() {
  const ids = [
    'sidebar', 'scrim', 'menuBtn', 'newThreadBtn', 'refreshThreadsBtn',
    'threadList', 'threadCount', 'threadEmpty', 'rssBadge', 'rssText', 'providerChips',
    'connState', 'threadTitle', 'threadMeta', 'resolveBtn', 'resolveBtnIcon', 'resolveBtnLabel', 'diffBtn', 'cancelBtn',
    'modelPicker', 'modelPillBtn', 'modelPillDot', 'modelPillLabel', 'modelPillEffort',
    'modelPop', 'modelSearch', 'modelList', 'modelCount',
    'messages', 'messagesInner', 'subagentBar', 'childBanner', 'composer', 'queueBar', 'promptInput', 'sendBtn',
    'composerShell', 'attachmentTray', 'attachBtn', 'attachInput',
    'lightbox', 'lightboxImg', 'lightboxClose',
    'composerDiffBtn', 'tokenBtn', 'newThreadDialog', 'newThreadForm', 'ntProjects',
    'ntProjectsField', 'ntCwd', 'browseCwdBtn', 'ntProvider', 'ntModel', 'ntWorktree',
    'ntBranch', 'ntBranchField', 'ntError', 'createThreadBtn', 'closeNewThreadBtn',
    'cancelNewThreadBtn', 'diffDrawer', 'diffBody', 'diffCwd', 'drawerBackdrop',
    'refreshDiffBtn', 'closeDiffBtn',
    'codeDrawer', 'codeTabs', 'codeFileName', 'codeFilePath', 'codeBody',
    'copyCodeBtn', 'openExternalBtn', 'closeCodeBtn', 'toasts',
    'questionOverlay', 'questionModal', 'questionTitle', 'questionSub',
    'questionBody', 'submitQuestionBtn', 'cancelQuestionBtn', 'closeQuestionBtn',
    'slashPop', 'ctxMeter', 'ctxFill', 'ctxText',
    'usageBtn', 'usageBadgeText', 'usageDrawer', 'usageBody', 'usageSub',
    'refreshUsageBtn', 'closeUsageBtn', 'quotaMeters', 'quotaMeterList',
  ];
  dom = {};
  for (const id of ids) dom[id] = document.getElementById(id);
  dom.prompt = dom.promptInput;
  dom.cancelBtnText = dom.cancelBtn?.querySelector('span') || null;
}

/* Global shortcuts must never fire while the user is typing in a rename field,
   the model search, a modal input, etc. The main prompt keeps ⌘N on purpose. */
function isEditableTarget(target) {
  if (!target) return false;
  if (target === dom.prompt) return false;
  const tag = String(target.tagName || '').toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select') return true;
  return Boolean(target.isContentEditable);
}

function wireEvents() {
  dom.newThreadBtn.addEventListener('click', openNewThread);
  dom.refreshThreadsBtn.addEventListener('click', loadThreads);
  dom.tokenBtn.addEventListener('click', changeToken);

  dom.menuBtn.addEventListener('click', () => {
    if (dom.sidebar.classList.contains('is-open')) closeSidebar();
    else openSidebar();
  });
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
    const resolve = target.closest('[data-action="resolve"]');
    if (resolve) {
      event.stopPropagation();
      toggleResolveThread(resolve.dataset.id);
      return;
    }
    const remove = target.closest('[data-action="delete"]');
    if (remove) {
      event.stopPropagation();
      deleteThread(remove.dataset.id);
      return;
    }
    const open = target.closest('.thread-open');
    if (open) selectThread(open.dataset.id);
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

  dom.prompt.addEventListener('compositionstart', () => { composing = true; });
  dom.prompt.addEventListener('compositionend', () => { composing = false; });

  dom.prompt.addEventListener('keydown', (event) => {
    if (handleSlashKey(event)) return;
    if (event.key !== 'Enter' || event.shiftKey || event.isComposing || composing) return;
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

  dom.diffBtn.addEventListener('click', openDiff);
  dom.composerDiffBtn?.addEventListener('click', openDiff);
  dom.ctxMeter?.addEventListener('click', openUsageDrawer);
  dom.usageBtn?.addEventListener('click', openUsageDrawer);
  dom.quotaMeters?.addEventListener('click', openUsageDrawer);
  dom.refreshUsageBtn?.addEventListener('click', loadUsage);
  dom.closeUsageBtn?.addEventListener('click', () => closeUsageDrawer());
  dom.closeDiffBtn.addEventListener('click', () => closeDiff());
  dom.refreshDiffBtn.addEventListener('click', loadDiff);
  dom.closeCodeBtn.addEventListener('click', () => closeCodeViewer());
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
    closeDiff();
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
    if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey
      && String(event.key).toLowerCase() === 'n') {
      if (isEditableTarget(event.target)) return;
      event.preventDefault();
      openNewThread();
      return;
    }
    if (event.key !== 'Escape') return;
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
    if (dom.diffDrawer.classList.contains('is-open')) {
      closeDiff();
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

  /* Coming back to the tab (or the network) can leave stale running dots:
     pull the thread list so the sidebar matches the daemon again. */
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    loadHealth();
    loadThreads();
  });
}

async function changeModel(selection) {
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
async function patchThread(threadId, body) {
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

async function changeToken() {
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

function startHealthTimer() {
  clearInterval(state.healthTimer);
  state.healthTimer = setInterval(() => {
    if (!document.hidden) loadHealth();
  }, HEALTH_MS);
}

/* ------------------------------------------------------------------- boot */

function threadIdFromHash() {
  const match = /^#t=(.+)$/.exec(location.hash);
  if (!match) return '';
  try { return decodeURIComponent(match[1]); } catch { return ''; }
}

async function boot() {
  cacheDom();
  wireEvents();
  const newKbd = dom.newThreadBtn?.querySelector('.new-kbd');
  if (newKbd) newKbd.textContent = NEW_THREAD_HINT;
  autosize();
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
