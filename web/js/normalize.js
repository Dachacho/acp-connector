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
    mirrored: Boolean(raw.mirrored),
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
    hasMore: obj.hasMore === true,
    messages,
    children: (Array.isArray(childrenRaw) ? childrenRaw : []).map(normalizeThread).filter(Boolean),
    activeTurn: normalizeActiveTurn(activeTurnRaw),
    usage: normalizeUsage(usageRaw),
    pendingQuestion: normalizePendingQuestion(pendingQuestionRaw),
    queue: normalizeQueuedItems(queueRaw),
    queuePaused,
    checkpoint: obj.checkpoint ?? null,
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
    const label = String(pick(rawModel, 'label', 'name', 'title') || id);
    const model = { provider, id, label };
    out.push(model);
    if (provider === 'codex' && Array.isArray(rawModel.reasoningEfforts)) {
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
