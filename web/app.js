/* acp-connector web UI — vanilla ES module, zero dependencies, zero build step. */

const TOKEN_KEY = 'acp-connector.token';
const LAST_CWD_KEY = 'acp-connector.cwd';
const HEALTH_MS = 15000;
const STREAM_TYPES = ['text_delta', 'thought_delta', 'tool_start', 'tool_end', 'subagent_update', 'done', 'error'];
const PROVIDER_ORDER = ['acp', 'opencode'];
const PROVIDER_LABELS = { acp: 'Gemini', opencode: 'DeepSeek' };
const FALLBACK_MODELS = [
  { provider: 'acp', id: 'gemini-4-neon-high', label: 'Gemini 4 Neon (High)' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4.1-flash', label: 'DeepSeek V4.1 Flash' },
  { provider: 'opencode', id: 'opencode-go/deepseek-v4-pro', label: 'DeepSeek V4 Pro' },
];

/* ------------------------------------------------------------------ state */

const state = {
  models: [],
  threads: [],
  selection: { provider: '', model: '' },
  currentThreadId: null,
  currentThread: null,
  messages: [],
  detailLoaded: false,
  running: false,
  cancelling: false,
  turn: null,
  es: null,
  esOpen: false,
  conn: 'idle',
  health: null,
  healthTimer: 0,
  token: readStored(TOKEN_KEY),
  tokenPrompted: false,
  reconnected: false,
};

let dom = {};
let composing = false;
let drawerTimer = 0;
let turnSeq = 0;

/* -------------------------------------------------------------- dom utils */

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

const ICONS = {
  trash: ['M4 7h16', 'M10 11v6', 'M14 11v6', 'M6 7l1 13h10l1-13', 'M9 7V4h6v3'],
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
    createdAt: toMs(pick(raw, 'created_at', 'createdAt')),
    updatedAt: toMs(pick(raw, 'updated_at', 'updatedAt', 'created_at', 'createdAt')),
    childCount: Number(childCount) || 0,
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

  const messages = (Array.isArray(messagesRaw) ? messagesRaw : [])
    .map(normalizeMessage)
    .filter(Boolean)
    .sort((a, b) => (a.seq || a.createdAt) - (b.seq || b.createdAt));

  return {
    thread: normalizeThread(threadRaw),
    messages,
    children: (Array.isArray(childrenRaw) ? childrenRaw : []).map(normalizeThread).filter(Boolean),
  };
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

function modelKey(provider, id) {
  return `${provider}::${id}`;
}

function parseModelKey(value) {
  const idx = String(value || '').indexOf('::');
  if (idx < 0) return null;
  return { provider: value.slice(0, idx), model: value.slice(idx + 2) };
}

function providerGroups() {
  const groups = new Map();
  for (const model of state.models) {
    if (!groups.has(model.provider)) groups.set(model.provider, []);
    groups.get(model.provider).push(model);
  }
  return [...groups.entries()];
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

const FENCE_RE = /^\s{0,3}(```+|~~~+)\s*([A-Za-z0-9+#._-]*)\s*$/;
const HEADING_RE = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const HR_RE = /^\s{0,3}(?:-{3,}|\*{3,}|_{3,})\s*$/;
const UL_RE = /^\s{0,3}[-*+]\s+(.*)$/;
const OL_RE = /^\s{0,3}(\d{1,9})[.)]\s+(.*)$/;
const QUOTE_RE = /^\s{0,3}>\s?(.*)$/;
const ESCAPABLE = new Set(['\\', '`', '*', '_', '~', '[', ']', '(', ')', '#', '>', '-', '+', '.', '!', '|', '{', '}']);

function isBlockStart(line) {
  return FENCE_RE.test(line) || HEADING_RE.test(line) || HR_RE.test(line)
    || UL_RE.test(line) || OL_RE.test(line) || QUOTE_RE.test(line);
}

function safeHref(raw) {
  const url = String(raw || '').trim();
  if (!url) return '';
  if (/^(https?:|mailto:)/i.test(url)) return url;
  if (url.startsWith('#') || url.startsWith('/') || url.startsWith('./') || url.startsWith('../')) return url;
  return '';
}

function anchorFor(href, labelText) {
  const link = el('a');
  link.href = href;
  link.target = '_blank';
  link.rel = 'noopener noreferrer';
  link.textContent = labelText;
  return link;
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
  const codeEl = el('code', `language-${safeLang}`, code);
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
      buffer += '`';
      index++;
      continue;
    }

    if (ch === '*' || ch === '_' || ch === '~') {
      const doubled = text[index + 1] === ch;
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
      const markerLength = doubled ? 2 : 1;
      const innerStart = index + markerLength;
      const afterOpen = text[innerStart] || '';
      if (!afterOpen || /\s/.test(afterOpen)) {
        buffer += ch;
        index++;
        continue;
      }
      const marker = ch.repeat(markerLength);
      const close = text.indexOf(marker, innerStart);
      if (close <= innerStart) {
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
      const node = doubled ? el(ch === '~' ? 'del' : 'strong') : el('em');
      renderInline(node, inner);
      parent.appendChild(node);
      index = close + markerLength;
      continue;
    }

    if (ch === '[') {
      const match = /^\[([^\]\n]+)\]\(\s*(<[^>\n]*>|[^)\s]+)(?:\s+"[^"]*")?\s*\)/.exec(text.slice(index));
      if (match) {
        const href = safeHref(match[2].replace(/^<|>$/g, ''));
        if (href) {
          flush();
          parent.appendChild(anchorFor(href, match[1]));
          index += match[0].length;
          continue;
        }
      }
      buffer += ch;
      index++;
      continue;
    }

    if (ch === '<') {
      const match = /^<(https?:\/\/[^\s>]+)>/.exec(text.slice(index));
      if (match) {
        flush();
        parent.appendChild(anchorFor(match[1], match[1]));
        index += match[0].length;
        continue;
      }
    }

    buffer += ch;
    index++;
  }
  flush();
}

function renderMarkdown(text) {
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
      fragment.appendChild(codeBlock(body.join('\n'), fence[2]));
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

    if (UL_RE.test(line) || OL_RE.test(line)) {
      const ordered = !UL_RE.test(line);
      const list = el(ordered ? 'ol' : 'ul', 'md-list');
      const matcher = ordered ? OL_RE : UL_RE;
      const startMatch = ordered ? OL_RE.exec(line) : null;
      if (startMatch && Number(startMatch[1]) > 1) list.start = Number(startMatch[1]);
      let items = 0;
      while (index < lines.length) {
        const item = matcher.exec(lines[index]);
        if (!item) break;
        const li = el('li');
        renderInline(li, ordered ? item[2] : item[1]);
        list.appendChild(li);
        items++;
        index++;
      }
      if (items) fragment.appendChild(list);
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
      box.appendChild(renderMarkdown(quoted.join('\n')));
      fragment.appendChild(box);
      continue;
    }

    const paragraph = [];
    while (index < lines.length && lines[index].trim() && !isBlockStart(lines[index])) {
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

function populateModelSelect(select, selected) {
  select.replaceChildren();
  const groups = providerGroups();
  if (!groups.length) {
    const option = el('option', '', 'No models available');
    option.value = '';
    select.appendChild(option);
    select.disabled = true;
    return;
  }

  for (const [provider, models] of groups) {
    const group = document.createElement('optgroup');
    group.label = providerLabel(provider);
    for (const model of models) {
      const option = el('option', '', model.label);
      option.value = modelKey(model.provider, model.id);
      group.appendChild(option);
    }
    select.appendChild(group);
  }

  const wantProvider = selected?.provider || '';
  const wantModel = selected?.model || '';
  if (wantProvider && wantModel) {
    const key = modelKey(wantProvider, wantModel);
    const exists = [...select.options].some((option) => option.value === key);
    if (!exists) {
      const group = document.createElement('optgroup');
      group.label = providerLabel(wantProvider);
      const option = el('option', '', `${wantModel} (${providerLabel(wantProvider)})`);
      option.value = key;
      group.appendChild(option);
      select.appendChild(group);
    }
    select.value = key;
  } else {
    select.selectedIndex = 0;
  }
  select.disabled = false;
}

function renderHeaderModelSelect() {
  if (state.currentThreadId && state.selection.model) {
    populateModelSelect(dom.modelSelect, state.selection);
  } else {
    dom.modelSelect.replaceChildren();
    const option = el('option', '', 'No thread');
    option.value = '';
    dom.modelSelect.appendChild(option);
    dom.modelSelect.disabled = true;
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
  state.conn = kind;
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
  try {
    const raw = await api('/api/models');
    const models = normalizeModels(raw);
    state.models = models.length ? models : FALLBACK_MODELS.slice();
  } catch {
    state.models = FALLBACK_MODELS.slice();
  }
  renderHeaderModelSelect();
  if (dom.newThreadDialog.open) fillModalModels();
}

/* --------------------------------------------------------------- threads */

function renderThreads() {
  dom.threadList.replaceChildren();
  let activeRow = null;

  for (const thread of state.threads) {
    const row = el('li', `thread-row${thread.id === state.currentThreadId ? ' is-active' : ''}`);
    const open = el('button', 'thread-open');
    open.type = 'button';
    open.dataset.id = thread.id;
    open.title = thread.title;

    const top = el('div', 'thread-top');
    top.appendChild(el('span', `prov-dot prov-${thread.provider || 'unknown'}`));
    top.appendChild(el('span', 'thread-title', thread.title));
    if (thread.status === 'running') top.appendChild(el('span', 'status-dot is-running'));
    else if (thread.status === 'error') top.appendChild(el('span', 'status-dot is-error'));
    open.appendChild(top);

    const sub = el('div', 'thread-sub');
    sub.appendChild(el('span', '', providerLabel(thread.provider)));
    if (thread.updatedAt) sub.appendChild(el('span', '', '·'));
    if (thread.updatedAt) sub.appendChild(el('span', '', relativeTime(thread.updatedAt)));
    if (thread.childCount > 0) {
      sub.appendChild(el('span', 'tasks', `· ${thread.childCount} task${thread.childCount === 1 ? '' : 's'}`));
    }
    open.appendChild(sub);
    row.appendChild(open);

    const del = el('button', 'thread-del');
    del.type = 'button';
    del.dataset.action = 'delete';
    del.dataset.id = thread.id;
    del.title = `Delete ${thread.title}`;
    del.setAttribute('aria-label', `Delete thread ${thread.title}`);
    del.appendChild(svgIcon('trash'));
    row.appendChild(del);

    if (thread.id === state.currentThreadId) activeRow = row;
    dom.threadList.appendChild(row);
  }

  dom.threadEmpty.hidden = state.threads.length > 0;
  dom.threadCount.textContent = state.threads.length ? String(state.threads.length) : '';
  if (activeRow) {
    try { activeRow.scrollIntoView({ block: 'nearest' }); } catch { /* ignore */ }
  }
}

async function loadThreads() {
  try {
    const raw = await api('/api/threads');
    state.threads = normalizeThreads(raw);
    renderThreads();
  } catch {
    /* the connection badge already reflects trouble */
  }
}

async function deleteThread(id) {
  const thread = state.threads.find((item) => item.id === id);
  const title = thread?.title || 'this thread';
  if (!window.confirm(`Delete "${title}"? This cannot be undone.`)) return;
  try {
    await api(`/api/threads/${encodeURIComponent(id)}`, { method: 'DELETE' });
    state.threads = state.threads.filter((item) => item.id !== id);
    renderThreads();
    if (state.currentThreadId === id) clearThread();
    toast('Thread deleted');
  } catch (err) {
    toast(err.message || 'Could not delete thread.', 'error');
  }
}

/* ---------------------------------------------------------- thread detail */

function renderThreadMeta() {
  const thread = state.currentThread;
  if (!thread) {
    dom.threadTitle.textContent = 'Select a thread';
    dom.threadMeta.replaceChildren();
    document.title = 'acp-connector';
    return;
  }

  dom.threadTitle.textContent = thread.title;
  document.title = `${thread.title} · acp-connector`;

  const provider = state.selection.provider || thread.provider;
  const model = state.selection.model || thread.model;
  const parts = [];

  const providerPill = el('span', `pill prov-${provider}`, providerLabel(provider));
  parts.push(providerPill);

  if (model) {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'meta-item', model));
  }

  if (thread.status === 'running') {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'pill is-running', 'streaming'));
  } else if (thread.status === 'error') {
    parts.push(el('span', 'sep', '·'));
    parts.push(el('span', 'pill is-error', 'error'));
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

function renderHero() {
  const hero = el('div', 'hero');
  hero.appendChild(el('span', 'hero-mark'));
  hero.appendChild(el('h2', '', 'One tiny daemon. Two agents.'));
  const copy = el('p');
  copy.appendChild(document.createTextNode('Stream Gemini 4 Neon and DeepSeek side by side, switch providers mid-thread, and let Gemini fan out to DeepSeek workers. '));
  copy.appendChild(el('code', '', '~20 MB'));
  copy.appendChild(document.createTextNode(' of RAM, no build step.'));
  hero.appendChild(copy);

  const button = el('button', 'btn btn-primary');
  button.type = 'button';
  button.textContent = 'New thread';
  button.addEventListener('click', openNewThread);
  hero.appendChild(button);

  dom.messagesInner.replaceChildren(hero);
}

function renderEmptyConversation() {
  const wrap = el('div', 'muted-note');
  wrap.style.textAlign = 'center';
  wrap.style.padding = '18px 8px';
  wrap.textContent = 'No messages yet. Send the first prompt below.';
  return wrap;
}

function renderMessage(message) {
  if (message.role === 'system') {
    const note = el('div', 'msg msg-system', message.content);
    return note;
  }

  if (message.role === 'user') {
    const article = el('article', 'msg msg-user');
    renderMarkdownInto(article, message.content);
    return article;
  }

  if (message.role === 'tool_summary' || message.role === 'tool') {
    const pill = el('div', 'tool-summary');
    pill.appendChild(el('span', 'dot'));
    pill.appendChild(el('span', 'label', 'tool'));
    pill.appendChild(el('span', 'txt', message.content));
    pill.title = message.content;
    return pill;
  }

  const article = el('article', 'msg msg-assistant');
  const meta = el('div', 'msg-meta');
  const provider = message.provider || state.currentThread?.provider || '';
  meta.appendChild(el('span', `who prov-${provider}`, providerLabel(provider)));
  if (message.model) {
    meta.appendChild(el('span', 'sep', '·'));
    meta.appendChild(el('span', 'model', message.model));
  }
  if (message.createdAt) meta.appendChild(el('span', 'time', formatClock(message.createdAt)));
  article.appendChild(meta);

  const body = el('div', 'md');
  renderMarkdownInto(body, message.content);
  article.appendChild(body);
  return article;
}

function renderMessages(messages) {
  const fragment = document.createDocumentFragment();
  if (!messages.length) fragment.appendChild(renderEmptyConversation());
  for (const message of messages) fragment.appendChild(renderMessage(message));
  dom.messagesInner.replaceChildren(fragment);
  scrollToBottom();
}

function subStatusClass(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error/.test(value)) return 'error';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  if (/complete|done|success|finish|idle/.test(value)) return 'done';
  return 'running';
}

function renderSubagentBar(children) {
  dom.subagentBar.replaceChildren();
  const list = (children || []).filter(Boolean);
  if (!list.length) {
    dom.subagentBar.hidden = true;
    return;
  }
  dom.subagentBar.hidden = false;
  dom.subagentBar.appendChild(el('span', 'bar-label', 'Delegated'));

  for (const child of list) {
    const card = el(child.id ? 'button' : 'span', 'bar-card');
    if (child.id) {
      card.type = 'button';
      card.addEventListener('click', () => selectThread(child.id));
    }
    card.appendChild(el('span', `status-dot is-${subStatusClass(child.status)}`));
    card.appendChild(el('span', 't', child.title || child.id));
    card.title = child.title || child.id;
    dom.subagentBar.appendChild(card);
  }
}

function setRunningUI() {
  const hasThread = Boolean(state.currentThreadId);
  dom.cancelBtn.hidden = !state.running;
  dom.cancelBtn.disabled = state.cancelling;
  dom.sendBtn.disabled = !hasThread || state.running || !dom.prompt.value.trim();
  dom.prompt.disabled = !hasThread;
  if (dom.cancelBtnText) dom.cancelBtnText.textContent = state.cancelling ? 'Stopping…' : 'Stop';
}

function clearThread() {
  closeEvents();
  state.currentThreadId = null;
  state.currentThread = null;
  state.messages = [];
  state.detailLoaded = false;
  state.running = false;
  state.cancelling = false;
  state.turn = null;
  state.selection = { provider: '', model: '' };

  dom.threadTitle.textContent = 'Select a thread';
  dom.threadMeta.replaceChildren();
  dom.diffBtn.disabled = true;
  dom.modelSelect.replaceChildren();
  const option = el('option', '', 'No thread');
  option.value = '';
  dom.modelSelect.appendChild(option);
  dom.modelSelect.disabled = true;
  dom.prompt.value = '';
  dom.prompt.placeholder = 'Select or create a thread to start…';
  autosize();
  setRunningUI();
  dom.subagentBar.hidden = true;
  dom.subagentBar.replaceChildren();
  dom.diffCwd.textContent = '';
  renderHero();
  setConn(state.health ? 'live' : 'idle', state.health ? 'online' : 'connecting');
  document.title = 'acp-connector';
  renderThreads();
  if (location.hash) {
    try { history.replaceState(null, '', location.pathname + location.search); } catch { /* ignore */ }
  }
}

async function selectThread(id) {
  if (!id) return;
  if (state.currentThreadId === id && state.detailLoaded) {
    closeSidebar();
    return;
  }

  const listThread = state.threads.find((thread) => thread.id === id);
  state.currentThreadId = id;
  state.currentThread = listThread || null;
  state.messages = [];
  state.detailLoaded = false;
  state.turn = null;
  state.running = false;
  state.cancelling = false;
  state.selection = { provider: listThread?.provider || '', model: listThread?.model || '' };

  try { history.replaceState(null, '', `#t=${encodeURIComponent(id)}`); } catch { /* ignore */ }
  closeSidebar();
  closeDiff();

  dom.threadTitle.textContent = listThread?.title || 'Loading…';
  dom.threadMeta.replaceChildren();
  dom.modelSelect.disabled = true;
  dom.diffBtn.disabled = false;
  dom.prompt.disabled = false;
  dom.prompt.placeholder = 'Message…';
  dom.subagentBar.hidden = true;
  setRunningUI();
  renderThreads();

  setConn('connecting', 'connecting');
  dom.messagesInner.replaceChildren(loadingNote('Loading thread…'));

  let loaded = false;
  try {
    await loadThreadDetail(id);
    loaded = true;
  } catch (err) {
    if (state.currentThreadId !== id) return;
    const note = el('div', 'error-note', err.message || 'Could not load this thread.');
    dom.messagesInner.replaceChildren(note);
  }

  if (state.currentThreadId !== id) return;
  if (loaded) connectEvents(id);
  else setConn(state.esOpen ? 'live' : 'offline', state.esOpen ? 'stream live' : 'offline');
}

async function loadThreadDetail(id) {
  const raw = await api(`/api/threads/${encodeURIComponent(id)}`);
  if (state.currentThreadId !== id) return;

  const { thread, messages, children } = normalizeThreadDetail(raw, id);
  if (!thread) throw new Error('Thread not found.');

  state.currentThread = thread;
  state.messages = messages;
  state.detailLoaded = true;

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

  state.running = thread.status === 'running';
  state.cancelling = false;

  renderHeaderModelSelect();
  dom.modelSelect.disabled = false;
  renderMessages(messages);
  renderThreadMeta();
  renderSubagentBar(children);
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
    meta.appendChild(el('span', 'model', selection.model));
  }
  meta.appendChild(el('span', 'stream-dot'));
  meta.appendChild(el('span', 'time', formatClock(Date.now())));
  root.appendChild(meta);

  const thought = el('details', 'thought');
  thought.hidden = true;
  const summary = el('summary');
  summary.appendChild(el('span', 'chev'));
  summary.appendChild(el('span', 'thought-label', 'Thinking'));
  const thoughtBody = el('div', 'thought-body');
  thought.append(summary, thoughtBody);
  root.appendChild(thought);

  const flow = el('div', 'flow');
  root.appendChild(flow);

  return {
    root,
    meta,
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
    raf: 0,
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

function scheduleTurnRender(turn) {
  if (turn.raf) return;
  turn.raf = requestAnimationFrame(() => {
    turn.raf = 0;
    if (!turn.textEl) return;
    const stick = isNearBottom();
    renderMarkdownInto(turn.textEl, turn.textRaw);
    if (stick) scrollToBottom();
  });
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
  if (turn.raf) {
    cancelAnimationFrame(turn.raf);
    turn.raf = 0;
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
    turn.toolsWrap = el('div', 'tools-list');
    turn.flow.appendChild(turn.toolsWrap);
  }
  return turn.toolsWrap;
}

function createToolPill(name) {
  const details = el('details', 'tool-pill is-running');
  const head = el('summary', 'tool-head');
  const status = el('span', 'tool-status', 'running');
  head.append(el('span', 'status-dot'), el('span', 'tool-name', name || 'tool'), status);
  const output = el('pre', 'tool-output');
  details.append(head, output);
  return { details, status, output };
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
    const pill = createToolPill(event.toolName || 'tool');
    toolsContainer(turn).appendChild(pill.details);
    tool = { ...pill, label: event.toolName || 'tool' };
    turn.tools.set(id, tool);
    if (event.summary) tool.output.textContent = event.summary;
    if (stick) scrollToBottom();
  } else if (event.summary) {
    tool.output.textContent = event.summary;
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
    const pill = createToolPill(event.toolName || 'tool');
    toolsContainer(turn).appendChild(pill.details);
    tool = { ...pill, label: event.toolName || 'tool' };
    turn.tools.set(event.toolId || `tool-${++turnSeq}`, tool);
  }

  const stateClass = toolStateFromStatus(event.status);
  tool.details.classList.remove('is-running', 'is-done', 'is-failed', 'is-cancelled');
  tool.details.classList.add(`is-${stateClass}`);
  tool.status.textContent = event.status || (stateClass === 'done' ? 'done' : stateClass);

  const detail = event.summary || event.error || event.text || '';
  if (detail) tool.output.textContent = detail;
  if (stateClass === 'failed') {
    tool.details.open = true;
    if (isNearBottom()) scrollToBottom();
  }
}

function subStatusFromEvent(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error/.test(value)) return 'error';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  if (/complete|done|success|finish/.test(value)) return 'done';
  return 'running';
}

const SUB_BADGES = { running: 'running', done: 'done', error: 'failed', cancelled: 'cancelled' };

function handleSubagentUpdate(turn, event) {
  const id = String(event.toolId || event.threadId || event.toolName || 'subagent');
  let card = turn.subs.get(id);
  const stick = isNearBottom();

  if (!card) {
    flushTextBoundary(turn);
    if (!turn.subsWrap) {
      turn.subsWrap = el('div', 'subs-list');
      turn.flow.appendChild(turn.subsWrap);
    }
    const root = el('div', 'subagent-card is-running');
    const head = el('div', 'subagent-head');
    head.appendChild(el('span', 'status-dot'));
    head.appendChild(el('span', 'subagent-name', event.toolName || 'subagent'));
    if (id) head.appendChild(el('span', 'subagent-id', id.length > 22 ? `${id.slice(0, 22)}…` : id));
    const badge = el('span', 'subagent-badge', 'running');
    head.appendChild(badge);
    const body = el('div', 'subagent-body');
    root.append(head, body);
    turn.subsWrap.appendChild(root);
    card = { root, badge, body, lastText: '' };
    turn.subs.set(id, card);
  }

  const statusClass = subStatusFromEvent(event.status);
  card.root.classList.remove('is-running', 'is-done', 'is-error', 'is-cancelled');
  card.root.classList.add(`is-${statusClass}`);
  card.badge.textContent = SUB_BADGES[statusClass] || statusClass;

  const text = event.summary || event.text || event.error || '';
  if (text && text !== card.lastText) {
    card.body.textContent = text;
    card.lastText = text;
  }
  if (stick) scrollToBottom();
}

function finishTurn(turn) {
  if (!turn || turn.finished) return;
  turn.finished = true;

  if (turn.raf) {
    cancelAnimationFrame(turn.raf);
    turn.raf = 0;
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
      if (label) label.textContent = 'Thought process';
      turn.thought.open = false;
    }
  }

  const live = turn.root.querySelector('.stream-dot');
  if (live) live.remove();
  turn.root.classList.remove('is-streaming');

  const hasContent = turn.flow.children.length > 0;
  if (!hasContent) {
    turn.flow.appendChild(el('div', 'muted-note', '(no output)'));
  }
  if (isNearBottom()) scrollToBottom();
}

