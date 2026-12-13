/* acp-connector web UI — api module. Native ES module, zero build step. */
import { EFFORTS, EFFORT_LABELS, EFFORT_ORDER, LAST_CWD_KEY, OFFSET_GAP_RESYNCS, PROVIDER_ORDER, PROVIDER_SECTIONS, RESYNC_MIN_MS, STREAM_RETRY_MAX_MS, STREAM_RETRY_MS, STREAM_TYPES, TOKEN_KEY, basename, bucketTotal, clampPercent, isNearBottom, providerLabel, readStored, state, writeStored, runtime } from './state.js';
import { finishTurn, refreshOpenSubagentLive, seedLiveTurn } from './timeline.js';
import { renderThreads, setConn } from './sidebar.js';
import { handleQuestionEvent, renderContextMeter, setQueueState } from './composer.js';
import { scheduleUsageRefresh } from './drawers.js';
import { notifyTurnFinished } from './notify.js';
import { endRunning, fetchThreadDetail, handleStreamEvent, isThreadRunning, loadThreadDetail, markThreadRunning, renderChildBanner } from './main.js';

export class ApiError extends Error {
  constructor(status, message, payload) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.payload = payload;
  }
}

export function apiHeaders(extra = {}) {
  const headers = { Accept: 'application/json', ...extra };
  if (state.token) headers.Authorization = `Bearer ${state.token}`;
  return headers;
}

export function persistToken(value) {
  state.token = value || '';
  writeStored(TOKEN_KEY, state.token);
}

