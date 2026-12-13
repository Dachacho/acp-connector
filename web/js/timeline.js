/* acp-connector web UI — timeline module. Native ES module, zero build step. */
import { dom, el, formatClock, isNearBottom, loadingNote, modelLabel, persistedSubCards, providerLabel, scrollToBottom, state, toast, runtime } from './state.js';
import { closeThreadStream, isFinalToolStatus, liveHasContent, liveTurnFromSnapshot, mergeActiveTools, mergeLiveTurn, openThreadStream, pick } from './api.js';
import { copyText, renderMarkdownInto } from './markdown.js';
import { renderThreads } from './sidebar.js';
import { renderQuickReplies } from './composer.js';
import { fetchThreadDetail, isThreadRunning, markThreadRunning, selectThread } from './main.js';

export function renderEmptyConversation() {
  const wrap = el('div', 'muted-note');
  wrap.style.textAlign = 'center';
  wrap.style.padding = '18px 8px';
  wrap.textContent = 'No messages yet. Send the first prompt below.';
  return wrap;
}

/* Blob previews are already local; server URLs need the bearer token as a query
   parameter because <img> cannot send an Authorization header. */
export function attachmentSrc(url) {
  const value = String(url || '');
  if (!value || !state.token || value.startsWith('blob:') || value.startsWith('data:')) return value;
  const sep = value.includes('?') ? '&' : '?';
  return `${value}${sep}token=${encodeURIComponent(state.token)}`;
}

/* Renders user-message thumbnails. Images are plain <img> nodes (no
   innerHTML) and click opens the shared lightbox. */