function endRunning() {
  state.running = false;
  state.cancelling = false;
  if (state.currentThread) state.currentThread.status = 'idle';
  setRunningUI();
  renderThreadMeta();
  loadThreads();
}

function handleStreamEvent(event) {
  if (!event || typeof event !== 'object') return;
  const type = String(event.type || '');
  if (!STREAM_TYPES.includes(type)) return;

  if (type !== 'subagent_update' && event.threadId && state.currentThreadId
    && event.threadId !== state.currentThreadId) {
    return;
  }

  if (type !== 'done' && type !== 'error' && !state.running) {
    state.running = true;
    state.cancelling = false;
    setRunningUI();
    renderThreadMeta();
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
      const turn = state.turn && !state.turn.finished ? state.turn : null;
      const empty = !turn || (!turn.fullText.trim() && turn.tools.size === 0 && turn.subs.size === 0);
      if (turn) finishTurn(turn);
      endRunning();
      if (empty && state.currentThreadId) {
        loadThreadDetail(state.currentThreadId).catch(() => { /* keep streamed view */ });
      }
      break;
    }
    case 'error': {
      const message = event.error || event.text || 'The turn failed.';
      const turn = state.turn && !state.turn.finished ? state.turn : null;
      if (turn) {
        turn.flow.appendChild(el('div', 'error-note', message));
        finishTurn(turn);
      }
      endRunning();
      toast(message, 'error');
      break;
    }
    default:
      break;
  }
}

