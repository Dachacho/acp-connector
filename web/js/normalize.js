/* acp-connector web UI — normalize module. Native ES module, zero build step. */
import { LAST_CWD_KEY, PROVIDER_ORDER, basename, readStored, state, runtime } from './state.js';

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
  const url = String(raw.url || '');
  const id = String(raw.id || url || `att-${runtime.turnSeq++}`);
  return {
    id,
    name: String(raw.name || 'image'),
    mimeType: String(raw.mimeType || ''),
    url,
    sizeBytes: Number(raw.sizeBytes) || 0,
  };
}

export function normalizeAttachments(raw) {
  if (!Array.isArray(raw)) return [];
  const out = [];
  for (let i = 0; i < raw.length; i += 1) {
    const attachment = normalizeAttachment(raw[i]);
    if (attachment) out.push(attachment);
  }
  return out;
}

export function normalizeMessage(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const id = raw.id || `m-${runtime.turnSeq++}`;
  return {
    id: String(id),
    seq: Number(raw.seq) || 0,
    role: String(raw.role || 'assistant'),
    provider: String(raw.provider || ''),
    model: String(raw.model || ''),
    content: contentText(raw.content),
    attachments: normalizeAttachments(raw.attachments),
    createdAt: toMs(raw.createdAt),
  };
}

export function normalizeThread(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const id = raw.id;
  if (!id) return null;
  const childCount = raw.childCount ?? (Array.isArray(raw.children) ? raw.children.length : 0);
  return {
    id: String(id),
    title: String(raw.title || 'Untitled thread'),
    cwd: String(raw.cwd || ''),
    worktreeBranch: raw.worktreeBranch || '',
    worktreeBase: raw.worktreeBase || '',
    worktreeRepo: String(raw.worktreeRepo || ''),
    gitBranch: String(raw.gitBranch || ''),
    parentId: raw.parentThreadId ? String(raw.parentThreadId) : null,
    provider: String(raw.activeProvider || ''),
    model: String(raw.activeModel || ''),
    status: String(raw.status || 'idle'),
    resolved: Boolean(raw.resolved || raw.resolvedAt),
    resolvedAt: toMs(raw.resolvedAt),
    createdAt: toMs(raw.createdAt),
    updatedAt: toMs(raw.updatedAt || raw.createdAt),
    childCount: Number(childCount) || 0,
    pendingQuestion: normalizePendingQuestion(raw.pendingQuestion),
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
    provider: String(raw.provider || ''),
    model: String(raw.model || ''),
    contextUsed: toCount(raw.contextUsed),
    contextSize: toCount(raw.contextSize),
    inputTokens: toCount(raw.inputTokens),
    outputTokens: toCount(raw.outputTokens),
    cachedReadTokens: toCount(raw.cachedReadTokens),
    cachedWriteTokens: toCount(raw.cachedWriteTokens),
    thoughtTokens: toCount(raw.thoughtTokens),
    totalTokens: toCount(raw.totalTokens),
    costUsd: Number(raw.costUsd) || 0,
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
  const name = String(raw.name || '').trim();
  if (!name) return null;
  return {
    name,
    description: String(raw.description || ''),
    kind: String(raw.kind || 'command'),
    source: String(raw.source || ''),
    path: String(raw.path || ''),
  };
}

export function normalizeThreads(raw) {
  const arr = Array.isArray(raw) ? raw : (Array.isArray(raw?.threads) ? raw.threads : []);
  return arr
    .map(normalizeThread)
    .filter(Boolean)
    .filter((thread) => !thread.parentId)
    .sort((a, b) => b.updatedAt - a.updatedAt);
}

export function normalizeActiveTool(raw) {
  if (!raw || typeof raw !== 'object') return null;
  return {
    id: String(raw.id || ''),
    name: String(raw.name || 'tool'),
    status: String(raw.status || 'running'),
    summary: String(raw.summary || ''),
    output: String(raw.output || ''),
  };
}

export function normalizeActiveSubagent(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const taskId = raw.taskId;
  const childThreadId = raw.childThreadId;
  if (!taskId && !childThreadId) return null;
  return {
    taskId: String(taskId || childThreadId),
    startedAt: toMs(raw.startedAt),
    finishedAt: toMs(raw.finishedAt),
    childThreadId: String(childThreadId || ''),
    title: String(raw.title || ''),
    status: String(raw.status || 'running'),
    summary: String(raw.summary || ''),
    native: Boolean(raw.native),
    tools: (Array.isArray(raw.tools) ? raw.tools : []).map(normalizeActiveTool).filter(Boolean),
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
        output: next.output || prev.output,
      };
    }
  }
  return list.slice(-50);
}