export function renderUserAttachments(container, attachments) {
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

/* Quiet speaker header shared by persisted and optimistic user messages. */
export function createUserMeta(createdAt) {
  const meta = el('div', 'msg-meta msg-user-meta');
  meta.appendChild(el('span', 'who', 'You'));
  const clock = formatClock(createdAt);
  if (clock) {
    meta.appendChild(el('span', 'sep', '·'));
    meta.appendChild(el('span', 'time', clock));
  }
  return meta;
}

export function renderMessage(message, fallbackProvider = '') {
  if (message.role === 'system') {
    const sub = parseSubagentPayload(message.content);
    if (sub) {
      const card = createSubagentCard(sub);
      if (runtime.collectingPersistedSubs) registerPersistedSubagent(sub, card);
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
    article.appendChild(createUserMeta(message.createdAt));
    if (message.content) {
      const body = el('div', 'md user-body');
      renderMarkdownInto(body, message.content);
      article.appendChild(body);
    }
    renderUserAttachments(article, message.attachments);
    return article;
  }

  if (message.role === 'tool_summary' || message.role === 'tool') {
    return renderPersistedToolGroup([message]);
  }

  const article = el('article', 'msg msg-assistant');
  const meta = el('div', 'msg-meta');
  const provider = message.provider || fallbackProvider || state.currentThread?.provider || '';
  /* Speaker is the actual model when known (e.g. an OpenCode-hosted model is
     not "DeepSeek"); the backend name is only the fallback. */
  const speaker = message.model ? modelLabel(provider, message.model) : '';
  meta.appendChild(el('span', `who prov-${provider}`, speaker || providerLabel(provider)));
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

export const TOOL_VERBS = {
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
  /* OpenCode infers "file" from a path argument without saying whether it
     read or wrote, so stay honest instead of guessing "Read". */
  file: 'Touched',
  fetch: 'Fetched',
  call_mcp_tool: 'MCP call',
  update_steps: 'Updated plan',
  schedule: 'Scheduled check',
  ask_question: 'Asked you',
  invoke_subagent: 'Started subagent',
  define_subagent: 'Defined subagent',
  manage_task: 'Managed task',
  task_result: 'Checked task',
};

export function shortenToolDetail(raw) {
  let text = String(raw || '').trim();
  if (!text || text === 'no output') return '';
  const cwd = state.currentThread?.cwd || '';
  if (cwd && text.startsWith(cwd)) {
    let rel = text.slice(cwd.length).replace(/^\/+/, '');
    if (rel) text = rel;
  }
  return text.length > 90 ? `${text.slice(0, 89)}…` : text;
}

export function formatToolLabel(name) {
  /* Child-thread tools arrive as "Subagent · run_command"; label by the tool. */
  const raw = String(name || 'tool').trim().replace(/^subagent\s*·\s*/i, '');
  const key = raw.toLowerCase();
  if (TOOL_VERBS[key]) return TOOL_VERBS[key];
  return (raw || 'tool').replace(/_/g, ' ');
}

export function describeTool(name, detail) {
  const verb = formatToolLabel(name);
  const short = shortenToolDetail(detail);
  return short ? `${verb} ${short}` : verb;
}

function toolBucketForName(name) {
  const verb = formatToolLabel(name);
  switch (verb) {
    case 'Read': return 'read';
    case 'Edited':
    case 'Wrote': return 'edited';
    case 'Ran': return 'ran';
    case 'Searched': return 'searched';
    case 'Listed': return 'listed';
    case 'Searched web': return 'web';
    case 'Delegated': return 'delegated';
    case 'Touched': return 'touched';
    default: return 'other';
  }
}

function bucketVerbLabel(bucket) {
  switch (bucket) {
    case 'read': return 'Read';
    case 'edited': return 'Edited';
    case 'ran': return 'Ran';
    case 'searched': return 'Searched';
    case 'listed': return 'Listed';
    case 'web': return 'Searched web';
    case 'delegated': return 'Delegated';
    case 'touched': return 'Touched';
    default: return 'Other';
  }
}

function isFailedTool(item) {
  const value = String(item?.state || item?.status || '').toLowerCase();
  return /fail|error/.test(value);
}

function toolBucketPhrase(bucket, count) {
  switch (bucket) {
    case 'read': return count === 1 ? 'read 1 file' : `read ${count} files`;
    case 'edited': return count === 1 ? 'edited 1 file' : `edited ${count} files`;
    case 'ran': return count === 1 ? 'ran 1 command' : `ran ${count} commands`;
    case 'searched': return count === 1 ? '1 search' : `${count} searches`;
    case 'listed': return count === 1 ? 'listed 1 folder' : `listed ${count} folders`;
    case 'web': return count === 1 ? '1 web search' : `${count} web searches`;
    case 'delegated': return count === 1 ? 'delegated 1 task' : `delegated ${count} tasks`;
    case 'touched': return count === 1 ? 'touched 1 file' : `touched ${count} files`;
    default: return count === 1 ? '1 other tool' : `${count} other tools`;
  }
}

export function summarizeTools(items) {
  const list = (Array.isArray(items) ? items : []).filter(Boolean);
  if (!list.length) return '';
  const failedCount = list.filter(isFailedTool).length;
  if (list.length === 1) {
    const base = describeTool(list[0].name, list[0].detail);
    return failedCount ? `${base} · ${failedCount} failed` : base;
  }
  const order = ['read', 'edited', 'touched', 'ran', 'searched', 'listed', 'web', 'delegated', 'other'];
  const counts = {};
  for (const bucket of order) counts[bucket] = 0;
  for (const item of list) counts[toolBucketForName(item.name)] += 1;
  const present = order.filter((bucket) => counts[bucket] > 0);
  const phrases = present.slice(0, 3).map((bucket) => toolBucketPhrase(bucket, counts[bucket]));
  let result = phrases.join(' · ');
  if (present.length > 3) {
    const remaining = present.slice(3).reduce((sum, bucket) => sum + counts[bucket], 0);
    result += ` · +${remaining} more`;
  }
  if (failedCount) result += ` · ${failedCount} failed`;
  return result ? result.charAt(0).toUpperCase() + result.slice(1) : result;
}

function svgChildElement(parent, tag, attrs) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [key, value] of Object.entries(attrs || {})) node.setAttribute(key, value);
  parent.appendChild(node);
  return node;
}

function createToolIcon(bucket) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('class', 'tool-run-icon');
  svg.setAttribute('width', '16');
  svg.setAttribute('height', '16');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.6');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  switch (bucket) {
    case 'read':
    case 'touched':
      svgChildElement(svg, 'path', { d: 'M6 2h8l4 4v16H6z' });
      svgChildElement(svg, 'path', { d: 'M14 2v4h4' });
      svgChildElement(svg, 'path', { d: 'M9 12h6M9 16h6' });
      break;
    case 'edited':
      svgChildElement(svg, 'path', { d: 'M12 20h9' });
      svgChildElement(svg, 'path', { d: 'M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4Z' });
      break;
    case 'ran':
      svgChildElement(svg, 'path', { d: 'M4 6l6 6-6 6' });
      svgChildElement(svg, 'path', { d: 'M12 19h8' });
      break;
    case 'searched':
    case 'web':
      svgChildElement(svg, 'circle', { cx: '11', cy: '11', r: '7' });
      svgChildElement(svg, 'path', { d: 'm21 21-4.3-4.3' });
      break;
    case 'listed':
      svgChildElement(svg, 'path', { d: 'M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z' });
      break;
    case 'delegated':
      svgChildElement(svg, 'path', { d: 'M5 12h14' });
      svgChildElement(svg, 'path', { d: 'm13 6 6 6-6 6' });
      break;
    default:
      svgChildElement(svg, 'circle', { cx: '12', cy: '12', r: '4', fill: 'currentColor', stroke: 'none' });
      break;
  }
  return svg;
}