function closeEvents() {
  if (state.es) {
    state.es.onmessage = null;
    state.es.onopen = null;
    state.es.onerror = null;
    try { state.es.close(); } catch { /* ignore */ }
  }
  state.es = null;
  state.esOpen = false;
}

function connectEvents(threadId) {
  closeEvents();
  if (!('EventSource' in window)) {
    setConn('offline', 'no SSE');
    return;
  }

  const query = state.token ? `?token=${encodeURIComponent(state.token)}` : '';
  const source = new EventSource(`/api/threads/${encodeURIComponent(threadId)}/events${query}`);
  state.es = source;

  const onEvent = (message) => {
    if (!message || !message.data) return;
    let parsed;
    try { parsed = JSON.parse(message.data); } catch { return; }
    if (!parsed || typeof parsed !== 'object') return;
    if (!parsed.type && message.type) parsed.type = message.type;
    handleStreamEvent(parsed);
  };

  source.onopen = () => {
    state.esOpen = true;
    setConn('live', 'stream live');
    if (state.reconnected) {
      state.reconnected = false;
      if (!state.running) {
        loadThreadDetail(threadId).catch(() => { /* non-fatal */ });
      }
    }
  };

  source.onerror = () => {
    state.esOpen = false;
    state.reconnected = true;
    setConn('reconnecting', 'reconnecting');
  };

  source.onmessage = onEvent;
  for (const type of STREAM_TYPES) source.addEventListener(type, onEvent);
}