export function normalizeActiveTurn(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const tools = (Array.isArray(raw.tools) ? raw.tools : []).map(normalizeActiveTool).filter(Boolean);
  const subs = (Array.isArray(raw.subagents) ? raw.subagents : []).map(normalizeActiveSubagent).filter(Boolean);
  return {
    turnId: String(raw.turnId || ''),
    mirrored: Boolean(raw.mirrored),
    seq: Number(raw.seq) || 0,
    text: contentText(raw.text || ''),
    thought: contentText(raw.thought || ''),
    tools,
    subs,
    provider: String(raw.provider || ''),
    model: String(raw.model || ''),
    startedAt: toMs(raw.startedAt),
  };
}

export function normalizePendingQuestion(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const id = String(raw.id || '');
  if (!id) return null;
  const questions = (Array.isArray(raw.questions) ? raw.questions : []).map((item) => {
    if (!item || typeof item !== 'object') return null;
    const question = String(item.question || '').trim();
    const options = (Array.isArray(item.options) ? item.options : [])
      .map((option) => String(option ?? '').trim())
      .filter(Boolean);
    if (!question && !options.length) return null;
    return {
      question: question || 'Choose an option',
      options,
      isMultiSelect: Boolean(item.isMultiSelect),
    };
  }).filter(Boolean);
  if (!questions.length) return null;
  return { id, threadId: String(raw.threadId || ''), questions };
}

export function normalizeQueuedPrompt(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const id = String(raw.id || '');
  const content = contentText(raw.content || '').trim();
  const attachments = normalizeAttachments(raw.attachments);
  if (!id || (!content && !attachments.length)) return null;
  return {
    id,
    content,
    provider: String(raw.provider || ''),
    model: String(raw.model || ''),
    attachments,
    createdAt: toMs(raw.createdAt),
  };
}

export function normalizeQueuedItems(raw) {
  if (!raw) return [];
  const arr = Array.isArray(raw)
    ? raw
    : (Array.isArray(raw.items) ? raw.items : (Array.isArray(raw.queue) ? raw.queue : []));
  const out = [];
  for (let i = 0; i < arr.length; i += 1) {
    const item = normalizeQueuedPrompt(arr[i]);
    if (item) out.push(item);
  }
  return out;
}

/* Accept the three shapes the API can emit: {items,paused}, a bare array, or
   GET-thread's {queue:[...], queuePaused}. */
export function normalizeQueueState(raw) {
  if (Array.isArray(raw)) return { items: normalizeQueuedItems(raw), paused: false };
  if (raw && typeof raw === 'object') {
    if (raw.items !== undefined || raw.paused !== undefined) {
      return { items: normalizeQueuedItems(raw.items), paused: Boolean(raw.paused) };
    }
    if (raw.queue !== undefined || raw.queuePaused !== undefined) {
      return { items: normalizeQueuedItems(raw.queue), paused: Boolean(raw.queuePaused) };
    }
  }
  return { items: [], paused: false };
}