/* Known buckets merge across tool names (read_file + view_file are both
   "Read"); unknown tools only merge with the same tool, so a run never hides
   unrelated calls behind a vague "Other" label. */
function toolRunKey(name) {
  const bucket = toolBucketForName(name);
  return bucket === 'other' ? `other:${formatToolLabel(name)}` : bucket;
}

function toolRunLabel(bucket, name) {
  if (bucket !== 'other') return bucketVerbLabel(bucket);
  const label = formatToolLabel(name);
  return label.charAt(0).toUpperCase() + label.slice(1);
}

function groupConsecutiveTools(items) {
  const runs = [];
  for (const item of items || []) {
    const bucket = toolBucketForName(item?.name);
    const key = toolRunKey(item?.name);
    const last = runs[runs.length - 1];
    if (last && last.key === key) last.items.push(item);
    else runs.push({ bucket, key, label: toolRunLabel(bucket, item?.name), items: [item] });
  }
  return runs;
}

function syncToolRun(run) {
  if (!run || !run.node) return;
  const tools = Array.isArray(run.tools) ? run.tools : [];
  if (run.labelEl && tools.length) {
    run.labelEl.textContent = `${run.label || bucketVerbLabel(run.bucket)} ×${tools.length}`;
  }
  if (run.multi) {
    const anyFailed = tools.some((tool) => isFailedTool(tool));
    const anyRunning = tools.some((tool) => String(tool.state || tool.status || '').toLowerCase() === 'running');
    run.node.classList.toggle('is-failed', anyFailed);
    run.node.classList.toggle('is-running', anyRunning);
  }
}

function appendToolToGroup(wrap, tool) {
  if (!wrap || !tool) return null;
  if (!Array.isArray(wrap.items)) wrap.items = [];
  if (!Array.isArray(wrap.runs)) wrap.runs = [];
  const bucket = toolBucketForName(tool.name);
  const key = toolRunKey(tool.name);
  tool.bucket = bucket;
  let run = wrap.runs[wrap.runs.length - 1];
  if (run && run.key === key) {
    if (!run.multi) {
      const detailsEl = el('details', 'tool-run');
      const headEl = el('summary', 'tool-run-head');
      const labelEl = el('span', 'tool-run-label');
      const chevEl = el('span', 'tool-run-chev', '▸');
      headEl.append(createToolIcon(bucket), labelEl, chevEl);
      const bodyEl = el('div', 'tool-run-body');
      detailsEl.append(headEl, bodyEl);
      wrap.body.insertBefore(detailsEl, run.node);
      run.node.remove();
      if (run.node.classList) run.node.classList.remove('tool-run');
      const firstTool = run.tools?.[0];
      if (firstTool?.icon) { firstTool.icon.remove(); firstTool.icon = null; }
      bodyEl.appendChild(run.node);
      run.node = detailsEl;
      run.body = bodyEl;
      run.labelEl = labelEl;
      run.head = headEl;
      run.multi = true;
    }
    if (tool.icon) { tool.icon.remove(); tool.icon = null; }
    run.body.appendChild(tool.details);
    run.tools.push(tool);
    tool.run = run;
    syncToolRun(run);
  } else {
    if (tool.details?.classList) tool.details.classList.add('tool-run');
    run = {
      bucket,
      key,
      label: toolRunLabel(bucket, tool.name),
      node: tool.details,
      body: null,
      labelEl: null,
      head: null,
      icon: tool.icon || null,
      tools: [tool],
      multi: false,
    };
    tool.run = run;
    wrap.body.appendChild(tool.details);
    wrap.runs.push(run);
  }
  wrap.items.push(tool);
  return run;
}