/* ------------------------------------------------------------ conversation */

function autosize() {
  const input = dom.prompt;
  if (!input) return;
  input.style.height = 'auto';
  const next = Math.min(input.scrollHeight || 40, 200);
  input.style.height = `${next}px`;
}

function appendUserMessage(content) {
  const article = el('article', 'msg msg-user');
  renderMarkdownInto(article, content);
  dom.messagesInner.appendChild(article);
  scrollToBottom();
}

async function sendMessage() {
  const threadId = state.currentThreadId;
  if (!threadId || state.running) return;

  const content = dom.prompt.value.trim();
  if (!content) return;

  let selection = state.selection;
  if (!selection.provider || !selection.model) {
    selection = firstSelection();
    state.selection = selection;
    renderHeaderModelSelect();
  }

  dom.prompt.value = '';
  autosize();
  removeEmptyNote();
  appendUserMessage(content);
  const turn = beginTurn(selection);

  state.running = true;
  state.cancelling = false;
  setRunningUI();
  renderThreadMeta();

  try {
    await api(`/api/threads/${encodeURIComponent(threadId)}/messages`, {
      method: 'POST',
      body: { content, provider: selection.provider, model: selection.model },
    });
  } catch (err) {
    if (state.currentThreadId !== threadId) return;
    turn.flow.appendChild(el('div', 'error-note', err.message || 'Could not send message.'));
    finishTurn(turn);
    endRunning();
    if (!dom.prompt.value) {
      dom.prompt.value = content;
      autosize();
      setRunningUI();
    }
    toast(err.message || 'Send failed.', 'error');
  }
}