export async function readBody(res) {
  if (res.status === 204) return null;
  const type = res.headers.get('content-type') || '';
  const text = await res.text();
  if (!text) return null;
  if (type.includes('json') || /^[[{"]/.test(text.trim())) {
    try { return JSON.parse(text); } catch { return text; }
  }
  return text;
}

export async function api(path, options = {}, retried = false) {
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

export function pick(obj, ...keys) {
  if (!obj || typeof obj !== 'object') return undefined;
  for (const key of keys) {
    if (obj[key] !== undefined && obj[key] !== null) return obj[key];
  }
  return undefined;
}

export function toMs(value) {
  const n = typeof value === 'number' ? value : Number(value);
  if (!Number.isFinite(n) || n <= 0) return 0;
  return n < 1e12 ? n * 1000 : n;
}

export function contentText(value) {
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

export function normalizeAttachment(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const url = String(pick(raw, 'url', 'src') || '');
  const id = String(pick(raw, 'id', 'attachmentId', 'attachment_id') || url || `att-${runtime.turnSeq++}`);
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

export function normalizeAttachments(raw) {
  if (!Array.isArray(raw)) return [];
  return raw.map(normalizeAttachment).filter(Boolean);
}

export function normalizeMessage(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const id = pick(raw, 'id', 'messageId', 'message_id') || `m-${runtime.turnSeq++}`;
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

export function normalizeThread(raw) {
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
    worktreeBranch: pick(raw, 'worktree_branch', 'worktreeBranch') || '',
    worktreeRepo: String(pick(raw, 'worktree_repo', 'worktreeRepo') || ''),
    gitBranch: String(pick(raw, 'gitBranch', 'git_branch') || ''),
    parentId: parent ? String(parent) : null,
    provider: String(pick(raw, 'active_provider', 'activeProvider', 'provider') || ''),
    model: String(pick(raw, 'active_model', 'activeModel', 'model') || ''),
    status: String(pick(raw, 'status', 'state') || 'idle'),
    resolved: Boolean(pick(raw, 'resolved') || pick(raw, 'resolvedAt', 'resolved_at')),
    resolvedAt: toMs(pick(raw, 'resolvedAt', 'resolved_at')),
    createdAt: toMs(pick(raw, 'created_at', 'createdAt')),
    updatedAt: toMs(pick(raw, 'updated_at', 'updatedAt', 'created_at', 'createdAt')),
    childCount: Number(childCount) || 0,
    pendingQuestion: normalizePendingQuestion(pick(raw, 'pendingQuestion', 'pending_question')),
  };
}

export function toCount(value) {
  const n = Number(value);
  return Number.isFinite(n) && n > 0 ? Math.round(n) : 0;
}

/* Usage arrives from REST snapshots and SSE with the same camelCase shape;
   normalize defensively so a partial provider payload cannot poison a meter. */
export function normalizeUsage(raw) {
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

export function mergeUsage(previous, next) {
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

export function normalizeCommand(raw) {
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

export function normalizeThreads(raw) {
  const arr = Array.isArray(raw)
    ? raw
    : (raw && (Array.isArray(raw.threads) ? raw.threads : (Array.isArray(raw.data) ? raw.data : (Array.isArray(raw.items) ? raw.items : [])))) || [];
  return arr
    .map(normalizeThread)
    .filter(Boolean)
    .filter((thread) => !thread.parentId)
    .sort((a, b) => b.updatedAt - a.updatedAt);
}

export function normalizeActiveTool(raw) {
  if (!raw || typeof raw !== 'object') return null;
  return {
    id: String(pick(raw, 'id', 'toolId', 'tool_id') || ''),
    name: String(pick(raw, 'name', 'toolName', 'tool_name') || 'tool'),
    status: String(pick(raw, 'status', 'state') || 'running'),
    summary: String(pick(raw, 'summary', 'output') || ''),
  };
}

export function normalizeActiveSubagent(raw) {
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
export function mergeActiveTools(previous, ...sources) {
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

export function normalizeActiveTurn(raw) {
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

export function normalizePendingQuestion(raw) {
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

export function normalizeQueuedPrompt(raw) {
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

export function normalizeQueuedItems(raw) {
  if (!raw) return [];
  const arr = Array.isArray(raw)
    ? raw
    : (Array.isArray(raw.items) ? raw.items : (Array.isArray(raw.queue) ? raw.queue : []));
  return arr.map(normalizeQueuedPrompt).filter(Boolean);
}

/* Accept the three shapes the API can emit: {items,paused}, a bare array, or
   GET-thread's {queue:[...], queuePaused}. */
export function normalizeQueueState(raw) {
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

export function normalizeThreadDetail(raw, fallbackId) {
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

/* On case-insensitive filesystems (macOS APFS), threads may record the same
   folder with different casing (e.g. /users/... vs /Users/...). Prefer the
   variant with real uppercase path components. */
export function preferCasedPath(existing, candidate) {
  if (!existing) return candidate;
  if (!candidate) return existing;
  const upperCount = (value) => (String(value).match(/[A-Z]/g) || []).length;
  return upperCount(candidate) > upperCount(existing) ? candidate : existing;
}

export function normalizeProjects(raw) {
  const arr = Array.isArray(raw)
    ? raw
    : (raw && (Array.isArray(raw.projects) ? raw.projects : (Array.isArray(raw.data) ? raw.data : []))) || [];
  const byKey = new Map();
  const out = [];
  for (const item of arr) {
    if (!item || typeof item !== 'object') continue;
    const path = String(pick(item, 'path', 'dir', 'cwd') || '').trim().replace(/\/+$/, '');
    if (!path) continue;
    const key = path.toLowerCase();
    const recent = Boolean(pick(item, 'recent', 'isRecent', 'is_recent'));
    const isGit = Boolean(pick(item, 'isGit', 'is_git', 'git'));
    const prev = byKey.get(key);
    if (prev) {
      const best = preferCasedPath(prev.path, path);
      if (best !== prev.path) {
        prev.path = best;
        prev.name = String(pick(item, 'name', 'label') || basename(best) || best);
      }
      prev.recent = prev.recent || recent;
      prev.isGit = prev.isGit || isGit;
      continue;
    }
    const project = {
      path,
      name: String(pick(item, 'name', 'label') || basename(path) || path),
      recent,
      isGit,
    };
    byKey.set(key, project);
    out.push(project);
  }
  return out;
}

/* Fallback when /api/projects is unavailable: derive folders from threads. */
export function projectsFromThreads() {
  const byKey = new Map();
  const out = [];
  for (const thread of state.threads) {
    const path = String(thread.worktreeRepo || thread.cwd || '').replace(/\/+$/, '');
    if (!path) continue;
    const key = path.toLowerCase();
    const prev = byKey.get(key);
    if (prev) {
      const best = preferCasedPath(prev.path, path);
      if (best !== prev.path) {
        prev.path = best;
        prev.name = basename(best) || best;
      }
      prev.isGit = prev.isGit || Boolean(thread.worktreeRepo);
      continue;
    }
    if (out.length >= 8) continue;
    const project = { path, name: basename(path) || path, recent: true, isGit: Boolean(thread.worktreeRepo) };
    byKey.set(key, project);
    out.push(project);
  }
  const stored = readStored(LAST_CWD_KEY).replace(/\/+$/, '');
  if (stored) {
    const key = stored.toLowerCase();
    const prev = byKey.get(key);
    if (prev) {
      const best = preferCasedPath(prev.path, stored);
      if (best !== prev.path) {
        prev.path = best;
        prev.name = basename(best) || best;
      }
    } else {
      out.unshift({ path: stored, name: basename(stored) || stored, recent: true, isGit: false });
    }
  }
  return out;
}

export function normalizeModels(raw) {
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

/* A transient provider failure must never shrink a populated picker back to the
   two-model fallback: keep the richer list and let the retry loop refresh it.
   A real (non-fallback) catalog always wins, even when it is smaller. */
export function resolveModels(current, incoming, fallback) {
  if (fallback && current.length > incoming.length) return current;
  return incoming;
}

/* --------------------------------------------------------------- helpers */

export function normalizeUsageBucket(raw) {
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

export function normalizeUsageSummary(raw) {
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
  return {
    providers,
  };
}

export function normalizeQuotaWindow(raw) {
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

export function normalizeQuotaBudget(raw) {
  const obj = raw && typeof raw === 'object' ? raw : null;
  if (!obj) return null;
  return {
    id: String(obj.id || ''),
    limitUsd: Math.max(0, Number(pick(obj, 'limitUsd', 'limit_usd', 'limit')) || 0),
    spentUsd: Math.max(0, Number(pick(obj, 'spentUsd', 'spent_usd', 'spent')) || 0),
    resetsAt: Math.max(0, Number(pick(obj, 'resetsAt', 'resets_at')) || 0),
  };
}

export function normalizeQuotaInfo(raw) {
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

export function quotaMeterState(window) {
  if (!window) return '';
  const remaining = Number(window.remainingPercent);
  const left = Number.isFinite(remaining) ? remaining : 0;
  if (window.limited || left <= 5) return 'danger';
  if (left <= 20) return 'warn';
  return '';
}

/* Visible meter text must say the percent is what's left, not what's used:
   a bare "4%" reads as easily as 4% used. Tier entries have no window
   percent, so they keep showing the plan name. */
export function quotaMeterValue(entry) {
  if (!entry) return '';
  if (entry.kind === 'tier') return entry.plan || shortQuotaLabel(entry.label);
  return `${Math.round(clampPercent(entry.remaining))}% left`;
}

export function quotaMeterEntries(summary) {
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
          valueLabel: `${Math.round(clampPercent(window.remainingPercent))}% left`,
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
        valueLabel: quota.plan,
      });
    }
  }
  return out;
}

export function shortQuotaLabel(label) {
  const key = String(label || '').trim();
  // Probe labels are "Group · Window"; the window part is what distinguishes
  // sibling meters, so shorten the tail rather than the shared group prefix.
  const tail = key.includes('·') ? key.slice(key.lastIndexOf('·') + 1).trim() : key;
  const lower = tail.toLowerCase();
  if (lower === 'rolling') return 'R';
  if (lower === '5-hour' || lower === '5h') return '5H';
  if (lower === 'weekly') return 'W';
  if (lower === 'monthly') return 'M';
  if (lower.startsWith('window ')) return 'Q';
  return (tail || 'Q').slice(0, 2).toUpperCase();
}

export function formatResetCountdown(resetsAt, nowMs = Date.now()) {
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

export function quotaMeterTitle(entry) {
  const plan = entry.plan || providerLabel(entry.provider) || 'Subscription';
  if (entry.kind === 'tier') return `${plan} · click for usage`;
  const pct = Math.round(clampPercent(entry.remaining));
  const label = String(entry.label || '').trim().toLowerCase();
  const windowLabel = label && !label.includes('quota') ? `${label} quota` : 'quota';
  /* Spell out that the percent is remaining (e.g. "Google AI Pro: 4% of
     weekly quota remaining, resets in 3d"), never a bare ambiguous "4%". */
  const parts = [`${plan}: ${pct}% of ${windowLabel} remaining`];
  const reset = formatResetCountdown(entry.resetsAt);
  if (reset) parts.push(reset);
  parts.push('click for usage');
  return parts.join(' · ');
}

export function sumUsageBuckets(buckets) {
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

export function combinedUsage(windowKey = 'today') {
  const summary = state.usageSummary;
  if (!summary) return null;
  return sumUsageBuckets(PROVIDER_ORDER.map((name) => summary.providers?.[name]?.[windowKey]));
}

export function prettifyModelId(id) {
  const tail = String(id || '').split('/').filter(Boolean).pop() || '';
  return tail
    .replace(/[-_.]+/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
    .replace(/\b([a-z])/g, (m) => m.toUpperCase());
}

export function effortFor(text) {
  const value = String(text || '');
  for (const effort of EFFORTS) {
    if (effort.re.test(value)) return effort.key;
  }
  return 'default';
}

export function stripEffort(text) {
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

export function effortRank(key) {
  const idx = EFFORT_ORDER.indexOf(key);
  return idx < 0 ? 99 : idx;
}

/* Collapse `-low|-medium|-high|-xhigh` / `(Low)|(High)` variants into one row. */
export function modelGroups() {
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

export function groupForSelection(selection, groups) {
  if (!selection?.provider || !selection?.model) return null;
  for (const group of groups) {
    if (group.provider !== selection.provider) continue;
    for (const model of group.variants.values()) {
      if (model.id === selection.model) return group;
    }
  }
  return null;
}

export function groupDefaultModel(group, current) {
  if (current && group.variants.has(current)) return group.variants.get(current);
  if (group.variants.has('default')) return group.variants.get('default');
  const ranked = [...group.efforts].reverse().filter((key) => key !== 'default');
  for (const key of ranked) {
    const model = group.variants.get(key);
    if (model) return model;
  }
  return group.variants.values().next().value || null;
}

export function modelEffortBadge(provider, id) {
  const group = groupForSelection({ provider, model: id }, modelGroups());
  if (!group) return '';
  const entry = [...group.variants.entries()].find(([, model]) => model.id === id);
  if (!entry || entry[0] === 'default') return '';
  return EFFORT_LABELS[entry[0]] || '';
}

export function newLiveTurn(threadId, provider = '', model = '') {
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

export function liveTurnFor(threadId) {
  let live = state.liveTurns.get(threadId);
  if (!live) {
    live = newLiveTurn(threadId);
    state.liveTurns.set(threadId, live);
  }
  return live;
}

export function isFinalToolStatus(status) {
  return Boolean(status) && !/running|start|pending|queued/i.test(String(status));
}

export function upsertLiveTool(live, raw) {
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

export function upsertLiveSub(live, raw) {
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
export function applyLiveEvent(live, event) {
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
export function alignTextDelta(live, text, offset) {
  const chunk = String(text || '');
  if (!chunk) return '';
  if (typeof offset !== 'number' || !Number.isFinite(offset) || offset < 0) return chunk;
  const current = String(live?.text || '').length;
  if (offset === current) return chunk;
  if (offset > current) return null;
  /* Overlap: the tail may still be new even when the head was replayed. */
  return chunk.slice(current - offset);
}

export function liveHasContent(live) {
  return Boolean(live) && (Boolean(live.text) || Boolean(live.thought)
    || live.tools.length > 0 || live.subs.length > 0);
}

export function liveTurnFromSnapshot(snapshot, thread, threadId) {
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
export function mergeLiveTurn(remote, local) {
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

/* A done/error for a *previous* turn (a late or replayed event that lands after
   a follow-up turn started) must not finish the active turn or stop the thread.
   Only ignore when both sides carry an id; a missing id on either side means we
   cannot disambiguate and must let the turn finish normally. */
export function isStaleTurnEvent(threadId, event) {
  const eventTurn = String(event?.turnId || '');
  if (!eventTurn) return false;
  const live = state.liveTurns.get(threadId);
  const current = live ? String(live.turnId || '') : '';
  if (!current) return false;
  return current !== eventTurn;
}

/* One EventSource per streaming thread. Background streams keep the sidebar
   status (and the persisted transcript) honest while you look elsewhere. */
export function closeThreadStream(threadId) {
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

export function closeEvents() {
  if (state.activeStreamId) closeThreadStream(state.activeStreamId);
}

export function closeAllStreams() {
  for (const id of [...state.streams.keys()]) closeThreadStream(id);
}

/* Resume cursor: the server replays events after `after`, so a reconnect or a
   thread switch never loses a delta (and never re-applies one either). */
export function threadStreamUrl(threadId) {
  const params = new URLSearchParams();
  if (state.token) params.set('token', state.token);
  const last = state.lastSeq.get(threadId) || 0;
  if (last > 0) params.set('after', String(last));
  const query = params.toString();
  return `/api/threads/${encodeURIComponent(threadId)}/events${query ? `?${query}` : ''}`;
}

export function openThreadStream(threadId) {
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
export function attachThreadStream(rec) {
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

export function scheduleThreadReconnect(rec) {
  if (!rec || rec.closed || rec.retry || !state.streams.has(rec.id)) return;
  rec.reconnected = true;
  const delay = Math.min(STREAM_RETRY_MS * Math.max(1, rec.attempt), STREAM_RETRY_MAX_MS);
  rec.attempt = Math.min(rec.attempt + 1, 10);
  rec.retry = setTimeout(() => {
    rec.retry = 0;
    attachThreadStream(rec);
  }, delay);
}

export function connectEvents(threadId) {
  state.activeStreamId = threadId;
  const rec = openThreadStream(threadId);
  if (!rec) return;
  state.esOpen = rec.open;
  if (rec.open) setConn('live', 'stream live');
}

/* Snapshot resync: the authoritative fix for gaps, stale seqs, and
   snapshot_required. Throttled so a bad cursor can never loop. */
export function resyncThread(threadId) {
  if (!threadId) return;
  const now = Date.now();
  if (now - (state.resyncAt.get(threadId) || 0) < RESYNC_MIN_MS) return;
  state.resyncAt.set(threadId, now);
  if (threadId === state.currentThreadId) reconcileLiveTurn(threadId);
  else refreshLiveFromDetail(threadId);
}

export function routeStreamEvent(streamId, event) {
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
export function reconcileLiveTurn(threadId) {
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
export function refreshLiveFromDetail(threadId) {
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

export function handleBackgroundStreamEvent(threadId, event) {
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
    if (type === 'error') notifyTurnFinished(threadId, 'error', event.error || event.text || '');
    else notifyTurnFinished(threadId);
    return;
  }

  if (type === 'user_message') {
    markThreadRunning(threadId);
    return;
  }

  markThreadRunning(threadId);
  if (type === 'subagent_update') renderThreads();
}