export function parseToolSummaryLine(content) {
  const raw = String(content || '').trim();
  const idx = raw.indexOf(':');
  if (idx > 0 && idx < 40 && !/\s/.test(raw.slice(0, idx))) {
    return { name: raw.slice(0, idx).trim(), detail: raw.slice(idx + 1).trim() };
  }
  return { name: 'tool', detail: raw };
}

function createPersistedToolRow(item, withIcon = false) {
  const row = el('div', 'tool-row-static');
  if (withIcon) row.appendChild(createToolIcon(toolBucketForName(item.name)));
  row.append(el('span', 'tool-name', formatToolLabel(item.name)));
  const short = shortenToolDetail(item.detail);
  if (short) {
    const det = el('span', 'tool-detail', short);
    det.title = item.detail;
    row.appendChild(det);
  }
  return row;
}

export function renderPersistedToolGroup(items) {
  const group = el('details', 'tool-group is-done');
  const head = el('summary', 'tool-group-head');
  const parsed = (Array.isArray(items) ? items : []).map((m) => {
    if (typeof m === 'string') return parseToolSummaryLine(m);
    if (m && typeof m === 'object' && typeof m.content === 'string') {
      const parsedItem = parseToolSummaryLine(m.content);
      if (m.state || m.status) parsedItem.state = m.state || m.status;
      return parsedItem;
    }
    if (m && typeof m === 'object' && (m.name || m.detail)) {
      return { name: m.name || 'tool', detail: m.detail || '', state: m.state || m.status || '' };
    }
    return parseToolSummaryLine(m?.content || '');
  });
  const labelText = summarizeTools(parsed);
  if (parsed.some(isFailedTool)) {
    group.classList.remove('is-done');
    group.classList.add('is-failed');
  }
  head.append(
    el('span', 'tool-group-label', labelText),
    el('span', 'tool-group-chev', '▸'),
  );
  const body = el('div', 'tool-group-body');
  for (const run of groupConsecutiveTools(parsed)) {
    if (run.items.length === 1) {
      const row = createPersistedToolRow(run.items[0], true);
      row.classList.add('tool-run');
      if (isFailedTool(run.items[0])) row.classList.add('is-failed');
      body.appendChild(row);
    } else {
      const detailsEl = el('details', 'tool-run');
      if (run.items.some(isFailedTool)) detailsEl.classList.add('is-failed');
      const runHead = el('summary', 'tool-run-head');
      runHead.append(
        createToolIcon(run.bucket),
        el('span', 'tool-run-label', `${run.label} ×${run.items.length}`),
        el('span', 'tool-run-chev', '▸'),
      );
      const runBody = el('div', 'tool-run-body');
      for (const item of run.items) runBody.appendChild(createPersistedToolRow(item));
      detailsEl.append(runHead, runBody);
      body.appendChild(detailsEl);
    }
  }
  group.append(head, body);
  return group;
}

export function renderMessages(messages) {
  state.messages = Array.isArray(messages) ? messages.slice() : [];
  const fragment = document.createDocumentFragment();
  persistedSubCards.clear();
  runtime.collectingPersistedSubs = true;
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
    runtime.collectingPersistedSubs = false;
  }
  dom.messagesInner.replaceChildren(fragment);
  /* Any in-flight streamed turn was just replaced; start fresh on the next delta. */
  state.turn = null;
  renderQuickReplies();
  scrollToBottom();
  updateJumpButton();
}

/* -------------------------------------------------- questions & quick reply */