export function normalizeThreadDetail(raw, fallbackId) {
  const obj = raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {};
  const threadRaw = obj.thread || (obj.id ? obj : { id: fallbackId });
  const messages = (Array.isArray(obj.messages) ? obj.messages : [])
    .map(normalizeMessage)
    .filter(Boolean)
    .sort((a, b) => (a.seq || a.createdAt) - (b.seq || b.createdAt));
  return {
    thread: normalizeThread(threadRaw),
    hasMore: obj.hasMore === true,
    messages,
    children: (Array.isArray(obj.children) ? obj.children : []).map(normalizeThread).filter(Boolean),
    activeTurn: normalizeActiveTurn(obj.activeTurn ?? null),
    usage: normalizeUsage(obj.usage ?? null),
    pendingQuestion: normalizePendingQuestion(obj.pendingQuestion ?? null),
    queue: normalizeQueuedItems(obj.queue ?? []),
    queuePaused: Boolean(obj.queuePaused),
    checkpoint: obj.checkpoint ?? null,
    worktreeMissing: Boolean(obj.worktreeMissing),
  };
}

const TRAILING_SLASH_RE = /\/+$/;

function uppercaseCount(value) {
  const text = String(value);
  let count = 0;
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code >= 65 && code <= 90) count += 1;
  }
  return count;
}

/* On case-insensitive filesystems (macOS APFS), threads may record the same
   folder with different casing (e.g. /users/... vs /Users/...). Prefer the
   variant with real uppercase path components. */
export function preferCasedPath(existing, candidate) {
  if (!existing) return candidate;
  if (!candidate) return existing;
  return uppercaseCount(candidate) > uppercaseCount(existing) ? candidate : existing;
}

export function normalizeProjects(raw) {
  const arr = Array.isArray(raw)
    ? raw
    : (raw && (Array.isArray(raw.projects) ? raw.projects : (Array.isArray(raw.data) ? raw.data : []))) || [];
  const byKey = new Map();
  const out = [];
  for (const item of arr) {
    if (!item || typeof item !== 'object') continue;
    const path = String(item.path || '').trim().replace(TRAILING_SLASH_RE, '');
    if (!path) continue;
    const key = path.toLowerCase();
    const recent = Boolean(item.recent);
    const isGit = Boolean(item.isGit);
    const prev = byKey.get(key);
    if (prev) {
      const best = preferCasedPath(prev.path, path);
      if (best !== prev.path) {
        prev.path = best;
        prev.name = String(item.name || basename(best) || best);
      }
      prev.recent = prev.recent || recent;
      prev.isGit = prev.isGit || isGit;
      continue;
    }
    const project = {
      path,
      name: String(item.name || basename(path) || path),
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
    const path = String(thread.worktreeRepo || thread.cwd || '').replace(TRAILING_SLASH_RE, '');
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
  const stored = readStored(LAST_CWD_KEY).replace(TRAILING_SLASH_RE, '');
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
  if (Array.isArray(raw)) list = raw;
  else if (raw && typeof raw === 'object') {
    if (Array.isArray(raw.models)) list = raw.models;
    else if (Array.isArray(raw.data)) list = raw.data;
    else if (Array.isArray(raw.items)) list = raw.items;
  }

  const seen = new Set();
  const out = [];
  for (const rawModel of list) {
    if (!rawModel || typeof rawModel !== 'object') continue;
    const provider = String(rawModel.provider || '').toLowerCase();
    const id = String(rawModel.id || '');
    if (!provider || !id) continue;
    const key = `${provider}::${id}`;
    if (seen.has(key)) continue;
    seen.add(key);
    const label = String(rawModel.label || id);
    const model = { provider, id, label };
    out.push(model);
    if (Array.isArray(rawModel.reasoningEfforts) && rawModel.reasoningEfforts.length) {
      model.defaultEffort = rawModel.defaultEffort;
      for (const effort of rawModel.reasoningEfforts) {
        if (typeof effort !== 'string' || !effort) continue;
        out.push({ provider, id: id + '#effort=' + effort, label, baseId: id, effort });
      }
    }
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

// Keep the original title for editing and persistence.
export function displayThreadTitle(title) {
  for (const line of String(title || '').split(/\r?\n/)) {
    const text = line.trim()
      .replace(/^(?:(?:#{1,6}|[-*+>]|\d+[.)])(?:\s+|$))+/, '')
      .replace(/\*\*|`+/g, '')
      .trim();
    if (text) return text;
  }
  return 'Untitled thread';
}