async function cancelTurn() {
  const threadId = state.currentThreadId;
  if (!threadId || !state.running || state.cancelling) return;

  state.cancelling = true;
  setRunningUI();
  try {
    await api(`/api/threads/${encodeURIComponent(threadId)}/cancel`, { method: 'POST' });
  } catch (err) {
    state.cancelling = false;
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

function openNewThread() {
  showFormError('');
  dom.ntTitle.value = '';
  dom.ntCwd.value = readStored(LAST_CWD_KEY) || '';
  dom.ntWorktree.checked = false;
  dom.ntBranch.value = '';
  toggleBranchField();

  const preferred = state.selection.provider || firstSelection().provider;
  fillProviderSelect(dom.ntProvider, preferred);
  fillModalModels();

  if (!dom.newThreadDialog.open) dom.newThreadDialog.showModal();
  setTimeout(() => {
    try { dom.ntCwd.focus(); dom.ntCwd.select(); } catch { /* ignore */ }
  }, 40);
}

function closeNewThread() {
  if (dom.newThreadDialog.open) dom.newThreadDialog.close();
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

  const payload = { cwd, provider, model, createWorktree: worktree };
  if (worktree && branch) payload.branch = branch;
  const title = dom.ntTitle.value.trim();
  if (title) payload.title = title;

  const button = dom.createThreadBtn;
  const original = button.textContent;
  button.disabled = true;
  button.textContent = 'Creating…';

  try {
    const raw = await api('/api/threads', { method: 'POST', body: payload });
    const data = raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {};
    const inner = data.data && typeof data.data === 'object' && !Array.isArray(data.data) ? data.data : null;
    const created = data.thread || inner?.thread || inner || data;
    const id = created?.id || data.threadId || data.id;
    if (!id) throw new Error('Server did not return a thread id.');

    writeStored(LAST_CWD_KEY, cwd);
    closeNewThread();
    await loadThreads();
    await selectThread(String(id));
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

function closeDiff() {
  if (!dom.diffDrawer || dom.diffDrawer.hidden) return;
  dom.diffDrawer.classList.remove('is-open');
  dom.drawerBackdrop.classList.remove('is-open');
  dom.diffDrawer.setAttribute('aria-hidden', 'true');
  clearTimeout(drawerTimer);
  drawerTimer = setTimeout(() => {
    dom.diffDrawer.hidden = true;
    dom.drawerBackdrop.hidden = true;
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
    'app', 'sidebar', 'scrim', 'menuBtn', 'newThreadBtn', 'refreshThreadsBtn',
    'threadList', 'threadCount', 'threadEmpty', 'rssBadge', 'rssText', 'providerChips',
    'connState', 'threadTitle', 'threadMeta', 'modelSelect', 'diffBtn', 'cancelBtn',
    'messages', 'messagesInner', 'subagentBar', 'composer', 'promptInput', 'sendBtn',
    'tokenBtn', 'newThreadDialog', 'newThreadForm', 'ntTitle', 'ntCwd', 'ntProvider',
    'ntModel', 'ntWorktree', 'ntBranch', 'ntBranchField', 'ntError', 'createThreadBtn',
    'closeNewThreadBtn', 'cancelNewThreadBtn', 'diffDrawer', 'diffBody', 'diffCwd',
    'drawerBackdrop', 'refreshDiffBtn', 'closeDiffBtn', 'toasts',
  ];
  dom = {};
  for (const id of ids) dom[id] = document.getElementById(id);
  dom.prompt = dom.promptInput;
  dom.cancelBtnText = dom.cancelBtn?.querySelector('span') || null;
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
    const remove = target.closest('[data-action="delete"]');
    if (remove) {
      event.stopPropagation();
      deleteThread(remove.dataset.id);
      return;
    }
    const open = target.closest('.thread-open');
    if (open) selectThread(open.dataset.id);
  });

  dom.modelSelect.addEventListener('change', changeModel);

  dom.composer.addEventListener('submit', (event) => {
    event.preventDefault();
    sendMessage();
  });

  dom.prompt.addEventListener('input', () => {
    autosize();
    setRunningUI();
  });

  dom.prompt.addEventListener('compositionstart', () => { composing = true; });
  dom.prompt.addEventListener('compositionend', () => { composing = false; });

  dom.prompt.addEventListener('keydown', (event) => {
    if (event.key !== 'Enter' || event.shiftKey || event.isComposing || composing) return;
    event.preventDefault();
    if (!dom.sendBtn.disabled) sendMessage();
  });

  dom.cancelBtn.addEventListener('click', cancelTurn);
  dom.diffBtn.addEventListener('click', openDiff);
  dom.closeDiffBtn.addEventListener('click', closeDiff);
  dom.refreshDiffBtn.addEventListener('click', loadDiff);
  dom.drawerBackdrop.addEventListener('click', closeDiff);

  dom.closeNewThreadBtn.addEventListener('click', closeNewThread);
  dom.cancelNewThreadBtn.addEventListener('click', closeNewThread);
  dom.newThreadForm.addEventListener('submit', createThread);
  dom.ntWorktree.addEventListener('change', toggleBranchField);
  dom.ntProvider.addEventListener('change', fillModalModels);
  dom.newThreadDialog.addEventListener('click', (event) => {
    if (event.target === dom.newThreadDialog) closeNewThread();
  });

  document.addEventListener('keydown', (event) => {
    if (event.key !== 'Escape') return;
    if (dom.diffDrawer.classList.contains('is-open')) {
      closeDiff();
      return;
    }
    if (dom.sidebar.classList.contains('is-open')) closeSidebar();
  });

  window.addEventListener('online', () => loadHealth());
  window.addEventListener('offline', () => {
    if (!state.esOpen) setConn('offline', 'offline');
  });
  window.addEventListener('beforeunload', closeEvents);
  window.addEventListener('resize', () => {
    if (window.innerWidth > 768) closeSidebar();
  });

  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) loadHealth();
  });
}