/* Build the streaming assistant turn in the DOM from a live cache entry.
   Used both when switching to a running thread and after an SSE reconnect. */
export function seedLiveTurn(live, stickThread = true) {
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

  syncTurnWaitingBanner(turn);
  if (stickThread) scrollToBottom();
  return turn;
}

export function subStatusClass(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error/.test(value)) return 'error';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  if (/complete|done|success|finish|idle/.test(value)) return 'done';
  return 'running';
}

export function registerChildren(children, parentId = state.currentThreadId) {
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

export function mergedSubagentsFor(threadId, explicitChildren) {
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

export function runningSubagentsFor(threadId) {
  return mergedSubagentsFor(threadId).filter((sub) => subStatusClass(sub.status) === 'running');
}

export function syncTurnWaitingBanner(turn = state.turn) {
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

export function syncCurrentChildStatus(event) {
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

export function renderSubagentBar(children) {
  if (children !== undefined) state.currentChildren = (children || []).filter(Boolean);
  dom.subagentBar.replaceChildren();
  const list = mergedSubagentsFor(state.currentThreadId);
  registerChildren(list.filter((item) => item.id));

  /* When an active turn is already rendering its inline waiting banner in the
     timeline, suppress the floating bar above the composer to avoid duplicate
     "Waiting on N subagents…" indicators. */
  const activeTurnShowing = Boolean(state.turn && !state.turn.finished && state.turn.waitBanner);
  const running = list.filter((item) => subStatusClass(item.status) === 'running');
  if (!running.length || activeTurnShowing) {
    dom.subagentBar.classList.remove('is-waiting');
    dom.subagentBar.hidden = true;
    return;
  }

  const parentRunning = isThreadRunning(state.currentThreadId);
  dom.subagentBar.classList.add('is-waiting');
  dom.subagentBar.hidden = false;

  const pill = el('span', 'bar-wait-pill');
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
    card.appendChild(el('span', 't', child.title || child.id));
    card.title = `${child.title || child.id} (running)`;
    dom.subagentBar.appendChild(card);
  }
}

/* Fetch a parent's children once and cache title -> childThreadId lookups. */
export async function resolveChildThreadId(title) {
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

export async function ensureSubagentDetail(card) {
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
    card.detail.replaceChildren(...parts);
  } catch (err) {
    card.loading = false;
    card.detail.replaceChildren(el('div', 'error-note', err.message || 'Could not load the delegated thread.'));
  }
}

export function createAssistantTurn(selection) {
  const root = el('article', 'msg msg-assistant is-streaming');
  const meta = el('div', 'msg-meta');
  const provider = selection?.provider || '';
  const speaker = selection?.model ? modelLabel(provider, selection.model) : '';
  meta.appendChild(el('span', `who prov-${provider}`, speaker || providerLabel(provider)));
  meta.appendChild(el('span', 'time', formatClock(Date.now())));
  root.appendChild(meta);

  const waitBanner = el('div', 'turn-wait-banner');
  waitBanner.hidden = true;
  const waitLabel = el('span', 'wait-label');
  const waitNames = el('span', 'wait-names');
  waitBanner.append(waitLabel, waitNames);
  root.appendChild(waitBanner);

  const thought = el('details', 'thought');
  thought.hidden = true;
  /* Stays closed until the user opens it; the label still shows progress. */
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
    toolGroups: [],
    subs: new Map(),
    renderTimer: 0,
    finished: false,
  };
}

export function beginTurn(selection) {
  const turn = createAssistantTurn(selection);
  removeEmptyNote();
  state.turn = turn;
  dom.messagesInner.appendChild(turn.root);
  scrollToBottom();
  return turn;
}

export function removeEmptyNote() {
  for (const child of [...dom.messagesInner.children]) {
    if (child.classList.contains('muted-note')) {
      child.remove();
      return;
    }
  }
}

export function ensureTurn() {
  if (state.turn && !state.turn.finished) return state.turn;
  return beginTurn(state.selection);
}

export const RENDER_THROTTLE_MS = 75;

export function scheduleTurnRender(turn) {
  if (turn.renderTimer) return;
  turn.renderTimer = setTimeout(() => {
    turn.renderTimer = 0;
    if (!turn.textEl) return;
    const stick = isNearBottom();
    renderMarkdownInto(turn.textEl, turn.textRaw);
    if (stick) scrollToBottom();
    updateJumpButton();
  }, RENDER_THROTTLE_MS);
}

export function appendTurnText(turn, text) {
  if (!text) return;
  if (!turn.textEl) {
    turn.textEl = el('div', 'md');
    turn.flow.appendChild(turn.textEl);
    turn.textRaw = '';
    turn.toolsWrap = null;
  }
  turn.textRaw += text;
  turn.fullText += text;
  scheduleTurnRender(turn);
}

/* Finalize the current text block so later tool cards / text keep true order. */
export function flushTextBoundary(turn) {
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

export function appendTurnThought(turn, text) {
  if (!text) return;
  const stick = isNearBottom();
  turn.thought.hidden = false;
  turn.thoughtBody.textContent += text;
  if (stick) scrollToBottom();
}

export function toolsContainer(turn) {
  if (!turn.toolsWrap) {
    /* Collapsed by default: the head keeps updating ("Working…", then a
       bucketed summary), but the pills only appear when the user clicks. */
    const group = el('details', 'tool-group is-running');
    const head = el('summary', 'tool-group-head');
    const label = el('span', 'tool-group-label', 'Working…');
    head.append(label, el('span', 'tool-group-chev', '▸'));
    const body = el('div', 'tool-group-body');
    group.append(head, body);
    turn.flow.appendChild(group);
    turn.toolGroups.push(group);
    turn.toolsWrap = { group, label, body, items: [], runs: [] };
  }
  return turn.toolsWrap;
}

export function syncToolGroupHeader(wrap) {
  if (!wrap) return;
  const items = Array.isArray(wrap.items) ? wrap.items : [];
  const total = items.length;
  const running = items.filter((t) => String(t.state || t.status || '').toLowerCase() === 'running');
  const failed = items.filter(isFailedTool);

  wrap.group.classList.remove('is-running', 'is-done', 'is-failed');
  if (running.length) {
    wrap.group.classList.add('is-running');
    const current = running[running.length - 1];
    const desc = describeTool(current.name, current.detail);
    wrap.label.textContent = total > 1 ? `${desc}… (${total} steps)` : `${desc}…`;
  } else {
    wrap.group.classList.add(failed.length ? 'is-failed' : 'is-done');
    wrap.label.textContent = summarizeTools(items);
  }
  if (Array.isArray(wrap.runs)) {
    for (const run of wrap.runs) syncToolRun(run);
  }
}

export function createToolPill(name, detail = '') {
  const details = el('details', 'tool-pill is-running');
  const head = el('summary', 'tool-head');
  const icon = createToolIcon(toolBucketForName(name));
  const nameEl = el('span', 'tool-name', formatToolLabel(name));
  const detailEl = el('span', 'tool-detail', shortenToolDetail(detail));
  if (detail) detailEl.title = detail;
  const status = el('span', 'tool-status', 'running');
  head.append(icon, nameEl, detailEl, status);
  const output = el('pre', 'tool-output');
  details.append(head, output);
  return { details, nameEl, detailEl, status, output, icon };
}

export function toolStateFromStatus(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error|denied|reject/.test(value)) return 'failed';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  return 'done';
}

export function handleToolStart(turn, event) {
  const id = event.toolId || `tool-${++runtime.turnSeq}`;
  let tool = turn.tools.get(id);
  if (!tool) {
    flushTextBoundary(turn);
    const stick = isNearBottom();
    const wrap = toolsContainer(turn);
    const name = event.toolName || 'tool';
    const detail = event.summary || '';
    const pill = createToolPill(name, detail);
    tool = { ...pill, name, detail, state: 'running', wrap };
    appendToolToGroup(wrap, tool);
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

export function lastTool(turn) {
  let found = null;
  for (const tool of turn.tools.values()) found = tool;
  return found;
}

export function handleToolEnd(turn, event) {
  let tool = event.toolId ? turn.tools.get(event.toolId) : lastTool(turn);
  if (!tool) {
    const wrap = toolsContainer(turn);
    const name = event.toolName || 'tool';
    const pill = createToolPill(name, '');
    tool = { ...pill, name, detail: '', state: 'running', wrap };
    appendToolToGroup(wrap, tool);
    turn.tools.set(event.toolId || `tool-${++runtime.turnSeq}`, tool);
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

export function subStatusFromEvent(status) {
  const value = String(status || '').toLowerCase();
  if (/fail|error/.test(value)) return 'error';
  if (/cancel|interrupt|abort/.test(value)) return 'cancelled';
  if (/complete|done|success|finish/.test(value)) return 'done';
  return 'running';
}

export const SUB_BADGES = { running: 'running', done: 'done', error: 'failed', cancelled: 'cancelled' };

/* Persisted subagent cards and live subagent_update cards share this builder,
   so a delegated task looks identical whether it arrived over SSE or from the
   transcript. `seed.childThreadId` wires Open → without an extra lookup. */
export function createSubagentCard(seed = {}) {
  const taskId = String(seed.taskId || seed.childThreadId || seed.title || 'subagent');
  const native = Boolean(seed.native);
  const root = el('details', `subagent-card is-running${native ? ' is-native' : ''}`);
  root.dataset.task = taskId;

  const head = el('summary', 'subagent-head');
  head.appendChild(el('span', 'chev'));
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
  const summary = el('div', 'subagent-summary md');
  const toolsWrap = el('div', 'subagent-tools');
  const liveWrap = el('div', 'subagent-live');
  const detail = el('div', 'subagent-detail');
  body.append(summary, toolsWrap, liveWrap, detail);
  root.append(head, body);

  const card = {
    taskId,
    root,
    badge,
    body,
    summary,
    toolsWrap,
    detail,
    liveWrap,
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
export function setCardNative(card, native) {
  if (!card) return;
  if (native) card.native = true;
  card.root.classList.toggle('is-native', Boolean(card.native));
  if (card.inlineOpen) card.inlineOpen.hidden = Boolean(card.native);
}

export function applySubagentCardState(card, event = {}) {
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
    renderMarkdownInto(card.summary, text);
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
export function renderSubagentToolList(card) {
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
    row.appendChild(el('span', 'subagent-tool-name', tool.name || 'tool'));
    if (tool.summary) row.appendChild(el('span', 'subagent-tool-summary', tool.summary));
    list.appendChild(row);
  }
  card.toolsWrap.appendChild(list);
}

/* Persisted card payloads: role "system" messages whose content is JSON. */
export function parseSubagentPayload(content) {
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

export function registerPersistedSubagent(seed, card) {
  for (const key of [seed.taskId, seed.childThreadId]) {
    if (key) persistedSubCards.set(String(key), card);
  }
}

export function isPersistedSubagent(taskId, childThreadId) {
  if (!persistedSubCards.size) return false;
  if (taskId && persistedSubCards.has(String(taskId))) return true;
  if (childThreadId && persistedSubCards.has(String(childThreadId))) return true;
  return false;
}

/* A live subagent_update for a task the transcript already rendered updates
   that persisted card instead of creating a duplicate one. */
export function syncPersistedSubagent(event) {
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

export function handleSubagentUpdate(turn, event) {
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
export function openSubagentChat(card) {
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
export function ensureSubagentStream(card) {
  if (!card?.childId) return;
  openThreadStream(card.childId);
  state.subagentStreams.add(card.childId);
  refreshSubagentLive(card);
}

/* Close one expanded subagent's stream. A still-running child is a background
   thread whose stream the sidebar still needs, so only idle ones tear down. */
export function closeSubagentStream(childId) {
  if (!childId) return;
  state.subagentStreams.delete(childId);
  if (childId === state.currentThreadId || isThreadRunning(childId)) return;
  closeThreadStream(childId);
}

export function closeSubagentStreams() {
  for (const childId of [...state.subagentStreams]) closeSubagentStream(childId);
}

export function refreshSubagentLive(card) {
  if (!card?.liveWrap) return;
  const live = card.childId ? state.liveTurns.get(card.childId) : null;
  renderLiveInline(card.liveWrap, live);
}

/* Re-render open subagent cards when their child thread streams. */
export function refreshOpenSubagentLive(threadId) {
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

export function renderLiveInline(container, live) {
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

/* One quiet line for a completed turn's hidden work. Kept pure so the
   summary text can be smoke-tested without a DOM. */
export function activitySummary({ thought = false, tools = 0, failed = 0 } = {}) {
  const parts = [];
  if (thought) parts.push('Thought');
  const count = Math.max(0, Number(tools) || 0);
  if (count > 0) parts.push(`${count} tool${count === 1 ? '' : 's'}`);
  const failCount = Math.max(0, Number(failed) || 0);
  if (failCount > 0) parts.push(`${failCount} failed`);
  return parts.join(' · ') || 'Activity';
}

/* Fold the completed turn's thoughts and tool pills into a single 26px line,
   inserted where the earliest piece was so text keeps its true order. */
export function foldActivity(turn, thoughtEl, toolEls, info) {
  if (!turn?.flow) return null;
  const groups = (Array.isArray(toolEls) ? toolEls : [toolEls])
    .filter((node) => node && node.parentNode === turn.flow);
  const pieces = [thoughtEl, ...groups].filter((node) => node && node.parentNode === turn.flow);
  if (!pieces.length) return null;
  const children = [...turn.flow.children];
  const anchor = pieces.reduce((earliest, node) => (
    children.indexOf(node) < children.indexOf(earliest) ? node : earliest
  ));
  const group = el('details', 'activity-group');
  const line = el('summary', 'activity-line');
  line.append(el('span', 'activity-chev', '▸'), el('span', 'activity-label', activitySummary(info)));
  const body = el('div', 'activity-body');
  turn.flow.insertBefore(group, anchor);
  if (thoughtEl) {
    thoughtEl.open = true;
    body.appendChild(thoughtEl);
  }
  for (const toolsEl of groups) {
    toolsEl.open = true;
    body.appendChild(toolsEl);
  }
  group.append(line, body);
  return group;
}

export function updateJumpButton() {
  const button = dom.jumpBtn;
  if (!button) return;
  const box = dom.messages;
  const streaming = isThreadRunning(state.currentThreadId)
    || Boolean(state.turn && !state.turn.finished);
  const away = box ? box.scrollHeight - box.scrollTop - box.clientHeight > 180 : false;
  button.hidden = !(state.currentThreadId && streaming && away);
}

export function finishTurn(turn) {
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

  let thoughtEl = null;
  if (turn.thought) {
    if (!turn.thoughtBody.textContent.trim()) {
      turn.thought.remove();
      turn.thought = null;
    } else {
      const label = turn.thought.querySelector('.thought-label');
      if (label) label.textContent = 'Thought';
      turn.thought.open = false;
      thoughtEl = turn.thought;
    }
  }
  const toolGroups = (turn.toolGroups || []).filter((node) => node.parentNode === turn.flow);
  const toolItems = [...turn.tools.values()];
  if (thoughtEl || toolGroups.length) {
    foldActivity(turn, thoughtEl, toolGroups, {
      thought: Boolean(thoughtEl),
      tools: toolItems.length,
      failed: toolItems.filter((tool) => tool.state === 'failed').length,
    });
  }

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

export function appendUserMessage(content, optimistic = false, attachments = []) {
  const article = el('article', 'msg msg-user');
  article.appendChild(createUserMeta(Date.now()));
  if (content) {
    const body = el('div', 'md user-body');
    renderMarkdownInto(body, content);
    article.appendChild(body);
  }
  renderUserAttachments(article, attachments);
  dom.messagesInner.appendChild(article);
  if (optimistic && state.currentThreadId) {
    state.pendingUserEchoes.push({ threadId: state.currentThreadId, text: content, node: article });
  }
  scrollToBottom();
  return article;
}

/* ------------------------------------------------------- image attachments */

export function openLightbox(url, name = '') {
  if (!url || !dom.lightbox || !dom.lightboxImg) return;
  dom.lightboxImg.src = url;
  dom.lightboxImg.alt = name || 'Attached image';
  dom.lightbox.hidden = false;
}

export function closeLightbox() {
  if (!dom.lightbox) return;
  dom.lightbox.hidden = true;
  if (dom.lightboxImg) dom.lightboxImg.removeAttribute('src');
}