async function changeModel() {
  const selection = parseModelKey(dom.modelSelect.value);
  if (!selection) return;
  state.selection = selection;
  renderThreadMeta();

  const threadId = state.currentThreadId;
  if (!threadId) return;

  dom.modelSelect.disabled = true;
  try {
    await patchThread(threadId, { active_provider: selection.provider, active_model: selection.model });
    if (state.currentThread) {
      state.currentThread.provider = selection.provider;
      state.currentThread.model = selection.model;
    }
    renderThreads();
    toast(`${providerLabel(selection.provider)} · ${selection.model}`, 'info', 2400);
  } catch (err) {
    toast(err.message || 'Could not switch model.', 'error');
  } finally {
    dom.modelSelect.disabled = !state.currentThreadId;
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
  autosize();
  renderHero();

  await Promise.allSettled([loadHealth(), loadModels()]);
  {
    const providers = [...new Set(state.models.map((model) => model.provider))];
    if (providers.length) {
      const preferred = state.selection.provider || providers[0];
      fillProviderSelect(dom.ntProvider, preferred);
      fillModalModels();
    }
  }

  await loadThreads();
  startHealthTimer();

  const requested = threadIdFromHash();
  if (requested && state.threads.some((thread) => thread.id === requested)) {
    await selectThread(requested);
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
